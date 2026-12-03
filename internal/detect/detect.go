// Package detect is local detection as the recorder sees it. It starts
// the detection worker (`raikada worker detect`, the same binary),
// feeds it every camera's video, follows what the worker finds (package
// track) and reports it as events: a person, a vehicle, an animal, or
// one of the few things an event is raised for (a bag, a knife, a bat;
// package labels has the list). Everything else the detector knows is
// followed and listed, and never raises an event. A report joins the
// event that is already open at the camera when there is one.
//
// Everything costly happens in the worker process: decoding, motion
// gating, the detector. A fault there ends the worker, which this
// package starts again; it never ends recording. This package only
// reads from the streams, as the HLS muxer does, and its stream
// callback never waits for anything.
package detect

import (
	"context"
	"encoding/json"
	"fmt"
	"runtime"
	"sync"
	"time"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/detect/proto"
	"github.com/bluenviron/mediamtx/internal/detect/track"
	"github.com/bluenviron/mediamtx/internal/events"
	"github.com/bluenviron/mediamtx/internal/labels"
	"github.com/bluenviron/mediamtx/internal/logger"
	"github.com/bluenviron/mediamtx/internal/modellib"
	"github.com/bluenviron/mediamtx/internal/store"
)

const (
	// EventSource is the source of the events local detection reports.
	EventSource = "local_detection"
	// SnapshotKindBest is the event_snapshots kind of the best picture
	// kept of the object an event is about.
	SnapshotKindBest = "best"
	// currentFor is how old a camera's last result may be for Current
	// to still answer with it.
	currentFor = 10 * time.Second
)

// Models is the part of the model library detection uses.
// *modellib.Library fits.
type Models interface {
	Ensure(ctx context.Context, id string, by modellib.Actor) (dir string, err error)
	Progress(id string) (done, total int64, installing bool)
	Entry(id string) (modellib.Entry, bool)
	// Path returns the folder of a model that is installed, without
	// ever downloading it. Detection asks it for the face models only:
	// they are used when a person installed them and never fetched by
	// detection itself.
	Path(id string) (dir string, ok bool)
}

// Cameras lists the cameras and says which have a low-resolution
// stream. *cameras.Service fits.
type Cameras interface {
	List(ctx context.Context, f store.ListCamerasFilter) ([]*store.Camera, error)
	SubStreamURL(ctx context.Context, cameraID string) (string, error)
}

// Paths gives access to a camera's stream as one more reader. The
// recorder's path manager fits.
type Paths interface {
	AddReader(req defs.PathAddReaderReq) (*defs.PathAddReaderRes, error)
}

// EventSink takes the events. *events.Service fits.
type EventSink interface {
	Insert(ctx context.Context, ev *events.Event) error
}

// SnapshotStore keeps the rows of the best pictures.
// *store.EventSnapshotsRepo fits.
type SnapshotStore interface {
	Insert(ctx context.Context, e *store.EventSnapshot) error
	Delete(ctx context.Context, eventID, kind string) error
}

// Deps is what the service works with.
type Deps struct {
	Models  Models
	Cameras Cameras
	Paths   Paths
	Events  EventSink
	Shots   SnapshotStore
	// MediaRoot is the folder event pictures are kept under.
	MediaRoot func() string
	// Spawn starts the worker; nil starts this binary with
	// "worker detect".
	Spawn Spawner
	Log   logger.Writer
	// Now is the clock tracking runs on; nil is time.Now.
	Now func() time.Time
	// Observe, when set, is told about every picture detection examined at a camera: the
	// camera, the picture's time, whether it had motion, and the confirmed objects in view
	// after it (stationary ones included; the flag says which). It must return at once.
	Observe func(cameraID string, at time.Time, motion bool, objects []defs.DetectedObject)
}

// State is what the service is doing.
type State string

// The states.
const (
	StateOff       State = "off"
	StateSettingUp State = "setting_up" // downloading, or starting the worker
	StateRunning   State = "running"
	StateError     State = "error"
)

// Status is what the card shows.
type Status struct {
	State State
	// Detail is a sentence for a person: the cause of an error, or
	// what is being set up. Empty when running.
	Detail string
	// Downloading is true while the models are being fetched;
	// DoneBytes of TotalBytes are there.
	Downloading bool
	DoneBytes   int64
	TotalBytes  int64
	// Cameras is how many cameras are being watched, Objects how many
	// people, vehicles, animals and things an event is raised for are
	// in view at them now. The furniture is not counted.
	Cameras int
	Objects int
	// PictureMS is what the detector took per picture over the last
	// minute; 0 when it has not run.
	PictureMS float64
	// Behind: over the last minute more than half the pictures with
	// motion were skipped.
	Behind bool
}

// timing holds the fixed times of the service. They are not settings;
// they are fields so that tests need not wait minutes.
type timing struct {
	ready       time.Duration   // the worker must answer the config within this
	restart     time.Duration   // the first wait before a restart
	restartMax  time.Duration   // it doubles up to this
	steady      time.Duration   // a worker that ran this long restarts quickly again
	failWindow  time.Duration   // failLimit failures within this are an error
	failLimit   int             //
	failWait    time.Duration   // the wait between tries while in that error
	modelRetry  []time.Duration // waits after a failed download; the last repeats
	reconcile   time.Duration   // how often the camera list is compared
	reopen      time.Duration   // the wait before a camera is tried again
	writeStall  time.Duration   // a write blocked this long is a worker failure
	tick        time.Duration   // trackers are told the time this often
	stopGrace   time.Duration   // the worker is killed this long after its input closed
	stopWait    time.Duration   // Stop waits this long
	eventInsert time.Duration   // the limit of one event insert
}

func defaultTiming() timing {
	return timing{
		ready:       30 * time.Second,
		restart:     2 * time.Second,
		restartMax:  60 * time.Second,
		steady:      time.Minute,
		failWindow:  10 * time.Minute,
		failLimit:   5,
		failWait:    5 * time.Minute,
		modelRetry:  []time.Duration{time.Minute, 2 * time.Minute, 5 * time.Minute, 10 * time.Minute},
		reconcile:   30 * time.Second,
		reopen:      15 * time.Second,
		writeStall:  10 * time.Second,
		tick:        time.Second,
		stopGrace:   3 * time.Second,
		stopWait:    5 * time.Second,
		eventInsert: 5 * time.Second,
	}
}

// Service is local detection.
type Service struct {
	d Deps
	t timing

	mu  sync.Mutex
	run *run // nil when stopped

	// faceTurn holds one token: face recognition takes one picture at
	// a time.
	faceTurn chan struct{}
}

// run is the state of the service from one Start to the next Stop. A
// run that outlives its Stop (it did not end within the wait) keeps
// writing to its own state, which nobody reads any more.
type run struct {
	cancel context.CancelFunc
	done   chan struct{}

	mu     sync.Mutex
	state  State
	detail string
	// Model download: the ids being ensured and those already there.
	downloading bool
	ensured     map[string]bool
	// cams are the cameras being followed, by camera id. They live
	// through worker restarts.
	cams    map[string]*camera
	watched int
	stats   stats
	// faces is where face recognition stands with the worker that is
	// running now; see faces.go.
	faces faceState
}

// camera is one camera being followed.
type camera struct {
	id      string
	name    string
	path    string // the path its video is read from
	sparse  bool   // keyframes only
	tracker *track.Camera
}

// New returns the service, stopped.
func New(d Deps) *Service {
	if d.Spawn == nil {
		d.Spawn = spawnSelf
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.MediaRoot == nil {
		d.MediaRoot = func() string { return "" }
	}
	return &Service{d: d, t: defaultTiming(), faceTurn: make(chan struct{}, 1)}
}

func (s *Service) logf(level logger.Level, format string, args ...any) {
	if s.d.Log != nil {
		s.d.Log.Log(level, "[detect] "+format, args...)
	}
}

// Start switches detection on and returns at once. It does nothing
// when it is already on.
func (s *Service) Start() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.run != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &run{
		cancel:  cancel,
		done:    make(chan struct{}),
		state:   StateSettingUp,
		detail:  "Starting.",
		ensured: map[string]bool{},
		cams:    map[string]*camera{},
	}
	s.run = r
	go s.loop(ctx, r)
}

// Stop switches detection off: it ends the worker and the readers and
// waits up to 5 s for them.
func (s *Service) Stop() {
	s.mu.Lock()
	r := s.run
	s.run = nil
	s.mu.Unlock()
	if r == nil {
		return
	}
	r.cancel()
	select {
	case <-r.done:
	case <-time.After(s.t.stopWait):
		s.logf(logger.Warn, "the detection worker did not stop within %s", s.t.stopWait)
	}
}

func (s *Service) current() *run {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.run
}

// modelIDs are what detection needs from the model library, in the
// order they are fetched.
var modelIDs = []string{modellib.IDOnnxRuntime, modellib.IDDetector}

// downloadSize returns the size of the download of a model for this
// machine; 0 when the library does not say.
func (s *Service) downloadSize(id string) int64 {
	e, ok := s.d.Models.Entry(id)
	if !ok {
		return 0
	}
	if f, ok := e.Files[modellib.Platform()]; ok {
		return f.TotalSize()
	}
	return e.Files[modellib.PlatformAny].TotalSize()
}

// Status reports what the service is doing.
func (s *Service) Status() Status {
	r := s.current()
	if r == nil {
		return Status{State: StateOff}
	}
	r.mu.Lock()
	st := Status{State: r.state, Detail: r.detail, Downloading: r.downloading, Cameras: r.watched}
	ensured := make(map[string]bool, len(r.ensured))
	for id, ok := range r.ensured {
		ensured[id] = ok
	}
	now := s.d.Now()
	for _, c := range r.cams {
		if last := c.tracker.LastResult(); !last.IsZero() && now.Sub(last) <= currentFor {
			for _, o := range c.tracker.Objects() {
				if labels.Raises(o.Label) {
					st.Objects++
				}
			}
		}
	}
	st.PictureMS, st.Behind = r.stats.read(now)
	r.mu.Unlock()

	if st.Downloading && s.d.Models != nil {
		for _, id := range modelIDs {
			size := s.downloadSize(id)
			st.TotalBytes += size
			if ensured[id] {
				st.DoneBytes += size
				continue
			}
			if done, _, installing := s.d.Models.Progress(id); installing {
				st.DoneBytes += done
			}
		}
	}
	return st
}

// Current returns everything detection is following at a camera, noted
// things such as chairs and bottles included (the assistant sees what a
// guard sees), as defs.LocalDetections in JSON, when the camera's last result is at
// most 10 s older than at. Otherwise, and when detection is off, it
// returns nil. It never blocks.
func (s *Service) Current(cameraID string, at time.Time) json.RawMessage {
	r := s.current()
	if r == nil {
		return nil
	}
	r.mu.Lock()
	c := r.cams[cameraID]
	if c == nil {
		r.mu.Unlock()
		return nil
	}
	last := c.tracker.LastResult()
	if last.IsZero() || at.Sub(last) > currentFor {
		r.mu.Unlock()
		return nil
	}
	seen := defs.LocalDetections{
		Model:   modellib.IDDetector,
		AsOf:    last.UTC(),
		Objects: c.tracker.Objects(),
	}
	r.mu.Unlock()
	raw, err := json.Marshal(seen)
	if err != nil {
		return nil
	}
	return raw
}

func (r *run) set(state State, detail string) {
	r.mu.Lock()
	r.state, r.detail = state, detail
	r.mu.Unlock()
}

// sleep waits for d or for the run to end; false means it ended.
func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func plural(n int, one, many string) string {
	if n == 1 {
		return fmt.Sprintf("%d %s", n, one)
	}
	return fmt.Sprintf("%d %s", n, many)
}

func waitText(d time.Duration) string {
	if d < time.Minute {
		return plural(int(d/time.Second), "second", "seconds")
	}
	return plural(int(d/time.Minute), "minute", "minutes")
}

// models makes sure the runtime and the detector are in the library
// and returns the worker's configuration.
func (s *Service) models(ctx context.Context, r *run) (proto.Config, error) {
	by := modellib.Actor{
		Kind: defs.AuditActorKindSystem,
		ID:   "recorder",
		For:  defs.ModelUserLocalDetection,
	}
	r.mu.Lock()
	r.ensured = map[string]bool{}
	r.downloading = true
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.downloading = false
		r.mu.Unlock()
	}()

	dirs := make(map[string]string, len(modelIDs))
	for _, id := range modelIDs {
		dir, err := s.d.Models.Ensure(ctx, id, by)
		if err != nil {
			return proto.Config{}, err
		}
		dirs[id] = dir
		r.mu.Lock()
		r.ensured[id] = true
		r.mu.Unlock()
	}
	entry, ok := s.d.Models.Entry(modellib.IDDetector)
	if !ok {
		return proto.Config{}, modellib.ErrUnknown
	}
	cfg := proto.Config{
		Version:    proto.Version,
		RuntimeLib: modellib.RuntimeLib(dirs[modellib.IDOnnxRuntime]),
		Model:      modellib.DetectorModel(dirs[modellib.IDDetector]),
		Labels:     entry.Labels,
		InputSize:  entry.InputSize,
		Threads:    max(1, min(4, runtime.NumCPU()/2)),
	}
	// The face models are used when they are installed and never
	// downloaded from here: installing them is how a person switches
	// face recognition on.
	cfg.FaceFinder, cfg.FaceEmbedder = s.faceFiles()
	return cfg, nil
}

// loop is the life of one run: get the models, run the worker, start
// it again when it ends.
func (s *Service) loop(ctx context.Context, r *run) {
	defer close(r.done)

	jobs := make(chan job, jobQueue)
	var persisted sync.WaitGroup
	persisted.Add(1)
	go func() {
		defer persisted.Done()
		s.persist(jobs)
	}()
	defer func() {
		close(jobs)
		persisted.Wait()
	}()

	var failures []time.Time
	modelTries := 0
	wait := s.t.restart
	stuck := false
	for ctx.Err() == nil {
		// While the worker keeps stopping, the card keeps saying so
		// until a worker is up again.
		if !stuck {
			r.set(StateSettingUp, "Getting what detection needs.")
		}
		cfg, err := s.models(ctx, r)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			d := s.t.modelRetry[min(modelTries, len(s.t.modelRetry)-1)]
			modelTries++
			stuck = false
			r.set(StateError, fmt.Sprintf(
				"What detection needs could not be downloaded: %v. The recorder tries again in %s.",
				err, waitText(d)))
			s.logf(logger.Warn, "downloading what detection needs failed: %v", err)
			if !sleep(ctx, d) {
				return
			}
			continue
		}
		modelTries = 0

		if !stuck {
			r.set(StateSettingUp, "Starting the detection worker.")
		}
		began := time.Now()
		reason, planned := s.session(ctx, r, cfg, jobs)
		if ctx.Err() != nil {
			return
		}
		if planned {
			// The recorder ended the worker itself, to start it with
			// or without the face models. That is not a failure: it
			// is not counted and the next worker starts at once.
			s.logf(logger.Info, "the detection worker is being started again: %s", reason)
			r.set(StateSettingUp, "Starting the detection worker again: "+reason+".")
			stuck = false
			continue
		}
		s.logf(logger.Warn, "the detection worker stopped: %s", reason)

		now := time.Now()
		if now.Sub(began) >= s.t.steady {
			wait = s.t.restart
		}
		failures = append(failures, now)
		for len(failures) > 0 && now.Sub(failures[0]) > s.t.failWindow {
			failures = failures[1:]
		}
		d := wait
		stuck = len(failures) >= s.t.failLimit
		if stuck {
			r.set(StateError, "The detection worker keeps stopping: "+reason)
			d = s.t.failWait
		} else {
			r.set(StateSettingUp, "The detection worker stopped and is being started again: "+reason)
			wait = min(wait*2, s.t.restartMax)
		}
		if !sleep(ctx, d) {
			return
		}
	}
}

// stats is what the worker did over the last minute, in one-second
// buckets.
type stats struct {
	buckets [60]bucket
}

type bucket struct {
	second  int64
	ran     int     // pictures the detector ran on
	ms      float64 // and what they took together
	motion  int     // of those, pictures with motion
	skipped int     // pictures with motion that were left unexamined
}

func (s *stats) add(now time.Time, res proto.Result) {
	sec := now.Unix()
	b := &s.buckets[((sec%60)+60)%60]
	if b.second != sec {
		*b = bucket{second: sec}
	}
	b.skipped += res.Skipped
	if res.Inferred {
		b.ran++
		b.ms += res.InferMS
		if res.Motion {
			b.motion++
		}
	}
}

func (s *stats) read(now time.Time) (ms float64, behind bool) {
	sec := now.Unix()
	var ran, motion, skipped int
	var total float64
	for _, b := range s.buckets {
		if b.second > sec-60 && b.second <= sec {
			ran += b.ran
			total += b.ms
			motion += b.motion
			skipped += b.skipped
		}
	}
	if ran > 0 {
		ms = total / float64(ran)
	}
	return ms, skipped > motion
}
