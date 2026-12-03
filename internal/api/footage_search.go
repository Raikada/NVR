// Package api: searching the notes the recorder keeps about recorded
// footage.
//
// Every recorded segment has a small record of what was in it (how
// much movement, which objects and events, a few moments worth
// opening, a written description when the assistant has made one).
// GET /v1/footage/search reads those records. It never reads a video
// file, and the file's path never leaves the recorder: a result names
// its segment by the RecordingSegment id.
package api //nolint:revive

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/rbac"
	"github.com/bluenviron/mediamtx/internal/store"
)

const (
	// footageWatchedPercent is how much of a segment local detection
	// must have watched before its movement number means anything.
	footageWatchedPercent = 90
	// footageSearchDefaultLimit is the page size when none is asked for.
	footageSearchDefaultLimit = 30
	footageSearchMaxLimit     = 100
	// The most different kinds and cameras one search may name. A
	// search page offers a handful of kinds, and no site has this
	// many cameras.
	footageSearchMaxKinds   = 20
	footageSearchMaxCameras = 200
)

// footageKindPattern is what a kind to search for may look like: an
// object kind, "motion" or an event type id.
var footageKindPattern = regexp.MustCompile(`^[a-z0-9_.-]{1,40}$`)

func (a *API) registerV1Footage(r gin.IRouter) {
	// A description says what footage shows, so searching needs the
	// permission that watching it does.
	r.GET("/footage/search", rbac.RequirePerm(rbac.PermRecordingPlayback, a.auditEmitter()), a.onV1FootageSearch)
}

// onV1FootageSearch is not written to the audit log, as an event
// search is not: it reads notes, not pictures.
func (a *API) onV1FootageSearch(ctx *gin.Context) {
	if a.Store == nil || a.Store.Footage == nil {
		a.writeError(ctx, http.StatusServiceUnavailable, errors.New("store not wired"))
		return
	}
	q := store.FootageQuery{Words: ctx.Query("q"), Cursor: ctx.Query("cursor")}
	// A value given twice counts once.
	seenCamera := map[string]bool{}
	for _, id := range ctx.QueryArray("camera_id") {
		if id == "" || seenCamera[id] {
			continue
		}
		seenCamera[id] = true
		if len(q.CameraIDs) == footageSearchMaxCameras {
			a.writeError(ctx, http.StatusBadRequest,
				fmt.Errorf("camera_id may name at most %d cameras", footageSearchMaxCameras))
			return
		}
		q.CameraIDs = append(q.CameraIDs, id)
	}
	if v := ctx.Query("from"); v != "" {
		t, err := parseAtTimestamp(v)
		if err != nil {
			a.writeError(ctx, http.StatusBadRequest, errors.New("from must be an RFC3339 time"))
			return
		}
		q.From = t
	}
	if v := ctx.Query("to"); v != "" {
		t, err := parseAtTimestamp(v)
		if err != nil {
			a.writeError(ctx, http.StatusBadRequest, errors.New("to must be an RFC3339 time"))
			return
		}
		q.To = t
	}
	if !q.From.IsZero() && !q.To.IsZero() && !q.To.After(q.From) {
		a.writeError(ctx, http.StatusBadRequest, errors.New("to must be after from"))
		return
	}
	seenKind := map[string]bool{}
	for _, k := range ctx.QueryArray("kind") {
		if !footageKindPattern.MatchString(k) {
			a.writeError(ctx, http.StatusBadRequest,
				errors.New("kind must be person, vehicle, animal, object, motion or an event type id"))
			return
		}
		if seenKind[k] {
			continue
		}
		seenKind[k] = true
		if len(q.Kinds) == footageSearchMaxKinds {
			a.writeError(ctx, http.StatusBadRequest,
				fmt.Errorf("kind may be given at most %d times", footageSearchMaxKinds))
			return
		}
		q.Kinds = append(q.Kinds, k)
	}
	var err error
	if q.MinMotion, err = parseIntQuery(ctx, "min_motion", 0, 0, 100); err != nil {
		a.writeError(ctx, http.StatusBadRequest, err)
		return
	}
	if q.Limit, err = parseIntQuery(ctx, "limit", footageSearchDefaultLimit, 1, footageSearchMaxLimit); err != nil {
		a.writeError(ctx, http.StatusBadRequest, err)
		return
	}

	segs, next, err := a.Store.Footage.Search(ctx.Request.Context(), q)
	switch {
	case errors.Is(err, store.ErrFootageBadCursor):
		a.writeError(ctx, http.StatusBadRequest, errors.New("cursor is not one a footage search returned"))
		return
	case err != nil:
		a.writeError(ctx, http.StatusInternalServerError, fmt.Errorf("searching footage: %w", err))
		return
	}
	out := defs.FootageSearchResult{Items: make([]defs.FootageMatch, 0, len(segs)), NextCursor: next}
	for _, s := range segs {
		out.Items = append(out.Items, footageMatchOf(s, q.Kinds))
	}
	ctx.Header("Cache-Control", "no-store")
	ctx.JSON(http.StatusOK, out)
}

// footageMatchOf turns a record into a search result. kinds are the
// kinds the search asked for; they decide where the player opens.
func footageMatchOf(s *store.FootageSegment, kinds []string) defs.FootageMatch {
	m := defs.FootageMatch{
		SegmentID:        recordingSegmentIDFor(s.CameraID, s.Path),
		CameraID:         s.CameraID,
		From:             s.StartedAt,
		To:               s.EndedAt,
		InProgress:       !s.Final,
		OpenAt:           footageOpenAt(s, kinds),
		Watched:          s.WatchedPct >= footageWatchedPercent,
		MotionPercent:    s.MotionPct,
		Objects:          footageCountsOf(s.Objects),
		Events:           footageCountsOf(s.Events),
		Moments:          make([]defs.FootageMoment, 0, len(s.Moments)),
		Description:      s.Description,
		DescriptionState: footageDescriptionState(s.DescState),
	}
	for _, mo := range s.Moments {
		m.Moments = append(m.Moments, defs.FootageMoment{At: mo.At, What: mo.What})
	}
	return m
}

func footageCountsOf(in []store.FootageCount) []defs.FootageCount {
	out := make([]defs.FootageCount, 0, len(in))
	for _, c := range in {
		out = append(out, defs.FootageCount{Label: c.Label, Kind: c.Kind, Count: c.Count})
	}
	return out
}

// footageOpenAt is where to open the player on a record: the first
// moment that is one of the kinds searched for, else the first moment,
// else the start.
func footageOpenAt(s *store.FootageSegment, kinds []string) time.Time {
	for _, mo := range s.Moments {
		for _, k := range kinds {
			if mo.What == k {
				return mo.At
			}
		}
	}
	if len(s.Moments) > 0 {
		return s.Moments[0].At
	}
	return s.StartedAt
}

// footageDescriptionState is the wire word for a record's description
// state. A record that was skipped, or never wanted one, has none
// coming.
func footageDescriptionState(state string) string {
	switch state {
	case store.FootageDescWanted:
		return "waiting"
	case store.FootageDescDone:
		return "done"
	case store.FootageDescFailed:
		return "failed"
	}
	return "none"
}
