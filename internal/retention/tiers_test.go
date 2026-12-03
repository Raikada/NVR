package retention

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bluenviron/mediamtx/internal/conf"
	"github.com/bluenviron/mediamtx/internal/logger"
	"github.com/bluenviron/mediamtx/internal/recordstore"
	"github.com/bluenviron/mediamtx/internal/store"
)

const (
	tierDay     = 24 * time.Hour
	tierSegSize = 4096
)

type tierLog struct {
	mu    sync.Mutex
	lines []string
}

func (l *tierLog) Log(_ logger.Level, format string, args ...any) {
	l.mu.Lock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
	l.mu.Unlock()
}

func (l *tierLog) has(part string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, line := range l.lines {
		if strings.Contains(line, part) {
			return true
		}
	}
	return false
}

// tierFixture is a recorder database and a recordings directory with
// one camera, "front", under the default policy (14 days).
type tierFixture struct {
	t       *testing.T
	dir     string
	st      *store.Store
	confs   map[string]*conf.Path
	now     time.Time
	enabled bool
	pinned  map[string]bool
	reports []TierResult
	log     *tierLog
}

func newTierFixture(t *testing.T) *tierFixture {
	t.Helper()
	f := &tierFixture{
		t:   t,
		dir: filepath.Join(t.TempDir(), "recordings"),
		st:  openStore(t),
		// On the hour, in local time as the recorder names its files.
		now:     time.Date(2026, 12, 1, 12, 0, 0, 0, time.Local),
		enabled: true,
		pinned:  map[string]bool{},
		confs:   map[string]*conf.Path{},
		log:     &tierLog{},
	}
	f.camera("front", true)
	return f
}

func (f *tierFixture) camera(name string, enabled bool) {
	f.t.Helper()
	f.confs[name] = &conf.Path{
		Name:                  name,
		RecordPath:            filepath.Join(f.dir, "%path/%Y-%m-%d_%H-%M-%S-%f"),
		RecordFormat:          conf.RecordFormatFMP4,
		RecordSegmentDuration: conf.Duration(time.Hour),
	}
	err := f.st.Cameras.Insert(context.Background(), &store.Camera{
		ID: "id-" + name, Name: name, SourceType: "rtsp", SourceURL: "rtsp://192.0.2.1/" + name, Enabled: enabled,
	})
	if err != nil {
		f.t.Fatalf("insert camera: %v", err)
	}
}

// retention sets how long the default policy keeps footage.
func (f *tierFixture) retention(d time.Duration) {
	f.t.Helper()
	ctx := context.Background()
	pol, err := f.st.RecordingPolicies.GetByID(ctx, "policy_default")
	if err != nil {
		f.t.Fatalf("read policy: %v", err)
	}
	pol.RetentionDurationSeconds = int64(d / time.Second)
	if err := f.st.RecordingPolicies.Update(ctx, pol); err != nil {
		f.t.Fatalf("update policy: %v", err)
	}
}

func (f *tierFixture) sweeper() *TierSweeper {
	return &TierSweeper{
		Cameras:   f.st.Cameras,
		Policies:  f.st.RecordingPolicies,
		Footage:   f.st.Footage,
		PathConfs: func() map[string]*conf.Path { return f.confs },
		Enabled:   func(context.Context) bool { return f.enabled },
		Pinned:    func(p string) bool { return f.pinned[p] },
		Report:    func(_ context.Context, r TierResult) { f.reports = append(f.reports, r) },
		Logger:    f.log,
		Now:       func() time.Time { return f.now },
	}
}

func (f *tierFixture) sweep() {
	f.t.Helper()
	if err := f.sweeper().Sweep(context.Background()); err != nil {
		f.t.Fatalf("sweep: %v", err)
	}
}

// file writes a one-hour segment file of cam that ended age ago and
// returns its path and its start.
func (f *tierFixture) file(cam string, age time.Duration) (string, time.Time) {
	f.t.Helper()
	start := f.now.Add(-age - time.Hour)
	p := filepath.Join(f.dir, cam, start.Format("2006-01-02_15-04-05")+"-000000.mp4")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(p, make([]byte, tierSegSize), 0o644); err != nil {
		f.t.Fatal(err)
	}
	return p, start
}

// record writes the footage record of a one-hour segment.
func (f *tierFixture) record(cam, path string, start time.Time, class store.FootageClass, final bool) {
	f.t.Helper()
	err := f.st.Footage.Upsert(context.Background(), &store.FootageSegment{
		CameraID: "id-" + cam, Path: path, StartedAt: start, EndedAt: start.Add(time.Hour),
		Final: final, WatchedPct: 100, Class: class,
	}, false)
	if err != nil {
		f.t.Fatalf("write record: %v", err)
	}
}

// seg writes a segment file that ended age ago and its final record.
func (f *tierFixture) seg(cam string, age time.Duration, class store.FootageClass) string {
	f.t.Helper()
	p, start := f.file(cam, age)
	f.record(cam, p, start, class, true)
	return p
}

func (f *tierFixture) hasRecord(path string) bool {
	f.t.Helper()
	_, err := f.st.Footage.GetByPath(context.Background(), path)
	if errors.Is(err, store.ErrFootageNotFound) {
		return false
	}
	if err != nil {
		f.t.Fatalf("read record: %v", err)
	}
	return true
}

func (f *tierFixture) exec(query string, args ...any) {
	f.t.Helper()
	err := f.st.WithTx(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec(query, args...)
		return err
	})
	if err != nil {
		f.t.Fatalf("%s: %v", query, err)
	}
}

// mustStay sweeps and fails when the file is gone or something was reported.
func (f *tierFixture) mustStay(path, why string) {
	f.t.Helper()
	f.sweep()
	if !exists(path) {
		f.t.Errorf("%s: the segment was removed", why)
	}
	if len(f.reports) != 0 {
		f.t.Errorf("%s: a removal was reported: %+v", why, f.reports)
	}
}

func TestTierKeep(t *testing.T) {
	d, h := tierDay, time.Hour
	for _, c := range []struct {
		retention, quiet, motion time.Duration
	}{
		{14 * d, 3*d + 12*h, 7 * d},
		{30 * d, 7*d + 12*h, 15 * d},
		{3 * d, 1 * d, 2 * d},
		{2 * d, 1 * d, 2 * d},
		{1 * d, 1 * d, 1 * d},
		{12 * h, 12 * h, 12 * h},
		{0, 0, 0},
		{8 * d, 2 * d, 4 * d},
		{5 * d, 30 * h, 60 * h},
	} {
		quiet, motion := TierKeep(c.retention)
		if quiet != c.quiet || motion != c.motion {
			t.Errorf("TierKeep(%s) = %s, %s; want %s, %s", c.retention, quiet, motion, c.quiet, c.motion)
		}
		if quiet > c.retention || motion > c.retention {
			t.Errorf("TierKeep(%s) keeps longer than the policy: %s, %s", c.retention, quiet, motion)
		}
	}
}

func TestTierSweeperNameAndInterval(t *testing.T) {
	s := &TierSweeper{}
	if s.Name() != "tiers" || s.Interval() != 30*time.Minute {
		t.Errorf("name %q, interval %s", s.Name(), s.Interval())
	}
	s.Every = time.Minute
	if s.Interval() != time.Minute {
		t.Errorf("interval %s, want the one set", s.Interval())
	}
	var _ Sweeper = s
}

func TestTiers_SwitchOffRemovesNothing(t *testing.T) {
	f := newTierFixture(t)
	quiet := f.seg("front", 13*tierDay, store.FootageQuiet)
	motion := f.seg("front", 12*tierDay, store.FootageMotion)
	f.enabled = false
	f.sweep()
	if !exists(quiet) || !exists(motion) {
		t.Errorf("with the switch off: quiet there %v, motion there %v", exists(quiet), exists(motion))
	}
	if !f.hasRecord(quiet) || !f.hasRecord(motion) || len(f.reports) != 0 {
		t.Errorf("with the switch off the records or the report changed: %+v", f.reports)
	}
}

func TestTiers_RemovesQuietAndMotionPastTheirTier(t *testing.T) {
	f := newTierFixture(t) // 14 days: quiet 3.5 days, motion 7 days
	quiet4 := f.seg("front", 4*tierDay, store.FootageQuiet)
	quiet3 := f.seg("front", 3*tierDay, store.FootageQuiet)
	motion8 := f.seg("front", 8*tierDay, store.FootageMotion)
	motion6 := f.seg("front", 6*tierDay, store.FootageMotion)
	interesting := f.seg("front", 13*tierDay, store.FootageInteresting)
	unknown := f.seg("front", 13*tierDay+2*time.Hour, store.FootageUnknown)
	// Exactly at the tier: the end is 3.5 days back.
	quietEdge := f.seg("front", 3*tierDay+12*time.Hour, store.FootageQuiet)
	// One hour short of it.
	quietShort := f.seg("front", 3*tierDay+11*time.Hour, store.FootageQuiet)

	f.sweep()

	for name, p := range map[string]string{"quiet of 4 days": quiet4, "motion of 8 days": motion8, "quiet at the tier": quietEdge} {
		if exists(p) {
			t.Errorf("%s is still there", name)
		}
		if f.hasRecord(p) {
			t.Errorf("%s: the record of the removed segment is still there", name)
		}
	}
	for name, p := range map[string]string{
		"quiet of 3 days": quiet3, "motion of 6 days": motion6, "interesting of 13 days": interesting,
		"unknown of 13 days": unknown, "quiet an hour short of the tier": quietShort,
	} {
		if !exists(p) {
			t.Errorf("%s was removed", name)
		}
		if !f.hasRecord(p) {
			t.Errorf("%s: the record is gone", name)
		}
	}
	want := TierResult{QuietRemoved: 2, MotionRemoved: 1, BytesFreed: 3 * tierSegSize}
	if len(f.reports) != 1 || f.reports[0] != want {
		t.Errorf("reports = %+v, want one of %+v", f.reports, want)
	}
	line := "[retention.tiers] front: removed 2 segments with nothing in them and 1 with only movement (kept 3d12h and 7d of 14d)"
	if !f.log.has(line) {
		t.Errorf("log lines %q, want %q", f.log.lines, line)
	}

	// A second pass has nothing left to take and reports nothing.
	f.sweep()
	if len(f.reports) != 1 || !exists(quiet3) || !exists(motion6) {
		t.Errorf("the second pass removed or reported something: %+v", f.reports)
	}
}

func TestTiers_StaysWithNoRecord(t *testing.T) {
	f := newTierFixture(t)
	p, _ := f.file("front", 13*tierDay)
	f.mustStay(p, "no record")
}

func TestTiers_StaysWhenRecordIsNotFinal(t *testing.T) {
	f := newTierFixture(t)
	p, start := f.file("front", 13*tierDay)
	f.record("front", p, start, store.FootageQuiet, false)
	f.mustStay(p, "record not final")
}

func TestTiers_StaysWhenClassIsNotExactlyQuietOrMotion(t *testing.T) {
	for _, class := range []string{"Quiet", "", "MOTION", "quiet ", "empty"} {
		f := newTierFixture(t)
		p := f.seg("front", 13*tierDay, store.FootageQuiet)
		f.exec(`UPDATE footage_segments SET class = ? WHERE path = ?`, class, p)
		f.mustStay(p, fmt.Sprintf("class %q", class))
	}
}

func TestTiers_StaysWhenRecordCannotBeRead(t *testing.T) {
	f := newTierFixture(t)
	p := f.seg("front", 13*tierDay, store.FootageQuiet)
	f.exec(`UPDATE footage_segments SET objects_json = '{broken' WHERE path = ?`, p)
	f.mustStay(p, "a record with broken JSON")
}

func TestTiers_StaysWhenRecordStartDiffersFromTheFile(t *testing.T) {
	f := newTierFixture(t)
	p, start := f.file("front", 13*tierDay)
	f.record("front", p, start.Add(-time.Minute), store.FootageQuiet, true)
	f.mustStay(p, "record start a minute before the file's")

	p2, start2 := f.file("front", 12*tierDay)
	f.record("front", p2, start2.Add(time.Second), store.FootageQuiet, true)
	f.mustStay(p2, "record start a second after the file's")
}

func TestTiers_StaysWhenRecordEndsBeforeItStarts(t *testing.T) {
	f := newTierFixture(t)
	p, start := f.file("front", 13*tierDay)
	err := f.st.Footage.Upsert(context.Background(), &store.FootageSegment{
		CameraID: "id-front", Path: p, StartedAt: start, EndedAt: start.Add(-time.Hour),
		Final: true, Class: store.FootageQuiet,
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	f.mustStay(p, "a record that ends before it starts")
}

func TestTiers_StaysWhileBeingWritten(t *testing.T) {
	f := newTierFixture(t)
	p := f.seg("front", 13*tierDay, store.FootageQuiet)
	recordstore.RegisterCurrentSegment(p)
	t.Cleanup(func() { recordstore.UnregisterCurrentSegment(p) })
	f.mustStay(p, "the file being written")
}

func TestTiers_StaysWhenPinned(t *testing.T) {
	f := newTierFixture(t)
	p := f.seg("front", 13*tierDay, store.FootageQuiet)
	other := f.seg("front", 12*tierDay, store.FootageQuiet)
	f.pinned[p] = true
	f.sweep()
	if !exists(p) || !f.hasRecord(p) {
		t.Errorf("a held segment was removed")
	}
	if exists(other) {
		t.Errorf("the segment nobody holds is still there")
	}
}

func TestTiers_DoesNothingWithoutADependency(t *testing.T) {
	for name, strip := range map[string]func(*TierSweeper){
		"Pinned":    func(s *TierSweeper) { s.Pinned = nil },
		"Enabled":   func(s *TierSweeper) { s.Enabled = nil },
		"PathConfs": func(s *TierSweeper) { s.PathConfs = nil },
		"Footage":   func(s *TierSweeper) { s.Footage = nil },
		"Policies":  func(s *TierSweeper) { s.Policies = nil },
		"Cameras":   func(s *TierSweeper) { s.Cameras = nil },
	} {
		f := newTierFixture(t)
		p := f.seg("front", 13*tierDay, store.FootageQuiet)
		s := f.sweeper()
		strip(s)
		if err := s.Sweep(context.Background()); err != nil {
			t.Errorf("%s nil: %v", name, err)
		}
		if !exists(p) || !f.hasRecord(p) || len(f.reports) != 0 {
			t.Errorf("%s nil: the segment was removed", name)
		}
	}
}

func TestTiers_StaysAndBecomesInterestingWhenAnEventCameLater(t *testing.T) {
	for _, typeID := range []string{"person", "bookmark", "doorbell", "something_custom"} {
		f := newTierFixture(t)
		if typeID == "something_custom" {
			f.exec(`INSERT INTO event_types (id, display_name) VALUES (?, ?)`, typeID, "Something custom")
		}
		p, start := f.file("front", 13*tierDay)
		f.record("front", p, start, store.FootageQuiet, true)
		at := start.Add(10 * time.Minute)
		err := f.st.Events.Insert(context.Background(), &store.Event{
			ID: "ev-late", CameraID: "id-front", TypeID: typeID, Source: "test",
			OccurredAt: at, ReceivedAt: at, ExpiresAt: at.Add(90 * tierDay),
		})
		if err != nil {
			t.Fatalf("insert event: %v", err)
		}
		f.mustStay(p, "a late "+typeID+" event")
		rec, err := f.st.Footage.GetByPath(context.Background(), p)
		if err != nil {
			t.Fatalf("read record: %v", err)
		}
		if rec.Class != store.FootageInteresting {
			t.Errorf("after a late %s event the record is %q, want interesting", typeID, rec.Class)
		}
		// And it stays on every later pass too.
		f.mustStay(p, "the pass after a late "+typeID+" event")
	}
}

// An event of another camera, or outside the segment, says nothing
// about this one.
func TestTiers_EventsElsewhereDoNotKeepASegment(t *testing.T) {
	f := newTierFixture(t)
	f.camera("back", true)
	p, start := f.file("front", 13*tierDay)
	f.record("front", p, start, store.FootageQuiet, true)
	for i, ev := range []struct {
		cam string
		at  time.Time
		typ string
	}{
		{"id-back", start.Add(10 * time.Minute), "person"},
		{"id-front", start.Add(-time.Minute), "person"},
		{"id-front", start.Add(time.Hour + time.Minute), "person"},
		{"id-front", start.Add(10 * time.Minute), "camera_offline"},
	} {
		err := f.st.Events.Insert(context.Background(), &store.Event{
			ID: fmt.Sprintf("ev-%d", i), CameraID: ev.cam, TypeID: ev.typ, Source: "test",
			OccurredAt: ev.at, ReceivedAt: ev.at, ExpiresAt: ev.at.Add(90 * tierDay),
		})
		if err != nil {
			t.Fatalf("insert event: %v", err)
		}
	}
	f.sweep()
	if exists(p) {
		t.Errorf("the quiet segment is still there")
	}
}

func TestTiers_StaysWhenEventsCannotBeCounted(t *testing.T) {
	f := newTierFixture(t)
	p := f.seg("front", 13*tierDay, store.FootageQuiet)
	// The records can still be read; only the events query fails.
	f.exec(`ALTER TABLE events RENAME TO events_away`)
	f.mustStay(p, "the events query failing")
	if !f.hasRecord(p) {
		t.Errorf("the record is gone")
	}
	if !f.log.has("the events could not be counted") {
		t.Errorf("no log line about the events: %q", f.log.lines)
	}
}

func TestTiers_StaysWhenTheDatabaseIsClosed(t *testing.T) {
	f := newTierFixture(t)
	p := f.seg("front", 13*tierDay, store.FootageQuiet)
	s := f.sweeper()
	if err := f.st.Close(); err != nil {
		t.Fatal(err)
	}
	_ = s.Sweep(context.Background()) // an error is fine; a removal is not
	if !exists(p) || len(f.reports) != 0 {
		t.Errorf("a segment was removed with the database closed")
	}
}

func TestTiers_FloorUnderATwoDayPolicy(t *testing.T) {
	f := newTierFixture(t)
	f.retention(2 * tierDay) // quiet 1 day, motion 2 days (never early)
	young := f.seg("front", 23*time.Hour, store.FootageQuiet)
	old := f.seg("front", 25*time.Hour, store.FootageQuiet)
	motion := f.seg("front", 47*time.Hour, store.FootageMotion)
	// Past the policy itself: that is for the policy's own cleanup.
	motionPast := f.seg("front", 50*time.Hour, store.FootageMotion)
	f.sweep()
	if !exists(motionPast) {
		t.Errorf("the tier pass removed footage whose tier is as long as the policy")
	}
	if !exists(young) {
		t.Errorf("quiet footage younger than a day was removed")
	}
	if exists(old) {
		t.Errorf("quiet footage of 25 hours is still there under a 2-day policy")
	}
	if !exists(motion) {
		t.Errorf("footage with movement was removed early under a 2-day policy")
	}
}

// The start counts too: a record whose end is wrong cannot make a
// young file old.
func TestTiers_StaysWhenTheFileStartedTooRecently(t *testing.T) {
	f := newTierFixture(t)
	f.retention(2 * tierDay)
	// Started 24h30m ago, ended 23h30m ago: the start is past the
	// tier, the end is not.
	p := f.seg("front", 23*time.Hour+30*time.Minute, store.FootageQuiet)
	f.mustStay(p, "ended less than a day ago")
}

func TestTiers_NothingEarlyUnderAOneDayPolicy(t *testing.T) {
	f := newTierFixture(t)
	f.retention(tierDay)
	quiet := f.seg("front", 5*tierDay, store.FootageQuiet)
	motion := f.seg("front", 6*tierDay, store.FootageMotion)
	f.sweep()
	if !exists(quiet) || !exists(motion) || len(f.reports) != 0 {
		t.Errorf("a 1-day policy lost footage to the tier pass: quiet %v motion %v", exists(quiet), exists(motion))
	}
}

func TestTiers_NothingUnderRetentionZeroOrNegative(t *testing.T) {
	for _, r := range []time.Duration{0, -time.Hour} {
		f := newTierFixture(t)
		f.retention(r)
		p := f.seg("front", 300*tierDay, store.FootageQuiet)
		f.mustStay(p, fmt.Sprintf("retention %s", r))
	}
}

func TestTiers_StaysWhenThePolicyCannotBeRead(t *testing.T) {
	f := newTierFixture(t)
	p := f.seg("front", 13*tierDay, store.FootageQuiet)
	f.exec(`ALTER TABLE recording_policies RENAME TO recording_policies_away`)
	f.mustStay(p, "a policy that cannot be read")
	if !f.log.has("could not be read, so nothing is removed early") {
		t.Errorf("no log line about the policy: %q", f.log.lines)
	}
}

func TestTiers_SkipsADisabledCamera(t *testing.T) {
	f := newTierFixture(t)
	f.camera("garage", false)
	off := f.seg("garage", 13*tierDay, store.FootageQuiet)
	on := f.seg("front", 13*tierDay, store.FootageQuiet)
	f.sweep()
	if !exists(off) || !f.hasRecord(off) {
		t.Errorf("a disabled camera's footage was removed")
	}
	if exists(on) {
		t.Errorf("the enabled camera's quiet footage is still there")
	}
}

func TestTiers_SkipsACameraWithNoPathConf(t *testing.T) {
	f := newTierFixture(t)
	p := f.seg("front", 13*tierDay, store.FootageQuiet)
	saved := f.confs["front"]
	delete(f.confs, "front")
	f.mustStay(p, "no path conf")
	f.confs["front"] = nil
	f.mustStay(p, "a nil path conf")
	f.confs = nil
	f.mustStay(p, "no path table")
	f.confs = map[string]*conf.Path{"front": saved}
	f.sweep()
	if exists(p) {
		t.Errorf("with the path conf back the quiet segment is still there")
	}
}

// A record never removes a file of another camera, even when it
// carries that file's path.
func TestTiers_StaysWhenTheRecordBelongsToAnotherCamera(t *testing.T) {
	f := newTierFixture(t)
	f.camera("back", true)
	p, start := f.file("front", 13*tierDay)
	f.record("back", p, start, store.FootageQuiet, true)
	f.mustStay(p, "a record of another camera")
}

func TestTiers_AFileAlreadyGoneIsNotCounted(t *testing.T) {
	f := newTierFixture(t)
	gone := f.seg("front", 13*tierDay, store.FootageQuiet)
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	f.sweep()
	if len(f.reports) != 0 {
		t.Errorf("a file that was already gone was reported as removed: %+v", f.reports)
	}
}

func TestTierSpan(t *testing.T) {
	for d, want := range map[time.Duration]string{
		84 * time.Hour:  "3d12h",
		7 * tierDay:     "7d",
		14 * tierDay:    "14d",
		18 * time.Hour:  "18h",
		0:               "0h",
		180 * time.Hour: "7d12h",
	} {
		if got := tierSpan(d); got != want {
			t.Errorf("tierSpan(%s) = %q, want %q", d, got, want)
		}
	}
}
