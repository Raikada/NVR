package footage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bluenviron/mediamtx/internal/conf"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/logger"
	"github.com/bluenviron/mediamtx/internal/recordstore"
	"github.com/bluenviron/mediamtx/internal/store"
)

// The segments of the tests start on the hour, in local time as the
// recorder names its files.
var day = time.Date(2026, 12, 1, 14, 0, 0, 0, time.Local)

type testLog struct {
	mu    sync.Mutex
	lines []string
}

func (l *testLog) Log(_ logger.Level, format string, args ...any) {
	l.mu.Lock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
	l.mu.Unlock()
}

func (l *testLog) has(part string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, line := range l.lines {
		if strings.Contains(line, part) {
			return true
		}
	}
	return false
}

type fixture struct {
	t     *testing.T
	dir   string // the recordings directory
	db    string
	st    *store.Store
	confs map[string]*conf.Path
	log   *testLog
	svc   *Service

	mu  sync.Mutex
	now time.Time
}

func newFixture(t *testing.T, cams ...string) *fixture {
	t.Helper()
	f := &fixture{
		t: t, dir: filepath.Join(t.TempDir(), "recordings"), db: filepath.Join(t.TempDir(), "recorder.db"),
		confs: map[string]*conf.Path{}, log: &testLog{}, now: day,
	}
	st, err := store.Open(f.db)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	f.st = st
	t.Cleanup(func() { _ = f.st.Close() })
	for _, name := range cams {
		f.confs[name] = &conf.Path{
			Name:                  name,
			RecordPath:            filepath.Join(f.dir, "%path/%Y-%m-%d_%H-%M-%S-%f"),
			RecordFormat:          conf.RecordFormatFMP4,
			RecordSegmentDuration: conf.Duration(time.Hour),
		}
		err := st.Cameras.Insert(context.Background(), &store.Camera{
			ID: "id-" + name, Name: name, SourceType: "rtsp", SourceURL: "rtsp://192.0.2.1/" + name, Enabled: true,
		})
		if err != nil {
			t.Fatalf("insert camera: %v", err)
		}
	}
	f.svc = f.service()
	return f
}

func (f *fixture) service() *Service {
	return New(Deps{
		Store:     f.st,
		PathConfs: func() map[string]*conf.Path { return f.confs },
		Log:       f.log,
		Now:       f.clock,
	})
}

func (f *fixture) clock() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

func (f *fixture) setNow(at time.Time) {
	f.mu.Lock()
	f.now = at
	f.mu.Unlock()
}

// segment writes a segment file that started at start and was last
// written at modified, and returns its path.
func (f *fixture) segment(cam string, start, modified time.Time) string {
	f.t.Helper()
	p := filepath.Join(f.dir, cam, start.Format("2006-01-02_15-04-05")+"-000000.mp4")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("footage"), 0o644); err != nil {
		f.t.Fatal(err)
	}
	if err := os.Chtimes(p, modified, modified); err != nil {
		f.t.Fatal(err)
	}
	return p
}

// writing marks a file as the one being written until the test ends.
func (f *fixture) writing(path string) {
	recordstore.RegisterCurrentSegment(path)
	f.t.Cleanup(func() { recordstore.UnregisterCurrentSegment(path) })
}

func (f *fixture) pass() {
	f.t.Helper()
	if err := f.svc.Pass(context.Background()); err != nil {
		f.t.Fatalf("pass: %v", err)
	}
}

func (f *fixture) record(path string) *store.FootageSegment {
	f.t.Helper()
	rec, err := f.st.Footage.GetByPath(context.Background(), path)
	if errors.Is(err, store.ErrFootageNotFound) {
		return nil
	}
	if err != nil {
		f.t.Fatalf("read record: %v", err)
	}
	return rec
}

func (f *fixture) mustRecord(path string) *store.FootageSegment {
	f.t.Helper()
	rec := f.record(path)
	if rec == nil {
		f.t.Fatalf("no record for %s", path)
	}
	return rec
}

func (f *fixture) event(cam, typeID string, at time.Time) {
	f.t.Helper()
	f.eventFrom(cam, typeID, "test", at)
}

// eventFrom stores an event with the source that made it.
func (f *fixture) eventFrom(cam, typeID, source string, at time.Time) {
	f.t.Helper()
	err := f.st.Events.Insert(context.Background(), &store.Event{
		ID: fmt.Sprintf("ev-%s-%s-%d", cam, typeID, at.UnixNano()), CameraID: "id-" + cam, TypeID: typeID,
		Source: source, OccurredAt: at, ExpiresAt: at.Add(30 * 24 * time.Hour),
	})
	if err != nil {
		f.t.Fatalf("insert event: %v", err)
	}
}

// watch reports pictures every 5 s over [from, to) with nothing in them.
func (f *fixture) watch(svc *Service, cam string, from, to time.Time) {
	for at := from; at.Before(to); at = at.Add(5 * time.Second) {
		svc.Observe("id-"+cam, at, false, nil)
	}
}

func person(id string, stationary bool) []defs.DetectedObject {
	return []defs.DetectedObject{{TrackID: id, Label: "person", Kind: "person", Score: 0.9, Stationary: stationary}}
}

func TestObserveBuckets(t *testing.T) {
	f := newFixture(t)
	s := f.svc
	at := day.Add(10 * time.Second)
	s.Observe("cam", at, false, nil)
	s.Observe("cam", at.Add(time.Second), true, nil)                 // motion: the peak for now
	s.Observe("cam", at.Add(2*time.Second), true, person("a", true)) // stationary: not counted
	s.Observe("cam", at.Add(3*time.Second), false, person("a", false))
	s.Observe("cam", at.Add(4*time.Second), true, person("a", false)) // the same track again
	s.Observe("cam", at.Add(5*time.Second), true, []defs.DetectedObject{
		{TrackID: "b", Label: "person", Kind: "person"},
		{TrackID: "c", Label: "truck", Kind: "vehicle", SeenSeconds: 12},
		{TrackID: "", Label: "car", Kind: "vehicle"}, // no track id: cannot be counted
	})
	s.Observe("cam", at.Add(70*time.Second), false, nil) // the next minute
	s.Observe("", at, true, nil)                         // no camera: ignored
	s.Observe("cam", time.Time{}, true, nil)             // no time: ignored
	for i := 0; i < 30; i++ {                            // more tracks than are kept
		s.Observe("other", at, true, person(fmt.Sprintf("t%d", i), false))
	}

	rows, _, _ := s.snapshot()
	byKey := map[string]store.FootageMinute{}
	for _, r := range rows {
		byKey[fmt.Sprintf("%s/%d", r.CameraID, r.Minute-minuteOf(day))] = r
	}
	if len(rows) != 3 {
		t.Fatalf("%d buckets, want 3: %+v", len(rows), rows)
	}
	m := byKey["cam/0"]
	if m.Samples != 6 || m.MotionSamples != 4 {
		t.Errorf("samples %d, motion %d; want 6 and 4", m.Samples, m.MotionSamples)
	}
	if !m.PeakAt.Equal(at.Add(3 * time.Second)) {
		t.Errorf("peak at %s, want the first picture with a moving object, %s", m.PeakAt, at.Add(3*time.Second))
	}
	if p := m.Objects["person"]; p.Kind != "person" || !sameStrings(p.IDs, []string{"a", "b"}) {
		t.Errorf("person = %+v", p)
	}
	if tr := m.Objects["truck"]; tr.Kind != "vehicle" || !sameStrings(tr.IDs, []string{"c"}) {
		t.Errorf("truck = %+v", tr)
	}
	if _, ok := m.Objects["car"]; ok {
		t.Errorf("an object with no track id was kept")
	}
	if next := byKey["cam/1"]; next.Samples != 1 || next.MotionSamples != 0 || !next.PeakAt.IsZero() || len(next.Objects) != 0 {
		t.Errorf("next minute = %+v", next)
	}
	if o := byKey["other/0"]; len(o.Objects["person"].IDs) != maxIDsPerLabel {
		t.Errorf("%d track ids kept, want %d", len(o.Objects["person"].IDs), maxIDsPerLabel)
	}
}

// A motion picture is the peak only until a picture with a moving
// object comes, even an earlier one.
func TestObservePeakPrefersObject(t *testing.T) {
	f := newFixture(t)
	at := day
	f.svc.Observe("cam", at.Add(2*time.Second), true, nil)
	f.svc.Observe("cam", at.Add(1*time.Second), true, nil) // earlier, arrived later
	rows, _, _ := f.svc.snapshot()
	if !rows[0].PeakAt.Equal(at.Add(time.Second)) {
		t.Errorf("peak at %s, want the earliest motion picture", rows[0].PeakAt)
	}
	f.svc.Observe("cam", at.Add(30*time.Second), false, person("a", false))
	f.svc.Observe("cam", at.Add(40*time.Second), true, nil)
	rows, _, _ = f.svc.snapshot()
	if !rows[0].PeakAt.Equal(at.Add(30 * time.Second)) {
		t.Errorf("peak at %s, want the picture with the person", rows[0].PeakAt)
	}
}

func TestPassRecordsWritingAndClosedSegments(t *testing.T) {
	f := newFixture(t, "front")
	closed := f.segment("front", day, day.Add(time.Hour))
	current := f.segment("front", day.Add(time.Hour), day.Add(time.Hour+30*time.Second))
	f.writing(current)

	// Detection watched all of both, with a person in the first.
	f.watch(f.svc, "front", day, day.Add(time.Hour+time.Minute+10*time.Second))
	f.svc.Observe("id-front", day.Add(20*time.Minute+7*time.Second), true, person("p1", false))
	f.event("front", "motion", day.Add(time.Hour+20*time.Second))

	// One minute after the first closed: not settled yet.
	f.setNow(day.Add(time.Hour + time.Minute))
	f.pass()
	rec := f.mustRecord(closed)
	if rec.Final {
		t.Errorf("the closed segment is final %s after its last write", time.Minute)
	}
	if rec.Class != store.FootageInteresting || rec.DescState != store.FootageDescNone {
		t.Errorf("closed, not settled: class %q, description state %q", rec.Class, rec.DescState)
	}
	cur := f.mustRecord(current)
	if cur.Final || cur.CameraID != "id-front" || !cur.StartedAt.Equal(day.Add(time.Hour)) || !cur.EndedAt.Equal(f.clock()) {
		t.Errorf("the record of the file being written = %+v", cur)
	}
	if cur.Class != store.FootageMotion || len(cur.Events) != 1 || cur.DescState != store.FootageDescNone {
		t.Errorf("being written: class %q, events %+v, state %q", cur.Class, cur.Events, cur.DescState)
	}
	// The running minute stays in memory; the minutes that are over do not.
	if rows, _, _ := f.svc.snapshot(); len(rows) != 1 || rows[0].Minute != minuteOf(f.clock()) {
		t.Errorf("%d buckets in memory after a pass, want only the running minute", len(rows))
	}

	// Two minutes after: final, and waiting for a description.
	f.setNow(day.Add(time.Hour + 2*time.Minute))
	f.pass()
	rec = f.mustRecord(closed)
	if !rec.Final || rec.Class != store.FootageInteresting || rec.DescState != store.FootageDescWanted {
		t.Errorf("settled: final %v, class %q, state %q", rec.Final, rec.Class, rec.DescState)
	}
	if rec.WatchedPct != 100 || rec.ActiveMinutes != 1 || rec.MotionPct != 2 || !rec.EndedAt.Equal(day.Add(time.Hour)) {
		t.Errorf("settled record = %+v", rec)
	}
	if len(rec.Objects) != 1 || rec.Objects[0] != (store.FootageCount{Label: "person", Kind: "person", Count: 1}) {
		t.Errorf("objects = %+v", rec.Objects)
	}
	if len(rec.Moments) != 1 || !rec.Moments[0].At.Equal(day.Add(20*time.Minute+7*time.Second)) || rec.Moments[0].What != "person" {
		t.Errorf("moments = %+v", rec.Moments)
	}
	if f.mustRecord(current).Final {
		t.Errorf("the file being written became final")
	}

	// A final record is not rewritten, whatever comes later.
	f.event("front", "doorbell", day.Add(30*time.Minute))
	f.setNow(day.Add(time.Hour + 5*time.Minute))
	f.pass()
	after := f.mustRecord(closed)
	if len(after.Events) != 0 || !after.UpdatedAt.Equal(rec.UpdatedAt) {
		t.Errorf("a final record was rewritten: %+v", after)
	}
}

// Only footage that is more than motion waits for a description. The
// class, which retention goes by, is what it always was.
func TestPassWantsDescriptionsOnlyForElevatedFootage(t *testing.T) {
	cams := []string{"quiet", "moved", "partly", "walker", "event", "spoken", "marked"}
	f := newFixture(t, cams...)
	paths := map[string]string{}
	for _, cam := range cams {
		paths[cam] = f.segment(cam, day, day.Add(time.Hour))
		if cam != "partly" {
			f.watch(f.svc, cam, day, day.Add(time.Hour+time.Minute))
		}
	}
	// Something moved, and detection made nothing of it.
	f.svc.Observe("id-moved", day.Add(30*time.Minute), true, nil)
	f.svc.Observe("id-moved", day.Add(30*time.Minute+time.Second), true, nil)
	f.event("moved", "motion", day.Add(30*time.Minute))
	// Half of it was watched, with movement and a motion event.
	f.watch(f.svc, "partly", day, day.Add(30*time.Minute))
	f.svc.Observe("id-partly", day.Add(10*time.Minute), true, nil)
	f.svc.Observe("id-partly", day.Add(10*time.Minute+time.Second), true, nil)
	f.event("partly", "motion", day.Add(10*time.Minute))
	// Detection followed a person.
	f.svc.Observe("id-walker", day.Add(20*time.Minute), true, person("p1", false))
	// The camera reported a person.
	f.event("event", "person", day.Add(10*time.Minute))
	// The assistant spoke through the camera, and nothing else happened.
	f.eventFrom("spoken", "talk", store.EventSourceAI, day.Add(10*time.Minute))
	// A person set a bookmark.
	f.eventFrom("marked", "bookmark", "user", day.Add(10*time.Minute))

	f.setNow(day.Add(time.Hour + 5*time.Minute))
	f.pass()
	for _, tc := range []struct {
		cam   string
		class store.FootageClass
		state string
	}{
		{"quiet", store.FootageQuiet, store.FootageDescNone},
		{"moved", store.FootageMotion, store.FootageDescNone},
		{"partly", store.FootageUnknown, store.FootageDescNone},
		{"walker", store.FootageInteresting, store.FootageDescWanted},
		{"event", store.FootageInteresting, store.FootageDescWanted},
		{"spoken", store.FootageInteresting, store.FootageDescNone},
		{"marked", store.FootageInteresting, store.FootageDescWanted},
	} {
		rec := f.mustRecord(paths[tc.cam])
		if !rec.Final || rec.Class != tc.class || rec.DescState != tc.state {
			t.Errorf("%s: final %v, class %q, state %q; want final, %q, %q",
				tc.cam, rec.Final, rec.Class, rec.DescState, tc.class, tc.state)
		}
	}
	if rec := f.mustRecord(paths["moved"]); rec.ActiveMinutes != 1 || len(rec.Events) != 1 {
		t.Errorf("moved: %d active minutes, events %+v; the record itself is as before", rec.ActiveMinutes, rec.Events)
	}
	if rec := f.mustRecord(paths["partly"]); rec.ActiveMinutes != 1 || rec.WatchedPct >= watchedEnough {
		t.Errorf("partly: %d active minutes, watched %d%%", rec.ActiveMinutes, rec.WatchedPct)
	}

	// Footage first seen more than a day after it ended is not queued.
	g := newFixture(t, "front")
	old := g.segment("front", day, day.Add(time.Hour))
	g.event("front", "person", day.Add(10*time.Minute))
	g.setNow(day.Add(26 * time.Hour))
	g.pass()
	if rec := g.mustRecord(old); !rec.Final || rec.Class != store.FootageInteresting || rec.DescState != store.FootageDescNone {
		t.Errorf("old: final %v, class %q, state %q", rec.Final, rec.Class, rec.DescState)
	}
}

// What detection saw before a restart is still in the record made after it.
func TestRestartKeepsMovement(t *testing.T) {
	f := newFixture(t, "front")
	path := f.segment("front", day, day.Add(30*time.Minute))
	f.writing(path)
	f.watch(f.svc, "front", day, day.Add(30*time.Minute))
	f.svc.Observe("id-front", day.Add(12*time.Minute), true, nil)
	f.svc.Observe("id-front", day.Add(12*time.Minute+time.Second), true, nil)
	f.setNow(day.Add(30 * time.Minute))
	f.pass()
	if rec := f.mustRecord(path); rec.Final || rec.Class != store.FootageMotion {
		t.Fatalf("before the restart: final %v, class %q", rec.Final, rec.Class)
	}

	// The recorder stops: the file is closed. It starts again with
	// nothing in memory and detection watches the rest of the hour.
	recordstore.UnregisterCurrentSegment(path)
	f.svc = f.service()
	f.watch(f.svc, "front", day.Add(30*time.Minute), day.Add(time.Hour))
	if err := os.Chtimes(path, day.Add(time.Hour), day.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	f.setNow(day.Add(time.Hour + 3*time.Minute))
	f.pass()
	rec := f.mustRecord(path)
	if !rec.Final || rec.Class != store.FootageMotion || rec.ActiveMinutes != 1 || rec.WatchedPct != 100 {
		t.Errorf("after the restart: final %v, class %q, active %d, watched %d%%",
			rec.Final, rec.Class, rec.ActiveMinutes, rec.WatchedPct)
	}
}

// Run writes the minutes it holds when the recorder stops.
func TestRunFlushesOnStop(t *testing.T) {
	f := newFixture(t, "front")
	f.svc.Observe("id-front", day.Add(5*time.Second), true, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		f.svc.Run(ctx)
		close(done)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return")
	}
	rows, err := f.st.Footage.Minutes(context.Background(), "id-front", minuteOf(day), minuteOf(day)+1)
	if err != nil || len(rows) != 1 || rows[0].Samples != 1 || rows[0].MotionSamples != 1 {
		t.Errorf("minutes after the stop = %+v (%v)", rows, err)
	}
}

// The stop function of Start returns only once the minutes are in the
// database, so the recorder can close the database right after it.
func TestStartStopWritesBeforeItReturns(t *testing.T) {
	f := newFixture(t, "front")
	stop := f.svc.Start()
	f.svc.Observe("id-front", day.Add(5*time.Second), true, nil)
	f.svc.Observe("id-front", day.Add(65*time.Second), false, nil)
	stop()
	// No waiting here: the rows must be there when stop has returned.
	rows, err := f.st.Footage.Minutes(context.Background(), "id-front", minuteOf(day), minuteOf(day)+2)
	if err != nil || len(rows) != 2 || rows[0].MotionSamples != 1 || rows[1].Samples != 1 {
		t.Fatalf("minutes when stop returned = %+v (%v)", rows, err)
	}
	// What the recorder does next: close the database. A second stop
	// must neither block nor write.
	if err := f.st.Close(); err != nil {
		t.Fatal(err)
	}
	stop()
}

// With local detection off nothing is ever called quiet.
func TestDetectionOffIsUnknown(t *testing.T) {
	f := newFixture(t, "front")
	plain := f.segment("front", day, day.Add(time.Hour))
	withEvent := f.segment("front", day.Add(time.Hour), day.Add(2*time.Hour))
	withMotion := f.segment("front", day.Add(2*time.Hour), day.Add(3*time.Hour))
	f.event("front", "doorbell", day.Add(90*time.Minute))
	f.event("front", "motion", day.Add(150*time.Minute))
	f.setNow(day.Add(3*time.Hour + 10*time.Minute))
	f.pass()
	for path, want := range map[string]store.FootageClass{
		plain: store.FootageUnknown, withEvent: store.FootageInteresting, withMotion: store.FootageUnknown,
	} {
		if rec := f.mustRecord(path); !rec.Final || rec.Class != want || rec.WatchedPct != 0 {
			t.Errorf("%s: final %v, class %q, watched %d%%; want %q", filepath.Base(path), rec.Final, rec.Class, rec.WatchedPct, want)
		}
	}
	removable, err := f.st.Footage.Removable(context.Background(), "id-front")
	if err != nil || len(removable) != 0 {
		t.Errorf("%d records could be removed early (%v), want none", len(removable), err)
	}
}

// A camera watched for only part of a segment is not called quiet either.
func TestPartlyWatchedIsUnknown(t *testing.T) {
	f := newFixture(t, "front")
	path := f.segment("front", day, day.Add(time.Hour))
	f.watch(f.svc, "front", day, day.Add(50*time.Minute))
	f.setNow(day.Add(time.Hour + 10*time.Minute))
	f.pass()
	if rec := f.mustRecord(path); rec.Class != store.FootageUnknown || rec.WatchedPct != 83 {
		t.Errorf("class %q, watched %d%%; want unknown, 83", rec.Class, rec.WatchedPct)
	}
}

func TestListingErrorLeavesRecordsAlone(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a directory whatever its mode")
	}
	f := newFixture(t, "front", "back")
	front := f.segment("front", day, day.Add(time.Hour))
	f.writing(front) // so its record is not final and would be rewritten
	back := f.segment("back", day, day.Add(time.Hour))
	f.setNow(day.Add(30 * time.Minute))
	f.pass()
	before := f.mustRecord(front)

	frontDir := filepath.Dir(front)
	if err := os.Chmod(frontDir, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(frontDir, 0o755) })
	back2 := f.segment("back", day.Add(time.Hour), day.Add(2*time.Hour))
	f.setNow(day.Add(2*time.Hour + 10*time.Minute))
	f.pass()

	after := f.mustRecord(front)
	if !after.EndedAt.Equal(before.EndedAt) || !after.UpdatedAt.Equal(before.UpdatedAt) {
		t.Errorf("the record of a camera that could not be listed changed: %+v", after)
	}
	if !f.log.has("front: the recordings could not be listed") {
		t.Errorf("the listing error was not logged: %v", f.log.lines)
	}
	if !f.mustRecord(back).Final || !f.mustRecord(back2).Final {
		t.Errorf("the other camera was not summed up")
	}
}

func TestTidy(t *testing.T) {
	f := newFixture(t, "front", "back")
	a := f.segment("front", day, day.Add(time.Hour))
	b := f.segment("front", day.Add(time.Hour), day.Add(2*time.Hour))
	c := f.segment("back", day, day.Add(time.Hour))
	f.setNow(day.Add(3 * time.Hour))
	f.pass()
	if f.record(a) == nil || f.record(b) == nil || f.record(c) == nil {
		t.Fatal("records missing after the first pass")
	}

	// One file of a camera is removed: its record goes. Another
	// camera's whole directory is gone (a volume that is not mounted
	// looks like this): nothing of it is removed.
	if err := os.Remove(a); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Dir(c)); err != nil {
		t.Fatal(err)
	}
	f.setNow(day.Add(3*time.Hour + time.Minute))
	f.pass()
	if f.record(a) != nil {
		t.Errorf("the record of a removed file is still there")
	}
	if f.record(b) == nil {
		t.Errorf("the record of a file that is still there was removed")
	}
	if f.record(c) == nil {
		t.Errorf("a record was removed although the camera's directory is gone")
	}

	// The last file of the camera goes too: with nothing listed,
	// nothing is tidied.
	if err := os.Remove(b); err != nil {
		t.Fatal(err)
	}
	f.setNow(day.Add(3*time.Hour + 2*time.Minute))
	f.pass()
	if f.record(b) == nil {
		t.Errorf("a record was removed although the camera lists no segment")
	}
}

func TestTidyOldRows(t *testing.T) {
	f := newFixture(t, "front")
	path := f.segment("front", day, day.Add(time.Hour))
	f.watch(f.svc, "front", day, day.Add(time.Hour))
	f.setNow(day.Add(2 * time.Hour))
	f.pass()
	ctx := context.Background()
	if rows, _ := f.st.Footage.Minutes(ctx, "id-front", 0, 1<<40); len(rows) != 60 {
		t.Fatalf("%d minutes written, want 60", len(rows))
	}
	f.setNow(day.Add(time.Hour + minutesKeep + time.Minute))
	f.pass()
	if rows, _ := f.st.Footage.Minutes(ctx, "id-front", 0, 1<<40); len(rows) != 0 {
		t.Errorf("%d minutes left after two days", len(rows))
	}
	if f.record(path) == nil {
		t.Fatal("the record went with the minutes")
	}
	// The file is long gone from the listing's point of view only when
	// its record is older than the records are kept.
	f.setNow(day.Add(recordsKeep + 2*time.Hour))
	f.pass()
	if f.record(path) != nil {
		t.Errorf("a record older than %s is still there", recordsKeep)
	}
}

// A camera with no path conf, and a path table that is empty, are left alone.
func TestNoPathConf(t *testing.T) {
	f := newFixture(t, "front")
	path := f.segment("front", day, day.Add(time.Hour))
	f.confs = map[string]*conf.Path{}
	f.setNow(day.Add(2 * time.Hour))
	f.pass()
	if f.record(path) != nil {
		t.Errorf("a record was written for a camera with no path conf")
	}
}

// While the database cannot be written the minutes stay in memory, up
// to a limit; footage whose minutes were dropped is never called empty.
func TestDatabaseDownKeepsMinutesAndNeverSaysQuiet(t *testing.T) {
	f := newFixture(t, "front")
	path := f.segment("front", day, day.Add(4*time.Hour))
	f.watch(f.svc, "front", day, day.Add(10*time.Minute))
	_ = f.st.Close()
	f.setNow(day.Add(10 * time.Minute))
	if err := f.svc.Pass(context.Background()); err == nil {
		t.Fatal("a pass with the database closed returned no error")
	}
	if rows, _, _ := f.svc.snapshot(); len(rows) != 10 {
		t.Fatalf("%d buckets in memory after a failed write, want 10", len(rows))
	}

	// Four hours of pictures with the database down: the oldest go.
	f.watch(f.svc, "front", day.Add(10*time.Minute), day.Add(4*time.Hour))
	if rows, _, _ := f.svc.snapshot(); len(rows) != maxBufferedMinutes {
		t.Fatalf("%d buckets in memory, want %d", len(rows), maxBufferedMinutes)
	}
	f.svc.mu.Lock()
	f.svc.dropped = 60 // snapshot above took the count; put it back for the log line
	f.svc.mu.Unlock()

	// The database is back. 180 of 240 minutes are known (75%), and
	// even were it more, the segment has lost minutes.
	st, err := store.Open(f.db)
	if err != nil {
		t.Fatal(err)
	}
	f.st = st
	f.svc.d.Store = st
	f.setNow(day.Add(4*time.Hour + 5*time.Minute))
	f.pass()
	if !f.log.has("60 minutes of what detection saw were dropped") {
		t.Errorf("the dropped minutes were not logged: %v", f.log.lines)
	}
	if rec := f.mustRecord(path); rec.Class != store.FootageUnknown || !rec.Final {
		t.Errorf("class %q, final %v; want unknown and final", rec.Class, rec.Final)
	}
	if !f.svc.lostIn("id-front", minuteOf(day), minuteOf(day)+60) || f.svc.lostIn("id-front", minuteOf(day)+60, minuteOf(day)+240) {
		t.Errorf("the lost minutes are not the first hour: %+v", f.svc.lost)
	}

	// A short segment inside the lost hour that would pass for watched
	// is unknown as well.
	g := newFixture(t, "front")
	short := g.segment("front", day, day.Add(20*time.Minute))
	g.watch(g.svc, "front", day, day.Add(20*time.Minute))
	g.svc.mu.Lock()
	g.svc.lost["id-front"] = lostRange{minuteOf(day) + 3, minuteOf(day) + 3}
	delete(g.svc.buckets["id-front"], minuteOf(day)+3)
	g.svc.mu.Unlock()
	g.setNow(day.Add(30 * time.Minute))
	g.pass()
	if rec := g.mustRecord(short); rec.WatchedPct != 95 || rec.Class != store.FootageUnknown {
		t.Errorf("watched %d%%, class %q; want 95 and unknown", rec.WatchedPct, rec.Class)
	}
}

func TestPassWithoutStore(t *testing.T) {
	s := New(Deps{})
	s.Observe("cam", time.Now(), true, nil)
	if err := s.Pass(context.Background()); err == nil {
		t.Error("a pass with no store returned no error")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s.Run(ctx) // returns, and does not panic on the flush
}

// Observe from several goroutines while passes run (for -race).
func TestObserveWhilePassing(t *testing.T) {
	f := newFixture(t, "front", "back")
	f.writing(f.segment("front", day, day))
	f.writing(f.segment("back", day, day))
	f.setNow(day.Add(5 * time.Minute))

	var wg sync.WaitGroup
	stop := make(chan struct{})
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			cam := []string{"id-front", "id-back"}[g%2]
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				at := day.Add(time.Duration(i%600) * time.Second)
				f.svc.Observe(cam, at, i%3 == 0, person(fmt.Sprintf("g%d-%d", g, i%40), i%5 == 0))
			}
		}(g)
	}
	for i := 0; i < 15; i++ {
		f.setNow(day.Add(time.Duration(5+i) * time.Minute))
		if err := f.svc.Pass(context.Background()); err != nil {
			t.Errorf("pass %d: %v", i, err)
		}
	}
	close(stop)
	wg.Wait()
	f.pass()
	for _, cam := range []string{"front", "back"} {
		recs, err := f.st.Footage.Indexed(context.Background(), "id-"+cam)
		if err != nil || len(recs) != 1 {
			t.Fatalf("%s: %d records (%v), want 1", cam, len(recs), err)
		}
		for path := range recs {
			if rec := f.mustRecord(path); rec.Class != store.FootageInteresting || rec.Final {
				t.Errorf("%s: class %q, final %v", cam, rec.Class, rec.Final)
			}
		}
	}
}

func car(id string, x float64, seen int, stationary bool) []defs.DetectedObject {
	return []defs.DetectedObject{{
		TrackID: id, Label: "car", Kind: "vehicle", Score: 0.9,
		Box: [4]float64{x, 0.4, 0.2, 0.2}, Stationary: stationary, SeenSeconds: seen,
	}}
}

// A parked car gets a new track whenever detection starts again or
// loses and finds it. Such a track is not a moving object: only one
// that leaves its first place, or is followed for ten seconds without
// coming to rest, is.
func TestObserveParkedCarWithNewTrack(t *testing.T) {
	objectsOf := func(s *Service) map[string]store.FootageMinuteObject {
		rows, _, _ := s.snapshot()
		out := map[string]store.FootageMinuteObject{}
		for _, r := range rows {
			for label, o := range r.Objects {
				out[label] = o
			}
		}
		return out
	}

	// Parked: found again while a branch moves, then at rest.
	f := newFixture(t)
	for i := 0; i < 9; i++ {
		f.svc.Observe("cam", day.Add(time.Duration(i)*time.Second), true, car("c1", 0.3+0.001*float64(i%2), i, false))
	}
	f.svc.Observe("cam", day.Add(10*time.Second), true, car("c1", 0.3, 10, true))
	// Lost and found again under a new id, then lost for good.
	f.svc.Observe("cam", day.Add(50*time.Second), true, car("c2", 0.3, 0, false))
	f.svc.Observe("cam", day.Add(51*time.Second), true, car("c2", 0.3, 1, false))
	f.svc.Observe("cam", day.Add(90*time.Second), true, nil)
	if got := objectsOf(f.svc); len(got) != 0 {
		t.Errorf("a parked car with a new track was counted as moving: %+v", got)
	}
	if len(f.svc.young) != 0 {
		t.Errorf("first places kept for tracks that are gone: %+v", f.svc.young)
	}

	// Driving through: it leaves its first place within seconds.
	f = newFixture(t)
	f.svc.Observe("cam", day, true, car("d1", 0.1, 0, false))
	f.svc.Observe("cam", day.Add(time.Second), true, car("d1", 0.12, 1, false))
	if got := objectsOf(f.svc); len(got) != 0 {
		t.Errorf("counted before it left its first place: %+v", got)
	}
	f.svc.Observe("cam", day.Add(2*time.Second), true, car("d1", 0.4, 2, false))
	if got := objectsOf(f.svc); !sameStrings(got["car"].IDs, []string{"d1"}) {
		t.Errorf("a car that drove through was not counted: %+v", got)
	}
	rows, _, _ := f.svc.snapshot()
	if !rows[0].PeakAt.Equal(day.Add(2 * time.Second)) {
		t.Errorf("peak at %s, want the picture it was first counted in", rows[0].PeakAt)
	}

	// Followed for ten seconds and still not at rest: it moves.
	f = newFixture(t)
	f.svc.Observe("cam", day, true, car("e1", 0.3, 9, false))
	f.svc.Observe("cam", day.Add(time.Second), true, car("e1", 0.3, 10, false))
	if got := objectsOf(f.svc); !sameStrings(got["car"].IDs, []string{"e1"}) {
		t.Errorf("a car followed for ten seconds without resting was not counted: %+v", got)
	}

	// A person is counted at once, however new the track.
	f = newFixture(t)
	f.svc.Observe("cam", day, false, person("p", false))
	if got := objectsOf(f.svc); !sameStrings(got["person"].IDs, []string{"p"}) {
		t.Errorf("a person with a new track was not counted: %+v", got)
	}

	// The first places of a camera that sends nothing more are dropped.
	f = newFixture(t)
	f.svc.Observe("cam", day, true, car("g1", 0.3, 0, false))
	f.svc.forgetFirstSeen(day.Add(firstSeenKeep + time.Second))
	if len(f.svc.young) != 0 {
		t.Errorf("first places kept: %+v", f.svc.young)
	}
}

// A camera with useAbsoluteTimestamp names its files by its own clock,
// which need not be the recorder's, so its footage is never called
// quiet or motion.
func TestAbsoluteTimestampIsUnknown(t *testing.T) {
	f := newFixture(t, "front", "back")
	f.confs["front"].UseAbsoluteTimestamp = true
	front := f.segment("front", day, day.Add(time.Hour))
	frontEvent := f.segment("front", day.Add(time.Hour), day.Add(2*time.Hour))
	frontNow := f.segment("front", day.Add(2*time.Hour), day.Add(2*time.Hour+time.Minute))
	f.writing(frontNow)
	back := f.segment("back", day, day.Add(time.Hour))
	f.watch(f.svc, "front", day, day.Add(2*time.Hour+10*time.Minute))
	f.watch(f.svc, "back", day, day.Add(2*time.Hour+10*time.Minute))
	f.event("front", "doorbell", day.Add(90*time.Minute))
	f.setNow(day.Add(2*time.Hour + 10*time.Minute))
	f.pass()
	for path, want := range map[string]store.FootageClass{
		front: store.FootageUnknown, frontEvent: store.FootageInteresting, frontNow: store.FootageUnknown,
		back: store.FootageQuiet,
	} {
		if rec := f.mustRecord(path); rec.Class != want {
			t.Errorf("%s: class %q, want %q", path, rec.Class, want)
		}
	}
}

// When the three clocks disagree about a file (its name, its last
// write, the next file's name) nothing is said about what is in it.
func TestUnbelievedSpanIsUnknown(t *testing.T) {
	f := newFixture(t, "ahead", "repeat", "back", "fine")
	watchAll := func(cam string) { f.watch(f.svc, cam, day.Add(-30*time.Minute), day.Add(2*time.Hour+15*time.Minute)) }

	// The camera's clock was an hour ahead: the file is closed at the
	// time in its name.
	ahead := f.segment("ahead", day, day.Add(2*time.Second))
	watchAll("ahead")

	// An hour repeated when summer time ended: two files with the same
	// name but for the microseconds, each an hour long.
	first := f.segment("repeat", day, day.Add(time.Hour))
	second := filepath.Join(filepath.Dir(first), day.Format("2006-01-02_15-04-05")+"-000250.mp4")
	if err := os.WriteFile(second, []byte("footage"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(second, day.Add(2*time.Hour), day.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	after := f.segment("repeat", day.Add(2*time.Hour), day.Add(2*time.Hour+10*time.Minute))
	watchAll("repeat")

	// The clock was set back half an hour and recording began again:
	// the earlier file's name falls inside the later file.
	later := f.segment("back", day.Add(-30*time.Minute), day.Add(30*time.Minute))
	earlier := f.segment("back", day, day.Add(3*time.Second))
	watchAll("back")

	fine := f.segment("fine", day, day.Add(time.Hour))
	fineNext := f.segment("fine", day.Add(time.Hour-time.Second), day.Add(2*time.Hour-time.Second))
	watchAll("fine")

	f.setNow(day.Add(4 * time.Hour))
	f.pass()
	for path, want := range map[string]store.FootageClass{
		ahead: store.FootageUnknown,
		first: store.FootageUnknown, second: store.FootageUnknown, after: store.FootageQuiet,
		later: store.FootageUnknown, earlier: store.FootageUnknown,
		fine: store.FootageQuiet, fineNext: store.FootageQuiet,
	} {
		rec := f.mustRecord(path)
		if !rec.Final || rec.Class != want {
			t.Errorf("%s: final %v, class %q, want final %q", path, rec.Final, rec.Class, want)
		}
	}
}
