package api //nolint:revive

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/conf"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/rbac"
	"github.com/bluenviron/mediamtx/internal/recordcleaner"
	"github.com/bluenviron/mediamtx/internal/recordstore"
	"github.com/bluenviron/mediamtx/internal/retention"
	"github.com/bluenviron/mediamtx/internal/store"
	"github.com/bluenviron/mediamtx/internal/test"
)

// In the recorder, core loads the holds at startup and nothing is
// removed until it has. The tests of this package that never start
// that have no investigations at all, so the index starts out loaded
// and empty for them; the tests below that are about the unloaded
// state make their own index.
func init() {
	loadEmptyCaseHolds()
}

func loadEmptyCaseHolds() {
	idx := newCaseHoldIndex()
	idx.replace(map[string][]string{}, idx.generation())
	defaultCaseHolds()
	caseHoldsSingleton = idx
}

// resetCaseHoldsForTest gives a test an empty hold index and leaves
// one behind, so holds never leak from one test's store into the next.
func resetCaseHoldsForTest(t *testing.T) {
	t.Helper()
	loadEmptyCaseHolds()
	t.Cleanup(loadEmptyCaseHolds)
}

func lookupPaths(segs []segmentLookup) []string {
	out := []string{}
	for _, s := range segs {
		out = append(out, s.path)
	}
	return out
}

// The holds and the export must agree with the clip pipeline about
// which files a range uses, or a case could hold less than it cuts.
// They differ in one direction only, on a camera recording segments
// longer than the clip pipeline's hour: see the second test below.
func TestSegmentsCoveringMatchesTheClipLookup(t *testing.T) {
	dir := t.TempDir()
	a := newTestAPI(t, dir)
	base := time.Now().Add(-6 * time.Hour).Truncate(time.Second)
	at := func(min float64) time.Time { return base.Add(time.Duration(min * float64(time.Minute))) }
	for _, min := range []float64{-90, -30, 0, 1, 2, 10} {
		writeSegmentFile(t, dir, "cam1", segmentName(at(min)))
	}
	cam := cameraIDFromPathName("cam1")
	paths := a.Conf.Paths

	lister := newCaseSegmentLister(paths)
	all, err := lister.camera(cam)
	require.NoError(t, err)
	require.Len(t, all, 6)

	for _, r := range [][2]float64{
		{0, 0.5}, {0.5, 1.5}, {0, 1}, {1, 2}, {-10, -5}, {-80, -70}, {-200, -190}, {-95, -91},
		{5, 9}, {20, 30}, {75, 80}, {-100, 20}, {-31, -29}, {9.5, 10.5}, {2, 2.01},
	} {
		from, to := at(r[0]), at(r[1])
		want, err := findSegmentsForClip(paths, "cam1", cam, from, to)
		if errors.Is(err, recordstore.ErrNoSegmentsFound) {
			want, err = nil, nil
		}
		require.NoError(t, err)
		require.Equal(t, lookupPaths(want), lookupPaths(segmentsCovering(all, from, to, false, lister.lookBack[cam])), "range %v", r)

		viaItem, err := lister.forItem(string(defs.CaseItemClip), cam, from, to)
		require.NoError(t, err)
		require.Equal(t, lookupPaths(want), lookupPaths(viaItem), "range %v", r)
	}

	// A snapshot uses the one segment being written at its instant.
	snap := func(min float64) []string {
		segs, err := lister.forItem(string(defs.CaseItemSnapshot), cam, at(min), at(min))
		require.NoError(t, err)
		return lookupPaths(segs)
	}
	require.Equal(t, []string{all[3].path}, snap(1.5))
	require.Equal(t, []string{all[4].path}, snap(2))
	require.Equal(t, []string{all[5].path}, snap(40))
	require.Empty(t, snap(-100), "before anything was recorded")
	require.Empty(t, snap(75), "over an hour after the last segment began")

	// Kinds without footage, and cameras that are gone, use nothing.
	none, err := lister.forItem(string(defs.CaseItemEvent), cam, at(0), at(1))
	require.NoError(t, err)
	require.Empty(t, none)
	none, err = lister.forItem(string(defs.CaseItemClip), cameraIDFromPathName("removed"), at(0), at(1))
	require.NoError(t, err)
	require.Empty(t, none)
}

// A camera set to record six-hour segments: a moment four hours into
// one is in that segment, though it began more than the clip
// pipeline's hour before. The hold must take it; a hold that misses it
// lets retention remove footage a case shows.
func TestSegmentsCoveringALongSegment(t *testing.T) {
	dir := t.TempDir()
	cnf := tempConf(t, "pathDefaults:\n"+
		"  recordPath: "+filepath.Join(dir, "%path/%Y-%m-%d_%H-%M-%S-%f")+"\n"+
		"  recordSegmentDuration: 6h\n"+
		"paths:\n"+
		"  all_others:\n")
	base := time.Now().Add(-20 * time.Hour).Truncate(time.Second)
	at := func(h float64) time.Time { return base.Add(time.Duration(h * float64(time.Hour))) }
	first := writeSegmentFile(t, dir, "cam1", segmentName(at(0)))
	second := writeSegmentFile(t, dir, "cam1", segmentName(at(6)))
	cam := cameraIDFromPathName("cam1")

	lister := newCaseSegmentLister(cnf.Paths)
	use := func(kind defs.CaseItemKind, from, to float64) []string {
		t.Helper()
		segs, err := lister.forItem(string(kind), cam, at(from), at(to))
		require.NoError(t, err)
		return lookupPaths(segs)
	}
	require.Equal(t, []string{first}, use(defs.CaseItemSnapshot, 4, 4))
	require.Equal(t, []string{first}, use(defs.CaseItemClip, 4, 4.5))
	require.Equal(t, []string{first, second}, use(defs.CaseItemClip, 5.9, 6.1))
	require.Equal(t, []string{second}, use(defs.CaseItemFrameSequence, 11, 11.9))
	// Where the two differ: the clip pipeline looks back one hour.
	viaClip, err := findSegmentsForClip(cnf.Paths, "cam1", cam, at(4), at(4.5))
	if !errors.Is(err, recordstore.ErrNoSegmentsFound) {
		require.NoError(t, err)
	}
	require.Empty(t, viaClip)
	// The look-back is the camera's segment length, not for ever: a
	// moment in a gap after the last segment could have ended uses none.
	require.Empty(t, use(defs.CaseItemSnapshot, 12.5, 12.5))

	// With no segment length to go by, it is the longest one allowed.
	require.Equal(t, 24*time.Hour, caseLookBackFor(&conf.Path{}))
	require.Equal(t, time.Hour, caseLookBackFor(&conf.Path{RecordSegmentDuration: conf.Duration(10 * time.Minute)}),
		"never less than the clip pipeline's hour")
}

// One camera whose recordings cannot be listed must not stop the holds
// of the others from being worked out, nor release or miss its own.
func TestCaseHoldsWithOneCameraUnreadable(t *testing.T) {
	env := newCaseTestEnv(t)
	ctx := context.Background()
	paths := env.api.Conf.Paths
	c := env.newCase(t, "Back gate")
	env.addItem(t, c.ID, defs.CaseItemCreate{Kind: defs.CaseItemClip, CameraID: env.cam2, From: env.at(1), To: env.at(5)})
	extra2 := writeSegmentFile(t, env.dir, "cam2", segmentName(env.base.Add(30*time.Minute)))

	broken := errors.New("input/output error")
	fail := false
	caseFindSegments = func(pc *conf.Path, name string, from, to *time.Time) ([]*recordstore.Segment, error) {
		if fail && name == "cam2" {
			return nil, broken
		}
		return recordstore.FindSegments(pc, name, from, to)
	}
	t.Cleanup(func() { caseFindSegments = recordstore.FindSegments })

	idx := defaultCaseHolds()
	require.True(t, idx.IsHeld(env.seg2))
	require.False(t, idx.IsHeld(extra2))
	require.Empty(t, idx.takeWarnings())

	// cam2 stops being readable. Its items are the ones it was last
	// listed with, so exactly what they held stays held, and a new
	// item on a healthy camera is held as usual.
	fail = true
	clip1 := env.addItem(t, c.ID, defs.CaseItemCreate{Kind: defs.CaseItemClip, CameraID: env.cam1, From: env.at(70), To: env.at(80)})
	require.True(t, idx.isLoaded())
	require.True(t, idx.IsHeld(env.segs[1]), "the new item on the readable camera")
	require.False(t, idx.IsHeld(env.segs[0]))
	require.True(t, idx.IsHeld(env.seg2), "what the unreadable camera's item held before")
	require.False(t, idx.IsHeld(extra2), "nothing more of it than that")
	// Said once, however long it goes on.
	require.NoError(t, idx.Rebuild(ctx, env.api.Store, paths))
	require.NoError(t, idx.Rebuild(ctx, env.api.Store, paths))
	require.Empty(t, idx.takeWarnings(), "refreshCaseHolds logged it when it began")

	// An item added on the unreadable camera cannot be turned into
	// files, so the whole camera is held; the others are not.
	env.addItem(t, c.ID, defs.CaseItemCreate{Kind: defs.CaseItemSnapshot, CameraID: env.cam2, From: env.at(1900)})
	require.True(t, idx.IsHeld(env.seg2))
	require.True(t, idx.IsHeld(extra2))
	require.True(t, idx.IsHeld(filepath.Join(env.dir, "cam2", "anything.mp4")))
	require.False(t, idx.IsHeld(filepath.Join(env.dir, "cam22", "anything.mp4")), "another camera with a longer name")
	require.False(t, idx.IsHeld(env.segs[0]))
	require.True(t, idx.IsHeld(env.segs[1]))
	require.Contains(t, env.api.segmentHoldReason(ctx, filepath.Join(env.dir, "cam2", "anything.mp4")), "could not read")
	require.Contains(t, env.api.segmentHoldReason(ctx, env.seg2), "could not read")
	require.Empty(t, env.api.segmentHoldReason(ctx, env.segs[0]))

	// Readable again: back to exactly what the items use.
	fail = false
	require.NoError(t, idx.Rebuild(ctx, env.api.Store, paths))
	require.True(t, idx.IsHeld(env.seg2))
	require.True(t, idx.IsHeld(extra2), "the snapshot is in this segment")
	require.False(t, idx.IsHeld(filepath.Join(env.dir, "cam2", "anything.mp4")))
	require.Len(t, idx.takeWarnings(), 1, "that it can be listed again")

	// With no earlier listing at all (a restart with the disk already
	// failing) the index still loads, holding that camera whole.
	fail = true
	fresh := newCaseHoldIndex()
	require.True(t, fresh.IsHeld(env.segs[0]), "nothing loaded yet")
	require.NoError(t, fresh.Rebuild(ctx, env.api.Store, paths))
	require.True(t, fresh.isLoaded())
	require.False(t, fresh.IsHeld(env.segs[0]), "retention goes on for the readable camera")
	require.True(t, fresh.IsHeld(env.segs[1]))
	require.True(t, fresh.IsHeld(extra2))
	w := fresh.takeWarnings()
	require.Len(t, w, 1)
	require.Contains(t, w[0], "input/output error")
	require.Contains(t, w[0], env.cam2)

	// A listing made under other recording paths is not one to fall
	// back on either.
	fail = false
	require.NoError(t, fresh.Rebuild(ctx, env.api.Store, paths))
	require.False(t, fresh.IsHeld(filepath.Join(env.dir, "cam2", "anything.mp4")))
	fresh.mu.Lock()
	fresh.gen++
	fresh.mu.Unlock()
	fail = true
	require.NoError(t, fresh.Rebuild(ctx, env.api.Store, paths))
	require.True(t, fresh.IsHeld(filepath.Join(env.dir, "cam2", "anything.mp4")))

	// The database failing is still the whole index's failure.
	_ = clip1
	require.Error(t, fresh.Rebuild(ctx, nil, paths))
}

// The item is saved by the time the holds are refreshed, so a request
// that has gone away must not stop the refresh.
func TestCaseHoldRefreshOutlivesTheRequest(t *testing.T) {
	env := newCaseTestEnv(t)
	ctx := context.Background()
	require.NoError(t, env.api.Store.Cases.Insert(ctx, &store.Case{ID: "c1", Title: "Gate", OpenedByJSON: "{}"}))
	require.NoError(t, env.api.Store.CaseItems.Append(ctx, &store.CaseItem{
		ID: "i1", CaseID: "c1", Kind: string(defs.CaseItemClip), CameraID: env.cam1,
		From: *env.at(70), To: *env.at(80), AddedByJSON: "{}",
	}, store.CaseItemAppend{}))
	require.False(t, IsRecordingSegmentHeld(env.segs[1]))

	gone, cancel := context.WithCancel(ctx)
	cancel()
	env.api.refreshCaseHolds(gone)
	require.True(t, IsRecordingSegmentHeld(env.segs[1]))
}

func TestCaseHoldIndexFailsClosedUntilLoaded(t *testing.T) {
	dir := t.TempDir()
	a := newTestAPI(t, dir)
	base := time.Now().Add(-3 * time.Hour).Truncate(time.Second)
	held := writeSegmentFile(t, dir, "cam1", segmentName(base))
	free := writeSegmentFile(t, dir, "cam1", segmentName(base.Add(time.Minute)))
	ctx := context.Background()

	st, err := store.Open(":memory:")
	require.NoError(t, err)
	require.NoError(t, st.Cases.Insert(ctx, &store.Case{ID: "c1", Title: "Gate", OpenedByJSON: "{}"}))
	require.NoError(t, st.CaseItems.Append(ctx, &store.CaseItem{
		ID: "i1", CaseID: "c1", Kind: string(defs.CaseItemClip), CameraID: cameraIDFromPathName("cam1"),
		From: base.Add(5 * time.Second), To: base.Add(20 * time.Second), AddedByJSON: "{}",
	}, store.CaseItemAppend{}))

	idx := newCaseHoldIndex()
	everythingHeld := func(why string) {
		t.Helper()
		for _, p := range []string{held, free, "/somewhere/else.mp4"} {
			require.True(t, idx.IsHeld(p), why+": "+p)
		}
	}
	everythingHeld("before the first load")

	require.Error(t, idx.Rebuild(ctx, nil, a.Conf.Paths))
	everythingHeld("no database")
	// Items exist but the paths are not known yet: "holds nothing"
	// would be a guess.
	require.Error(t, idx.Rebuild(ctx, st, nil))
	everythingHeld("no recording paths")

	require.NoError(t, idx.Rebuild(ctx, st, a.Conf.Paths))
	require.True(t, idx.IsHeld(held))
	require.False(t, idx.IsHeld(free))
	require.False(t, idx.IsHeld("/somewhere/else.mp4"))
	ids, loaded := idx.holders(held)
	require.True(t, loaded)
	require.Equal(t, []string{"c1"}, ids)

	// A failed rebuild keeps what was known; it never drops to
	// "nothing is held".
	require.NoError(t, st.Close())
	require.Error(t, idx.Rebuild(ctx, st, a.Conf.Paths))
	require.True(t, idx.IsHeld(held))
	require.False(t, idx.IsHeld(free))

	// The predicate every deleter asks is the clip pins or this index.
	resetCaseHoldsForTest(t)
	caseHoldsSingleton = newCaseHoldIndex()
	require.True(t, IsRecordingSegmentHeld(free), "an unloaded index holds everything")
	require.NotNil(t, recordcleaner.SegmentPinPredicate)
	require.True(t, recordcleaner.SegmentPinPredicate(free), "the sweepers' predicate is the composed one")
	loadEmptyCaseHolds()
	require.False(t, recordcleaner.SegmentPinPredicate(free))

	// With no items at all there is nothing to resolve, so the index
	// loads even before the paths are known.
	empty, err := store.Open(":memory:")
	require.NoError(t, err)
	defer empty.Close()
	idx = newCaseHoldIndex()
	require.NoError(t, idx.Rebuild(ctx, empty, nil))
	require.False(t, idx.IsHeld(free))
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// pressureSweep runs the disk-full cleanup once with a reserve no disk
// can meet, so it removes every segment it is allowed to.
func pressureSweep(t *testing.T, paths map[string]*conf.Path) {
	t.Helper()
	sw := &retention.PressureSweeper{
		PathConfs: func() map[string]*conf.Path { return paths },
		Config: func(context.Context) retention.PressureConfig {
			return retention.PressureConfig{Enabled: true, MinFreeBytes: 1 << 60}
		},
		// What core passes (segmentIsHeld): the registered predicate.
		Pinned: func(p string) bool { return recordcleaner.SegmentPinPredicate(p) },
	}
	require.NoError(t, sw.Sweep(context.Background()))
}

func TestCaseHoldsKeepFootageFromRetention(t *testing.T) {
	env := newCaseTestEnv(t)
	held := recordcleaner.SegmentPinPredicate
	c := env.newCase(t, "Back gate")
	closed, open := defs.CaseStateClosed, defs.CaseStateOpen
	patch := func(id string, state *defs.CaseState) defs.CaseDetail {
		t.Helper()
		var d defs.CaseDetail
		code, body := env.call(t, http.MethodPatch, "/v1/cases/"+id, defs.CaseUpdate{State: state}, &d)
		require.Equal(t, http.StatusOK, code, body)
		return d
	}
	holds := func(why string, want ...bool) {
		t.Helper()
		for i, p := range append(append([]string{}, env.segs...), env.seg2) {
			require.Equal(t, want[i], held(p), "%s: segment %d", why, i)
		}
	}
	holds("an empty case", false, false, false, false, false)

	// A clip from 1:10 to 2:10 uses the segments that began at 1:00
	// and 2:00.
	clip := env.addItem(t, c.ID, defs.CaseItemCreate{Kind: defs.CaseItemClip, CameraID: env.cam1, From: env.at(70), To: env.at(130)})
	holds("a clip", false, true, true, false, false)
	// Notes and events hold nothing more.
	env.addItem(t, c.ID, defs.CaseItemCreate{Kind: defs.CaseItemNote, Text: "x"})
	holds("a note", false, true, true, false, false)

	// Closing releases, and the folder says so; reopening takes back.
	d := patch(c.ID, &closed)
	holds("closed", false, false, false, false, false)
	require.Zero(t, d.HeldBytes)
	require.Zero(t, d.Items[0].HeldBytes)
	require.True(t, d.Items[0].HasFootage, "the footage is still there, just not held")
	d = patch(c.ID, &open)
	holds("reopened", false, true, true, false, false)
	require.Equal(t, fileSize(t, env.segs[1])+fileSize(t, env.segs[2]), d.HeldBytes)

	// A second case shares one segment and adds another camera's.
	other := env.newCase(t, "Side door")
	env.addItem(t, other.ID, defs.CaseItemCreate{Kind: defs.CaseItemSnapshot, CameraID: env.cam1, From: env.at(125)})
	env.addItem(t, other.ID, defs.CaseItemCreate{Kind: defs.CaseItemFrameSequence, CameraID: env.cam2, From: env.at(1), To: env.at(11), EverySeconds: 2})
	holds("two cases", false, true, true, false, true)
	ids, _ := defaultCaseHolds().holders(env.segs[2])
	require.ElementsMatch(t, []string{c.ID, other.ID}, ids)
	// Two items of one case on the same segment count it once.
	env.addItem(t, other.ID, defs.CaseItemCreate{Kind: defs.CaseItemSnapshot, CameraID: env.cam1, From: env.at(126)})
	od := env.detail(t, other.ID)
	require.Equal(t, fileSize(t, env.segs[2])+fileSize(t, env.seg2), od.HeldBytes)
	require.Equal(t, fileSize(t, env.segs[2]), od.Items[0].HeldBytes)
	require.Equal(t, fileSize(t, env.segs[2]), od.Items[2].HeldBytes)

	// Removing the clip releases only what nothing else holds.
	code, body := env.call(t, http.MethodDelete, "/v1/cases/"+c.ID+"/items/"+clip.ID, nil, nil)
	require.Equal(t, http.StatusNoContent, code, body)
	holds("clip removed", false, false, true, false, true)

	// The disk-full cleanup takes everything it is allowed to, which
	// is everything but the held segments.
	pressureSweep(t, env.api.Conf.Paths)
	require.False(t, exists(env.segs[0]))
	require.False(t, exists(env.segs[1]))
	require.True(t, exists(env.segs[2]), "held by the second case")
	require.False(t, exists(env.segs[3]))
	require.True(t, exists(env.seg2), "held by the second case")

	// Age-based retention (the record cleaner) asks the same question.
	cl := &recordcleaner.Cleaner{
		PathConfs: map[string]*conf.Path{},
		Parent:    test.NilLogger,
	}
	for _, name := range []string{"cam1", "cam2"} {
		cl.PathConfs[name] = &conf.Path{
			Name:              name,
			RecordPath:        filepath.Join(env.dir, "%path/%Y-%m-%d_%H-%M-%S-%f"),
			RecordFormat:      conf.RecordFormatFMP4,
			RecordDeleteAfter: conf.Duration(10 * time.Second),
		}
	}
	extra := writeSegmentFile(t, env.dir, "cam2", segmentName(env.base.Add(30*time.Minute)))
	cl.Initialize()
	require.Eventually(t, func() bool { return !exists(extra) }, 5*time.Second, 50*time.Millisecond,
		"the cleaner should have removed the segment nothing holds")
	cl.Close()
	require.True(t, exists(env.segs[2]))
	require.True(t, exists(env.seg2))

	// A case whose footage has gone says so, and holds nothing for it.
	gone := env.addItem(t, c.ID, defs.CaseItemCreate{Kind: defs.CaseItemClip, CameraID: env.cam1, From: env.at(10), To: env.at(20)})
	require.False(t, gone.HasFootage)
	require.Zero(t, gone.HeldBytes)

	// Deleting the case lets its footage go.
	env.role = rbac.RoleAdmin
	code, body = env.call(t, http.MethodDelete, "/v1/cases/"+other.ID, nil, nil)
	require.Equal(t, http.StatusNoContent, code, body)
	require.False(t, held(env.segs[2]))
	require.False(t, held(env.seg2))
	pressureSweep(t, env.api.Conf.Paths)
	require.False(t, exists(env.segs[2]))
	require.False(t, exists(env.seg2))
}

func TestHeldFootageCannotBeDeletedByHand(t *testing.T) {
	env := newCaseTestEnv(t)
	c := env.newCase(t, "Back gate")
	env.addItem(t, c.ID, defs.CaseItemCreate{Kind: defs.CaseItemClip, CameraID: env.cam1, From: env.at(70), To: env.at(100)})
	segID := func(path string) string { return recordingSegmentIDFor(env.cam1, path) }

	// One segment.
	code, body := env.call(t, http.MethodDelete, "/v1/recording-segments/"+segID(env.segs[1]), nil, nil)
	require.Equal(t, http.StatusConflict, code, body)
	require.Contains(t, body, "Back gate")
	require.Contains(t, body, "held by the investigation")
	require.True(t, exists(env.segs[1]))
	code, body = env.call(t, http.MethodDelete, "/v1/recording-segments/"+segID(env.segs[3]), nil, nil)
	require.Equal(t, http.StatusOK, code, "a segment nothing holds can still be deleted: "+body)
	require.False(t, exists(env.segs[3]))

	// A whole recording: refused if any part is held, and then no
	// part of it is removed.
	recs, _ := env.api.synthesize()
	recID := ""
	var parts []string
	for id, r := range recs {
		for _, s := range r.Segments {
			if s.Path == env.segs[1] {
				recID = id
			}
		}
		if recID == id {
			for _, s := range r.Segments {
				parts = append(parts, s.Path)
			}
		}
	}
	require.NotEmpty(t, recID, "the held segment belongs to a recording")
	code, body = env.call(t, http.MethodDelete, "/v1/recordings/"+recID, nil, nil)
	require.Equal(t, http.StatusConflict, code, body)
	require.Contains(t, body, "Back gate")
	for _, p := range parts {
		require.True(t, exists(p), "nothing of a held recording is removed: "+p)
	}

	// A clip being prepared holds its segments the same way.
	clipStore := defaultClipStore()
	clipStore.Put(&defs.Clip{ID: "clip-1", State: defs.ClipStateRequested}, []string{env.seg2})
	t.Cleanup(func() { clipStore.Delete("clip-1") })
	code, body = env.call(t, http.MethodDelete, "/v1/recording-segments/"+recordingSegmentIDFor(env.cam2, env.seg2), nil, nil)
	require.Equal(t, http.StatusConflict, code, body)
	require.Contains(t, body, "clip")
	require.True(t, exists(env.seg2))

	// Closed, the case holds nothing and the recording can go.
	closed := defs.CaseStateClosed
	code, body = env.call(t, http.MethodPatch, "/v1/cases/"+c.ID, defs.CaseUpdate{State: &closed}, nil)
	require.Equal(t, http.StatusOK, code, body)
	code, body = env.call(t, http.MethodDelete, "/v1/recordings/"+recID, nil, nil)
	require.Equal(t, http.StatusOK, code, body)
	for _, p := range parts {
		require.False(t, exists(p), p)
	}
}

func TestStartCaseHoldsLoadsAndFollowsPathChanges(t *testing.T) {
	resetCaseHoldsForTest(t)
	dir := t.TempDir()
	a := newTestAPI(t, dir)
	base := time.Now().Add(-3 * time.Hour).Truncate(time.Second)
	held := writeSegmentFile(t, dir, "cam1", segmentName(base))
	free := writeSegmentFile(t, dir, "cam1", segmentName(base.Add(time.Minute)))
	ctx := context.Background()

	st, err := store.Open(":memory:")
	require.NoError(t, err)
	defer st.Close()
	require.NoError(t, st.Cases.Insert(ctx, &store.Case{ID: "c1", Title: "Gate", OpenedByJSON: "{}"}))
	require.NoError(t, st.CaseItems.Append(ctx, &store.CaseItem{
		ID: "i1", CaseID: "c1", Kind: string(defs.CaseItemSnapshot), CameraID: cameraIDFromPathName("cam1"),
		From: base.Add(5 * time.Second), To: base.Add(5 * time.Second), AddedByJSON: "{}",
	}, store.CaseItemAppend{}))

	// The paths are not known when the recorder starts.
	var mu sync.Mutex
	var paths map[string]*conf.Path
	setPaths := func(p map[string]*conf.Path) {
		mu.Lock()
		paths = p
		mu.Unlock()
	}
	stop := StartCaseHolds(st, func() map[string]*conf.Path {
		mu.Lock()
		defer mu.Unlock()
		return paths
	}, test.NilLogger)
	defer stop()
	require.True(t, IsRecordingSegmentHeld(free), "nothing can be removed before the first load")
	require.True(t, IsRecordingSegmentHeld(held))
	// Core starts the holds just after handing the path manager the
	// cameras' paths. A rebuild this soon, by a handler, may still
	// read the old ones: it must not open the gate.
	require.NoError(t, defaultCaseHolds().Rebuild(ctx, st, a.Conf.Paths))
	require.True(t, IsRecordingSegmentHeld(free), "only a rebuild begun after the paths settled lifts the first load")

	settled := func() bool { return IsRecordingSegmentHeld(held) && !IsRecordingSegmentHeld(free) }
	setPaths(a.Conf.Paths)
	RefreshCaseHoldsSoon()
	require.Eventually(t, settled, 5*time.Second, 20*time.Millisecond)

	// A change of paths closes everything until the holds have been
	// worked out against the new ones.
	InvalidateCaseHolds()
	require.True(t, IsRecordingSegmentHeld(free))
	// A rebuild that was already under way does not lift that.
	stale := defaultCaseHolds().generation() - 1
	defaultCaseHolds().replace(map[string][]string{}, stale)
	require.True(t, IsRecordingSegmentHeld(free))
	// Nor does one that begins before the path manager has had its
	// moment to take the new paths, such as a handler's.
	a.Store = st
	a.refreshCaseHolds(ctx)
	require.True(t, IsRecordingSegmentHeld(free))
	require.Contains(t, a.segmentHoldReason(ctx, free), "Try again in a moment")
	RefreshCaseHoldsSoon()
	require.Eventually(t, settled, 5*time.Second, 20*time.Millisecond)

	// While the refresher runs, a handler's rebuild reads the paths
	// from the same place the sweepers do.
	got, ok := defaultCaseHolds().refresherPaths()
	require.True(t, ok)
	require.Len(t, got, len(a.Conf.Paths))

	// Stopped, there is nothing to lift an invalidation, so it is not
	// applied.
	stop()
	InvalidateCaseHolds()
	require.True(t, settled())
	_, ok = defaultCaseHolds().refresherPaths()
	require.False(t, ok)
}
