package retention

import (
	"context"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/bluenviron/mediamtx/internal/recordstore"
)

// pressureStart reads a segment's start back from its file name, to
// the second, as the sweeper sees it.
func pressureStart(t *testing.T, path string) time.Time {
	t.Helper()
	name := strings.TrimSuffix(filepath.Base(path), "-000000.mp4")
	at, err := time.ParseInLocation("2006-01-02_15-04-05", name, time.Local)
	if err != nil {
		t.Fatalf("segment name %q: %v", name, err)
	}
	return at
}

func ranksOf(ranks map[string]int, calls *int) func(context.Context) map[string]int {
	return func(context.Context) map[string]int {
		if calls != nil {
			*calls++
		}
		return ranks
	}
}

// roomForOne leaves the volume 0.8 MiB short with four segments on
// it: one removal is enough.
func roomForOne(f *pressureFixture) { f.other = 94<<20 - 512<<10 }

// roomForTwo leaves it 1.3 MiB short with four segments: two removals.
func roomForTwo(f *pressureFixture) { f.other = 94 << 20 }

func TestPressureTiers_QuietOfYesterdayGoesBeforeUnrankedOfLastWeek(t *testing.T) {
	f := newPressureFixture(t)
	week := f.add(t, "cam_a", 7*24*time.Hour)
	yesterday := f.add(t, "cam_b", 30*time.Hour)
	a1 := f.add(t, "cam_a", 10*time.Hour)
	b0 := f.add(t, "cam_b", 5*time.Hour)
	roomForOne(f)

	var reports []PressureResult
	calls := 0
	log := &tierLog{}
	sw := f.sweeper(PressureConfig{Enabled: true, MinFreeBytes: 3 << 20, MinKeep: time.Hour}, &reports)
	sw.Tiers = ranksOf(map[string]int{yesterday: 0}, &calls)
	sw.Logger = log
	if err := sw.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}

	if exists(yesterday) {
		t.Errorf("the quiet segment of yesterday is still there")
	}
	if !exists(week) || !exists(a1) || !exists(b0) {
		t.Errorf("footage that was not ranked went first: week=%v a1=%v b0=%v", exists(week), exists(a1), exists(b0))
	}
	if len(reports) != 1 || reports[0].SegmentsRemoved != 1 || reports[0].BytesFreed != pressureSegSize || reports[0].StillLow {
		t.Fatalf("unexpected reports: %+v", reports)
	}
	if want := pressureStart(t, week); !reports[0].OldestKept.Equal(want) {
		t.Errorf("OldestKept = %s, want last week's segment, %s", reports[0].OldestKept, want)
	}
	if calls != 1 {
		t.Errorf("Tiers was asked %d times for one volume, want 1", calls)
	}
	if !log.has("removed 1 segments, footage with nothing in it first") {
		t.Errorf("log lines = %q", log.lines)
	}

	// With room again nobody is asked.
	if err := sw.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if calls != 1 || len(reports) != 1 {
		t.Errorf("an idle pass asked Tiers (%d calls) or reported (%d)", calls, len(reports))
	}
}

func TestPressureTiers_RankZeroBeforeRankOne(t *testing.T) {
	f := newPressureFixture(t)
	unranked := f.add(t, "cam_a", 50*time.Hour)
	motion := f.add(t, "cam_a", 40*time.Hour)
	quiet := f.add(t, "cam_b", 30*time.Hour)
	recent := f.add(t, "cam_b", 5*time.Hour)
	ranks := map[string]int{motion: 1, quiet: 0}

	// One removal: the quiet one, though the motion one is older.
	roomForOne(f)
	var reports []PressureResult
	sw := f.sweeper(PressureConfig{Enabled: true, MinFreeBytes: 3 << 20, MinKeep: time.Hour}, &reports)
	sw.Tiers = ranksOf(ranks, nil)
	if err := sw.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if exists(quiet) || !exists(motion) || !exists(unranked) || !exists(recent) {
		t.Fatalf("first removal: quiet=%v motion=%v unranked=%v recent=%v",
			exists(quiet), exists(motion), exists(unranked), exists(recent))
	}

	// One more: the motion one, before the older unranked one.
	f.other += 1 << 20
	if err := sw.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if exists(motion) || !exists(unranked) || !exists(recent) {
		t.Fatalf("second removal: motion=%v unranked=%v recent=%v", exists(motion), exists(unranked), exists(recent))
	}

	// And then the rest, oldest first.
	f.other += 1 << 20
	if err := sw.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if exists(unranked) || !exists(recent) {
		t.Fatalf("third removal: unranked=%v recent=%v", exists(unranked), exists(recent))
	}
	if len(reports) != 3 {
		t.Fatalf("%d reports, want 3: %+v", len(reports), reports)
	}
	if want := pressureStart(t, recent); !reports[2].OldestKept.Equal(want) {
		t.Errorf("OldestKept = %s, want %s", reports[2].OldestKept, want)
	}
}

// A rank other than 0 or 1 is no rank.
func TestPressureTiers_OtherValuesAreNotRanks(t *testing.T) {
	f := newPressureFixture(t)
	old := f.add(t, "cam_a", 50*time.Hour)
	odd := f.add(t, "cam_a", 40*time.Hour)
	neg := f.add(t, "cam_b", 30*time.Hour)
	recent := f.add(t, "cam_b", 5*time.Hour)
	roomForOne(f)
	sw := f.sweeper(PressureConfig{Enabled: true, MinFreeBytes: 3 << 20, MinKeep: time.Hour}, nil)
	sw.Tiers = ranksOf(map[string]int{odd: 7, neg: -1}, nil)
	if err := sw.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if exists(old) || !exists(odd) || !exists(neg) || !exists(recent) {
		t.Errorf("old=%v odd=%v neg=%v recent=%v; want only the oldest gone", exists(old), exists(odd), exists(neg), exists(recent))
	}
}

func TestPressureTiers_RankedButNewerThanMinKeepStays(t *testing.T) {
	f := newPressureFixture(t)
	u1 := f.add(t, "cam_a", 60*time.Hour)
	u2 := f.add(t, "cam_b", 50*time.Hour)
	quiet := f.add(t, "cam_a", 30*time.Hour) // ranked, but inside MinKeep
	recent := f.add(t, "cam_b", 5*time.Hour)
	roomForTwo(f)

	var reports []PressureResult
	sw := f.sweeper(PressureConfig{Enabled: true, MinFreeBytes: 3 << 20, MinKeep: 48 * time.Hour}, &reports)
	sw.Tiers = ranksOf(map[string]int{quiet: 0}, nil)
	if err := sw.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !exists(quiet) || !exists(recent) {
		t.Errorf("footage newer than MinKeep was removed: quiet=%v recent=%v", exists(quiet), exists(recent))
	}
	if exists(u1) || exists(u2) {
		t.Errorf("the older segments were not reached: u1=%v u2=%v", exists(u1), exists(u2))
	}
	if len(reports) != 1 || reports[0].SegmentsRemoved != 2 || reports[0].StillLow {
		t.Fatalf("unexpected reports: %+v", reports)
	}
	if want := pressureStart(t, quiet); !reports[0].OldestKept.Equal(want) {
		t.Errorf("OldestKept = %s, want %s", reports[0].OldestKept, want)
	}
}

func TestPressureTiers_PinnedAndCurrentStay(t *testing.T) {
	f := newPressureFixture(t)
	held := f.add(t, "cam_a", 40*time.Hour)
	current := f.add(t, "cam_b", 30*time.Hour)
	old := f.add(t, "cam_a", 20*time.Hour)
	recent := f.add(t, "cam_b", 5*time.Hour)
	roomForOne(f)
	recordstore.RegisterCurrentSegment(current)
	t.Cleanup(func() { recordstore.UnregisterCurrentSegment(current) })

	var reports []PressureResult
	sw := f.sweeper(PressureConfig{Enabled: true, MinFreeBytes: 3 << 20, MinKeep: time.Hour}, &reports)
	sw.Pinned = func(p string) bool { return p == held }
	sw.Tiers = ranksOf(map[string]int{held: 0, current: 0}, nil)
	if err := sw.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !exists(held) || !exists(current) {
		t.Errorf("a held or current segment was removed: held=%v current=%v", exists(held), exists(current))
	}
	if exists(old) || !exists(recent) {
		t.Errorf("old=%v recent=%v; want the old unranked one gone", exists(old), exists(recent))
	}
	if len(reports) != 1 || reports[0].SegmentsRemoved != 1 {
		t.Fatalf("unexpected reports: %+v", reports)
	}
	if want := pressureStart(t, held); !reports[0].OldestKept.Equal(want) {
		t.Errorf("OldestKept = %s, want the held segment, %s", reports[0].OldestKept, want)
	}
}

// When everything removable is gone and the volume is still low,
// OldestKept is the oldest of what is left, wherever it was in the order.
func TestPressureTiers_OldestKeptWhenStillLow(t *testing.T) {
	f := newPressureFixture(t)
	held := f.add(t, "cam_a", 60*time.Hour) // unranked, held: reached last
	quiet := f.add(t, "cam_b", 30*time.Hour)
	recent := f.add(t, "cam_b", 30*time.Minute)
	f.other = 99 << 20

	var reports []PressureResult
	sw := f.sweeper(PressureConfig{Enabled: true, MinFreeBytes: 10 << 20, MinKeep: time.Hour}, &reports)
	sw.Pinned = func(p string) bool { return p == held }
	sw.Tiers = ranksOf(map[string]int{quiet: 0}, nil)
	if err := sw.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if exists(quiet) || !exists(held) || !exists(recent) {
		t.Errorf("quiet=%v held=%v recent=%v", exists(quiet), exists(held), exists(recent))
	}
	if len(reports) != 1 || !reports[0].StillLow || reports[0].SegmentsRemoved != 1 {
		t.Fatalf("unexpected reports: %+v", reports)
	}
	if want := pressureStart(t, held); !reports[0].OldestKept.Equal(want) {
		t.Errorf("OldestKept = %s, want %s", reports[0].OldestKept, want)
	}
}

// pressureOutcome is what one pass did, in terms that do not depend on
// the clock of the fixture.
type pressureOutcome struct {
	Removed    []string // names given by the scenario
	Segments   int
	Bytes      int64
	StillLow   bool
	OldestKept string // the name of the segment, "" for none
	Line       string // what the log says was removed
}

// pressureScenario builds the same volume every time: old and new
// footage of two cameras, one held, one being written, one recent.
func pressureScenario(t *testing.T, tiers func(paths map[string]string) func(context.Context) map[string]int) pressureOutcome {
	t.Helper()
	f := newPressureFixture(t)
	paths := map[string]string{
		"a-70h":      f.add(t, "cam_a", 70*time.Hour),
		"b-60h-held": f.add(t, "cam_b", 60*time.Hour),
		"a-50h":      f.add(t, "cam_a", 50*time.Hour),
		"b-40h-cur":  f.add(t, "cam_b", 40*time.Hour),
		"a-30h":      f.add(t, "cam_a", 30*time.Hour),
		"b-20h":      f.add(t, "cam_b", 20*time.Hour),
		"a-10h":      f.add(t, "cam_a", 10*time.Hour),
		"b-30m":      f.add(t, "cam_b", 30*time.Minute),
	}
	recordstore.RegisterCurrentSegment(paths["b-40h-cur"])
	t.Cleanup(func() { recordstore.UnregisterCurrentSegment(paths["b-40h-cur"]) })
	// 8 MiB of footage and 3 MiB wanted free, 0 free: 3.3 MiB to free,
	// four removals.
	f.other = 92 << 20

	var reports []PressureResult
	log := &tierLog{}
	sw := f.sweeper(PressureConfig{Enabled: true, MinFreeBytes: 3 << 20, MinKeep: time.Hour}, &reports)
	sw.Pinned = func(p string) bool { return p == paths["b-60h-held"] }
	sw.Logger = log
	if tiers != nil {
		sw.Tiers = tiers(paths)
	}
	if err := sw.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(reports) != 1 {
		t.Fatalf("%d reports, want 1: %+v", len(reports), reports)
	}
	out := pressureOutcome{
		Segments: reports[0].SegmentsRemoved,
		Bytes:    reports[0].BytesFreed,
		StillLow: reports[0].StillLow,
	}
	for name, p := range paths {
		if !exists(p) {
			out.Removed = append(out.Removed, name)
		}
		if reports[0].OldestKept.Equal(pressureStart(t, p)) {
			out.OldestKept = name
		}
	}
	sort.Strings(out.Removed)
	for _, line := range log.lines {
		if i := strings.Index(line, "): "); i >= 0 {
			out.Line = line[i+3:]
		}
	}
	return out
}

func TestPressureTiers_NilAndEmptyBehaveAsWithout(t *testing.T) {
	want := pressureOutcome{
		Removed:    []string{"a-30h", "a-50h", "a-70h", "b-20h"},
		Segments:   4,
		Bytes:      4 * pressureSegSize,
		StillLow:   false,
		OldestKept: "b-60h-held",
		Line:       "removed the 4 oldest segments, 4 MiB",
	}
	without := pressureScenario(t, nil)
	if !reflect.DeepEqual(without, want) {
		t.Fatalf("without Tiers: %+v, want %+v", without, want)
	}
	for name, tiers := range map[string]func(map[string]string) func(context.Context) map[string]int{
		"Tiers returns nil": func(map[string]string) func(context.Context) map[string]int {
			return ranksOf(nil, nil)
		},
		"Tiers returns an empty map": func(map[string]string) func(context.Context) map[string]int {
			return ranksOf(map[string]int{}, nil)
		},
	} {
		if got := pressureScenario(t, tiers); !reflect.DeepEqual(got, without) {
			t.Errorf("%s: %+v, want as without Tiers %+v", name, got, without)
		}
	}

	// A map that names nothing on this volume changes the wording of
	// the log line, and nothing about what is removed.
	strangers := pressureScenario(t, func(map[string]string) func(context.Context) map[string]int {
		return ranksOf(map[string]int{"/somewhere/else.mp4": 0}, nil)
	})
	want.Line = "removed 4 segments, footage with nothing in it first, 4 MiB"
	if !reflect.DeepEqual(strangers, want) {
		t.Errorf("ranks for other files: %+v, want %+v", strangers, want)
	}

	// And with ranks the same volume loses other segments.
	ranked := pressureScenario(t, func(paths map[string]string) func(context.Context) map[string]int {
		return ranksOf(map[string]int{
			paths["a-10h"]: 0, paths["b-20h"]: 1, paths["b-30m"]: 0,
			paths["b-60h-held"]: 0, paths["b-40h-cur"]: 0,
		}, nil)
	})
	wantRanked := pressureOutcome{
		Removed:    []string{"a-10h", "a-50h", "a-70h", "b-20h"},
		Segments:   4,
		Bytes:      4 * pressureSegSize,
		OldestKept: "b-60h-held",
		Line:       "removed 4 segments, footage with nothing in it first, 4 MiB",
	}
	if !reflect.DeepEqual(ranked, wantRanked) {
		t.Errorf("with ranks: %+v, want %+v", ranked, wantRanked)
	}
}
