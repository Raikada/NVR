// Package remoteaccess is the recorder's remote-access agent. It keeps
// one outbound WebSocket to the Raikada cloud for signalling, answers
// WebRTC offers from viewers the cloud has authorised, and serves each
// viewer's HTTP requests to the recorder's own API handler over WebRTC
// data channels.
//
// Design: docs/superpowers/specs/2026-12-04-remote-access-design.md.
package remoteaccess

import (
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	mrand "math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/pion/webrtc/v4"

	"github.com/bluenviron/mediamtx/internal/logger"
)

const (
	// controlProtocol is the control-channel version sent in hello.
	controlProtocol = 1

	// closeUpdateRequired is the WebSocket close code the hub uses for
	// a recorder too old to serve. The close reason is the minimum
	// version.
	closeUpdateRequired = 4001

	pingInterval = 30 * time.Second
	readTimeout  = 75 * time.Second
	writeTimeout = 10 * time.Second

	backoffMin = time.Second
	backoffMax = 60 * time.Second

	defaultMaxSessions = 16

	jwksFile = "jwks.json"
)

// Reasons a recorder gives for refusing an offer.
const (
	rejectUnauthorized = "unauthorized"
	rejectBusy         = "busy"
	rejectDisabled     = "disabled"
	rejectProtocol     = "protocol"
)

// ICEServer is one STUN or TURN server, in the shape of a browser's
// RTCIceServer.
type ICEServer struct {
	URLs       []string `json:"urls"`
	Username   string   `json:"username,omitempty"`
	Credential string   `json:"credential,omitempty"`
}

// message is one control-channel frame. Type says which fields apply;
// unknown types are ignored.
type message struct {
	Type string `json:"type"`

	// challenge
	Nonce string `json:"nonce,omitempty"`

	// hello
	RecorderID string `json:"recorderId,omitempty"`
	Protocol   int    `json:"protocol,omitempty"`
	Version    string `json:"version,omitempty"`
	Timestamp  int64  `json:"ts,omitempty"`
	Sig        string `json:"sig,omitempty"`

	// welcome, jwks, ice
	Account    *PairedAccount  `json:"account,omitempty"`
	SiteID     string          `json:"siteId,omitempty"`
	JWKS       json.RawMessage `json:"jwks,omitempty"`
	ICEServers []ICEServer     `json:"iceServers,omitempty"`

	// offer, answer, candidate, reject, close
	SID             string                   `json:"sid,omitempty"`
	SDP             string                   `json:"sdp,omitempty"`
	SiteAccessToken string                   `json:"siteAccessToken,omitempty"`
	Protocols       []string                 `json:"protocols,omitempty"`
	FingerprintSig  string                   `json:"fingerprintSig,omitempty"`
	Candidate       *webrtc.ICECandidateInit `json:"candidate,omitempty"`
	Done            bool                     `json:"done,omitempty"`
	Reason          string                   `json:"reason,omitempty"`

	// alert
	ID     string `json:"id,omitempty"`
	Title  string `json:"title,omitempty"`
	Body   string `json:"body,omitempty"`
	Camera string `json:"camera,omitempty"`
	At     string `json:"at,omitempty"`
	Path   string `json:"path,omitempty"`
}

// Alert is something the cloud should tell the site's people about on
// their phones and browsers.
type Alert struct {
	// ID names what the alert is about (an event, a notification), so
	// a later alert about the same thing replaces the earlier one.
	ID string
	// Title is required: one line.
	Title string
	Body  string
	// Camera is the camera's name, when the alert is about one camera.
	Camera string
	At     time.Time
	// Path is the place in the console to open.
	Path string
}

// PairedAccount is the cloud account that claimed the recorder.
type PairedAccount struct {
	ID    string `json:"id"`
	Email string `json:"email"`
	Name  string `json:"name"`
}

// ErrUnpaired is returned by Run when the cloud says this recorder is
// no longer paired.
var ErrUnpaired = errors.New("recorder was unpaired by the cloud")

// Config is what an Agent needs.
type Config struct {
	// RecorderID and Key are the recorder's identity.
	RecorderID string
	Key        *ecdsa.PrivateKey
	// Version is the recorder's software version, reported to the hub.
	Version string
	// ConnectURL is the hub's recorder endpoint, e.g.
	// wss://connect.raikada.com/v1/recorder. The cloud gives it with a
	// pairing code. The agent adds its recorder id as a query
	// parameter, which is how the cloud finds the recorder's hub.
	ConnectURL string
	// Issuer is the cloud's token issuer, e.g. https://api.raikada.com.
	Issuer string
	// Handler is the recorder's API handler. Tunnel requests are served
	// by calling it directly.
	Handler http.Handler
	// StateDir is where the cloud's keys are cached, so tokens can be
	// verified before the hub has sent them again. Empty: no cache.
	StateDir string
	// MaxSessions is the most viewers connected at once. 0 means 16.
	MaxSessions int
	// Authorize, when set, can refuse a viewer the cloud has allowed:
	// the recorder has the last word.
	Authorize func(*SiteClaims) error
	// OnPaired, when set, is called each time the hub welcomes the
	// recorder, with the site it is in and the account that claimed it.
	// The first call is how the recorder learns its pairing code was
	// claimed; later calls repeat the same facts.
	OnPaired func(siteID string, account PairedAccount)
	// OnSessionStart and OnSessionEnd, when set, are called as viewers
	// connect and leave. End carries the path the session used.
	OnSessionStart func(SessionInfo)
	OnSessionEnd   func(SessionInfo)
	// Log receives the agent's log lines. May be nil.
	Log logger.Writer

	// includeLoopback lets tests connect over the loopback interface.
	includeLoopback bool
}

// Status is the state of the cloud connection.
type Status struct {
	// Connected is true between the hub's welcome and the socket
	// closing.
	Connected bool
	// SiteID is the site the cloud has this recorder in.
	SiteID string
	// LastError is why the last connection ended or failed.
	LastError string
	// MinVersion is set when the hub refused this recorder as too old.
	MinVersion string
}

// Agent is the remote-access agent.
type Agent struct {
	cfg      Config
	verifier *TokenVerifier

	writeMu sync.Mutex
	ws      *websocket.Conn

	mu         sync.Mutex
	status     Status
	iceServers []webrtc.ICEServer
	sessions   map[string]*session
}

// New returns an agent. Run starts it.
func New(cfg Config) (*Agent, error) {
	if cfg.RecorderID == "" || cfg.Key == nil || cfg.ConnectURL == "" || cfg.Issuer == "" || cfg.Handler == nil {
		return nil, errors.New("remoteaccess: recorder id, key, connect URL, issuer and handler are required")
	}
	if cfg.MaxSessions <= 0 {
		cfg.MaxSessions = defaultMaxSessions
	}
	a := &Agent{
		cfg:      cfg,
		verifier: NewTokenVerifier(cfg.Issuer, cfg.RecorderID),
		sessions: make(map[string]*session),
	}
	if cfg.StateDir != "" {
		if raw, err := os.ReadFile(filepath.Join(cfg.StateDir, jwksFile)); err == nil {
			if err := a.verifier.SetJWKS(raw); err != nil {
				a.log(logger.Warn, "ignoring cached cloud keys: %v", err)
			}
		}
	}
	return a, nil
}

func (a *Agent) log(level logger.Level, format string, args ...any) {
	if a.cfg.Log != nil {
		a.cfg.Log.Log(level, "[remote access] "+format, args...)
	}
}

// Status returns the state of the cloud connection.
func (a *Agent) Status() Status {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.status
}

// Run keeps the control channel open, reconnecting with backoff, until
// ctx ends or the cloud unpairs the recorder. Viewers already connected
// stay connected while the control channel is down. On return every
// session is closed.
func (a *Agent) Run(ctx context.Context) error {
	defer a.closeSessions()

	backoff := backoffMin
	for {
		welcomed, err := a.connect(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, ErrUnpaired) {
			return err
		}

		a.mu.Lock()
		a.status.Connected = false
		if err != nil {
			a.status.LastError = err.Error()
		}
		updateRequired := a.status.MinVersion != ""
		a.mu.Unlock()
		a.log(logger.Info, "cloud connection ended: %v", err)

		switch {
		case updateRequired:
			backoff = backoffMax
		case welcomed:
			backoff = backoffMin
		}
		wait := backoff/2 + time.Duration(mrand.Int64N(int64(backoff/2)+1))
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
		backoff = min(backoff*2, backoffMax)
	}
}

// connect runs one control connection to its end.
func (a *Agent) connect(ctx context.Context) (welcomed bool, err error) {
	u, err := url.Parse(a.cfg.ConnectURL)
	if err != nil {
		return false, fmt.Errorf("connect URL: %w", err)
	}
	q := u.Query()
	q.Set("recorder", a.cfg.RecorderID)
	u.RawQuery = q.Encode()

	ws, resp, err := websocket.DefaultDialer.DialContext(ctx, u.String(), nil)
	if resp != nil {
		resp.Body.Close()
	}
	if err != nil {
		return false, fmt.Errorf("connecting to the cloud: %w", err)
	}

	a.writeMu.Lock()
	a.ws = ws
	a.writeMu.Unlock()

	done := make(chan struct{})
	defer func() {
		close(done)
		a.writeMu.Lock()
		a.ws = nil
		a.writeMu.Unlock()
		ws.Close()
	}()

	go func() {
		ticker := time.NewTicker(pingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				ws.Close()
				return
			case <-done:
				return
			case <-ticker.C:
				ws.WriteControl(websocket.PingMessage, nil, time.Now().Add(writeTimeout)) //nolint:errcheck
			}
		}
	}()

	ws.SetReadDeadline(time.Now().Add(readTimeout)) //nolint:errcheck
	ws.SetPongHandler(func(string) error {
		return ws.SetReadDeadline(time.Now().Add(readTimeout))
	})

	for {
		var m message
		if err := ws.ReadJSON(&m); err != nil {
			var ce *websocket.CloseError
			if errors.As(err, &ce) && ce.Code == closeUpdateRequired {
				a.mu.Lock()
				a.status.MinVersion = ce.Text
				a.mu.Unlock()
				return welcomed, fmt.Errorf("the cloud needs recorder version %s or newer", ce.Text)
			}
			var se *json.SyntaxError
			var te *json.UnmarshalTypeError
			if errors.As(err, &se) || errors.As(err, &te) {
				continue // a frame this version cannot read
			}
			return welcomed, err
		}
		ws.SetReadDeadline(time.Now().Add(readTimeout)) //nolint:errcheck

		switch m.Type {
		case "challenge":
			if err := a.sendHello(m.Nonce); err != nil {
				return welcomed, err
			}

		case "welcome":
			welcomed = true
			if a.cfg.OnPaired != nil && m.Account != nil {
				a.cfg.OnPaired(m.SiteID, *m.Account)
			}
			a.setJWKS(m.JWKS)
			a.setICEServers(m.ICEServers)
			a.mu.Lock()
			a.status = Status{Connected: true, SiteID: m.SiteID}
			a.mu.Unlock()
			a.log(logger.Info, "connected to the cloud")

		case "jwks":
			a.setJWKS(m.JWKS)

		case "ice":
			a.setICEServers(m.ICEServers)

		case "offer":
			a.onOffer(&m)

		case "candidate":
			if s := a.session(m.SID); s != nil && m.Candidate != nil {
				if err := s.pc.AddICECandidate(*m.Candidate); err != nil {
					a.log(logger.Debug, "session %s: bad candidate: %v", m.SID, err)
				}
			}

		case "close":
			if s := a.session(m.SID); s != nil {
				s.close(false)
			}

		case "unpaired":
			return welcomed, ErrUnpaired
		}
	}
}

func (a *Agent) send(m *message) error {
	a.writeMu.Lock()
	defer a.writeMu.Unlock()
	if a.ws == nil {
		return errors.New("not connected to the cloud")
	}
	a.ws.SetWriteDeadline(time.Now().Add(writeTimeout)) //nolint:errcheck
	return a.ws.WriteJSON(m)
}

// SendAlert hands an alert to the cloud. It fails while the recorder is
// not connected; the cloud does not say what became of it.
func (a *Agent) SendAlert(al Alert) error {
	if strings.TrimSpace(al.Title) == "" {
		return errors.New("an alert needs a title")
	}
	if !a.Status().Connected {
		return errors.New("not connected to the cloud")
	}
	m := &message{Type: "alert", ID: al.ID, Title: al.Title, Body: al.Body, Camera: al.Camera, Path: al.Path}
	if !al.At.IsZero() {
		m.At = al.At.UTC().Format(time.RFC3339)
	}
	return a.send(m)
}

// Unpair tells the cloud this recorder is leaving its site. The cloud
// forgets the recorder and closes the connection; Run then keeps
// failing to reconnect, so the caller stops it.
func (a *Agent) Unpair() error {
	return a.send(&message{Type: "unpair"})
}

// sign signs msg with the recorder's identity key. The signature is
// the two 32-byte integers r and s, joined and base64url-encoded: the
// form WebCrypto verifies.
func sign(key *ecdsa.PrivateKey, msg string) (string, error) {
	digest := sha256.Sum256([]byte(msg))
	r, s, err := ecdsa.Sign(rand.Reader, key, digest[:])
	if err != nil {
		return "", err
	}
	raw := make([]byte, 64)
	r.FillBytes(raw[:32])
	s.FillBytes(raw[32:])
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

func (a *Agent) sendHello(nonce string) error {
	ts := time.Now().Unix()
	sig, err := sign(a.cfg.Key, nonce+"|"+a.cfg.RecorderID+"|"+strconv.FormatInt(ts, 10))
	if err != nil {
		return err
	}
	return a.send(&message{
		Type:       "hello",
		RecorderID: a.cfg.RecorderID,
		Protocol:   controlProtocol,
		Version:    a.cfg.Version,
		Timestamp:  ts,
		Sig:        sig,
	})
}

func (a *Agent) setJWKS(raw json.RawMessage) {
	if len(raw) == 0 {
		return
	}
	if err := a.verifier.SetJWKS(raw); err != nil {
		a.log(logger.Warn, "cloud keys not accepted: %v", err)
		return
	}
	if a.cfg.StateDir == "" {
		return
	}
	if err := os.MkdirAll(a.cfg.StateDir, 0o700); err != nil {
		a.log(logger.Warn, "caching cloud keys: %v", err)
		return
	}
	path := filepath.Join(a.cfg.StateDir, jwksFile)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		a.log(logger.Warn, "caching cloud keys: %v", err)
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		a.log(logger.Warn, "caching cloud keys: %v", err)
	}
}

func (a *Agent) setICEServers(servers []ICEServer) {
	if servers == nil {
		return
	}
	out := make([]webrtc.ICEServer, 0, len(servers))
	for _, s := range servers {
		out = append(out, webrtc.ICEServer{URLs: s.URLs, Username: s.Username, Credential: s.Credential})
	}
	a.mu.Lock()
	a.iceServers = out
	a.mu.Unlock()
}

func (a *Agent) session(id string) *session {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.sessions[id]
}

func (a *Agent) reject(sid, reason string) {
	a.send(&message{Type: "reject", SID: sid, Reason: reason}) //nolint:errcheck
}

// onOffer answers a viewer's offer. The token is verified before any
// answer or candidate is sent, so a viewer without access learns
// nothing about where the recorder is.
func (a *Agent) onOffer(m *message) {
	if m.SID == "" {
		return
	}

	// A second offer on a live session is an ICE restart. It must come
	// from the viewer that opened the session.
	if s := a.session(m.SID); s != nil {
		if subtle.ConstantTimeCompare([]byte(m.SiteAccessToken), []byte(s.info.Token)) != 1 {
			a.reject(m.SID, rejectUnauthorized)
			return
		}
		if err := s.answer(m.SDP); err != nil {
			a.log(logger.Info, "session %s: restart failed: %v", m.SID, err)
			s.close(true)
		}
		return
	}

	if len(m.Protocols) > 0 && !slices.Contains(m.Protocols, TunnelProtocol) {
		a.reject(m.SID, rejectProtocol)
		return
	}
	claims, err := a.verifier.Verify(m.SiteAccessToken)
	if err != nil {
		a.log(logger.Info, "session %s: offer refused: %v", m.SID, err)
		a.reject(m.SID, rejectUnauthorized)
		return
	}
	if a.cfg.Authorize != nil {
		if err := a.cfg.Authorize(claims); err != nil {
			a.log(logger.Info, "session %s: account %s refused: %v", m.SID, claims.AccountID, err)
			a.reject(m.SID, rejectDisabled)
			return
		}
	}

	a.mu.Lock()
	full := len(a.sessions) >= a.cfg.MaxSessions
	ice := a.iceServers
	a.mu.Unlock()
	if full {
		a.reject(m.SID, rejectBusy)
		return
	}

	s, err := newSession(a, &TunnelInfo{SessionID: m.SID, Claims: claims, Token: m.SiteAccessToken}, ice)
	if err != nil {
		a.log(logger.Error, "session %s: %v", m.SID, err)
		a.reject(m.SID, rejectBusy)
		return
	}
	a.mu.Lock()
	a.sessions[m.SID] = s
	a.mu.Unlock()

	if err := s.answer(m.SDP); err != nil {
		a.log(logger.Info, "session %s: offer not usable: %v", m.SID, err)
		s.close(true)
		return
	}
	a.log(logger.Info, "session %s: opened for account %s (%s)", m.SID, claims.AccountID, claims.Role)
	if a.cfg.OnSessionStart != nil {
		a.cfg.OnSessionStart(s.describe())
	}
}

// SessionInfo describes one connected viewer.
type SessionInfo struct {
	ID        string    `json:"id"`
	AccountID string    `json:"account_id"`
	Email     string    `json:"email"`
	Name      string    `json:"name"`
	Role      string    `json:"role"`
	StartedAt time.Time `json:"started_at"`
	// Path is "direct" (same network), "p2p" or "relay"; empty until
	// connected.
	Path string `json:"path"`
	// PeerAddr is the viewer's address as the recorder sees it.
	PeerAddr string `json:"peer_addr"`
}

// Sessions lists the connected viewers.
func (a *Agent) Sessions() []SessionInfo {
	a.mu.Lock()
	list := make([]*session, 0, len(a.sessions))
	for _, s := range a.sessions {
		list = append(list, s)
	}
	a.mu.Unlock()

	out := make([]SessionInfo, 0, len(list))
	for _, s := range list {
		out = append(out, s.describe())
	}
	slices.SortFunc(out, func(x, y SessionInfo) int { return x.StartedAt.Compare(y.StartedAt) })
	return out
}

// CloseSession disconnects one viewer. It reports whether the session
// existed.
func (a *Agent) CloseSession(id string) bool {
	s := a.session(id)
	if s == nil {
		return false
	}
	s.close(true)
	return true
}

func (a *Agent) closeSessions() {
	a.mu.Lock()
	list := make([]*session, 0, len(a.sessions))
	for _, s := range a.sessions {
		list = append(list, s)
	}
	a.mu.Unlock()
	for _, s := range list {
		s.close(true)
	}
}
