package remoteaccess

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/gorilla/websocket"
	"github.com/pion/webrtc/v4"
	"github.com/stretchr/testify/require"
)

func verifySig(pub *ecdsa.PublicKey, msg, sig string) bool {
	raw, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil || len(raw) != 64 {
		return false
	}
	digest := sha256.Sum256([]byte(msg))
	return ecdsa.Verify(pub, digest[:], new(big.Int).SetBytes(raw[:32]), new(big.Int).SetBytes(raw[32:]))
}

// stubHub is the signalling hub as the recorder sees it: it
// authenticates the recorder, then passes frames to and from the test.
type stubHub struct {
	t        *testing.T
	srv      *httptest.Server
	pub      *ecdsa.PublicKey
	jwks     []byte
	closeAs  int            // when set, close with this code instead of welcoming
	account  *PairedAccount // when set, the welcome says who claimed the recorder
	in       chan message
	out      chan message
	attached chan struct{}
}

func newStubHub(t *testing.T, pub *ecdsa.PublicKey, jwks []byte) *stubHub {
	h := &stubHub{
		t: t, pub: pub, jwks: jwks,
		in:       make(chan message, 256),
		out:      make(chan message, 256),
		attached: make(chan struct{}, 8),
	}
	upgrader := websocket.Upgrader{}
	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()

		if h.closeAs != 0 {
			ws.WriteControl(websocket.CloseMessage, //nolint:errcheck
				websocket.FormatCloseMessage(h.closeAs, "9.9.9"), time.Now().Add(time.Second))
			return
		}

		if ws.WriteJSON(message{Type: "challenge", Nonce: "nonce-1"}) != nil {
			return
		}
		var hello message
		if ws.ReadJSON(&hello) != nil {
			return
		}
		signed := "nonce-1|" + hello.RecorderID + "|" + strconv.FormatInt(hello.Timestamp, 10)
		if hello.Type != "hello" || hello.Protocol != 1 || !verifySig(h.pub, signed, hello.Sig) {
			t.Errorf("bad hello: %+v", hello)
			return
		}
		if ws.WriteJSON(message{Type: "welcome", SiteID: "site_1", Account: h.account, JWKS: h.jwks, ICEServers: []ICEServer{}}) != nil {
			return
		}
		h.attached <- struct{}{}

		done := make(chan struct{})
		defer close(done)
		go func() {
			for {
				select {
				case m := <-h.out:
					if ws.WriteJSON(m) != nil {
						return
					}
				case <-done:
					return
				}
			}
		}()
		for {
			var m message
			if ws.ReadJSON(&m) != nil {
				return
			}
			h.in <- m
		}
	}))
	t.Cleanup(h.srv.Close)
	return h
}

func (h *stubHub) url() string {
	return "ws" + strings.TrimPrefix(h.srv.URL, "http")
}

// next returns the recorder's next frame of the given type, skipping
// others.
func (h *stubHub) next(kind string) message {
	h.t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case m := <-h.in:
			if m.Type == kind {
				return m
			}
		case <-timeout:
			h.t.Fatalf("no %q from the recorder", kind)
		}
	}
}

type testRig struct {
	t     *testing.T
	hub   *stubHub
	agent *Agent
	cloud *testCloudKey
	key   *ecdsa.PrivateKey
}

func newRig(t *testing.T, handler http.Handler, change func(*Config)) *testRig {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	cloud := newTestCloudKey(t, "k1")
	hub := newStubHub(t, &key.PublicKey, testJWKS(cloud))

	cfg := Config{
		RecorderID:      testRecorder,
		Key:             key,
		Version:         "1.2.3",
		ConnectURL:      hub.url(),
		Issuer:          testIssuer,
		Handler:         handler,
		StateDir:        t.TempDir(),
		includeLoopback: true,
	}
	if change != nil {
		change(&cfg)
	}
	agent, err := New(cfg)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		agent.Run(ctx) //nolint:errcheck
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	select {
	case <-hub.attached:
	case <-time.After(5 * time.Second):
		t.Fatal("recorder did not connect to the hub")
	}
	require.Eventually(t, func() bool { return agent.Status().Connected }, 2*time.Second, 10*time.Millisecond)
	return &testRig{t: t, hub: hub, agent: agent, cloud: cloud, key: key}
}

// viewer is a browser's side of a session, built on pion.
type viewer struct {
	t   *testing.T
	pc  *webrtc.PeerConnection
	ctl Channel
}

// connect opens a session the way the console does: offer with a ctl
// channel, signed answer, trickle ICE through the hub.
func (r *testRig) connect(sid string) *viewer {
	t := r.t
	t.Helper()

	se := webrtc.SettingEngine{}
	se.DetachDataChannels()
	se.SetIncludeLoopbackCandidate(true)
	pc, err := webrtc.NewAPI(webrtc.WithSettingEngine(se)).NewPeerConnection(webrtc.Configuration{})
	require.NoError(t, err)
	t.Cleanup(func() { pc.Close() })

	pc.OnICECandidate(func(c *webrtc.ICECandidate) {
		if c == nil {
			return
		}
		init := c.ToJSON()
		r.hub.out <- message{Type: "candidate", SID: sid, Candidate: &init}
	})

	ctlDC, err := pc.CreateDataChannel("ctl", nil)
	require.NoError(t, err)
	ctlOpen := make(chan Channel, 1)
	ctlDC.OnOpen(func() {
		ch, cerr := newDCChannel(ctlDC)
		if cerr == nil {
			ctlOpen <- ch
		}
	})

	offer, err := pc.CreateOffer(nil)
	require.NoError(t, err)
	require.NoError(t, pc.SetLocalDescription(offer))
	r.hub.out <- message{
		Type: "offer", SID: sid, SDP: offer.SDP,
		SiteAccessToken: r.cloud.token(t, nil), Protocols: []string{TunnelProtocol},
	}

	answer := r.hub.next("answer")
	require.Equal(t, sid, answer.SID)
	require.Equal(t, []string{TunnelProtocol}, answer.Protocols)
	fp := sdpFingerprint(answer.SDP)
	require.NotEmpty(t, fp)
	require.True(t, verifySig(&r.key.PublicKey, fingerprintContext+"|"+sid+"|"+fp, answer.FingerprintSig))
	require.NoError(t, pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: answer.SDP}))

	timeout := time.After(15 * time.Second)
	for {
		select {
		case ch := <-ctlOpen:
			return &viewer{t: t, pc: pc, ctl: ch}
		case m := <-r.hub.in:
			if m.Type == "candidate" && m.Candidate != nil {
				require.NoError(t, pc.AddICECandidate(*m.Candidate))
			}
		case <-timeout:
			t.Fatal("session did not connect")
		}
	}
}

// request runs one request on its own channel.
func (v *viewer) request(method, path string, headers [][2]string, body []byte) *tunnelResponse {
	v.t.Helper()
	dc, err := v.pc.CreateDataChannel("req", nil)
	require.NoError(v.t, err)
	open := make(chan Channel, 1)
	dc.OnOpen(func() {
		ch, cerr := newDCChannel(dc)
		if cerr == nil {
			open <- ch
		}
	})
	select {
	case ch := <-open:
		return roundTrip(v.t, ch, method, path, headers, body)
	case <-time.After(10 * time.Second):
		v.t.Fatal("request channel did not open")
		return nil
	}
}

func TestAgentEndToEnd(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/whoami", func(w http.ResponseWriter, r *http.Request) {
		info, ok := TunnelFromContext(r.Context())
		if !ok {
			http.Error(w, "not a tunnel request", http.StatusForbidden)
			return
		}
		io.WriteString(w, info.Claims.AccountID+" "+string(info.Claims.Role)+" "+r.RemoteAddr)
	})
	mux.HandleFunc("POST /v1/echo", func(w http.ResponseWriter, r *http.Request) {
		io.Copy(w, r.Body)
	})

	rig := newRig(t, mux, nil)
	require.Equal(t, "site_1", rig.agent.Status().SiteID)

	// The cloud's keys were cached for the next start.
	cached, err := os.ReadFile(filepath.Join(rig.agent.cfg.StateDir, jwksFile))
	require.NoError(t, err)
	require.JSONEq(t, string(testJWKS(rig.cloud)), string(cached))

	v := rig.connect("sid-1")

	res := v.request("GET", "/v1/whoami", nil, nil)
	require.Equal(t, 200, res.status)
	require.Equal(t, "acct_1 operator tunnel:sid-1", string(res.body))

	// Large bodies both ways, enough to make the sender wait for the
	// channel to drain.
	big := make([]byte, 3<<20)
	rand.Read(big) //nolint:errcheck
	res = v.request("POST", "/v1/echo", nil, big)
	require.Equal(t, 200, res.status)
	require.True(t, bytes.Equal(big, res.body))

	res = v.request("GET", "/index.html", nil, nil)
	require.Equal(t, 404, res.status)

	// Several requests at once, each on its own channel.
	results := make(chan *tunnelResponse, 8)
	for range 8 {
		go func() { results <- v.request("GET", "/v1/whoami", nil, nil) }()
	}
	for range 8 {
		require.Equal(t, 200, (<-results).status)
	}

	require.NoError(t, v.ctl.WriteMessage([]byte(`{"t":"ping","n":7}`), true))
	data, text, err := v.ctl.ReadMessage()
	require.NoError(t, err)
	require.True(t, text)
	require.JSONEq(t, `{"t":"pong","n":7}`, string(data))

	sessions := rig.agent.Sessions()
	require.Len(t, sessions, 1)
	require.Equal(t, "sid-1", sessions[0].ID)
	require.Equal(t, "acct_1", sessions[0].AccountID)
	require.Equal(t, "sam@example.com", sessions[0].Email)
	require.Equal(t, "direct", sessions[0].Path)
	require.NotEmpty(t, sessions[0].PeerAddr)

	// The owner disconnects the viewer.
	require.True(t, rig.agent.CloseSession("sid-1"))
	require.Equal(t, "sid-1", rig.hub.next("close").SID)
	require.Empty(t, rig.agent.Sessions())
	require.False(t, rig.agent.CloseSession("sid-1"))
	_, _, err = v.ctl.ReadMessage()
	require.Error(t, err)
}

func TestAgentViewerSaysBye(t *testing.T) {
	rig := newRig(t, http.NotFoundHandler(), nil)
	v := rig.connect("sid-1")
	require.NoError(t, v.ctl.WriteMessage([]byte(`{"t":"bye"}`), true))
	require.Equal(t, "sid-1", rig.hub.next("close").SID)
	require.Empty(t, rig.agent.Sessions())
}

func TestAgentRefusesOffers(t *testing.T) {
	denied := errors.New("disabled on this recorder")
	rig := newRig(t, http.NotFoundHandler(), func(c *Config) {
		c.MaxSessions = 1
		c.Authorize = func(claims *SiteClaims) error {
			if claims.AccountID == "acct_blocked" {
				return denied
			}
			return nil
		}
	})

	offer := func(sid, token string) message {
		rig.hub.out <- message{Type: "offer", SID: sid, SDP: "v=0", SiteAccessToken: token}
		return rig.hub.next("reject")
	}

	// No token, a forged token, and a token for another recorder: the
	// recorder answers with a refusal and nothing else.
	forger := newTestCloudKey(t, "k1")
	for _, tok := range []string{
		"",
		forger.token(t, nil),
		rig.cloud.token(t, func(c jwt.MapClaims) { c["aud"] = "recorder:other" }),
	} {
		m := offer("sid-x", tok)
		require.Equal(t, "sid-x", m.SID)
		require.Equal(t, rejectUnauthorized, m.Reason)
	}

	m := offer("sid-b", rig.cloud.token(t, func(c jwt.MapClaims) { c["sub"] = "acct_blocked" }))
	require.Equal(t, rejectDisabled, m.Reason)

	rig.hub.out <- message{
		Type: "offer", SID: "sid-p", SDP: "v=0",
		SiteAccessToken: rig.cloud.token(t, nil), Protocols: []string{"raikada-tunnel/9"},
	}
	require.Equal(t, rejectProtocol, rig.hub.next("reject").Reason)

	// One viewer fills the recorder; the next is told it is busy.
	rig.connect("sid-1")
	m = offer("sid-2", rig.cloud.token(t, nil))
	require.Equal(t, rejectBusy, m.Reason)

	// A second offer on a live session needs that session's token.
	m = offer("sid-1", rig.cloud.token(t, nil))
	require.Equal(t, rejectUnauthorized, m.Reason)
	require.Len(t, rig.agent.Sessions(), 1)
}

func TestAgentReplayedTokenRefused(t *testing.T) {
	rig := newRig(t, http.NotFoundHandler(), nil)
	tok := rig.cloud.token(t, nil)

	// A first offer with unusable SDP still spends the token.
	rig.hub.out <- message{Type: "offer", SID: "sid-1", SDP: "not sdp", SiteAccessToken: tok}
	require.Equal(t, "sid-1", rig.hub.next("close").SID)

	rig.hub.out <- message{Type: "offer", SID: "sid-2", SDP: "not sdp", SiteAccessToken: tok}
	require.Equal(t, rejectUnauthorized, rig.hub.next("reject").Reason)
}

func TestAgentUnpaired(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	hub := newStubHub(t, &key.PublicKey, testJWKS(newTestCloudKey(t, "k1")))
	agent, err := New(Config{
		RecorderID: testRecorder, Key: key, ConnectURL: hub.url(), Issuer: testIssuer,
		Handler: http.NotFoundHandler(),
	})
	require.NoError(t, err)

	done := make(chan error, 1)
	go func() { done <- agent.Run(context.Background()) }()
	<-hub.attached
	hub.out <- message{Type: "unpaired"}
	select {
	case err := <-done:
		require.ErrorIs(t, err, ErrUnpaired)
	case <-time.After(5 * time.Second):
		t.Fatal("agent kept running after being unpaired")
	}
}

func TestAgentUpdateRequired(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	hub := newStubHub(t, &key.PublicKey, nil)
	hub.closeAs = closeUpdateRequired
	agent, err := New(Config{
		RecorderID: testRecorder, Key: key, ConnectURL: hub.url(), Issuer: testIssuer,
		Handler: http.NotFoundHandler(),
	})
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go agent.Run(ctx) //nolint:errcheck
	require.Eventually(t, func() bool { return agent.Status().MinVersion == "9.9.9" },
		5*time.Second, 10*time.Millisecond)
	require.False(t, agent.Status().Connected)
}

func TestAgentSendsAlert(t *testing.T) {
	rig := newRig(t, http.NewServeMux(), nil)
	at := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	require.Error(t, rig.agent.SendAlert(Alert{ID: "e0"}), "an alert needs a title")
	require.NoError(t, rig.agent.SendAlert(Alert{
		ID: "e1", Title: "Person at the front door", Body: "Someone is waiting.", Camera: "Front door",
		At: at, Path: "#/alerts",
	}))
	m := rig.hub.next("alert")
	require.Equal(t, "e1", m.ID)
	require.Equal(t, "Person at the front door", m.Title)
	require.Equal(t, "Someone is waiting.", m.Body)
	require.Equal(t, "Front door", m.Camera)
	require.Equal(t, "2026-12-04T10:00:00Z", m.At)
	require.Equal(t, "#/alerts", m.Path)
}
