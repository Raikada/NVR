package retention

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/bluenviron/mediamtx/internal/conf"
	"github.com/bluenviron/mediamtx/internal/logger"
	"github.com/bluenviron/mediamtx/internal/recordstore"
)

// pressureStatfs is the seam tests use to fake a volume's free space.
var pressureStatfs = func(path string, st *syscall.Statfs_t) error {
	return syscall.Statfs(path, st)
}

// pressureMaxRemovalsPerSweep bounds one pass so a very large backlog
// cannot hold the sweeper for minutes; the next pass continues.
const pressureMaxRemovalsPerSweep = 5000

// PressureConfig is what the operator can set about disk-full cleanup.
type PressureConfig struct {
	// Enabled switches the cleanup on.
	Enabled bool
	// MinFreeBytes is the free space the recorder keeps on every
	// recording volume. Cleanup starts when free space drops below it
	// (or below two hours of writing at the current rate, if larger).
	MinFreeBytes int64
	// MinKeep protects the newest footage: segments that started less
	// than this long ago are never removed by this cleanup.
	MinKeep time.Duration
}

// PressureResult describes one cleanup of one volume.
type PressureResult struct {
	MountPath       string
	SegmentsRemoved int
	BytesFreed      int64
	// OldestKept is the start of the oldest segment left on the volume
	// after the cleanup; zero when nothing is left or nothing was listed.
	OldestKept time.Time
	// StillLow is true when the volume is still below its reserve
	// after the pass: everything removable is gone (the rest is held,
	// being written, or newer than MinKeep), or the per-pass limit hit.
	StillLow bool
}

// PressureSweeper deletes the oldest recording segments on a volume
// when it is nearly full, so recording never stops for lack of space.
// Age-based retention (SegmentsSweeper, recordcleaner) removes footage
// that is past its policy; this one removes footage that is still
// within policy but which the disk has no room to keep.
//
// It never removes a segment that is being written, one a hold covers
// (Pinned), or one newer than PressureConfig.MinKeep.
type PressureSweeper struct {
	// PathConfs returns the current path configuration.
	PathConfs func() map[string]*conf.Path
	// Config returns the operator's settings; read on every pass.
	Config func(ctx context.Context) PressureConfig
	// Pinned reports whether a segment file is held (a clip or a case
	// item uses it). Optional.
	Pinned func(segmentPath string) bool
	// Report is called once per volume that had segments removed, or
	// that stayed low. Optional.
	Report func(ctx context.Context, res PressureResult)
	// Tiers, when set, is asked once per volume that needs cleaning for the segments to take
	// first: 0 before 1 before every other segment, by path. nil or an empty map means the
	// oldest first, as without it.
	Tiers func(ctx context.Context) map[string]int
	// Every is the interval between passes; 0 means one minute.
	Every time.Duration
	// Logger is optional.
	Logger logger.Writer

	mu    sync.Mutex
	rates map[string]*pressureRate
	// lowReported remembers the volumes already reported as StillLow
	// with nothing removed, so the report is not repeated every pass.
	lowReported map[string]bool
}

type pressureRate struct {
	usedBytes   int64
	at          time.Time
	bytesPerSec float64
}

// Name implements Sweeper.
func (s *PressureSweeper) Name() string { return "pressure" }

// Interval implements Sweeper.
func (s *PressureSweeper) Interval() time.Duration {
	if s.Every > 0 {
		return s.Every
	}
	return time.Minute
}

// Sweep implements Sweeper.
func (s *PressureSweeper) Sweep(ctx context.Context) error {
	if s.PathConfs == nil || s.Config == nil {
		return nil
	}
	cfg := s.Config(ctx)
	confs := s.PathConfs()
	if len(confs) == 0 {
		return nil
	}

	byVolume := map[string][]pressurePath{}
	for _, name := range recordstore.FindAllPathsWithSegments(confs) {
		pc, _, err := conf.FindPathConf(confs, name)
		if err != nil || pc == nil {
			continue
		}
		// Not substituting %path: the root stops at the first templated
		// component, so every camera on a volume shares one root.
		root := pressureVolumeRoot(pc.RecordPath)
		if root == "" {
			continue
		}
		byVolume[root] = append(byVolume[root], pressurePath{name: name, conf: pc})
	}

	roots := make([]string, 0, len(byVolume))
	for r := range byVolume {
		roots = append(roots, r)
	}
	sort.Strings(roots)

	now := time.Now()
	for _, root := range roots {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		s.sweepVolume(ctx, cfg, root, byVolume[root], now)
	}
	return nil
}

type pressurePath struct {
	name string
	conf *conf.Path
}

type pressureSegment struct {
	path  string
	start time.Time
}

func (s *PressureSweeper) sweepVolume(
	ctx context.Context, cfg PressureConfig, root string, paths []pressurePath, now time.Time,
) {
	capacity, free, ok := pressureSample(root)
	if !ok {
		return
	}
	// The rate is tracked even while the cleanup is off or idle, so it
	// is already known the moment the volume gets low.
	rate := s.observeRate(root, capacity-free, now)
	if !cfg.Enabled {
		return
	}

	reserve := cfg.MinFreeBytes
	if twoHours := int64(rate * 7200); twoHours > reserve {
		reserve = twoHours
	}
	if reserve <= 0 || free >= reserve {
		s.clearLow(root)
		return
	}
	// Free a margin past the reserve so the next pass does not start
	// again at once: an hour of writing, or a tenth of the reserve.
	margin := int64(rate * 3600)
	if tenth := reserve / 10; tenth > margin {
		margin = tenth
	}
	need := reserve + margin - free

	var segs []pressureSegment
	for _, p := range paths {
		found, err := recordstore.FindSegments(p.conf, p.name, nil, nil)
		if err != nil {
			if !errors.Is(err, recordstore.ErrNoSegmentsFound) && s.Logger != nil {
				s.Logger.Log(logger.Warn, "[retention.pressure] list %s: %v", p.name, err)
			}
			continue
		}
		for _, seg := range found {
			segs = append(segs, pressureSegment{path: seg.Fpath, start: seg.Start})
		}
	}
	sort.Slice(segs, func(i, j int) bool { return segs[i].start.Before(segs[j].start) })

	// Footage with nothing in it goes first when the caller knows of
	// any. Within a rank the oldest still goes first.
	ranked := false
	if s.Tiers != nil && len(segs) > 0 {
		if ranks := s.Tiers(ctx); len(ranks) > 0 {
			ranked = true
			sort.SliceStable(segs, func(i, j int) bool {
				return pressureRank(ranks, segs[i].path) < pressureRank(ranks, segs[j].path)
			})
		}
	}

	res := PressureResult{MountPath: root}
	newestRemovable := now.Add(-cfg.MinKeep)
	var freed int64
	kept := make([]pressureSegment, 0, 8)
	i := 0
	for ; i < len(segs); i++ {
		if freed >= need || res.SegmentsRemoved >= pressureMaxRemovalsPerSweep || ctx.Err() != nil {
			break
		}
		seg := segs[i]
		if !seg.start.Before(newestRemovable) {
			if ranked {
				// Not in time order: older segments may still follow.
				kept = append(kept, seg)
				continue
			}
			// Sorted by start: everything after this is newer still.
			break
		}
		if recordstore.IsCurrentSegment(seg.path) || (s.Pinned != nil && s.Pinned(seg.path)) {
			kept = append(kept, seg)
			continue
		}
		info, err := os.Stat(seg.path)
		if err != nil {
			continue
		}
		if err := os.Remove(seg.path); err != nil {
			if !os.IsNotExist(err) {
				kept = append(kept, seg)
				if s.Logger != nil {
					s.Logger.Log(logger.Warn, "[retention.pressure] remove %s: %v", seg.path, err)
				}
			}
			continue
		}
		freed += info.Size()
		res.SegmentsRemoved++
	}
	res.BytesFreed = freed
	res.StillLow = freed < need
	switch {
	case ranked:
		// The list is not in time order: the oldest of what was kept
		// and of what the pass did not reach.
		for _, seg := range append(kept, segs[i:]...) {
			if res.OldestKept.IsZero() || seg.start.Before(res.OldestKept) {
				res.OldestKept = seg.start
			}
		}
	case len(kept) > 0:
		res.OldestKept = kept[0].start
	case i < len(segs):
		res.OldestKept = segs[i].start
	}

	if res.SegmentsRemoved > 0 {
		pressureRemoveEmptyDirs(paths)
		// What was removed must not count as "nothing written" when
		// the next sample is compared with this one.
		s.forgetSample(root)
		if s.Logger != nil {
			what := fmt.Sprintf("removed the %d oldest segments", res.SegmentsRemoved)
			if ranked {
				what = fmt.Sprintf("removed %d segments, footage with nothing in it first", res.SegmentsRemoved)
			}
			s.Logger.Log(logger.Warn,
				"[retention.pressure] %s was low on space (%d MiB free, %d MiB wanted): %s, %d MiB",
				root, free>>20, reserve>>20, what, freed>>20)
		}
	}

	if res.SegmentsRemoved == 0 {
		if !s.markLow(root) {
			return // already reported, nothing new to say
		}
		if s.Logger != nil {
			s.Logger.Log(logger.Warn,
				"[retention.pressure] %s is low on space (%d MiB free, %d MiB wanted) and no footage can be removed",
				root, free>>20, reserve>>20)
		}
	} else if !res.StillLow {
		s.clearLow(root)
	}
	if s.Report != nil {
		s.Report(ctx, res)
	}
}

// pressureRank is a segment's place in the order of removal: 0 and 1
// from the caller's map, 2 for every other segment and for any other
// value in the map.
func pressureRank(ranks map[string]int, path string) int {
	if r, ok := ranks[path]; ok && (r == 0 || r == 1) {
		return r
	}
	return 2
}

// observeRate records the volume's used bytes and returns how fast it
// has been filling, in bytes per second, smoothed over passes. Passes
// in which the volume shrank (a cleanup, another program deleting)
// leave the rate as it was.
func (s *PressureSweeper) observeRate(root string, used int64, now time.Time) float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rates == nil {
		s.rates = map[string]*pressureRate{}
	}
	r := s.rates[root]
	if r == nil {
		s.rates[root] = &pressureRate{usedBytes: used, at: now}
		return 0
	}
	if r.at.IsZero() {
		r.usedBytes, r.at = used, now
		return r.bytesPerSec
	}
	secs := now.Sub(r.at).Seconds()
	if secs < 1 {
		return r.bytesPerSec
	}
	if delta := used - r.usedBytes; delta > 0 {
		inst := float64(delta) / secs
		if r.bytesPerSec == 0 {
			r.bytesPerSec = inst
		} else {
			r.bytesPerSec = 0.7*r.bytesPerSec + 0.3*inst
		}
	}
	r.usedBytes, r.at = used, now
	return r.bytesPerSec
}

func (s *PressureSweeper) forgetSample(root string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r := s.rates[root]; r != nil {
		r.at = time.Time{}
	}
}

// markLow returns true the first time a volume is seen low with
// nothing removable.
func (s *PressureSweeper) markLow(root string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lowReported == nil {
		s.lowReported = map[string]bool{}
	}
	if s.lowReported[root] {
		return false
	}
	s.lowReported[root] = true
	return true
}

func (s *PressureSweeper) clearLow(root string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.lowReported, root)
}

// pressureSample returns a volume's size and the space left for the
// recorder's user. ok is false when the volume cannot be read (not
// created yet, unmounted).
func pressureSample(root string) (capacity, free int64, ok bool) {
	var st syscall.Statfs_t
	if err := pressureStatfs(root, &st); err != nil {
		return 0, 0, false
	}
	bsize := int64(st.Bsize)
	if bsize <= 0 {
		bsize = 4096
	}
	capacity = int64(st.Blocks) * bsize //nolint:gosec
	free = int64(st.Bavail) * bsize     //nolint:gosec
	if capacity <= 0 {
		return 0, 0, false
	}
	if free > capacity {
		free = capacity
	}
	return capacity, free, true
}

// pressureVolumeRoot is the directory prefix of a record path before
// its first templated component, absolute. It matches the volume
// roots used by recordcleaner and /v1/storage-volumes.
func pressureVolumeRoot(recordPath string) string {
	recordPath = strings.TrimRight(recordPath, "/")
	if recordPath == "" {
		return ""
	}
	parts := strings.Split(recordPath, "/")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if strings.Contains(p, "%") {
			break
		}
		out = append(out, p)
	}
	if len(out) == 0 {
		return ""
	}
	root := strings.Join(out, "/")
	if root == "" {
		root = "/"
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return ""
	}
	return abs
}

// pressureRemoveEmptyDirs removes the date directories a cleanup left
// empty. os.Remove fails on a directory that still has files.
func pressureRemoveEmptyDirs(paths []pressurePath) {
	for _, p := range paths {
		recordPath := strings.ReplaceAll(p.conf.RecordPath, "%path", p.name)
		common := recordstore.CommonPath(recordPath)
		var dirs []string
		filepath.WalkDir(common, func(fpath string, d os.DirEntry, err error) error { //nolint:errcheck
			if err == nil && d.IsDir() && fpath != common {
				dirs = append(dirs, fpath)
			}
			return nil
		})
		// Deepest first, so a parent emptied by its children goes too.
		for i := len(dirs) - 1; i >= 0; i-- {
			os.Remove(dirs[i]) //nolint:errcheck
		}
	}
}
