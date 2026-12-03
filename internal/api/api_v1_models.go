package api //nolint:revive

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/modellib"
	"github.com/bluenviron/mediamtx/internal/rbac"
)

// Audit actions for the model library.
const (
	auditActionModelInstalled = modellib.ActionInstalled
	auditActionModelRemoved   = modellib.ActionRemoved
)

// modelUsers says what uses each model. It is fixed.
var modelUsers = map[string][]string{
	modellib.IDOnnxRuntime:  {defs.ModelUserLocalDetection, defs.ModelUserConversation},
	modellib.IDDetector:     {defs.ModelUserLocalDetection},
	modellib.IDSpeechEngine: {defs.ModelUserSpeak, defs.ModelUserConversation},
	modellib.IDVoice:        {defs.ModelUserSpeak, defs.ModelUserConversation},
	// Installing the speech model switches conversations at the doorbell
	// on and removing it switches them off, so removing it is never
	// refused either.
	modellib.IDSpeech: {defs.ModelUserConversation},
	// Installing the face model turns face recognition on and removing
	// it turns it off, so removing it is never refused (modelInUse).
	modellib.IDFace: {defs.ModelUserFaceRecognition},
}

var (
	errModelsUnavailable = errors.New("the model library is not available: the recorder has no data directory")
	errModelDownloading  = errors.New("It is still downloading.")                                 //nolint:revive,staticcheck
	errModelInUse        = errors.New("Local detection is using this. Switch it off first.")      //nolint:revive,staticcheck
	errModelUnsupported  = errors.New("There is no build of this for this recorder's processor.") //nolint:revive,staticcheck
)

// SetModels gives the API the model library and makes the library
// record its installs and removals in the audit log. The recorder calls
// it before anything can start an install: a feature that is switched
// on starts one while the recorder is still starting, before the
// routes are registered, and that one is recorded too.
func (a *API) SetModels(lib *modellib.Library) {
	a.Models = lib
	lib.SetAudit(a.auditModelEvent)
}

func (a *API) registerV1Models(r gin.IRouter) {
	if a.Models != nil {
		a.Models.SetAudit(a.auditModelEvent)
	}
	r.GET("/models", rbac.RequirePerm(rbac.PermSystemSettingsRead, a.auditEmitter()), a.onV1ModelsList)
	r.POST("/models/:id/install", rbac.RequirePerm(rbac.PermSystemSettingsWrite, a.auditEmitter()), a.onV1ModelInstall)
	r.DELETE("/models/:id", rbac.RequirePerm(rbac.PermSystemSettingsWrite, a.auditEmitter()), a.onV1ModelDelete)
}

// auditModelEvent records a finished install or removal. It is the
// library's hook, so installs a feature starts on its own are recorded
// like the ones a person asks for.
func (a *API) auditModelEvent(ev modellib.AuditEvent) {
	outcome := defs.AuditOutcomeSuccess
	if !ev.OK {
		outcome = defs.AuditOutcomeFailure
	}
	attrs := map[string]string{
		"model":   ev.Model.ID,
		"version": ev.Model.Version,
		"source":  ev.Model.Source,
		"sha256":  ev.Model.SHA256,
		"bytes":   strconv.FormatInt(ev.Model.SizeBytes, 10),
	}
	if ev.By.For != "" {
		attrs["for"] = ev.By.For
	}
	if ev.Err != "" {
		attrs["error"] = ev.Err
	}
	a.emitAudit(defs.AuditLogEntryInput{
		ActorKind:     ev.By.Kind,
		ActorID:       ev.By.ID,
		Action:        ev.Action,
		Outcome:       outcome,
		ResourceKind:  "model",
		ResourceID:    ev.Model.ID,
		CorrelationID: ev.By.CorrelationID,
		SourceIP:      ev.By.SourceIP,
		Attributes:    attrs,
	})
}

func (a *API) modelLibrary(ctx *gin.Context) *modellib.Library {
	a.mutex.RLock()
	lib := a.Models
	a.mutex.RUnlock()
	if lib == nil {
		a.writeErrorNoLog(ctx, http.StatusServiceUnavailable, errModelsUnavailable)
	}
	return lib
}

// withModelUsers fills in what uses the model.
func withModelUsers(m defs.Model) defs.Model {
	m.UsedBy = append([]string{}, modelUsers[m.ID]...)
	return m
}

// modelInUse reports whether a feature that is switched on needs the
// model. Only local detection holds on to its models: the assistant's
// voice is downloaded again the next time it speaks.
func (a *API) modelInUse(ctx context.Context, id string) bool {
	uses := false
	for _, user := range modelUsers[id] {
		if user == defs.ModelUserLocalDetection {
			uses = true
		}
	}
	if !uses {
		return false
	}
	a.mutex.RLock()
	reg := a.Extensions
	a.mutex.RUnlock()
	if reg == nil {
		return false
	}
	// An extension that is not registered counts as off.
	ext, err := reg.Get(ctx, defs.ModelUserLocalDetection)
	return err == nil && ext.Enabled
}

func modelActor(ctx *gin.Context) modellib.Actor {
	p := principalFromContext(ctx)
	return modellib.Actor{Kind: p.PrincipalKind, ID: p.Sub, SourceIP: clientIP(ctx)}
}

func (a *API) onV1ModelsList(ctx *gin.Context) {
	lib := a.modelLibrary(ctx)
	if lib == nil {
		return
	}
	items := lib.List()
	for i := range items {
		items[i] = withModelUsers(items[i])
	}
	ctx.JSON(http.StatusOK, defs.ModelList{Items: items})
}

func (a *API) onV1ModelInstall(ctx *gin.Context) {
	lib := a.modelLibrary(ctx)
	if lib == nil {
		return
	}
	id := ctx.Param("id")
	m, err := lib.Install(id, modelActor(ctx))
	switch {
	case errors.Is(err, modellib.ErrUnknown):
		a.writeErrorNoLog(ctx, http.StatusNotFound, err)
		return
	case errors.Is(err, modellib.ErrUnsupported):
		a.writeErrorNoLog(ctx, http.StatusConflict, errModelUnsupported)
		return
	case err != nil:
		a.writeError(ctx, http.StatusServiceUnavailable, err)
		return
	}
	if id == modellib.IDSpeech {
		// The speech model alone holds no conversation: the runtime it
		// runs on and the voice that answers are asked for with it.
		a.voiceSpeechInstalled(modelActor(ctx))
	}
	status := http.StatusAccepted
	if m.State == defs.ModelStateInstalled {
		status = http.StatusOK
	}
	ctx.JSON(status, withModelUsers(m))
}

func (a *API) onV1ModelDelete(ctx *gin.Context) {
	lib := a.modelLibrary(ctx)
	if lib == nil {
		return
	}
	id := ctx.Param("id")
	if _, ok := lib.Entry(id); !ok {
		a.writeErrorNoLog(ctx, http.StatusNotFound, modellib.ErrUnknown)
		return
	}
	if a.modelInUse(ctx.Request.Context(), id) {
		a.writeErrorNoLog(ctx, http.StatusConflict, errModelInUse)
		return
	}
	err := lib.Remove(id, modelActor(ctx))
	switch {
	case errors.Is(err, modellib.ErrUnknown):
		a.writeErrorNoLog(ctx, http.StatusNotFound, err)
	case errors.Is(err, modellib.ErrBusy):
		a.writeErrorNoLog(ctx, http.StatusConflict, errModelDownloading)
	case err != nil:
		a.writeError(ctx, http.StatusInternalServerError, err)
	default:
		ctx.Status(http.StatusNoContent)
	}
}
