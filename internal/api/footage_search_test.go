package api //nolint:revive

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/rbac"
	"github.com/bluenviron/mediamtx/internal/store"
)

// footageSeed writes one record and returns it as stored. A record
// that is given a description is first marked as waiting for one.
func footageSeed(t *testing.T, st *store.Store, seg store.FootageSegment, description string) *store.FootageSegment {
	t.Helper()
	ctx := context.Background()
	want := description != "" || seg.DescState == store.FootageDescWanted
	require.NoError(t, st.Footage.Upsert(ctx, &seg, want))
	got, err := st.Footage.GetByPath(ctx, seg.Path)
	require.NoError(t, err)
	if description != "" {
		require.NoError(t, st.Footage.SetDescription(ctx, got.ID, description, "claude-opus-5-5", time.Now()))
		got, err = st.Footage.GetByPath(ctx, seg.Path)
		require.NoError(t, err)
	}
	return got
}

// footageSearchEnv serves GET /v1/footage/search as one role, or as
// nobody.
type footageSearchEnv struct {
	*aiTestEnv
	web       *httptest.Server
	anonymous bool
}

func newFootageSearchEnv(t *testing.T) *footageSearchEnv {
	t.Helper()
	env := &footageSearchEnv{aiTestEnv: newAITestEnv(t)}
	r := gin.New()
	r.Use(func(c *gin.Context) {
		if env.anonymous {
			return
		}
		c.Set(rbac.ClaimsContextKey, rbac.Claims{UserID: "user-1", Username: "ethan", Role: env.role})
		setPrincipalOnContext(c, &Principal{Sub: "user-1", PrincipalKind: defs.AuditActorKindLocalUser})
	})
	env.api.registerV1Footage(r.Group("/v1"))
	env.web = httptest.NewServer(r)
	t.Cleanup(env.web.Close)
	return env
}

func (e *footageSearchEnv) get(t *testing.T, query url.Values) (*http.Response, string) {
	t.Helper()
	res, err := http.Get(e.web.URL + "/v1/footage/search?" + query.Encode())
	require.NoError(t, err)
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	return res, string(body)
}

func (e *footageSearchEnv) search(t *testing.T, query url.Values) defs.FootageSearchResult {
	t.Helper()
	res, body := e.get(t, query)
	require.Equal(t, http.StatusOK, res.StatusCode, body)
	var out defs.FootageSearchResult
	require.NoError(t, json.Unmarshal([]byte(body), &out))
	return out
}

func footageFroms(items []defs.FootageMatch) []string {
	out := make([]string, 0, len(items))
	for _, m := range items {
		out = append(out, m.From.UTC().Format("15:04"))
	}
	return out
}

func TestFootageSearchEndpoint(t *testing.T) {
	env := newFootageSearchEnv(t)
	st := env.api.Store
	day := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	at := func(h, m, s int) time.Time {
		return day.Add(time.Duration(h)*time.Hour + time.Duration(m)*time.Minute + time.Duration(s)*time.Second)
	}
	const front, yard = "cam-front", "cam-yard"

	// 10:00 front: a person and a doorbell press, described.
	door := footageSeed(t, st, store.FootageSegment{
		CameraID: front, Path: "/recordings/front/2026-12-01_10-00-00-000000.mp4",
		StartedAt: at(10, 0, 0), EndedAt: at(11, 0, 0), Final: true, WatchedPct: 100, MotionPct: 12, ActiveMinutes: 7,
		Objects: []store.FootageCount{{Label: "person", Kind: "person", Count: 2}},
		Events:  []store.FootageCount{{Label: "doorbell", Count: 1}, {Label: "person", Count: 3}},
		Kinds:   []string{"doorbell", "person"},
		Moments: []store.FootageMoment{{At: at(10, 12, 5), What: "person"}, {At: at(10, 12, 40), What: "doorbell"}},
		Class:   store.FootageInteresting,
	}, "A man in a red jacket walks to the door carrying a parcel at 10:12.")
	// 11:00 front: a truck, waiting for its description.
	footageSeed(t, st, store.FootageSegment{
		CameraID: front, Path: "/recordings/front/2026-12-01_11-00-00-000000.mp4",
		StartedAt: at(11, 0, 0), EndedAt: at(12, 0, 0), Final: true, WatchedPct: 95, MotionPct: 40, ActiveMinutes: 24,
		Objects:   []store.FootageCount{{Label: "truck", Kind: "vehicle", Count: 1}},
		Kinds:     []string{"vehicle"},
		Moments:   []store.FootageMoment{{At: at(11, 30, 0), What: "vehicle"}},
		Class:     store.FootageInteresting,
		DescState: store.FootageDescWanted,
	}, "")
	// 12:00 yard: movement only, still being recorded, not watched enough.
	footageSeed(t, st, store.FootageSegment{
		CameraID: yard, Path: "/recordings/yard/2026-12-01_12-00-00-000000.mp4",
		StartedAt: at(12, 0, 0), EndedAt: at(12, 20, 0), WatchedPct: 50, MotionPct: 5, ActiveMinutes: 1,
		Events: []store.FootageCount{{Label: "motion", Count: 4}},
		Kinds:  []string{"motion"},
		Class:  store.FootageUnknown,
	}, "")
	// 13:00 yard: nothing happened. It is never a result.
	footageSeed(t, st, store.FootageSegment{
		CameraID: yard, Path: "/recordings/yard/2026-12-01_13-00-00-000000.mp4",
		StartedAt: at(13, 0, 0), EndedAt: at(14, 0, 0), Final: true, WatchedPct: 100, Class: store.FootageQuiet,
	}, "")

	// Everything, newest first; the wire has no file path and no null list.
	res, body := env.get(t, url.Values{})
	require.Equal(t, http.StatusOK, res.StatusCode, body)
	require.Equal(t, "no-store", res.Header.Get("Cache-Control"))
	require.NotContains(t, body, "/recordings/")
	require.NotContains(t, body, ".mp4")
	require.NotContains(t, body, "null")
	all := env.search(t, url.Values{})
	require.Equal(t, []string{"12:00", "11:00", "10:00"}, footageFroms(all.Items))
	require.Empty(t, all.NextCursor)

	yardNow, truck, got := all.Items[0], all.Items[1], all.Items[2]
	require.Equal(t, recordingSegmentIDFor(front, door.Path), got.SegmentID)
	require.Equal(t, front, got.CameraID)
	require.True(t, got.From.Equal(at(10, 0, 0)))
	require.True(t, got.To.Equal(at(11, 0, 0)))
	require.False(t, got.InProgress)
	require.True(t, got.Watched)
	require.Equal(t, 12, got.MotionPercent)
	require.Equal(t, []defs.FootageCount{{Label: "person", Kind: "person", Count: 2}}, got.Objects)
	require.Equal(t, []defs.FootageCount{{Label: "doorbell", Count: 1}, {Label: "person", Count: 3}}, got.Events)
	require.Len(t, got.Moments, 2)
	require.Equal(t, "doorbell", got.Moments[1].What)
	require.Contains(t, got.Description, "red jacket")
	require.Equal(t, "done", got.DescriptionState)
	// With no kind asked for, the player opens at the first moment.
	require.True(t, got.OpenAt.Equal(at(10, 12, 5)))

	require.Equal(t, "waiting", truck.DescriptionState)
	require.Empty(t, truck.Description)
	require.True(t, truck.Watched)

	require.True(t, yardNow.InProgress)
	require.False(t, yardNow.Watched)
	require.Equal(t, "none", yardNow.DescriptionState)
	require.Empty(t, yardNow.Objects)
	require.Empty(t, yardNow.Moments)
	// No moment: the player opens at the start.
	require.True(t, yardNow.OpenAt.Equal(at(12, 0, 0)))

	// open_at follows the kind searched for.
	byBell := env.search(t, url.Values{"kind": {"doorbell"}})
	require.Equal(t, []string{"10:00"}, footageFroms(byBell.Items))
	require.True(t, byBell.Items[0].OpenAt.Equal(at(10, 12, 40)))

	// Each parameter.
	for name, c := range map[string]struct {
		query url.Values
		want  []string
	}{
		"words in a description, stemmed":  {url.Values{"q": {"walking parcels"}}, []string{"10:00"}},
		"words in what was seen":           {url.Values{"q": {"truck"}}, []string{"11:00"}},
		"a word being typed":               {url.Values{"q": {"tru"}}, []string{"11:00"}},
		"words that match nothing":         {url.Values{"q": {"giraffe"}}, []string{}},
		"words with search syntax in them": {url.Values{"q": {`parcel" OR NEAR( -x :`}}, []string{}},
		"one camera":                       {url.Values{"camera_id": {yard}}, []string{"12:00"}},
		"two cameras":                      {url.Values{"camera_id": {yard, front}}, []string{"12:00", "11:00", "10:00"}},
		"an unknown camera":                {url.Values{"camera_id": {"nobody"}}, []string{}},
		"from":                             {url.Values{"from": {"2026-12-01T11:30:00Z"}}, []string{"12:00", "11:00"}},
		"to":                               {url.Values{"to": {"2026-12-01T11:00:00Z"}}, []string{"10:00"}},
		"from and to, overlapping":         {url.Values{"from": {"2026-12-01T10:59:00Z"}, "to": {"2026-12-01T11:01:00Z"}}, []string{"11:00", "10:00"}},
		"an offset":                        {url.Values{"from": {"2026-12-01T06:10:00-06:00"}}, []string{"12:00"}},
		"one kind":                         {url.Values{"kind": {"vehicle"}}, []string{"11:00"}},
		"any of two kinds":                 {url.Values{"kind": {"motion", "person"}}, []string{"12:00", "10:00"}},
		"a kind nothing has":               {url.Values{"kind": {"line_cross"}}, []string{}},
		"movement":                         {url.Values{"min_motion": {"12"}}, []string{"11:00", "10:00"}},
		"a lot of movement":                {url.Values{"min_motion": {"25"}}, []string{"11:00"}},
		"combined":                         {url.Values{"camera_id": {front}, "kind": {"person"}, "q": {"red"}, "min_motion": {"5"}}, []string{"10:00"}},
	} {
		require.Equal(t, c.want, footageFroms(env.search(t, c.query).Items), name)
	}

	// Pages: every record once.
	first := env.search(t, url.Values{"limit": {"2"}})
	require.Equal(t, []string{"12:00", "11:00"}, footageFroms(first.Items))
	require.NotEmpty(t, first.NextCursor)
	second := env.search(t, url.Values{"limit": {"2"}, "cursor": {first.NextCursor}})
	require.Equal(t, []string{"10:00"}, footageFroms(second.Items))
	require.Empty(t, second.NextCursor)

	// A value that does not parse is refused, and the message names it.
	for param, bad := range map[string]url.Values{
		"from":        {"from": {"yesterday"}},
		"to":          {"to": {"2026-12-01"}},
		"to ":         {"from": {"2026-12-01T11:00:00Z"}, "to": {"2026-12-01T11:00:00Z"}},
		"kind":        {"kind": {"Person!"}},
		"kind ":       {"kind": {strings.Repeat("a", 41)}},
		"min_motion":  {"min_motion": {"101"}},
		"min_motion ": {"min_motion": {"some"}},
		"limit":       {"limit": {"0"}},
		"limit ":      {"limit": {"101"}},
		"cursor":      {"cursor": {"not-a-cursor"}},
	} {
		res, body := env.get(t, bad)
		require.Equal(t, http.StatusBadRequest, res.StatusCode, "%s: %s", param, body)
		require.Contains(t, body, strings.TrimSpace(param), param)
	}

	// Too many different kinds or cameras is refused, never an SQL
	// error. The same value many times over counts once.
	var kinds, cams []string
	for i := 0; i < 1001; i++ {
		kinds = append(kinds, fmt.Sprintf("k%d", i))
		cams = append(cams, fmt.Sprintf("cam-%d", i))
	}
	res, body = env.get(t, url.Values{"kind": kinds})
	require.Equal(t, http.StatusBadRequest, res.StatusCode, body)
	require.Contains(t, body, "kind")
	require.NotContains(t, body, "SQL")
	res, body = env.get(t, url.Values{"kind": kinds[:21]})
	require.Equal(t, http.StatusBadRequest, res.StatusCode, body)
	res, body = env.get(t, url.Values{"camera_id": cams})
	require.Equal(t, http.StatusBadRequest, res.StatusCode, body)
	require.Contains(t, body, "camera_id")
	require.NotContains(t, body, "SQL")
	res, body = env.get(t, url.Values{"camera_id": cams[:201]})
	require.Equal(t, http.StatusBadRequest, res.StatusCode, body)
	require.Empty(t, env.search(t, url.Values{"kind": kinds[:20], "camera_id": cams[:200]}).Items)
	repeated := make([]string, 1001)
	for i := range repeated {
		repeated[i] = "vehicle"
	}
	require.Equal(t, []string{"11:00"}, footageFroms(env.search(t, url.Values{"kind": repeated}).Items))
	for i := range repeated {
		repeated[i] = front
	}
	require.Equal(t, footageFroms(env.search(t, url.Values{"camera_id": {front}}).Items),
		footageFroms(env.search(t, url.Values{"camera_id": repeated}).Items))

	// Searching is not written to the audit log.
	for action := range auditActions(t) {
		require.NotContains(t, action, "footage")
	}
}

func TestFootageSearchPermissions(t *testing.T) {
	env := newFootageSearchEnv(t)

	// A viewer may watch recordings, so a viewer may search them.
	env.role = rbac.RoleViewer
	res, body := env.get(t, url.Values{})
	require.Equal(t, http.StatusOK, res.StatusCode, body)
	require.JSONEq(t, `{"items":[]}`, body)

	// The audit role reads logs and no footage.
	require.False(t, rbac.HasPermission(rbac.RoleAudit, rbac.PermRecordingPlayback))
	env.role = rbac.RoleAudit
	res, _ = env.get(t, url.Values{})
	require.Equal(t, http.StatusForbidden, res.StatusCode)

	env.anonymous = true
	res, _ = env.get(t, url.Values{})
	require.Equal(t, http.StatusUnauthorized, res.StatusCode)

	// With no database there is nothing to search.
	env.anonymous, env.role = false, rbac.RoleAdmin
	env.api.Store = nil
	res, _ = env.get(t, url.Values{})
	require.Equal(t, http.StatusServiceUnavailable, res.StatusCode)
}

// Things that are not a person, a vehicle or an animal are found by the
// kind "object", and a noted thing (a chair) by its word.
func TestFootageSearchObjects(t *testing.T) {
	env := newFootageSearchEnv(t)
	st := env.api.Store
	day := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	hour := func(h int) time.Time { return day.Add(time.Duration(h) * time.Hour) }

	// 09:00: a chair was moved. Movement only, so not interesting.
	footageSeed(t, st, store.FootageSegment{
		CameraID: "cam-hall", Path: "/recordings/hall/2026-12-03_09-00-00-000000.mp4",
		StartedAt: hour(9), EndedAt: hour(10), Final: true, WatchedPct: 100, MotionPct: 2, ActiveMinutes: 1,
		Objects: []store.FootageCount{{Label: "chair", Kind: "object", Count: 1}},
		Kinds:   []string{"motion", "object"},
		Moments: []store.FootageMoment{{At: hour(9).Add(5 * time.Minute), What: "motion"}},
		Class:   store.FootageMotion,
	}, "")
	// 10:00: a backpack.
	footageSeed(t, st, store.FootageSegment{
		CameraID: "cam-hall", Path: "/recordings/hall/2026-12-03_10-00-00-000000.mp4",
		StartedAt: hour(10), EndedAt: hour(11), Final: true, WatchedPct: 100, MotionPct: 4, ActiveMinutes: 2,
		Objects: []store.FootageCount{{Label: "backpack", Kind: "object", Count: 1}},
		Kinds:   []string{"motion", "object"},
		Moments: []store.FootageMoment{{At: hour(10).Add(7 * time.Minute), What: "object"}},
		Class:   store.FootageInteresting,
	}, "")
	// 11:00: a person only.
	footageSeed(t, st, store.FootageSegment{
		CameraID: "cam-hall", Path: "/recordings/hall/2026-12-03_11-00-00-000000.mp4",
		StartedAt: hour(11), EndedAt: hour(12), Final: true, WatchedPct: 100, MotionPct: 4, ActiveMinutes: 2,
		Objects: []store.FootageCount{{Label: "person", Kind: "person", Count: 1}},
		Kinds:   []string{"motion", "person"},
		Moments: []store.FootageMoment{{At: hour(11).Add(7 * time.Minute), What: "person"}},
		Class:   store.FootageInteresting,
	}, "")

	objects := env.search(t, url.Values{"kind": {"object"}})
	require.Equal(t, []string{"10:00", "09:00"}, footageFroms(objects.Items))
	require.Equal(t, []defs.FootageCount{{Label: "backpack", Kind: "object", Count: 1}}, objects.Items[0].Objects)
	require.Equal(t, hour(10).Add(7*time.Minute), objects.Items[0].OpenAt.UTC(), "the player opens at the object")
	require.Equal(t, []defs.FootageCount{{Label: "chair", Kind: "object", Count: 1}}, objects.Items[1].Objects)

	require.Equal(t, []string{"09:00"}, footageFroms(env.search(t, url.Values{"q": {"chair"}}).Items))
	require.Equal(t, []string{"10:00"}, footageFroms(env.search(t, url.Values{"q": {"backpack"}}).Items))
	require.Equal(t, []string{"11:00", "10:00"},
		footageFroms(env.search(t, url.Values{"kind": {"object", "person"}, "min_motion": {"3"}}).Items))

	res, body := env.get(t, url.Values{"kind": {"Object!"}})
	require.Equal(t, http.StatusBadRequest, res.StatusCode, body)
	require.Contains(t, body, "kind must be person, vehicle, animal, object, motion or an event type id")
}
