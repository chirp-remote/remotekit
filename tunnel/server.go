// SPDX-License-Identifier: Apache-2.0
// Copyright (C) 2026 Fabrintek Engenharia Digital Ltda

package tunnel

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/barahn/remotekit/heartbeat"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/hashicorp/yamux"
)

var upgrader = websocket.Upgrader{
	ReadBufferSize:  1024 * 64,
	WriteBufferSize: 1024 * 64,
}

type TunnelServer struct {
	// TokenOnlyUntil, when set, is when agents without an Ed25519 device key
	// stop being accepted. Until then -- and indefinitely if it is left zero
	// -- they enrol and connect on their token alone, and each time is logged
	// so they can be found and re-enrolled with EnrollWithDeviceKey. From that
	// time on, enrolment without a device key is refused, and so is a
	// connection from an agent that has none.
	//
	// It also covers an agent whose registered key is Ed25519 but which sends
	// no proof at all -- one enrolled with plain Enroll before device keys
	// existed, which has no key file to sign with. Until the deadline it too
	// is accepted on its token and logged. A proof that is sent but wrong,
	// stale or replayed is refused whatever the date, and so is any enrolment
	// that offers a device key without a valid key proof.
	TokenOnlyUntil time.Time

	// replay refuses a connect proof presented a second time.
	replay ReplayCache

	store      AgentStore
	sessions   map[string]*yamux.Session
	sessionsMu sync.RWMutex
	chirpMon   *heartbeat.ServerMonitor
}

func NewTunnelServer(store AgentStore) *TunnelServer {
	ts := &TunnelServer{
		store:    store,
		sessions: make(map[string]*yamux.Session),
	}
	ts.chirpMon = heartbeat.NewServerMonitor(3, func(ctx context.Context, agentID string) error {
		return store.SetAgentOffline(ctx, agentID)
	})

	// Background ticker to automatically mark stale agents offline every 10 seconds
	go func() {
		ticker := time.NewTicker(10 * time.Second)
		for range ticker.C {
			cutoff := time.Now().UTC().Add(-30 * time.Second)
			_ = store.CleanStaleAgents(context.Background(), cutoff)
		}
	}()

	return ts
}

// wsConnAdapter adapts a gorilla websocket to a net.Conn interface for yamux.
type wsConnAdapter struct {
	*websocket.Conn
	r io.Reader
}

func (w *wsConnAdapter) Read(b []byte) (int, error) {
	for {
		if w.r != nil {
			n, err := w.r.Read(b)
			if err == io.EOF {
				w.r = nil
			} else {
				return n, err
			}
		}
		_, r, err := w.NextReader()
		if err != nil {
			return 0, err
		}
		w.r = r
	}
}

func (w *wsConnAdapter) Write(b []byte) (int, error) {
	err := w.WriteMessage(websocket.BinaryMessage, b)
	if err != nil {
		return 0, err
	}
	return len(b), nil
}

func (w *wsConnAdapter) SetDeadline(t time.Time) error {
	_ = w.SetReadDeadline(t)
	return w.SetWriteDeadline(t)
}

// httpError is a refusal to send to the caller as a plain-text HTTP error.
type httpError struct {
	status int
	msg    string
}

func (e *httpError) Error() string { return e.msg }

func (e *httpError) write(w http.ResponseWriter) { http.Error(w, e.msg, e.status) }

// pairingRequest is what an agent sends to redeem a pairing code.
type pairingRequest struct {
	PairingCode string `json:"pairing_code"`
	Hostname    string `json:"hostname"`
	OS          string `json:"os"`
	Arch        string `json:"arch"`
	PublicKey   string `json:"public_key"`
	KeyProof    string `json:"key_proof"`
}

// HandlePairing handles one-time pairing requests from agents.
func (ts *TunnelServer) HandlePairing(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req pairingRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request payload", http.StatusBadRequest)
		return
	}

	resp, herr := ts.enrol(r.Context(), req)
	if herr != nil {
		herr.write(w)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(resp)
}

// enrol redeems the pairing code and registers the agent, returning the
// credentials to send back.
func (ts *TunnelServer) enrol(ctx context.Context, req pairingRequest) (map[string]interface{}, *httpError) {
	pc, herr := ts.redeemablePairingCode(ctx, req)
	if herr != nil {
		return nil, herr
	}
	if err := ts.store.MarkPairingCodeUsed(ctx, pc.ID); err != nil {
		return nil, &httpError{http.StatusInternalServerError, "Failed to redeem pairing code"}
	}

	if _, ok := ParseDevicePublicKey(req.PublicKey); !ok {
		log.Printf("[Tunnel] enrolling %q without an Ed25519 device key; token-only authentication allowed %s", req.Hostname, ts.tokenOnlyDeadline())
	}

	agent := AgentRegistration{
		ID:            uuid.New().String(),
		Hostname:      req.Hostname,
		OS:            req.OS,
		Arch:          req.Arch,
		PublicKey:     req.PublicKey,
		PairingCodeID: pc.ID,
	}

	// The reconnection credential is random, and only its hash is stored.
	//
	// It used to be derived from the agent id and its public key, both of
	// which the server itself hands out, so anyone holding them could mint the
	// token and connect as that agent. The derivation also called
	// sha256.New().Sum(data), which appends the digest to data rather than
	// hashing it, so the "hash" was the plaintext with a constant suffix.
	credToken, err := newAgentToken()
	if err != nil {
		return nil, &httpError{http.StatusInternalServerError, "Failed to issue agent credential"}
	}
	agent.TokenHash = HashCredential(credToken)

	if err := ts.store.CreateAgent(ctx, agent); err != nil {
		return nil, &httpError{http.StatusInternalServerError, "Failed to register agent"}
	}

	return map[string]interface{}{
		"agent_id":      agent.ID,
		"agent_token":   credToken,
		"server_status": "enrolled",
	}, nil
}

// redeemablePairingCode finds the code and checks it can be used with the
// request's key, without redeeming it.
func (ts *TunnelServer) redeemablePairingCode(ctx context.Context, req pairingRequest) (PairingCode, *httpError) {
	pc, err := ts.store.GetPairingCodeByHash(ctx, HashCredential(req.PairingCode))
	if err != nil || pc.Used || time.Now().After(pc.ExpiresAt) {
		return PairingCode{}, &httpError{http.StatusUnauthorized, "Invalid, expired, or already used pairing code"}
	}
	// Checked before the code is redeemed, so a request that cannot use the
	// code does not burn it for the device it was meant for.
	if err := ts.checkEnrolKey(pc, req.PairingCode, req.PublicKey, req.KeyProof, time.Now()); err != nil {
		return PairingCode{}, &httpError{http.StatusUnauthorized, "Device key refused: " + err.Error()}
	}
	return pc, nil
}

// HandleConnect upgrades outbound agent WebSocket connection to a multiplexed Yamux session.
func (ts *TunnelServer) HandleConnect(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	agent, herr := ts.authenticateAgent(r)
	if herr != nil {
		herr.write(w)
		return
	}
	agentID := r.Header.Get("X-Barahn-Agent-ID")
	ts.updateAgentInfo(ctx, agentID, agent, r)

	ws, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}

	conn := &wsConnAdapter{Conn: ws}
	session, err := yamux.Server(conn, DefaultYamuxConfig())
	if err != nil {
		_ = ws.Close()
		return
	}

	ts.sessionsMu.Lock()
	ts.sessions[agentID] = session
	ts.sessionsMu.Unlock()

	_ = ts.store.SetAgentOnline(ctx, agentID)

	// Keep-alive stream loop
	go ts.handleAgentControlStream(ctx, agentID, session)
}

// authenticateAgent checks the connect headers: the agent's token, then its
// device proof.
func (ts *TunnelServer) authenticateAgent(r *http.Request) (AgentIdentity, *httpError) {
	agentID := r.Header.Get("X-Barahn-Agent-ID")
	agentToken := r.Header.Get("X-Barahn-Agent-Token")
	if agentID == "" || agentToken == "" {
		return AgentIdentity{}, &httpError{http.StatusUnauthorized, "Missing agent authentication headers"}
	}

	agent, err := ts.store.GetAgentByID(r.Context(), agentID)
	if err != nil {
		return AgentIdentity{}, &httpError{http.StatusUnauthorized, "Agent not found"}
	}

	// An agent with no stored hash predates the random credential and must
	// re-enrol; it must not fall through to a comparison that could match.
	if agent.TokenHash == "" ||
		subtle.ConstantTimeCompare([]byte(HashCredential(agentToken)), []byte(agent.TokenHash)) != 1 {
		return AgentIdentity{}, &httpError{http.StatusUnauthorized, "Invalid agent token"}
	}

	if err := ts.checkDeviceProof(agent, r); err != nil {
		return AgentIdentity{}, &httpError{http.StatusUnauthorized, "Invalid device proof"}
	}
	return agent, nil
}

// updateAgentInfo records the OS, hostname and architecture the agent
// reported, where they were provided and differ from what is stored.
func (ts *TunnelServer) updateAgentInfo(ctx context.Context, agentID string, agent AgentIdentity, r *http.Request) {
	agentOS := r.Header.Get("X-Barahn-Agent-OS")
	agentHostname := r.Header.Get("X-Barahn-Agent-Hostname")
	agentArch := r.Header.Get("X-Barahn-Agent-Arch")
	if agentOS == "" && agentHostname == "" && agentArch == "" {
		return
	}
	_ = ts.store.UpdateAgentInfo(ctx, agentID,
		valueOr(agentHostname, agent.Hostname),
		valueOr(agentOS, agent.OS),
		valueOr(agentArch, agent.Arch))
}

// valueOr returns v, or fallback when v is empty.
func valueOr(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}

func (ts *TunnelServer) handleAgentControlStream(ctx context.Context, agentID string, session *yamux.Session) {
	defer func() {
		ts.sessionsMu.Lock()
		delete(ts.sessions, agentID)
		ts.sessionsMu.Unlock()
		_ = session.Close()
		_ = ts.store.SetAgentOffline(context.Background(), agentID)
	}()

	for {
		stream, err := session.AcceptStream()
		if err != nil {
			return
		}

		go func(s *yamux.Stream) { // #nosec G118 -- stream handling goroutine
			defer func() { _ = s.Close() }()
			var msg heartbeat.ChirpMessage
			if err := json.NewDecoder(s).Decode(&msg); err == nil {
				now := time.Now().UTC()
				_ = ts.store.RecordAgentChirp(context.Background(), agentID, now)
			}
		}(stream)
	}
}

func (ts *TunnelServer) IsSessionConnected(agentID string) bool {
	ts.sessionsMu.RLock()
	defer ts.sessionsMu.RUnlock()
	sess, ok := ts.sessions[agentID]
	return ok && sess != nil && !sess.IsClosed()
}

// OpenReverseStream opens a reverse stream over Yamux session to an agent's target port (e.g. 22).
func (ts *TunnelServer) OpenReverseStream(agentID string, targetPort int) (net.Conn, error) {
	ts.sessionsMu.RLock()
	session, ok := ts.sessions[agentID]
	ts.sessionsMu.RUnlock()

	if !ok || session.IsClosed() {
		return nil, errors.New("agent session offline or not connected")
	}

	stream, err := session.OpenStream()
	if err != nil {
		return nil, fmt.Errorf("failed to open reverse yamux stream: %w", err)
	}

	// Write target port header
	portMsg := fmt.Sprintf("%d\n", targetPort)
	if _, err := stream.Write([]byte(portMsg)); err != nil {
		_ = stream.Close()
		return nil, fmt.Errorf("failed to write target port to reverse stream: %w", err)
	}

	return stream, nil
}

// checkDeviceProof holds an agent with a registered device key to the proof
// of possession sent in the connect headers. An agent without a key, or with
// one but sending no proof, is accepted on its token until TokenOnlyUntil.
func (ts *TunnelServer) checkDeviceProof(agent AgentIdentity, r *http.Request) error {
	now := time.Now()
	pub, ok := ParseDevicePublicKey(agent.PublicKey)
	if !ok {
		if !ts.tokenOnlyAllowed(now) {
			return ErrDeviceKeyRequired
		}
		log.Printf("[Tunnel] agent %s has no device key; accepting on token alone, %s", agent.ID, ts.tokenOnlyDeadline())
		return nil
	}
	err := VerifyConnect(pub, AudienceTunnel, agent.ID, ConnectProofFromHeader(r.Header), now, &ts.replay)
	if errors.Is(err, ErrConnectSigMissing) && ts.tokenOnlyAllowed(now) {
		log.Printf("[Tunnel] agent %s has a device key but sent no proof; accepting on token alone, %s", agent.ID, ts.tokenOnlyDeadline())
		return nil
	}
	return err
}

// checkEnrolKey decides whether an enrolment may redeem pc with publicKey.
//
// A device key must come with keyProof, its signature over the pairing code,
// so the key is held by whoever redeems the code rather than copied from
// somewhere. A code issued for a particular key (PairingCode.DevicePublicKey)
// is redeemable only with that key, which makes an intercepted code useless
// to anyone else. Without a device key, enrolment is allowed only until
// TokenOnlyUntil.
func (ts *TunnelServer) checkEnrolKey(pc PairingCode, pairingCode, publicKey, keyProof string, now time.Time) error {
	pub, keyed := ParseDevicePublicKey(publicKey)
	if pc.DevicePublicKey != "" {
		want, ok := ParseDevicePublicKey(pc.DevicePublicKey)
		if !ok || !keyed || !want.Equal(pub) {
			return ErrEnrolKeyMismatch
		}
	}
	if !keyed {
		if !ts.tokenOnlyAllowed(now) {
			return ErrDeviceKeyRequired
		}
		return nil
	}
	return verifyEnrolProof(pub, pairingCode, keyProof)
}

func (ts *TunnelServer) tokenOnlyAllowed(now time.Time) bool {
	return ts.TokenOnlyUntil.IsZero() || now.Before(ts.TokenOnlyUntil)
}

// tokenOnlyDeadline describes TokenOnlyUntil for the log.
func (ts *TunnelServer) tokenOnlyDeadline() string {
	if ts.TokenOnlyUntil.IsZero() {
		return "no deadline set (TokenOnlyUntil)"
	}
	return "until " + ts.TokenOnlyUntil.Format(time.RFC3339)
}
