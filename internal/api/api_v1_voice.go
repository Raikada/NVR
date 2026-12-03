// Package api: the endpoints of spoken conversations at a camera.
//
//	GET    /v1/cameras/{id}/conversation   whether one can be held, and the live one
//	POST   /v1/cameras/{id}/conversation   a person starts one
//	DELETE /v1/cameras/{id}/conversation   a person ends it
//
// All three need the permission to talk through a camera.
package api //nolint:revive

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/rbac"
	"github.com/bluenviron/mediamtx/internal/store"
)

// registerV1Voice registers the conversation endpoints.
func (a *API) registerV1Voice(r gin.IRouter) {
	perm := rbac.RequirePerm(rbac.PermCameraTalk, a.auditEmitter())
	r.GET("/cameras/:id/conversation", perm, a.onV1ConversationGet)
	r.POST("/cameras/:id/conversation", perm, a.onV1ConversationStart)
	r.DELETE("/cameras/:id/conversation", perm, a.onV1ConversationEnd)
}

// voiceCameraRow finds the request's camera, or writes the error and
// returns nil.
func (a *API) voiceCameraRow(ctx *gin.Context) *store.Camera {
	if a.Store == nil {
		a.writeError(ctx, http.StatusServiceUnavailable, errors.New("the recorder database is not open"))
		return nil
	}
	row, err := a.Store.Cameras.GetByID(ctx.Request.Context(), ctx.Param("id"))
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, store.ErrCameraNotFound) || (err == nil && row == nil) {
		a.writeErrorNoLog(ctx, http.StatusNotFound, errors.New("camera not found"))
		return nil
	}
	if err != nil {
		a.writeError(ctx, http.StatusInternalServerError, err)
		return nil
	}
	return row
}

// voiceWire is the answer for a conversation that is going on. It is
// read from memory, so it is current to the last line.
func voiceWire(c *voiceConv) defs.CameraConversation {
	conv := c.snapshot()
	return defs.CameraConversation{Available: true, Active: true, EventID: c.eventID, Conversation: &conv}
}

func (a *API) onV1ConversationGet(ctx *gin.Context) {
	row := a.voiceCameraRow(ctx)
	if row == nil {
		return
	}
	if c := a.voiceAt(row.ID); c != nil {
		ctx.JSON(http.StatusOK, voiceWire(c))
		return
	}
	out := defs.CameraConversation{Available: true}
	if _, no := a.voiceCheck(ctx.Request.Context(), row, false); no != nil {
		out.Available, out.Reason = false, no.sentence
	}
	ctx.JSON(http.StatusOK, out)
}

func (a *API) onV1ConversationStart(ctx *gin.Context) {
	row := a.voiceCameraRow(ctx)
	if row == nil {
		return
	}
	body, err := readLimitedBody(ctx)
	if err != nil {
		a.writeError(ctx, http.StatusBadRequest, err)
		return
	}
	var req defs.CameraConversationStart
	if len(body) > 0 {
		if err := json.Unmarshal(body, &req); err != nil {
			a.writeErrorNoLog(ctx, http.StatusBadRequest, errors.New("the request is not valid JSON"))
			return
		}
	}
	opening, ok := voiceOpening(req.Opening)
	if !ok {
		a.writeErrorNoLog(ctx, http.StatusBadRequest,
			fmt.Errorf("the opening can be at most %d characters", voiceOpeningMaxChars))
		return
	}
	principal := principalFromContext(ctx)
	c, no := a.voiceBegin(ctx.Request.Context(), voiceStart{
		camera: row, startedBy: defs.ConversationByOperator, opening: opening,
		actor: voiceActor{kind: principal.PrincipalKind, id: principal.Sub, sourceIP: clientIP(ctx)},
	})
	if no != nil {
		a.writeErrorNoLog(ctx, http.StatusConflict, errors.New(no.sentence))
		return
	}
	ctx.JSON(http.StatusCreated, voiceWire(c))
}

func (a *API) onV1ConversationEnd(ctx *gin.Context) {
	row := a.voiceCameraRow(ctx)
	if row == nil {
		return
	}
	if !a.voiceEnd(row.ID, defs.ConversationEndedStopped) {
		a.writeErrorNoLog(ctx, http.StatusNotFound, errors.New("no conversation is going on at this camera"))
		return
	}
	a.emitMutationAudit(ctx, "camera.conversation.ended", "camera", row.ID, map[string]string{"camera_id": row.ID})
	ctx.Status(http.StatusNoContent)
}
