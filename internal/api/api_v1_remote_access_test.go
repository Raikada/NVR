package api //nolint:revive

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/conf"
	"github.com/bluenviron/mediamtx/internal/identity"
	"github.com/bluenviron/mediamtx/internal/rbac"
	"github.com/bluenviron/mediamtx/internal/remoteaccess"
	"github.com/bluenviron/mediamtx/internal/store"
	"github.com/bluenviron/mediamtx/internal/test"
)

const remoteAccessURL = "http://localhost:9997/v1/remote-access"

// startRemoteAccessAPI is an API with users, an identity and a stub of
// the cloud's pairing endpoint. The hub address the stub gives is one
// nothing listens on: the recorder shows its code and keeps trying.
func startRemoteAccessAPI(t *testing.T) (*API, *http.Client, string) {
	t.Helper()
	la, dir := newTestLocalAuth(t)
	pw, err := la.BootstrapIfEmpty(context.Background())
	require.NoError(t, err)
	st, err := store.Open(filepath.Join(dir, "recorder.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	id, err := identity.Open(filepath.Join(dir, "identity"))
	require.NoError(t, err)

	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/pairing/codes" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
			"code":       "K7QM-4XPD",
			"expiresAt":  time.Now().Add(10 * time.Minute),
			"claimUrl":   "https://app.example/claim?code=K7QM-4XPD",
			"connectUrl": "ws://127.0.0.1:1/v1/recorder",
		})
	}))
	t.Cleanup(cloud.Close)
	require.NoError(t, st.SystemSettings.Upsert(context.Background(), "remote_access.endpoint", cloud.URL, ""))

	a := &API{
		Address:      "localhost:9997",
		ReadTimeout:  conf.Duration(10 * time.Second),
		WriteTimeout: conf.Duration(10 * time.Second),
		Conf:         tempConf(t, "api: yes\n"),
		AuthManager:  test.NilAuthManager,
		LocalAuth:    la,
		Store:        st,
		Identity:     id,
		Parent:       &testParent{},
	}
	require.NoError(t, a.Initialize())
	t.Cleanup(a.Close)
	tr := &http.Transport{}
	t.Cleanup(tr.CloseIdleConnections)
	return a, &http.Client{Transport: tr}, pw
}

func TestRemoteAccessSettings(t *testing.T) {
	_, hc, pw := startRemoteAccessAPI(t)
	admin := loginForToken(t, hc, pw)

	var st remoteaccess.ServiceStatus
	res, body := authedJSON(t, hc, http.MethodGet, remoteAccessURL, admin, "")
	require.Equal(t, http.StatusOK, res.StatusCode, "%s", body)
	require.NoError(t, json.Unmarshal(body, &st))
	require.False(t, st.Enabled)
	require.Equal(t, "off", st.State)

	// Only owners and administrators manage it.
	res, body = authedJSON(t, hc, http.MethodPost, "http://localhost:9997/v1/users", admin,
		`{"username":"op","password":"Longenough-12345","role":"operator"}`)
	require.Equal(t, http.StatusCreated, res.StatusCode, "%s", body)
	res, body = authedJSON(t, hc, http.MethodPost, "http://localhost:9997/v1/auth/login", "",
		`{"username":"op","password":"Longenough-12345"}`)
	require.Equal(t, http.StatusOK, res.StatusCode, "%s", body)
	var login struct {
		AccessToken string `json:"access_token"`
	}
	require.NoError(t, json.Unmarshal(body, &login))
	for _, c := range [][2]string{
		{http.MethodGet, remoteAccessURL},
		{http.MethodPost, remoteAccessURL},
		{http.MethodPost, remoteAccessURL + "/pairing-code"},
		{http.MethodGet, remoteAccessURL + "/sessions"},
		{http.MethodDelete, remoteAccessURL + "/sessions/s1"},
	} {
		res, _ = authedJSON(t, hc, c[0], c[1], login.AccessToken, `{"enabled":true}`)
		require.Equal(t, http.StatusForbidden, res.StatusCode, "%s %s", c[0], c[1])
	}

	res, _ = authedJSON(t, hc, http.MethodPost, remoteAccessURL, admin, `{}`)
	require.Equal(t, http.StatusBadRequest, res.StatusCode)

	// Turning it on shows a pairing code.
	res, body = authedJSON(t, hc, http.MethodPost, remoteAccessURL, admin, `{"enabled":true}`)
	require.Equal(t, http.StatusOK, res.StatusCode, "%s", body)
	st = remoteaccess.ServiceStatus{}
	require.NoError(t, json.Unmarshal(body, &st))
	require.True(t, st.Enabled)
	require.Equal(t, "pairing", st.State)
	require.Equal(t, "K7QM-4XPD", st.Pairing.Code)

	res, body = authedJSON(t, hc, http.MethodPost, remoteAccessURL+"/pairing-code", admin, "")
	require.Equal(t, http.StatusOK, res.StatusCode, "%s", body)

	res, body = authedJSON(t, hc, http.MethodGet, remoteAccessURL+"/sessions", admin, "")
	require.Equal(t, http.StatusOK, res.StatusCode)
	require.JSONEq(t, `{"items":[]}`, string(body))
	res, _ = authedJSON(t, hc, http.MethodDelete, remoteAccessURL+"/sessions/nope", admin, "")
	require.Equal(t, http.StatusNotFound, res.StatusCode)

	res, body = authedJSON(t, hc, http.MethodPost, remoteAccessURL, admin, `{"enabled":false}`)
	require.Equal(t, http.StatusOK, res.StatusCode, "%s", body)
	st = remoteaccess.ServiceStatus{}
	require.NoError(t, json.Unmarshal(body, &st))
	require.False(t, st.Enabled)
	require.Equal(t, "off", st.State)
	require.Nil(t, st.Pairing)
}

// tunnelDo sends a request to the API the way the tunnel does: straight
// to the router, marked with the session it came through.
func tunnelDo(a *API, info *remoteaccess.TunnelInfo, method, path, token, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.RemoteAddr = info.RemoteAddr()
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	a.httpServer.Handler.ServeHTTP(w, req.WithContext(remoteaccess.WithTunnel(req.Context(), info)))
	return w
}

func TestCloudExchange(t *testing.T) {
	a, hc, _ := startRemoteAccessAPI(t)
	const exchangeURL = "http://localhost:9997/v1/auth/cloud-exchange"

	// Off the tunnel the endpoint does not exist.
	res, _ := authedJSON(t, hc, http.MethodPost, exchangeURL, "", `{"siteAccessToken":"x"}`)
	require.Equal(t, http.StatusNotFound, res.StatusCode)

	info := &remoteaccess.TunnelInfo{
		SessionID: "0b9d6f0e-5a55-4c0c-9d0e-6f2f1f0a7c11",
		Token:     "site-access-token",
		Claims: &remoteaccess.SiteClaims{
			AccountID: "acct_vera", Email: "vera@example.com", Name: "Vera", Role: rbac.RoleOperator,
			ExpiresAt: time.Now().Add(time.Minute),
		},
	}

	w := tunnelDo(a, info, http.MethodPost, "/v1/auth/cloud-exchange", "", `{"siteAccessToken":"wrong"}`)
	require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())

	w = tunnelDo(a, info, http.MethodPost, "/v1/auth/cloud-exchange", "", `{"siteAccessToken":"site-access-token"}`)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var out struct {
		AccessToken string `json:"access_token"`
		User        struct {
			Username string `json:"username"`
			Role     string `json:"role"`
		} `json:"user"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
	require.NotEmpty(t, out.AccessToken)
	require.Equal(t, "vera@example.com", out.User.Username)
	require.Equal(t, "operator", out.User.Role)

	// A session exchanges its token once.
	w = tunnelDo(a, info, http.MethodPost, "/v1/auth/cloud-exchange", "", `{"siteAccessToken":"site-access-token"}`)
	require.Equal(t, http.StatusForbidden, w.Code)

	// The session it got is an ordinary one, over the tunnel and off it.
	w = tunnelDo(a, info, http.MethodGet, "/v1/auth/me", out.AccessToken, "")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var me struct {
		User struct {
			Role string `json:"role"`
		} `json:"user"`
		Permissions []string `json:"permissions"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &me))
	require.Equal(t, "operator", me.User.Role)
	require.Contains(t, me.Permissions, "camera.ptz")
	require.NotContains(t, me.Permissions, "remote_access.manage")

	w = tunnelDo(a, info, http.MethodGet, "/v1/remote-access", out.AccessToken, "")
	require.Equal(t, http.StatusForbidden, w.Code)
}

func TestCloudNotificationTarget(t *testing.T) {
	a, hc, pw := startRemoteAccessAPI(t)
	admin := loginForToken(t, hc, pw)
	ctx := context.Background()

	cloudTargets := func() []*store.NotificationTarget {
		all, err := a.Store.NotificationTargets.List(ctx)
		require.NoError(t, err)
		var out []*store.NotificationTarget
		for _, tg := range all {
			if tg.Kind == "cloud" {
				out = append(out, tg)
			}
		}
		return out
	}
	notifications := func(body []byte) bool {
		var st struct {
			Notifications bool `json:"notifications"`
		}
		require.NoError(t, json.Unmarshal(body, &st))
		return st.Notifications
	}

	// Not paired: nothing to tell.
	a.syncCloudNotifications(ctx)
	require.Empty(t, cloudTargets())

	// Paired: the target appears, subscribed to everything.
	require.NoError(t, a.Store.SystemSettings.Upsert(ctx, "remote_access.site_id", "site_1", ""))
	a.syncCloudNotifications(ctx)
	a.syncCloudNotifications(ctx)
	targets := cloudTargets()
	require.Len(t, targets, 1)
	require.True(t, targets[0].Enabled)
	require.Equal(t, "Phones and browsers", targets[0].Name)
	subs, err := a.Store.NotificationSubscriptions.ListAllJoined(ctx)
	require.NoError(t, err)
	require.Len(t, subs, 1)
	require.Equal(t, targets[0].ID, subs[0].TargetID)
	require.Empty(t, subs[0].MinSeverity)

	res, body := authedJSON(t, hc, http.MethodGet, remoteAccessURL, admin, "")
	require.Equal(t, http.StatusOK, res.StatusCode)
	require.True(t, notifications(body))

	// Off and on again from the remote access settings.
	res, body = authedJSON(t, hc, http.MethodPost, remoteAccessURL, admin, `{"notifications":false}`)
	require.Equal(t, http.StatusOK, res.StatusCode, "%s", body)
	require.False(t, notifications(body))
	require.Empty(t, cloudTargets())
	a.syncCloudNotifications(ctx)
	require.Empty(t, cloudTargets())

	res, body = authedJSON(t, hc, http.MethodPost, remoteAccessURL, admin, `{"notifications":true}`)
	require.Equal(t, http.StatusOK, res.StatusCode, "%s", body)
	require.True(t, notifications(body))
	require.Len(t, cloudTargets(), 1)

	// Deleting it among the targets is turning it off: it does not come back.
	require.NoError(t, a.Store.NotificationTargets.Delete(ctx, cloudTargets()[0].ID))
	a.syncCloudNotifications(ctx)
	require.Empty(t, cloudTargets())
	res, body = authedJSON(t, hc, http.MethodGet, remoteAccessURL, admin, "")
	require.Equal(t, http.StatusOK, res.StatusCode)
	require.False(t, notifications(body))

	// Unpairing takes it away, whatever the choice was.
	res, _ = authedJSON(t, hc, http.MethodPost, remoteAccessURL, admin, `{"notifications":true}`)
	require.Equal(t, http.StatusOK, res.StatusCode)
	require.Len(t, cloudTargets(), 1)
	require.NoError(t, a.Store.SystemSettings.Upsert(ctx, "remote_access.site_id", "", ""))
	a.syncCloudNotifications(ctx)
	require.Empty(t, cloudTargets())
}
