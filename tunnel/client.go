// SPDX-License-Identifier: Apache-2.0
// Copyright (C) 2026 Fabrintek Engenharia Digital Ltda

package tunnel

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/barahn/remotekit/heartbeat"
	"github.com/barahn/remotekit/internal/pathtrust"
	"github.com/barahn/remotekit/osinfo"
	"github.com/hashicorp/yamux"
)

type AgentCredentials struct {
	AgentID    string `json:"agent_id"`
	AgentToken string `json:"agent_token"`
	ServerAddr string `json:"server_addr"`
	// ServerKeyPin is the SHA-256 of the public key the server presented at
	// enrolment, recorded when enrolment ran over TLS. When CA verification
	// is off, the agent talks only to a server holding that key; with it on,
	// the CA decides and the pin is not consulted. Empty for plain-HTTP
	// servers and for credentials written before pinning existed.
	ServerKeyPin string `json:"server_key_pin,omitempty"`
	// DeviceKeyPath is where the agent's device key lives, set by
	// EnrollWithDeviceKey. When set, every connection carries a proof that
	// the agent holds that key. Empty for agents enrolled without one, which
	// authenticate with the token alone.
	DeviceKeyPath string `json:"device_key_path,omitempty"`
}

type TunnelClient struct {
	credsPath          string
	insecureSkipVerify bool

	// OnStatusChange, if set, is invoked whenever the tunnel's live connection
	// state changes: true right after the WebSocket/Yamux session is established,
	// false whenever Connect returns (error or clean shutdown). Callers use this
	// to drive UI indicators (e.g. the desktop tray icon) with the real connection
	// state instead of an assumed/static value.
	OnStatusChange func(connected bool)

	// AllowedReversePorts lists the local ports a reverse stream may reach.
	// Anything else is refused, and an empty list refuses everything.
	//
	// The port arrives from the server, so without this list whoever controls
	// the server -- or impersonates it -- could reach any service bound to
	// this host's loopback, which is exactly where services that trust local
	// callers live. Name the ports you mean to expose, typically just 22.
	AllowedReversePorts []int

	// ConsentReverseStream, if set, is asked before every reverse stream that
	// AllowedReversePorts already permits, and the stream is opened only if it
	// returns true. It is called on the stream's own goroutine, so it may
	// block -- to show a prompt, say -- but must be safe for concurrent use.
	//
	// AllowedReversePorts is the administrator's policy: which services this
	// host exposes at all. ConsentReverseStream is the person at the machine:
	// whether one is opened right now. Leave it nil where nobody is there to
	// ask, as on an unattended fleet host; the allowlist alone then decides,
	// as before. Where somebody is, wire it to the session's consent, for
	// example
	//
	//	tc.ConsentReverseStream = func(int) bool {
	//		return runner.Granted(tunnel.PermissionReverseStream)
	//	}
	//
	// so a reverse stream is refused until the user grants it and again as
	// soon as the session ends, since Revoke runs then.
	ConsentReverseStream func(port int) bool
}

// ErrPortNotPermitted is returned for a reverse stream to a port that
// AllowedReversePorts does not list.
var ErrPortNotPermitted = errors.New("tunnel: reverse stream port not permitted")

// ErrReverseStreamNotConsented is returned for a reverse stream that
// ConsentReverseStream declined.
var ErrReverseStreamNotConsented = errors.New("tunnel: reverse stream not consented to")

// checkReversePort decides whether a reverse stream may dial port: the
// allowlist first, then consent. Consent is not asked about a port the
// allowlist refuses, so a server cannot use refused ports to prompt the user.
func (tc *TunnelClient) checkReversePort(port int) error {
	allowed := false
	for _, p := range tc.AllowedReversePorts {
		if p == port {
			allowed = true
			break
		}
	}
	if !allowed {
		return fmt.Errorf("%w: %d", ErrPortNotPermitted, port)
	}
	if tc.ConsentReverseStream != nil && !tc.ConsentReverseStream(port) {
		return fmt.Errorf("%w: %d", ErrReverseStreamNotConsented, port)
	}
	return nil
}

func NewTunnelClient(credsPath string, insecureSkipVerify bool) *TunnelClient {
	if credsPath == "" {
		credsPath = "/etc/barahn/agent.pem" // #nosec G101 -- default path, not secret
	}
	if !insecureSkipVerify && os.Getenv("BARAHN_INSECURE_SKIP_VERIFY") == "true" {
		insecureSkipVerify = true
	}
	return &TunnelClient{
		credsPath:          credsPath,
		insecureSkipVerify: insecureSkipVerify,
	}
}

// Enroll performs single-use pairing exchange with the server and writes credentials to credsPath (/etc/barahn/agent.pem).
//
// pubKey is sent as given, with no proof of possession, so a server refuses it
// if it is an Ed25519 key: an agent with a device key enrols through
// EnrollWithDeviceKey. Anything else enrols the agent without a device key,
// which a server accepts until its TokenOnlyUntil, if it sets one.
func Enroll(serverAddr, pairingCode, hostname, osName, arch, pubKey, savePath string, insecureSkipVerify bool) (*AgentCredentials, error) {
	return enroll(enrollRequest{
		serverAddr: serverAddr, pairingCode: pairingCode, hostname: hostname, osName: osName, arch: arch,
		pubKey: pubKey, savePath: savePath, insecureSkipVerify: insecureSkipVerify,
	})
}

// enrollRequest is what a pairing exchange sends and where it saves the result.
type enrollRequest struct {
	serverAddr         string
	pairingCode        string
	hostname           string
	osName             string
	arch               string
	pubKey             string
	keyProof           string // the device key's proof of possession; empty without one
	savePath           string
	insecureSkipVerify bool
}

// enroll is Enroll with the device key's proof of possession, which only
// EnrollWithDeviceKey can produce.
func enroll(req enrollRequest) (*AgentCredentials, error) {
	if req.savePath == "" {
		req.savePath = "/etc/barahn/agent.pem"
	}
	if !req.insecureSkipVerify && os.Getenv("BARAHN_INSECURE_SKIP_VERIFY") == "true" {
		req.insecureSkipVerify = true
	}

	pairURL, err := pairingURL(req.serverAddr)
	if err != nil {
		return nil, err
	}
	creds, err := postPairing(pairURL, req)
	if err != nil {
		return nil, err
	}
	if err := saveCredentials(req.savePath, creds); err != nil {
		return nil, fmt.Errorf("failed to save agent credentials to %s: %w", req.savePath, err)
	}
	return creds, nil
}

// pairingURL validates the server address and returns the pairing endpoint.
func pairingURL(serverAddr string) (string, error) {
	parsedURL, err := url.ParseRequestURI(serverAddr)
	if err != nil {
		return "", fmt.Errorf("invalid server address: %w", err)
	}
	if parsedURL.Scheme != "http" && parsedURL.Scheme != "https" {
		return "", fmt.Errorf("invalid server address scheme: must be http or https")
	}
	if parsedURL.Host == "" {
		return "", fmt.Errorf("invalid server address host: host cannot be empty")
	}
	if err := ValidateServerAddr(serverAddr); err != nil {
		return "", err
	}
	return parsedURL.JoinPath("tunnel", "pair").String(), nil
}

// postPairing redeems the pairing code at pairURL and returns the credentials
// the server issued.
func postPairing(pairURL string, req enrollRequest) (*AgentCredentials, error) {
	payload := map[string]string{
		"pairing_code": req.pairingCode,
		"hostname":     req.hostname,
		"os":           req.osName,
		"arch":         req.arch,
		"public_key":   req.pubKey,
	}
	if req.keyProof != "" {
		payload["key_proof"] = req.keyProof
	}
	bodyBytes, _ := json.Marshal(payload)

	httpClient := &http.Client{Timeout: 10 * time.Second}
	if cfg := clientTLSConfig("", req.insecureSkipVerify); cfg != nil {
		httpClient.Transport = &http.Transport{TLSClientConfig: cfg}
	}

	// #nosec G107 -- serverAddr is provided by the agent administrator during enrollment, not an untrusted user
	// nosemgrep: go.lang.security.audit.ssrf.ssrf
	resp, err := httpClient.Post(pairURL, "application/json", bytes.NewBuffer(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("failed to send pairing request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("pairing failed (status %d): %s", resp.StatusCode, string(respBody))
	}

	var creds AgentCredentials
	if err := json.NewDecoder(resp.Body).Decode(&creds); err != nil {
		return nil, fmt.Errorf("failed to decode credentials response: %w", err)
	}

	creds.ServerAddr = req.serverAddr
	// Trust on first use: whatever key the server just proved it holds is
	// the only one this agent will accept from now on when CA verification
	// is off. It is recorded either way, so turning skip-verify on later
	// narrows trust to this key instead of dropping it altogether. Enrolment
	// is the one connection that cannot be pinned, which is why it is also
	// the one that redeems a single-use pairing code.
	if resp.TLS != nil && len(resp.TLS.PeerCertificates) > 0 {
		creds.ServerKeyPin = ServerKeyPin(resp.TLS.PeerCertificates[0])
	}
	return &creds, nil
}

// EnrollWithDeviceKey is Enroll with a device key: it loads the key at
// keyPath, generating one if the file does not exist, sends its public half
// as the agent's public key, and records keyPath in the saved credentials so
// every later connection proves possession of it.
//
// Re-enrolling reuses an existing key file rather than replacing it, so the
// identity survives a fresh pairing code.
func EnrollWithDeviceKey(serverAddr, pairingCode, hostname, osName, arch, keyPath, savePath string, insecureSkipVerify bool) (*AgentCredentials, error) {
	priv, err := LoadOrCreateDeviceKey(keyPath)
	if err != nil {
		return nil, fmt.Errorf("device key: %w", err)
	}
	pub, _ := priv.Public().(ed25519.PublicKey)
	creds, err := enroll(enrollRequest{
		serverAddr: serverAddr, pairingCode: pairingCode, hostname: hostname, osName: osName, arch: arch,
		pubKey: EncodeDevicePublicKey(pub), keyProof: signEnrol(priv, pairingCode),
		savePath: savePath, insecureSkipVerify: insecureSkipVerify,
	})
	if err != nil {
		return nil, err
	}
	if savePath == "" {
		savePath = "/etc/barahn/agent.pem"
	}
	creds.DeviceKeyPath = keyPath
	if err := saveCredentials(savePath, creds); err != nil {
		return nil, fmt.Errorf("failed to save agent credentials to %s: %w", savePath, err)
	}
	return creds, nil
}

// ErrInsecureServerAddr is returned for a control-plane address that would
// carry the pairing code, agent token or session data in cleartext.
var ErrInsecureServerAddr = errors.New("tunnel: insecure server address: https is required for non-loopback hosts")

// ValidateServerAddr reports whether addr may be used as the control-plane
// address. https is always accepted; plain http is accepted only when the host
// is a loopback address (localhost, 127.0.0.0/8 or ::1), where traffic does not
// leave the machine. Any other scheme or an empty host is refused.
func ValidateServerAddr(addr string) error {
	u, err := url.ParseRequestURI(addr)
	if err != nil {
		return fmt.Errorf("invalid server address: %w", err)
	}
	if u.Hostname() == "" {
		return fmt.Errorf("invalid server address host: host cannot be empty")
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return nil
	case "http":
		if isLoopbackHost(strings.ToLower(u.Hostname())) {
			return nil
		}
		return ErrInsecureServerAddr
	default:
		return fmt.Errorf("invalid server address scheme: must be http or https")
	}
}

// isLoopbackHost reports whether host (lower-case) never leaves the machine.
func isLoopbackHost(host string) bool {
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func saveCredentials(path string, creds *AgentCredentials) error {
	cleanPath := filepath.Clean(path)
	dir := filepath.Dir(cleanPath)
	if err := os.MkdirAll(dir, 0750); err != nil {
		return err
	}

	data, err := json.MarshalIndent(creds, "", "  ")
	if err != nil {
		return err
	}

	return os.WriteFile(cleanPath, data, 0600)
}

func LoadCredentials(path string) (*AgentCredentials, error) {
	if strings.Contains(path, "..") {
		return nil, fmt.Errorf("invalid credential path: path traversal detected")
	}

	cleanPath := filepath.Clean(path)
	// When running as root, refuse credentials that a local user could have
	// planted or altered (non-root owner, group/world-writable file or
	// ancestor directory, symlinked file).
	data, err := pathtrust.ReadFile(cleanPath)
	if err != nil {
		return nil, err
	}

	var creds AgentCredentials
	if err := json.Unmarshal(data, &creds); err != nil {
		return nil, err
	}
	if err := ValidateServerAddr(creds.ServerAddr); err != nil {
		return nil, fmt.Errorf("refusing credentials in %s: %w", cleanPath, err)
	}

	return &creds, nil
}

// tunnelWSURL turns the control plane's http(s) address into its tunnel
// WebSocket endpoint.
func tunnelWSURL(serverAddr string) string {
	wsURL := serverAddr
	if strings.HasPrefix(wsURL, "https://") {
		wsURL = "wss" + wsURL[5:]
	} else if strings.HasPrefix(wsURL, "http://") {
		wsURL = "ws" + wsURL[4:]
	}
	return strings.TrimSuffix(wsURL, "/") + "/tunnel/connect"
}

// connectHeaders is how the agent introduces itself when it dials.
func connectHeaders(creds *AgentCredentials) (http.Header, error) {
	header := http.Header{}
	header.Set("X-Barahn-Agent-ID", creds.AgentID)
	header.Set("X-Barahn-Agent-Token", creds.AgentToken)
	if err := connectProofHeaders(header, creds, AudienceTunnel, time.Now()); err != nil {
		return nil, err
	}

	sysInfo := osinfo.Detect()
	header.Set("X-Barahn-Agent-OS", sysInfo.Formatted)
	header.Set("X-Barahn-Agent-Arch", runtime.GOARCH)
	if hostname, err := os.Hostname(); err == nil && hostname != "" {
		header.Set("X-Barahn-Agent-Hostname", hostname)
	}
	return header, nil
}

// Connect connects outbound over WebSocket/TLS 1.3 to the control plane, initializes Yamux, and accepts reverse streams.
func (tc *TunnelClient) Connect(ctx context.Context, creds *AgentCredentials) error {
	if err := ValidateServerAddr(creds.ServerAddr); err != nil {
		return err
	}
	header, err := connectHeaders(creds)
	if err != nil {
		return err
	}

	dialer := wsDialer(creds.ServerKeyPin, tc.insecureSkipVerify)
	ws, _, err := dialer.DialContext(ctx, tunnelWSURL(creds.ServerAddr), header)
	if err != nil {
		return fmt.Errorf("failed to dial websocket tunnel: %w", err)
	}
	defer func() { _ = ws.Close() }()

	session, err := yamux.Client(&wsConnAdapter{Conn: ws}, DefaultYamuxConfig())
	if err != nil {
		return fmt.Errorf("failed to establish yamux client session: %w", err)
	}
	defer func() { _ = session.Close() }()

	if tc.OnStatusChange != nil {
		tc.OnStatusChange(true)
		defer tc.OnStatusChange(false)
	}

	chirpTicker := startChirp(ctx, session, creds.AgentID)
	defer chirpTicker.Stop()

	return tc.acceptReverseStreams(ctx, session)
}

// startChirp starts the heartbeat ticker over the control stream.
func startChirp(ctx context.Context, session *yamux.Session, agentID string) *heartbeat.ChirpTicker {
	chirpTicker := heartbeat.NewChirpTicker(10*time.Second, func(ctx context.Context) error {
		stream, err := session.OpenStream()
		if err != nil {
			return err
		}
		defer func() { _ = stream.Close() }()

		msg := heartbeat.ChirpMessage{
			AgentID:   agentID,
			Timestamp: time.Now().UTC(),
		}
		return json.NewEncoder(stream).Encode(msg)
	})
	chirpTicker.Start(ctx)
	return chirpTicker
}

// acceptReverseStreams serves reverse tunnel stream requests from the server
// until ctx ends or the session closes.
func (tc *TunnelClient) acceptReverseStreams(ctx context.Context, session *yamux.Session) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		default:
			stream, err := session.AcceptStream()
			if err != nil {
				if session.IsClosed() {
					return errors.New("yamux session closed")
				}
				continue
			}
			go tc.handleReverseStream(stream)
		}
	}
}

func (tc *TunnelClient) handleReverseStream(stream *yamux.Stream) {
	defer func() { _ = stream.Close() }()

	reader := bufio.NewReader(stream)
	line, err := reader.ReadString('\n')
	if err != nil {
		return
	}

	portStr := strings.TrimSpace(line)
	port, err := strconv.Atoi(portStr)
	if err != nil || port <= 0 {
		return
	}
	if err := tc.checkReversePort(port); err != nil {
		log.Printf("[Tunnel] refusing reverse stream: %v", err)
		return
	}

	// Dial local service (e.g. 127.0.0.1:22 for SSH)
	targetAddr := fmt.Sprintf("127.0.0.1:%d", port)
	localConn, err := net.DialTimeout("tcp", targetAddr, 5*time.Second)
	if err != nil {
		return
	}
	defer func() { _ = localConn.Close() }()

	// Proxy data bidirectionally
	done := make(chan struct{}, 2)

	go func() {
		_, _ = io.Copy(localConn, reader)
		done <- struct{}{}
	}()

	go func() {
		_, _ = io.Copy(stream, localConn)
		done <- struct{}{}
	}()

	<-done
}
