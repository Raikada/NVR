// Package api: investigations ("cases").
//
// A case is a folder of evidence about one incident: clips, snapshots,
// frame sequences, events, audit excerpts and notes, in an order the
// investigator chooses, with a summary. This file is the folder
// itself. The footage holds are in case_holds.go; the conversation
// and the ZIP download build on the functions here (addCaseItem,
// setCaseSummary, loadCaseDetail, caseItemSegments).
package api //nolint:revive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/logger"
	"github.com/bluenviron/mediamtx/internal/rbac"
	"github.com/bluenviron/mediamtx/internal/store"
)

// Audit actions of investigations.
const (
	auditActionCaseCreated     = "case.created"
	auditActionCaseItemAdded   = "case.item_added"
	auditActionCaseItemRemoved = "case.item_removed"
	// auditActionCaseItemEdited is written when a caption or a note's
	// text is changed, with the item and which of the two, never the
	// words.
	auditActionCaseItemEdited = "case.item_edited"
	auditActionCaseExported   = "case.exported"
	auditActionCaseClosed     = "case.closed"
	auditActionCaseReopened   = "case.reopened"
	auditActionCaseDeleted    = "case.deleted"
	// auditActionAICaseUpdated is written instead of case.item_added
	// when the assistant adds an item or writes the summary.
	auditActionAICaseUpdated = "ai.case.updated"
	// auditActionAICaseOpened is written instead of case.created when
	// auto investigations open a case.
	auditActionAICaseOpened = "ai.case.opened"
	// A person's verdict on a case auto investigations opened.
	auditActionCaseConfirmed = "case.confirmed"
	auditActionCaseDismissed = "case.dismissed"

	auditResourceCase = "case"
)

// Limits of a case folder.
const (
	caseMaxTitleLen   = 120
	caseMaxCaptionLen = 500
	caseMaxNoteLen    = 10000
	caseMaxSummaryLen = 20000
	caseMaxItems      = 500
	caseMaxClipLength = 2 * time.Hour
	caseMaxFrames     = 120
	// A frame sequence holds every segment in its range, like a clip,
	// so its range has the same limit however far apart the frames are.
	caseMaxFrameSequenceLength = caseMaxClipLength
	caseMaxAuditRows           = 200
	// A case started from an event opens on the minutes around it.
	caseEventWindowBefore = 2 * time.Minute
	caseEventWindowAfter  = 5 * time.Minute
)

func (a *API) registerV1Cases(r gin.IRouter) {
	read := rbac.RequirePerm(rbac.PermCaseRead, a.auditEmitter())
	write := rbac.RequirePerm(rbac.PermCaseWrite, a.auditEmitter())
	del := rbac.RequirePerm(rbac.PermCaseDelete, a.auditEmitter())
	r.GET("/cases", read, a.onV1CasesList)
	r.POST("/cases", write, a.onV1CasesPost)
	r.GET("/cases/:id", read, a.onV1CaseGet)
	r.PATCH("/cases/:id", write, a.onV1CasePatch)
	r.DELETE("/cases/:id", del, a.onV1CaseDelete)
	r.POST("/cases/:id/review", write, a.onV1CaseReview)
	r.POST("/cases/:id/items", write, a.onV1CaseItemsPost)
	r.PUT("/cases/:id/items/order", write, a.onV1CaseItemsOrder)
	r.PATCH("/cases/:id/items/:item", write, a.onV1CaseItemPatch)
	r.DELETE("/cases/:id/items/:item", write, a.onV1CaseItemDelete)
}

// caseError is a refusal with the HTTP status it maps to. Its message
// is a sentence for the person (or the assistant) who asked.
type caseError struct {
	status int
	msg    string
}

func (e *caseError) Error() string { return e.msg }

func caseErrorf(status int, format string, args ...any) error {
	return &caseError{status: status, msg: fmt.Sprintf(format, args...)}
}

// caseErrorStatus maps an error from the case functions to an HTTP
// status and the message to show.
func caseErrorStatus(err error) (int, string) {
	var ce *caseError
	switch {
	case errors.As(err, &ce):
		return ce.status, ce.msg
	case errors.Is(err, store.ErrCaseNotFound):
		return http.StatusNotFound, "This investigation does not exist. It may have been deleted."
	case errors.Is(err, store.ErrCaseItemNotFound):
		return http.StatusNotFound, "This item is not in the investigation. It may have been removed."
	case errors.Is(err, store.ErrCaseExportNotFound):
		return http.StatusNotFound, "This download does not exist. Start a new one."
	case errors.Is(err, store.ErrCaseClosed):
		return http.StatusConflict, "The investigation is closed. Reopen it to change what is in it."
	case errors.Is(err, store.ErrCaseFull):
		return http.StatusConflict, fmt.Sprintf("An investigation holds at most %d items. Remove some, or start another investigation.", caseMaxItems)
	case errors.Is(err, store.ErrCaseOrderMismatch):
		return http.StatusBadRequest, "The new order must list every item of the investigation exactly once. Reload the folder and try again."
	}
	return http.StatusInternalServerError, "The recorder could not do that. The recorder log has the reason."
}

func (a *API) writeCaseError(ctx *gin.Context, err error) {
	status, msg := caseErrorStatus(err)
	if status == http.StatusInternalServerError {
		// Internal errors can carry file paths and SQL: the log gets
		// the detail, the caller a plain sentence.
		a.Log(logger.Error, "cases: %v", err)
	}
	a.writeError(ctx, status, errors.New(msg))
}

// caseCaller is who is changing a case: the person at the client, or
// the assistant working for one. Actor is what the case records
// (opened by, added by). Role decides what they may add: an audit
// excerpt is for administrators. SourceIP and CorrelationID go into
// the audit entries; for the assistant the correlation id is the
// conversation turn's.
type caseCaller struct {
	Actor         defs.CaseActor
	Role          rbac.Role
	SourceIP      string
	CorrelationID string
	// PrincipalKind is the audit actor kind of a person (local user
	// unless set). Ignored when Actor.Kind is ai.
	PrincipalKind defs.AuditActorKind
	// ItemID is the id the item being added gets, when the caller must
	// be able to add it once only: the assistant's tool call (its id
	// comes from the call, so the same call never adds two items) and
	// the note that an investigation stopped early. Empty for a person:
	// every item a person adds gets an id of its own.
	ItemID string
}

// caseCallerFromRequest describes the signed-in user of a request.
func caseCallerFromRequest(ctx *gin.Context) caseCaller {
	p := principalFromContext(ctx)
	by := caseCaller{
		Actor:         defs.CaseActor{Kind: defs.CaseActorUser, ID: p.Sub},
		SourceIP:      clientIP(ctx),
		PrincipalKind: p.PrincipalKind,
	}
	if v, ok := ctx.Get(rbac.ClaimsContextKey); ok {
		if claims, ok := v.(rbac.Claims); ok {
			by.Role = claims.Role
			by.Actor.Name = claims.Username
			if by.Actor.ID == "" {
				by.Actor.ID = claims.UserID
			}
		}
	}
	if by.Actor.Name == "" {
		by.Actor.Name = by.Actor.ID
	}
	return by
}

// auditCase writes one audit entry about a case. What the assistant
// does is written as the AI actor with who it acted for. attrs must
// never carry note text, captions or summaries.
func (a *API) auditCase(by caseCaller, action, caseID string, attrs map[string]string) {
	in := defs.AuditLogEntryInput{
		ActorKind:     by.PrincipalKind,
		ActorID:       by.Actor.ID,
		Action:        action,
		Outcome:       defs.AuditOutcomeSuccess,
		ResourceKind:  auditResourceCase,
		ResourceID:    caseID,
		CorrelationID: by.CorrelationID,
		SourceIP:      by.SourceIP,
		Attributes:    attrs,
	}
	if in.ActorKind == "" {
		in.ActorKind = defs.AuditActorKindLocalUser
	}
	if by.Actor.Kind == defs.CaseActorAI {
		in.ActorKind = defs.AuditActorKindAI
		if in.Attributes == nil {
			in.Attributes = map[string]string{}
		}
		in.Attributes["on_behalf_of"] = by.Actor.OnBehalfOf
	}
	a.emitAudit(in)
}

func (a *API) casesReady(ctx *gin.Context) bool {
	if a.Store == nil {
		a.writeError(ctx, http.StatusServiceUnavailable,
			errors.New("investigations are not available: the recorder database is not open"))
		return false
	}
	return true
}

// decodeCaseBody reads a JSON body strictly: a misspelled field is an
// error, not something silently dropped.
func decodeCaseBody(ctx *gin.Context, into any) error {
	body, err := readLimitedBody(ctx)
	if err != nil {
		return caseErrorf(http.StatusBadRequest, "The request could not be read.")
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		return caseErrorf(http.StatusBadRequest, "The request is not valid: %v.", err)
	}
	return nil
}

func runeLen(s string) int { return utf8.RuneCountInString(s) }

func cleanCaseTitle(title string) (string, error) {
	title = strings.TrimSpace(title)
	if title == "" {
		return "", caseErrorf(http.StatusBadRequest, "Give the investigation a title.")
	}
	if runeLen(title) > caseMaxTitleLen {
		return "", caseErrorf(http.StatusBadRequest, "The title can be at most %d characters.", caseMaxTitleLen)
	}
	return title, nil
}

func checkCaseWindow(start, end time.Time) error {
	if start.IsZero() != end.IsZero() {
		return caseErrorf(http.StatusBadRequest, "Give both the start and the end of the time window, or neither.")
	}
	if !start.IsZero() && !start.Before(end) {
		return caseErrorf(http.StatusBadRequest, "The time window must start before it ends.")
	}
	return nil
}

func timeOrZero(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return t.UTC()
}

func timePtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	u := t.UTC()
	return &u
}

func encodeCaseActor(actor defs.CaseActor) string {
	b, _ := json.Marshal(actor)
	return string(b)
}

func decodeCaseActor(s string) defs.CaseActor {
	var actor defs.CaseActor
	if s != "" {
		_ = json.Unmarshal([]byte(s), &actor)
	}
	return actor
}

// caseItemBody is what body_json holds, by kind: the event copy, the
// audit query with its entries, or the note text.
type caseItemBody struct {
	Event        *defs.Event          `json:"event,omitempty"`
	AuditQuery   *defs.CaseAuditQuery `json:"audit_query,omitempty"`
	AuditEntries []defs.AuditLogEntry `json:"audit_entries,omitempty"`
	Text         string               `json:"text,omitempty"`
}

// caseToWire converts a stored case. Item count, cameras and held
// bytes come from its items; see caseFootage.
func caseToWire(c *store.Case) defs.Case {
	out := defs.Case{
		ID:          c.ID,
		Title:       c.Title,
		State:       defs.CaseState(c.State),
		Summary:     c.Summary,
		WindowStart: timePtr(c.WindowStart),
		WindowEnd:   timePtr(c.WindowEnd),
		CameraIDs:   []string{},
		OpenedBy:    decodeCaseActor(c.OpenedByJSON),
		CreatedAt:   c.CreatedAt,
		UpdatedAt:   c.UpdatedAt,
		ClosedAt:    timePtr(c.ClosedAt),
		Origin:      defs.CaseOrigin(c.Origin),
		Review:      defs.CaseReview(c.Review),
		ReviewedAt:  timePtr(c.ReviewedAt),
		Score:       c.Score,
		Category:    c.Category,
	}
	if out.Origin == "" {
		out.Origin = defs.CaseOriginUser
	}
	if c.Summary != "" && c.SummaryByJSON != "" {
		by := decodeCaseActor(c.SummaryByJSON)
		out.SummaryBy = &by
	}
	// The recorder closes a review nobody made; then there is a time
	// and no person.
	if c.ReviewedByJSON != "" {
		by := decodeCaseActor(c.ReviewedByJSON)
		out.ReviewedBy = &by
	}
	return out
}

// caseItemToWire converts a stored item. HeldBytes and HasFootage are
// left for the caller, who knows the case's state.
func caseItemToWire(it *store.CaseItem) defs.CaseItem {
	out := defs.CaseItem{
		ID:           it.ID,
		CaseID:       it.CaseID,
		Kind:         defs.CaseItemKind(it.Kind),
		Position:     it.Position,
		Caption:      it.Caption,
		CameraID:     it.CameraID,
		From:         timePtr(it.From),
		To:           timePtr(it.To),
		EverySeconds: it.EverySeconds,
		AddedBy:      decodeCaseActor(it.AddedByJSON),
		CreatedAt:    it.CreatedAt,
	}
	if it.CropJSON != "" {
		var crop defs.CaseCrop
		if json.Unmarshal([]byte(it.CropJSON), &crop) == nil {
			out.Crop = &crop
		}
	}
	if it.BodyJSON != "" {
		var body caseItemBody
		if json.Unmarshal([]byte(it.BodyJSON), &body) == nil {
			out.Event, out.AuditQuery, out.AuditEntries, out.Text = body.Event, body.AuditQuery, body.AuditEntries, body.Text
		}
	}
	return out
}

// caseExportToWire converts a stored export. The file path stays on
// the recorder.
func caseExportToWire(e *store.CaseExport) defs.CaseExport {
	out := defs.CaseExport{
		ID:          e.ID,
		CaseID:      e.CaseID,
		State:       defs.CaseExportState(e.State),
		Progress:    e.Progress,
		Stage:       e.Stage,
		SizeBytes:   e.SizeBytes,
		SHA256:      e.SHA256,
		Error:       e.Error,
		RequestedBy: e.RequestedBy,
		CreatedAt:   e.CreatedAt,
		ReadyAt:     timePtr(e.ReadyAt),
	}
	if e.SkippedJSON != "" {
		_ = json.Unmarshal([]byte(e.SkippedJSON), &out.Skipped)
	}
	return out
}

// caseItemFootage is what an item's footage looks like right now.
type caseItemFootage struct {
	heldBytes  int64
	hasFootage bool
}

// caseFootage works out, for one case, the cameras its items use (in
// first-use order), whether each footage item still has recordings,
// and how many bytes the case holds. Only an open case holds
// anything; a segment two items share is counted once for the case.
func (a *API) caseFootage(c *store.Case, items []*store.CaseItem, lister *caseSegmentLister) (
	cameras []string, perItem map[string]caseItemFootage, heldBytes int64,
) {
	cameras = []string{}
	perItem = make(map[string]caseItemFootage, len(items))
	seenCam := map[string]bool{}
	sizes := map[string]int64{}
	open := c.State == store.CaseStateOpen
	for _, it := range items {
		if it.CameraID != "" && !seenCam[it.CameraID] {
			seenCam[it.CameraID] = true
			cameras = append(cameras, it.CameraID)
		}
		segs, err := lister.forItem(it.Kind, it.CameraID, it.From, it.To)
		if err != nil {
			// The disk could not be read. The folder is still worth
			// showing; the footage just reads as unavailable.
			a.Log(logger.Warn, "investigation %s: %v", c.ID, err)
			continue
		}
		f := caseItemFootage{hasFootage: len(segs) > 0}
		if open {
			for _, s := range segs {
				size, ok := sizes[s.path]
				if !ok {
					if fi, err := os.Stat(s.path); err == nil {
						size = fi.Size()
					}
					sizes[s.path] = size
					heldBytes += size
				}
				f.heldBytes += size
			}
		}
		perItem[it.ID] = f
	}
	return cameras, perItem, heldBytes
}

// loadCaseDetail returns a case as GET /v1/cases/{id} shows it: the
// case with its cameras, item count and held bytes, every item in
// folder order with its own held bytes and whether its footage still
// exists, and the latest export if there is one. The error is
// store.ErrCaseNotFound when there is no such case; pass any error to
// caseErrorStatus for the status and message.
func (a *API) loadCaseDetail(ctx context.Context, caseID string) (*defs.CaseDetail, error) {
	if a.Store == nil {
		return nil, caseErrorf(http.StatusServiceUnavailable, "Investigations are not available: the recorder database is not open.")
	}
	c, err := a.Store.Cases.Get(ctx, caseID)
	if err != nil {
		return nil, err
	}
	items, err := a.Store.CaseItems.ListByCase(ctx, caseID)
	if err != nil {
		return nil, err
	}
	out := &defs.CaseDetail{Case: caseToWire(c), Items: make([]defs.CaseItem, 0, len(items))}
	cameras, perItem, held := a.caseFootage(c, items, newCaseSegmentLister(a.confPaths()))
	out.CameraIDs, out.HeldBytes, out.ItemCount = cameras, held, len(items)
	for _, it := range items {
		w := caseItemToWire(it)
		w.HeldBytes, w.HasFootage = perItem[it.ID].heldBytes, perItem[it.ID].hasFootage
		out.Items = append(out.Items, w)
	}
	exp, err := a.Store.CaseExports.LatestForCase(ctx, caseID)
	if err != nil {
		return nil, err
	}
	if exp != nil {
		w := caseExportToWire(exp)
		out.Export = &w
	}
	return out, nil
}

// caseItemSegments returns the recording segments an item uses as
// they are on disk now, oldest first: the files to cut a clip from,
// or to decode a snapshot or frame sequence from. It is empty when
// the footage is gone and for kinds that have no footage. The export
// passes the result to stitchSegments and buildTrimPlan; the holds
// are computed the same way, so what an open case holds is exactly
// what this returns.
func (a *API) caseItemSegments(item *defs.CaseItem) ([]segmentLookup, error) {
	if item == nil {
		return nil, nil
	}
	return newCaseSegmentLister(a.confPaths()).
		forItem(string(item.Kind), item.CameraID, timeOrZero(item.From), timeOrZero(item.To))
}

// caseCameraExists reports whether a camera id names a camera this
// recorder knows: one in the database, or a recording path.
func (a *API) caseCameraExists(ctx context.Context, cameraID string) bool {
	if cameraID == "" {
		return false
	}
	if a.Store != nil {
		if c, err := a.Store.Cameras.GetByID(ctx, cameraID); err == nil && c != nil {
			return true
		}
	}
	_, _, err := a.cameraRecordPath(cameraID)
	return err == nil
}

// caseEventCopy loads an event to keep in a case. The copy is in the
// canonical Event shape so it reads the same after the event itself
// has been removed by retention. It returns the camera and the moment
// the item points at.
func (a *API) caseEventCopy(ctx context.Context, eventID string) (*defs.Event, string, time.Time, error) {
	if a.Store != nil {
		if ev, err := a.Store.Events.GetByID(ctx, eventID); err == nil && ev != nil {
			out := &defs.Event{
				ID:          ev.ID,
				OccurredAt:  ev.OccurredAt.UTC(),
				Kind:        ev.TypeID,
				Severity:    defs.EventSeverity(ev.Severity),
				SubjectKind: defs.EventSubjectKindCamera,
				SubjectID:   ev.CameraID,
				Attributes:  map[string]string{},
			}
			if ev.Source != "" {
				out.Attributes["source"] = ev.Source
			}
			var payload map[string]json.RawMessage
			if json.Unmarshal([]byte(ev.PayloadJSON), &payload) == nil {
				for k, raw := range payload {
					var s string
					if json.Unmarshal(raw, &s) != nil {
						s = string(raw)
					}
					// A detail too long to read in a folder is not
					// worth keeping a copy of.
					if s == "" || len(s) > 2000 {
						continue
					}
					switch k {
					case "message", "note", "description":
						if out.Message == "" {
							out.Message = s
							continue
						}
					}
					out.Attributes[k] = s
				}
			}
			if len(out.Attributes) == 0 {
				out.Attributes = nil
			}
			return out, ev.CameraID, ev.OccurredAt.UTC(), nil
		}
	}
	// Events about the recorder itself (a camera going offline, a
	// full disk) live in memory in the canonical shape already.
	if ev, ok := a.eventStore().GetByID(eventID); ok {
		cam := ""
		if ev.SubjectKind == defs.EventSubjectKindCamera {
			cam = ev.SubjectID
		}
		return &ev, cam, ev.OccurredAt.UTC(), nil
	}
	return nil, "", time.Time{}, caseErrorf(http.StatusBadRequest,
		"That event does not exist. It may have been removed by event retention.")
}

// caseAuditExcerpt runs an audit search now and returns the newest
// matches, oldest first, at most caseMaxAuditRows. Action may end in
// ".*" to match a family, as in the assistant's search_audit tool.
func caseAuditExcerpt(q *defs.CaseAuditQuery) ([]defs.AuditLogEntry, error) {
	from, to := timeOrZero(q.From), timeOrZero(q.To)
	entries, err := auditEntriesBetween(from, to)
	if err != nil {
		return nil, err
	}
	prefix := ""
	if strings.HasSuffix(q.Action, ".*") {
		prefix = strings.TrimSuffix(q.Action, "*")
	}
	var out []defs.AuditLogEntry
	for i := len(entries) - 1; i >= 0 && len(out) < caseMaxAuditRows; i-- {
		e := entries[i]
		switch {
		case prefix != "" && !strings.HasPrefix(e.Action, prefix):
			continue
		case prefix == "" && q.Action != "" && e.Action != q.Action:
			continue
		case q.Actor != "" && e.ActorID != q.Actor:
			continue
		case q.IP != "" && bareIP(e.SourceIP) != bareIP(q.IP):
			continue
		case q.Outcome != "" && string(e.Outcome) != q.Outcome:
			continue
		}
		out = append(out, e)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].OccurredAt.Before(out[j].OccurredAt) })
	return out, nil
}

// buildCaseItem checks a new item against the rules for its kind and
// returns the row to store. It is the one place those rules live: the
// HTTP handler and the assistant's tools both come through here (by
// way of addCaseItem), so neither can add what the other could not.
func (a *API) buildCaseItem(ctx context.Context, in defs.CaseItemCreate, by caseCaller) (*store.CaseItem, error) {
	bad := func(format string, args ...any) (*store.CaseItem, error) {
		return nil, caseErrorf(http.StatusBadRequest, format, args...)
	}
	caption := strings.TrimSpace(in.Caption)
	if runeLen(caption) > caseMaxCaptionLen {
		return bad("A caption can be at most %d characters.", caseMaxCaptionLen)
	}
	id := by.ItemID
	if id == "" {
		id = uuid.NewString()
	}
	it := &store.CaseItem{
		ID:          id,
		Kind:        string(in.Kind),
		Caption:     caption,
		AddedByJSON: encodeCaseActor(by.Actor),
		CreatedAt:   time.Now().UTC(),
	}
	from, to := timeOrZero(in.From), timeOrZero(in.To)
	now := time.Now()

	// needCamera is shared by the three kinds that point at footage.
	needCamera := func() error {
		if in.CameraID == "" {
			return caseErrorf(http.StatusBadRequest, "Say which camera this is from.")
		}
		if !a.caseCameraExists(ctx, in.CameraID) {
			return caseErrorf(http.StatusBadRequest, "There is no camera with the id %q.", in.CameraID)
		}
		it.CameraID = in.CameraID
		return nil
	}

	var body caseItemBody
	switch in.Kind {
	case defs.CaseItemClip:
		if err := needCamera(); err != nil {
			return nil, err
		}
		switch {
		case from.IsZero() || to.IsZero():
			return bad("A clip needs a start and an end time.")
		case !from.Before(to):
			return bad("A clip must start before it ends.")
		case to.After(now):
			return bad("A clip cannot end in the future.")
		case to.Sub(from) > caseMaxClipLength:
			return bad("A clip can be at most 2 hours long. Add a longer stretch as several clips.")
		}
		it.From, it.To = from, to

	case defs.CaseItemSnapshot:
		if err := needCamera(); err != nil {
			return nil, err
		}
		switch {
		case from.IsZero():
			return bad("A snapshot needs the moment it shows.")
		case from.After(now):
			return bad("A snapshot cannot be of a moment in the future.")
		}
		if in.Crop != nil {
			if in.Crop.W <= 0 || in.Crop.H <= 0 || in.Crop.X < 0 || in.Crop.Y < 0 {
				return bad("A crop needs a width and a height above zero, inside the picture.")
			}
			b, _ := json.Marshal(in.Crop)
			it.CropJSON = string(b)
		}
		it.From, it.To = from, from

	case defs.CaseItemFrameSequence:
		if err := needCamera(); err != nil {
			return nil, err
		}
		switch {
		case from.IsZero() || to.IsZero():
			return bad("A frame sequence needs a start and an end time.")
		case !from.Before(to):
			return bad("A frame sequence must start before it ends.")
		case to.After(now):
			return bad("A frame sequence cannot end in the future.")
		case to.Sub(from) > caseMaxFrameSequenceLength:
			return bad("A frame sequence can cover at most 2 hours. Add a longer stretch as several sequences.")
		case in.EverySeconds <= 0:
			return bad("Say how many seconds apart the frames are.")
		case to.Sub(from).Seconds()/in.EverySeconds > caseMaxFrames:
			return bad("A frame sequence can have at most %d frames. Shorten the range or space the frames further apart.", caseMaxFrames)
		}
		it.From, it.To, it.EverySeconds = from, to, in.EverySeconds

	case defs.CaseItemEvent:
		if in.EventID == "" {
			return bad("Say which event to add.")
		}
		ev, cam, at, err := a.caseEventCopy(ctx, in.EventID)
		if err != nil {
			return nil, err
		}
		body.Event = ev
		it.CameraID, it.From = cam, at

	case defs.CaseItemAuditExcerpt:
		// The same rule as the assistant's audit tools: the audit log
		// in bulk is for administrators, whatever else a role reads.
		if (by.Role != rbac.RoleAdmin && by.Role != rbac.RoleOwner) || !rbac.HasPermission(by.Role, rbac.PermAuditRead) {
			return nil, caseErrorf(http.StatusForbidden, "Only an administrator can add an excerpt of the audit log.")
		}
		if in.AuditQuery == nil {
			return bad("Say which audit entries to take: a time range, and optionally an action, actor, address or outcome.")
		}
		q := *in.AuditQuery
		if q.From != nil && q.To != nil && !q.From.Before(*q.To) {
			return bad("The audit range must start before it ends.")
		}
		entries, err := caseAuditExcerpt(&q)
		if err != nil {
			return nil, fmt.Errorf("read the audit log: %w", err)
		}
		body.AuditQuery, body.AuditEntries = &q, entries

	case defs.CaseItemNote:
		text := strings.TrimSpace(in.Text)
		if text == "" {
			return bad("A note needs some text.")
		}
		if runeLen(text) > caseMaxNoteLen {
			return bad("A note can be at most %d characters.", caseMaxNoteLen)
		}
		body.Text = text

	default:
		return bad("An item must be a clip, snapshot, frame_sequence, event, audit_excerpt or note.")
	}

	if body.Event != nil || body.AuditQuery != nil || body.Text != "" {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		it.BodyJSON = string(b)
	}
	return it, nil
}

// caseItemAuditAttrs describes an item for the audit log: what it is
// and where it points, never what was written in it.
func caseItemAuditAttrs(it *store.CaseItem) map[string]string {
	attrs := map[string]string{"item_id": it.ID, "item_kind": it.Kind}
	if it.CameraID != "" {
		attrs["camera_id"] = it.CameraID
	}
	if !it.From.IsZero() {
		attrs["from"] = it.From.UTC().Format(time.RFC3339)
	}
	if !it.To.IsZero() && !it.To.Equal(it.From) {
		attrs["to"] = it.To.UTC().Format(time.RFC3339)
	}
	return attrs
}

// itemWithFootage converts a stored item and fills in what it holds.
func (a *API) itemWithFootage(c *store.Case, it *store.CaseItem) defs.CaseItem {
	w := caseItemToWire(it)
	_, perItem, _ := a.caseFootage(c, []*store.CaseItem{it}, newCaseSegmentLister(a.confPaths()))
	w.HeldBytes, w.HasFootage = perItem[it.ID].heldBytes, perItem[it.ID].hasFootage
	return w
}

// caseItemAdded does what follows the insert of an item: the footage
// it points at is held from now on, and the audit entry is written
// (case.item_added for a person, ai.case.updated for the assistant).
// afterRestart is empty for an item that was just added. It is "done"
// when the recorder found, after a tool call was cut off, that the
// call had added its item: the first entry may have been lost with the
// stop, so a second one is written and labelled.
func (a *API) caseItemAdded(ctx context.Context, by caseCaller, it *store.CaseItem, afterRestart string) {
	if caseItemHoldsFootage(it.Kind) {
		a.refreshCaseHolds(ctx)
	}
	action := auditActionCaseItemAdded
	if by.Actor.Kind == defs.CaseActorAI {
		action = auditActionAICaseUpdated
	}
	attrs := caseItemAuditAttrs(it)
	if afterRestart != "" {
		attrs["after_restart"] = afterRestart
	}
	a.auditCase(by, action, it.CaseID, attrs)
}

// addCaseItem validates a new item and adds it to the end of a case's
// folder as the given caller. The HTTP handler and the assistant's
// case tools both use it. It refuses a closed case and a full one,
// widens the case's time window to take in new footage, starts
// holding that footage before it returns, and writes the audit entry
// (case.item_added for a person, ai.case.updated for the assistant).
// Errors carry a message fit to show; caseErrorStatus gives the HTTP
// status.
//
// A caller that names the item's id (by.ItemID) adds it once: when the
// case already holds that item it is returned as it is, its footage is
// held again, and no second audit entry is written.
func (a *API) addCaseItem(ctx context.Context, caseID string, in defs.CaseItemCreate, by caseCaller) (*defs.CaseItem, error) {
	if a.Store == nil {
		return nil, caseErrorf(http.StatusServiceUnavailable, "Investigations are not available: the recorder database is not open.")
	}
	// Checked here as well as in the insert, so a closed or missing
	// case is refused before an audit search or event lookup runs.
	c, err := a.Store.Cases.Get(ctx, caseID)
	if err != nil {
		return nil, err
	}
	if by.ItemID != "" {
		have, gerr := a.Store.CaseItems.Get(ctx, caseID, by.ItemID)
		switch {
		case gerr == nil:
			if caseItemHoldsFootage(have.Kind) {
				a.refreshCaseHolds(ctx)
			}
			w := a.itemWithFootage(c, have)
			return &w, nil
		case !errors.Is(gerr, store.ErrCaseItemNotFound):
			return nil, gerr
		}
	}
	if c.State != store.CaseStateOpen {
		return nil, store.ErrCaseClosed
	}
	it, err := a.buildCaseItem(ctx, in, by)
	if err != nil {
		return nil, err
	}
	it.CaseID = caseID
	if err := a.Store.CaseItems.Append(ctx, it, store.CaseItemAppend{
		MaxItems: caseMaxItems, WidenWindow: caseItemHoldsFootage(it.Kind),
	}); err != nil {
		return nil, err
	}
	a.caseItemAdded(ctx, by, it, "")
	w := a.itemWithFootage(c, it)
	return &w, nil
}

// setCaseSummary replaces a case's summary as the given caller and
// records them as its author; an empty summary clears both. The PATCH
// handler and the assistant's set_summary tool use it. When the
// assistant writes it, the change is audited as ai.case.updated
// (without the text).
func (a *API) setCaseSummary(ctx context.Context, caseID, summary string, by caseCaller) error {
	if a.Store == nil {
		return caseErrorf(http.StatusServiceUnavailable, "Investigations are not available: the recorder database is not open.")
	}
	summary = strings.TrimSpace(summary)
	if runeLen(summary) > caseMaxSummaryLen {
		return caseErrorf(http.StatusBadRequest, "A summary can be at most %d characters.", caseMaxSummaryLen)
	}
	byJSON := ""
	if summary != "" {
		byJSON = encodeCaseActor(by.Actor)
	}
	if err := a.Store.Cases.SetSummary(ctx, caseID, summary, byJSON); err != nil {
		return err
	}
	if by.Actor.Kind == defs.CaseActorAI {
		a.auditCase(by, auditActionAICaseUpdated, caseID, map[string]string{"change": "summary"})
	}
	return nil
}

// ------------------------------------------------------------- handlers

func (a *API) onV1CasesList(ctx *gin.Context) {
	if !a.casesReady(ctx) {
		return
	}
	state := ctx.Query("state")
	if state != "" && state != store.CaseStateOpen && state != store.CaseStateClosed {
		a.writeError(ctx, http.StatusBadRequest, errors.New("state must be open or closed"))
		return
	}
	review := ctx.Query("review")
	switch review {
	case "", store.CaseReviewNeeded, store.CaseReviewConfirmed, store.CaseReviewDismissed, store.CaseReviewExpired:
	default:
		a.writeError(ctx, http.StatusBadRequest, errors.New("review must be needs_review, confirmed, dismissed or expired"))
		return
	}
	rc := ctx.Request.Context()
	cases, err := a.Store.Cases.ListFiltered(rc, store.CaseFilter{State: state, Review: review})
	if err != nil {
		a.writeError(ctx, http.StatusInternalServerError, err)
		return
	}
	items, err := a.Store.CaseItems.ListLight(rc, state)
	if err != nil {
		a.writeError(ctx, http.StatusInternalServerError, err)
		return
	}
	byCase := map[string][]*store.CaseItem{}
	for _, it := range items {
		byCase[it.CaseID] = append(byCase[it.CaseID], it)
	}
	// One lister for the whole list: each camera's directory is read
	// once however many cases use it.
	lister := newCaseSegmentLister(a.confPaths())
	out := defs.CaseList{Items: make([]defs.Case, 0, len(cases))}
	for _, c := range cases {
		w := caseToWire(c)
		w.CameraIDs, _, w.HeldBytes = a.caseFootage(c, byCase[c.ID], lister)
		w.ItemCount = len(byCase[c.ID])
		out.Items = append(out.Items, w)
	}
	ctx.JSON(http.StatusOK, out)
}

// caseCreateOpts is what only the recorder may say about a new case.
// The zero value is a case a person opened.
type caseCreateOpts struct {
	// Origin is who opened it; empty means a person.
	Origin defs.CaseOrigin
	// Review is where its review starts. An automatic case with none
	// given needs review.
	Review defs.CaseReview
	// Score (0 to 100) and Category are the triage result behind an
	// automatic case.
	Score    int
	Category string
}

// createCase opens a case as the given caller: the POST handler for a
// person, auto investigations for the recorder. With in.EventID the
// event becomes the first item and, unless a window is given, the
// window is set around it. It writes the audit entries (case.created
// and case.item_added for a person; ai.case.opened and ai.case.updated
// when the caller is the AI) and returns the case as GET shows it.
// Errors carry a message fit to show; caseErrorStatus gives the HTTP
// status.
func (a *API) createCase(ctx context.Context, in defs.CaseCreate, by caseCaller, opts caseCreateOpts) (*defs.CaseDetail, error) {
	if a.Store == nil {
		return nil, caseErrorf(http.StatusServiceUnavailable, "Investigations are not available: the recorder database is not open.")
	}
	title, err := cleanCaseTitle(in.Title)
	if err != nil {
		return nil, err
	}
	ws, we := timeOrZero(in.WindowStart), timeOrZero(in.WindowEnd)
	if err := checkCaseWindow(ws, we); err != nil {
		return nil, err
	}
	if opts.Origin == "" {
		opts.Origin = defs.CaseOriginUser
	}
	if opts.Origin == defs.CaseOriginAuto && opts.Review == "" {
		opts.Review = defs.CaseReviewNeeded
	}
	if opts.Score < 0 || opts.Score > 100 {
		return nil, caseErrorf(http.StatusBadRequest, "A score must be between 0 and 100.")
	}
	c := &store.Case{
		ID:           uuid.NewString(),
		Title:        title,
		State:        store.CaseStateOpen,
		WindowStart:  ws,
		WindowEnd:    we,
		OpenedByJSON: encodeCaseActor(by.Actor),
		Origin:       string(opts.Origin),
		Review:       string(opts.Review),
		Score:        opts.Score,
		Category:     opts.Category,
	}

	var first *store.CaseItem
	if in.EventID != "" {
		first, err = a.buildCaseItem(ctx, defs.CaseItemCreate{Kind: defs.CaseItemEvent, EventID: in.EventID}, by)
		if err != nil {
			return nil, err
		}
		if c.WindowStart.IsZero() && !first.From.IsZero() {
			c.WindowStart = first.From.Add(-caseEventWindowBefore)
			c.WindowEnd = first.From.Add(caseEventWindowAfter)
		}
		err = a.Store.Cases.InsertWithItem(ctx, c, first)
	} else {
		err = a.Store.Cases.Insert(ctx, c)
	}
	if err != nil {
		return nil, err
	}

	attrs := map[string]string{}
	if in.EventID != "" {
		attrs["event_id"] = in.EventID
	}
	if opts.Origin == defs.CaseOriginAuto {
		attrs["origin"] = string(opts.Origin)
		attrs["score"] = fmt.Sprint(opts.Score)
		if opts.Category != "" {
			attrs["category"] = opts.Category
		}
	}
	created, added := auditActionCaseCreated, auditActionCaseItemAdded
	if by.Actor.Kind == defs.CaseActorAI {
		created, added = auditActionAICaseOpened, auditActionAICaseUpdated
	}
	a.auditCase(by, created, c.ID, attrs)
	if first != nil {
		a.auditCase(by, added, c.ID, caseItemAuditAttrs(first))
	}
	// A new case holds nothing yet (an event item has no footage of
	// its own), but the first load of the index may still be pending.
	if !defaultCaseHolds().isLoaded() {
		a.refreshCaseHolds(ctx)
	}
	return a.loadCaseDetail(ctx, c.ID)
}

func (a *API) onV1CasesPost(ctx *gin.Context) {
	if !a.casesReady(ctx) {
		return
	}
	var in defs.CaseCreate
	if err := decodeCaseBody(ctx, &in); err != nil {
		a.writeCaseError(ctx, err)
		return
	}
	detail, err := a.createCase(ctx.Request.Context(), in, caseCallerFromRequest(ctx), caseCreateOpts{})
	if err != nil {
		a.writeCaseError(ctx, err)
		return
	}
	ctx.JSON(http.StatusCreated, detail)
}

func (a *API) onV1CaseGet(ctx *gin.Context) {
	if !a.casesReady(ctx) {
		return
	}
	detail, err := a.loadCaseDetail(ctx.Request.Context(), ctx.Param("id"))
	if err != nil {
		a.writeCaseError(ctx, err)
		return
	}
	ctx.JSON(http.StatusOK, detail)
}

func (a *API) onV1CasePatch(ctx *gin.Context) {
	if !a.casesReady(ctx) {
		return
	}
	var in defs.CaseUpdate
	if err := decodeCaseBody(ctx, &in); err != nil {
		a.writeCaseError(ctx, err)
		return
	}
	rc := ctx.Request.Context()
	id := ctx.Param("id")
	by := caseCallerFromRequest(ctx)

	var edit store.CaseEdit
	if in.Title != nil {
		title, err := cleanCaseTitle(*in.Title)
		if err != nil {
			a.writeCaseError(ctx, err)
			return
		}
		edit.Title = &title
	}
	if in.Summary != nil && runeLen(strings.TrimSpace(*in.Summary)) > caseMaxSummaryLen {
		a.writeCaseError(ctx, caseErrorf(http.StatusBadRequest, "A summary can be at most %d characters.", caseMaxSummaryLen))
		return
	}
	if in.State != nil {
		if *in.State != defs.CaseStateOpen && *in.State != defs.CaseStateClosed {
			a.writeCaseError(ctx, caseErrorf(http.StatusBadRequest, "state must be open or closed."))
			return
		}
		state := string(*in.State)
		edit.State = &state
	}

	// The client sends back the whole case it loaded, which may be old
	// by now. The store works the change out against the case as it is
	// stored and writes only what differs, so a rename does not undo a
	// window an item has widened since, or a close someone else made.
	before, after, err := a.Store.Cases.Edit(rc, id, func(cur *store.Case) (store.CaseEdit, error) {
		ws, we := cur.WindowStart, cur.WindowEnd
		if in.WindowStart != nil {
			ws = in.WindowStart.UTC()
			edit.WindowStart = &ws
		}
		if in.WindowEnd != nil {
			we = in.WindowEnd.UTC()
			edit.WindowEnd = &we
		}
		// Only a window that is being changed is checked: one sent
		// back as it is stored is not this request's to refuse.
		if !ws.Equal(cur.WindowStart) || !we.Equal(cur.WindowEnd) {
			if err := checkCaseWindow(ws, we); err != nil {
				return store.CaseEdit{}, err
			}
		}
		// Opening or closing a case by hand is also a verdict on an
		// automatic one. Closing one that waits for review dismisses
		// it, so nothing closed is left waiting. Reopening one that
		// was dismissed, or that expired unreviewed, means a person
		// wants it kept: it is confirmed.
		if edit.State != nil && *edit.State != cur.State {
			verdict := ""
			switch {
			case *edit.State == store.CaseStateClosed && cur.Review == store.CaseReviewNeeded:
				verdict = store.CaseReviewDismissed
			case *edit.State == store.CaseStateOpen &&
				(cur.Review == store.CaseReviewDismissed || cur.Review == store.CaseReviewExpired):
				verdict = store.CaseReviewConfirmed
			}
			if verdict != "" {
				edit.Review, edit.ReviewedByJSON = &verdict, encodeCaseActor(by.Actor)
			}
		}
		return edit, nil
	})
	if err != nil {
		a.writeCaseError(ctx, err)
		return
	}
	if before.State != after.State {
		// Nothing to do, and nothing to audit, when it was already there.
		stateAction := auditActionCaseReopened
		var attrs map[string]string
		switch {
		case after.State == store.CaseStateClosed && before.Review != after.Review:
			stateAction = auditActionCaseDismissed
		case after.State == store.CaseStateClosed:
			stateAction = auditActionCaseClosed
		case before.Review != after.Review:
			attrs = map[string]string{"review": after.Review}
		}
		// Closing lets retention have the footage again; reopening
		// takes back whatever is still there. This follows what was
		// stored, so the holds cannot fall out of step with it.
		a.refreshCaseHolds(rc)
		a.auditCase(by, stateAction, id, attrs)
	}
	if in.Summary != nil {
		if err := a.setCaseSummary(rc, id, *in.Summary, by); err != nil {
			a.writeCaseError(ctx, err)
			return
		}
	}
	detail, err := a.loadCaseDetail(rc, id)
	if err != nil {
		a.writeCaseError(ctx, err)
		return
	}
	ctx.JSON(http.StatusOK, detail)
}

func (a *API) onV1CaseDelete(ctx *gin.Context) {
	if !a.casesReady(ctx) {
		return
	}
	rc := ctx.Request.Context()
	id := ctx.Param("id")
	c, err := a.Store.Cases.Get(rc, id)
	if err != nil {
		a.writeCaseError(ctx, err)
		return
	}
	// The ZIPs go before the rows that say where they are; the other
	// way round a failure would leave files nothing points at.
	exports, err := a.Store.CaseExports.ListByCase(rc, id)
	if err != nil {
		a.writeError(ctx, http.StatusInternalServerError, err)
		return
	}
	for _, e := range exports {
		if err := removeCaseExportFile(e.FilePath); err != nil {
			a.writeError(ctx, http.StatusInternalServerError,
				fmt.Errorf("the investigation was not deleted because one of its downloads could not be removed from disk: %w", err))
			return
		}
	}
	n := 0
	if err := a.Store.DB.QueryRowContext(rc, `SELECT COUNT(*) FROM case_items WHERE case_id = ?`, id).Scan(&n); err != nil {
		a.writeError(ctx, http.StatusInternalServerError, err)
		return
	}
	if err := a.Store.Cases.Delete(rc, id); err != nil {
		a.writeCaseError(ctx, err)
		return
	}
	a.refreshCaseHolds(rc)
	a.auditCase(caseCallerFromRequest(ctx), auditActionCaseDeleted, id, map[string]string{
		"state": c.State, "item_count": fmt.Sprint(n), "export_count": fmt.Sprint(len(exports)),
	})
	ctx.Status(http.StatusNoContent)
}

// removeCaseExportFile removes an export's ZIP and the partial file a
// build may have left. A file already gone is not an error.
func removeCaseExportFile(path string) error {
	if path == "" {
		return nil
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := os.Remove(path + ".partial"); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (a *API) onV1CaseItemsPost(ctx *gin.Context) {
	if !a.casesReady(ctx) {
		return
	}
	var in defs.CaseItemCreate
	if err := decodeCaseBody(ctx, &in); err != nil {
		a.writeCaseError(ctx, err)
		return
	}
	item, err := a.addCaseItem(ctx.Request.Context(), ctx.Param("id"), in, caseCallerFromRequest(ctx))
	if err != nil {
		a.writeCaseError(ctx, err)
		return
	}
	ctx.JSON(http.StatusCreated, item)
}

func (a *API) onV1CaseItemPatch(ctx *gin.Context) {
	if !a.casesReady(ctx) {
		return
	}
	var in defs.CaseItemUpdate
	if err := decodeCaseBody(ctx, &in); err != nil {
		a.writeCaseError(ctx, err)
		return
	}
	rc := ctx.Request.Context()
	caseID, itemID := ctx.Param("id"), ctx.Param("item")
	c, err := a.Store.Cases.Get(rc, caseID)
	if err != nil {
		a.writeCaseError(ctx, err)
		return
	}
	it, err := a.Store.CaseItems.Get(rc, caseID, itemID)
	if err != nil {
		a.writeCaseError(ctx, err)
		return
	}
	// What a closed case says stays as it was closed; reopening it
	// first is the step that is audited. The store checks this again
	// in the transaction that writes.
	if c.State != store.CaseStateOpen {
		a.writeCaseError(ctx, store.ErrCaseClosed)
		return
	}
	var newCaption, newBody *string
	var changed []string
	if in.Caption != nil {
		caption := strings.TrimSpace(*in.Caption)
		if runeLen(caption) > caseMaxCaptionLen {
			a.writeCaseError(ctx, caseErrorf(http.StatusBadRequest, "A caption can be at most %d characters.", caseMaxCaptionLen))
			return
		}
		if caption != it.Caption {
			changed = append(changed, "caption")
		}
		it.Caption, newCaption = caption, &caption
	}
	if in.Text != nil {
		if defs.CaseItemKind(it.Kind) != defs.CaseItemNote {
			a.writeCaseError(ctx, caseErrorf(http.StatusBadRequest, "Only a note has text to change. Use the caption for other items."))
			return
		}
		text := strings.TrimSpace(*in.Text)
		if text == "" {
			a.writeCaseError(ctx, caseErrorf(http.StatusBadRequest, "A note needs some text. Remove the note instead of emptying it."))
			return
		}
		if runeLen(text) > caseMaxNoteLen {
			a.writeCaseError(ctx, caseErrorf(http.StatusBadRequest, "A note can be at most %d characters.", caseMaxNoteLen))
			return
		}
		b, _ := json.Marshal(caseItemBody{Text: text})
		body := string(b)
		if body != it.BodyJSON {
			changed = append(changed, "text")
		}
		it.BodyJSON, newBody = body, &body
	}
	if err := a.Store.CaseItems.UpdateText(rc, caseID, itemID, newCaption, newBody); err != nil {
		a.writeCaseError(ctx, err)
		return
	}
	if len(changed) > 0 {
		// The item still reads as added by whoever added it, so the
		// audit log is where it shows that someone changed its words.
		a.auditCase(caseCallerFromRequest(ctx), auditActionCaseItemEdited, caseID, map[string]string{
			"item_id": it.ID, "item_kind": it.Kind, "field": strings.Join(changed, ","),
		})
	}
	ctx.JSON(http.StatusOK, a.itemWithFootage(c, it))
}

func (a *API) onV1CaseItemDelete(ctx *gin.Context) {
	if !a.casesReady(ctx) {
		return
	}
	rc := ctx.Request.Context()
	caseID, itemID := ctx.Param("id"), ctx.Param("item")
	if _, err := a.Store.Cases.Get(rc, caseID); err != nil {
		a.writeCaseError(ctx, err)
		return
	}
	it, err := a.Store.CaseItems.Get(rc, caseID, itemID)
	if err != nil {
		a.writeCaseError(ctx, err)
		return
	}
	if err := a.Store.CaseItems.Delete(rc, caseID, itemID); err != nil {
		a.writeCaseError(ctx, err)
		return
	}
	if caseItemHoldsFootage(it.Kind) {
		a.refreshCaseHolds(rc)
	}
	a.auditCase(caseCallerFromRequest(ctx), auditActionCaseItemRemoved, caseID, caseItemAuditAttrs(it))
	ctx.Status(http.StatusNoContent)
}

func (a *API) onV1CaseItemsOrder(ctx *gin.Context) {
	if !a.casesReady(ctx) {
		return
	}
	var in defs.CaseItemOrder
	if err := decodeCaseBody(ctx, &in); err != nil {
		a.writeCaseError(ctx, err)
		return
	}
	rc := ctx.Request.Context()
	id := ctx.Param("id")
	if err := a.Store.CaseItems.Reorder(rc, id, in.IDs); err != nil {
		a.writeCaseError(ctx, err)
		return
	}
	detail, err := a.loadCaseDetail(rc, id)
	if err != nil {
		a.writeCaseError(ctx, err)
		return
	}
	ctx.JSON(http.StatusOK, detail)
}

// ------------------------------------------------- auto investigations

// reviewCase records a person's verdict on a case auto investigations
// opened. decision is "confirm" (it stays open, an ordinary case from
// now on) or "dismiss" (it is closed and its footage released). Only
// an automatic case still waiting for review can be reviewed; anything
// else is a 409 saying why.
func (a *API) reviewCase(ctx context.Context, caseID, decision string, by caseCaller) (*defs.CaseDetail, error) {
	if a.Store == nil {
		return nil, caseErrorf(http.StatusServiceUnavailable, "Investigations are not available: the recorder database is not open.")
	}
	var edit store.CaseEdit
	review, action := store.CaseReviewConfirmed, auditActionCaseConfirmed
	switch decision {
	case "confirm":
	case "dismiss":
		review, action = store.CaseReviewDismissed, auditActionCaseDismissed
		closed := store.CaseStateClosed
		edit.State = &closed
	default:
		return nil, caseErrorf(http.StatusBadRequest, "decision must be confirm or dismiss.")
	}
	edit.Review, edit.ReviewedByJSON = &review, encodeCaseActor(by.Actor)

	// Checked inside the write, so of two people reviewing at once
	// one is told it has been done.
	before, after, err := a.Store.Cases.Edit(ctx, caseID, func(cur *store.Case) (store.CaseEdit, error) {
		switch {
		case cur.Origin != store.CaseOriginAuto:
			return store.CaseEdit{}, caseErrorf(http.StatusConflict,
				"Only an investigation opened by auto investigations is reviewed. Close this one instead if it is finished.")
		case cur.Review == store.CaseReviewExpired:
			return store.CaseEdit{}, caseErrorf(http.StatusConflict,
				"This investigation was closed because nobody reviewed it in time. Reopen it to keep it.")
		case cur.Review != store.CaseReviewNeeded:
			return store.CaseEdit{}, caseErrorf(http.StatusConflict, "This investigation has already been reviewed.")
		}
		return edit, nil
	})
	if err != nil {
		return nil, err
	}
	if before.State != after.State {
		a.refreshCaseHolds(ctx)
	}
	a.auditCase(by, action, caseID, map[string]string{"score": fmt.Sprint(after.Score), "category": after.Category})
	return a.loadCaseDetail(ctx, caseID)
}

func (a *API) onV1CaseReview(ctx *gin.Context) {
	if !a.casesReady(ctx) {
		return
	}
	var in defs.CaseReviewDecision
	if err := decodeCaseBody(ctx, &in); err != nil {
		a.writeCaseError(ctx, err)
		return
	}
	detail, err := a.reviewCase(ctx.Request.Context(), ctx.Param("id"), in.Decision, caseCallerFromRequest(ctx))
	if err != nil {
		a.writeCaseError(ctx, err)
		return
	}
	ctx.JSON(http.StatusOK, detail)
}

// closeExpiredReviews closes every automatic case that still waits
// for review and was opened before olderThan, with review "expired",
// and returns how many it closed. Closing releases the footage they
// held: an automatic case nobody looks at must not keep footage for
// ever. The recorder calls it every hour, also while auto
// investigations is switched off (RunAutoUpkeep). When one case cannot
// be closed the rest still are; the first error is returned with the
// count.
func (a *API) closeExpiredReviews(ctx context.Context, olderThan time.Time) (n int, err error) {
	if a.Store == nil {
		return 0, nil
	}
	overdue, err := a.Store.Cases.ListReviewOverdue(ctx, olderThan)
	if err != nil {
		return 0, err
	}
	// errReviewed stops the write for a case someone reviewed between
	// the list and now.
	errReviewed := errors.New("reviewed meanwhile")
	expired, closed := store.CaseReviewExpired, store.CaseStateClosed
	var firstErr error
	for _, c := range overdue {
		_, _, err := a.Store.Cases.Edit(ctx, c.ID, func(cur *store.Case) (store.CaseEdit, error) {
			if cur.Review != store.CaseReviewNeeded || cur.State != store.CaseStateOpen {
				return store.CaseEdit{}, errReviewed
			}
			return store.CaseEdit{Review: &expired, State: &closed}, nil
		})
		switch {
		case errors.Is(err, errReviewed), errors.Is(err, store.ErrCaseNotFound):
			continue
		case err != nil:
			if firstErr == nil {
				firstErr = fmt.Errorf("close investigation %s: %w", c.ID, err)
			}
			continue
		}
		n++
		a.emitAudit(defs.AuditLogEntryInput{
			ActorKind:    defs.AuditActorKindSystem,
			ActorID:      "auto_investigations",
			Action:       auditActionCaseClosed,
			Outcome:      defs.AuditOutcomeSuccess,
			ResourceKind: auditResourceCase,
			ResourceID:   c.ID,
			Attributes:   map[string]string{"reason": "review_expired"},
		})
	}
	if n > 0 {
		a.refreshCaseHolds(ctx)
	}
	return n, firstErr
}

// findAutoCaseToExtend returns the automatic case a new incident
// belongs with, or nil when it should open its own: a case that still
// needs review, whose time window overlaps from..to, with an item
// from one of the cameras. The caller pads from..to by the incident
// window. Adding to it keeps one thing that happened in one case.
func (a *API) findAutoCaseToExtend(ctx context.Context, from, to time.Time, cameraIDs []string) (*store.Case, error) {
	if a.Store == nil {
		return nil, nil
	}
	return a.Store.Cases.FindAutoNeedingReview(ctx, from, to, cameraIDs)
}

// findAutoCaseWithAuditIncident is findAutoCaseToExtend for an audit
// anomaly, which has no camera: the case that still needs review and
// took an audit incident at or after since, or nil.
func (a *API) findAutoCaseWithAuditIncident(ctx context.Context, since time.Time) (*store.Case, error) {
	if a.Store == nil {
		return nil, nil
	}
	return a.Store.Cases.FindAutoNeedingReviewByIncidentKind(ctx, store.AIIncidentKindAudit, since)
}

// raiseCaseScore records a later incident's triage result on the case
// it was added to. The case keeps its highest score and the category
// that came with it; raised says whether this one was higher.
func (a *API) raiseCaseScore(ctx context.Context, caseID string, score int, category string) (raised bool, err error) {
	if a.Store == nil {
		return false, caseErrorf(http.StatusServiceUnavailable, "Investigations are not available: the recorder database is not open.")
	}
	return a.Store.Cases.RaiseScore(ctx, caseID, score, category)
}
