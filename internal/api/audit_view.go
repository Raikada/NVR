// Package api: auditing who looked at footage.
//
// Three actions: live.viewed (someone opened a camera's live view),
// recording.viewed (someone played back footage) and frames.accessed
// (still frames or snapshots were decoded or served). People and AI
// operators are logged the same way.
//
// Watching is not one request. A live view is a playlist and a new
// media part every second; playback fetches a window of footage every
// few seconds; a camera list polls thumbnails. Logging each request
// would bury everything else in the log, so viewTracker folds them
// into sessions: one entry the moment a session starts, one at most
// every viewRepeatEvery while it continues, and one when it ends if
// there is anything not yet said. Each entry carries the footage
// range and the number of requests it covers.
package api //nolint:revive

import (
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/bluenviron/mediamtx/internal/defs"
)

const (
	auditActionLiveViewed      = "live.viewed"
	auditActionRecordingViewed = "recording.viewed"
	auditActionFramesAccessed  = "frames.accessed"

	// viewIdleAfter ends a session: the next request after this long
	// is a new viewing.
	viewIdleAfter = 2 * time.Minute
	// viewRepeatEvery is how often a continuing session is logged again.
	viewRepeatEvery = 10 * time.Minute
)

// viewObservation is one request that showed footage to someone.
type viewObservation struct {
	Action    string
	ActorKind defs.AuditActorKind
	ActorID   string
	SourceIP  string
	// Camera is the camera's id or stream path; empty when the request
	// does not name one (an event snapshot).
	Camera string
	// Source says which surface served it (hls, playback, snapshot,
	// event_snapshot, frames_api, ai_tool).
	Source string
	// From/To are the footage range shown; zero for live.
	From, To time.Time
	// Frames is the number of still frames served, for frames.accessed.
	Frames int
	// CorrelationID ties an AI operator's access to its session.
	CorrelationID string
	// OnBehalfOf is the user an AI operator acted for.
	OnBehalfOf string
}

type viewKey struct {
	action, actorKind, actorID, ip, camera, source, correlation string
}

type viewSession struct {
	obs      viewObservation
	last     time.Time
	lastEmit time.Time
	// What has been seen since the last entry.
	pending  bool
	from, to time.Time
	frames   int
	requests int
}

// viewTracker folds viewing requests into audit entries.
type viewTracker struct {
	mu       sync.Mutex
	sessions map[viewKey]*viewSession
	timer    *time.Timer
	emit     func(defs.AuditLogEntryInput)
	now      func() time.Time
}

func newViewTracker(emit func(defs.AuditLogEntryInput)) *viewTracker {
	return &viewTracker{sessions: map[viewKey]*viewSession{}, emit: emit, now: time.Now}
}

var (
	viewTrackerOnce      sync.Once
	viewTrackerSingleton *viewTracker
)

// defaultViewTracker is the process-wide tracker writing to the
// recorder's audit chain.
func defaultViewTracker() *viewTracker {
	viewTrackerOnce.Do(func() {
		viewTrackerSingleton = newViewTracker(func(in defs.AuditLogEntryInput) {
			_, _ = defaultAuditChain().Append(in, "", "")
		})
	})
	return viewTrackerSingleton
}

// Observe records one viewing request.
func (t *viewTracker) Observe(o viewObservation) {
	now := t.now()
	key := viewKey{o.Action, string(o.ActorKind), o.ActorID, o.SourceIP, o.Camera, o.Source, o.CorrelationID}

	t.mu.Lock()
	var out []defs.AuditLogEntryInput
	s := t.sessions[key]
	if s != nil && now.Sub(s.last) > viewIdleAfter {
		if s.pending {
			out = append(out, s.entry())
		}
		s = nil
	}
	if s == nil {
		s = &viewSession{obs: o, last: now, lastEmit: now}
		t.sessions[key] = s
		s.add(o)
		out = append(out, s.entry())
		s.reset()
	} else {
		s.last = now
		s.add(o)
		if now.Sub(s.lastEmit) >= viewRepeatEvery {
			out = append(out, s.entry())
			s.reset()
			s.lastEmit = now
		}
	}
	if t.timer == nil {
		t.timer = time.AfterFunc(viewIdleAfter/4, t.sweep)
	}
	t.mu.Unlock()

	for _, e := range out {
		t.emit(e)
	}
}

// sweep ends the sessions that went quiet, logging what they had not
// yet said. It reschedules itself while any session is open.
func (t *viewTracker) sweep() {
	now := t.now()
	t.mu.Lock()
	var out []defs.AuditLogEntryInput
	for k, s := range t.sessions {
		if now.Sub(s.last) > viewIdleAfter {
			if s.pending {
				out = append(out, s.entry())
			}
			delete(t.sessions, k)
		}
	}
	if len(t.sessions) > 0 {
		t.timer = time.AfterFunc(viewIdleAfter/4, t.sweep)
	} else {
		t.timer = nil
	}
	t.mu.Unlock()
	for _, e := range out {
		t.emit(e)
	}
}

// Flush logs everything pending now. Called at shutdown and by tests.
func (t *viewTracker) Flush() {
	t.mu.Lock()
	var out []defs.AuditLogEntryInput
	for k, s := range t.sessions {
		if s.pending {
			out = append(out, s.entry())
		}
		delete(t.sessions, k)
	}
	if t.timer != nil {
		t.timer.Stop()
		t.timer = nil
	}
	t.mu.Unlock()
	for _, e := range out {
		t.emit(e)
	}
}

func (s *viewSession) add(o viewObservation) {
	s.pending = true
	s.requests++
	s.frames += o.Frames
	if !o.From.IsZero() && (s.from.IsZero() || o.From.Before(s.from)) {
		s.from = o.From
	}
	if !o.To.IsZero() && o.To.After(s.to) {
		s.to = o.To
	}
}

func (s *viewSession) reset() {
	s.pending = false
	s.from, s.to = time.Time{}, time.Time{}
	s.frames, s.requests = 0, 0
}

func (s *viewSession) entry() defs.AuditLogEntryInput {
	attrs := map[string]string{"requests": strconv.Itoa(s.requests)}
	if s.obs.Source != "" {
		attrs["source"] = s.obs.Source
	}
	if s.obs.Camera != "" {
		attrs["camera"] = s.obs.Camera
	}
	if !s.from.IsZero() {
		attrs["from"] = s.from.UTC().Format(time.RFC3339)
	}
	if !s.to.IsZero() {
		attrs["to"] = s.to.UTC().Format(time.RFC3339)
	}
	if s.obs.Action == auditActionFramesAccessed {
		attrs["count"] = strconv.Itoa(s.frames)
	}
	if s.obs.OnBehalfOf != "" {
		attrs["on_behalf_of"] = s.obs.OnBehalfOf
	}
	kind := "camera"
	if s.obs.Camera == "" {
		kind = "footage"
	}
	return defs.AuditLogEntryInput{
		ActorKind:     s.obs.ActorKind,
		ActorID:       s.obs.ActorID,
		Action:        s.obs.Action,
		Outcome:       defs.AuditOutcomeSuccess,
		ResourceKind:  kind,
		ResourceID:    s.obs.Camera,
		SourceIP:      s.obs.SourceIP,
		CorrelationID: s.obs.CorrelationID,
		Attributes:    attrs,
	}
}

// auditView records a viewing by the request's principal.
func (a *API) auditView(ctx *gin.Context, action, source, camera string, from, to time.Time, frames int) {
	p := principalFromContext(ctx)
	defaultViewTracker().Observe(viewObservation{
		Action:    action,
		ActorKind: p.PrincipalKind,
		ActorID:   p.Sub,
		SourceIP:  clientIP(ctx),
		Camera:    camera,
		Source:    source,
		From:      from,
		To:        to,
		Frames:    frames,
	})
}

// middlewareAuditMediaProxy audits what goes through the same-origin
// media proxy: /hls/<path>/... is a live view of <path>, and
// /playback/get?path=&start=&duration= is playback of that range.
// It runs after the proxy, and only requests that were served count.
func (a *API) middlewareAuditMediaProxy(ctx *gin.Context) {
	ctx.Next()
	if ctx.Request.Method != http.MethodGet || ctx.Writer.Status() >= http.StatusBadRequest {
		return
	}
	path := ctx.Request.URL.Path
	switch {
	case strings.HasPrefix(path, "/hls/"):
		// "/hls/<stream path>/<file>": the stream path may itself
		// contain slashes; the last element is the playlist or part.
		rest := strings.TrimPrefix(path, "/hls/")
		i := strings.LastIndex(rest, "/")
		if i <= 0 {
			return
		}
		a.auditView(ctx, auditActionLiveViewed, "hls", rest[:i], time.Time{}, time.Time{}, 0)

	case path == "/playback/get":
		q := ctx.Request.URL.Query()
		camera := q.Get("path")
		if camera == "" {
			return
		}
		from, err := time.Parse(time.RFC3339, q.Get("start"))
		if err != nil {
			a.auditView(ctx, auditActionRecordingViewed, "playback", camera, time.Time{}, time.Time{}, 0)
			return
		}
		to := from
		if d, ok := parsePlaybackDuration(q.Get("duration")); ok {
			to = from.Add(d)
		}
		a.auditView(ctx, auditActionRecordingViewed, "playback", camera, from, to, 0)
	}
}

// parsePlaybackDuration reads the playback server's duration
// parameter: seconds as a number, or a Go duration string.
func parsePlaybackDuration(v string) (time.Duration, bool) {
	if v == "" {
		return 0, false
	}
	if secs, err := strconv.ParseFloat(v, 64); err == nil && secs >= 0 {
		return time.Duration(secs * float64(time.Second)), true
	}
	if d, err := time.ParseDuration(v); err == nil && d >= 0 {
		return d, true
	}
	return 0, false
}

// auditFramesServed is route middleware for endpoints that return one
// still image: after the handler has served it, the access is logged
// as frames.accessed. The camera comes from the :id route parameter
// when there is one.
func (a *API) auditFramesServed(source string) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		ctx.Next()
		if ctx.Writer.Status() >= http.StatusBadRequest {
			return
		}
		a.auditView(ctx, auditActionFramesAccessed, source, ctx.Param("id"), time.Time{}, time.Time{}, 1)
	}
}

// FlushViewAudit writes the viewing sessions still open to the audit
// log. Core calls it at shutdown, before the log is closed.
func FlushViewAudit() {
	defaultViewTracker().Flush()
}
