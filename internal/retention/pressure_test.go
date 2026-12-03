package retention

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/bluenviron/mediamtx/internal/conf"
	"github.com/bluenviron/mediamtx/internal/recordstore"
)

// pressureFixture is a recordings directory with two cameras and a
// fake volume whose free space grows as the segment files are removed.
type pressureFixture struct {
	dir      string
	confs    map[string]*conf.Path
	capacity int64
	// other is space used by something that is not footage.
	other int64
}

const pressureSegSize = 1 << 20

func newPressureFixture(t *testing.T) *pressureFixture {
	t.Helper()
	f := &pressureFixture{dir: t.TempDir(), capacity: 100 << 20}
	f.confs = map[string]*conf.Path{}
	for _, name := range []string{"cam_a", "cam_b"} {
		f.confs[name] = &conf.Path{
			Name:         name,
			RecordPath:   filepath.Join(f.dir, "%path/%Y-%m-%d_%H-%M-%S-%f"),
			RecordFormat: conf.RecordFormatFMP4,
		}
	}
	prev := pressureStatfs
	pressureStatfs = func(_ string, st *syscall.Statfs_t) error {
		var used int64
		filepath.WalkDir(f.dir, func(_ string, d os.DirEntry, err error) error { //nolint:errcheck
			if err == nil && !d.IsDir() {
				if info, err := d.Info(); err == nil {
					used += info.Size()
				}
			}
			return nil
		})
		free := f.capacity - f.other - used
		if free < 0 {
			free = 0
		}
		st.Bsize = 1
		st.Blocks = uint64(f.capacity) //nolint:gosec
		st.Bavail = uint64(free)       //nolint:gosec
		return nil
	}
	t.Cleanup(func() { pressureStatfs = prev })
	return f
}

// add writes one segment that started `age` ago and returns its path.
func (f *pressureFixture) add(t *testing.T, cam string, age time.Duration) string {
	t.Helper()
	start := time.Now().Add(-age)
	p := filepath.Join(f.dir, cam, start.Format("2006-01-02_15-04-05")+"-000000.mp4")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, make([]byte, pressureSegSize), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func (f *pressureFixture) sweeper(cfg PressureConfig, reports *[]PressureResult) *PressureSweeper {
	return &PressureSweeper{
		PathConfs: func() map[string]*conf.Path { return f.confs },
		Config:    func(context.Context) PressureConfig { return cfg },
		Report: func(_ context.Context, r PressureResult) {
			if reports != nil {
				*reports = append(*reports, r)
			}
		},
	}
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func TestPressure_RemovesOldestAcrossCamerasUntilThereIsRoom(t *testing.T) {
	f := newPressureFixture(t)
	a3 := f.add(t, "cam_a", 30*time.Hour)
	b2 := f.add(t, "cam_b", 20*time.Hour)
	a1 := f.add(t, "cam_a", 10*time.Hour)
	b0 := f.add(t, "cam_b", 5*time.Hour)
	// 4 MiB of footage, 94 MiB of other files: 2 MiB free. Wanting
	// 3 MiB free plus a tenth means freeing 2 MiB: the two oldest.
	f.other = 94 << 20

	var reports []PressureResult
	sw := f.sweeper(PressureConfig{Enabled: true, MinFreeBytes: 3 << 20, MinKeep: time.Hour}, &reports)
	if err := sw.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}

	if exists(a3) || exists(b2) {
		t.Errorf("the two oldest segments should be gone (a3=%v b2=%v)", exists(a3), exists(b2))
	}
	if !exists(a1) || !exists(b0) {
		t.Errorf("newer segments should remain (a1=%v b0=%v)", exists(a1), exists(b0))
	}
	if len(reports) != 1 || reports[0].SegmentsRemoved != 2 ||
		reports[0].BytesFreed != 2*pressureSegSize || reports[0].StillLow {
		t.Errorf("unexpected reports: %+v", reports)
	}

	// With room again, another pass removes nothing and reports nothing.
	if err := sw.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !exists(a1) || !exists(b0) || len(reports) != 1 {
		t.Errorf("second pass should be idle: a1=%v b0=%v reports=%d", exists(a1), exists(b0), len(reports))
	}
}

func TestPressure_IdleWhenThereIsRoomOrSwitchedOff(t *testing.T) {
	f := newPressureFixture(t)
	old := f.add(t, "cam_a", 30*time.Hour)

	var reports []PressureResult
	if err := f.sweeper(PressureConfig{Enabled: true, MinFreeBytes: 3 << 20}, &reports).
		Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.other = 99 << 20
	if err := f.sweeper(PressureConfig{Enabled: false, MinFreeBytes: 3 << 20}, &reports).
		Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !exists(old) || len(reports) != 0 {
		t.Errorf("nothing should be removed: exists=%v reports=%+v", exists(old), reports)
	}
}

func TestPressure_KeepsHeldCurrentAndRecentSegments(t *testing.T) {
	f := newPressureFixture(t)
	held := f.add(t, "cam_a", 40*time.Hour)
	writing := f.add(t, "cam_a", 30*time.Hour)
	plain := f.add(t, "cam_b", 20*time.Hour)
	recent := f.add(t, "cam_b", 10*time.Minute)
	f.other = 96 << 20 // nothing free at all

	recordstore.RegisterCurrentSegment(writing)
	defer recordstore.UnregisterCurrentSegment(writing)

	var reports []PressureResult
	sw := f.sweeper(PressureConfig{Enabled: true, MinFreeBytes: 50 << 20, MinKeep: time.Hour}, &reports)
	sw.Pinned = func(p string) bool { return p == held }
	if err := sw.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}

	if exists(plain) {
		t.Errorf("the unprotected segment should be gone")
	}
	if !exists(held) || !exists(writing) || !exists(recent) {
		t.Errorf("protected segments must stay: held=%v writing=%v recent=%v",
			exists(held), exists(writing), exists(recent))
	}
	if len(reports) != 1 || reports[0].SegmentsRemoved != 1 || !reports[0].StillLow {
		t.Fatalf("unexpected reports: %+v", reports)
	}

	// Still low with nothing left to remove: said once, then quiet.
	for range 3 {
		if err := sw.Sweep(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if len(reports) != 2 || reports[1].SegmentsRemoved != 0 || !reports[1].StillLow {
		t.Errorf("want exactly one 'still low' report after the cleanup, got %+v", reports[1:])
	}
}

func TestPressure_ReserveGrowsWithWriteRate(t *testing.T) {
	sw := &PressureSweeper{}
	t0 := time.Now()
	if r := sw.observeRate("/v", 0, t0); r != 0 {
		t.Fatalf("first sample has no rate, got %v", r)
	}
	// 600 MiB in 10 minutes = 1 MiB/s.
	r := sw.observeRate("/v", 600<<20, t0.Add(10*time.Minute))
	if r < 0.99*(1<<20) || r > 1.01*(1<<20) {
		t.Fatalf("want about 1 MiB/s, got %v", r)
	}
	// A pass in which the volume shrank leaves the rate alone.
	if r2 := sw.observeRate("/v", 100<<20, t0.Add(11*time.Minute)); r2 != r {
		t.Errorf("shrinking volume changed the rate: %v -> %v", r, r2)
	}
}
