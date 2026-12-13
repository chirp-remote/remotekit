// SPDX-License-Identifier: Apache-2.0
// Copyright (C) 2026 Fabrintek Engenharia Digital Ltda

package stream

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/barahn/remotekit/bark"
	"github.com/barahn/remotekit/clipboard"
	"github.com/barahn/remotekit/permission"
	"github.com/barahn/remotekit/screen"
	"github.com/barahn/remotekit/transfer"
	"github.com/barahn/remotekit/webrtc"
)

// signalSession is the state of one Serve: the viewers negotiating or
// connected, the screen capture they share, and the signalling socket. The
// Runner's configuration stays on the Runner; everything that lives only as
// long as one signalling connection lives here.
type signalSession struct {
	r       *Runner
	ctx     context.Context
	conn    SignalConn
	signKey ed25519.PrivateKey
	dp      *dataPlane

	// stateMu guards everything below up to writeMu.
	stateMu sync.RWMutex
	// peers holds one WebRTC negotiation per connected viewer (keyed by the
	// server-assigned viewer_id, or "" for legacy/unattributed messages), so
	// multiple technicians can view the same session concurrently without one
	// viewer's offer tearing down another's in-flight negotiation. Actual
	// frame delivery over the socket is a separate broadcast that already
	// reaches every connection in the room; this map only tracks the SDP
	// offer/answer/ICE bookkeeping.
	peers map[string]*webrtc.PeerSession
	// videoConfirmed holds the viewers that have reported decoding the WebRTC
	// stream. A peer being connected only means the transport came up; it
	// says nothing about whether the browser can read what is being sent.
	// Until a viewer confirms, the JPEG fallback keeps feeding it.
	videoConfirmed map[string]bool
	// viewerKeys holds the key each connected viewer's offer was signed with,
	// under RequireSignedViewers, for its ViewerEvents.
	viewerKeys map[string]ed25519.PublicKey
	// present and streamingSent make a viewer's events once per visit: a
	// viewer that re-offers -- the Go viewer does on agent_ready -- gets a new
	// peer but has not left.
	present       map[string]bool
	streamingSent map[string]bool
	// peerOffers is the offer_id each viewer's current peer answered, so a
	// disconnected notice names the peer it ended.
	peerOffers map[string]string
	// held keeps candidates that arrived before their offer.
	held            heldCandidates
	capturer        screen.Capturer
	activeCapCancel context.CancelFunc
	// activeDisplay is the monitor being streamed, as the frames report it;
	// -1 until the first one of the current capture. See displays.go.
	activeDisplay int
	// requested is the monitor last switched to, -1 until a switch: the
	// frames lag a switch, so they cannot tell whether one is pending.
	requested  int
	lastSelect time.Time

	// videoEncoder is one encoder for the session, not one per viewer. VP8 is
	// a chain of predictions, so every viewer has to receive the same
	// bitstream from the same reference frames; encoding separately per
	// viewer would cost N times the CPU to produce N identical streams. A
	// viewer joining mid-session is served by forcing a key frame, which is
	// what videoEncoder.Reset does.
	videoEncoder *screen.VP8Encoder
	// events delivers ViewerEvents in the order the state changed: they are
	// queued under stateMu and delivered outside it. See viewers.go.
	events *eventQueue

	writeMu    sync.Mutex
	refusal    relayRefusal
	relay      *relayGate
	stagingDir string
}

func (r *Runner) runSignalingLoop(ctx context.Context, conn SignalConn) {
	s := newSignalSession(r, ctx, conn)
	defer s.removeStagingDir()

	// The clipboard watcher syncs host to technician for the whole session.
	clipCtx, clipCancel := context.WithCancel(ctx)
	defer clipCancel()
	s.startClipboardSync(clipCtx)

	// Send agent_ready ping so any waiting browser viewer immediately initiates the WebRTC offer
	_ = s.safeWrite([]byte(fmt.Sprintf(`{"type":"agent_ready","session_id":"%s"}`, r.id)))

	unregister := r.registerSession(s.disconnectViewer, s.announcePermissions, s.peerFor, s.viewerIDs)
	defer unregister()
	defer s.teardown()

	s.readLoop()
}

func newSignalSession(r *Runner, ctx context.Context, conn SignalConn) *signalSession {
	s := &signalSession{
		r:              r,
		ctx:            ctx,
		conn:           conn,
		signKey:        r.signKey,
		peers:          make(map[string]*webrtc.PeerSession),
		videoConfirmed: make(map[string]bool),
		viewerKeys:     make(map[string]ed25519.PublicKey),
		present:        make(map[string]bool),
		streamingSent:  make(map[string]bool),
		peerOffers:     make(map[string]string),
		held:           heldCandidates{},
		activeDisplay:  -1,
		requested:      -1,
		videoEncoder:   screen.NewVP8Encoder(30, 70),
		relay:          &relayGate{disabled: r.disableRelay, onChange: r.onRelayMode},
	}
	s.events = newEventQueue(r.emitViewer)
	s.dp = s.newDataPlane()
	return s
}

// newDataPlane builds the data plane the session's viewers talk to, with its
// clipboard, file staging and monitor switching wired to this session.
func (s *signalSession) newDataPlane() *dataPlane {
	r := s.r
	clipMgr := r.clip
	if clipMgr == nil {
		clipMgr = clipboard.NewManager()
	}
	clipWatcher := clipboard.NewWatcher(clipMgr, 500*time.Millisecond)
	transferMgr, err := transfer.NewManager(r.downloadDir)
	if err != nil {
		// Files are refused, with this reason, rather than the session.
		log.Printf("[AgentStream] cannot receive files: %v\n", err)
	}
	dp := &dataPlane{r: r, clipMgr: clipMgr, clipWatcher: clipWatcher, files: fileInbox{transfer: transferMgr}}

	if stagingDir, err := os.MkdirTemp("", "remotekit-clip-staging-runner-*"); err == nil {
		s.stagingDir = stagingDir
		r.clipStagingMu.Lock()
		r.clipStagingDir = stagingDir
		r.clipStagingMu.Unlock()
		if clipTm, err := transfer.NewManager(stagingDir); err == nil {
			dp.files.clipTransfer = clipTm
		}
	}
	dp.files.clipMgr = clipMgr
	dp.files.clipWatcher = clipWatcher
	dp.files.onClipFiles = func(from sender, list clipboard.FileList, size int64, names []string) {
		r.clipboardEvent(ClipboardEvent{
			Direction: ClipboardToHost,
			ViewerID:  from.id,
			Key:       from.key,
			Size:      int(size),
			Files:     names,
		})
	}
	dp.displays = s.displays
	dp.selectDisplay = s.selectDisplay
	return dp
}

// removeStagingDir deletes the clipboard staging directory, if one was made.
func (s *signalSession) removeStagingDir() {
	if s.stagingDir == "" {
		return
	}
	_ = os.RemoveAll(s.stagingDir)
	s.r.clipStagingMu.Lock()
	s.r.clipStagingDir = ""
	s.r.clipStagingMu.Unlock()
}

func (s *signalSession) safeWrite(data []byte) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.conn.WriteMessage(data)
}

// socketReply answers a data plane message that came over the socket.
func (s *signalSession) socketReply(msgType string, fields map[string]interface{}) {
	fields["type"] = msgType
	if data, err := json.Marshal(fields); err == nil {
		_ = s.safeWrite(data)
	}
}

// sendNotice writes a one-off {"type": ...} message to the socket.
func (s *signalSession) sendNotice(fields interface{}) {
	notice, _ := json.Marshal(fields)
	_ = s.safeWrite(notice)
}

// --- monitors ---

func (s *signalSession) currentCapturer() screen.Capturer {
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	return s.capturer
}

func (s *signalSession) displays() (bark.DisplaysPayload, bool) {
	c := s.currentCapturer()
	if c == nil {
		return bark.DisplaysPayload{}, false
	}
	s.stateMu.RLock()
	active := s.activeDisplay
	s.stateMu.RUnlock()
	return displaysPayload(c, active), true
}

func (s *signalSession) selectDisplay(index int) error {
	c := s.currentCapturer()
	if c == nil {
		return errNoCapture
	}
	// Every switch costs every viewer a key frame, so a viewer may not
	// switch faster than minDisplaySwitch, and asking for the monitor
	// already streamed costs nothing.
	s.stateMu.Lock()
	current := s.requested
	if current < 0 {
		current = s.activeDisplay
	}
	if index == current {
		s.stateMu.Unlock()
		return nil
	}
	now := time.Now()
	if now.Sub(s.lastSelect) < minDisplaySwitch {
		s.stateMu.Unlock()
		return errDisplaySwitchTooSoon
	}
	// Only a switch that happens uses up the window: a bad index must
	// not keep another viewer from switching to a good one.
	if err := c.SetDisplay(index); err != nil {
		s.stateMu.Unlock()
		return err
	}
	s.lastSelect = now
	s.requested = index
	s.stateMu.Unlock()
	// The new monitor's first frame has to be a key frame for every
	// viewer, and the differ must not compare it with the old one.
	s.videoEncoder.Reset()
	return nil
}

// controlPeers returns the viewers with a control channel open.
func (s *signalSession) controlPeers() []*webrtc.PeerSession {
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	live := make([]*webrtc.PeerSession, 0, len(s.peers))
	for _, p := range s.peers {
		if p.DataChannelOpen(webrtc.DataChannelControl) {
			live = append(live, p)
		}
	}
	return live
}

// announceDisplays sends the monitor list to every viewer with a control
// channel, when the monitor being streamed changes.
func (s *signalSession) announceDisplays() {
	payload, ok := s.dp.displays()
	if !ok {
		return
	}
	env, err := bark.EncodeEnvelope(bark.TypeDisplays, s.r.id, payload)
	if err != nil {
		return
	}
	for _, p := range s.controlPeers() {
		_ = p.SendData(webrtc.DataChannelControl, env)
	}
}

// announcePermissions tells every viewer with a control channel what is
// granted now; Grant, Revoke and SetStandingPermissions call it through
// registerSession.
func (s *signalSession) announcePermissions() {
	granted, gen := s.r.effectivePermissions()
	for _, p := range s.controlPeers() {
		sendPermissions(p, webrtc.DataChannelControl, s.r.id, granted, gen)
	}
}

// --- host clipboard sync ---

func (s *signalSession) startClipboardSync(clipCtx context.Context) {
	watcher := s.dp.clipWatcher
	// A copy a password manager marked never leaves; the consumer hears
	// that one was held back.
	watcher.OnConcealed(func() {
		if s.r.allow(PermissionClipboard, "host clipboard sync") {
			log.Printf("[AgentStream] Held back a concealed host clipboard change\n")
			s.r.clipboardEvent(ClipboardEvent{Direction: ClipboardFromHost, Concealed: true})
		}
	})
	watcher.OnFiles(func(files clipboard.FileList) { s.onHostClipboardFiles(clipCtx, files) })
	go watcher.Start(clipCtx, s.onHostClipboardText)
}

// clipboardFilesSummary stats the copied files; ok is false when one cannot
// be read, in which case nothing is sent.
func clipboardFilesSummary(files clipboard.FileList) (total int64, names []string, ok bool) {
	for _, p := range files.Files {
		st, err := os.Stat(p)
		if err != nil {
			return 0, nil, false
		}
		total += st.Size()
		names = append(names, filepath.Base(p))
	}
	return total, names, true
}

func (s *signalSession) onHostClipboardFiles(clipCtx context.Context, files clipboard.FileList) {
	r := s.r
	if !r.allow(PermissionClipboard, "host clipboard files") || !r.allow(PermissionFileTransfer, "host clipboard files") {
		return
	}
	totalSize, names, ok := clipboardFilesSummary(files)
	if !ok {
		return
	}
	tooLarge := totalSize > MaxClipboardFileSize
	if tooLarge {
		log.Printf("[AgentStream] Copied files exceed 25 MB limit (%d bytes), not sending\n", totalSize)
	}
	r.clipboardEvent(ClipboardEvent{
		Direction: ClipboardFromHost,
		Size:      int(totalSize),
		Files:     names,
		TooLarge:  tooLarge,
	})
	if !tooLarge {
		go r.broadcastClipboardFiles(clipCtx, files)
	}
}

func (s *signalSession) onHostClipboardText(newText string) {
	r := s.r
	if !r.allow(PermissionClipboard, "host clipboard sync") {
		return
	}
	// Every viewer with a control channel gets the clipboard there.
	// The socket reaches every viewer at once, the server included,
	// so it is used only while some viewer has no channel to take it.
	withChannel, viaSocket := s.clipboardTargets()
	if !s.sendClipboardOverChannels(withChannel, newText) {
		viaSocket = true // a channel closed under us
	}
	if viaSocket && !r.requireDataChannel {
		s.sendClipboardOverSocket(newText)
	}
	log.Printf("[AgentStream] Dispatched host clipboard change to remote (%d bytes)\n", len(newText))
	r.clipboardEvent(ClipboardEvent{Direction: ClipboardFromHost, Size: len(newText)})
}

// clipboardTargets splits the viewers into those with a control channel and
// whether the socket is needed for the rest.
func (s *signalSession) clipboardTargets() (withChannel []*webrtc.PeerSession, viaSocket bool) {
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	withChannel = make([]*webrtc.PeerSession, 0, len(s.peers))
	viaSocket = len(s.peers) == 0
	for _, p := range s.peers {
		if p.DataChannelOpen(webrtc.DataChannelControl) {
			withChannel = append(withChannel, p)
		} else {
			viaSocket = true
		}
	}
	return withChannel, viaSocket
}

// sendClipboardOverChannels reports whether every send succeeded.
func (s *signalSession) sendClipboardOverChannels(peers []*webrtc.PeerSession, text string) bool {
	env, err := bark.EncodeEnvelope(bark.TypeClipboard, s.r.id, map[string]string{"text": text})
	if err != nil {
		return true
	}
	allSent := true
	for _, p := range peers {
		if p.SendData(webrtc.DataChannelControl, env) != nil {
			allSent = false
		}
	}
	return allSent
}

func (s *signalSession) sendClipboardOverSocket(text string) {
	clipMsg, err := json.Marshal(map[string]interface{}{
		"type":       "clipboard",
		"session_id": s.r.id,
		"text":       text,
	})
	if err == nil {
		_ = s.safeWrite(clipMsg)
	}
}

// --- viewers and their peers ---

// dropPeer forgets one viewer's peer, reporting whether peer was still that
// viewer's, and queues its left if it had joined. Callers hold stateMu.
func (s *signalSession) dropPeer(id string, peer *webrtc.PeerSession) bool {
	if peer == nil || s.peers[id] != peer {
		return false
	}
	if s.present[id] {
		s.events.push(ViewerEvent{ViewerID: id, Kind: ViewerLeft, At: time.Now(), Key: s.viewerKeys[id]})
	}
	delete(s.peers, id)
	delete(s.videoConfirmed, id)
	delete(s.viewerKeys, id)
	delete(s.peerOffers, id)
	delete(s.present, id)
	delete(s.streamingSent, id)
	delete(s.held, id)
	return true
}

// dropAll forgets every viewer, under stateMu, closing their peers.
func (s *signalSession) dropAll() {
	for id, peer := range s.peers {
		_ = peer.Close()
		s.dropPeer(id, peer)
	}
}

func (s *signalSession) disconnectViewer(id string) bool {
	s.stateMu.Lock()
	peer := s.peers[id]
	offerID := s.peerOffers[id]
	ok := s.dropPeer(id, peer)
	s.stateMu.Unlock()
	if !ok {
		return false
	}
	_ = peer.Close()
	s.sendNotice(map[string]string{"type": "disconnected", "viewer_id": id, "offer_id": offerID})
	return true
}

func (s *signalSession) peerFor(id string) *webrtc.PeerSession {
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	return s.peers[id]
}

func (s *signalSession) viewerIDs() []string {
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	res := make([]string, 0, len(s.peers))
	for id := range s.peers {
		res = append(res, id)
	}
	return res
}

// stopCaptureLocked stops the capture, if any. Callers hold stateMu.
func (s *signalSession) stopCaptureLocked() {
	if s.activeCapCancel != nil {
		s.activeCapCancel()
		s.activeCapCancel = nil
	}
	if s.capturer != nil {
		s.capturer.Stop()
		s.capturer = nil
	}
}

func (s *signalSession) teardown() {
	if rec := recover(); rec != nil {
		log.Printf("[AgentStream] Recovered panic in signaling loop: %v\n", rec)
	}
	s.stateMu.Lock()
	s.stopCaptureLocked()
	s.dropAll()
	s.stateMu.Unlock()
	s.relay.stop()
	s.events.close()
}

// --- the read loop ---

func (s *signalSession) readLoop() {
	for {
		msgBytes, err := s.conn.ReadMessage()
		if err != nil {
			return
		}
		var signal map[string]interface{}
		if err := json.Unmarshal(msgBytes, &signal); err != nil {
			continue
		}
		msgType, _ := signal["type"].(string)
		msgKey, ok := s.verifySigned(msgType, msgBytes, signal)
		if !ok {
			continue
		}
		s.dispatch(msgType, signal, msgKey)
	}
}

// verifySigned checks the signature on the messages that must carry one when
// signed viewers are required, returning the key it was signed with.
func (s *signalSession) verifySigned(msgType string, msgBytes []byte, signal map[string]interface{}) (ed25519.PublicKey, bool) {
	if s.r.viewerAuth == nil {
		return nil, true
	}
	switch msgType {
	case "offer", "session_start", "candidate":
	default:
		return nil, true
	}
	key, err := s.r.viewerAuth.check(msgBytes, s.r.id, s.r.now())
	if err != nil {
		viewerID, _ := signal["viewer_id"].(string)
		// The error can carry peer-supplied text, such as the
		// TargetID a message was signed for.
		log.Printf("[AgentStream] refusing %s from viewer %s: %s\n", logSafe(msgType), logSafe(viewerID), logSafe(err.Error()))
		return nil, false
	}
	return key, true
}

func (s *signalSession) dispatch(msgType string, signal map[string]interface{}, msgKey ed25519.PublicKey) {
	switch msgType {
	case "offer", "session_start":
		s.handleOffer(signal, msgKey)
	case "video_ok", "video_stalled":
		s.handleVideoReport(msgType, signal)
	case "candidate":
		s.handleCandidate(signal)
	case "input", "clipboard", "file_start", "file_chunk", "file_complete":
		s.handleSocketData(msgType, signal)
	case "close":
		s.handleClose()
	default:
		if !logInformational(msgType, signal) {
			s.handleLayered(msgType, signal)
		}
	}
}

// handleClose ends the visit: consent is revoked and every viewer and the
// capture go.
func (s *signalSession) handleClose() {
	s.r.Revoke()
	s.stateMu.Lock()
	s.dropAll()
	s.stopCaptureLocked()
	s.stateMu.Unlock()
	s.relay.stop()
}

// handleLayered passes anything the core does not implement itself to
// whoever layered it on top -- see Handle.
func (s *signalSession) handleLayered(msgType string, signal map[string]interface{}) {
	if h, ok := s.r.handlers[msgType]; ok {
		h(s.ctx, s.r.id, signal, s.safeWrite)
	}
}

// logInformational logs the messages that only report what the viewer is
// doing, reporting whether msgType was one of them.
func logInformational(msgType string, signal map[string]interface{}) bool {
	switch msgType {
	case "resize", "viewport_size":
		// Informational signal indicating technician viewport dimensions
		w, _ := signal["width"].(float64)
		h, _ := signal["height"].(float64)
		if w > 0 && h > 0 {
			log.Printf("[AgentStream] Technician browser viewport size: %sx%s\n", logSafe(fmt.Sprintf("%.0f", w)), logSafe(fmt.Sprintf("%.0f", h)))
		}
	case "chat":
		text, _ := signal["text"].(string)
		from, _ := signal["sender"].(string)
		log.Printf("[AgentStream] Chat message from %s: %s\n", logSafe(from), logSafe(text))
	case "focus_state":
		focused, _ := signal["focused"].(bool)
		log.Printf("[AgentStream] Session focus state changed: focused=%s\n", logSafe(fmt.Sprint(focused)))
	default:
		return false
	}
	return true
}

// --- offers ---

func (s *signalSession) handleOffer(signal map[string]interface{}, msgKey ed25519.PublicKey) {
	r := s.r
	if r.requireScreenView && !r.allow(PermissionScreenView, "screen view") {
		// Tell the viewer why nothing arrives, instead of leaving it
		// waiting on a negotiation the agent will not answer.
		s.sendNotice(map[string]string{
			"type":       "consent_required",
			"permission": PermissionScreenView,
		})
		return
	}
	o := viewerOffer{key: msgKey}
	o.sdp, _ = signal["sdp"].(string)
	o.viewerID, _ = signal["viewer_id"].(string)
	o.offerID, _ = signal["offer_id"].(string)
	s.relay.viewerJoined()

	if s.offerOvertaken(o) {
		return
	}
	if o.sdp != "" {
		s.negotiate(o)
	}
	s.ensureCapture()
}

// viewerOffer is one viewer's offer: who sent it, which offer it is, the SDP
// and the key it was signed with, when signatures are required.
type viewerOffer struct {
	viewerID string
	offerID  string
	sdp      string
	key      ed25519.PublicKey
}

// offerOvertaken reports whether the viewer's newer offer was already
// answered by its peer, so the viewer has abandoned this one.
func (s *signalSession) offerOvertaken(o viewerOffer) bool {
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	_, negotiated := s.peers[o.viewerID]
	return negotiated && olderOffer(o.offerID, s.peerOffers[o.viewerID])
}

// negotiate answers a viewer's offer with a new peer.
func (s *signalSession) negotiate(o viewerOffer) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if old, ok := s.peers[o.viewerID]; ok {
		// The same viewer negotiating again: a new peer, not a
		// new visit.
		_ = old.Close()
		delete(s.peers, o.viewerID)
	}
	peer, err := webrtc.NewPeerSession(s.r.peerConfig)
	if err != nil {
		return
	}
	s.peers[o.viewerID] = peer
	s.viewerKeys[o.viewerID] = o.key
	s.peerOffers[o.viewerID] = o.offerID
	s.wirePeer(peer, o)

	// A viewer has joined once it has an answer, not before: a negotiation
	// that fails leaves no peer behind, and ends the visit of a viewer whose
	// re-offer failed.
	if !s.answerOffer(peer, o) {
		_ = peer.Close()
		s.dropPeer(o.viewerID, peer)
		return
	}
	for _, c := range s.held.release(o.viewerID, o.offerID) {
		_ = s.r.applyCandidate(peer, c)
	}
	if !s.present[o.viewerID] {
		s.present[o.viewerID] = true
		s.events.push(ViewerEvent{ViewerID: o.viewerID, Kind: ViewerJoined, At: time.Now(), Key: o.key})
	}
}

// wirePeer attaches the video track and the callbacks a viewer's peer needs
// before its answer is built. Callers hold stateMu.
func (s *signalSession) wirePeer(peer *webrtc.PeerSession, o viewerOffer) {
	viewerID := o.viewerID
	// A viewer that vanishes without a close leaves a
	// connection that eventually fails.
	peer.OnConnectionLost(func() {
		s.stateMu.Lock()
		ok := s.dropPeer(viewerID, peer)
		s.stateMu.Unlock()
		if ok {
			_ = peer.Close()
		}
	})

	// The track has to exist before the answer is built, or the
	// answer carries no video and the browser waits forever for
	// a stream that was never offered back.
	if tErr := peer.CreateVideoTrack("barahn-screen", "screen"); tErr != nil {
		log.Printf("[AgentStream] video track unavailable for viewer %s, falling back to WebSocket frames: %v\n", logSafe(viewerID), tErr)
	} else {
		// A receiver that cannot decode asks for an intra frame.
		// Reset is the right answer to that: it forces a key
		// frame and clears the frame differ, which matters
		// because a differ seeing no change would suppress the
		// frame entirely and leave the request unanswered.
		peer.OnKeyFrameRequest(s.videoEncoder.Reset)
	}

	// This viewer has no reference frames yet, so whatever it
	// receives first must be a key frame. And it has not yet
	// shown it can decode anything, so it starts unconfirmed.
	delete(s.videoConfirmed, viewerID)
	s.videoEncoder.Reset()

	// The viewer creates the data channels in its offer, so
	// the handler has to be in place before the answer.
	peer.OnDataMessage(func(label string, msg []byte) {
		s.dp.handleChannelMessage(s.ctx, sender{id: viewerID, key: o.key}, peer, label, msg)
	})

	peer.OnICECandidate(func(candJSON string) {
		data, err := encodeSignal(webrtc.SignalMessage{
			Type:      webrtc.SignalCandidate,
			SessionID: s.r.id,
			Candidate: candJSON,
		}, viewerID, o.offerID, s.signKey, s.r.now())
		if err != nil {
			log.Printf("[AgentStream] not sending ICE candidate to viewer %s: %v\n", logSafe(viewerID), err)
			return
		}
		_ = s.safeWrite(data)
	})
}

// answerOffer builds and sends the answer, reporting whether it went out.
func (s *signalSession) answerOffer(peer *webrtc.PeerSession, o viewerOffer) bool {
	answerSDP, err := peer.CreateAnswer(o.sdp)
	if err != nil {
		log.Printf("[AgentStream] WebRTC answer note (direct WebSocket stream active): %v\n", err)
		return false
	}
	ansBytes, err := encodeSignal(webrtc.SignalMessage{
		Type:      webrtc.SignalAnswer,
		SessionID: s.r.id,
		SDP:       answerSDP,
	}, o.viewerID, o.offerID, s.signKey, s.r.now())
	if err != nil {
		log.Printf("[AgentStream] not sending answer to viewer %s: %v\n", logSafe(o.viewerID), err)
		return false
	}
	return s.safeWrite(ansBytes) == nil
}

func (s *signalSession) handleVideoReport(msgType string, signal map[string]interface{}) {
	// The viewer reports whether it is actually rendering decoded video.
	// This is the only evidence the agent has that the codec it is
	// sending is one this browser can read, so it is what gates turning
	// the JPEG fallback off -- not the ICE connection state.
	viewerID, _ := signal["viewer_id"].(string)
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if msgType != "video_ok" {
		delete(s.videoConfirmed, viewerID)
		log.Printf("[AgentStream] viewer %s reports stalled video; resuming the JPEG fallback\n", logSafe(viewerID))
		return
	}
	if s.present[viewerID] && !s.streamingSent[viewerID] {
		s.streamingSent[viewerID] = true
		s.events.push(ViewerEvent{ViewerID: viewerID, Kind: ViewerStreaming, At: time.Now(), Key: s.viewerKeys[viewerID]})
	}
	s.videoConfirmed[viewerID] = true
	log.Printf("[AgentStream] viewer %s is decoding WebRTC video; stopping its JPEG fallback\n", logSafe(viewerID))
}

func (s *signalSession) handleCandidate(signal map[string]interface{}) {
	cand, _ := signal["candidate"].(string)
	viewerID, _ := signal["viewer_id"].(string)
	offerID, _ := signal["offer_id"].(string)
	s.stateMu.Lock()
	peer := s.peers[viewerID]
	answered := s.peerOffers[viewerID]
	// A candidate for the offer this viewer's peer answered, or
	// without an offer_id, from a viewer that predates them, goes
	// to the peer. One for another offer is held: the offer may not
	// have arrived yet. If that offer was one the current peer
	// replaced, it is never answered and its candidates go with the
	// next answer.
	current := peer != nil && (offerID == "" || offerID == answered)
	if cand != "" && !current {
		s.held.hold(viewerID, offerID, cand)
	}
	s.stateMu.Unlock()
	if cand != "" && current {
		_ = s.r.applyCandidate(peer, cand)
	}
}

// handleSocketData serves the data plane messages that arrive over the
// signalling socket rather than a data channel.
func (s *signalSession) handleSocketData(msgType string, signal map[string]interface{}) {
	// Under RequireSignedViewers the relay is outside the trust
	// boundary, and these messages carry no signature that covers
	// their content: anything arriving over the socket could have
	// been forged or altered by it. They are accepted only over a
	// data channel, which the signed offer and answer bind to the
	// trusted viewer's DTLS session.
	if s.r.requireDataChannel || s.r.viewerAuth != nil {
		s.refusal.refuse(msgType, s.safeWrite)
		return
	}
	fields := signal
	if msgType == "input" {
		// Over the socket the input event is nested in payload.
		payload, ok := signal["payload"].(map[string]interface{})
		if !ok {
			return
		}
		fields = payload
	}
	viewerID, _ := signal["viewer_id"].(string)
	s.dp.handle(s.ctx, sender{id: viewerID}, msgType, fields, s.socketReply)
}

// --- screen capture ---

// ensureCapture starts the screen capture stream if it is not already
// active, telling the viewer when there is none to start.
func (s *signalSession) ensureCapture() {
	s.stateMu.Lock()
	alreadyCapturing := s.capturer != nil && s.activeCapCancel != nil
	s.stateMu.Unlock()
	if alreadyCapturing {
		return
	}
	capt, frames, err := s.startCapturer()
	if frames == nil {
		s.notifyCaptureUnavailable(err)
		return
	}
	go s.streamFrames(capt, frames)
}

func (s *signalSession) startCapturer() (screen.Capturer, <-chan *screen.Frame, error) {
	newCapturer := s.r.newCapturer
	if newCapturer == nil {
		newCapturer = screen.NewCapturer
	}
	capt, err := newCapturer(s.r.captureConfig())
	if err != nil {
		return nil, nil, err
	}
	capCtx, cancelCap := context.WithCancel(s.ctx)
	if err := capt.Start(capCtx); err != nil {
		cancelCap()
		return nil, nil, err
	}
	s.stateMu.Lock()
	s.capturer = capt
	s.activeCapCancel = cancelCap
	// A restarted capture begins on its own default
	// monitor, so neither the monitor the previous one
	// streamed nor the one last asked of it holds.
	s.activeDisplay = -1
	s.requested = -1
	s.stateMu.Unlock()
	return capt, capt.Frames(), nil
}

// notifyCaptureUnavailable says so, instead of streaming placeholder frames.
//
// Capture is either real or absent. It is never invented: an operator looking
// at a fabricated desktop has no way to tell it from the endpoint, and would
// act on it. See #157.
func (s *signalSession) notifyCaptureUnavailable(err error) {
	log.Printf("[AgentStream] screen capture unavailable - notifying the viewer instead of streaming placeholder frames: %v", err)
	unavailable := map[string]string{
		"type":   "capture_unavailable",
		"reason": "no screen capture backend is available on this endpoint",
	}
	// The machine could capture but has not been allowed to
	// (macOS Screen Recording): say which permission, so the
	// viewer can tell someone what to grant.
	var missing *permission.NotGrantedError
	if errors.As(err, &missing) {
		unavailable["reason"] = "the " + missing.Permission.String() + " permission is not granted on this endpoint"
		unavailable["permission"] = missing.Permission.ID()
	}
	s.sendNotice(unavailable)
	s.r.emitCaptureUnavailable(unavailable["reason"], unavailable["permission"])
}

// frameSender carries one capture's frames to the viewers.
type frameSender struct {
	s           *signalSession
	capt        screen.Capturer
	frameCount  int
	inputBounds image.Rectangle
	lastSample  time.Time
}

func (s *signalSession) streamFrames(capt screen.Capturer, frames <-chan *screen.Frame) {
	defer func() {
		if rec := recover(); rec != nil {
			log.Printf("[AgentStream] Recovered panic in frame sender: %v\n", rec)
		}
	}()
	fs := &frameSender{s: s, capt: capt}
	for frame := range frames {
		if !fs.send(frame) {
			return
		}
	}
}

// send delivers one frame, reporting false when the session is over.
func (f *frameSender) send(frame *screen.Frame) bool {
	s := f.s
	f.frameCount++
	if s.ctx.Err() != nil {
		return false
	}
	if !f.deliverable(frame) {
		return true
	}
	f.aimInput(frame)
	f.trackDisplay(frame)

	live, unconfirmed := s.connectedPeers()
	if len(live) > 0 {
		f.sendVideo(frame, live)
		if unconfirmed == 0 {
			// Every viewer is being served by WebRTC. The
			// JPEG path stops here: at 1080p, running both
			// for one frame is a VP8 encode plus a JPEG
			// encode inside a 33ms budget, and neither fits.
			s.relay.direct(s.safeWrite)
			return true
		}
		// Some viewer is not confirmed yet -- still
		// negotiating, or unable to decode this codec. It
		// gets JPEG, but at a third of the rate, so the
		// probation window costs bandwidth and a lower frame
		// rate rather than blowing the frame budget. A
		// viewer that never confirms simply stays here.
		if f.frameCount%3 != 0 {
			return true
		}
	}
	return f.sendJPEG(frame)
}

// deliverable reports whether the frame may leave the machine at all.
func (f *frameSender) deliverable(frame *screen.Frame) bool {
	if frame == nil || frame.Image == nil {
		return false
	}
	// Consent can be withdrawn mid-session. Capture keeps
	// running so a fresh Grant resumes at once, but no
	// frame leaves the machine while it is revoked.
	return !f.s.r.requireScreenView || f.s.r.Granted(PermissionScreenView)
}

// aimInput points the injector at the monitor being streamed. Bounds is that
// monitor in global coordinates, which the injector needs to aim at any
// monitor but the first; it changes when the viewer picks another one.
func (f *frameSender) aimInput(frame *screen.Frame) {
	bounds := frame.Bounds
	if bounds.Empty() {
		bounds = frame.Image.Bounds()
	}
	if bounds != f.inputBounds && f.s.r.injector != nil {
		f.s.r.injector.SetScreenBounds(bounds)
		f.inputBounds = bounds
	}
}

// trackDisplay records the monitor the frame came from and announces a
// change. A frame still buffered from a capture that has since been stopped
// or replaced must not overwrite what the current one reports.
func (f *frameSender) trackDisplay(frame *screen.Frame) {
	s := f.s
	s.stateMu.Lock()
	current := s.capturer == f.capt
	changed := current && frame.DisplayIndex != s.activeDisplay
	if current {
		s.activeDisplay = frame.DisplayIndex
	}
	s.stateMu.Unlock()
	if changed {
		s.announceDisplays()
	}
}

// connectedPeers returns the viewers reachable over WebRTC right now, and how
// many viewers have not yet shown they can decode what is being sent. A
// connected peer is not yet a served viewer.
func (s *signalSession) connectedPeers() (live []*webrtc.PeerSession, unconfirmed int) {
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	live = make([]*webrtc.PeerSession, 0, len(s.peers))
	for id, p := range s.peers {
		if !p.IsConnected() {
			unconfirmed++
			continue
		}
		live = append(live, p)
		if !s.videoConfirmed[id] {
			unconfirmed++
		}
	}
	return live, unconfirmed
}

// sendVideo writes the frame as VP8 over WebRTC. The encoder skips frames that
// carry no visual change, which is most of them on a desktop, and returns nil
// for those.
func (f *frameSender) sendVideo(frame *screen.Frame, live []*webrtc.PeerSession) {
	sample, err := f.s.videoEncoder.Encode(frame)
	if err != nil {
		log.Printf("[AgentStream] VP8 encode failed, falling back to WebSocket frames: %v\n", err)
		return
	}
	if len(sample) == 0 {
		return
	}
	now := time.Now()
	duration := 33 * time.Millisecond
	if !f.lastSample.IsZero() {
		duration = now.Sub(f.lastSample)
	}
	f.lastSample = now
	for _, p := range live {
		if err := p.WriteVideoSample(sample, duration); err != nil {
			log.Printf("[AgentStream] dropping a frame for one viewer: %v\n", err)
		}
	}
	if f.frameCount%150 == 1 {
		log.Printf("[AgentStream] VP8 frame #%d (%dx%d, %d bytes) to %d viewer(s)\n",
			f.frameCount, frame.Image.Bounds().Dx(), frame.Image.Bounds().Dy(), len(sample), len(live))
	}
}

// sendJPEG sends the frame over the WebSocket, reporting false once the
// socket is closed.
//
// This is the path when no WebRTC viewer is connected -- either negotiation
// has not finished yet or it failed. It keeps the session usable meanwhile,
// unless the consumer refused it, and never without saying so: the server can
// see these frames.
func (f *frameSender) sendJPEG(frame *screen.Frame) bool {
	s := f.s
	if !s.relay.relay(s.safeWrite) {
		return true
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, frame.Image, &jpeg.Options{Quality: 60}); err != nil {
		return true
	}
	b64 := base64.StdEncoding.EncodeToString(buf.Bytes())
	data, _ := json.Marshal(map[string]interface{}{
		"type":       "frame",
		"session_id": s.r.id,
		"data":       b64,
	})
	if err := s.safeWrite(data); err != nil {
		return false // WebSocket closed
	}
	if f.frameCount%30 == 1 {
		log.Printf("[AgentStream] Streaming live screen frame #%d (%dx%d, jpeg b64: %d bytes)\n", f.frameCount, frame.Image.Bounds().Dx(), frame.Image.Bounds().Dy(), len(b64))
	}
	return true
}
