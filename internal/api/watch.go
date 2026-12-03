// Package api: watching for the people and vehicles the owner put on
// file.
//
// The assistant's memory holds profiles of people and vehicles and
// standing instructions ("welcome Makayla home"). This is the part
// that notices them:
//
//	bus -> watchEvent -> faces     (a person or doorbell event; local, no provider)
//	                  -> people    (the same events; who it looks like, one call to the assistant's model)
//	                  -> vehicles  (a vehicle event; one call to the assistant's model)
//	                  -> standing instructions
//
// A recognition is written onto the event it was made for
// (events.Service.Recognise) with the picture it was made from; it
// never makes a second event. After each one the standing instructions
// that name a person or a vehicle are looked at (watch_instructions.go).
//
// The looks at people and vehicles also keep the assistant's own
// profiles: someone or something it keeps seeing gets a suggested
// profile, which gives nobody any standing until the owner confirms it
// (watch_people.go).
//
// Nothing here is a setting. Face recognition runs when the face model
// is installed and a face is on file; the looks at people and vehicles
// and standing instructions run when the assistant is on and has a
// model.
package api //nolint:revive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image/jpeg"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/elevate"
	"github.com/bluenviron/mediamtx/internal/events"
	"github.com/bluenviron/mediamtx/internal/frames"
	"github.com/bluenviron/mediamtx/internal/logger"
	"github.com/bluenviron/mediamtx/internal/store"
)

const (
	watchFaceTries        = 4 // looks at a new person event
	watchFaceEvery        = 3 * time.Second
	watchFaceAgainAfter   = 5 * time.Second // a repeat of the event may look again this long after the last look
	watchFaceTriesMax     = 12              // per event, repeats included
	watchFaceFrameWidth   = 1920            // the kept "face" frame
	watchVehicleCropWidth = 1280
	watchVehicleQueue     = 8                // vehicle looks waiting; the oldest is dropped
	watchVehicleProfiles  = 8                // reference pictures in one look
	arrivalWindow         = 15 * time.Minute // a vehicle seen this recently makes its owner's face more expected
	instructionCooldown   = 5 * time.Minute  // after a turn for an instruction, done or not

	instructionTurnsPerEvent = 3
	smartAwaitRecognition    = 1500 * time.Millisecond

	// watchFacePictureMax is the largest picture face recognition takes.
	watchFacePictureMax = 6 << 20
	// watchFacesAtOnce is how many cameras are looked at for faces at
	// the same time.
	watchFacesAtOnce = 2
	// watchFaceRegions is how many people in one picture are looked at.
	watchFaceRegions = 4
	// watchWriteTimeout bounds a write that must happen even though the
	// recorder was told to stop.
	watchWriteTimeout = 10 * time.Second
	// watchForgetAfter is how long what is remembered about an event's
	// looks and turns is kept after it was last touched. An occurrence
	// never lasts longer than elevate.Longest.
	watchForgetAfter = time.Hour

	eventTypeDoorbell = "doorbell"
)

// watchLooks is what is remembered about the face looks at one event.
type watchLooks struct {
	// first is closed when the first look at the event is over, or when
	// it turned out that none is due.
	first     chan struct{}
	firstOnce sync.Once

	// The rest is guarded by watchState.mu.
	running bool
	tries   int
	// wanted is how many looks a report asked for while another call
	// was looking; that call makes them.
	wanted int
	last   time.Time
	// wrote, sure and best describe what the event carries: whether a
	// look was written, whether a face in it is a sure match, and the
	// highest similarity.
	wrote   bool
	sure    bool
	best    float64
	touched time.Time
	// all is who the faces of the best look are most like, whatever the
	// trust of the profile: the look at the person reads it. It is never
	// written on the event.
	all []faceMatch
}

func (l *watchLooks) firstOver() { l.firstOnce.Do(func() { close(l.first) }) }

// watchTurns is which standing instructions had a turn for one event.
type watchTurns struct {
	ids     map[string]bool
	touched time.Time
}

// watchQueue is the vehicle looks that wait; the newest are kept.
type watchQueue struct {
	items []events.Event
}

// push adds an event. With more than max waiting, the oldest is taken
// out and returned.
func (q *watchQueue) push(ev events.Event, max int) (dropped *events.Event) {
	q.items = append(q.items, ev)
	if len(q.items) > max {
		old := q.items[0]
		q.items = append([]events.Event(nil), q.items[1:]...)
		return &old
	}
	return nil
}

func (q *watchQueue) pop() (events.Event, bool) {
	if len(q.items) == 0 {
		return events.Event{}, false
	}
	ev := q.items[0]
	q.items = q.items[1:]
	return ev, true
}

// watchState is what watching keeps in memory for one API. Nothing in
// it decides whether a standing instruction is due: that is in the
// database.
type watchState struct {
	mu sync.Mutex
	// now is the clock and faceEvery the time between the looks at a
	// new event; tests replace them.
	now       func() time.Time
	faceEvery time.Duration

	looks   map[string]*watchLooks
	cameras map[string]*sync.Mutex
	// slots holds one token per camera being looked at for faces.
	slots chan struct{}

	vehicles    watchQueue
	vehicleBusy bool
	// people are the looks at a person that wait; personLooked is when
	// each event had its look, so that an event gets one.
	people       watchQueue
	personBusy   bool
	personLooked map[string]time.Time

	// turn is held while a standing instruction's turn runs: one at a
	// time for the whole recorder.
	turn sync.Mutex
	// rested is when the last turn for each instruction began.
	rested map[string]time.Time
	turns  map[string]*watchTurns

	// work counts what watchEvent started, so RunWatch can wait for it.
	work sync.WaitGroup
}

var (
	watchStatesMu sync.Mutex
	watchStates   = map[*API]*watchState{}
)

func (a *API) watch() *watchState {
	watchStatesMu.Lock()
	defer watchStatesMu.Unlock()
	w := watchStates[a]
	if w == nil {
		w = &watchState{
			now: time.Now, faceEvery: watchFaceEvery,
			looks: map[string]*watchLooks{}, cameras: map[string]*sync.Mutex{},
			slots:  make(chan struct{}, watchFacesAtOnce),
			rested: map[string]time.Time{}, turns: map[string]*watchTurns{},
			personLooked: map[string]time.Time{},
		}
		watchStates[a] = w
	}
	return w
}

func (w *watchState) clock() time.Time {
	w.mu.Lock()
	now := w.now
	w.mu.Unlock()
	return now()
}

// looksOf returns what is remembered about an event's face looks, and
// starts remembering when there is nothing yet.
func (w *watchState) looksOf(eventID string) *watchLooks {
	now := w.clock()
	w.mu.Lock()
	defer w.mu.Unlock()
	l := w.looks[eventID]
	if l == nil {
		for id, old := range w.looks {
			if !old.running && now.Sub(old.touched) > watchForgetAfter {
				old.firstOver()
				delete(w.looks, id)
			}
		}
		l = &watchLooks{first: make(chan struct{})}
		w.looks[eventID] = l
	}
	l.touched = now
	return l
}

func (a *API) watchLog(level logger.Level, format string, args ...any) {
	a.Log(level, "watch: "+format, args...)
}

// watchWriteCtx is for a write that must happen even though the
// recorder was told to stop.
func watchWriteCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), watchWriteTimeout)
}

// RunWatch recognises people and vehicles on the events of the bus and
// carries out standing instructions, until ctx ends. Core starts it.
func (a *API) RunWatch(ctx context.Context) {
	if a.EventsService == nil || a.Store == nil {
		return
	}
	bus, cancel := a.EventsService.Subscribe()
	defer cancel()
	a.watchBus(ctx, bus)
}

// watchBus hands every message of a bus subscription to watchEvent
// until ctx ends or the subscription closes, then waits for what was
// started.
func (a *API) watchBus(ctx context.Context, bus <-chan events.Event) {
	w := a.watch()
	defer w.work.Wait()
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-bus:
			if !ok {
				return
			}
			a.watchEvent(ctx, ev)
		}
	}
}

// watchEvent decides what one message of the bus needs and starts it.
// It never waits for a camera or a model. Only an event that reports
// more than motion is looked at. News of a recognition, of the
// assistant's judgement or of a spoken conversation is not a report and
// starts nothing: a look goes on to the standing instructions itself,
// never through the bus.
//
// A doorbell press is first offered to the conversations (voice.go),
// and only then do the standing instructions get their turn: a turn
// must find the conversation already going on, so that it leaves the
// speaking to it. A press that joins an event that is already there
// (Repeated) is offered too; the instructions run when they always did.
func (a *API) watchEvent(ctx context.Context, ev events.Event) {
	if ev.Change == events.Recognised || ev.Change == events.Judged || ev.Change == events.Talked {
		return
	}
	if !elevate.Event(ev.TypeID, ev.Source) {
		return
	}
	w := a.watch()
	first := ev.Change == events.Created || ev.Change == events.Upgraded
	doorbell := ev.TypeID == eventTypeDoorbell && (first || ev.Change == events.Repeated)
	if first || doorbell {
		w.work.Add(1)
		go func() {
			defer w.work.Done()
			if doorbell {
				a.voiceDoorbell(ctx, &ev)
			}
			if first {
				a.watchInstructions(ctx, &ev, false)
			}
		}()
	}
	switch ev.TypeID {
	case elevate.TypePerson, eventTypeDoorbell:
		w.work.Add(1)
		go func() {
			defer w.work.Done()
			a.watchFaces(ctx, ev)
		}()
		if first {
			a.watchQueuePerson(ctx, ev)
		}
	case elevate.TypeVehicle:
		if first {
			a.watchQueueVehicle(ctx, ev)
		}
	}
}

// watchQueueVehicle puts a vehicle event in line for its look. One is
// looked at at a time; with too many waiting the oldest is given up.
func (a *API) watchQueueVehicle(ctx context.Context, ev events.Event) {
	w := a.watch()
	w.mu.Lock()
	dropped := w.vehicles.push(ev, watchVehicleQueue)
	start := !w.vehicleBusy
	if start {
		w.vehicleBusy = true
		w.work.Add(1)
	}
	w.mu.Unlock()
	if dropped != nil {
		a.watchLog(logger.Warn, "vehicles are arriving faster than they can be looked at; event %s is not looked at", dropped.ID)
	}
	if !start {
		return
	}
	go func() {
		defer w.work.Done()
		for {
			w.mu.Lock()
			next, ok := w.vehicles.pop()
			if !ok || ctx.Err() != nil {
				w.vehicleBusy = false
				w.mu.Unlock()
				return
			}
			w.mu.Unlock()
			a.watchVehicle(ctx, next)
		}
	}()
}

// ---- pictures ----------------------------------------------------------------

var errWatchNoPicture = errors.New("the camera gave no picture")

// watchPicture takes the camera's full-resolution picture, the one a
// person gets when they ask for a snapshot, not the low-resolution
// stream detection watches. Recognition only runs when someone or
// something is there, so it can afford the good picture.
func (a *API) watchPicture(ctx context.Context, cameraID string) ([]byte, error) {
	a.mutex.RLock()
	capture := a.snapshotCapture
	a.mutex.RUnlock()
	if capture == nil {
		return nil, errWatchNoPicture
	}
	cctx, cancel := context.WithTimeout(ctx, guardCameraTimeout)
	defer cancel()
	raw, err := capture(cctx, cameraID)
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return nil, errWatchNoPicture
	}
	return raw, nil
}

// watchFitBytes makes a picture small enough for face recognition: one
// over the limit is written again at quality 85, and scaled down when
// that is still too large.
func watchFitBytes(jpg []byte) ([]byte, error) {
	if len(jpg) <= watchFacePictureMax {
		return jpg, nil
	}
	img, err := decodePicture(jpg)
	if err != nil {
		return nil, err
	}
	out, err := frames.JPEG(img, 85)
	if err != nil {
		return nil, err
	}
	if len(out) <= watchFacePictureMax {
		return out, nil
	}
	return scaleDownJPEG(out, watchFaceFrameWidth)
}

// watchObjects is what local detection follows at a camera of one kind
// (person, vehicle), the largest first; nil when it is off or saw
// nothing of that kind.
func (a *API) watchObjects(cameraID string, at time.Time, kind string) []defs.DetectedObject {
	if a.Detections == nil {
		return nil
	}
	raw := a.Detections(cameraID, at)
	if len(raw) == 0 {
		return nil
	}
	var seen defs.LocalDetections
	if json.Unmarshal(raw, &seen) != nil {
		return nil
	}
	var out []defs.DetectedObject
	for _, o := range seen.Objects {
		if o.Kind == kind && o.Box[2] > 0 && o.Box[3] > 0 {
			out = append(out, o)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].Box[2]*out[i].Box[3] > out[j].Box[2]*out[j].Box[3]
	})
	return out
}

// growBox grows a box, given as fractions of a picture, by `by` of its
// own size on every side, and keeps it inside the picture.
func growBox(b [4]float64, by float64) [4]float64 {
	x0, y0 := b[0]-b[2]*by, b[1]-b[3]*by
	x1, y1 := b[0]+b[2]*(1+by), b[1]+b[3]*(1+by)
	x0, y0 = max(x0, 0), max(y0, 0)
	x1, y1 = min(x1, 1), min(y1, 1)
	return [4]float64{x0, y0, max(x1-x0, 0), max(y1-y0, 0)}
}

// watchKeepPicture keeps a picture as an event's snapshot of one kind
// ("face", "vehicle"), in place of the one it had. It lies where the
// event's other pictures lie, <root>/<camera name>/<date>/<event
// id>-<kind>.jpg, and expires with the event.
func (a *API) watchKeepPicture(ctx context.Context, ev *events.Event, kind string, jpg []byte) error {
	if a.Store == nil || a.EventMediaRoot == nil {
		return errors.New("there is no folder for event pictures")
	}
	root := a.EventMediaRoot()
	if root == "" {
		return errors.New("there is no folder for event pictures")
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(jpg))
	if err != nil {
		return err
	}
	name := ev.CameraID
	if cam, cerr := a.Store.Cameras.GetByID(ctx, ev.CameraID); cerr == nil && cam != nil && cam.Name != "" {
		name = cam.Name
	}
	day := ev.ReceivedAt
	if day.IsZero() {
		day = ev.OccurredAt
	}
	dir := filepath.Join(root, filepath.Base(name), day.UTC().Format("2006-01-02"))
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	path := filepath.Join(dir, filepath.Base(ev.ID)+"-"+kind+".jpg")
	// Through a temporary file, so a reader never sees half a picture.
	tmp, err := os.CreateTemp(dir, "."+kind+"-*.tmp")
	if err != nil {
		return err
	}
	_, err = tmp.Write(jpg)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp.Name(), 0o640)
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		os.Remove(tmp.Name()) //nolint:errcheck
		return err
	}
	if err := a.Store.EventSnapshots.Delete(ctx, ev.ID, kind); err != nil && !errors.Is(err, store.ErrEventSnapshotNotFound) {
		return err
	}
	return a.Store.EventSnapshots.Insert(ctx, &store.EventSnapshot{
		EventID: ev.ID, Kind: kind, Width: cfg.Width, Height: cfg.Height, Path: path, SizeBytes: int64(len(jpg)),
	})
}

// watchEventPicture reads the picture recognition kept of an event,
// its "face" picture or else its "vehicle" picture, scaled for the
// assistant; nil when there is none.
func (a *API) watchEventPicture(ctx context.Context, eventID string) []byte {
	if a.Store == nil {
		return nil
	}
	for _, kind := range []string{faceSnapshotKind, vehicleSnapshotKind} {
		row, err := a.Store.EventSnapshots.Get(ctx, eventID, kind)
		if err != nil || row == nil {
			continue
		}
		data, err := os.ReadFile(row.Path)
		if err != nil {
			continue
		}
		if out, err := scaleDownJPEG(data, aiFrameWidth); err == nil {
			return out
		}
	}
	return nil
}
