package remoteaccess

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/logger"
	"github.com/bluenviron/mediamtx/internal/store"
)

// TestBrowserHarness is a stand-in recorder for trying the cloud
// console's tunnel from a real browser without a recorder: the remote
// access service with a small handler behind it. It asks the cloud at
// RAIKADA_CLOUD_URL for a pairing code, writes it to the file named by
// RAIKADA_HARNESS_CODE_FILE, and serves until RAIKADA_HARNESS_MINUTES
// (default 30) have passed. Skipped unless RAIKADA_HARNESS is set.
//
// With RAIKADA_HARNESS_UPSTREAM (a recorder's API address, e.g.
// https://127.0.0.1:9997) every tunnel request is passed on to that
// recorder, and the exchange signs in there as RAIKADA_HARNESS_USER
// with RAIKADA_HARNESS_PASSWORD. That puts a real recorder API behind
// the tunnel when the recorder itself runs somewhere a browser cannot
// reach by WebRTC, such as a container on a Mac.
func TestBrowserHarness(t *testing.T) {
	cloud := os.Getenv("RAIKADA_CLOUD_URL")
	if os.Getenv("RAIKADA_HARNESS") == "" || cloud == "" {
		t.Skip("RAIKADA_HARNESS and RAIKADA_CLOUD_URL are not set")
	}
	minutes, _ := strconv.Atoi(os.Getenv("RAIKADA_HARNESS_MINUTES"))
	if minutes <= 0 {
		minutes = 30
	}

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	st, err := store.Open(filepath.Join(t.TempDir(), "recorder.db"))
	require.NoError(t, err)
	defer st.Close()
	ctx := context.Background()
	require.NoError(t, st.SystemSettings.Upsert(ctx, settingEndpoint, cloud, ""))
	owner := &store.LocalUser{ID: "user-owner", Username: "admin", PasswordHash: "x", IsAdmin: true, IsActive: true, RoleID: "role_admin"}
	require.NoError(t, st.LocalUsers.Insert(ctx, owner))

	var svc *Service
	upgrader := websocket.Upgrader{}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/auth/cloud-exchange", func(w http.ResponseWriter, r *http.Request) {
		info, ok := TunnelFromContext(r.Context())
		if !ok {
			http.NotFound(w, r)
			return
		}
		var body struct {
			SiteAccessToken string `json:"siteAccessToken"`
		}
		json.NewDecoder(r.Body).Decode(&body) //nolint:errcheck
		u, err := svc.Exchange(r.Context(), info, body.SiteAccessToken)
		w.Header().Set("Content-Type", "application/json")
		if err != nil {
			status := http.StatusInternalServerError
			if errors.Is(err, ErrExchangeDenied) {
				status = http.StatusForbidden
			}
			w.WriteHeader(status)
			json.NewEncoder(w).Encode(map[string]string{"status": "error", "error": err.Error()}) //nolint:errcheck
			return
		}
		json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
			"access_token": "harness-session",
			"expires_at":   time.Now().Add(time.Hour),
			"user":         map[string]any{"id": u.ID, "username": u.Username, "role": "admin", "is_active": true},
		})
	})
	mux.HandleFunc("/v1/echo", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
			"method": r.Method, "path": r.URL.RequestURI(), "authorization": r.Header.Get("Authorization"),
			"remote": r.RemoteAddr, "body": string(body), "length": len(body),
		})
	})
	mux.HandleFunc("GET /v1/big", func(w http.ResponseWriter, r *http.Request) {
		n, _ := strconv.Atoi(r.URL.Query().Get("n"))
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.Itoa(n))
		chunk := make([]byte, 64*1024)
		for i := range chunk {
			chunk[i] = byte(i)
		}
		for n > 0 {
			k := min(n, len(chunk))
			if _, err := w.Write(chunk[:k]); err != nil {
				return
			}
			n -= k
		}
	})
	mux.HandleFunc("GET /v1/events/stream", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.(http.Flusher).Flush()
		for i := 0; ; i++ {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(500 * time.Millisecond):
				fmt.Fprintf(w, "data: {\"n\":%d}\n\n", i)
				w.(http.Flusher).Flush()
			}
		}
	})
	mux.HandleFunc("GET /v1/ws", func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		for {
			kind, msg, err := ws.ReadMessage()
			if err != nil {
				return
			}
			if ws.WriteMessage(kind, append([]byte("echo:"), msg...)) != nil {
				return
			}
		}
	})
	mux.HandleFunc("GET /v1/picture.svg", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/svg+xml")
		io.WriteString(w, `<svg xmlns="http://www.w3.org/2000/svg" width="40" height="30"><rect width="40" height="30" fill="green"/></svg>`) //nolint:errcheck
	})

	var handler http.Handler = mux
	if upstream := os.Getenv("RAIKADA_HARNESS_UPSTREAM"); upstream != "" {
		handler = upstreamHandler(t, upstream, func(r *http.Request, token string) error {
			info, ok := TunnelFromContext(r.Context())
			if !ok {
				return errors.New("not a tunnel request")
			}
			_, err := svc.Exchange(r.Context(), info, token)
			return err
		})
	}

	svc, err = NewService(ServiceConfig{
		Store:           st,
		RecorderID:      uuid.Must(uuid.NewV7()).String(),
		Key:             key,
		Version:         "0.0.0-harness",
		Name:            func() string { return "Harness recorder" },
		Handler:         handler,
		StateDir:        t.TempDir(),
		Log:             testLog{t},
		includeLoopback: true,
	})
	require.NoError(t, err)
	defer svc.Close()

	status, err := svc.TurnOn(ctx, owner.ID)
	require.NoError(t, err)
	require.NotNil(t, status.Pairing)
	t.Logf("pairing code: %s", status.Pairing.Code)
	if f := os.Getenv("RAIKADA_HARNESS_CODE_FILE"); f != "" {
		require.NoError(t, os.WriteFile(f, []byte(status.Pairing.Code), 0o600))
	}
	time.Sleep(time.Duration(minutes) * time.Minute)
}

// testLog writes the service's log lines to the test's output.
type testLog struct{ t *testing.T }

func (l testLog) Log(_ logger.Level, format string, args ...any) {
	l.t.Logf(format, args...)
}

// upstreamHandler passes requests to a recorder's API. The exchange is
// checked by check and then answered with a sign-in at that recorder.
func upstreamHandler(t *testing.T, upstream string, check func(*http.Request, string) error) http.Handler {
	target, err := url.Parse(upstream)
	require.NoError(t, err)
	transport := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}} //nolint:gosec
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.Transport = transport
	proxy.FlushInterval = -1
	client := &http.Client{Transport: transport}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/auth/cloud-exchange" {
			r.Host = target.Host
			proxy.ServeHTTP(w, r)
			return
		}
		var body struct {
			SiteAccessToken string `json:"siteAccessToken"`
		}
		json.NewDecoder(r.Body).Decode(&body) //nolint:errcheck
		w.Header().Set("Content-Type", "application/json")
		if err := check(r, body.SiteAccessToken); err != nil {
			w.WriteHeader(http.StatusForbidden)
			json.NewEncoder(w).Encode(map[string]string{"status": "error", "error": err.Error()}) //nolint:errcheck
			return
		}
		login, _ := json.Marshal(map[string]string{
			"username": os.Getenv("RAIKADA_HARNESS_USER"), "password": os.Getenv("RAIKADA_HARNESS_PASSWORD"),
		})
		res, err := client.Post(upstream+"/v1/auth/login", "application/json", bytes.NewReader(login))
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer res.Body.Close()
		w.WriteHeader(res.StatusCode)
		io.Copy(w, res.Body) //nolint:errcheck
	})
}
