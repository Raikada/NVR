package remoteaccess

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/pion/webrtc/v4"
	"github.com/stretchr/testify/require"
)

// cloudCall makes one JSON request to the cloud API.
func cloudCall(t *testing.T, method, url, token string, body any, out any) int {
	t.Helper()
	var rd io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		require.NoError(t, err)
		rd = bytes.NewReader(data)
	}
	req, err := http.NewRequest(method, url, rd)
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	if out != nil {
		require.NoError(t, json.Unmarshal(data, out), string(data))
	}
	return res.StatusCode
}

// TestAgainstCloud runs the agent against a running Raikada cloud: the
// recorder pairs, the owner claims it, and a viewer reaches the
// recorder's handler through the cloud's signalling. Start the cloud
// (in the cloud repo: `npm run dev`) and set RAIKADA_CLOUD_URL to its
// address, e.g. http://127.0.0.1:8787. ISSUER there must equal that
// address.
func TestAgainstCloud(t *testing.T) {
	cloud := os.Getenv("RAIKADA_CLOUD_URL")
	if cloud == "" {
		t.Skip("RAIKADA_CLOUD_URL is not set")
	}

	// The owner signs up.
	var signUp struct {
		Account struct{ ID, Email string }
		Session struct{ Token string }
	}
	email := "owner-" + uuid.NewString()[:8] + "@example.com"
	status := cloudCall(t, "POST", cloud+"/v1/accounts", "", map[string]string{
		"email": email, "password": "correct horse battery", "displayName": "Owner",
	}, &signUp)
	require.Equal(t, 201, status)
	session := signUp.Session.Token

	// The recorder asks for a code and waits on the hub.
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	recorderID := uuid.Must(uuid.NewV7()).String()
	code, err := RequestPairingCode(context.Background(), nil, cloud, recorderID, key, "Test recorder")
	require.NoError(t, err)
	require.Len(t, code.Code, 9)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/echo", func(w http.ResponseWriter, r *http.Request) {
		info, _ := TunnelFromContext(r.Context())
		w.Header().Set("X-Account", info.Claims.AccountID)
		w.Header().Set("X-Role", string(info.Claims.Role))
		io.Copy(w, r.Body)
	})

	paired := make(chan PairedAccount, 8)
	agent, err := New(Config{
		RecorderID:      recorderID,
		Key:             key,
		Version:         "0.0.0-test",
		ConnectURL:      code.ConnectURL,
		Issuer:          cloud,
		Handler:         mux,
		OnPaired:        func(_ string, a PairedAccount) { paired <- a },
		includeLoopback: true,
	})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		agent.Run(ctx) //nolint:errcheck
	}()
	defer func() {
		cancel()
		<-done
	}()

	// The owner claims the code; the recorder hears about it at once.
	var claim struct {
		Site struct{ ID, Name string }
	}
	require.Eventually(t, func() bool {
		return cloudCall(t, "POST", cloud+"/v1/pairing/claim", session,
			map[string]string{"code": code.Code, "siteName": "Home"}, &claim) == 201
	}, 5*time.Second, 200*time.Millisecond)

	select {
	case a := <-paired:
		require.Equal(t, signUp.Account.ID, a.ID)
		require.Equal(t, email, a.Email)
	case <-time.After(5 * time.Second):
		t.Fatal("the recorder was not told it was paired")
	}
	require.Eventually(t, func() bool { return agent.Status().Connected }, 5*time.Second, 20*time.Millisecond)
	require.Equal(t, claim.Site.ID, agent.Status().SiteID)

	// A viewer connects the way the console will.
	var conn struct {
		RecorderID        string
		RecorderPublicKey string
		Online            bool
		SiteAccessToken   string
		ICEServers        []ICEServer `json:"iceServers"`
		SignalURL         string      `json:"signalUrl"`
		SignalProtocol    string
	}
	require.Equal(t, 200, cloudCall(t, "POST", cloud+"/v1/sites/"+claim.Site.ID+"/connect", session, nil, &conn))
	require.True(t, conn.Online)
	pub, err := PublicKeyString(&key.PublicKey)
	require.NoError(t, err)
	require.Equal(t, pub, conn.RecorderPublicKey)

	dialer := websocket.Dialer{Subprotocols: []string{conn.SignalProtocol, conn.SiteAccessToken}}
	sig, res, err := dialer.Dial(conn.SignalURL, nil)
	require.NoError(t, err)
	res.Body.Close()
	defer sig.Close()
	require.Equal(t, conn.SignalProtocol, sig.Subprotocol())

	var ready message
	require.NoError(t, sig.ReadJSON(&ready))
	require.Equal(t, "ready", ready.Type)
	require.NotEmpty(t, ready.SID)

	se := webrtc.SettingEngine{}
	se.DetachDataChannels()
	se.SetIncludeLoopbackCandidate(true)
	pc, err := webrtc.NewAPI(webrtc.WithSettingEngine(se)).NewPeerConnection(webrtc.Configuration{})
	require.NoError(t, err)
	defer pc.Close()

	out := make(chan message, 64)
	go func() {
		for m := range out {
			if sig.WriteJSON(m) != nil {
				return
			}
		}
	}()
	defer close(out)
	pc.OnICECandidate(func(c *webrtc.ICECandidate) {
		if c != nil {
			init := c.ToJSON()
			out <- message{Type: "candidate", Candidate: &init}
		}
	})
	ctl, err := pc.CreateDataChannel("ctl", nil)
	require.NoError(t, err)
	ctlOpen := make(chan struct{})
	ctl.OnOpen(func() { close(ctlOpen) })

	offer, err := pc.CreateOffer(nil)
	require.NoError(t, err)
	require.NoError(t, pc.SetLocalDescription(offer))
	out <- message{Type: "offer", SDP: offer.SDP, Protocols: []string{TunnelProtocol}}

	in := make(chan message, 64)
	go func() {
		for {
			var m message
			if sig.ReadJSON(&m) != nil {
				close(in)
				return
			}
			in <- m
		}
	}()

	timeout := time.After(20 * time.Second)
connecting:
	for {
		select {
		case <-ctlOpen:
			break connecting
		case m, ok := <-in:
			require.True(t, ok, "signalling socket closed")
			switch m.Type {
			case "answer":
				require.Equal(t, ready.SID, m.SID)
				// The viewer checks the recorder vouched for this fingerprint.
				require.True(t, verifySig(&key.PublicKey,
					fingerprintContext+"|"+m.SID+"|"+sdpFingerprint(m.SDP), m.FingerprintSig))
				require.NoError(t, pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: m.SDP}))
			case "candidate":
				if m.Candidate != nil {
					require.NoError(t, pc.AddICECandidate(*m.Candidate))
				}
			case "reject":
				t.Fatalf("the recorder refused: %s", m.Reason)
			}
		case <-timeout:
			t.Fatal("the viewer did not connect")
		}
	}

	v := &viewer{t: t, pc: pc}
	payload := make([]byte, 200_000)
	rand.Read(payload) //nolint:errcheck
	resp := v.request("POST", "/v1/echo", nil, payload)
	require.Equal(t, 200, resp.status)
	require.True(t, bytes.Equal(payload, resp.body))
	require.Equal(t, signUp.Account.ID, resp.header.Get("X-Account"))
	require.Equal(t, "owner", resp.header.Get("X-Role"))

	sessions := agent.Sessions()
	require.Len(t, sessions, 1)
	require.Equal(t, email, sessions[0].Email)

	// Turning remote access off on the recorder unpairs it in the cloud.
	require.NoError(t, agent.Unpair())
	var sites struct {
		Sites []struct {
			Recorder *struct{ ID string }
		}
	}
	require.Eventually(t, func() bool {
		cloudCall(t, "GET", cloud+"/v1/sites", session, nil, &sites)
		return len(sites.Sites) == 1 && sites.Sites[0].Recorder == nil
	}, 5*time.Second, 100*time.Millisecond)
}
