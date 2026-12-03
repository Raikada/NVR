package api //nolint:revive

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/frames/framestest"
	"github.com/bluenviron/mediamtx/internal/rbac"
	"github.com/bluenviron/mediamtx/internal/store"
)

// caseTestEnv is the assistant's test environment (a real store in
// memory, a router that signs every request in as "ethan" with
// env.role) with the case routes, the two recording DELETE routes and
// some recorded footage:
//
//	cam1  four one-minute segments starting three hours ago; the
//	      first is a real fMP4, the rest are placeholders
//	cam2  one placeholder segment at the same start
type caseTestEnv struct {
	*aiTestEnv
	base time.Time
	cam1 string
	cam2 string
	// segs are cam1's segment files, oldest first; seg2 is cam2's.
	segs []string
	seg2 string
}

func segmentName(t time.Time) string {
	return t.Local().Format("2006-01-02_15-04-05") + "-000000"
}

func newCaseTestEnv(t *testing.T) *caseTestEnv {
	t.Helper()
	env := &caseTestEnv{aiTestEnv: newAITestEnv(t)}
	resetCaseHoldsForTest(t)

	env.base = time.Now().Add(-3 * time.Hour).Truncate(time.Second)
	require.NoError(t, os.MkdirAll(filepath.Join(env.dir, "cam1"), 0o755))
	first := filepath.Join(env.dir, "cam1", segmentName(env.base)+".mp4")
	framestest.WriteSegment(t, first, 50, true)
	env.segs = []string{first}
	for i := 1; i < 4; i++ {
		env.segs = append(env.segs, writeSegmentFile(t, env.dir, "cam1", segmentName(env.base.Add(time.Duration(i)*time.Minute))))
	}
	env.seg2 = writeSegmentFile(t, env.dir, "cam2", segmentName(env.base))
	env.cam1, env.cam2 = cameraIDFromPathName("cam1"), cameraIDFromPathName("cam2")

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set(rbac.ClaimsContextKey, rbac.Claims{UserID: "user-1", Username: "ethan", Role: env.role})
		setPrincipalOnContext(c, &Principal{Sub: "user-1", PrincipalKind: defs.AuditActorKindLocalUser})
	})
	g := r.Group("/v1")
	env.api.registerV1Cases(g)
	env.api.registerV1Incidents(g)
	g.GET("/recordings", env.api.onV1RecordingsList)
	g.DELETE("/recordings/:id", env.api.onV1RecordingsDelete)
	g.DELETE("/recording-segments/:id", env.api.onV1RecordingSegmentsDelete)
	env.srv = httptest.NewServer(r)
	t.Cleanup(env.srv.Close)
	return env
}

// at returns a moment sec seconds after the first segment's start.
func (e *caseTestEnv) at(sec float64) *time.Time {
	v := e.base.Add(time.Duration(sec * float64(time.Second))).UTC()
	return &v
}

// call does a request and decodes a 2xx JSON reply into out.
func (e *caseTestEnv) call(t *testing.T, method, path string, body, out any) (int, string) {
	t.Helper()
	res, raw := e.do(t, method, path, body)
	if out != nil && res.StatusCode < 300 {
		// Start from zero: a field the reply leaves out must not keep
		// the value an earlier reply put there.
		v := reflect.ValueOf(out).Elem()
		v.Set(reflect.Zero(v.Type()))
		require.NoError(t, json.Unmarshal(raw, out), string(raw))
	}
	return res.StatusCode, string(raw)
}

func (e *caseTestEnv) newCase(t *testing.T, title string) defs.CaseDetail {
	t.Helper()
	var c defs.CaseDetail
	code, body := e.call(t, http.MethodPost, "/v1/cases", defs.CaseCreate{Title: title}, &c)
	require.Equal(t, http.StatusCreated, code, body)
	return c
}

func (e *caseTestEnv) addItem(t *testing.T, caseID string, in defs.CaseItemCreate) defs.CaseItem {
	t.Helper()
	var it defs.CaseItem
	code, body := e.call(t, http.MethodPost, "/v1/cases/"+caseID+"/items", in, &it)
	require.Equal(t, http.StatusCreated, code, body)
	return it
}

func (e *caseTestEnv) detail(t *testing.T, caseID string) defs.CaseDetail {
	t.Helper()
	var c defs.CaseDetail
	code, body := e.call(t, http.MethodGet, "/v1/cases/"+caseID, nil, &c)
	require.Equal(t, http.StatusOK, code, body)
	return c
}

// caseAudit returns the audit entries about the given cases, by
// action, oldest first. The audit log outlives a test, so entries are
// picked by the case they are about.
func caseAudit(t *testing.T, caseIDs ...string) map[string][]defs.AuditLogEntry {
	t.Helper()
	out := map[string][]defs.AuditLogEntry{}
	for action, list := range auditActions(t) {
		for _, e := range list {
			for _, id := range caseIDs {
				if e.ResourceKind == auditResourceCase && e.ResourceID == id {
					out[action] = append(out[action], e)
				}
			}
		}
	}
	return out
}

func fileSize(t *testing.T, path string) int64 {
	t.Helper()
	fi, err := os.Stat(path)
	require.NoError(t, err)
	return fi.Size()
}

func TestCasesCreateEditCloseDelete(t *testing.T) {
	env := newCaseTestEnv(t)

	// Validation of a new case.
	for name, body := range map[string]any{
		"no title":       defs.CaseCreate{Title: "   "},
		"long title":     defs.CaseCreate{Title: strings.Repeat("x", 121)},
		"half a window":  defs.CaseCreate{Title: "x", WindowStart: env.at(0)},
		"window reverse": defs.CaseCreate{Title: "x", WindowStart: env.at(60), WindowEnd: env.at(0)},
		"unknown field":  map[string]any{"title": "x", "colour": "red"},
		"missing event":  defs.CaseCreate{Title: "x", EventID: "no-such-event"},
	} {
		code, msg := env.call(t, http.MethodPost, "/v1/cases", body, nil)
		require.Equal(t, http.StatusBadRequest, code, name+": "+msg)
	}

	c := env.newCase(t, "  Van at the back gate  ")
	require.Equal(t, "Van at the back gate", c.Title)
	require.Equal(t, defs.CaseStateOpen, c.State)
	require.Equal(t, defs.CaseActor{Kind: defs.CaseActorUser, ID: "user-1", Name: "ethan"}, c.OpenedBy)
	require.NotNil(t, c.Items)
	require.Empty(t, c.Items)
	require.NotNil(t, c.CameraIDs)
	require.Nil(t, c.WindowStart)
	require.Nil(t, c.Export)
	require.False(t, c.CreatedAt.IsZero())

	// Timestamps are kept to the millisecond; make "newer" unambiguous.
	time.Sleep(5 * time.Millisecond)
	later := env.newCase(t, "Later")
	var list defs.CaseList
	code, body := env.call(t, http.MethodGet, "/v1/cases", nil, &list)
	require.Equal(t, http.StatusOK, code, body)
	require.Len(t, list.Items, 2)
	require.Equal(t, "Later", list.Items[0].Title, "newest first")
	code, _ = env.call(t, http.MethodGet, "/v1/cases?state=sideways", nil, nil)
	require.Equal(t, http.StatusBadRequest, code)
	code, _ = env.call(t, http.MethodGet, "/v1/cases/"+uuid.NewString(), nil, nil)
	require.Equal(t, http.StatusNotFound, code)

	// Rename, summarize, set the window.
	title, summary := "Van, back gate, Tuesday", "A white van stopped twice."
	var got defs.CaseDetail
	code, body = env.call(t, http.MethodPatch, "/v1/cases/"+c.ID, defs.CaseUpdate{
		Title: &title, Summary: &summary, WindowStart: env.at(0), WindowEnd: env.at(600),
	}, &got)
	require.Equal(t, http.StatusOK, code, body)
	require.Equal(t, title, got.Title)
	require.Equal(t, summary, got.Summary)
	require.NotNil(t, got.SummaryBy)
	require.Equal(t, "ethan", got.SummaryBy.Name)
	require.True(t, got.WindowStart.Equal(*env.at(0)) && got.WindowEnd.Equal(*env.at(600)))
	require.True(t, !got.UpdatedAt.Before(c.UpdatedAt))

	empty, long := "", strings.Repeat("x", 121)
	code, _ = env.call(t, http.MethodPatch, "/v1/cases/"+c.ID, defs.CaseUpdate{Title: &empty}, nil)
	require.Equal(t, http.StatusBadRequest, code)
	code, _ = env.call(t, http.MethodPatch, "/v1/cases/"+c.ID, defs.CaseUpdate{Title: &long}, nil)
	require.Equal(t, http.StatusBadRequest, code)
	code, _ = env.call(t, http.MethodPatch, "/v1/cases/"+c.ID, defs.CaseUpdate{WindowStart: env.at(900)}, nil)
	require.Equal(t, http.StatusBadRequest, code, "a start after the end")
	bogus := defs.CaseState("archived")
	code, _ = env.call(t, http.MethodPatch, "/v1/cases/"+c.ID, defs.CaseUpdate{State: &bogus}, nil)
	require.Equal(t, http.StatusBadRequest, code)
	// Clearing the summary clears its author.
	code, body = env.call(t, http.MethodPatch, "/v1/cases/"+c.ID, defs.CaseUpdate{Summary: &empty}, &got)
	require.Equal(t, http.StatusOK, code, body)
	require.Nil(t, got.SummaryBy)
	code, _ = env.call(t, http.MethodPatch, "/v1/cases/"+c.ID, defs.CaseUpdate{Summary: &summary}, nil)
	require.Equal(t, http.StatusOK, code)

	// Close: nothing can be added; the list filter follows.
	closed, open := defs.CaseStateClosed, defs.CaseStateOpen
	code, body = env.call(t, http.MethodPatch, "/v1/cases/"+c.ID, defs.CaseUpdate{State: &closed}, &got)
	require.Equal(t, http.StatusOK, code, body)
	require.Equal(t, defs.CaseStateClosed, got.State)
	require.NotNil(t, got.ClosedAt)
	code, body = env.call(t, http.MethodPost, "/v1/cases/"+c.ID+"/items",
		defs.CaseItemCreate{Kind: defs.CaseItemNote, Text: "late"}, nil)
	require.Equal(t, http.StatusConflict, code, body)
	require.Contains(t, body, "closed")
	code, _ = env.call(t, http.MethodGet, "/v1/cases?state=closed", nil, &list)
	require.Equal(t, http.StatusOK, code)
	require.Len(t, list.Items, 1)
	require.Equal(t, c.ID, list.Items[0].ID)
	code, _ = env.call(t, http.MethodGet, "/v1/cases?state=open", nil, &list)
	require.Equal(t, http.StatusOK, code)
	require.Len(t, list.Items, 1)
	// Closing twice changes nothing and is not audited twice.
	code, _ = env.call(t, http.MethodPatch, "/v1/cases/"+c.ID, defs.CaseUpdate{State: &closed}, nil)
	require.Equal(t, http.StatusOK, code)
	code, body = env.call(t, http.MethodPatch, "/v1/cases/"+c.ID, defs.CaseUpdate{State: &open}, &got)
	require.Equal(t, http.StatusOK, code, body)
	require.Equal(t, defs.CaseStateOpen, got.State)
	require.Nil(t, got.ClosedAt)

	// Deleting takes the downloads' files with it.
	zip := filepath.Join(t.TempDir(), "export.zip")
	require.NoError(t, os.WriteFile(zip, []byte("zip"), 0o644))
	require.NoError(t, os.WriteFile(zip+".partial", []byte("zi"), 0o644))
	require.NoError(t, env.api.Store.CaseExports.Insert(context.Background(), &store.CaseExport{
		ID: "exp-1", CaseID: c.ID, State: store.CaseExportReady, FilePath: zip, RequestedBy: "ethan",
	}))
	require.NoError(t, env.api.Store.CaseMessages.Append(context.Background(), &store.CaseMessage{ID: "m1", CaseID: c.ID, Role: "user"}))
	got = env.detail(t, c.ID)
	require.NotNil(t, got.Export)
	require.Equal(t, "exp-1", got.Export.ID)
	require.Equal(t, defs.CaseExportReady, got.Export.State)

	env.role = rbac.RoleOperator
	code, _ = env.call(t, http.MethodDelete, "/v1/cases/"+c.ID, nil, nil)
	require.Equal(t, http.StatusForbidden, code, "an operator cannot delete a case")
	require.FileExists(t, zip)
	env.role = rbac.RoleAdmin
	code, body = env.call(t, http.MethodDelete, "/v1/cases/"+c.ID, nil, nil)
	require.Equal(t, http.StatusNoContent, code, body)
	require.NoFileExists(t, zip)
	require.NoFileExists(t, zip+".partial")
	code, _ = env.call(t, http.MethodGet, "/v1/cases/"+c.ID, nil, nil)
	require.Equal(t, http.StatusNotFound, code)
	code, _ = env.call(t, http.MethodDelete, "/v1/cases/"+c.ID, nil, nil)
	require.Equal(t, http.StatusNotFound, code)
	var n int
	require.NoError(t, env.api.Store.DB.QueryRow(`SELECT (SELECT COUNT(*) FROM case_exports) + (SELECT COUNT(*) FROM case_messages)`).Scan(&n))
	require.Zero(t, n)

	acts := caseAudit(t, c.ID, later.ID)
	require.Len(t, acts[auditActionCaseCreated], 2)
	require.Len(t, acts[auditActionCaseClosed], 1)
	require.Len(t, acts[auditActionCaseReopened], 1)
	require.Len(t, acts[auditActionCaseDeleted], 1)
	del := acts[auditActionCaseDeleted][0]
	require.Equal(t, auditResourceCase, del.ResourceKind)
	require.Equal(t, c.ID, del.ResourceID)
	require.Equal(t, defs.AuditActorKindLocalUser, del.ActorKind)
	require.Equal(t, "user-1", del.ActorID)
	require.Equal(t, "1", del.Attributes["export_count"])
	for _, list := range acts {
		for _, e := range list {
			require.NotContains(t, fmt.Sprint(e.Attributes), "white van", "a summary must not reach the audit log")
		}
	}
}

func TestCaseItemsOfEveryKind(t *testing.T) {
	env := newCaseTestEnv(t)
	ctx := context.Background()
	started := time.Now().Add(-time.Second).UTC()
	c := env.newCase(t, "Back gate")
	url := "/v1/cases/" + c.ID + "/items"

	refuse := func(name string, want int, in any) string {
		t.Helper()
		code, body := env.call(t, http.MethodPost, url, in, nil)
		require.Equal(t, want, code, name+": "+body)
		return body
	}
	future := time.Now().Add(time.Hour).UTC()
	stranger := uuid.NewString()

	// ---- clip
	refuse("clip without a camera", 400, defs.CaseItemCreate{Kind: defs.CaseItemClip, From: env.at(0), To: env.at(10)})
	msg := refuse("clip of an unknown camera", 400, defs.CaseItemCreate{Kind: defs.CaseItemClip, CameraID: stranger, From: env.at(0), To: env.at(10)})
	require.Contains(t, msg, "no camera")
	refuse("clip without an end", 400, defs.CaseItemCreate{Kind: defs.CaseItemClip, CameraID: env.cam1, From: env.at(0)})
	refuse("clip ending before it starts", 400, defs.CaseItemCreate{Kind: defs.CaseItemClip, CameraID: env.cam1, From: env.at(10), To: env.at(10)})
	refuse("clip in the future", 400, defs.CaseItemCreate{Kind: defs.CaseItemClip, CameraID: env.cam1, From: env.at(0), To: &future})
	refuse("clip over two hours", 400, defs.CaseItemCreate{Kind: defs.CaseItemClip, CameraID: env.cam1, From: env.at(-7300), To: env.at(0)})
	refuse("caption too long", 400, defs.CaseItemCreate{Kind: defs.CaseItemClip, CameraID: env.cam1, From: env.at(0), To: env.at(10), Caption: strings.Repeat("c", 501)})
	refuse("unknown kind", 400, defs.CaseItemCreate{Kind: "hologram"})
	refuse("unknown field", 400, map[string]any{"kind": "note", "text": "x", "colour": "red"})

	clip := env.addItem(t, c.ID, defs.CaseItemCreate{
		Kind: defs.CaseItemClip, CameraID: env.cam1, From: env.at(70), To: env.at(130), Caption: "  The van arrives  ",
	})
	require.Equal(t, 1, clip.Position)
	require.Equal(t, "The van arrives", clip.Caption)
	require.Equal(t, env.cam1, clip.CameraID)
	require.True(t, clip.From.Equal(*env.at(70)) && clip.To.Equal(*env.at(130)))
	require.True(t, clip.HasFootage)
	require.Equal(t, fileSize(t, env.segs[1])+fileSize(t, env.segs[2]), clip.HeldBytes)
	require.Equal(t, defs.CaseActor{Kind: defs.CaseActorUser, ID: "user-1", Name: "ethan"}, clip.AddedBy)
	require.Equal(t, c.ID, clip.CaseID)

	// The first footage item gave the case its window.
	d := env.detail(t, c.ID)
	require.True(t, d.WindowStart.Equal(*env.at(70)) && d.WindowEnd.Equal(*env.at(130)))

	// ---- snapshot
	refuse("snapshot without a moment", 400, defs.CaseItemCreate{Kind: defs.CaseItemSnapshot, CameraID: env.cam1})
	refuse("snapshot of the future", 400, defs.CaseItemCreate{Kind: defs.CaseItemSnapshot, CameraID: env.cam1, From: &future})
	refuse("snapshot with an empty crop", 400, defs.CaseItemCreate{Kind: defs.CaseItemSnapshot, CameraID: env.cam1, From: env.at(1), Crop: &defs.CaseCrop{X: 1, Y: 1, W: 0, H: 10}})
	snap := env.addItem(t, c.ID, defs.CaseItemCreate{
		Kind: defs.CaseItemSnapshot, CameraID: env.cam1, From: env.at(2), To: env.at(999),
		Crop: &defs.CaseCrop{X: 4, Y: 2, W: 20, H: 10},
	})
	require.Equal(t, 2, snap.Position)
	require.True(t, snap.To.Equal(*snap.From), "a snapshot is one instant")
	require.Equal(t, &defs.CaseCrop{X: 4, Y: 2, W: 20, H: 10}, snap.Crop)
	require.True(t, snap.HasFootage)
	require.Equal(t, fileSize(t, env.segs[0]), snap.HeldBytes, "a snapshot holds the one segment with its instant")

	// It lay before the window, so the window widened to take it in.
	d = env.detail(t, c.ID)
	require.True(t, d.WindowStart.Equal(*env.at(2)) && d.WindowEnd.Equal(*env.at(130)))

	// ---- frame sequence
	refuse("frames with no spacing", 400, defs.CaseItemCreate{Kind: defs.CaseItemFrameSequence, CameraID: env.cam2, From: env.at(0), To: env.at(10)})
	msg = refuse("too many frames", 400, defs.CaseItemCreate{Kind: defs.CaseItemFrameSequence, CameraID: env.cam2, From: env.at(0), To: env.at(121), EverySeconds: 1})
	require.Contains(t, msg, "120")
	// A range is limited like a clip's, however few frames it has:
	// every segment in it is held.
	msg = refuse("frames over too long a range", 400, defs.CaseItemCreate{Kind: defs.CaseItemFrameSequence, CameraID: env.cam2, From: env.at(0), To: env.at(7201), EverySeconds: 600})
	require.Contains(t, msg, "2 hours")
	refuse("frames backwards", 400, defs.CaseItemCreate{Kind: defs.CaseItemFrameSequence, CameraID: env.cam2, From: env.at(10), To: env.at(0), EverySeconds: 1})
	seq := env.addItem(t, c.ID, defs.CaseItemCreate{
		Kind: defs.CaseItemFrameSequence, CameraID: env.cam2, From: env.at(0), To: env.at(120), EverySeconds: 1,
	})
	require.Equal(t, 3, seq.Position)
	require.Equal(t, 1.0, seq.EverySeconds)
	require.Equal(t, fileSize(t, env.seg2), seq.HeldBytes)

	// ---- event
	require.NoError(t, env.api.Store.Cameras.Insert(ctx, &store.Camera{
		ID: env.cam1, Name: "cam1", SourceType: "rtsp", SourceURL: "rtsp://example.invalid/s", Enabled: true,
	}))
	evAt := env.base.Add(95 * time.Second).UTC()
	require.NoError(t, env.api.Store.Events.Insert(ctx, &store.Event{
		ID: "ev-1", CameraID: env.cam1, TypeID: "motion", Source: "onvif", OccurredAt: evAt, Severity: "warning",
		PayloadJSON: `{"note":"Movement by the gate","zone":"gate","score":0.9}`, ExpiresAt: time.Now().Add(time.Hour),
	}))
	refuse("event without an id", 400, defs.CaseItemCreate{Kind: defs.CaseItemEvent})
	msg = refuse("event that is gone", 400, defs.CaseItemCreate{Kind: defs.CaseItemEvent, EventID: "ev-gone"})
	require.Contains(t, msg, "does not exist")
	evItem := env.addItem(t, c.ID, defs.CaseItemCreate{Kind: defs.CaseItemEvent, EventID: "ev-1"})
	require.Equal(t, env.cam1, evItem.CameraID)
	require.True(t, evItem.From.Equal(evAt))
	require.Nil(t, evItem.To)
	require.NotNil(t, evItem.Event)
	require.Equal(t, "ev-1", evItem.Event.ID)
	require.Equal(t, "motion", evItem.Event.Kind)
	require.Equal(t, defs.EventSeverityWarning, evItem.Event.Severity)
	require.Equal(t, defs.EventSubjectKindCamera, evItem.Event.SubjectKind)
	require.Equal(t, env.cam1, evItem.Event.SubjectID)
	require.Equal(t, "Movement by the gate", evItem.Event.Message)
	require.Equal(t, "gate", evItem.Event.Attributes["zone"])
	require.Equal(t, "0.9", evItem.Event.Attributes["score"])
	require.False(t, evItem.HasFootage, "an event item holds no footage of its own")
	require.Zero(t, evItem.HeldBytes)

	// ---- audit excerpt
	env.role = rbac.RoleOperator
	msg = refuse("audit excerpt as an operator", 403, defs.CaseItemCreate{Kind: defs.CaseItemAuditExcerpt, AuditQuery: &defs.CaseAuditQuery{}})
	require.Contains(t, msg, "administrator")
	env.role = rbac.RoleAdmin
	refuse("audit excerpt with no query", 400, defs.CaseItemCreate{Kind: defs.CaseItemAuditExcerpt})
	refuse("audit excerpt backwards", 400, defs.CaseItemCreate{Kind: defs.CaseItemAuditExcerpt, AuditQuery: &defs.CaseAuditQuery{From: env.at(10), To: env.at(0)}})
	excerpt := env.addItem(t, c.ID, defs.CaseItemCreate{
		Kind: defs.CaseItemAuditExcerpt, AuditQuery: &defs.CaseAuditQuery{Action: "case.*", Actor: "user-1", From: &started},
	})
	require.Equal(t, "case.*", excerpt.AuditQuery.Action)
	require.NotEmpty(t, excerpt.AuditEntries)
	for i, e := range excerpt.AuditEntries {
		require.True(t, strings.HasPrefix(e.Action, "case."), e.Action)
		if i > 0 {
			require.False(t, e.OccurredAt.Before(excerpt.AuditEntries[i-1].OccurredAt), "oldest first")
		}
	}
	require.Equal(t, auditActionCaseCreated, excerpt.AuditEntries[0].Action)
	exact := env.addItem(t, c.ID, defs.CaseItemCreate{
		Kind: defs.CaseItemAuditExcerpt, AuditQuery: &defs.CaseAuditQuery{Action: "no.such.action"},
	})
	require.Empty(t, exact.AuditEntries)

	// ---- note
	refuse("empty note", 400, defs.CaseItemCreate{Kind: defs.CaseItemNote, Text: "  "})
	refuse("note too long", 400, defs.CaseItemCreate{Kind: defs.CaseItemNote, Text: strings.Repeat("n", 10001)})
	note := env.addItem(t, c.ID, defs.CaseItemCreate{Kind: defs.CaseItemNote, Text: "Plate begins KX1."})
	require.Equal(t, "Plate begins KX1.", note.Text)
	require.Equal(t, 7, note.Position)

	// ---- the folder as a whole
	d = env.detail(t, c.ID)
	require.Equal(t, 7, d.ItemCount)
	require.Len(t, d.Items, 7)
	for i, it := range d.Items {
		require.Equal(t, i+1, it.Position)
	}
	require.Equal(t, []string{env.cam1, env.cam2}, d.CameraIDs, "cameras in first-use order")
	require.Equal(t, fileSize(t, env.segs[0])+fileSize(t, env.segs[1])+fileSize(t, env.segs[2])+fileSize(t, env.seg2), d.HeldBytes)
	require.NotEmpty(t, d.Items[4].AuditEntries, "the excerpt is stored with the item")
	var list defs.CaseList
	code, body := env.call(t, http.MethodGet, "/v1/cases", nil, &list)
	require.Equal(t, http.StatusOK, code, body)
	require.Len(t, list.Items, 1)
	require.Equal(t, 7, list.Items[0].ItemCount)
	require.Equal(t, d.HeldBytes, list.Items[0].HeldBytes)
	require.Equal(t, d.CameraIDs, list.Items[0].CameraIDs)

	// ---- edit
	itemURL := func(id string) string { return url + "/" + id }
	caption, text, tooLong, blank := "Leaves again", "Plate begins KX1, ends 7.", strings.Repeat("c", 501), " "
	var edited defs.CaseItem
	code, body = env.call(t, http.MethodPatch, itemURL(clip.ID), defs.CaseItemUpdate{Caption: &caption}, &edited)
	require.Equal(t, http.StatusOK, code, body)
	require.Equal(t, caption, edited.Caption)
	require.True(t, edited.HasFootage)
	require.Equal(t, clip.HeldBytes, edited.HeldBytes)
	code, _ = env.call(t, http.MethodPatch, itemURL(clip.ID), defs.CaseItemUpdate{Caption: &tooLong}, nil)
	require.Equal(t, http.StatusBadRequest, code)
	code, body = env.call(t, http.MethodPatch, itemURL(clip.ID), defs.CaseItemUpdate{Text: &text}, nil)
	require.Equal(t, http.StatusBadRequest, code, "only a note has text: "+body)
	code, body = env.call(t, http.MethodPatch, itemURL(note.ID), defs.CaseItemUpdate{Text: &text, Caption: &caption}, &edited)
	require.Equal(t, http.StatusOK, code, body)
	require.Equal(t, text, edited.Text)
	require.Equal(t, caption, edited.Caption)
	code, _ = env.call(t, http.MethodPatch, itemURL(note.ID), defs.CaseItemUpdate{Text: &blank}, nil)
	require.Equal(t, http.StatusBadRequest, code)
	code, _ = env.call(t, http.MethodPatch, itemURL(uuid.NewString()), defs.CaseItemUpdate{Caption: &caption}, nil)
	require.Equal(t, http.StatusNotFound, code)
	// Editing an excerpt's caption keeps its entries.
	code, body = env.call(t, http.MethodPatch, itemURL(excerpt.ID), defs.CaseItemUpdate{Caption: &caption}, &edited)
	require.Equal(t, http.StatusOK, code, body)
	require.Len(t, edited.AuditEntries, len(excerpt.AuditEntries))
	// Saving the same words again is not an edit.
	code, body = env.call(t, http.MethodPatch, itemURL(excerpt.ID), defs.CaseItemUpdate{Caption: &caption}, &edited)
	require.Equal(t, http.StatusOK, code, body)

	// ---- reorder
	ids := make([]string, 0, len(d.Items))
	for i := len(d.Items) - 1; i >= 0; i-- {
		ids = append(ids, d.Items[i].ID)
	}
	for name, bad := range map[string][]string{
		"one missing":   ids[1:],
		"one twice":     append(append([]string{}, ids[1:]...), ids[1]),
		"one a foreign": append(append([]string{}, ids[1:]...), uuid.NewString()),
	} {
		code, body = env.call(t, http.MethodPut, url+"/order", defs.CaseItemOrder{IDs: bad}, nil)
		require.Equal(t, http.StatusBadRequest, code, name+": "+body)
	}
	var reordered defs.CaseDetail
	code, body = env.call(t, http.MethodPut, url+"/order", defs.CaseItemOrder{IDs: ids}, &reordered)
	require.Equal(t, http.StatusOK, code, body)
	for i, it := range reordered.Items {
		require.Equal(t, ids[i], it.ID)
		require.Equal(t, i+1, it.Position)
	}
	code, _ = env.call(t, http.MethodPut, "/v1/cases/"+uuid.NewString()+"/items/order", defs.CaseItemOrder{}, nil)
	require.Equal(t, http.StatusNotFound, code)

	// ---- remove
	code, body = env.call(t, http.MethodDelete, itemURL(note.ID), nil, nil)
	require.Equal(t, http.StatusNoContent, code, body)
	code, _ = env.call(t, http.MethodDelete, itemURL(note.ID), nil, nil)
	require.Equal(t, http.StatusNotFound, code)
	// A new item goes to the end whatever the order was changed to.
	last := env.addItem(t, c.ID, defs.CaseItemCreate{Kind: defs.CaseItemNote, Text: "Called the owner."})
	d = env.detail(t, c.ID)
	require.Equal(t, last.ID, d.Items[len(d.Items)-1].ID)
	require.Equal(t, 7, d.ItemCount)

	// ---- audit
	acts := caseAudit(t, c.ID)
	added := acts[auditActionCaseItemAdded]
	require.Len(t, added, 8)
	require.Equal(t, string(defs.CaseItemClip), added[0].Attributes["item_kind"])
	require.Equal(t, clip.ID, added[0].Attributes["item_id"])
	require.Equal(t, env.cam1, added[0].Attributes["camera_id"])
	require.Equal(t, c.ID, added[0].ResourceID)
	require.Equal(t, auditResourceCase, added[0].ResourceKind)
	// Each change of words is logged with the item and which words,
	// and the item still says who added it.
	edits := acts[auditActionCaseItemEdited]
	require.Len(t, edits, 3)
	require.Equal(t, map[string]string{"item_id": clip.ID, "item_kind": string(defs.CaseItemClip), "field": "caption"}, edits[0].Attributes)
	require.Equal(t, map[string]string{"item_id": note.ID, "item_kind": string(defs.CaseItemNote), "field": "caption,text"}, edits[1].Attributes)
	require.Equal(t, excerpt.ID, edits[2].Attributes["item_id"])
	require.Equal(t, "user-1", edits[0].ActorID)
	require.Equal(t, clip.AddedBy, d.Items[0].AddedBy)
	removed := acts[auditActionCaseItemRemoved]
	require.Len(t, removed, 1)
	require.Equal(t, note.ID, removed[0].Attributes["item_id"])
	require.Equal(t, string(defs.CaseItemNote), removed[0].Attributes["item_kind"])
	for _, list := range acts {
		for _, e := range list {
			attrs := fmt.Sprint(e.Attributes)
			for _, private := range []string{"KX1", "van arrives", "Leaves again", "Called the owner"} {
				require.NotContains(t, attrs, private, "free text must not reach the audit log")
			}
		}
	}
}

func TestCaseFromAnEvent(t *testing.T) {
	env := newCaseTestEnv(t)
	ctx := context.Background()
	require.NoError(t, env.api.Store.Cameras.Insert(ctx, &store.Camera{
		ID: env.cam1, Name: "cam1", SourceType: "rtsp", SourceURL: "rtsp://example.invalid/s", Enabled: true,
	}))
	evAt := env.base.Add(30 * time.Second).UTC()
	require.NoError(t, env.api.Store.Events.Insert(ctx, &store.Event{
		ID: "ev-1", CameraID: env.cam1, TypeID: "doorbell", Source: "onvif", OccurredAt: evAt,
		ExpiresAt: time.Now().Add(time.Hour),
	}))

	var c defs.CaseDetail
	code, body := env.call(t, http.MethodPost, "/v1/cases", defs.CaseCreate{Title: "Doorbell", EventID: "ev-1"}, &c)
	require.Equal(t, http.StatusCreated, code, body)
	firstID := c.ID
	require.Len(t, c.Items, 1)
	require.Equal(t, defs.CaseItemEvent, c.Items[0].Kind)
	require.Equal(t, 1, c.Items[0].Position)
	require.Equal(t, "doorbell", c.Items[0].Event.Kind)
	require.Equal(t, "ethan", c.Items[0].AddedBy.Name)
	require.True(t, c.WindowStart.Equal(evAt.Add(-2*time.Minute)), "two minutes before")
	require.True(t, c.WindowEnd.Equal(evAt.Add(5*time.Minute)), "five minutes after")
	require.Equal(t, []string{env.cam1}, c.CameraIDs)
	require.Equal(t, 1, c.ItemCount)

	// A window given with the event wins.
	code, body = env.call(t, http.MethodPost, "/v1/cases", defs.CaseCreate{
		Title: "Doorbell, wider", EventID: "ev-1", WindowStart: env.at(0), WindowEnd: env.at(3600),
	}, &c)
	require.Equal(t, http.StatusCreated, code, body)
	require.True(t, c.WindowStart.Equal(*env.at(0)) && c.WindowEnd.Equal(*env.at(3600)))

	// The copy outlives the event.
	_, err := env.api.Store.DB.Exec(`DELETE FROM events WHERE id = 'ev-1'`)
	require.NoError(t, err)
	d := env.detail(t, c.ID)
	require.Equal(t, "ev-1", d.Items[0].Event.ID)

	acts := caseAudit(t, firstID, c.ID)
	require.Len(t, acts[auditActionCaseCreated], 2)
	require.Equal(t, "ev-1", acts[auditActionCaseCreated][0].Attributes["event_id"])
	require.Len(t, acts[auditActionCaseItemAdded], 2)
}

func TestCasePermissionsByRole(t *testing.T) {
	env := newCaseTestEnv(t)
	c := env.newCase(t, "Back gate")
	note := env.addItem(t, c.ID, defs.CaseItemCreate{Kind: defs.CaseItemNote, Text: "x"})
	title := "Renamed"
	base := "/v1/cases/" + c.ID

	type try struct {
		method, path string
		body         any
	}
	reads := []try{{http.MethodGet, "/v1/cases", nil}, {http.MethodGet, base, nil}}
	writes := []try{
		{http.MethodPost, "/v1/cases", defs.CaseCreate{Title: "Another"}},
		{http.MethodPatch, base, defs.CaseUpdate{Title: &title}},
		{http.MethodPatch, base + "/items/" + note.ID, defs.CaseItemUpdate{Caption: &title}},
		{http.MethodPut, base + "/items/order", defs.CaseItemOrder{IDs: []string{note.ID}}},
		{http.MethodPost, base + "/items", defs.CaseItemCreate{Kind: defs.CaseItemNote, Text: "y"}},
		{http.MethodDelete, base + "/items/" + note.ID, nil},
	}
	status := func(tr try) int {
		code, _ := env.call(t, tr.method, tr.path, tr.body, nil)
		return code
	}

	// A viewer reads and changes nothing.
	env.role = rbac.RoleViewer
	for _, tr := range reads {
		require.Equal(t, http.StatusOK, status(tr), tr.method+" "+tr.path)
	}
	for _, tr := range append(writes, try{http.MethodDelete, base, nil}) {
		require.Equal(t, http.StatusForbidden, status(tr), "viewer "+tr.method+" "+tr.path)
	}
	d := env.detail(t, c.ID)
	require.Equal(t, "Back gate", d.Title)
	require.Len(t, d.Items, 1)

	// The audit role sees logs, not investigations.
	env.role = rbac.RoleAudit
	for _, tr := range reads {
		require.Equal(t, http.StatusForbidden, status(tr), "audit "+tr.method+" "+tr.path)
	}

	// An operator builds a case but cannot delete it.
	env.role = rbac.RoleOperator
	require.Equal(t, http.StatusForbidden, status(try{http.MethodDelete, base, nil}))
	for _, tr := range reads {
		require.Equal(t, http.StatusOK, status(tr))
	}
	for _, tr := range writes[:5] {
		require.Less(t, status(tr), 300, "operator "+tr.method+" "+tr.path)
	}
	require.Equal(t, http.StatusNoContent, status(writes[5]))

	for _, role := range []rbac.Role{rbac.RoleAdmin, rbac.RoleOwner} {
		env.role = role
		extra := env.newCase(t, "To delete")
		require.Equal(t, http.StatusNoContent, status(try{http.MethodDelete, "/v1/cases/" + extra.ID, nil}), string(role))
	}
}

func TestCaseHoldsAtMostFiveHundredItems(t *testing.T) {
	env := newCaseTestEnv(t)
	c := env.newCase(t, "Busy")
	ctx := context.Background()
	for i := 0; i < caseMaxItems; i++ {
		require.NoError(t, env.api.Store.CaseItems.Append(ctx, &store.CaseItem{
			ID: fmt.Sprintf("n-%03d", i), CaseID: c.ID, Kind: string(defs.CaseItemNote),
			BodyJSON: `{"text":"x"}`, AddedByJSON: "{}",
		}, store.CaseItemAppend{}))
	}
	code, body := env.call(t, http.MethodPost, "/v1/cases/"+c.ID+"/items",
		defs.CaseItemCreate{Kind: defs.CaseItemNote, Text: "one too many"}, nil)
	require.Equal(t, http.StatusConflict, code, body)
	require.Contains(t, body, "500")
	require.Equal(t, caseMaxItems, env.detail(t, c.ID).ItemCount)
}

// The assistant adds through the same functions as the handlers, as
// itself: the item says so and the audit entry is the AI's.
func TestCaseItemsAddedByTheAssistant(t *testing.T) {
	env := newCaseTestEnv(t)
	ctx := context.Background()
	c := env.newCase(t, "Back gate")
	ai := caseCaller{
		Actor:         defs.CaseActor{Kind: defs.CaseActorAI, ID: "copilot:claude-opus-5-5", Name: "Copilot", OnBehalfOf: "ethan"},
		Role:          rbac.RoleOperator,
		SourceIP:      "192.0.2.7",
		CorrelationID: "turn-1",
	}

	item, err := env.api.addCaseItem(ctx, c.ID, defs.CaseItemCreate{
		Kind: defs.CaseItemClip, CameraID: env.cam1, From: env.at(0), To: env.at(30), Caption: "Van arrives",
	}, ai)
	require.NoError(t, err)
	require.Equal(t, ai.Actor, item.AddedBy)
	require.True(t, item.HasFootage)

	// The same rules apply, with messages the model can act on.
	_, err = env.api.addCaseItem(ctx, c.ID, defs.CaseItemCreate{Kind: defs.CaseItemClip, CameraID: env.cam1, From: env.at(30), To: env.at(0)}, ai)
	status, msg := caseErrorStatus(err)
	require.Equal(t, http.StatusBadRequest, status)
	require.Contains(t, msg, "start before")
	// It works for an operator, so it cannot take an audit excerpt.
	_, err = env.api.addCaseItem(ctx, c.ID, defs.CaseItemCreate{Kind: defs.CaseItemAuditExcerpt, AuditQuery: &defs.CaseAuditQuery{}}, ai)
	status, _ = caseErrorStatus(err)
	require.Equal(t, http.StatusForbidden, status)
	_, err = env.api.addCaseItem(ctx, uuid.NewString(), defs.CaseItemCreate{Kind: defs.CaseItemNote, Text: "x"}, ai)
	status, _ = caseErrorStatus(err)
	require.Equal(t, http.StatusNotFound, status)

	require.NoError(t, env.api.setCaseSummary(ctx, c.ID, "  A white van stopped at the gate.  ", ai))
	require.Error(t, env.api.setCaseSummary(ctx, c.ID, strings.Repeat("s", caseMaxSummaryLen+1), ai))
	require.ErrorIs(t, env.api.setCaseSummary(ctx, uuid.NewString(), "x", ai), store.ErrCaseNotFound)

	d, err := env.api.loadCaseDetail(ctx, c.ID)
	require.NoError(t, err)
	require.Equal(t, "A white van stopped at the gate.", d.Summary)
	require.Equal(t, &ai.Actor, d.SummaryBy)
	require.Len(t, d.Items, 1)
	require.Equal(t, defs.CaseActorAI, d.Items[0].AddedBy.Kind)
	_, err = env.api.loadCaseDetail(ctx, uuid.NewString())
	require.ErrorIs(t, err, store.ErrCaseNotFound)

	// What the export will cut from is what the case holds.
	segs, err := env.api.caseItemSegments(&d.Items[0])
	require.NoError(t, err)
	require.Len(t, segs, 1)
	require.Equal(t, env.segs[0], segs[0].path)
	require.True(t, IsRecordingSegmentHeld(env.segs[0]))
	require.Equal(t, recordingSegmentIDFor(env.cam1, env.segs[0]), segs[0].id)
	none, err := env.api.caseItemSegments(&defs.CaseItem{Kind: defs.CaseItemNote})
	require.NoError(t, err)
	require.Empty(t, none)

	acts := caseAudit(t, c.ID)
	require.Empty(t, acts[auditActionCaseItemAdded], "the assistant's additions are not written as a person's")
	updated := acts[auditActionAICaseUpdated]
	require.Len(t, updated, 2)
	for _, e := range updated {
		require.Equal(t, defs.AuditActorKindAI, e.ActorKind)
		require.Equal(t, "copilot:claude-opus-5-5", e.ActorID)
		require.Equal(t, "ethan", e.Attributes["on_behalf_of"])
		require.Equal(t, "turn-1", e.CorrelationID)
		require.Equal(t, c.ID, e.ResourceID)
		require.NotContains(t, fmt.Sprint(e.Attributes), "white van")
		require.NotContains(t, fmt.Sprint(e.Attributes), "Van arrives")
	}
	require.Equal(t, string(defs.CaseItemClip), updated[0].Attributes["item_kind"])
	require.Equal(t, item.ID, updated[0].Attributes["item_id"])
	require.Equal(t, "summary", updated[1].Attributes["change"])
}

// What a closed case says cannot be rewritten without reopening it,
// which is the step the audit log shows.
func TestCaseItemsOfAClosedCaseCannotBeEdited(t *testing.T) {
	env := newCaseTestEnv(t)
	c := env.newCase(t, "Back gate")
	note := env.addItem(t, c.ID, defs.CaseItemCreate{Kind: defs.CaseItemNote, Text: "The gate was shut at nine."})
	clip := env.addItem(t, c.ID, defs.CaseItemCreate{Kind: defs.CaseItemClip, CameraID: env.cam1, From: env.at(5), To: env.at(20), Caption: "Van arrives"})
	closed, open := defs.CaseStateClosed, defs.CaseStateOpen
	code, body := env.call(t, http.MethodPatch, "/v1/cases/"+c.ID, defs.CaseUpdate{State: &closed}, nil)
	require.Equal(t, http.StatusOK, code, body)

	text, caption := "The gate was open all night.", "Nothing to see"
	url := "/v1/cases/" + c.ID + "/items/"
	code, body = env.call(t, http.MethodPatch, url+note.ID, defs.CaseItemUpdate{Text: &text}, nil)
	require.Equal(t, http.StatusConflict, code, body)
	require.Contains(t, body, "Reopen")
	code, body = env.call(t, http.MethodPatch, url+clip.ID, defs.CaseItemUpdate{Caption: &caption}, nil)
	require.Equal(t, http.StatusConflict, code, body)
	d := env.detail(t, c.ID)
	require.Equal(t, "The gate was shut at nine.", d.Items[0].Text)
	require.Equal(t, "Van arrives", d.Items[1].Caption)
	require.Empty(t, caseAudit(t, c.ID)[auditActionCaseItemEdited])

	code, body = env.call(t, http.MethodPatch, "/v1/cases/"+c.ID, defs.CaseUpdate{State: &open}, nil)
	require.Equal(t, http.StatusOK, code, body)
	code, body = env.call(t, http.MethodPatch, url+note.ID, defs.CaseItemUpdate{Text: &text}, nil)
	require.Equal(t, http.StatusOK, code, body)
	edits := caseAudit(t, c.ID)[auditActionCaseItemEdited]
	require.Len(t, edits, 1)
	require.Equal(t, "text", edits[0].Attributes["field"])
	require.NotContains(t, fmt.Sprint(edits[0].Attributes), "open all night")
}

// PATCH changes what the request changes and nothing else: the client
// sends back the whole case as it loaded it.
func TestCasePatchLeavesWhatItDoesNotChange(t *testing.T) {
	env := newCaseTestEnv(t)
	ctx := context.Background()
	c := env.newCase(t, "Back gate")

	// A snapshot as the first footage opens a window around its
	// moment, and that window can be sent straight back.
	env.addItem(t, c.ID, defs.CaseItemCreate{Kind: defs.CaseItemSnapshot, CameraID: env.cam1, From: env.at(125)})
	d := env.detail(t, c.ID)
	require.True(t, d.WindowStart.Equal(*env.at(65)) && d.WindowEnd.Equal(*env.at(185)), "%v %v", d.WindowStart, d.WindowEnd)
	title := "Back gate, Tuesday"
	var got defs.CaseDetail
	code, body := env.call(t, http.MethodPatch, "/v1/cases/"+c.ID,
		defs.CaseUpdate{Title: &title, WindowStart: d.WindowStart, WindowEnd: d.WindowEnd}, &got)
	require.Equal(t, http.StatusOK, code, body)
	require.Equal(t, title, got.Title)

	// A case from before that fix can have a window with no length.
	// Renaming it must not be refused for a window it is not changing.
	_, err := env.api.Store.DB.ExecContext(ctx, `UPDATE cases SET window_start = ?, window_end = ? WHERE id = ?`,
		store.FormatTime(*env.at(125)), store.FormatTime(*env.at(125)), c.ID)
	require.NoError(t, err)
	title = "Back gate"
	code, body = env.call(t, http.MethodPatch, "/v1/cases/"+c.ID,
		defs.CaseUpdate{Title: &title, WindowStart: env.at(125), WindowEnd: env.at(125)}, &got)
	require.Equal(t, http.StatusOK, code, body)
	// Setting one is still refused.
	code, body = env.call(t, http.MethodPatch, "/v1/cases/"+c.ID,
		defs.CaseUpdate{WindowStart: env.at(130), WindowEnd: env.at(130)}, nil)
	require.Equal(t, http.StatusBadRequest, code, body)

	// A rename leaves the summary, the window and the state alone,
	// and does not rebuild or audit anything about the state.
	require.NoError(t, env.api.Store.Cases.SetSummary(ctx, c.ID, "A van came twice.", `{"kind":"ai","id":"copilot:x"}`))
	closed := defs.CaseStateClosed
	code, body = env.call(t, http.MethodPatch, "/v1/cases/"+c.ID, defs.CaseUpdate{State: &closed}, &got)
	require.Equal(t, http.StatusOK, code, body)
	require.False(t, IsRecordingSegmentHeld(env.segs[2]))
	title = "Renamed"
	code, body = env.call(t, http.MethodPatch, "/v1/cases/"+c.ID, defs.CaseUpdate{Title: &title}, &got)
	require.Equal(t, http.StatusOK, code, body)
	require.Equal(t, defs.CaseStateClosed, got.State)
	require.NotNil(t, got.ClosedAt)
	require.Equal(t, "A van came twice.", got.Summary)
	require.True(t, got.WindowStart.Equal(*env.at(125)))
	acts := caseAudit(t, c.ID)
	require.Len(t, acts[auditActionCaseClosed], 1)
	require.Empty(t, acts[auditActionCaseReopened])

	// The holds follow the state that was stored.
	open := defs.CaseStateOpen
	code, body = env.call(t, http.MethodPatch, "/v1/cases/"+c.ID, defs.CaseUpdate{Title: &title, State: &open}, &got)
	require.Equal(t, http.StatusOK, code, body)
	require.Nil(t, got.ClosedAt)
	require.True(t, IsRecordingSegmentHeld(env.segs[2]))
}

// autoCaller is auto investigations as the case code sees it.
func autoCaller() caseCaller {
	return caseCaller{
		Actor:         defs.CaseActor{Kind: defs.CaseActorAI, ID: "investigator:claude-opus-5-5", Name: "Auto investigations", OnBehalfOf: "auto"},
		CorrelationID: uuid.NewString(),
	}
}

// newAutoCase opens a case the way auto investigations do, with a
// clip that holds cam1's second and third segments.
func (e *caseTestEnv) newAutoCase(t *testing.T, title string, score int) defs.CaseDetail {
	t.Helper()
	ctx := context.Background()
	by := autoCaller()
	d, err := e.api.createCase(ctx, defs.CaseCreate{Title: title}, by, caseCreateOpts{
		Origin: defs.CaseOriginAuto, Score: score, Category: "person",
	})
	require.NoError(t, err)
	_, err = e.api.addCaseItem(ctx, d.ID, defs.CaseItemCreate{Kind: defs.CaseItemClip, CameraID: e.cam1, From: e.at(70), To: e.at(130)}, by)
	require.NoError(t, err)
	return e.detail(t, d.ID)
}

func (e *caseTestEnv) review(t *testing.T, caseID, decision string, out *defs.CaseDetail) (int, string) {
	t.Helper()
	body := defs.CaseReviewDecision{Decision: decision}
	if out == nil {
		// A nil *CaseDetail inside an `any` is not nil to call.
		return e.call(t, http.MethodPost, "/v1/cases/"+caseID+"/review", body, nil)
	}
	return e.call(t, http.MethodPost, "/v1/cases/"+caseID+"/review", body, out)
}

func (e *caseTestEnv) holdsClip() bool {
	return IsRecordingSegmentHeld(e.segs[1]) && IsRecordingSegmentHeld(e.segs[2])
}

func TestCaseCreatedByAutoInvestigations(t *testing.T) {
	env := newCaseTestEnv(t)

	// A person's case says so and has no review.
	mine := env.newCase(t, "By hand")
	require.Equal(t, defs.CaseOriginUser, mine.Origin)
	require.Empty(t, mine.Review)
	require.Nil(t, mine.ReviewedBy)
	require.Zero(t, mine.Score)

	d := env.newAutoCase(t, "Person at Gate, 1 Dec 22:04", 82)
	require.Equal(t, defs.CaseOriginAuto, d.Origin)
	require.Equal(t, defs.CaseReviewNeeded, d.Review, "an automatic case waits for review unless told otherwise")
	require.Equal(t, 82, d.Score)
	require.Equal(t, "person", d.Category)
	require.Equal(t, defs.CaseStateOpen, d.State)
	require.Equal(t, defs.CaseActorAI, d.OpenedBy.Kind)
	require.Equal(t, "Auto investigations", d.OpenedBy.Name)
	require.Nil(t, d.ReviewedBy)
	require.Nil(t, d.ReviewedAt)
	require.True(t, env.holdsClip(), "a case that needs review is open, so it holds its footage")

	// It is audited as the AI opening a case, not as a person.
	audit := caseAudit(t, d.ID)
	require.Empty(t, audit[auditActionCaseCreated])
	require.Len(t, audit[auditActionAICaseOpened], 1)
	opened := audit[auditActionAICaseOpened][0]
	require.Equal(t, defs.AuditActorKindAI, opened.ActorKind)
	require.Equal(t, "investigator:claude-opus-5-5", opened.ActorID)
	require.Equal(t, "auto", opened.Attributes["on_behalf_of"])
	require.Equal(t, "82", opened.Attributes["score"])
	require.Equal(t, "person", opened.Attributes["category"])

	// The list can show only what waits for review.
	var list defs.CaseList
	code, body := env.call(t, http.MethodGet, "/v1/cases?review=needs_review", nil, &list)
	require.Equal(t, http.StatusOK, code, body)
	require.Len(t, list.Items, 1)
	require.Equal(t, d.ID, list.Items[0].ID)
	require.Equal(t, 82, list.Items[0].Score)
	require.Equal(t, defs.CaseOriginAuto, list.Items[0].Origin)
	code, _ = env.call(t, http.MethodGet, "/v1/cases?review=needs_review&state=closed", nil, &list)
	require.Equal(t, http.StatusOK, code)
	require.Empty(t, list.Items)
	code, _ = env.call(t, http.MethodGet, "/v1/cases", nil, &list)
	require.Equal(t, http.StatusOK, code)
	require.Len(t, list.Items, 2)
	code, body = env.call(t, http.MethodGet, "/v1/cases?review=maybe", nil, nil)
	require.Equal(t, http.StatusBadRequest, code, body)

	// The same rules as a person's case apply to what the recorder sends.
	_, err := env.api.createCase(context.Background(), defs.CaseCreate{Title: " "}, autoCaller(), caseCreateOpts{Origin: defs.CaseOriginAuto})
	require.Error(t, err)
	_, err = env.api.createCase(context.Background(), defs.CaseCreate{Title: "x"}, autoCaller(), caseCreateOpts{Origin: defs.CaseOriginAuto, Score: 101})
	require.Error(t, err)
}

func TestCaseReviewConfirmAndDismiss(t *testing.T) {
	env := newCaseTestEnv(t)
	keep := env.newAutoCase(t, "Person at Gate", 82)

	// A viewer reads cases and reviews none.
	env.role = rbac.RoleViewer
	code, body := env.review(t, keep.ID, "confirm", nil)
	require.Equal(t, http.StatusForbidden, code, body)
	require.Equal(t, defs.CaseReviewNeeded, env.detail(t, keep.ID).Review)
	env.role = rbac.RoleOperator

	code, body = env.review(t, keep.ID, "maybe", nil)
	require.Equal(t, http.StatusBadRequest, code, body)
	code, body = env.review(t, "no-such-case", "confirm", nil)
	require.Equal(t, http.StatusNotFound, code, body)

	// Confirming keeps it as an ordinary open case, footage and all.
	var d defs.CaseDetail
	code, body = env.review(t, keep.ID, "confirm", &d)
	require.Equal(t, http.StatusOK, code, body)
	require.Equal(t, defs.CaseReviewConfirmed, d.Review)
	require.Equal(t, defs.CaseStateOpen, d.State)
	require.NotNil(t, d.ReviewedBy)
	require.Equal(t, "ethan", d.ReviewedBy.Name)
	require.Equal(t, defs.CaseActorUser, d.ReviewedBy.Kind)
	require.NotNil(t, d.ReviewedAt)
	require.WithinDuration(t, time.Now(), *d.ReviewedAt, time.Minute)
	require.Equal(t, fileSize(t, env.segs[1])+fileSize(t, env.segs[2]), d.HeldBytes)
	require.True(t, env.holdsClip(), "a confirmed case keeps its footage")

	// It has been reviewed: neither verdict is taken twice.
	for _, decision := range []string{"confirm", "dismiss"} {
		code, body = env.review(t, keep.ID, decision, nil)
		require.Equal(t, http.StatusConflict, code, body)
		require.Contains(t, body, "already been reviewed")
	}
	require.Equal(t, defs.CaseStateOpen, env.detail(t, keep.ID).State)
	require.True(t, env.holdsClip())

	// A case a person opened is not reviewed.
	mine := env.newCase(t, "By hand")
	code, body = env.review(t, mine.ID, "dismiss", nil)
	require.Equal(t, http.StatusConflict, code, body)
	require.Equal(t, defs.CaseStateOpen, env.detail(t, mine.ID).State)

	// Dismissing closes the case and lets the footage go. The first
	// case is closed too, so only this one decides the holds.
	closed, open := defs.CaseStateClosed, defs.CaseStateOpen
	code, body = env.call(t, http.MethodPatch, "/v1/cases/"+keep.ID, defs.CaseUpdate{State: &closed}, &d)
	require.Equal(t, http.StatusOK, code, body)
	require.Equal(t, defs.CaseReviewConfirmed, d.Review, "closing a reviewed case leaves its review")
	require.False(t, env.holdsClip())

	drop := env.newAutoCase(t, "Fox in the yard", 71)
	require.True(t, env.holdsClip())
	code, body = env.review(t, drop.ID, "dismiss", &d)
	require.Equal(t, http.StatusOK, code, body)
	require.Equal(t, defs.CaseReviewDismissed, d.Review)
	require.Equal(t, defs.CaseStateClosed, d.State)
	require.NotNil(t, d.ClosedAt)
	require.NotNil(t, d.ReviewedBy)
	require.Equal(t, "ethan", d.ReviewedBy.Name)
	require.Zero(t, d.HeldBytes)
	require.False(t, env.holdsClip(), "a dismissed case releases its footage")
	code, body = env.review(t, drop.ID, "confirm", nil)
	require.Equal(t, http.StatusConflict, code, body)

	// Reopening a dismissed case is a person saying it matters after
	// all: it is confirmed and holds what footage is still there.
	env.role = rbac.RoleAdmin
	code, body = env.call(t, http.MethodPatch, "/v1/cases/"+drop.ID, defs.CaseUpdate{State: &open}, &d)
	require.Equal(t, http.StatusOK, code, body)
	require.Equal(t, defs.CaseStateOpen, d.State)
	require.Equal(t, defs.CaseReviewConfirmed, d.Review)
	require.True(t, env.holdsClip())

	audit := caseAudit(t, keep.ID, drop.ID)
	require.Len(t, audit[auditActionCaseConfirmed], 1)
	require.Equal(t, keep.ID, audit[auditActionCaseConfirmed][0].ResourceID)
	require.Equal(t, "user-1", audit[auditActionCaseConfirmed][0].ActorID)
	require.Equal(t, defs.AuditActorKindLocalUser, audit[auditActionCaseConfirmed][0].ActorKind)
	require.Equal(t, "82", audit[auditActionCaseConfirmed][0].Attributes["score"])
	require.Len(t, audit[auditActionCaseDismissed], 1)
	require.Equal(t, drop.ID, audit[auditActionCaseDismissed][0].ResourceID)
	require.Len(t, audit[auditActionCaseClosed], 1, "only the plain close of the confirmed case")
	require.Len(t, audit[auditActionCaseReopened], 1)
	require.Equal(t, "confirmed", audit[auditActionCaseReopened][0].Attributes["review"])
}

func TestCaseClosedByHandWhileItNeedsReviewIsDismissed(t *testing.T) {
	env := newCaseTestEnv(t)
	c := env.newAutoCase(t, "Van at the gate", 77)
	closed := defs.CaseStateClosed
	var d defs.CaseDetail
	code, body := env.call(t, http.MethodPatch, "/v1/cases/"+c.ID, defs.CaseUpdate{State: &closed}, &d)
	require.Equal(t, http.StatusOK, code, body)
	// Nothing closed is left waiting for review.
	require.Equal(t, defs.CaseStateClosed, d.State)
	require.Equal(t, defs.CaseReviewDismissed, d.Review)
	require.NotNil(t, d.ReviewedBy)
	require.Equal(t, "ethan", d.ReviewedBy.Name)
	require.False(t, env.holdsClip())
	audit := caseAudit(t, c.ID)
	require.Len(t, audit[auditActionCaseDismissed], 1)
	require.Empty(t, audit[auditActionCaseClosed])

	// A rename of an automatic case is not a verdict.
	other := env.newAutoCase(t, "Person at the door", 90)
	title := "Courier at the door"
	code, body = env.call(t, http.MethodPatch, "/v1/cases/"+other.ID, defs.CaseUpdate{Title: &title}, &d)
	require.Equal(t, http.StatusOK, code, body)
	require.Equal(t, defs.CaseReviewNeeded, d.Review)
	require.Nil(t, d.ReviewedBy)
}

func TestCaseReviewsNobodyMadeExpire(t *testing.T) {
	env := newCaseTestEnv(t)
	ctx := context.Background()
	backdate := func(id string, days int) {
		t.Helper()
		_, err := env.api.Store.DB.ExecContext(ctx, `UPDATE cases SET created_at = ? WHERE id = ?`,
			store.FormatTime(time.Now().Add(-time.Duration(days)*24*time.Hour)), id)
		require.NoError(t, err)
	}
	old := env.newAutoCase(t, "Old and unseen", 80)
	backdate(old.ID, 15)
	oldConfirmed := env.newAutoCase(t, "Old and confirmed", 80)
	backdate(oldConfirmed.ID, 15)
	code, body := env.review(t, oldConfirmed.ID, "confirm", nil)
	require.Equal(t, http.StatusOK, code, body)
	recent := env.newAutoCase(t, "Recent", 80)
	backdate(recent.ID, 13)
	mine := env.newCase(t, "By hand, long ago")
	backdate(mine.ID, 60)

	cutoff := time.Now().Add(-14 * 24 * time.Hour)
	n, err := env.api.closeExpiredReviews(ctx, cutoff)
	require.NoError(t, err)
	require.Equal(t, 1, n)

	d := env.detail(t, old.ID)
	require.Equal(t, defs.CaseStateClosed, d.State)
	require.Equal(t, defs.CaseReviewExpired, d.Review)
	require.NotNil(t, d.ClosedAt)
	require.NotNil(t, d.ReviewedAt)
	require.Nil(t, d.ReviewedBy, "the recorder closed it, not a person")
	require.Zero(t, d.HeldBytes)
	for _, id := range []string{oldConfirmed.ID, recent.ID, mine.ID} {
		require.Equal(t, defs.CaseStateOpen, env.detail(t, id).State, id)
	}
	require.Equal(t, defs.CaseReviewNeeded, env.detail(t, recent.ID).Review)
	require.True(t, env.holdsClip(), "the cases still open hold the same footage")

	audit := caseAudit(t, old.ID)
	require.Len(t, audit[auditActionCaseClosed], 1)
	require.Equal(t, "review_expired", audit[auditActionCaseClosed][0].Attributes["reason"])
	require.Equal(t, defs.AuditActorKindSystem, audit[auditActionCaseClosed][0].ActorKind)

	// Running it again finds nothing to do.
	n, err = env.api.closeExpiredReviews(ctx, cutoff)
	require.NoError(t, err)
	require.Zero(t, n)

	// Once the other holders are closed, the expired case is seen to
	// hold nothing.
	closed, open := defs.CaseStateClosed, defs.CaseStateOpen
	for _, id := range []string{oldConfirmed.ID, recent.ID} {
		code, body = env.call(t, http.MethodPatch, "/v1/cases/"+id, defs.CaseUpdate{State: &closed}, nil)
		require.Equal(t, http.StatusOK, code, body)
	}
	require.False(t, env.holdsClip())

	// It cannot be reviewed any more, and the reply says what to do.
	code, body = env.review(t, old.ID, "confirm", nil)
	require.Equal(t, http.StatusConflict, code, body)
	require.Contains(t, body, "Reopen it")
	var re defs.CaseDetail
	code, body = env.call(t, http.MethodPatch, "/v1/cases/"+old.ID, defs.CaseUpdate{State: &open}, &re)
	require.Equal(t, http.StatusOK, code, body)
	require.Equal(t, defs.CaseReviewConfirmed, re.Review)
	require.NotNil(t, re.ReviewedBy)
	require.True(t, env.holdsClip())
}

func TestCaseAutoExtendInsteadOfDuplicate(t *testing.T) {
	env := newCaseTestEnv(t)
	ctx := context.Background()
	c := env.newAutoCase(t, "Person at Gate", 75)
	// The clip set the window to 1:10..2:10 after the first segment.
	find := func(fromSec, toSec float64, cams ...string) string {
		t.Helper()
		got, err := env.api.findAutoCaseToExtend(ctx, *env.at(fromSec), *env.at(toSec), cams)
		require.NoError(t, err)
		if got == nil {
			return ""
		}
		return got.ID
	}
	require.Equal(t, c.ID, find(120, 300, env.cam1))
	require.Equal(t, c.ID, find(0, 75, env.cam2, env.cam1))
	require.Empty(t, find(200, 300, env.cam1), "after the case's window")
	require.Empty(t, find(120, 300, env.cam2), "another camera")

	raised, err := env.api.raiseCaseScore(ctx, c.ID, 70, "animal")
	require.NoError(t, err)
	require.False(t, raised)
	raised, err = env.api.raiseCaseScore(ctx, c.ID, 91, "vehicle")
	require.NoError(t, err)
	require.True(t, raised)
	d := env.detail(t, c.ID)
	require.Equal(t, 91, d.Score)
	require.Equal(t, "vehicle", d.Category)

	// An audit anomaly joins the case of one seen a little earlier.
	got, err := env.api.findAutoCaseWithAuditIncident(ctx, time.Now().Add(-time.Hour))
	require.NoError(t, err)
	require.Nil(t, got)
	now := time.Now().UTC()
	require.NoError(t, env.api.Store.AIIncidents.Insert(ctx, &store.AIIncident{
		ID: "a1", Kind: store.AIIncidentKindAudit, State: store.AIIncidentCaseOpened, StartedAt: now, EndedAt: now, CaseID: c.ID,
	}))
	got, err = env.api.findAutoCaseWithAuditIncident(ctx, time.Now().Add(-time.Hour))
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, c.ID, got.ID)

	// Once reviewed it is a person's case; nothing more is added to it.
	code, body := env.review(t, c.ID, "confirm", nil)
	require.Equal(t, http.StatusOK, code, body)
	require.Empty(t, find(120, 300, env.cam1))
	got, err = env.api.findAutoCaseWithAuditIncident(ctx, time.Now().Add(-time.Hour))
	require.NoError(t, err)
	require.Nil(t, got)
}
