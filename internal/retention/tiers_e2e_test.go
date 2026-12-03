package retention

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/bluenviron/mediamtx/internal/conf"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/footage"
	"github.com/bluenviron/mediamtx/internal/store"
)

// The indexer and the tier pass together, on real files and a real
// database: of three hours of one camera only the hour that detection
// watched and found empty is removed early.
func TestTiersEndToEnd_OnlyTheWatchedEmptyHourGoes(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	dir := filepath.Join(t.TempDir(), "recordings")
	confs := map[string]*conf.Path{"front": {
		Name:                  "front",
		RecordPath:            filepath.Join(dir, "%path/%Y-%m-%d_%H-%M-%S-%f"),
		RecordFormat:          conf.RecordFormatFMP4,
		RecordSegmentDuration: conf.Duration(time.Hour),
	}}
	if err := st.Cameras.Insert(ctx, &store.Camera{
		ID: "id-front", Name: "front", SourceType: "rtsp", SourceURL: "rtsp://192.0.2.1/front", Enabled: true,
	}); err != nil {
		t.Fatalf("insert camera: %v", err)
	}

	var mu sync.Mutex
	day := time.Date(2026, 12, 1, 9, 0, 0, 0, time.Local)
	now := day
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	setNow := func(at time.Time) {
		mu.Lock()
		now = at
		mu.Unlock()
	}

	segment := func(start time.Time) string {
		p := filepath.Join(dir, "front", start.Format("2006-01-02_15-04-05")+"-000000.mp4")
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, make([]byte, tierSegSize), 0o644); err != nil {
			t.Fatal(err)
		}
		end := start.Add(time.Hour)
		if err := os.Chtimes(p, end, end); err != nil {
			t.Fatal(err)
		}
		return p
	}
	empty := segment(day)
	person := segment(day.Add(time.Hour))
	unwatched := segment(day.Add(2 * time.Hour))

	svc := footage.New(footage.Deps{
		Store:     st,
		PathConfs: func() map[string]*conf.Path { return confs },
		Now:       clock,
	})
	// Detection watched the first two hours, a picture every 5 s, and
	// followed a person walking through in the second. It was off in
	// the third.
	for at := day; at.Before(day.Add(2 * time.Hour)); at = at.Add(5 * time.Second) {
		svc.Observe("id-front", at, false, nil)
	}
	svc.Observe("id-front", day.Add(90*time.Minute+2*time.Second), true, []defs.DetectedObject{
		{TrackID: "t1", Label: "person", Kind: "person", Score: 0.9},
	})

	setNow(day.Add(3*time.Hour + 10*time.Minute))
	if err := svc.Pass(ctx); err != nil {
		t.Fatalf("index: %v", err)
	}
	for path, want := range map[string]store.FootageClass{
		empty: store.FootageQuiet, person: store.FootageInteresting, unwatched: store.FootageUnknown,
	} {
		rec, err := st.Footage.GetByPath(ctx, path)
		if err != nil {
			t.Fatalf("record of %s: %v", filepath.Base(path), err)
		}
		if !rec.Final || rec.Class != want {
			t.Fatalf("%s: final %v, class %q; want final and %q", filepath.Base(path), rec.Final, rec.Class, want)
		}
	}

	var reports []TierResult
	on := false
	sw := &TierSweeper{
		Cameras:   st.Cameras,
		Policies:  st.RecordingPolicies,
		Footage:   st.Footage,
		PathConfs: func() map[string]*conf.Path { return confs },
		Enabled:   func(context.Context) bool { return on },
		Pinned:    func(string) bool { return false },
		Report:    func(_ context.Context, r TierResult) { reports = append(reports, r) },
		Now:       clock,
	}
	allThere := func(when string) {
		t.Helper()
		if !exists(empty) || !exists(person) || !exists(unwatched) || len(reports) != 0 {
			t.Fatalf("%s: empty=%v person=%v unwatched=%v reports=%+v",
				when, exists(empty), exists(person), exists(unwatched), reports)
		}
	}

	// The default policy keeps 14 days: empty footage 3.5 days.
	// Past that with the switch off: nothing.
	setNow(day.Add(4 * tierDay))
	if err := sw.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	allThere("switch off, 4 days on")

	// With the switch on but before the tier: nothing.
	on = true
	setNow(day.Add(3 * tierDay))
	if err := sw.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	allThere("switch on, 3 days on")

	// Past the tier: the empty hour and nothing else.
	setNow(day.Add(4 * tierDay))
	if err := sw.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if exists(empty) {
		t.Errorf("the watched, empty hour is still there")
	}
	if !exists(person) || !exists(unwatched) {
		t.Errorf("person=%v unwatched=%v; both must stay", exists(person), exists(unwatched))
	}
	want := TierResult{QuietRemoved: 1, BytesFreed: tierSegSize}
	if len(reports) != 1 || reports[0] != want {
		t.Errorf("reports = %+v, want one of %+v", reports, want)
	}
	if _, err := st.Footage.GetByPath(ctx, empty); err != store.ErrFootageNotFound {
		t.Errorf("the record of the removed hour: %v, want none", err)
	}

	// The indexer and the tier pass keep running: nothing else goes,
	// right up to the end of the policy's 14 days.
	setNow(day.Add(13*tierDay + 20*time.Hour))
	if err := svc.Pass(ctx); err != nil {
		t.Fatalf("index again: %v", err)
	}
	if err := sw.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if !exists(person) || !exists(unwatched) || len(reports) != 1 {
		t.Errorf("late pass: person=%v unwatched=%v reports=%+v", exists(person), exists(unwatched), reports)
	}
}
