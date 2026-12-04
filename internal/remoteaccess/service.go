package remoteaccess

import (
	"context"
	"crypto/ecdsa"
	"crypto/subtle"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/logger"
	"github.com/bluenviron/mediamtx/internal/rbac"
	"github.com/bluenviron/mediamtx/internal/store"
)

// Settings the service keeps in system_settings.
const (
	settingEnabled      = "remote_access.enabled"
	settingEndpoint     = "remote_access.endpoint"
	settingMaxSessions  = "remote_access.max_sessions"
	settingConnectURL   = "remote_access.connect_url"
	settingSiteID       = "remote_access.site_id"
	settingAccountID    = "remote_access.account_id"
	settingAccountEmail = "remote_access.account_email"
	settingAccountName  = "remote_access.account_name"
	settingPairedAt     = "remote_access.paired_at"
	settingStartedBy    = "remote_access.started_by"

	// DefaultEndpoint is the cloud a recorder pairs with unless
	// remote_access.endpoint says otherwise.
	DefaultEndpoint = "https://api.raikada.com"

	// unusablePasswordHash is stored for users created by linking. It
	// is not a hash, so no password matches it.
	unusablePasswordHash = "!cloud-linked"

	settingsTimeout = 10 * time.Second
)

// ErrExchangeDenied is returned by Exchange when the recorder refuses
// to give a viewer a session.
var ErrExchangeDenied = errors.New("remote access denied")

// ServiceConfig is what a Service needs.
type ServiceConfig struct {
	Store *store.Store
	// RecorderID and Key are the recorder's identity.
	RecorderID string
	Key        *ecdsa.PrivateKey
	// Version is the recorder's software version.
	Version string
	// Name returns the recorder's name, offered to the cloud as the
	// site's default name.
	Name func() string
	// Handler is the recorder's API handler.
	Handler http.Handler
	// StateDir is where the cloud's keys are cached.
	StateDir string
	// Audit, when set, receives the service's audit entries.
	Audit func(defs.AuditLogEntryInput)
	// HTTPClient is used to ask the cloud for pairing codes. Nil: the
	// default client.
	HTTPClient *http.Client
	Log        logger.Writer
	// OnBinding, when set, is called after the recorder was paired or
	// unpaired. It runs on its own goroutine.
	OnBinding func()

	includeLoopback bool
}

// ServiceStatus is what the settings page shows.
type ServiceStatus struct {
	Enabled bool `json:"enabled"`
	// State is "off", "pairing" (waiting for a code to be claimed),
	// "connecting", "connected" or "update_required".
	State    string `json:"state"`
	Endpoint string `json:"endpoint"`
	SiteID   string `json:"site_id,omitempty"`
	// Account is the cloud account that claimed the recorder.
	Account  *PairedAccount `json:"account,omitempty"`
	PairedAt *time.Time     `json:"paired_at,omitempty"`
	// Pairing is the code to show, while one is waiting to be claimed.
	Pairing     *PairingCode `json:"pairing,omitempty"`
	LastError   string       `json:"last_error,omitempty"`
	MinVersion  string       `json:"min_version,omitempty"`
	MaxSessions int          `json:"max_sessions"`
	Sessions    int          `json:"sessions"`
}

// Service runs remote access for a recorder: it keeps the settings and
// the pairing, runs the agent while remote access is on, and maps cloud
// accounts to local users.
type Service struct {
	cfg ServiceConfig

	mu      sync.Mutex
	closed  bool
	agent   *Agent
	cancel  context.CancelFunc
	done    chan struct{}
	pairing *PairingCode
	expiry  *time.Timer
	lastErr string
}

// NewService returns a service. Start runs it.
func NewService(cfg ServiceConfig) (*Service, error) {
	if cfg.Store == nil || cfg.RecorderID == "" || cfg.Key == nil || cfg.Handler == nil {
		return nil, errors.New("remoteaccess: store, recorder id, key and handler are required")
	}
	return &Service{cfg: cfg}, nil
}

func (s *Service) log(level logger.Level, format string, args ...any) {
	if s.cfg.Log != nil {
		s.cfg.Log.Log(level, "[remote access] "+format, args...)
	}
}

func (s *Service) audit(in defs.AuditLogEntryInput) {
	if s.cfg.Audit != nil {
		in.ResourceKind = "remote_access"
		s.cfg.Audit(in)
	}
}

func (s *Service) setting(ctx context.Context, key string) string {
	row, err := s.cfg.Store.SystemSettings.Get(ctx, key)
	if err != nil || row == nil {
		return ""
	}
	return row.Value
}

func (s *Service) endpoint(ctx context.Context) string {
	if v := strings.TrimSpace(s.setting(ctx, settingEndpoint)); v != "" {
		return v
	}
	return DefaultEndpoint
}

// Start connects to the cloud if remote access is on and the recorder
// is paired. It does not block.
func (s *Service) Start() {
	ctx, cancel := context.WithTimeout(context.Background(), settingsTimeout)
	defer cancel()

	enabled, _ := s.cfg.Store.SystemSettings.GetBool(ctx, settingEnabled, false)
	if !enabled || s.setting(ctx, settingSiteID) == "" {
		// On but never claimed: the pairing code did not outlive the
		// restart, and without one the cloud will not hold the socket.
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.startAgentLocked(ctx); err != nil {
		s.lastErr = err.Error()
		s.log(logger.Error, "not started: %v", err)
	}
}

// Close stops the agent. Settings and the pairing are kept.
func (s *Service) Close() {
	s.mu.Lock()
	s.closed = true
	done := s.stopAgentLocked()
	s.mu.Unlock()
	if done != nil {
		<-done
	}
}

// startAgentLocked starts the agent, replacing one that is running.
func (s *Service) startAgentLocked(ctx context.Context) error {
	if s.closed {
		return errors.New("remote access is shutting down")
	}
	connectURL := s.setting(ctx, settingConnectURL)
	if connectURL == "" {
		return errors.New("no cloud connection address is stored; pair the recorder again")
	}
	maxSessions, _ := s.cfg.Store.SystemSettings.GetInt(ctx, settingMaxSessions, defaultMaxSessions)

	old := s.stopAgentLocked()
	if old != nil {
		// The agent's callbacks take s.mu, so wait for it unlocked.
		s.mu.Unlock()
		<-old
		s.mu.Lock()
		if s.closed {
			return errors.New("remote access is shutting down")
		}
	}

	agent, err := New(Config{
		RecorderID:      s.cfg.RecorderID,
		Key:             s.cfg.Key,
		Version:         s.cfg.Version,
		ConnectURL:      connectURL,
		Issuer:          s.endpoint(ctx),
		Handler:         s.cfg.Handler,
		StateDir:        s.cfg.StateDir,
		MaxSessions:     maxSessions,
		Authorize:       s.authorize,
		OnPaired:        s.onPaired,
		OnSessionStart:  s.onSessionStart,
		OnSessionEnd:    s.onSessionEnd,
		Log:             s.cfg.Log,
		includeLoopback: s.cfg.includeLoopback,
	})
	if err != nil {
		return err
	}

	runCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	s.agent, s.cancel, s.done = agent, cancel, done
	s.lastErr = ""
	go func() {
		defer close(done)
		if err := agent.Run(runCtx); errors.Is(err, ErrUnpaired) {
			s.onUnpairedByCloud(agent)
		}
	}()
	return nil
}

// stopAgentLocked stops the agent and returns the channel that closes
// once it has stopped, or nil if none was running.
func (s *Service) stopAgentLocked() chan struct{} {
	if s.expiry != nil {
		s.expiry.Stop()
		s.expiry = nil
	}
	if s.agent == nil {
		return nil
	}
	s.cancel()
	done := s.done
	s.agent, s.cancel, s.done = nil, nil, nil
	return done
}

// TurnOn turns remote access on. If the recorder is not paired it asks
// the cloud for a pairing code, which the status then carries until it
// is claimed or runs out; calling TurnOn again asks for a fresh code.
// userID is the local user doing it: the account that claims the code
// is linked to them.
func (s *Service) TurnOn(ctx context.Context, userID string) (*ServiceStatus, error) {
	if s.setting(ctx, settingSiteID) != "" {
		// Paired already: make sure it is on and running.
		if err := s.cfg.Store.SystemSettings.Upsert(ctx, settingEnabled, "true", userID); err != nil {
			return nil, err
		}
		s.mu.Lock()
		var err error
		if s.agent == nil {
			err = s.startAgentLocked(ctx)
		}
		s.mu.Unlock()
		if err != nil {
			return nil, err
		}
		return s.Status(ctx), nil
	}

	name := ""
	if s.cfg.Name != nil {
		name = s.cfg.Name()
	}
	code, err := RequestPairingCode(ctx, s.cfg.HTTPClient, s.endpoint(ctx), s.cfg.RecorderID, s.cfg.Key, name)
	if err != nil {
		return nil, err
	}
	if err := s.cfg.Store.SystemSettings.UpsertMany(ctx, map[string]string{
		settingEnabled:    "true",
		settingConnectURL: code.ConnectURL,
		settingStartedBy:  userID,
	}, userID); err != nil {
		return nil, err
	}

	s.mu.Lock()
	err = s.startAgentLocked(ctx)
	if err == nil {
		s.pairing = code
		agent := s.agent
		// Without a live code the cloud drops an unpaired recorder, so
		// stop trying once this one has run out.
		s.expiry = time.AfterFunc(time.Until(code.ExpiresAt), func() { s.onCodeExpired(agent) })
	}
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return s.Status(ctx), nil
}

func (s *Service) onCodeExpired(agent *Agent) {
	s.mu.Lock()
	if s.agent != agent || s.pairing == nil {
		s.mu.Unlock()
		return
	}
	s.pairing = nil
	s.lastErr = "the pairing code ran out before it was used"
	done := s.stopAgentLocked()
	s.mu.Unlock()
	if done != nil {
		<-done
	}
}

// TurnOff turns remote access off: it tells the cloud the recorder is
// leaving its site, disconnects everyone, and forgets the pairing.
// Linked users stay, so pairing again gives the same people the same
// accounts.
func (s *Service) TurnOff(ctx context.Context, userID string) error {
	wasPaired := s.setting(ctx, settingSiteID) != ""

	s.mu.Lock()
	if s.agent != nil && wasPaired {
		if err := s.agent.Unpair(); err != nil {
			// Offline: the cloud still lists the recorder until it is
			// removed there or paired again.
			s.log(logger.Warn, "the cloud was not told the recorder is leaving: %v", err)
		}
	}
	s.pairing = nil
	s.lastErr = ""
	done := s.stopAgentLocked()
	s.mu.Unlock()
	if done != nil {
		<-done
	}

	if err := s.clearBinding(ctx, userID); err != nil {
		return err
	}
	s.bindingChanged()
	if wasPaired {
		s.audit(defs.AuditLogEntryInput{
			ActorKind: defs.AuditActorKindLocalUser,
			ActorID:   userID,
			Action:    "remote.unpaired",
			Outcome:   defs.AuditOutcomeSuccess,
			Attributes: map[string]string{
				"by": "recorder",
			},
		})
	}
	return nil
}

func (s *Service) clearBinding(ctx context.Context, userID string) error {
	return s.cfg.Store.SystemSettings.UpsertMany(ctx, map[string]string{
		settingEnabled:      "false",
		settingConnectURL:   "",
		settingSiteID:       "",
		settingAccountID:    "",
		settingAccountEmail: "",
		settingAccountName:  "",
		settingPairedAt:     "",
		settingStartedBy:    "",
	}, userID)
}

func (s *Service) bindingChanged() {
	if s.cfg.OnBinding != nil {
		go s.cfg.OnBinding()
	}
}

// Paired says whether a cloud account has claimed the recorder.
func (s *Service) Paired(ctx context.Context) bool {
	return s.setting(ctx, settingSiteID) != ""
}

// SendAlert hands an alert to the cloud, which tells the site's people
// on their phones and browsers. It fails while remote access is off or
// the cloud cannot be reached.
func (s *Service) SendAlert(al Alert) error {
	s.mu.Lock()
	agent := s.agent
	s.mu.Unlock()
	if agent == nil {
		return errors.New("remote access is off")
	}
	return agent.SendAlert(al)
}

// onUnpairedByCloud runs when the cloud says the recorder was removed
// from its site.
func (s *Service) onUnpairedByCloud(agent *Agent) {
	s.mu.Lock()
	if s.agent != agent {
		s.mu.Unlock()
		return
	}
	s.pairing = nil
	s.stopAgentLocked()
	s.lastErr = "the recorder was removed from its site in the Raikada app"
	s.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), settingsTimeout)
	defer cancel()
	if err := s.clearBinding(ctx, ""); err != nil {
		s.log(logger.Error, "forgetting the pairing: %v", err)
	}
	s.bindingChanged()
	s.log(logger.Info, "unpaired by the cloud; remote access is off")
	s.audit(defs.AuditLogEntryInput{
		ActorKind:  defs.AuditActorKindSystem,
		Action:     "remote.unpaired",
		Outcome:    defs.AuditOutcomeSuccess,
		Attributes: map[string]string{"by": "cloud"},
	})
}

// onPaired runs each time the cloud welcomes the recorder with the
// account that claimed it.
func (s *Service) onPaired(siteID string, account PairedAccount) {
	ctx, cancel := context.WithTimeout(context.Background(), settingsTimeout)
	defer cancel()

	s.mu.Lock()
	if s.expiry != nil {
		s.expiry.Stop()
		s.expiry = nil
	}
	s.pairing = nil
	s.mu.Unlock()

	if s.setting(ctx, settingSiteID) == siteID && s.setting(ctx, settingAccountID) == account.ID {
		return
	}
	startedBy := s.setting(ctx, settingStartedBy)
	if err := s.cfg.Store.SystemSettings.UpsertMany(ctx, map[string]string{
		settingSiteID:       siteID,
		settingAccountID:    account.ID,
		settingAccountEmail: account.Email,
		settingAccountName:  account.Name,
		settingPairedAt:     store.Now(),
		settingStartedBy:    "",
	}, startedBy); err != nil {
		s.log(logger.Error, "saving the pairing: %v", err)
		return
	}
	s.bindingChanged()
	s.log(logger.Info, "paired with %s (site %s)", account.Email, siteID)
	s.audit(defs.AuditLogEntryInput{
		ActorKind: defs.AuditActorKindCloudUser,
		ActorID:   account.ID,
		Action:    "remote.paired",
		Outcome:   defs.AuditOutcomeSuccess,
		Attributes: map[string]string{
			"site_id":       siteID,
			"account_email": account.Email,
			"started_by":    startedBy,
		},
	})

	// The person who claimed the code is the person who started
	// pairing: make them the same user here.
	if startedBy == "" {
		return
	}
	if err := s.cfg.Store.LocalUsers.LinkCloudAccount(ctx, startedBy, account.ID); err != nil {
		s.log(logger.Warn, "linking %s to the user who started pairing: %v", account.Email, err)
		return
	}
	s.audit(defs.AuditLogEntryInput{
		ActorKind: defs.AuditActorKindCloudUser,
		ActorID:   account.ID,
		Action:    "remote.user_linked",
		Outcome:   defs.AuditOutcomeSuccess,
		Attributes: map[string]string{
			"user_id":       startedBy,
			"account_email": account.Email,
			"how":           "pairing",
		},
	})
}

func sessionAttributes(si SessionInfo) map[string]string {
	return map[string]string{
		"session_id":    si.ID,
		"account_email": si.Email,
		"role":          si.Role,
	}
}

func (s *Service) onSessionStart(si SessionInfo) {
	s.audit(defs.AuditLogEntryInput{
		ActorKind:  defs.AuditActorKindCloudUser,
		ActorID:    si.AccountID,
		Action:     "remote.session_started",
		Outcome:    defs.AuditOutcomeSuccess,
		SessionID:  si.ID,
		Attributes: sessionAttributes(si),
	})
}

func (s *Service) onSessionEnd(si SessionInfo) {
	attrs := sessionAttributes(si)
	attrs["path"] = si.Path
	attrs["duration_seconds"] = fmt.Sprintf("%.0f", time.Since(si.StartedAt).Seconds())
	s.audit(defs.AuditLogEntryInput{
		ActorKind:  defs.AuditActorKindCloudUser,
		ActorID:    si.AccountID,
		Action:     "remote.session_ended",
		Outcome:    defs.AuditOutcomeSuccess,
		SessionID:  si.ID,
		SourceIP:   si.PeerAddr,
		Attributes: attrs,
	})
}

// authorize refuses a viewer whose linked user has been disabled here,
// whatever the cloud says.
func (s *Service) authorize(claims *SiteClaims) error {
	ctx, cancel := context.WithTimeout(context.Background(), settingsTimeout)
	defer cancel()
	u, err := s.cfg.Store.LocalUsers.GetByCloudAccount(ctx, claims.AccountID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if !u.IsActive {
		return errors.New("user is disabled on this recorder")
	}
	return nil
}

// Status reports the state of remote access.
func (s *Service) Status(ctx context.Context) *ServiceStatus {
	st := &ServiceStatus{Endpoint: s.endpoint(ctx), State: "off"}
	st.Enabled, _ = s.cfg.Store.SystemSettings.GetBool(ctx, settingEnabled, false)
	st.MaxSessions, _ = s.cfg.Store.SystemSettings.GetInt(ctx, settingMaxSessions, defaultMaxSessions)
	st.SiteID = s.setting(ctx, settingSiteID)
	if st.SiteID != "" {
		st.Account = &PairedAccount{
			ID:    s.setting(ctx, settingAccountID),
			Email: s.setting(ctx, settingAccountEmail),
			Name:  s.setting(ctx, settingAccountName),
		}
		if t, err := store.ParseTime(s.setting(ctx, settingPairedAt)); err == nil && !t.IsZero() {
			st.PairedAt = &t
		}
	}

	s.mu.Lock()
	agent := s.agent
	st.LastError = s.lastErr
	if s.pairing != nil && time.Now().Before(s.pairing.ExpiresAt) {
		code := *s.pairing
		st.Pairing = &code
	}
	s.mu.Unlock()

	var as Status
	if agent != nil {
		as = agent.Status()
		st.Sessions = len(agent.Sessions())
		st.MinVersion = as.MinVersion
		if as.LastError != "" && !as.Connected {
			st.LastError = as.LastError
		}
	}
	switch {
	case !st.Enabled:
		st.State = "off"
	case st.SiteID == "":
		st.State = "pairing"
	case as.MinVersion != "":
		st.State = "update_required"
	case as.Connected:
		st.State = "connected"
	default:
		st.State = "connecting"
	}
	return st
}

// Sessions lists the viewers connected now.
func (s *Service) Sessions() []SessionInfo {
	s.mu.Lock()
	agent := s.agent
	s.mu.Unlock()
	if agent == nil {
		return []SessionInfo{}
	}
	return agent.Sessions()
}

// CloseSession disconnects one viewer. It reports whether there was
// such a session.
func (s *Service) CloseSession(id string) bool {
	s.mu.Lock()
	agent := s.agent
	s.mu.Unlock()
	return agent != nil && agent.CloseSession(id)
}

// roleRank orders the roles a cap can compare. Audit sits beside
// viewer: neither contains the other.
func roleRank(r rbac.Role) int {
	switch r {
	case rbac.RoleOwner:
		return 4
	case rbac.RoleAdmin:
		return 3
	case rbac.RoleOperator:
		return 2
	case rbac.RoleViewer, rbac.RoleAudit:
		return 1
	}
	return 0
}

// cappedRole applies a local cap to the role the cloud gave.
func cappedRole(role rbac.Role, limit string) rbac.Role {
	lim := rbac.Role(limit)
	if roleRank(lim) == 0 || role == lim || roleRank(role) < roleRank(lim) {
		return role
	}
	return lim
}

// Exchange gives the viewer on a tunnel session a local user: the one
// linked to their cloud account, created on first use. presented is the
// site-access token from the request; it must be the token the session
// was opened with, and a session exchanges it once. The caller mints
// the recorder session for the returned user.
func (s *Service) Exchange(ctx context.Context, info *TunnelInfo, presented string) (*store.LocalUser, error) {
	claims := info.Claims
	deny := func(reason string) (*store.LocalUser, error) {
		s.audit(defs.AuditLogEntryInput{
			ActorKind:  defs.AuditActorKindCloudUser,
			ActorID:    claims.AccountID,
			Action:     "remote.cloud_exchange",
			Outcome:    defs.AuditOutcomeDenied,
			SessionID:  info.SessionID,
			SourceIP:   info.RemoteAddr(),
			Attributes: map[string]string{"reason": reason, "account_email": claims.Email},
		})
		return nil, fmt.Errorf("%w: %s", ErrExchangeDenied, reason)
	}

	if presented == "" || subtle.ConstantTimeCompare([]byte(presented), []byte(info.Token)) != 1 {
		return deny("the token is not the one this connection was opened with")
	}
	if time.Now().After(claims.ExpiresAt) {
		return deny("the token has expired")
	}
	if !info.ClaimExchange() {
		return deny("the token was already exchanged")
	}
	if roleRank(claims.Role) == 0 {
		return deny("unknown role")
	}

	users := s.cfg.Store.LocalUsers
	u, err := users.GetByCloudAccount(ctx, claims.AccountID)
	created := false
	switch {
	case errors.Is(err, sql.ErrNoRows):
		u, err = s.createLinkedUser(ctx, claims)
		if err != nil {
			return nil, err
		}
		created = true
	case err != nil:
		return nil, err
	}
	if !u.IsActive {
		return deny("user is disabled on this recorder")
	}

	role := cappedRole(claims.Role, u.CloudRoleCap)
	if u.IsAdmin {
		// A local administrator's sessions always carry every
		// permission, so they cannot be given less through the cloud.
		if role != rbac.RoleOwner && role != rbac.RoleAdmin {
			return deny("this account is linked to a local administrator but has a lower role in the cloud")
		}
	} else if rbac.RoleFromID(u.RoleID) != role || u.RoleID == "" {
		roleID := "role_" + string(role)
		if err := users.SetRole(ctx, u.ID, roleID); err != nil {
			return nil, err
		}
		u.RoleID = roleID
	}

	if created {
		s.audit(defs.AuditLogEntryInput{
			ActorKind: defs.AuditActorKindCloudUser,
			ActorID:   claims.AccountID,
			Action:    "remote.user_linked",
			Outcome:   defs.AuditOutcomeSuccess,
			SessionID: info.SessionID,
			Attributes: map[string]string{
				"user_id":       u.ID,
				"account_email": claims.Email,
				"how":           "first_connection",
			},
		})
	}
	s.audit(defs.AuditLogEntryInput{
		ActorKind: defs.AuditActorKindCloudUser,
		ActorID:   claims.AccountID,
		Action:    "remote.cloud_exchange",
		Outcome:   defs.AuditOutcomeSuccess,
		SessionID: info.SessionID,
		SourceIP:  info.RemoteAddr(),
		Attributes: map[string]string{
			"user_id":       u.ID,
			"account_email": claims.Email,
			"role":          string(role),
		},
	})
	return u, nil
}

// createLinkedUser adds the local user for a cloud account seen for the
// first time. It has no usable password: it can sign in on the LAN only
// once an administrator sets one.
func (s *Service) createLinkedUser(ctx context.Context, claims *SiteClaims) (*store.LocalUser, error) {
	users := s.cfg.Store.LocalUsers
	short := claims.AccountID
	if len(short) > 8 {
		short = short[:8]
	}
	base := strings.ToLower(strings.TrimSpace(claims.Email))
	names := []string{"cloud-" + short}
	if base != "" {
		names = []string{base, base + "-cloud", base + "-" + short}
	}

	for _, name := range names {
		u := &store.LocalUser{
			ID:           uuid.NewString(),
			Username:     name,
			DisplayName:  claims.Name,
			Email:        claims.Email,
			PasswordHash: unusablePasswordHash,
			IsActive:     true,
			RoleID:       "role_" + string(cappedRole(claims.Role, "")),
		}
		err := users.Insert(ctx, u)
		if errors.Is(err, store.ErrLocalUserExists) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if err := users.LinkCloudAccount(ctx, u.ID, claims.AccountID); err != nil {
			return nil, err
		}
		return users.GetByID(ctx, u.ID)
	}
	return nil, errors.New("no free username for the cloud account")
}
