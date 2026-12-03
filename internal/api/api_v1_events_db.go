// Package api: SP4 — DB-backed /v1/events list/get.
//
// The foundation's canonical events live in SQLite via events.Service
// (health transitions, vendor channels); the legacy in-memory buffer
// only ever saw config/auth operational noise, which belongs to the
// audit log. When the events service is wired (always, in production)
// the list/get endpoints serve the DB; the legacy path survives for
// pre-foundation tests and degraded boots.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/events"
)

// eventDBWire is the DB-backed event wire shape. Snapshot/thumbnail
// URLs are signed and short-lived; clients re-list to refresh them.
type eventDBWire struct {
	ID             string          `json:"id"`
	CameraID       string          `json:"camera_id"`
	TypeID         string          `json:"type_id"`
	Source         string          `json:"source"`
	OccurredAt     time.Time       `json:"occurred_at"`
	ReceivedAt     time.Time       `json:"received_at"`
	Severity       string          `json:"severity"`
	Payload        json.RawMessage `json:"payload,omitempty"`
	AcknowledgedAt *time.Time      `json:"acknowledged_at,omitempty"`
	AcknowledgedBy string          `json:"acknowledged_by,omitempty"`
	ExpiresAt      time.Time       `json:"expires_at"`
	SnapshotURL    string          `json:"snapshot_url,omitempty"`
	ThumbnailURL   string          `json:"thumbnail_url,omitempty"`
	// BestSnapshotURL is the best picture local detection kept of the
	// thing the event is about; an event local detection contributed to
	// has one.
	BestSnapshotURL string `json:"best_snapshot_url,omitempty"`
	// AudioURL is what the operator said, on a `talk` event recorded
	// while talk_record_audio was on.
	AudioURL string `json:"audio_url,omitempty"`
	ClipID   string `json:"clip_id,omitempty"`

	// An event is one occurrence and may stand for several reports. After
	// a report gave it a higher type (motion became person), type_id,
	// source and payload are those of that report; the first report is
	// steps[0]. id, occurred_at and received_at never change.

	// Label is the specific thing, in the detector's word ("dog",
	// "backpack"); absent when the type says it all.
	Label string `json:"label,omitempty"`
	// LastAt is when the latest report joined.
	LastAt *time.Time `json:"last_at,omitempty"`
	// Reports is how many reports the event stands for; present when
	// more than one.
	Reports int `json:"reports,omitempty"`
	// Steps is the trail, oldest first; absent on events from before
	// the trail existed.
	Steps []defs.EventStep `json:"steps,omitempty"`
	// Assistant is what the assistant made of the event.
	Assistant *defs.EventAssistant `json:"assistant,omitempty"`
	// Recognised is who and what was recognised on the event: faces
	// of people on file, and a vehicle with its plate when one was read.
	Recognised *defs.EventRecognition `json:"recognised,omitempty"`
	// Conversation is the spoken conversation held at the camera for
	// this event, as text; absent when nobody was spoken with.
	Conversation *defs.EventConversation `json:"conversation,omitempty"`
	// FaceSnapshotURL is the full-resolution picture the faces were
	// found in; the boxes of recognised.faces are fractions of it.
	FaceSnapshotURL string `json:"face_snapshot_url,omitempty"`
	// VehicleSnapshotURL is the picture of the vehicle the assistant
	// was shown.
	VehicleSnapshotURL string `json:"vehicle_snapshot_url,omitempty"`
	// UpdatedAt is when the event last changed after it was stored.
	UpdatedAt *time.Time `json:"updated_at,omitempty"`
}

// eventDBWireFromRow converts + enriches one event.
func (a *API) eventDBWireFromRow(ctx *gin.Context, ev *events.Event) eventDBWire {
	w := eventDBWire{
		ID:             ev.ID,
		CameraID:       ev.CameraID,
		TypeID:         ev.TypeID,
		Source:         ev.Source,
		OccurredAt:     ev.OccurredAt,
		ReceivedAt:     ev.ReceivedAt,
		Severity:       ev.Severity,
		AcknowledgedBy: ev.AcknowledgedBy,
		ExpiresAt:      ev.ExpiresAt,
		Label:          ev.Label,
		Steps:          ev.Steps,
		Assistant:      ev.Assistant,
		Recognised:     ev.Recognised,
		Conversation:   ev.Conversation,
	}
	if ev.Reports > 1 {
		w.Reports = ev.Reports
	}
	if !ev.LastAt.IsZero() {
		t := ev.LastAt
		w.LastAt = &t
	}
	if !ev.UpdatedAt.IsZero() {
		t := ev.UpdatedAt
		w.UpdatedAt = &t
	}
	if len(ev.PayloadJSON) > 0 && json.Valid(ev.PayloadJSON) {
		w.Payload = ev.PayloadJSON
	}
	if !ev.AcknowledgedAt.IsZero() {
		t := ev.AcknowledgedAt
		w.AcknowledgedAt = &t
	}
	if a.Store != nil && a.Signer != nil {
		if rows, err := a.Store.EventSnapshots.ListByEvent(ctx.Request.Context(), ev.ID); err == nil {
			for _, r := range rows {
				u := a.signedMediaURL("/v1/media/snapshots/" + ev.ID + "/" + r.Kind)
				switch r.Kind {
				case "full":
					w.SnapshotURL = u
				case "thumb":
					w.ThumbnailURL = u
				case bestSnapshotKind:
					w.BestSnapshotURL = u
				case talkAudioKind:
					w.AudioURL = u
				case faceSnapshotKind:
					w.FaceSnapshotURL = u
				case vehicleSnapshotKind:
					w.VehicleSnapshotURL = u
				}
			}
		}
	}
	if clip, ok := a.clipStore().FindByEventID(ev.ID); ok {
		w.ClipID = clip.ID
	}
	return w
}

// onV1EventsListDB serves GET /v1/events off the canonical store.
func (a *API) onV1EventsListDB(ctx *gin.Context) {
	filter := events.ListFilter{}
	if v := ctx.Query("camera_id"); v != "" {
		filter.CameraIDs = strings.Split(v, ",")
	}
	if v := ctx.Query("type_id"); v != "" {
		filter.TypeIDs = strings.Split(v, ",")
	}
	if v := ctx.Query("source"); v != "" {
		filter.Sources = strings.Split(v, ",")
	}
	// label: exact labels in the detector's words, comma-separated
	// ("dog,cat"). type_id finds an upgraded event by the type it has now.
	if v := ctx.Query("label"); v != "" {
		filter.Labels = strings.Split(v, ",")
	}
	// profile_id: events a person or a vehicle on file was recognised
	// on. plate: a plate in any writing ("abc 1234", "ABC-1234").
	filter.Known = strings.TrimSpace(ctx.Query("profile_id"))
	if v := ctx.Query("plate"); v != "" {
		key, ok := plateKey(v)
		if !ok {
			a.writeError(ctx, http.StatusBadRequest, errors.New("plate must have 2 to 10 letters or digits"))
			return
		}
		filter.Plate = key
	}
	if v := ctx.Query("from"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			a.writeError(ctx, http.StatusBadRequest, errors.New("from must be RFC3339"))
			return
		}
		filter.From = t
	}
	if v := ctx.Query("to"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			a.writeError(ctx, http.StatusBadRequest, errors.New("to must be RFC3339"))
			return
		}
		filter.To = t
	}
	if v := ctx.Query("min_severity"); v != "" {
		filter.MinSev = v
	}
	filter.OnlyUnack = ctx.Query("unacknowledged") == "true"
	// alerts=true asks for what belongs in alerts. While the assistant
	// reviews events that is what it found worth attention and what
	// nobody should miss; while it does not, it is every event.
	filter.Alerts = ctx.Query("alerts") == "true" && a.assistantReviewsEvents(ctx.Request.Context())
	filter.Cursor = ctx.Query("cursor")
	if v := ctx.Query("items_per_page"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			a.writeError(ctx, http.StatusBadRequest, errors.New("items_per_page must be a positive integer"))
			return
		}
		filter.Limit = n
	}

	rows, next, err := a.EventsService.List(ctx.Request.Context(), filter)
	if err != nil {
		a.writeError(ctx, http.StatusInternalServerError, err)
		return
	}
	items := make([]eventDBWire, 0, len(rows))
	for _, ev := range rows {
		items = append(items, a.eventDBWireFromRow(ctx, ev))
	}
	ctx.JSON(http.StatusOK, gin.H{
		"items":       items,
		"item_count":  len(items),
		"next_cursor": next,
	})
}

// onV1EventsGetDB serves GET /v1/events/:id off the canonical store.
func (a *API) onV1EventsGetDB(ctx *gin.Context) {
	ev, err := a.EventsService.Get(ctx.Request.Context(), ctx.Param("id"))
	if err != nil {
		a.writeError(ctx, http.StatusNotFound, errors.New("event not found"))
		return
	}
	w := a.eventDBWireFromRow(ctx, ev)
	ctx.JSON(http.StatusOK, &w)
}

// ----- Phase A B3: acknowledge-all + bookmarks ----------------------

type ackAllRequest struct {
	CameraID string     `json:"camera_id"`
	Before   *time.Time `json:"before"`
}

// onV1EventsAcknowledgeAll handles POST /v1/events/acknowledge-all.
func (a *API) onV1EventsAcknowledgeAll(ctx *gin.Context) {
	if a.EventsService == nil {
		a.writeError(ctx, http.StatusServiceUnavailable, errors.New("events service not wired"))
		return
	}
	var req ackAllRequest
	_ = ctx.ShouldBindJSON(&req) // empty body = ack everything
	var before time.Time
	if req.Before != nil {
		before = *req.Before
	}
	n, err := a.EventsService.AcknowledgeAll(ctx.Request.Context(), req.CameraID, before, a.localUserSub(ctx))
	if err != nil {
		a.writeError(ctx, http.StatusInternalServerError, err)
		return
	}
	ctx.JSON(http.StatusOK, gin.H{"acknowledged": n})
}

type bookmarkRequest struct {
	Time *time.Time `json:"time"`
	Note string     `json:"note"`
}

// onV1CameraBookmarkPost handles POST /v1/cameras/:id/bookmarks —
// bookmarks are plain events of the seeded `bookmark` type, so the
// timeline, retention, and export machinery inherit them for free.
func (a *API) onV1CameraBookmarkPost(ctx *gin.Context) {
	if a.EventsService == nil || a.Store == nil {
		a.writeError(ctx, http.StatusServiceUnavailable, errors.New("events service not wired"))
		return
	}
	camID := ctx.Param("id")
	if _, err := a.Store.Cameras.GetByID(ctx.Request.Context(), camID); err != nil {
		a.writeError(ctx, http.StatusNotFound, errors.New("camera not found"))
		return
	}
	var req bookmarkRequest
	_ = ctx.ShouldBindJSON(&req)
	at := time.Now().UTC()
	if req.Time != nil {
		at = req.Time.UTC()
	}
	payload, _ := json.Marshal(map[string]string{"note": req.Note})
	ev := &events.Event{
		CameraID:    camID,
		TypeID:      "bookmark",
		Source:      "user",
		OccurredAt:  at,
		Severity:    "info",
		PayloadJSON: payload,
	}
	if err := a.EventsService.Insert(ctx.Request.Context(), ev); err != nil {
		a.writeError(ctx, http.StatusInternalServerError, err)
		return
	}
	a.emitMutationAudit(ctx, "event.bookmark_created", "event", ev.ID, map[string]string{
		"camera_id": camID,
	})
	w := a.eventDBWireFromRow(ctx, ev)
	ctx.JSON(http.StatusCreated, &w)
}

// assistantReviewsEvents reports whether the assistant looks at events
// as they come in: auto investigations or smart notifications is on.
func (a *API) assistantReviewsEvents(ctx context.Context) bool {
	a.mutex.RLock()
	reg := a.Extensions
	a.mutex.RUnlock()
	if reg == nil {
		return false
	}
	for _, id := range []string{autoExtensionID, smartExtensionID} {
		if ext, err := reg.Get(ctx, id); err == nil && ext.Enabled {
			return true
		}
	}
	return false
}
