// SPDX-License-Identifier: Apache-2.0
// Copyright (C) 2026 Fabrintek Engenharia Digital Ltda

package stream

import (
	"crypto/ed25519"
	"encoding/json"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/barahn/remotekit/clipboard"
	"github.com/barahn/remotekit/input"
	"github.com/barahn/remotekit/screen"
	"github.com/barahn/remotekit/webrtc"
)

// Runner serves the agent side of a remote session: it answers a viewer's
// WebRTC negotiation, streams the screen, and applies input, clipboard and
// file transfer -- each only as far as the person at the machine has consented
// (see Grant) and the consumer's opt-in checks allow.
//
// A Runner knows nothing of how its signalling arrives. Serve runs it over any
// SignalConn; package tunnel's AgentStreamRunner wraps one to run it over the
// control plane's WebSocket with an enrolled agent's credentials. Configure it
// before the first Serve.
type Runner struct {
	// id is the session ID viewers target; signKey, when set, signs the
	// answers and candidates sent to them. See Config.
	id      string
	signKey ed25519.PrivateKey
	// peerConfig is what each viewer's WebRTC connection is built with; see
	// Config.PeerConfig.
	peerConfig webrtc.PeerConfig

	injector input.Injector
	// clip replaces the system clipboard when set; tests use it so they do
	// not touch the clipboard of whoever runs them.
	clip clipboard.Manager
	// newCapturer replaces screen.NewCapturer when set, for the same reason.
	newCapturer func(screen.CaptureConfig) (screen.Capturer, error)
	// clock is Config.Clock; see now.
	clock func() time.Time
	// addCandidate replaces PeerSession.AddICECandidate when set, so a test
	// can see which of a viewer's candidates reach its peer.
	addCandidate func(*webrtc.PeerSession, string) error
	// handlers holds message types layered on top of the core session by a
	// consumer; see Handle.
	handlers map[string]MessageHandler

	// granted is what the person at the machine has consented to; see Grant.
	// warned remembers which refusals have been logged.
	// standing is what the consumer's own policy allows with nobody asked,
	// and what a close does not revoke; see SetStandingPermissions.
	consentMu sync.RWMutex
	granted   map[string]bool
	standing  map[string]bool
	warned    map[string]bool
	// permGen counts changes to what viewers may do, under consentMu; each
	// list sent to a viewer carries it, so a viewer can drop a list that
	// arrives after a newer one. See permissions.go.
	permGen uint64

	// viewerAuth, when set, restricts negotiation to signed viewers; see
	// RequireSignedViewers.
	viewerAuth *viewerAuth

	// requireScreenView, when set, withholds the screen until screen_view is
	// granted; see RequireScreenViewConsent.
	requireScreenView bool

	// requireDataChannel, when set, refuses user data over the signalling
	// socket; see RequireDataChannel.
	requireDataChannel bool

	// omitFilePathInReply, when set, returns only the base filename in file_saved
	// replies across the network; see OmitFilePathInReply.
	omitFilePathInReply bool

	// appID and desktopFile identify the requesting application to the
	// desktop portal (e.g. Wayland); see Config.AppID and Config.DesktopFile.
	appID       string
	desktopFile string

	// downloadDir, onFileOffer and onFileSaved govern received files; see
	// Config.DownloadDir and files.go.
	downloadDir string
	onFileOffer func(FileOffer) bool
	onFileSaved func(ReceivedFile)
	// onClipboardEvent hears every clipboard sync; see OnClipboardEvent.
	onClipboardEvent func(ClipboardEvent)
	clipStagingDir   string
	clipStagingMu    sync.RWMutex
	// outgoing holds SendFile's waiters by transfer ID, with the viewer
	// each file goes to; see agentfiles.go.
	outgoingMu sync.Mutex
	outgoing   map[string]outgoingFile

	// onViewer and sessions serve ViewerEvents and Disconnect; see
	// viewers.go.
	onViewer   func(ViewerEvent)
	sessionsMu sync.Mutex
	sessions   map[*sessionHook]struct{}

	// onCaptureUnavailable hears every failed capture start; see
	// OnCaptureUnavailable.
	onCaptureUnavailable func(CaptureUnavailable)

	// disableRelay and onRelayMode govern the JPEG fallback; see
	// DisableRelayFallback and OnRelayMode.
	disableRelay bool
	onRelayMode  func(active bool)
}

// Config is who a Runner is to the viewers it serves.
type Config struct {
	// ID is the session ID viewers address and sign their offers for
	// (webrtc.SignalMessage.TargetID). An enrolled agent uses its agent ID;
	// an on-demand session can use any ID the two ends agree on. Serve
	// refuses to run without one.
	ID string

	// SigningKey, when set, signs every answer and ICE candidate sent to a
	// viewer, so a viewer that knows the matching public key can tell they
	// came from this end and not from the transport in between. It is held
	// in memory only; where it comes from -- a device key file, a key
	// generated for one session -- is the caller's. Nil sends them unsigned.
	SigningKey ed25519.PrivateKey

	// PeerConfig is the ICE configuration -- STUN and TURN servers -- every
	// viewer's WebRTC connection is built with. Nil means
	// webrtc.DefaultPeerConfig(), which configures no ICE servers (host candidates
	// only, working on a LAN and failing behind most NATs). A deployment operating
	// across NATs or firewalls must provide explicit STUN or TURN servers.
	PeerConfig *webrtc.PeerConfig

	// DownloadDir is where files a viewer sends are saved; it is created if
	// it does not exist. Empty means the system's temporary directory. A
	// received file never replaces one already there: it gets a numbered
	// name instead. See also OnFileOffer and OnFileSaved.
	DownloadDir string

	// RequireDataChannel, when set, refuses user data (input, clipboard, files)
	// arriving over the signalling socket, enforcing that all user interactions
	// travel strictly over end-to-end encrypted WebRTC DataChannels.
	RequireDataChannel bool

	// OmitFilePathInReply, when set, sends only the base filename in file_saved
	// replies to remote viewers, preventing disclosure of internal host filesystem
	// paths (CWE-200).
	OmitFilePathInReply bool

	// AppID identifies the requesting application to desktop portals (e.g. Wayland),
	// so consent prompts display the application name and icon instead of an anonymous
	// title.
	AppID string

	// DesktopFile is the content of or filesystem path to a .desktop file, installed
	// in the user's applications directory when necessary so portals can read its
	// metadata.
	DesktopFile string

	// Clock is the time signed signals are issued at and checked against;
	// nil means time.Now. Signals allow webrtc.SignalClockSkew between the
	// two ends' clocks, so a caller that can learn a time both ends trust,
	// such as their server's, gives it here.
	Clock func() time.Time
}

// New returns a Runner for cfg, with input injection for this platform when
// there is one. Everything the Runner gates is denied until granted.
func New(cfg Config) *Runner {
	r := &Runner{}
	r.Init(cfg)
	return r
}

// Init configures r as New does. It is for a type that embeds a Runner by
// value, so that the type's zero value stays usable for consent; anyone else
// should call New. Call it once, before the first Serve.
//
// A zero Runner that is never initialised can still Grant, Revoke and report
// Granted, but has no ID, so Serve refuses it, and no input injector.
func (r *Runner) Init(cfg Config) {
	r.id = cfg.ID
	r.signKey = cfg.SigningKey
	r.downloadDir = cfg.DownloadDir
	r.requireDataChannel = cfg.RequireDataChannel
	r.omitFilePathInReply = cfg.OmitFilePathInReply
	r.appID = cfg.AppID
	r.desktopFile = cfg.DesktopFile
	r.clock = cfg.Clock
	r.peerConfig = webrtc.DefaultPeerConfig()
	if cfg.PeerConfig != nil {
		r.peerConfig = *cfg.PeerConfig
		r.peerConfig.ICEServers = append([]string(nil), cfg.PeerConfig.ICEServers...)
	}
	r.injector, _ = input.NewInjector()
}

// ID returns the session ID the runner was configured with.
func (r *Runner) ID() string { return r.id }

// captureConfig returns a screen.CaptureConfig pre-populated with runner settings.
func (r *Runner) captureConfig() screen.CaptureConfig {
	cfg := screen.DefaultConfig()
	cfg.AppID = r.appID
	cfg.DesktopFile = r.desktopFile
	return cfg
}

// logSafe strips line breaks from a value that came off the wire before it
// is logged. viewer_id is chosen by whoever is on the other end of the
// signalling socket; logged as is, a "\n" in it would forge log lines.
// Numbers and booleans decoded from a message go through it too, formatted
// first: they cannot carry a line break, but CodeQL's log-injection query
// cannot tell, and one rule for every peer-supplied value is easier to keep.
func logSafe(s string) string {
	s = strings.ReplaceAll(s, "\n", "")
	return strings.ReplaceAll(s, "\r", "")
}

// signalTTL is how long a signed answer or candidate stays valid. Negotiation
// finishes in seconds; the margin covers a slow relay and clock skew without
// leaving a long replay window.
const signalTTL = 2 * time.Minute

// encodeSignal encodes an outgoing answer or candidate for one viewer.
//
// With a key, the message is signed with webrtc.SignalMessage.Sign, so a
// viewer that knows the agent's public key can tell the SDP and candidates
// came from the agent and not from the relay in between. The viewer is put in
// TargetID, which the signature covers, so a message signed for one viewer
// cannot be replayed to another. viewer_id is still set alongside it, since
// that is what the server routes on.
//
// offerID, when the viewer's offer carried one, is echoed on its answer and
// on each of its candidates, so a viewer that offered more than once can tell
// which offer an answer or a candidate is for.
// It is not covered by the signature: whoever can rewrite it could only make
// the viewer drop a genuine answer, which dropping the message achieves too.
func encodeSignal(m webrtc.SignalMessage, viewerID, offerID string, key ed25519.PrivateKey, now time.Time) ([]byte, error) {
	if key != nil {
		m.TargetID = viewerID
		if err := m.Sign(key, now, signalTTL); err != nil {
			return nil, err
		}
	}
	data, err := m.Encode()
	if err != nil {
		return nil, err
	}
	var fields map[string]interface{}
	if err := json.Unmarshal(data, &fields); err != nil {
		return nil, err
	}
	fields["viewer_id"] = viewerID
	if offerID != "" {
		fields["offer_id"] = offerID
	}
	return json.Marshal(fields)
}

// ClipStagingDir returns the path to the temporary staging directory
// used for clipboard file transfers during this session, if any.
func (r *Runner) ClipStagingDir() string {
	r.clipStagingMu.RLock()
	defer r.clipStagingMu.RUnlock()
	return r.clipStagingDir
}

// boolPayload reads a boolean field from a decoded JSON signal payload, defaulting to false.
func boolPayload(payload map[string]interface{}, key string) bool {
	v, _ := payload[key].(bool)
	return v
}

func (r *Runner) handleInputPayload(payload map[string]interface{}) {
	if !r.allow(PermissionRemoteControl, "input") {
		return
	}
	evtType, _ := payload["type"].(string)

	switch evtType {
	case "mousemove", "mouse_move":
		x, _ := payload["x"].(float64)
		y, _ := payload["y"].(float64)
		if r.injector != nil {
			_ = r.injector.MoveMouse(x, y)
		}

	case "mousedown", "mouse_down":
		x, _ := payload["x"].(float64)
		y, _ := payload["y"].(float64)
		btn, _ := payload["button"].(float64)
		if r.injector != nil {
			_ = r.injector.MouseDown(input.MouseButton(btn), x, y)
		}

	case "mouseup", "mouse_up":
		x, _ := payload["x"].(float64)
		y, _ := payload["y"].(float64)
		btn, _ := payload["button"].(float64)
		if r.injector != nil {
			_ = r.injector.MouseUp(input.MouseButton(btn), x, y)
		}

	case "wheel", "scroll":
		x, _ := payload["x"].(float64)
		y, _ := payload["y"].(float64)
		deltaX, _ := payload["deltaX"].(float64)
		deltaY, _ := payload["deltaY"].(float64)
		if r.injector != nil {
			_ = r.injector.Scroll(deltaX, deltaY, x, y)
		}

	case "keydown", "key_down":
		key, _ := payload["key"].(string)
		code, _ := payload["code"].(string)
		if r.injector != nil {
			_ = r.injector.KeyDown(input.KeyboardEvent{
				Key: key, Code: code,
				Ctrl:  boolPayload(payload, "ctrl"),
				Alt:   boolPayload(payload, "alt"),
				Shift: boolPayload(payload, "shift"),
				Meta:  boolPayload(payload, "meta"),
			})
		}

	case "keyup", "key_up":
		key, _ := payload["key"].(string)
		code, _ := payload["code"].(string)
		if r.injector != nil {
			_ = r.injector.KeyUp(input.KeyboardEvent{
				Key: key, Code: code,
				Ctrl:  boolPayload(payload, "ctrl"),
				Alt:   boolPayload(payload, "alt"),
				Shift: boolPayload(payload, "shift"),
				Meta:  boolPayload(payload, "meta"),
			})
		}
	}
}

// now is the time signed signals are issued at and checked against.
func (r *Runner) now() time.Time {
	if r.clock != nil {
		return r.clock()
	}
	return time.Now()
}

// applyCandidate adds a viewer's candidate to its peer.
func (r *Runner) applyCandidate(peer *webrtc.PeerSession, cand string) error {
	if r.addCandidate != nil {
		return r.addCandidate(peer, cand)
	}
	return peer.AddICECandidate(cand)
}

// olderOffer reports whether offer a came before offer b. A viewer numbers
// its offers 1, 2, 3...; IDs that are not numbers, or missing, say nothing
// about order.
func olderOffer(a, b string) bool {
	x, errA := strconv.Atoi(a)
	y, errB := strconv.Atoi(b)
	return errA == nil && errB == nil && x < y
}
