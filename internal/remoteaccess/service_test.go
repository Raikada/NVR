package remoteaccess

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/rbac"
	"github.com/bluenviron/mediamtx/internal/store"
)

type serviceRig struct {
	t     *testing.T
	svc   *Service
	store *store.Store
	hub   *stubHub
	owner *store.LocalUser

	mu     sync.Mutex
	audits []defs.AuditLogEntryInput
}

func (r *serviceRig) actions() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, 0, len(r.audits))
	for _, a := range r.audits {
		out = append(out, a.Action+":"+string(a.Outcome))
	}
	return out
}

// newServiceRig builds a service against a stub hub and a stub of the
// cloud's pairing endpoint.
func newServiceRig(t *testing.T) *serviceRig {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	st, err := store.Open(filepath.Join(t.TempDir(), "recorder.db"))
	require.NoError(t, err)
	t.Cleanup(func() { st.Close() })

	r := &serviceRig{t: t, store: st}
	r.hub = newStubHub(t, &key.PublicKey, testJWKS(newTestCloudKey(t, "k1")))
	r.hub.account = &PairedAccount{ID: "acct_owner", Email: "owner@example.com", Name: "Olive Owner"}

	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost || req.URL.Path != "/v1/pairing/codes" {
			http.NotFound(w, req)
			return
		}
		var body struct {
			RecorderID string `json:"recorderId"`
			Name       string `json:"name"`
		}
		require.NoError(t, json.NewDecoder(req.Body).Decode(&body))
		require.Equal(t, testRecorder, body.RecorderID)
		require.Equal(t, "Front office", body.Name)
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(PairingCode{ //nolint:errcheck
			Code:       "K7QM-4XPD",
			ExpiresAt:  time.Now().Add(10 * time.Minute),
			ClaimURL:   "https://app.example/claim?code=K7QM-4XPD",
			ConnectURL: r.hub.url(),
		})
	}))
	t.Cleanup(api.Close)

	ctx := context.Background()
	require.NoError(t, st.SystemSettings.Upsert(ctx, settingEndpoint, api.URL, ""))

	r.owner = &store.LocalUser{
		ID: "user-owner", Username: "admin", PasswordHash: "x", IsAdmin: true, IsActive: true, RoleID: "role_admin",
	}
	require.NoError(t, st.LocalUsers.Insert(ctx, r.owner))

	r.svc, err = NewService(ServiceConfig{
		Store:      st,
		RecorderID: testRecorder,
		Key:        key,
		Version:    "1.2.3",
		Name:       func() string { return "Front office" },
		Handler:    http.NotFoundHandler(),
		StateDir:   t.TempDir(),
		Audit: func(in defs.AuditLogEntryInput) {
			r.mu.Lock()
			r.audits = append(r.audits, in)
			r.mu.Unlock()
		},
		includeLoopback: true,
	})
	require.NoError(t, err)
	t.Cleanup(r.svc.Close)
	return r
}

func (r *serviceRig) pair() {
	r.t.Helper()
	ctx := context.Background()
	st, err := r.svc.TurnOn(ctx, r.owner.ID)
	require.NoError(r.t, err)
	require.True(r.t, st.Enabled)
	require.Eventually(r.t, func() bool {
		return r.svc.Status(ctx).State == "connected"
	}, 5*time.Second, 10*time.Millisecond)
}

func tunnelInfo(sid, account, email string, role rbac.Role) *TunnelInfo {
	return &TunnelInfo{
		SessionID: sid,
		Token:     "token-" + sid,
		Claims: &SiteClaims{
			AccountID: account, Email: email, Name: "Name of " + email, Role: role,
			ExpiresAt: time.Now().Add(time.Minute),
		},
	}
}

func TestServiceOffByDefault(t *testing.T) {
	r := newServiceRig(t)
	r.svc.Start()
	st := r.svc.Status(context.Background())
	require.False(t, st.Enabled)
	require.Equal(t, "off", st.State)
	require.Empty(t, r.svc.Sessions())
	require.False(t, r.svc.CloseSession("nope"))
}

func TestServiceShowsCodeUntilClaimed(t *testing.T) {
	r := newServiceRig(t)
	r.hub.closeAs = 4003 // nobody has claimed the code yet
	ctx := context.Background()

	st, err := r.svc.TurnOn(ctx, r.owner.ID)
	require.NoError(t, err)
	require.True(t, st.Enabled)
	require.Equal(t, "pairing", st.State)
	require.Equal(t, "K7QM-4XPD", st.Pairing.Code)
	require.Equal(t, "https://app.example/claim?code=K7QM-4XPD", st.Pairing.ClaimURL)

	// The code did not outlive a restart: the page asks for a new one.
	r.svc.Close()
	r.svc.closed = false
	r.svc.pairing = nil
	r.svc.Start()
	st = r.svc.Status(ctx)
	require.Equal(t, "pairing", st.State)
	require.Nil(t, st.Pairing)
	require.Zero(t, st.Sessions)

	// Turning it off from here is not an unpairing.
	require.NoError(t, r.svc.TurnOff(ctx, r.owner.ID))
	require.Equal(t, "off", r.svc.Status(ctx).State)
	require.Empty(t, r.actions())
}

func TestServicePairing(t *testing.T) {
	r := newServiceRig(t)
	ctx := context.Background()
	r.pair()

	st := r.svc.Status(ctx)
	require.Nil(t, st.Pairing)
	require.Equal(t, "site_1", st.SiteID)
	require.Equal(t, "owner@example.com", st.Account.Email)
	require.NotNil(t, st.PairedAt)

	// The account that claimed the code is the user who started pairing.
	u, err := r.store.LocalUsers.GetByCloudAccount(ctx, "acct_owner")
	require.NoError(t, err)
	require.Equal(t, r.owner.ID, u.ID)
	require.Equal(t, []string{"remote.paired:success", "remote.user_linked:success"}, r.actions())

	// A restart reconnects without pairing again.
	r.svc.Close()
	r.svc.closed = false
	r.svc.Start()
	require.Eventually(t, func() bool {
		return r.svc.Status(ctx).State == "connected"
	}, 5*time.Second, 10*time.Millisecond)
	require.Len(t, r.actions(), 2)
}

func TestServiceTurnOff(t *testing.T) {
	r := newServiceRig(t)
	ctx := context.Background()
	r.pair()

	require.NoError(t, r.svc.TurnOff(ctx, r.owner.ID))
	r.hub.next("unpair")
	st := r.svc.Status(ctx)
	require.False(t, st.Enabled)
	require.Equal(t, "off", st.State)
	require.Empty(t, st.SiteID)
	require.Nil(t, st.Account)
	require.Contains(t, r.actions(), "remote.unpaired:success")

	// The link survives, so pairing again gives the same user.
	_, err := r.store.LocalUsers.GetByCloudAccount(ctx, "acct_owner")
	require.NoError(t, err)
}

func TestServiceUnpairedByCloud(t *testing.T) {
	r := newServiceRig(t)
	ctx := context.Background()
	r.pair()

	r.hub.out <- message{Type: "unpaired"}
	require.Eventually(t, func() bool {
		return r.svc.Status(ctx).State == "off"
	}, 5*time.Second, 10*time.Millisecond)
	st := r.svc.Status(ctx)
	require.Empty(t, st.SiteID)
	require.Contains(t, st.LastError, "removed")
	require.Contains(t, r.actions(), "remote.unpaired:success")
}

func TestServiceExchange(t *testing.T) {
	r := newServiceRig(t)
	ctx := context.Background()
	users := r.store.LocalUsers
	r.pair()

	// The owner gets the user they already are.
	info := tunnelInfo("s1", "acct_owner", "owner@example.com", rbac.RoleOwner)
	u, err := r.svc.Exchange(ctx, info, info.Token)
	require.NoError(t, err)
	require.Equal(t, r.owner.ID, u.ID)

	// A session exchanges its token once, and only its own token.
	_, err = r.svc.Exchange(ctx, info, info.Token)
	require.ErrorIs(t, err, ErrExchangeDenied)
	info = tunnelInfo("s2", "acct_owner", "owner@example.com", rbac.RoleOwner)
	_, err = r.svc.Exchange(ctx, info, "another-token")
	require.ErrorIs(t, err, ErrExchangeDenied)
	_, err = r.svc.Exchange(ctx, info, "")
	require.ErrorIs(t, err, ErrExchangeDenied)

	// A local administrator is never given less through the cloud.
	info = tunnelInfo("s3", "acct_owner", "owner@example.com", rbac.RoleViewer)
	_, err = r.svc.Exchange(ctx, info, info.Token)
	require.ErrorIs(t, err, ErrExchangeDenied)

	// Someone new gets a user of their own, with the cloud's role and
	// no password that works.
	info = tunnelInfo("s4", "acct_vera", "Vera@Example.com", rbac.RoleOperator)
	vera, err := r.svc.Exchange(ctx, info, info.Token)
	require.NoError(t, err)
	require.Equal(t, "vera@example.com", vera.Username)
	require.Equal(t, "role_operator", vera.RoleID)
	require.False(t, vera.IsAdmin)
	require.Equal(t, unusablePasswordHash, vera.PasswordHash)
	require.Equal(t, "acct_vera", vera.CloudAccountID)

	// The role follows the cloud.
	info = tunnelInfo("s5", "acct_vera", "vera@example.com", rbac.RoleViewer)
	u, err = r.svc.Exchange(ctx, info, info.Token)
	require.NoError(t, err)
	require.Equal(t, vera.ID, u.ID)
	require.Equal(t, "role_viewer", u.RoleID)

	// A local cap limits it.
	require.NoError(t, users.SetCloudRoleCap(ctx, vera.ID, "operator"))
	info = tunnelInfo("s6", "acct_vera", "vera@example.com", rbac.RoleAdmin)
	u, err = r.svc.Exchange(ctx, info, info.Token)
	require.NoError(t, err)
	require.Equal(t, "role_operator", u.RoleID)

	// A user disabled here is refused, at the door and at exchange.
	require.NoError(t, users.UpdateProfile(ctx, vera.ID, vera.DisplayName, false))
	info = tunnelInfo("s7", "acct_vera", "vera@example.com", rbac.RoleAdmin)
	require.Error(t, r.svc.authorize(info.Claims))
	_, err = r.svc.Exchange(ctx, info, info.Token)
	require.ErrorIs(t, err, ErrExchangeDenied)
	require.NoError(t, r.svc.authorize(tunnelInfo("s8", "acct_new", "n@example.com", rbac.RoleViewer).Claims))

	// An expired token is refused.
	info = tunnelInfo("s9", "acct_owner", "owner@example.com", rbac.RoleOwner)
	info.Claims.ExpiresAt = time.Now().Add(-time.Second)
	_, err = r.svc.Exchange(ctx, info, info.Token)
	require.ErrorIs(t, err, ErrExchangeDenied)

	// A username already taken by an unlinked user is not taken over.
	require.NoError(t, users.Insert(ctx, &store.LocalUser{
		ID: "user-sam", Username: "sam@example.com", PasswordHash: "x", IsActive: true, RoleID: "role_viewer",
	}))
	info = tunnelInfo("s10", "acct_sam", "sam@example.com", rbac.RoleViewer)
	u, err = r.svc.Exchange(ctx, info, info.Token)
	require.NoError(t, err)
	require.NotEqual(t, "user-sam", u.ID)
	require.Equal(t, "sam@example.com-cloud", u.Username)

	require.Contains(t, r.actions(), "remote.cloud_exchange:success")
	require.Contains(t, r.actions(), "remote.cloud_exchange:denied")
}

func TestCappedRole(t *testing.T) {
	require.Equal(t, rbac.RoleOwner, cappedRole(rbac.RoleOwner, ""))
	require.Equal(t, rbac.RoleOwner, cappedRole(rbac.RoleOwner, "nonsense"))
	require.Equal(t, rbac.RoleOperator, cappedRole(rbac.RoleOwner, "operator"))
	require.Equal(t, rbac.RoleViewer, cappedRole(rbac.RoleViewer, "admin"))
	require.Equal(t, rbac.RoleViewer, cappedRole(rbac.RoleAudit, "viewer"))
	require.Equal(t, rbac.RoleAudit, cappedRole(rbac.RoleAudit, "operator"))
}
