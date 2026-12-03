// Package api: retention holds of investigations.
//
// A clip, snapshot or frame-sequence item of an open case keeps the
// recording segments it uses from being removed. Everything that
// deletes segments asks one predicate (recordcleaner.SegmentPinPredicate),
// thousands of times per pass, so the holds are kept here as an
// in-memory set of segment paths, rebuilt from the database whenever a
// case changes and every few minutes.
package api //nolint:revive

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bluenviron/mediamtx/internal/conf"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/logger"
	"github.com/bluenviron/mediamtx/internal/recordstore"
	"github.com/bluenviron/mediamtx/internal/store"
)

const (
	// caseHoldRefreshEvery is how often the index is rebuilt with no
	// case having changed: recording paths and the configuration can
	// change under it.
	caseHoldRefreshEvery = 10 * time.Minute
	// caseHoldRetryEvery is how soon a load is tried again while the
	// index has never loaded. Until it has, nothing can be removed.
	caseHoldRetryEvery = 15 * time.Second
	// caseHoldKickDelay is how long the refresher waits after being
	// told the recording paths changed before it reads them.
	caseHoldKickDelay = 250 * time.Millisecond
	// caseSegmentLookBack is the least distance before a moment at
	// which the segment holding it may have started. Segment ends are
	// not known, only starts. findSegmentsForClip uses this hour for
	// every camera; a hold looks further back on a camera set to record
	// longer segments (see caseLookBackFor).
	caseSegmentLookBack = time.Hour
	// caseSegmentLookBackMax is the longest segment the configuration
	// allows, used when a camera's own setting cannot be read.
	caseSegmentLookBackMax = 24 * time.Hour
	// caseSegmentOverrun is how much longer than its setting a segment
	// may run: it ends at the first key frame after its time is up.
	caseSegmentOverrun = time.Minute
	// caseHoldRebuildTimeout bounds the rebuild a handler runs after a
	// change is saved. It no longer ends with the request, so it needs
	// an end of its own.
	caseHoldRebuildTimeout = 30 * time.Second
)

// caseFindSegments lists a camera's segments. Tests replace it to make
// one camera's disk unreadable.
var caseFindSegments = recordstore.FindSegments

// caseLookBackFor returns how long before a moment the segment holding
// it may have started on this camera: the segment length the camera
// records with, plus the overrun, and never less than the hour the
// clip pipeline assumes (the setting may have been longer when the
// footage was recorded). A hold that misses the segment is footage
// lost, so with no usable setting it is the longest a segment can be.
func caseLookBackFor(pathConf *conf.Path) time.Duration {
	if pathConf == nil || pathConf.RecordSegmentDuration <= 0 {
		return caseSegmentLookBackMax
	}
	d := time.Duration(pathConf.RecordSegmentDuration) + caseSegmentOverrun
	if d < caseSegmentLookBack {
		return caseSegmentLookBack
	}
	return d
}

// caseRecordingDir returns the directory every segment of a camera
// lies under: the one FindSegments walks.
func caseRecordingDir(pathConf *conf.Path, name string) string {
	recordPath := recordstore.PathAddExtension(
		strings.ReplaceAll(pathConf.RecordPath, "%path", name), pathConf.RecordFormat)
	recordPath, _ = filepath.Abs(recordPath)
	return recordstore.CommonPath(recordPath)
}

// caseItemHoldsFootage reports whether an item of this kind uses
// recorded footage, and so holds segments while its case is open.
func caseItemHoldsFootage(kind string) bool {
	switch defs.CaseItemKind(kind) {
	case defs.CaseItemClip, defs.CaseItemSnapshot, defs.CaseItemFrameSequence:
		return true
	}
	return false
}

// segmentsCovering picks, from one camera's segments sorted by start,
// the ones holding footage of [from, to]: every segment starting
// inside the range, and the one already being written when it began.
// With instant set only that one segment is returned (a snapshot).
//
// The segment being written at from is the last one starting at or
// before it, however long ago that was, up to lookBack: the longest a
// segment of this camera can be. Further back than that, from fell in
// a gap in the recording. findSegmentsForClip does the same with a
// fixed hour, so on a camera recording segments longer than an hour a
// hold can take in one segment more than a clip would read; holding
// less than an item shows would lose its footage.
func segmentsCovering(all []segmentLookup, from, to time.Time, instant bool, lookBack time.Duration) []segmentLookup {
	// first is the index of the first segment starting after from.
	first := sort.Search(len(all), func(i int) bool { return all[i].started.After(from) })
	var out []segmentLookup
	if first > 0 && from.Sub(all[first-1].started) <= lookBack {
		out = append(out, all[first-1])
	}
	if instant {
		return out
	}
	for i := first; i < len(all) && all[i].started.Before(to); i++ {
		out = append(out, all[i])
	}
	return out
}

// caseSegmentLister lists cameras' recorded segments for case items.
// It remembers each camera's listing, so resolving many items costs
// one directory walk per camera. Make a new one for each pass; it is
// not safe for concurrent use.
type caseSegmentLister struct {
	paths    map[string]*conf.Path
	idToName map[string]string
	// found are path names that exist only on disk, under a wildcard
	// path of the configuration; looked up once, when first needed.
	found  map[string]string
	byCam  map[string][]segmentLookup
	errCam map[string]error
	// lookBack and dirs are filled in for each camera as it is listed.
	lookBack map[string]time.Duration
	dirs     map[string]string
}

func newCaseSegmentLister(paths map[string]*conf.Path) *caseSegmentLister {
	idToName, _ := cameraIDMaps(paths)
	return &caseSegmentLister{
		paths:    paths,
		idToName: idToName,
		byCam:    map[string][]segmentLookup{},
		errCam:   map[string]error{},
		lookBack: map[string]time.Duration{},
		dirs:     map[string]string{},
	}
}

// pathName resolves a camera id to its recording path name.
func (l *caseSegmentLister) pathName(cameraID string) (string, bool) {
	if name, ok := l.idToName[cameraID]; ok {
		if p := l.paths[name]; p != nil && p.Regexp == nil {
			return name, true
		}
	}
	if l.found == nil {
		l.found = map[string]string{}
		for _, name := range recordstore.FindAllPathsWithSegments(l.paths) {
			l.found[cameraIDFromPathName(name)] = name
		}
	}
	name, ok := l.found[cameraID]
	return name, ok
}

// camera returns every recorded segment of a camera, oldest first. A
// camera that is gone or has recorded nothing has none; only a failure
// to read the disk is an error.
func (l *caseSegmentLister) camera(cameraID string) ([]segmentLookup, error) {
	if segs, ok := l.byCam[cameraID]; ok {
		return segs, l.errCam[cameraID]
	}
	segs, err := l.list(cameraID)
	l.byCam[cameraID], l.errCam[cameraID] = segs, err
	return segs, err
}

func (l *caseSegmentLister) list(cameraID string) ([]segmentLookup, error) {
	name, ok := l.pathName(cameraID)
	if !ok {
		return nil, nil
	}
	pathConf, _, err := conf.FindPathConf(l.paths, name)
	if err != nil {
		return nil, nil //nolint:nilerr // no path, so nothing recorded
	}
	l.lookBack[cameraID] = caseLookBackFor(pathConf)
	l.dirs[cameraID] = caseRecordingDir(pathConf, name)
	found, err := caseFindSegments(pathConf, name, nil, nil)
	if err != nil {
		if errors.Is(err, recordstore.ErrNoSegmentsFound) || errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("list the recordings of camera %s: %w", cameraID, err)
	}
	out := make([]segmentLookup, 0, len(found))
	for _, s := range found {
		out = append(out, segmentLookup{
			id:       recordingSegmentIDFor(cameraID, s.Fpath),
			path:     s.Fpath,
			started:  s.Start,
			cameraID: cameraID,
		})
	}
	return out, nil
}

// forItem returns the segments an item uses: none for a kind that has
// no footage.
func (l *caseSegmentLister) forItem(kind, cameraID string, from, to time.Time) ([]segmentLookup, error) {
	if !caseItemHoldsFootage(kind) || cameraID == "" || from.IsZero() {
		return nil, nil
	}
	all, err := l.camera(cameraID)
	if err != nil {
		return nil, err
	}
	instant := defs.CaseItemKind(kind) == defs.CaseItemSnapshot || to.IsZero() || !to.After(from)
	return segmentsCovering(all, from, to, instant, l.lookBack[cameraID]), nil
}

// caseHoldCamera is what the index knows about one camera that open
// cases have footage items on.
type caseHoldCamera struct {
	// items names the camera's footage items (their ids, sorted) as of
	// the pass that last listed its recordings.
	items string
	// paths are the segments those items hold, each with the cases
	// holding it, from that pass; gen is the generation it ran in.
	paths map[string][]string
	gen   uint64
	// settled is false when that pass began too soon after a change of
	// paths to be sure it read the new ones; its listing is then not
	// one to fall back on.
	settled bool
	// err is why the camera's recordings could not be listed in the
	// latest pass; nil when they could.
	err error
	// dir is set when everything under the camera's recording
	// directory is held because its recordings cannot be listed.
	dir string
}

// caseHoldIndex is the set of segment files that open cases hold.
type caseHoldIndex struct {
	mu sync.RWMutex
	// loaded is false until the index has been built from the
	// database once. Until then every path counts as held: after a
	// restart a sweeper must not get in before the holds are known.
	loaded bool
	// held maps a segment path to the cases holding it.
	held map[string][]string
	// cams is the latest pass's account of each camera with footage
	// items. A stored value is never changed, only replaced.
	cams map[string]*caseHoldCamera
	// whole are directories under which every file is held, each
	// ending in a path separator: the cameras whose recordings could
	// not be listed and for which no earlier listing can be trusted.
	whole []string
	// warnings are sentences about cameras that began to fail, waiting
	// for whoever ran the rebuild to log them.
	warnings []string
	// gen counts invalidations. A rebuild that began before one must
	// not mark the index loaded: it may have read the old paths.
	gen uint64
	// invalidatedAt is when the index was last invalidated. The path
	// manager takes new paths a moment after it is handed them, so a
	// rebuild that begins sooner than caseHoldKickDelay after this may
	// still read the old ones and must not mark the index loaded,
	// whoever runs it. The refresher's rebuild, which waits that long
	// after its kick, is the one that does.
	invalidatedAt time.Time

	// rebuildMu lets one rebuild run at a time, so the one that
	// finishes last is the one that read the database last.
	rebuildMu sync.Mutex

	// paths and kick belong to the refresher StartCaseHolds runs; both
	// are nil when none is running (tests, tools). paths is where the
	// sweepers get the recording paths from, so holds are worked out
	// against exactly what a sweeper can reach.
	paths func() map[string]*conf.Path
	kick  chan struct{}
}

func newCaseHoldIndex() *caseHoldIndex {
	return &caseHoldIndex{held: map[string][]string{}}
}

// IsHeld reports whether an open case holds the segment file. It is a
// map lookup: sweepers ask it for every file they consider.
func (x *caseHoldIndex) IsHeld(segmentPath string) bool {
	x.mu.RLock()
	defer x.mu.RUnlock()
	if !x.loaded {
		return true
	}
	if _, ok := x.held[segmentPath]; ok {
		return true
	}
	return x.underUnreadableCamera(segmentPath)
}

// underUnreadableCamera reports whether the file belongs to a camera
// held as a whole. The caller holds mu.
func (x *caseHoldIndex) underUnreadableCamera(segmentPath string) bool {
	for _, dir := range x.whole {
		if strings.HasPrefix(segmentPath, dir) {
			return true
		}
	}
	return false
}

// heldUnread reports whether the file is held only because its
// camera's recordings could not be listed.
func (x *caseHoldIndex) heldUnread(segmentPath string) bool {
	x.mu.RLock()
	defer x.mu.RUnlock()
	return x.loaded && len(x.held[segmentPath]) == 0 && x.underUnreadableCamera(segmentPath)
}

// takeWarnings returns the sentences about cameras that began to fail
// since it was last called.
func (x *caseHoldIndex) takeWarnings() []string {
	x.mu.Lock()
	defer x.mu.Unlock()
	w := x.warnings
	x.warnings = nil
	return w
}

// holders returns the ids of the cases holding a segment file, and
// whether the index has loaded at all.
func (x *caseHoldIndex) holders(segmentPath string) ([]string, bool) {
	x.mu.RLock()
	defer x.mu.RUnlock()
	return x.held[segmentPath], x.loaded
}

func (x *caseHoldIndex) isLoaded() bool {
	x.mu.RLock()
	defer x.mu.RUnlock()
	return x.loaded
}

func (x *caseHoldIndex) generation() uint64 {
	x.mu.RLock()
	defer x.mu.RUnlock()
	return x.gen
}

// begin returns what a rebuild starting now needs to remember: the
// generation, whether a rebuild starting now may mark the index loaded
// (see invalidatedAt), and the cameras as the last pass left them.
func (x *caseHoldIndex) begin() (gen uint64, mayLoad bool, cams map[string]*caseHoldCamera) {
	x.mu.RLock()
	defer x.mu.RUnlock()
	mayLoad = x.invalidatedAt.IsZero() || time.Since(x.invalidatedAt) >= caseHoldKickDelay
	return x.gen, mayLoad, x.cams
}

// replace installs a rebuilt set. gen is the generation the rebuild
// started in; if the index was invalidated since, the set is kept but
// everything stays held until a rebuild that began afterwards lands.
func (x *caseHoldIndex) replace(held map[string][]string, gen uint64) {
	x.install(held, nil, nil, gen, true)
}

func (x *caseHoldIndex) install(held map[string][]string, cams map[string]*caseHoldCamera, warnings []string, gen uint64, mayLoad bool) {
	var whole []string
	for _, cam := range cams {
		if cam.dir != "" {
			whole = append(whole, strings.TrimRight(cam.dir, `/\`)+string(filepath.Separator))
		}
	}
	x.mu.Lock()
	x.held, x.cams, x.whole = held, cams, whole
	x.warnings = append(x.warnings, warnings...)
	if x.gen == gen && mayLoad {
		x.loaded = true
	}
	x.mu.Unlock()
}

// refresherPaths returns the recording paths as the running refresher
// sees them, or false when none is running.
func (x *caseHoldIndex) refresherPaths() (map[string]*conf.Path, bool) {
	x.mu.RLock()
	fn := x.paths
	x.mu.RUnlock()
	if fn == nil {
		return nil, false
	}
	return fn(), true
}

// Rebuild reads every footage item of every open case and replaces
// the index with the segments they use now.
//
// When the database cannot be read, or the recording paths are not
// known, the index is left exactly as it was: the holds it had stay,
// and an index that never loaded keeps holding everything.
//
// A camera whose recordings cannot be listed (a directory that cannot
// be read, a failing disk) is another matter. Failing the whole rebuild
// for it would be wrong both ways: footage just added to a case on a
// healthy camera would not be held, and after a restart or a change of
// paths, when the index holds everything until it loads, retention
// would stop for every camera and the disk would fill. So the rest is
// rebuilt and the index loads, and for the camera that failed:
//
//   - if its recordings were listed before, under the same recording
//     paths, and it has the same footage items now as then, the
//     segments held then are exactly the ones to hold now, and they are
//     kept. Nothing an item uses is released and nothing else is held.
//   - otherwise (no earlier listing, the paths changed since, or an
//     item was added or removed) which of its files the items use
//     cannot be known, so every file under the camera's recording
//     directory is held until it can be listed again. Holding too much
//     of one camera for a while costs disk space; holding too little
//     loses footage a case shows, which cannot be undone.
func (x *caseHoldIndex) Rebuild(ctx context.Context, st *store.Store, paths map[string]*conf.Path) error {
	if st == nil {
		return errors.New("the database is not open")
	}
	x.rebuildMu.Lock()
	defer x.rebuildMu.Unlock()
	gen, mayLoad, before := x.begin()

	items, err := st.CaseItems.ListLight(ctx, store.CaseStateOpen)
	if err != nil {
		return fmt.Errorf("read the items of open investigations: %w", err)
	}
	cams := map[string]*caseHoldCamera{}
	itemIDs := map[string][]string{}
	var lister *caseSegmentLister
	for _, it := range items {
		if !caseItemHoldsFootage(it.Kind) {
			continue
		}
		if lister == nil {
			// Without the recording paths the items cannot be turned
			// into files, and "holds nothing" would be a guess.
			if paths == nil {
				return errors.New("the recording paths are not loaded yet")
			}
			lister = newCaseSegmentLister(paths)
		}
		if it.CameraID == "" || it.From.IsZero() {
			continue
		}
		cam := cams[it.CameraID]
		if cam == nil {
			cam = &caseHoldCamera{paths: map[string][]string{}, gen: gen, settled: mayLoad}
			cams[it.CameraID] = cam
		}
		itemIDs[it.CameraID] = append(itemIDs[it.CameraID], it.ID)
		if cam.err != nil {
			continue
		}
		segs, err := lister.forItem(it.Kind, it.CameraID, it.From, it.To)
		if err != nil {
			cam.err = err
			continue
		}
		for _, s := range segs {
			if ids := cam.paths[s.path]; len(ids) == 0 || ids[len(ids)-1] != it.CaseID {
				// Items arrive grouped by case, so a case is listed
				// once per path.
				cam.paths[s.path] = append(ids, it.CaseID)
			}
		}
	}

	held := map[string][]string{}
	var warnings []string
	for id, cam := range cams {
		sort.Strings(itemIDs[id])
		cam.items = strings.Join(itemIDs[id], ",")
		was := before[id]
		if cam.err != nil {
			kept := was != nil && was.dir == "" && was.settled && was.gen == gen && was.items == cam.items
			if kept {
				cam.paths, cam.settled = was.paths, true
			} else {
				cam.paths, cam.dir = nil, lister.dirs[id]
				if cam.dir == "" {
					// Not even where the camera records is known, so
					// nothing can be held for it: keep the old index.
					return cam.err
				}
			}
			// Said once when a camera starts failing, not at every pass
			// while it goes on.
			if was == nil || was.err == nil {
				what := "none of that camera's recordings will be removed until they can be"
				if kept {
					what = "the footage its items held before stays held"
				}
				warnings = append(warnings, fmt.Sprintf("%v; %s", cam.err, what))
			}
		} else if was != nil && was.err != nil {
			warnings = append(warnings, fmt.Sprintf("the recordings of camera %s can be listed again", id))
		}
		for path, ids := range cam.paths {
			held[path] = append(held[path], ids...)
		}
	}
	x.install(held, cams, warnings, gen, mayLoad)
	return nil
}

var (
	caseHoldsOnce      sync.Once
	caseHoldsSingleton *caseHoldIndex
)

// defaultCaseHolds is the index the segment predicate reads. Like the
// clip store it is one per process, because the predicate is.
func defaultCaseHolds() *caseHoldIndex {
	caseHoldsOnce.Do(func() { caseHoldsSingleton = newCaseHoldIndex() })
	return caseHoldsSingleton
}

// IsRecordingSegmentHeld reports whether a recording segment must be
// kept: a clip being prepared uses it, or an open investigation does.
// It is the predicate every segment deleter asks. Until the
// investigations' holds have been loaded once it answers true for
// every file.
func IsRecordingSegmentHeld(segmentPath string) bool {
	return IsRecordingSegmentPinnedByClip(segmentPath) || defaultCaseHolds().IsHeld(segmentPath)
}

// StartCaseHolds loads the investigations' holds and keeps them fresh
// until the returned function is called. Core calls it once the
// database is open. The first load is tried before it returns; if it
// fails it is retried every few seconds, and meanwhile no recording
// segment can be removed.
//
// pathConfs returns the recording paths as they are now, the same
// ones the sweepers use.
func StartCaseHolds(st *store.Store, pathConfs func() map[string]*conf.Path, log logger.Writer) func() {
	idx := defaultCaseHolds()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	kick := make(chan struct{}, 1)

	// Whatever the index held belongs to an earlier run of the
	// recorder in this process; start closed again.
	idx.mu.Lock()
	idx.loaded = false
	idx.gen++
	// Core starts this straight after handing the path manager the
	// cameras' paths, which it takes a moment to apply: the same
	// position as after InvalidateCaseHolds.
	idx.invalidatedAt = time.Now()
	idx.paths, idx.kick = pathConfs, kick
	idx.mu.Unlock()

	load := func() {
		var paths map[string]*conf.Path
		if pathConfs != nil {
			paths = pathConfs()
		}
		err := idx.Rebuild(ctx, st, paths)
		warnings := idx.takeWarnings()
		if log == nil {
			return
		}
		for _, w := range warnings {
			log.Log(logger.Warn, "[cases] %s", w)
		}
		if err != nil && ctx.Err() == nil {
			if idx.isLoaded() {
				log.Log(logger.Warn, "[cases] footage holds were not refreshed, keeping the previous ones: %v", err)
			} else {
				log.Log(logger.Warn, "[cases] footage holds are not loaded yet, so no recording will be removed: %v", err)
			}
		}
	}
	// This first pass reports a database that cannot be read at once.
	// It does not let anything be removed yet: the pass queued here,
	// which reads the paths once the path manager has them, does.
	load()
	kick <- struct{}{}

	go func() {
		defer close(done)
		for {
			wait := caseHoldRefreshEvery
			if !idx.isLoaded() {
				wait = caseHoldRetryEvery
			}
			t := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				t.Stop()
				return
			case <-kick:
				t.Stop()
				// The path manager takes new paths in a moment after
				// it is handed them; read them once it has.
				select {
				case <-ctx.Done():
					return
				case <-time.After(caseHoldKickDelay):
				}
			case <-t.C:
			}
			load()
		}
	}()

	var once sync.Once
	return func() {
		once.Do(func() {
			cancel()
			<-done
			idx.mu.Lock()
			idx.paths, idx.kick = nil, nil
			idx.mu.Unlock()
		})
	}
}

// InvalidateCaseHolds makes every recording segment count as held
// until the holds have been worked out again. Core calls it just
// before the set of recording paths changes: a camera whose path
// comes back brings its old recordings back within a sweeper's reach,
// and an investigation may hold some of them. Follow it with
// RefreshCaseHoldsSoon. It does nothing when no refresher is running,
// since nothing would lift it again.
func InvalidateCaseHolds() {
	idx := defaultCaseHolds()
	idx.mu.Lock()
	if idx.kick != nil {
		idx.loaded = false
		idx.gen++
		idx.invalidatedAt = time.Now()
	}
	idx.mu.Unlock()
}

// RefreshCaseHoldsSoon asks the running refresher to rebuild the holds
// now instead of at its next turn. It returns at once.
func RefreshCaseHoldsSoon() {
	idx := defaultCaseHolds()
	idx.mu.RLock()
	kick := idx.kick
	idx.mu.RUnlock()
	if kick != nil {
		select {
		case kick <- struct{}{}:
		default: // one is already waiting
		}
	}
}

// confPaths returns the recording paths of the configuration in use.
func (a *API) confPaths() map[string]*conf.Path {
	a.mutex.RLock()
	defer a.mutex.RUnlock()
	if a.Conf == nil {
		return nil
	}
	return a.Conf.Paths
}

// refreshCaseHolds rebuilds the hold index after a case or one of its
// items changed. The change is already saved, so the rebuild does not
// stop when the request does: a client that hangs up, or an assistant
// turn that is stopped, just after adding footage must not leave that
// footage unheld. A failure is logged and leaves the previous holds in
// place, and the refresher is asked to try again in a moment rather
// than at its next turn.
func (a *API) refreshCaseHolds(ctx context.Context) {
	if a.Store == nil {
		return
	}
	idx := defaultCaseHolds()
	paths, ok := idx.refresherPaths()
	if !ok {
		paths = a.confPaths()
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), caseHoldRebuildTimeout)
	defer cancel()
	err := idx.Rebuild(ctx, a.Store, paths)
	for _, w := range idx.takeWarnings() {
		a.Log(logger.Warn, "footage holds of investigations: %s", w)
	}
	if err != nil {
		a.Log(logger.Warn, "footage holds of investigations were not refreshed: %v", err)
		RefreshCaseHoldsSoon()
	}
}

// segmentHoldReason says why a segment file may not be deleted by
// hand, as a sentence for the person asking, or "" when it is free.
// The two DELETE endpoints for recordings ask it; the sweepers ask
// IsRecordingSegmentHeld.
func (a *API) segmentHoldReason(ctx context.Context, segmentPath string) string {
	if IsRecordingSegmentPinnedByClip(segmentPath) {
		return "This footage is being used by a clip export. Delete the clip first, or wait for it to finish."
	}
	if a.Store == nil {
		// No database, so no investigations exist on this recorder.
		return ""
	}
	idx := defaultCaseHolds()
	if !idx.isLoaded() {
		a.refreshCaseHolds(ctx)
	}
	ids, loaded := idx.holders(segmentPath)
	if !loaded {
		return "The recorder is still working out which footage investigations hold. Try again in a moment."
	}
	if len(ids) == 0 {
		if idx.heldUnread(segmentPath) {
			return "The recorder could not read this camera's recordings to work out which of them investigations hold, so none can be deleted for now. Check the recordings disk, then try again."
		}
		return ""
	}
	title := ""
	if c, err := a.Store.Cases.Get(ctx, ids[0]); err == nil {
		title = c.Title
	}
	switch {
	case title != "" && len(ids) == 1:
		return fmt.Sprintf("This footage is held by the investigation %q. Close or delete the investigation, or remove the item that uses it, then try again.", title)
	case title != "":
		return fmt.Sprintf("This footage is held by %d open investigations, including %q. Close them or remove the items that use it, then try again.", len(ids), title)
	}
	return "This footage is held by an open investigation. Close it or remove the item that uses it, then try again."
}
