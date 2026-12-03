package api //nolint:revive

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/extensions"
	"github.com/bluenviron/mediamtx/internal/rbac"
	"github.com/bluenviron/mediamtx/internal/store"
)

// Audit actions for the Extensions page.
const (
	auditActionExtensionEnabled    = "extension.enabled"
	auditActionExtensionDisabled   = "extension.disabled"
	auditActionExtensionConfigured = "extension.configured"
)

// ExtensionStore adapts the recorder database to the extension
// registry's store.
type ExtensionStore struct {
	Repo *store.ExtensionsRepo
}

// GetExtension implements extensions.Store.
func (s ExtensionStore) GetExtension(ctx context.Context, id string) (bool, string, bool, error) {
	st, err := s.Repo.Get(ctx, id)
	if err != nil || st == nil {
		return false, "", false, err
	}
	return st.Enabled, st.SettingsJSON, true, nil
}

// PutExtension implements extensions.Store.
func (s ExtensionStore) PutExtension(ctx context.Context, id string, enabled bool, settingsJSON string) error {
	return s.Repo.Put(ctx, id, enabled, settingsJSON)
}

func (a *API) registerV1Extensions(r gin.IRouter) {
	r.GET("/extensions", rbac.RequirePerm(rbac.PermSystemSettingsRead, a.auditEmitter()), a.onV1ExtensionsList)
	r.GET("/extensions/:id", rbac.RequirePerm(rbac.PermSystemSettingsRead, a.auditEmitter()), a.onV1ExtensionGet)
	r.PATCH("/extensions/:id", rbac.RequirePerm(rbac.PermSystemSettingsWrite, a.auditEmitter()), a.onV1ExtensionPatch)
}

func (a *API) extensionRegistry(ctx *gin.Context) *extensions.Registry {
	a.mutex.RLock()
	reg := a.Extensions
	a.mutex.RUnlock()
	if reg == nil {
		a.writeError(ctx, http.StatusServiceUnavailable, errors.New("extensions are not available: the recorder database is not open"))
	}
	return reg
}

func (a *API) writeExtensionError(ctx *gin.Context, err error) {
	switch {
	case errors.Is(err, extensions.ErrNotFound):
		a.writeError(ctx, http.StatusNotFound, err)
	case errors.Is(err, extensions.ErrInvalid):
		a.writeError(ctx, http.StatusBadRequest, err)
	case errors.Is(err, extensions.ErrRequirements):
		a.writeError(ctx, http.StatusConflict, err)
	default:
		a.writeError(ctx, http.StatusInternalServerError, err)
	}
}

func (a *API) onV1ExtensionsList(ctx *gin.Context) {
	reg := a.extensionRegistry(ctx)
	if reg == nil {
		return
	}
	items, err := reg.List(ctx.Request.Context())
	if err != nil {
		a.writeExtensionError(ctx, err)
		return
	}
	ctx.JSON(http.StatusOK, defs.ExtensionList{Items: items})
}

func (a *API) onV1ExtensionGet(ctx *gin.Context) {
	reg := a.extensionRegistry(ctx)
	if reg == nil {
		return
	}
	ext, err := reg.Get(ctx.Request.Context(), ctx.Param("id"))
	if err != nil {
		a.writeExtensionError(ctx, err)
		return
	}
	ctx.JSON(http.StatusOK, ext)
}

func (a *API) onV1ExtensionPatch(ctx *gin.Context) {
	reg := a.extensionRegistry(ctx)
	if reg == nil {
		return
	}
	body, err := readLimitedBody(ctx)
	if err != nil {
		a.writeError(ctx, http.StatusBadRequest, err)
		return
	}
	var up defs.ExtensionUpdate
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&up); err != nil {
		a.writeError(ctx, http.StatusBadRequest, err)
		return
	}
	id := ctx.Param("id")
	ext, change, err := reg.Update(ctx.Request.Context(), id, up)
	if err != nil {
		a.writeExtensionError(ctx, err)
		return
	}

	p := principalFromContext(ctx)
	emit := func(action string, attrs map[string]string) {
		a.emitAudit(defs.AuditLogEntryInput{
			ActorKind:    p.PrincipalKind,
			ActorID:      p.Sub,
			Action:       action,
			Outcome:      defs.AuditOutcomeSuccess,
			ResourceKind: "extension",
			ResourceID:   id,
			SourceIP:     clientIP(ctx),
			Attributes:   attrs,
		})
	}
	// Setting names only: a setting's value can be private.
	if len(change.Settings) > 0 {
		emit(auditActionExtensionConfigured, map[string]string{
			"extension": id, "settings": strings.Join(change.Settings, ","),
		})
	}
	if change.Enabled != nil {
		action := auditActionExtensionDisabled
		if *change.Enabled {
			action = auditActionExtensionEnabled
		}
		emit(action, map[string]string{"extension": id})
	}
	ctx.JSON(http.StatusOK, ext)
}
