// Package footage keeps a small record of what is in every recorded
// segment file: how much of it local detection watched, how much
// movement there was, which objects were seen, which events fell in it
// and a few moments worth looking at.
//
// It only reads: local detection tells it about every picture it
// examined (Observe), the events table gives the events, and the
// segment files are listed the way retention lists them. It never
// writes under the recordings directory.
//
// Retention may remove footage sooner when a record says nothing
// happened in it, so the rule throughout is: when something is not
// known for certain, the record says "unknown" or is not written at
// all. It never says "quiet" by default.
package footage

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"sort"
	"sync"
	"time"

	"github.com/bluenviron/mediamtx/internal/conf"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/elevate"
	"github.com/bluenviron/mediamtx/internal/logger"
	"github.com/bluenviron/mediamtx/internal/recordstore"
	"github.com/bluenviron/mediamtx/internal/store"
)

// These are fixed; none is a setting.
const (
	passEvery          = time.Minute
	firstPassAfter     = 15 * time.Second
	flushLimit         = 2 * time.Second
	settleAfter        = 2 * time.Minute // a closed file's numbers are final this long after its last write
	watchedEnough      = 90              // percent
	sparsePictures     = 30              // a minute with at most this many pictures is watched by keyframes only
	maxIDsPerLabel     = 20              // track ids kept per label per minute
	maxBufferedMinutes = 180             // per camera, when the database cannot be written
	maxMoments         = 8
	momentGap          = 30 * time.Second
	describeWithin     = 24 * time.Hour // only elevated footage that ended this recently is queued for a description
	minutesKeep        = 48 * time.Hour
	recordsKeep        = 400 * 24 * time.Hour

	// A new track of something other than a person is not counted as
	// moving until it has left the place it was first seen at, or has
	// been followed for youngTrack without coming to rest. A car that
	// was parked there all along gets a new track whenever detection
	// starts again or loses and finds it; such a track does neither.
	youngTrack      = 10 * time.Second
	movedMinRadius  = 0.02 // of the picture
	movedDiagonals  = 0.2  // of the object's own diagonal when first seen
	firstSeenKeep   = 10 * time.Minute
	personKind      = "person"
	youngTrackWhole = int(youngTrack / time.Second)

	// A closed segment's span (file name to last write) is believed
	// only when it is at least minSpan and at most the segment
	// duration plus spanSlack, and the next file does not start more
	// than spanSlack before the last write. Anything else means the
	// clocks disagree (the clock was set back, an hour was repeated
	// when summer time ended, the file was touched later), and the
	// record is then never "quiet" or "motion".
	minSpan   = time.Minute
	spanSlack = time.Minute

	// defaultSegmentDuration is used for a file with no usable
	// modification time when its path has no segment duration.
	defaultSegmentDuration = time.Hour
)

// Deps is what the service works with.
type Deps struct {
	Store     *store.Store                 // uses Store.Footage and Store.Cameras
	PathConfs func() map[string]*conf.Path // the current path table
	Log       logger.Writer                // may be nil
	Now       func() time.Time             // nil: time.Now
}

// bucket is what detection saw at one camera in one minute.
type bucket struct {
	samples    int
	motion     int
	objects    map[string]*bucketObject // by label; moving objects only
	peakAt     time.Time
	peakObject bool // peakAt is a picture with a moving object
}

type bucketObject struct {
	kind string
	ids  []string
}

// firstSeen is where and when a track that is not yet counted as
// moving was first reported.
type firstSeen struct {
	x, y, diag float64
	at         time.Time // the picture it was last reported in
}

// lostRange is the minutes of a camera that were dropped from memory
// before they could be written.
type lostRange struct{ from, to int64 }

// Service makes and keeps the records.
type Service struct {
	d Deps

	mu      sync.Mutex
	buckets map[string]map[int64]*bucket     // camera id -> minute -> bucket
	young   map[string]map[string]*firstSeen // camera id -> track id -> where it was first seen
	lost    map[string]lostRange
	dropped int // buckets dropped since the last pass

	passMu sync.Mutex // one pass at a time
}

// New returns the service. Nothing runs until Run or Pass is called.
func New(d Deps) *Service {
	if d.Now == nil {
		d.Now = time.Now
	}
	return &Service{
		d:       d,
		buckets: map[string]map[int64]*bucket{},
		young:   map[string]map[string]*firstSeen{},
		lost:    map[string]lostRange{},
	}
}

func (s *Service) logf(level logger.Level, format string, args ...any) {
	if s.d.Log != nil {
		s.d.Log.Log(level, "[footage] "+format, args...)
	}
}

// Observe takes one examined picture. It only updates memory under a
// mutex; it never touches the database or the disk. It has the
// signature of detect.Deps.Observe.
func (s *Service) Observe(cameraID string, at time.Time, motion bool, objects []defs.DetectedObject) {
	if cameraID == "" || at.IsZero() {
		return
	}
	minute := minuteOf(at)

	s.mu.Lock()
	defer s.mu.Unlock()
	cam := s.buckets[cameraID]
	if cam == nil {
		cam = map[int64]*bucket{}
		s.buckets[cameraID] = cam
	}
	b := cam[minute]
	if b == nil {
		b = &bucket{}
		cam[minute] = b
		if len(cam) > maxBufferedMinutes {
			s.dropOldest(cameraID, cam)
		}
	}
	b.samples++
	if motion {
		b.motion++
	}
	moving := false
	young := s.young[cameraID]
	stillYoung := 0
	for i := range objects {
		o := &objects[i]
		if o.TrackID == "" || o.Label == "" {
			continue
		}
		if o.Stationary {
			delete(young, o.TrackID)
			continue
		}
		if o.Kind != personKind && o.SeenSeconds < youngTrackWhole {
			x, y := o.Box[0]+o.Box[2]/2, o.Box[1]+o.Box[3]/2
			first := young[o.TrackID]
			if first == nil {
				if young == nil {
					young = map[string]*firstSeen{}
					s.young[cameraID] = young
				}
				first = &firstSeen{x: x, y: y, diag: math.Hypot(o.Box[2], o.Box[3])}
				young[o.TrackID] = first
			}
			first.at = at
			if math.Hypot(x-first.x, y-first.y) <= math.Max(movedMinRadius, movedDiagonals*first.diag) {
				stillYoung++
				continue // it may have been there all along
			}
		}
		moving = true
		if b.objects == nil {
			b.objects = map[string]*bucketObject{}
		}
		bo := b.objects[o.Label]
		if bo == nil {
			bo = &bucketObject{kind: o.Kind}
			b.objects[o.Label] = bo
		}
		if bo.kind == "" {
			bo.kind = o.Kind
		}
		known := false
		for _, id := range bo.ids {
			if id == o.TrackID {
				known = true
				break
			}
		}
		if !known && len(bo.ids) < maxIDsPerLabel {
			bo.ids = append(bo.ids, o.TrackID)
		}
	}
	// Tracks that are no longer reported, or are no longer young, need
	// no first place.
	if len(young) > stillYoung {
		for id, first := range young {
			if !first.at.Equal(at) {
				delete(young, id)
			}
		}
	}
	if young != nil && len(young) == 0 {
		delete(s.young, cameraID)
	}
	// The peak is the first picture with a moving object, else the
	// first with motion.
	switch {
	case moving:
		if !b.peakObject || at.Before(b.peakAt) {
			b.peakAt, b.peakObject = at, true
		}
	case motion && !b.peakObject:
		if b.peakAt.IsZero() || at.Before(b.peakAt) {
			b.peakAt = at
		}
	}
}

// dropOldest removes a camera's oldest bucket and remembers that the
// minute is lost. The caller holds s.mu.
func (s *Service) dropOldest(cameraID string, cam map[int64]*bucket) {
	var oldest int64
	first := true
	for m := range cam {
		if first || m < oldest {
			oldest, first = m, false
		}
	}
	delete(cam, oldest)
	s.dropped++
	r, ok := s.lost[cameraID]
	switch {
	case !ok:
		r = lostRange{oldest, oldest}
	case oldest < r.from:
		r.from = oldest
	case oldest > r.to:
		r.to = oldest
	}
	s.lost[cameraID] = r
}

// lostIn reports whether minutes of [from, to) were dropped for a camera.
func (s *Service) lostIn(cameraID string, from, to int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.lost[cameraID]
	return ok && r.from < to && r.to >= from
}

type writtenBucket struct {
	camera  string
	minute  int64
	samples int
}

// snapshot copies every bucket into rows for the database.
func (s *Service) snapshot() ([]store.FootageMinute, []writtenBucket, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var (
		rows    []store.FootageMinute
		written []writtenBucket
	)
	for camera, cam := range s.buckets {
		for minute, b := range cam {
			row := store.FootageMinute{
				CameraID:      camera,
				Minute:        minute,
				Samples:       b.samples,
				MotionSamples: b.motion,
				Objects:       map[string]store.FootageMinuteObject{},
				PeakAt:        b.peakAt,
			}
			for label, o := range b.objects {
				row.Objects[label] = store.FootageMinuteObject{Kind: o.kind, IDs: append([]string(nil), o.ids...)}
			}
			rows = append(rows, row)
			written = append(written, writtenBucket{camera, minute, b.samples})
		}
	}
	dropped := s.dropped
	s.dropped = 0
	return rows, written, dropped
}

// forgetFirstSeen drops the first places of cameras that have sent no
// picture for a while. The caller does not hold s.mu.
func (s *Service) forgetFirstSeen(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for camera, young := range s.young {
		for id, first := range young {
			if now.Sub(first.at) > firstSeenKeep {
				delete(young, id)
			}
		}
		if len(young) == 0 {
			delete(s.young, camera)
		}
	}
}

// forget drops the written buckets of minutes that are over. A bucket
// that gained pictures since it was copied stays for the next pass.
func (s *Service) forget(written []writtenBucket, running int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, w := range written {
		if w.minute >= running {
			continue
		}
		cam := s.buckets[w.camera]
		if b := cam[w.minute]; b != nil && b.samples == w.samples {
			delete(cam, w.minute)
			if len(cam) == 0 {
				delete(s.buckets, w.camera)
			}
		}
	}
}

// writeMinutes writes every bucket, the running minute included.
func (s *Service) writeMinutes(ctx context.Context, now time.Time) error {
	s.forgetFirstSeen(now)
	rows, written, dropped := s.snapshot()
	if dropped > 0 {
		s.logf(logger.Warn, "%d minutes of what detection saw were dropped because the database could not be written; "+
			"footage of those minutes is noted as not watched", dropped)
	}
	if len(rows) == 0 {
		return nil
	}
	if err := s.d.Store.Footage.UpsertMinutes(ctx, rows); err != nil {
		return err
	}
	s.forget(written, minuteOf(now))
	return nil
}

// Run makes a pass every minute, the first 15 s after it starts, until
// ctx ends; then it writes the minutes it still holds (2 s limit) and
// returns.
func (s *Service) Run(ctx context.Context) {
	timer := time.NewTimer(firstPassAfter)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			s.flush()
			return
		case <-timer.C:
		}
		if err := s.Pass(ctx); err != nil && ctx.Err() == nil {
			s.logf(logger.Warn, "a pass did not finish: %v", err)
		}
		timer.Reset(passEvery)
	}
}

// Start runs Run in the background and returns the function that
// stops it. stop returns only after the minutes still in memory are
// written, so the caller can close the database right after it. It is
// safe to call stop more than once.
func (s *Service) Start() (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.Run(ctx)
	}()
	return func() {
		cancel()
		<-done
	}
}

// flush writes the minutes still in memory when the recorder stops.
func (s *Service) flush() {
	if s.d.Store == nil || s.d.Store.Footage == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), flushLimit)
	defer cancel()
	s.passMu.Lock()
	defer s.passMu.Unlock()
	if err := s.writeMinutes(ctx, s.d.Now()); err != nil {
		s.logf(logger.Warn, "what detection saw in the last minute could not be written: %v", err)
	}
}

// Pass makes one pass now: it writes the minutes, sums up the segments
// that are not final and tidies. Run calls it; tests call it with a
// fake clock. The error is that of a step that stopped the whole pass
// or of the minutes or the tidying; trouble with one camera or one
// segment is logged and the pass goes on.
func (s *Service) Pass(ctx context.Context) error {
	if s.d.Store == nil || s.d.Store.Footage == nil || s.d.Store.Cameras == nil {
		return errors.New("footage: no store")
	}
	s.passMu.Lock()
	defer s.passMu.Unlock()

	now := s.d.Now()
	repo := s.d.Store.Footage
	var errs []error

	// 1. The minutes. When they cannot be written the records made in
	// this pass would miss them, so none is made final.
	minutesWritten := true
	if err := s.writeMinutes(ctx, now); err != nil {
		minutesWritten = false
		errs = append(errs, fmt.Errorf("write minutes: %w", err))
	}

	// 2 and 3. The segments of every camera.
	cams, err := s.cameras(ctx)
	if err != nil {
		return errors.Join(append(errs, fmt.Errorf("list cameras: %w", err))...)
	}
	var confs map[string]*conf.Path
	if s.d.PathConfs != nil {
		confs = s.d.PathConfs()
	}
	for _, cam := range cams {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(errs, err)...)
		}
		s.passCamera(ctx, cam, confs, now, minutesWritten)
	}

	// 4. Old rows.
	if _, err := repo.DeleteMinutesBefore(ctx, minuteOf(now.Add(-minutesKeep))); err != nil {
		errs = append(errs, fmt.Errorf("remove old minutes: %w", err))
	}
	if _, err := repo.DeleteEndedBefore(ctx, now.Add(-recordsKeep)); err != nil {
		errs = append(errs, fmt.Errorf("remove old records: %w", err))
	}
	return errors.Join(errs...)
}

// cameras lists every camera, enabled or not.
func (s *Service) cameras(ctx context.Context) ([]*store.Camera, error) {
	var all []*store.Camera
	cursor := ""
	for {
		page, err := s.d.Store.Cameras.List(ctx, store.ListCamerasFilter{Cursor: cursor, Limit: 500})
		if err != nil {
			return nil, err
		}
		all = append(all, page...)
		if len(page) < 500 {
			return all, nil
		}
		cursor = page[len(page)-1].ID
	}
}

// passCamera sums up one camera's segments that are not final and
// removes the records of files that are gone.
func (s *Service) passCamera(ctx context.Context, cam *store.Camera, confs map[string]*conf.Path, now time.Time, minutesWritten bool) {
	if len(confs) == 0 {
		return
	}
	pathConf, _, err := conf.FindPathConf(confs, cam.Name)
	if err != nil || pathConf == nil {
		return // not a recording path
	}
	segs, err := recordstore.FindSegments(pathConf, cam.Name, nil, nil)
	if err != nil {
		if !errors.Is(err, recordstore.ErrNoSegmentsFound) && !errors.Is(err, fs.ErrNotExist) {
			s.logf(logger.Warn, "%s: the recordings could not be listed, so nothing is noted about them: %v", cam.Name, err)
		}
		return
	}
	if len(segs) == 0 {
		return
	}
	repo := s.d.Store.Footage
	indexed, err := repo.Indexed(ctx, cam.ID)
	if err != nil {
		s.logf(logger.Warn, "%s: the footage records could not be read: %v", cam.Name, err)
		return
	}

	segmentDuration := time.Duration(pathConf.RecordSegmentDuration)
	if segmentDuration <= 0 {
		segmentDuration = defaultSegmentDuration
	}
	listed := make(map[string]bool, len(segs))
	for i, seg := range segs {
		listed[seg.Fpath] = true
		if indexed[seg.Fpath] {
			continue // final: left as it is
		}
		if ctx.Err() != nil {
			return
		}
		current := recordstore.IsCurrentSegment(seg.Fpath)
		end := now
		// With useAbsoluteTimestamp the file is named by the camera's
		// clock, while what detection saw and the events are kept by
		// the recorder's clock, so the two cannot be matched.
		believed := !pathConf.UseAbsoluteTimestamp
		if current {
			if now.Sub(seg.Start) > segmentDuration+spanSlack {
				believed = false
			}
		} else {
			info, err := os.Stat(seg.Fpath)
			if err != nil {
				continue
			}
			var next *time.Time
			if i+1 < len(segs) {
				next = &segs[i+1].Start
			}
			var ok bool
			end, ok = segmentEnd(seg.Start, info.ModTime(), next, segmentDuration)
			believed = believed && ok
		}
		if end.Before(seg.Start) {
			continue // a file from the future: the clock moved; nothing can be said yet
		}
		final := !current && minutesWritten && now.Sub(end) >= settleAfter

		minutes, err := repo.Minutes(ctx, cam.ID, minuteOf(seg.Start), minuteCeil(end))
		if err != nil {
			s.logf(logger.Warn, "%s: what detection saw could not be read: %v", cam.Name, err)
			continue
		}
		events, err := repo.EventsIn(ctx, cam.ID, seg.Start, end)
		if err != nil {
			s.logf(logger.Warn, "%s: the events could not be read: %v", cam.Name, err)
			continue
		}
		rec := Summarise(SummaryInput{
			CameraID: cam.ID,
			Path:     seg.Fpath,
			Start:    seg.Start,
			End:      end,
			Final:    final,
			Minutes:  minutes,
			Events:   events,
		})
		// Minutes that were dropped before they reached the database
		// look like minutes nobody watched. Too few of them would still
		// pass for "watched", so such a segment is never called empty.
		// The same holds when the span itself is not believed: the
		// minutes and events read may be those of another time.
		if (rec.Class == store.FootageQuiet || rec.Class == store.FootageMotion) &&
			(!believed || s.lostIn(cam.ID, minuteOf(seg.Start), minuteCeil(end))) {
			rec.Class = store.FootageUnknown
		}
		// Only footage that is more than motion waits for a description:
		// a moving person, vehicle, animal, bag, knife or bat, or an event that is more
		// than motion and that the assistant did not make itself. The
		// class above is for retention and is not changed by this.
		elevated := 0
		for _, ev := range events {
			if elevate.Event(ev.TypeID, ev.Source) {
				elevated++
			}
		}
		want := rec.Final && elevate.Footage(&rec, elevated) && now.Sub(rec.EndedAt) <= describeWithin
		if err := repo.Upsert(ctx, &rec, want); err != nil {
			s.logf(logger.Warn, "%s: a footage record could not be written: %v", cam.Name, err)
		}
	}

	// Tidy: records of files that are neither listed nor on disk.
	gone := make([]string, 0)
	for path := range indexed {
		if listed[path] {
			continue
		}
		if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
			gone = append(gone, path)
		}
	}
	sort.Strings(gone)
	for _, path := range gone {
		if err := repo.DeleteByPath(ctx, path); err != nil {
			s.logf(logger.Warn, "%s: the record of a removed file could not be removed: %v", cam.Name, err)
			return
		}
	}
}

// segmentEnd is where a closed segment ends, and whether that can be
// believed. The end is the file's modification time, or the next
// segment's start when that is up to spanSlack earlier. A modification
// time before the start says nothing; then the end is the next
// segment's start, or failing that the start plus the segment duration.
//
// It is believed only when the modification time is at least minSpan
// and at most the segment duration plus spanSlack after the start, and
// the next segment starts at least minSpan after this one and not more
// than spanSlack before the modification time. File names are local wall time, so when the clock
// is set back or an hour is repeated two files can carry nearly the
// same start; clipping one to the other would leave a span of
// microseconds standing for an hour of footage.
func segmentEnd(start, modified time.Time, next *time.Time, duration time.Duration) (time.Time, bool) {
	if modified.Before(start) {
		if next != nil && next.After(start) {
			return *next, false
		}
		return start.Add(duration), false
	}
	span := modified.Sub(start)
	believed := span >= minSpan && span <= duration+spanSlack
	if next != nil && modified.After(*next) {
		if next.Sub(start) < minSpan {
			return modified, false // two files with nearly the same name
		}
		return *next, believed && modified.Sub(*next) <= spanSlack
	}
	return modified, believed
}
