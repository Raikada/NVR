package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/bluenviron/mediamtx/internal/logger"
	"github.com/bluenviron/mediamtx/internal/notifications"
	"github.com/bluenviron/mediamtx/internal/rbac"
	"github.com/bluenviron/mediamtx/internal/remoteaccess"
	"github.com/bluenviron/mediamtx/internal/store"
)

// Remote access: reaching this recorder from outside its network
// through the Raikada cloud (internal/remoteaccess). The settings page
// drives it through /v1/remote-access; a viewer arriving over the
// tunnel trades their cloud token for a recorder session at
// /v1/auth/cloud-exchange.

const cloudExchangePath = "/v1/auth/cloud-exchange"

func (a *API) registerV1RemoteAccess(r gin.IRouter) {
	manage := rbac.RequirePerm(rbac.PermRemoteAccessManage, a.auditEmitter())
	r.GET("/remote-access", manage, a.onV1RemoteAccessGet)
	r.POST("/remote-access", manage, a.onV1RemoteAccessPost)
	r.POST("/remote-access/pairing-code", manage, a.onV1RemoteAccessPairingCode)
	r.GET("/remote-access/sessions", manage, a.onV1RemoteAccessSessions)
	r.DELETE("/remote-access/sessions/:sid", manage, a.onV1RemoteAccessSessionDelete)
	// Reached before authentication: the request's own token is what
	// authenticates it. See isPreAuthBypassPath.
	r.POST("/auth/cloud-exchange", a.onV1AuthCloudExchange)
}

// startRemoteAccess builds the remote access service on the API's own
// router, so tunnel requests are served exactly as LAN requests are.
func (a *API) startRemoteAccess(router http.Handler) {
	if a.Store == nil || a.Identity == nil {
		return
	}
	svc, err := remoteaccess.NewService(remoteaccess.ServiceConfig{
		Store:      a.Store,
		RecorderID: a.Identity.ID().String(),
		Key:        a.Identity.PrivateKey(),
		Version:    a.Version,
		Name: func() string {
			name, _ := os.Hostname()
			return name
		},
		Handler:  router,
		StateDir: filepath.Join(a.Identity.Dir(), "remote-access"),
		Audit:    a.emitAudit,
		Log:      a,
		OnBinding: func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			a.syncCloudNotifications(ctx)
		},
	})
	if err != nil {
		a.Log(logger.Error, "remote access is unavailable: %v", err)
		return
	}
	a.remote = svc
	svc.Start()

	if a.NotifDispatcher != nil {
		a.NotifDispatcher.SetCloudSender(func(_ context.Context, al notifications.CloudAlert) error {
			return svc.SendAlert(remoteaccess.Alert{
				ID: al.ID, Title: al.Title, Body: al.Body, Camera: al.Camera, At: al.At, Path: al.Path,
			})
		})
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		a.syncCloudNotifications(ctx)
	}()
}

// Notifications to phones and browsers go through the cloud as one
// notification target of kind "cloud", so they follow the same
// subscriptions and the same decisions of the assistant as mail and
// webhooks do. The recorder keeps that target itself: it exists while
// the recorder is paired and the owner has not turned it off.
const (
	// settingRemoteNotifications is "" (never decided: on), "on" or "off".
	settingRemoteNotifications = "remote_access.notifications"
	cloudTargetName            = "Phones and browsers"
)

var cloudNotificationsMu sync.Mutex

func (a *API) remoteNotificationsPref(ctx context.Context) string {
	st, err := a.Store.SystemSettings.Get(ctx, settingRemoteNotifications)
	if err != nil || st == nil {
		return ""
	}
	return st.Value
}

// syncCloudNotifications makes the cloud target match the pairing and
// the owner's choice.
func (a *API) syncCloudNotifications(ctx context.Context) {
	if a.remote == nil || a.Store == nil {
		return
	}
	cloudNotificationsMu.Lock()
	defer cloudNotificationsMu.Unlock()

	all, err := a.Store.NotificationTargets.List(ctx)
	if err != nil {
		a.Log(logger.Warn, "remote access: reading notification targets: %v", err)
		return
	}
	var have []*store.NotificationTarget
	for _, t := range all {
		if t.Kind == notifications.TargetKindCloud {
			have = append(have, t)
		}
	}
	pref := a.remoteNotificationsPref(ctx)
	changed := false
	switch {
	case !a.remote.Paired(ctx) || pref == "off":
		for _, t := range have {
			if err := a.Store.NotificationTargets.Delete(ctx, t.ID); err == nil {
				changed = true
			}
		}
	case len(have) > 0:
		// There already.
	case pref == "on":
		// It was there and is gone: the owner deleted it among the
		// notification targets, which is turning it off.
		a.Store.SystemSettings.Upsert(ctx, settingRemoteNotifications, "off", "") //nolint:errcheck
	default:
		t := &store.NotificationTarget{
			ID: uuid.NewString(), Kind: notifications.TargetKindCloud, Name: cloudTargetName, Enabled: true,
		}
		if err := a.Store.NotificationTargets.Insert(ctx, t); err != nil {
			a.Log(logger.Warn, "remote access: adding the notification target: %v", err)
			return
		}
		// Subscribed to everything: the assistant, when it is on, decides
		// what of that is worth telling, and plain motion is never sent
		// to the cloud (notifications.Dispatcher).
		sub := &store.NotificationSubscription{
			ID: uuid.NewString(), TargetID: t.ID, QuietHoursStartMinute: -1, QuietHoursEndMinute: -1,
		}
		if err := a.Store.NotificationSubscriptions.Insert(ctx, sub); err != nil {
			a.Log(logger.Warn, "remote access: adding the notification subscription: %v", err)
		}
		a.Store.SystemSettings.Upsert(ctx, settingRemoteNotifications, "on", "") //nolint:errcheck
		changed = true
	}
	if changed {
		a.invalidateNotificationCache()
	}
}

// remoteAccessStatus is the service's status and whether notifications
// go to phones and browsers.
type remoteAccessStatus struct {
	*remoteaccess.ServiceStatus
	Notifications bool `json:"notifications"`
}

func (a *API) remoteStatus(ctx context.Context, st *remoteaccess.ServiceStatus) remoteAccessStatus {
	return remoteAccessStatus{ServiceStatus: st, Notifications: a.remoteNotificationsPref(ctx) != "off"}
}

// remoteAccess returns the service, or answers 503 and returns nil.
func (a *API) remoteAccess(ctx *gin.Context) *remoteaccess.Service {
	if a.remote == nil {
		a.writeErrorNoLog(ctx, http.StatusServiceUnavailable, errors.New("remote access is not available on this recorder"))
		return nil
	}
	return a.remote
}

func (a *API) onV1RemoteAccessGet(ctx *gin.Context) {
	svc := a.remoteAccess(ctx)
	if svc == nil {
		return
	}
	ctx.JSON(http.StatusOK, a.remoteStatus(ctx.Request.Context(), svc.Status(ctx.Request.Context())))
}

type remoteAccessRequest struct {
	Enabled       *bool `json:"enabled"`
	Notifications *bool `json:"notifications"`
}

// onV1RemoteAccessPost turns remote access on or off. Turning it on
// while unpaired asks the cloud for a pairing code, which the returned
// status carries. Turning it off unpairs the recorder.
func (a *API) onV1RemoteAccessPost(ctx *gin.Context) {
	svc := a.remoteAccess(ctx)
	if svc == nil {
		return
	}
	body, err := readLimitedBody(ctx)
	if err != nil {
		a.writeError(ctx, http.StatusBadRequest, err)
		return
	}
	var req remoteAccessRequest
	if err := json.Unmarshal(body, &req); err != nil || (req.Enabled == nil && req.Notifications == nil) {
		a.writeErrorNoLog(ctx, http.StatusBadRequest, errors.New(`body must set "enabled" or "notifications" to true or false`))
		return
	}
	if req.Notifications != nil {
		// "" rather than "on": the target is made again if it is not there.
		value := "off"
		if *req.Notifications {
			value = ""
		}
		if err := a.Store.SystemSettings.Upsert(ctx.Request.Context(), settingRemoteNotifications, value, a.localUserSub(ctx)); err != nil {
			a.writeError(ctx, http.StatusInternalServerError, err)
			return
		}
		a.syncCloudNotifications(ctx.Request.Context())
		a.emitMutationAudit(ctx, "remote.notifications_changed", "remote_access", "", map[string]string{
			"notifications": strconv.FormatBool(*req.Notifications),
		})
		if req.Enabled == nil {
			ctx.JSON(http.StatusOK, a.remoteStatus(ctx.Request.Context(), svc.Status(ctx.Request.Context())))
			return
		}
	}
	if !*req.Enabled {
		if err := svc.TurnOff(ctx.Request.Context(), a.localUserSub(ctx)); err != nil {
			a.writeError(ctx, http.StatusInternalServerError, err)
			return
		}
		ctx.JSON(http.StatusOK, a.remoteStatus(ctx.Request.Context(), svc.Status(ctx.Request.Context())))
		return
	}
	a.remoteAccessTurnOn(ctx, svc)
}

// onV1RemoteAccessPairingCode asks for a fresh pairing code, for when
// the one on screen has run out.
func (a *API) onV1RemoteAccessPairingCode(ctx *gin.Context) {
	svc := a.remoteAccess(ctx)
	if svc == nil {
		return
	}
	if st := svc.Status(ctx.Request.Context()); st.SiteID != "" {
		a.writeErrorNoLog(ctx, http.StatusConflict, errors.New("the recorder is already paired; turn remote access off to pair it again"))
		return
	}
	a.remoteAccessTurnOn(ctx, svc)
}

func (a *API) remoteAccessTurnOn(ctx *gin.Context, svc *remoteaccess.Service) {
	st, err := svc.TurnOn(ctx.Request.Context(), a.localUserSub(ctx))
	if err != nil {
		// The cloud could not be reached or refused: the recorder is
		// fine, the upstream is not.
		a.writeError(ctx, http.StatusBadGateway, err)
		return
	}
	ctx.JSON(http.StatusOK, a.remoteStatus(ctx.Request.Context(), st))
}

func (a *API) onV1RemoteAccessSessions(ctx *gin.Context) {
	svc := a.remoteAccess(ctx)
	if svc == nil {
		return
	}
	ctx.JSON(http.StatusOK, gin.H{"items": svc.Sessions()})
}

func (a *API) onV1RemoteAccessSessionDelete(ctx *gin.Context) {
	svc := a.remoteAccess(ctx)
	if svc == nil {
		return
	}
	if !svc.CloseSession(ctx.Param("sid")) {
		a.writeErrorNoLog(ctx, http.StatusNotFound, errors.New("no such session"))
		return
	}
	ctx.Status(http.StatusNoContent)
}

type cloudExchangeRequest struct {
	SiteAccessToken string `json:"siteAccessToken"`
}

// onV1AuthCloudExchange handles POST /v1/auth/cloud-exchange. It is
// only reachable over the tunnel, where the agent has already verified
// the session's site-access token; the body must carry that same token.
// The answer is the session the LAN login returns, for the local user
// linked to the cloud account.
func (a *API) onV1AuthCloudExchange(ctx *gin.Context) {
	info, ok := remoteaccess.TunnelFromContext(ctx.Request.Context())
	if !ok || a.remote == nil || a.LocalAuth == nil {
		// Not saying more: on the LAN this endpoint does not exist.
		a.writeErrorNoLog(ctx, http.StatusNotFound, errors.New("not found"))
		return
	}
	body, err := readLimitedBody(ctx)
	if err != nil {
		a.writeErrorNoLog(ctx, http.StatusBadRequest, err)
		return
	}
	var req cloudExchangeRequest
	if err := json.Unmarshal(body, &req); err != nil {
		a.writeErrorNoLog(ctx, http.StatusBadRequest, errors.New("body must be JSON"))
		return
	}
	user, err := a.remote.Exchange(ctx.Request.Context(), info, req.SiteAccessToken)
	if errors.Is(err, remoteaccess.ErrExchangeDenied) {
		a.writeErrorNoLog(ctx, http.StatusForbidden, err)
		return
	}
	if err != nil {
		a.writeError(ctx, http.StatusInternalServerError, err)
		return
	}
	res, err := a.LocalAuth.Refresh(ctx.Request.Context(), user.ID)
	if err != nil {
		a.writeErrorNoLog(ctx, http.StatusForbidden, errors.New("remote access denied"))
		return
	}
	wire := userToWire(user)
	ctx.JSON(http.StatusOK, authLoginResponse{
		AccessToken: res.Token,
		ExpiresAt:   res.ExpiresAt,
		User: authMeUser{
			ID:                 res.UserID,
			Username:           res.Username,
			Role:               wire.Role,
			IsActive:           true,
			MustChangePassword: res.MustChangePassword,
		},
	})
}
