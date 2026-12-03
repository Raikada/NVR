// Package api: the Memory screen's requests (/v1/ai/memory).
//
// Reading needs system.settings.read and writing system.settings.write,
// and every route is for an administrator or the owner only: the
// memory holds people's names and faces.
package api //nolint:revive

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/logger"
	"github.com/bluenviron/mediamtx/internal/rbac"
	"github.com/bluenviron/mediamtx/internal/store"
)

func (a *API) registerV1AIMemory(r gin.IRouter) {
	read := []gin.HandlerFunc{rbac.RequirePerm(rbac.PermSystemSettingsRead, a.auditEmitter()), a.memoryAdminOnly}
	write := []gin.HandlerFunc{rbac.RequirePerm(rbac.PermSystemSettingsWrite, a.auditEmitter()), a.memoryAdminOnly}
	route := func(method, path string, guard []gin.HandlerFunc, h gin.HandlerFunc) {
		r.Handle(method, path, append(append([]gin.HandlerFunc{}, guard...), h)...)
	}
	route(http.MethodGet, "/ai/memory", read, a.onV1AIMemoryGet)
	route(http.MethodPost, "/ai/memory/notes", write, a.onV1AIMemoryNotePost)
	route(http.MethodPatch, "/ai/memory/notes/:id", write, a.onV1AIMemoryNotePatch)
	route(http.MethodDelete, "/ai/memory/notes/:id", write, a.onV1AIMemoryNoteDelete)
	route(http.MethodPost, "/ai/memory/profiles", write, a.onV1AIMemoryProfilePost)
	route(http.MethodPatch, "/ai/memory/profiles/:id", write, a.onV1AIMemoryProfilePatch)
	route(http.MethodDelete, "/ai/memory/profiles/:id", write, a.onV1AIMemoryProfileDelete)
	route(http.MethodPost, "/ai/memory/profiles/:id/pictures", write, a.onV1AIMemoryPicturePost)
	route(http.MethodPost, "/ai/memory/profiles/:id/confirm", write, a.onV1AIMemoryProfileConfirm)
	route(http.MethodPost, "/ai/memory/profiles/:id/merge", write, a.onV1AIMemoryProfileMerge)
	route(http.MethodPost, "/ai/memory/pictures/:id/move", write, a.onV1AIMemoryPictureMove)
	route(http.MethodGet, "/ai/memory/pictures/:id", read, a.onV1AIMemoryPictureGet)
	route(http.MethodDelete, "/ai/memory/pictures/:id", write, a.onV1AIMemoryPictureDelete)
	route(http.MethodPost, "/ai/memory/instructions", write, a.onV1AIMemoryInstructionPost)
	route(http.MethodPatch, "/ai/memory/instructions/:id", write, a.onV1AIMemoryInstructionPatch)
	route(http.MethodDelete, "/ai/memory/instructions/:id", write, a.onV1AIMemoryInstructionDelete)
}

// memoryAdminOnly lets only an administrator or the owner through. A
// viewer may read the recorder's settings, but not who the household
// is and what they look like.
func (a *API) memoryAdminOnly(ctx *gin.Context) {
	var role rbac.Role
	if v, ok := ctx.Get(rbac.ClaimsContextKey); ok {
		if claims, ok := v.(rbac.Claims); ok {
			role = claims.Role
		}
	}
	if role != rbac.RoleAdmin && role != rbac.RoleOwner {
		ctx.AbortWithStatus(http.StatusForbidden)
		return
	}
	ctx.Next()
}

func memoryByRequest(ctx *gin.Context) memoryBy {
	c := caseCallerFromRequest(ctx)
	return memoryBy{actor: c.Actor, kind: c.PrincipalKind, sourceIP: c.SourceIP}
}

// writeMemoryError answers a refused or failed memory request. A
// refusal is not logged: its sentence may carry a person's name.
func (a *API) writeMemoryError(ctx *gin.Context, err error) {
	var me *memoryError
	switch {
	case errors.As(err, &me):
		a.writeErrorNoLog(ctx, me.status, me)
	case errors.Is(err, store.ErrAIMemoryNotFound):
		a.writeErrorNoLog(ctx, http.StatusNotFound, errors.New("There is nothing with that id in the assistant's memory.")) //nolint:revive,staticcheck
	case errors.Is(err, store.ErrAIProfileExists):
		a.writeErrorNoLog(ctx, http.StatusConflict, errors.New("A profile with this name is already in the assistant's memory.")) //nolint:revive,staticcheck
	default:
		a.Log(logger.Error, "assistant memory: %v", err)
		a.writeErrorNoLog(ctx, http.StatusInternalServerError, errors.New("The assistant's memory could not be read or written.")) //nolint:revive,staticcheck
	}
}

// memoryBody reads a JSON body into into. Unknown fields are refused.
// It answers the request itself and returns false when it cannot.
func (a *API) memoryBody(ctx *gin.Context, into any) bool {
	body, err := readLimitedBody(ctx)
	if err != nil {
		a.writeErrorNoLog(ctx, http.StatusBadRequest, err)
		return false
	}
	return a.memoryJSON(ctx, body, into)
}

func (a *API) memoryJSON(ctx *gin.Context, body []byte, into any) bool {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		a.writeErrorNoLog(ctx, http.StatusBadRequest, errors.New("The request is not valid: "+err.Error())) //nolint:revive,staticcheck
		return false
	}
	return true
}

func (a *API) onV1AIMemoryGet(ctx *gin.Context) {
	out, err := a.memoryAll(ctx.Request.Context())
	if err != nil {
		a.writeMemoryError(ctx, err)
		return
	}
	ctx.JSON(http.StatusOK, out)
}

// ---- notes ----

func (a *API) onV1AIMemoryNotePost(ctx *gin.Context) {
	var in struct {
		Text     string `json:"text"`
		CameraID string `json:"camera_id"`
	}
	if !a.memoryBody(ctx, &in) {
		return
	}
	n, err := a.memoryAddNote(ctx.Request.Context(), memoryByRequest(ctx), "", in.Text, in.CameraID, defs.AINoteByPerson, nil)
	if err != nil {
		a.writeMemoryError(ctx, err)
		return
	}
	ctx.JSON(http.StatusCreated, memoryNoteOut(n))
}

func (a *API) onV1AIMemoryNotePatch(ctx *gin.Context) {
	var in struct {
		Text     *string `json:"text"`
		CameraID *string `json:"camera_id"`
	}
	if !a.memoryBody(ctx, &in) {
		return
	}
	n, err := a.memoryUpdateNote(ctx.Request.Context(), memoryByRequest(ctx), ctx.Param("id"), in.Text, in.CameraID)
	if err != nil {
		a.writeMemoryError(ctx, err)
		return
	}
	ctx.JSON(http.StatusOK, memoryNoteOut(n))
}

func (a *API) onV1AIMemoryNoteDelete(ctx *gin.Context) {
	if err := a.memoryDeleteNote(ctx.Request.Context(), memoryByRequest(ctx), ctx.Param("id")); err != nil {
		a.writeMemoryError(ctx, err)
		return
	}
	ctx.Status(http.StatusNoContent)
}

// ---- profiles ----

func (a *API) writeMemoryProfile(ctx *gin.Context, status int, p *store.AIProfile) {
	out, err := a.memoryProfileWire(ctx.Request.Context(), p)
	if err != nil {
		a.writeMemoryError(ctx, err)
		return
	}
	ctx.JSON(status, out)
}

func (a *API) onV1AIMemoryProfilePost(ctx *gin.Context) {
	var in struct {
		Kind        string `json:"kind"`
		Name        string `json:"name"`
		Description string `json:"description"`
		Notes       string `json:"notes"`
		OwnerID     string `json:"owner_id"`
		Plate       string `json:"plate"`
	}
	if !a.memoryBody(ctx, &in) {
		return
	}
	p, err := a.memoryAddProfile(ctx.Request.Context(), memoryByRequest(ctx), "", memoryProfileIn{
		Kind: in.Kind, Name: in.Name, Description: in.Description, Notes: in.Notes, OwnerID: in.OwnerID, Plate: in.Plate,
	})
	if err != nil {
		a.writeMemoryError(ctx, err)
		return
	}
	a.writeMemoryProfile(ctx, http.StatusCreated, p)
}

func (a *API) onV1AIMemoryProfilePatch(ctx *gin.Context) {
	var in struct {
		Name        *string `json:"name"`
		Description *string `json:"description"`
		Notes       *string `json:"notes"`
		OwnerID     *string `json:"owner_id"`
		Plate       *string `json:"plate"`
	}
	if !a.memoryBody(ctx, &in) {
		return
	}
	p, err := a.memoryUpdateProfile(ctx.Request.Context(), memoryByRequest(ctx), ctx.Param("id"), memoryProfilePatch{
		Name: in.Name, Description: in.Description, Notes: in.Notes, OwnerID: in.OwnerID, Plate: in.Plate,
	})
	if err != nil {
		a.writeMemoryError(ctx, err)
		return
	}
	a.writeMemoryProfile(ctx, http.StatusOK, p)
}

func (a *API) onV1AIMemoryProfileDelete(ctx *gin.Context) {
	_, instructions, err := a.memoryDeleteProfile(ctx.Request.Context(), memoryByRequest(ctx), ctx.Param("id"))
	if err != nil {
		a.writeMemoryError(ctx, err)
		return
	}
	ctx.JSON(http.StatusOK, defs.AIProfileDeleted{DeletedInstructions: instructions})
}

// onV1AIMemoryProfileConfirm confirms a profile the assistant
// suggested: the owner says it is right as it is.
func (a *API) onV1AIMemoryProfileConfirm(ctx *gin.Context) {
	p, err := a.memoryConfirmProfile(ctx.Request.Context(), memoryByRequest(ctx), ctx.Param("id"))
	if err != nil {
		a.writeMemoryError(ctx, err)
		return
	}
	a.writeMemoryProfile(ctx, http.StatusOK, p)
}

// onV1AIMemoryProfileMerge folds another profile into this one and
// answers with the one that is kept.
func (a *API) onV1AIMemoryProfileMerge(ctx *gin.Context) {
	var in defs.AIProfileMerge
	if !a.memoryBody(ctx, &in) {
		return
	}
	if in.OtherID == "" {
		a.writeErrorNoLog(ctx, http.StatusBadRequest, errors.New("Say which profile to merge into this one.")) //nolint:revive,staticcheck
		return
	}
	p, err := a.memoryMergeProfiles(ctx.Request.Context(), memoryByRequest(ctx), ctx.Param("id"), in.OtherID)
	if err != nil {
		a.writeMemoryError(ctx, err)
		return
	}
	a.writeMemoryProfile(ctx, http.StatusOK, p)
}

// onV1AIMemoryPictureMove gives a picture to another profile.
func (a *API) onV1AIMemoryPictureMove(ctx *gin.Context) {
	var in defs.AIPictureMove
	if !a.memoryBody(ctx, &in) {
		return
	}
	if in.ProfileID == "" {
		a.writeErrorNoLog(ctx, http.StatusBadRequest, errors.New("Say which profile the picture goes to.")) //nolint:revive,staticcheck
		return
	}
	pic, err := a.memoryMovePicture(ctx.Request.Context(), memoryByRequest(ctx), ctx.Param("id"), in.ProfileID)
	if err != nil {
		a.writeMemoryError(ctx, err)
		return
	}
	ctx.JSON(http.StatusOK, memoryPictureOut(pic))
}

// ---- pictures ----

// onV1AIMemoryPicturePost adds a picture to a profile. The body is the
// picture itself (JPEG or PNG), or JSON naming an event whose picture
// to use.
func (a *API) onV1AIMemoryPicturePost(ctx *gin.Context) {
	body, err := io.ReadAll(io.LimitReader(ctx.Request.Body, aiPictureMaxBytes+1))
	if err != nil {
		a.writeErrorNoLog(ctx, http.StatusBadRequest, errors.New("The picture could not be read.")) //nolint:revive,staticcheck
		return
	}
	if len(body) > aiPictureMaxBytes {
		a.writeErrorNoLog(ctx, http.StatusRequestEntityTooLarge, errors.New("The picture is too large: at most 10 MB.")) //nolint:revive,staticcheck
		return
	}
	rctx, by, id := ctx.Request.Context(), memoryByRequest(ctx), ctx.Param("id")
	var pic *store.AIProfilePicture
	if kind, _, _ := mime.ParseMediaType(ctx.GetHeader("Content-Type")); kind == "application/json" {
		var in struct {
			EventID string `json:"event_id"`
			Face    *int   `json:"face"`
		}
		if !a.memoryJSON(ctx, body, &in) {
			return
		}
		pic, err = a.memoryEventPicture(rctx, by, id, "", in.EventID, in.Face)
	} else {
		pic, err = a.memoryUploadPicture(rctx, by, id, body)
	}
	if err != nil {
		a.writeMemoryError(ctx, err)
		return
	}
	ctx.JSON(http.StatusCreated, memoryPictureOut(pic))
}

func (a *API) onV1AIMemoryPictureGet(ctx *gin.Context) {
	width := 0
	switch ctx.Query("w") {
	case "128":
		width = 128
	case "256":
		width = 256
	case "512":
		width = 512
	}
	jpg, err := a.profilePictureJPEG(ctx.Request.Context(), ctx.Param("id"), width)
	if err != nil {
		a.writeMemoryError(ctx, err)
		return
	}
	ctx.Header("Cache-Control", "private, no-store")
	ctx.Data(http.StatusOK, "image/jpeg", jpg)
}

func (a *API) onV1AIMemoryPictureDelete(ctx *gin.Context) {
	if err := a.memoryDeletePicture(ctx.Request.Context(), memoryByRequest(ctx), ctx.Param("id")); err != nil {
		a.writeMemoryError(ctx, err)
		return
	}
	ctx.Status(http.StatusNoContent)
}

// ---- standing instructions ----

func (a *API) writeMemoryInstruction(ctx *gin.Context, status int, in *store.AIInstruction) {
	rctx := ctx.Request.Context()
	ctx.JSON(status, memoryInstructionOut(in, time.Now(), a.memoryLocation(rctx)))
}

func (a *API) onV1AIMemoryInstructionPost(ctx *gin.Context) {
	var in struct {
		Text       string   `json:"text"`
		Repeat     string   `json:"repeat"`
		ProfileIDs []string `json:"profile_ids"`
		CameraIDs  []string `json:"camera_ids"`
	}
	if !a.memoryBody(ctx, &in) {
		return
	}
	row, err := a.memoryAddInstruction(ctx.Request.Context(), memoryByRequest(ctx), "", memoryInstructionIn{
		Text: in.Text, Repeat: in.Repeat, ProfileIDs: in.ProfileIDs, CameraIDs: in.CameraIDs,
	})
	if err != nil {
		a.writeMemoryError(ctx, err)
		return
	}
	a.writeMemoryInstruction(ctx, http.StatusCreated, row)
}

func (a *API) onV1AIMemoryInstructionPatch(ctx *gin.Context) {
	var in struct {
		Text       *string   `json:"text"`
		Repeat     *string   `json:"repeat"`
		ProfileIDs *[]string `json:"profile_ids"`
		CameraIDs  *[]string `json:"camera_ids"`
		ClearDone  bool      `json:"clear_done"`
	}
	if !a.memoryBody(ctx, &in) {
		return
	}
	row, err := a.memoryUpdateInstruction(ctx.Request.Context(), memoryByRequest(ctx), ctx.Param("id"), memoryInstructionPatch{
		Text: in.Text, Repeat: in.Repeat, ProfileIDs: in.ProfileIDs, CameraIDs: in.CameraIDs, ClearDone: in.ClearDone,
	})
	if err != nil {
		a.writeMemoryError(ctx, err)
		return
	}
	a.writeMemoryInstruction(ctx, http.StatusOK, row)
}

func (a *API) onV1AIMemoryInstructionDelete(ctx *gin.Context) {
	if err := a.memoryDeleteInstruction(ctx.Request.Context(), memoryByRequest(ctx), ctx.Param("id")); err != nil {
		a.writeMemoryError(ctx, err)
		return
	}
	ctx.Status(http.StatusNoContent)
}
