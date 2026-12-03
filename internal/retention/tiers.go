package retention

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"time"

	"github.com/bluenviron/mediamtx/internal/conf"
	"github.com/bluenviron/mediamtx/internal/logger"
	"github.com/bluenviron/mediamtx/internal/recordstore"
	"github.com/bluenviron/mediamtx/internal/store"
)

// TierFloor is the youngest footage the tier pass ever removes.
const TierFloor = 24 * time.Hour

// The shortest time footage with only movement is kept.
const tierMotionFloor = 48 * time.Hour

// TierKeep returns how long quiet and motion-only footage is kept under a policy that
// keeps footage for retention: a quarter and a half of it, not less than one and two
// days, and never more than retention itself.
func TierKeep(retention time.Duration) (quiet, motion time.Duration) {
	quiet = retention / 4
	if quiet < TierFloor {
		quiet = TierFloor
	}
	if quiet > retention {
		quiet = retention
	}
	motion = retention / 2
	if motion < tierMotionFloor {
		motion = tierMotionFloor
	}
	if motion > retention {
		motion = retention
	}
	return quiet, motion
}

// TierResult is what one pass removed.
type TierResult struct {
	QuietRemoved  int
	MotionRemoved int
	BytesFreed    int64
}

// TierSweeper removes footage with nothing in it sooner than its policy's retention.
// It only ever removes a closed segment whose record is final and says quiet or motion.
type TierSweeper struct {
	Cameras   *store.CamerasRepo
	Policies  *store.RecordingPoliciesRepo
	Footage   *store.FootageRepo
	PathConfs func() map[string]*conf.Path
	// Enabled is the switch; read on every pass.
	Enabled func(ctx context.Context) bool
	// Pinned reports whether a clip or a case holds a segment file. Required.
	Pinned func(segmentPath string) bool
	// Report is called once after a pass that removed something. Optional.
	Report func(ctx context.Context, res TierResult)
	Every  time.Duration // 0: 30 minutes
	Logger logger.Writer
	Now    func() time.Time // nil: time.Now
}

// Name implements Sweeper.
func (s *TierSweeper) Name() string { return "tiers" }

// Interval implements Sweeper.
func (s *TierSweeper) Interval() time.Duration {
	if s.Every > 0 {
		return s.Every
	}
	return 30 * time.Minute
}

func (s *TierSweeper) logf(level logger.Level, format string, args ...any) {
	if s.Logger != nil {
		s.Logger.Log(level, "[retention.tiers] "+format, args...)
	}
}

// Sweep implements Sweeper. It does nothing while the switch is off or
// while anything it needs is missing. Whenever it cannot be sure about
// a segment, the segment stays for its policy's full time.
func (s *TierSweeper) Sweep(ctx context.Context) error {
	if s.Cameras == nil || s.Policies == nil || s.Footage == nil ||
		s.PathConfs == nil || s.Enabled == nil || s.Pinned == nil {
		return nil
	}
	if !s.Enabled(ctx) {
		return nil
	}
	now := time.Now()
	if s.Now != nil {
		now = s.Now()
	}
	confs := s.PathConfs()
	if len(confs) == 0 {
		return nil
	}

	var total TierResult
	cursor := ""
	for {
		cams, err := s.Cameras.List(ctx, store.ListCamerasFilter{Cursor: cursor, Limit: 500})
		if err != nil {
			s.report(ctx, total)
			return err
		}
		for _, cam := range cams {
			if ctx.Err() != nil {
				s.report(ctx, total)
				return ctx.Err()
			}
			if !cam.Enabled {
				continue
			}
			res := s.sweepCamera(ctx, cam, confs, now)
			total.QuietRemoved += res.QuietRemoved
			total.MotionRemoved += res.MotionRemoved
			total.BytesFreed += res.BytesFreed
		}
		if len(cams) < 500 {
			break
		}
		cursor = cams[len(cams)-1].ID
	}
	s.report(ctx, total)
	return nil
}

func (s *TierSweeper) report(ctx context.Context, total TierResult) {
	if s.Report != nil && total.QuietRemoved+total.MotionRemoved > 0 {
		s.Report(ctx, total)
	}
}

func (s *TierSweeper) sweepCamera(
	ctx context.Context, cam *store.Camera, confs map[string]*conf.Path, now time.Time,
) TierResult {
	var res TierResult

	policyID := cam.RecordingPolicyID
	if policyID == "" {
		policyID = "policy_default"
	}
	pol, err := s.Policies.GetByID(ctx, policyID)
	if err != nil || pol == nil {
		if err != nil {
			s.logf(logger.Warn, "%s: its recording policy %s could not be read, so nothing is removed early: %v",
				cam.Name, policyID, err)
		}
		return res
	}
	if pol.RetentionDurationSeconds <= 0 {
		return res
	}
	retention := time.Duration(pol.RetentionDurationSeconds) * time.Second
	if retention <= 0 { // too large to be a duration
		return res
	}
	quietKeep, motionKeep := TierKeep(retention)
	if quietKeep >= retention && motionKeep >= retention {
		return res
	}

	pathConf := confs[cam.Name]
	if pathConf == nil {
		return res
	}
	segs, err := recordstore.FindSegments(pathConf, cam.Name, nil, nil)
	if err != nil {
		if !errors.Is(err, recordstore.ErrNoSegmentsFound) && !errors.Is(err, fs.ErrNotExist) {
			s.logf(logger.Warn, "%s: the recordings could not be listed, so nothing is removed early: %v", cam.Name, err)
		}
		return res
	}
	if len(segs) == 0 {
		return res
	}
	recs, err := s.Footage.Removable(ctx, cam.ID)
	if err != nil {
		s.logf(logger.Warn, "%s: the footage records could not be read, so nothing is removed early: %v", cam.Name, err)
		return res
	}
	if len(recs) == 0 {
		return res
	}

	for _, seg := range segs {
		if ctx.Err() != nil {
			break
		}
		rec := recs[seg.Fpath]
		if rec == nil {
			continue // no record: nothing is known about it
		}
		if !rec.Final || rec.Path != seg.Fpath || rec.CameraID != cam.ID {
			continue
		}
		var keep time.Duration
		switch rec.Class {
		case store.FootageQuiet:
			keep = quietKeep
		case store.FootageMotion:
			keep = motionKeep
		default:
			continue
		}
		if keep >= retention {
			continue
		}
		// The record must be about this file: the same start, and an
		// end that is not before it.
		if rec.StartedAt.IsZero() || rec.EndedAt.IsZero() ||
			rec.StartedAt.Unix() != seg.Start.Unix() || rec.EndedAt.Before(rec.StartedAt) {
			continue
		}
		sinceEnd := now.Sub(rec.EndedAt)
		if sinceEnd < keep || now.Sub(seg.Start) < keep || sinceEnd < TierFloor {
			continue
		}
		if recordstore.IsCurrentSegment(seg.Fpath) || s.Pinned(seg.Fpath) {
			continue
		}
		// An event or a bookmark may have arrived after the record was
		// made, so the events are counted again.
		n, err := s.Footage.CountInterestingEvents(ctx, cam.ID, rec.StartedAt, rec.EndedAt)
		if err != nil {
			s.logf(logger.Warn, "%s: the events could not be counted, so %s is kept: %v", cam.Name, seg.Fpath, err)
			continue
		}
		if n > 0 {
			if err := s.Footage.MarkInteresting(ctx, seg.Fpath); err != nil {
				s.logf(logger.Warn, "%s: the record of %s could not be updated: %v", cam.Name, seg.Fpath, err)
			}
			continue
		}

		info, err := os.Stat(seg.Fpath)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if err := os.Remove(seg.Fpath); err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				s.logf(logger.Warn, "remove %s: %v", seg.Fpath, err)
			}
			continue
		}
		if err := s.Footage.DeleteByPath(ctx, seg.Fpath); err != nil {
			// The indexer removes the record of a file that is gone.
			s.logf(logger.Warn, "%s: the record of the removed %s could not be removed: %v", cam.Name, seg.Fpath, err)
		}
		res.BytesFreed += info.Size()
		if rec.Class == store.FootageQuiet {
			res.QuietRemoved++
		} else {
			res.MotionRemoved++
		}
	}

	if res.QuietRemoved+res.MotionRemoved > 0 {
		s.logf(logger.Info,
			"%s: removed %d segments with nothing in them and %d with only movement (kept %s and %s of %s)",
			cam.Name, res.QuietRemoved, res.MotionRemoved,
			tierSpan(quietKeep), tierSpan(motionKeep), tierSpan(retention))
	}
	return res
}

// tierSpan writes a length of time in days and hours: "3d12h", "7d", "18h".
func tierSpan(d time.Duration) string {
	hours := int64(d / time.Hour)
	days, rest := hours/24, hours%24
	switch {
	case days > 0 && rest > 0:
		return fmt.Sprintf("%dd%dh", days, rest)
	case days > 0:
		return fmt.Sprintf("%dd", days)
	default:
		return fmt.Sprintf("%dh", rest)
	}
}
