package detect

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image/jpeg"
	"os"
	"path/filepath"
	"time"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/detect/track"
	"github.com/bluenviron/mediamtx/internal/events"
	"github.com/bluenviron/mediamtx/internal/logger"
	"github.com/bluenviron/mediamtx/internal/modellib"
	"github.com/bluenviron/mediamtx/internal/store"
)

// jobQueue is how many events and pictures may wait to be stored.
// Storing happens off the goroutine that reads the worker's results,
// so a slow database never holds the worker up.
const jobQueue = 64

// keptFor is how long an event is remembered for its better picture.
// The tracker sends that at most 30 s after the event, or when the
// track ends.
const keptFor = 2 * time.Minute

// bestKey names an event of a tracker.
type bestKey struct {
	tracker *track.Camera
	seq     uint64
}

// job is one thing to store: an event, or a better picture for one.
type job struct {
	cameraID   string
	cameraName string
	key        bestKey
	event      *track.Event // nil: a better picture
	picture    []byte
}

// kept is an event local detection gave its best picture to and that
// may still get a better one.
type kept struct {
	eventID string
	path    string // where its best picture is, or would be
	hasRow  bool
	at      time.Time
}

// emit hands over what a tracker produced for storing. It never waits:
// when the queue is full the event is logged and dropped.
func (s *Service) emit(jobs chan<- job, c *camera, out track.Out) {
	put := func(j job) {
		j.cameraID, j.cameraName = c.id, c.name
		select {
		case jobs <- j:
		default:
			s.logf(logger.Warn, "camera %s: an event or its picture was dropped because storing is too slow", c.name)
		}
	}
	for _, b := range out.Better {
		put(job{key: bestKey{c.tracker, b.Seq}, picture: b.Picture})
	}
	for i := range out.Events {
		e := out.Events[i]
		put(job{key: bestKey{c.tracker, e.Seq}, event: &e})
	}
}

// persist stores events and their best pictures until jobs is closed.
func (s *Service) persist(jobs <-chan job) {
	pending := map[bestKey]*kept{}
	for j := range jobs {
		now := time.Now()
		for k, v := range pending {
			if now.Sub(v.at) > keptFor {
				delete(pending, k)
			}
		}
		if j.event != nil {
			if k := s.raise(j); k != nil {
				pending[j.key] = k
			}
			continue
		}
		if k := pending[j.key]; k != nil {
			delete(pending, j.key)
			ctx, cancel := context.WithTimeout(context.Background(), s.t.eventInsert)
			s.keep(ctx, j.cameraName, k, j.picture)
			cancel()
		}
	}
}

// raise reports one event to the event service, which makes it a new
// event or adds it to the one already open at the camera (a camera's
// own motion report, or an earlier report of the same thing). The best
// picture so far is kept when the event is new or this is local
// detection's first report on it. For any later report on the same
// event nothing is stored and nil is returned, so a better picture that
// follows is dropped: the picture the event has is never overwritten or
// removed.
func (s *Service) raise(j job) *kept {
	e := j.event
	payload, err := json.Marshal(defs.LocalDetectionPayload{
		Detection: e.Object,
		Others:    e.Others,
		Model:     modellib.IDDetector,
	})
	if err != nil {
		s.logf(logger.Warn, "camera %s: a %s event could not be written: %v", j.cameraName, e.Kind, err)
		return nil
	}
	box := e.Object.Box
	ev := &events.Event{
		CameraID:    j.cameraID,
		TypeID:      e.Kind,
		Source:      EventSource,
		OccurredAt:  e.At.UTC(),
		Severity:    "info",
		PayloadJSON: payload,
		Label:       e.Object.Label,
		Steps: []defs.EventStep{{
			By:      defs.EventByLocalDetection,
			Said:    e.Kind,
			Label:   e.Object.Label,
			Score:   e.Object.Score,
			TrackID: e.Object.TrackID,
			Box:     &box,
			Model:   modellib.IDDetector,
		}},
	}
	ctx, cancel := context.WithTimeout(context.Background(), s.t.eventInsert)
	defer cancel()
	if err := s.d.Events.Insert(ctx, ev); err != nil {
		s.logf(logger.Warn, "camera %s: a %s event was not stored: %v", j.cameraName, e.Kind, err)
		return nil
	}
	// ev is now the event as stored; its id is the event the report
	// became part of.
	if ev.Change != events.Created && !ev.FirstBy(defs.EventByLocalDetection) {
		return nil
	}
	k := &kept{eventID: ev.ID, at: time.Now()}
	if root := s.d.MediaRoot(); root != "" {
		k.path = filepath.Join(root, j.cameraName, e.At.UTC().Format("2006-01-02"), ev.ID+"-best.jpg")
	}
	if len(e.Picture) > 0 {
		s.keep(ctx, j.cameraName, k, e.Picture)
	}
	return k
}

// keep writes an event's best picture and its row, in place of the one
// it had.
func (s *Service) keep(ctx context.Context, cameraName string, k *kept, picture []byte) {
	if k.path == "" {
		// No folder for event pictures: the event stands without one.
		return
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(picture))
	if err != nil {
		s.logf(logger.Warn, "camera %s: the best picture of event %s is not a picture: %v", cameraName, k.eventID, err)
		return
	}
	if !k.hasRow {
		// A file that is there before this event's first picture was
		// written is not ours to replace.
		if _, err := os.Stat(k.path); err == nil {
			s.logf(logger.Warn, "camera %s: event %s already has a best picture; it is left as it is", cameraName, k.eventID)
			k.path = ""
			return
		}
	}
	if err := writeFile(k.path, picture); err != nil {
		s.logf(logger.Warn, "camera %s: the best picture of event %s was not kept: %v", cameraName, k.eventID, err)
		return
	}
	if k.hasRow {
		if err := s.d.Shots.Delete(ctx, k.eventID, SnapshotKindBest); err != nil && !errors.Is(err, store.ErrEventSnapshotNotFound) {
			s.logf(logger.Warn, "camera %s: the best picture of event %s was not replaced: %v", cameraName, k.eventID, err)
			return
		}
	}
	err = s.d.Shots.Insert(ctx, &store.EventSnapshot{
		EventID: k.eventID, Kind: SnapshotKindBest,
		Width: cfg.Width, Height: cfg.Height,
		Path: k.path, SizeBytes: int64(len(picture)),
	})
	if err != nil {
		if !k.hasRow {
			os.Remove(k.path) //nolint:errcheck
		}
		s.logf(logger.Warn, "camera %s: the best picture of event %s was not recorded: %v", cameraName, k.eventID, err)
		return
	}
	k.hasRow = true
}

// writeFile writes data to path through a temporary file in the same
// folder, so a reader never sees half a picture.
func writeFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".best-*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	_, err = tmp.Write(data)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(name, 0o640)
	}
	if err == nil {
		err = os.Rename(name, path)
	}
	if err != nil {
		os.Remove(name) //nolint:errcheck
	}
	return err
}
