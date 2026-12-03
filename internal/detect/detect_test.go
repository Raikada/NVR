package detect

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5/pkg/format"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/detect/proto"
	"github.com/bluenviron/mediamtx/internal/modellib"
	"github.com/bluenviron/mediamtx/internal/store"
	"github.com/bluenviron/mediamtx/internal/unit"
)

// The models are ensured before the worker starts, as the recorder
// itself for local detection, and the worker gets the configuration
// the contract gives.
func TestModelsFirstThenConfig(t *testing.T) {
	e := newEnv(t)
	if st := e.svc.Status(); st.State != StateOff {
		t.Fatalf("state before Start = %s", st.State)
	}
	e.spawner.prepare = func(_ int, _ *fakeWorker) {
		if got := e.models.calls(); !reflect.DeepEqual(got, []string{modellib.IDOnnxRuntime, modellib.IDDetector}) {
			t.Errorf("when the worker started, the models ensured were %v", got)
		}
	}
	e.svc.Start()
	e.svc.Start() // a second Start changes nothing
	w := e.spawner.next(t)

	var cfg proto.Config
	mustJSON(t, w.next(t, proto.MsgConfig), &cfg)
	want := proto.Config{
		Version:    proto.Version,
		RuntimeLib: "/models/onnxruntime/1/libonnxruntime.so",
		Model:      "/models/yolo26n/1/model.onnx",
		Labels:     []string{"person", "car"},
		InputSize:  640,
		Threads:    max(1, min(4, runtime.NumCPU()/2)),
	}
	if !reflect.DeepEqual(cfg, want) {
		t.Errorf("config = %+v, want %+v", cfg, want)
	}
	eventually(t, "running", func() bool { return e.svc.Status().State == StateRunning })
	if st := e.svc.Status(); st.Detail != "" || st.Downloading {
		t.Errorf("status while running = %+v", st)
	}
	for _, by := range e.models.actors {
		if by.Kind != defs.AuditActorKindSystem || by.ID != "recorder" || by.For != defs.ModelUserLocalDetection {
			t.Errorf("models were asked for by %+v", by)
		}
	}
	if e.spawner.count() != 1 {
		t.Errorf("%d workers were started, want 1", e.spawner.count())
	}
}

// A download that fails shows its cause and is tried again.
func TestFailingDownloadIsShownAndRetried(t *testing.T) {
	e := newEnv(t)
	e.models.setFail(errors.New("pypi.org answered 503"))
	e.svc.Start()
	eventually(t, "the error state", func() bool { return e.svc.Status().State == StateError })
	st := e.svc.Status()
	if !strings.Contains(st.Detail, "pypi.org answered 503") || !strings.Contains(st.Detail, "tries again") {
		t.Errorf("detail = %q, want the cause and that it is tried again", st.Detail)
	}
	if e.spawner.count() != 0 {
		t.Fatalf("a worker was started without the models")
	}
	eventually(t, "a second and third try", func() bool { return len(e.models.calls()) >= 3 })
	e.models.setFail(nil)
	e.spawner.next(t)
	eventually(t, "running", func() bool { return e.svc.Status().State == StateRunning })
}

// While the models download, the status carries the bytes.
func TestDownloadProgress(t *testing.T) {
	e := newEnv(t)
	release := make(chan struct{})
	blocking := &blockingModels{fakeModels: e.models, release: release}
	e.svc.d.Models = blocking
	e.models.mu.Lock()
	e.models.progress[modellib.IDDetector] = [2]int64{4_000_000, 10_000_000}
	e.models.mu.Unlock()
	e.svc.Start()
	eventually(t, "downloading the second model", func() bool {
		st := e.svc.Status()
		return st.Downloading && st.DoneBytes == 28_000_000
	})
	st := e.svc.Status()
	if st.State != StateSettingUp || st.TotalBytes != 34_000_000 {
		t.Errorf("status = %+v, want setting up with 28 of 34 MB", st)
	}
	close(release)
	eventually(t, "running", func() bool { return e.svc.Status().State == StateRunning })
	if e.svc.Status().Downloading {
		t.Errorf("still downloading while running")
	}
}

// blockingModels holds the detector's Ensure until released.
type blockingModels struct {
	*fakeModels
	release chan struct{}
}

func (b *blockingModels) Ensure(ctx context.Context, id string, by modellib.Actor) (string, error) {
	if id == modellib.IDDetector {
		select {
		case <-b.release:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	return b.fakeModels.Ensure(ctx, id, by)
}

// A camera with a low-resolution stream is read there, every picture;
// one without is read on its main stream, keyframes only.
func TestSubStreamPreferredMainStreamSparse(t *testing.T) {
	e := newEnv(t)
	e.camera("cam-a", "front", true)
	e.camera("cam-b", "yard", false)
	sub := e.mpeg4("front_sub")
	e.mpeg4("front") // there, but not to be used
	main := e.mpeg4("yard")
	e.svc.Start()
	w := e.spawner.next(t)

	opens := map[bool]proto.Open{}
	for i := 0; i < 2; i++ {
		o := w.nextOpen(t)
		opens[o.Sparse] = o
		if o.Codec != "mpeg4" {
			t.Errorf("codec = %q", o.Codec)
		}
	}
	if len(opens) != 2 {
		t.Fatalf("opens = %+v, want one sparse and one not", opens)
	}
	eventually(t, "two cameras watched", func() bool { return e.svc.Status().Cameras == 2 })
	if e.paths.open("front_sub") != 1 || e.paths.open("yard") != 1 || e.paths.open("front") != 0 {
		t.Errorf("readers: front_sub %d, yard %d, front %d", e.paths.open("front_sub"), e.paths.open("yard"), e.paths.open("front"))
	}

	// The sub stream: every unit from the first keyframe on, with the
	// configuration in front of the keyframe and the unit's time.
	at := t0.Add(time.Second)
	sub.write(at, unit.PayloadMPEG4Video(mpeg4Delta)) // before any keyframe: left out
	sub.write(at.Add(100*time.Millisecond), unit.PayloadMPEG4Video(mpeg4Key))
	sub.write(at.Add(200*time.Millisecond), unit.PayloadMPEG4Video(mpeg4Delta))
	u := w.nextUnit(t)
	if u.Cam != opens[false].Cam || !u.Key || !u.At.Equal(at.Add(100*time.Millisecond)) {
		t.Errorf("first unit = cam %d key %v at %s", u.Cam, u.Key, u.At)
	}
	if want := append(append([]byte(nil), mpeg4Config...), mpeg4Key...); string(u.Data) != string(want) {
		t.Errorf("keyframe data = % x, want the configuration and the frame", u.Data)
	}
	u = w.nextUnit(t)
	if u.Key || string(u.Data) != string(mpeg4Delta) {
		t.Errorf("second unit = key %v % x", u.Key, u.Data)
	}

	// The main stream: keyframes only.
	main.write(at, unit.PayloadMPEG4Video(mpeg4Key))
	main.write(at.Add(40*time.Millisecond), unit.PayloadMPEG4Video(mpeg4Delta))
	main.write(at.Add(time.Second), unit.PayloadMPEG4Video(mpeg4Key))
	for i := 0; i < 2; i++ {
		u = w.nextUnit(t)
		if u.Cam != opens[true].Cam || !u.Key {
			t.Errorf("sparse unit %d = cam %d key %v", i, u.Cam, u.Key)
		}
	}
	if !u.At.Equal(at.Add(time.Second)) {
		t.Errorf("the second sparse unit is from %s", u.At)
	}
}

// A unit without a time of its own, or with one far from the
// recorder's clock (a camera whose clock is wrong), gets the clock's.
func TestUnitTime(t *testing.T) {
	now := t0.Add(42 * time.Second)
	for _, tc := range []struct {
		name string
		ntp  time.Time
		want time.Time
	}{
		{"none", time.Time{}, now},
		{"the same", now, now},
		{"a little behind", now.Add(-1500 * time.Millisecond), now.Add(-1500 * time.Millisecond)},
		{"a little ahead", now.Add(2 * time.Second), now.Add(2 * time.Second)},
		{"hours behind", now.Add(-3 * time.Hour), now},
		{"ahead", now.Add(2001 * time.Millisecond), now},
	} {
		if got := unitTime(tc.ntp, now); !got.Equal(tc.want) {
			t.Errorf("%s: %s, want %s", tc.name, got, tc.want)
		}
	}

	e := newEnv(t)
	e.camera("cam-a", "front", true)
	sub := e.mpeg4("front_sub")
	e.svc.Start()
	w := e.spawner.next(t)
	w.nextOpen(t)
	// The worker hears of the camera before the reader is attached to
	// the stream; a unit written in between would be lost.
	eventually(t, "watched", func() bool { return e.svc.Status().Cameras == 1 })
	e.setNow(now)
	sub.write(time.Time{}, unit.PayloadMPEG4Video(mpeg4Key))
	if u := w.nextUnit(t); !u.At.Equal(now) {
		t.Errorf("unit at %s, want the clock's %s", u.At, now)
	}
	sub.write(now.Add(-time.Hour), unit.PayloadMPEG4Video(mpeg4Key))
	if u := w.nextUnit(t); !u.At.Equal(now) {
		t.Errorf("unit at %s, want the clock's %s", u.At, now)
	}
}

// A camera whose path is not there yet is tried again; one that is
// removed or renamed is closed; one whose stream ends is opened again.
func TestCamerasComeAndGo(t *testing.T) {
	e := newEnv(t)
	e.camera("cam-a", "front", true)
	e.svc.Start()
	w := e.spawner.next(t)
	eventually(t, "the path asked for twice", func() bool { return e.paths.askedFor("front_sub") >= 2 })
	if e.svc.Status().Cameras != 0 {
		t.Fatalf("a camera without a stream counts as watched")
	}
	e.mpeg4("front_sub")
	first := w.nextOpen(t)
	eventually(t, "watched", func() bool { return e.svc.Status().Cameras == 1 })

	// A path with no video the worker decodes is not opened.
	e.camera("cam-v", "vp8cam", false)
	e.paths.set("vp8cam", newTestStream(t, &format.VP8{PayloadTyp: 96}))
	eventually(t, "the vp8 path asked for twice", func() bool { return e.paths.askedFor("vp8cam") >= 2 })
	if e.paths.open("vp8cam") != 0 || e.svc.Status().Cameras != 1 {
		t.Errorf("a VP8 camera is watched")
	}
	if err := e.st.Cameras.Delete(context.Background(), "cam-v"); err != nil {
		t.Fatal(err)
	}

	// The stream ends: closed, then opened again under a new number.
	e.paths.lose("front_sub")
	var cl proto.Close
	mustJSON(t, w.next(t, proto.MsgClose), &cl)
	if cl.Cam != first.Cam {
		t.Errorf("closed cam %d, want %d", cl.Cam, first.Cam)
	}
	second := w.nextOpen(t)
	if second.Cam == first.Cam {
		t.Errorf("the camera was opened again under the same number")
	}

	// Renamed: the old path is closed and the new one opened.
	cam, err := e.st.Cameras.GetByID(context.Background(), "cam-a")
	if err != nil {
		t.Fatal(err)
	}
	cam.Name = "porch"
	if err := e.st.Cameras.Update(context.Background(), cam); err != nil {
		t.Fatal(err)
	}
	e.mpeg4("porch_sub")
	mustJSON(t, w.next(t, proto.MsgClose), &cl)
	if cl.Cam != second.Cam {
		t.Errorf("closed cam %d, want %d", cl.Cam, second.Cam)
	}
	w.nextOpen(t)
	eventually(t, "the old path released", func() bool { return e.paths.open("front_sub") == 0 && e.paths.open("porch_sub") == 1 })

	// Removed: closed for good.
	if err := e.st.Cameras.Delete(context.Background(), "cam-a"); err != nil {
		t.Fatal(err)
	}
	w.next(t, proto.MsgClose)
	eventually(t, "nothing watched", func() bool { return e.svc.Status().Cameras == 0 && e.paths.total() == 0 })
}

// While the worker reads nothing, the stream callback still returns at
// once; the queue fills, and what does not fit is dropped up to the
// next keyframe.
func TestFullQueueDropsAndNeverBlocks(t *testing.T) {
	e := newEnv(t)
	e.svc.t.writeStall = time.Hour // the stall is another test's subject
	e.camera("cam-a", "front", true)
	e.mpeg4("front_sub")
	e.svc.Start()
	w := e.spawner.next(t)
	open := w.nextOpen(t)
	eventually(t, "watched", func() bool { return e.svc.Status().Cameras == 1 })
	w.paused.Store(true)

	// Call the callback as the stream does, and time each call. The
	// first unit or two may be taken by the writer, which then blocks.
	se := currentSession(t, e)
	q := se.queue
	slowest := time.Duration(0)
	push := func(n int, key bool) {
		began := time.Now()
		se.out.push(q, proto.Unit{Cam: open.Cam, Key: key, At: t0.Add(time.Duration(n) * time.Millisecond), Data: []byte{byte(n), byte(n >> 8)}})
		if d := time.Since(began); d > slowest {
			slowest = d
		}
	}
	push(0, true)
	push(1, false)
	// Let the writer take what it is going to take and block, so that
	// it cannot free a place in the queue after dropping has begun.
	time.Sleep(200 * time.Millisecond)
	for n := 2; n < 200; n++ {
		push(n, false)
	}
	// Dropping now. More pictures are left out, a keyframe is not
	// taken while the queue is still full...
	push(200, true)
	if slowest > 10*time.Millisecond {
		t.Fatalf("a push took %s while the worker read nothing", slowest)
	}
	if got := se.out.dropped.Load(); got != 2 {
		t.Errorf("%d drops counted, want 2 (the first that did not fit, and the keyframe)", got)
	}

	// ...and with the worker reading again, everything up to the drop
	// arrives in order, then nothing until the next keyframe.
	w.paused.Store(false)
	last := -1
	for {
		u := w.nextUnit(t)
		n := int(u.Data[0]) | int(u.Data[1])<<8
		if n != last+1 {
			t.Fatalf("unit %d came after unit %d", n, last)
		}
		last = n
		if n >= queueSize-1 && len(w.got) == 0 {
			time.Sleep(50 * time.Millisecond)
			if len(w.got) == 0 {
				break
			}
		}
	}
	if last < queueSize-1 || last > queueSize+1 {
		t.Errorf("the last unit before the drop was %d, want about %d", last, queueSize)
	}
	push(300, false) // still dropped
	push(301, true)  // taken
	push(302, false)
	if u := w.nextUnit(t); !u.Key || u.Data[0] != byte(301&0xff) {
		t.Errorf("after the drop came key %v % x, want the keyframe 301", u.Key, u.Data)
	}
	if u := w.nextUnit(t); u.Key || u.Data[0] != byte(302&0xff) {
		t.Errorf("then came key %v % x, want 302", u.Key, u.Data)
	}
}

// watched is what a test needs of the one open camera of a session.
type watched struct {
	out   *outbox
	queue *camQueue
}

// currentSession finds the open camera's queue by pushing through the
// real stream callback's parts: the outbox and the queue it uses.
func currentSession(t testing.TB, e *env) watched {
	t.Helper()
	var found watched
	eventually(t, "an open reader", func() bool {
		e.paths.mu.Lock()
		defer e.paths.mu.Unlock()
		for _, list := range e.paths.readers {
			for _, r := range list {
				if cr, ok := r.(*camReader); ok && cr.queue != nil && cr.out != nil {
					found = watched{cr.out, cr.queue}
					return true
				}
			}
		}
		return false
	})
	return found
}

// The same through the real stream: its callback returns within 10 ms
// however long the worker has read nothing.
func TestStreamCallbackReturnsAtOnce(t *testing.T) {
	e := newEnv(t)
	e.svc.t.writeStall = time.Hour
	e.camera("cam-a", "front", true)
	ts := e.mpeg4("front_sub")
	e.svc.Start()
	w := e.spawner.next(t)
	w.nextOpen(t)
	eventually(t, "watched", func() bool { return e.svc.Status().Cameras == 1 })
	w.paused.Store(true)

	rdr := currentReader(t, e)
	cb := rdr.callback
	frame := make([]byte, 100_000)
	copy(frame, mpeg4Key)
	slowest := time.Duration(0)
	for n := 0; n < 500; n++ {
		p := frame
		if n%50 != 0 {
			p = mpeg4Delta
		}
		began := time.Now()
		if err := cb(&unit.Unit{NTP: t0.Add(time.Duration(n) * 40 * time.Millisecond), Payload: unit.PayloadMPEG4Video(p)}); err != nil {
			t.Fatalf("the callback returned an error: %v", err)
		}
		if d := time.Since(began); d > slowest {
			slowest = d
		}
	}
	if slowest > 10*time.Millisecond {
		t.Fatalf("the callback took %s while the worker read nothing", slowest)
	}
	if rdr.out.dropped.Load() == 0 {
		t.Errorf("nothing was dropped though the worker read nothing")
	}
	// And the stream itself is not held up either.
	done := make(chan struct{})
	go func() {
		for n := 0; n < 200; n++ {
			ts.write(t0, unit.PayloadMPEG4Video(mpeg4Delta))
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("writing to the stream blocked while the worker read nothing")
	}
}

func currentReader(t testing.TB, e *env) *camReader {
	t.Helper()
	var found *camReader
	eventually(t, "an open reader", func() bool {
		e.paths.mu.Lock()
		defer e.paths.mu.Unlock()
		for _, list := range e.paths.readers {
			for _, r := range list {
				if cr, ok := r.(*camReader); ok && cr.callback != nil {
					found = cr
					return true
				}
			}
		}
		return false
	})
	return found
}

// A worker that exits, one that reports a fatal error and one that
// never answers are each replaced, and the cameras opened again.
func TestWorkerIsRestarted(t *testing.T) {
	for _, how := range []string{"exit", "fatal", "no answer", "stops reading"} {
		t.Run(how, func(t *testing.T) {
			e := newEnv(t)
			e.camera("cam-a", "front", true)
			ts := e.mpeg4("front_sub")
			e.spawner.prepare = func(n int, w *fakeWorker) {
				if n == 0 && how == "no answer" {
					w.answer = false
				}
			}
			e.svc.Start()
			first := e.spawner.next(t)
			wantDetail := ""
			switch how {
			case "exit":
				first.nextOpen(t)
				first.mu.Lock()
				first.stderr = "loading the model\nsomething broke in native code\n"
				first.mu.Unlock()
				first.exit(errors.New("exit status 139"))
				wantDetail = "it ended (exit status 139): something broke in native code"
			case "fatal":
				first.nextOpen(t)
				_ = first.w.JSON(proto.MsgFatal, proto.Fatal{Error: "The detection model could not be run."})
				wantDetail = "The detection model could not be run."
			case "no answer":
				wantDetail = "it did not answer within 0 seconds"
			case "stops reading":
				first.nextOpen(t)
				eventually(t, "watched", func() bool { return e.svc.Status().Cameras == 1 })
				first.paused.Store(true)
				first.ignoreClose = true
				for n := 0; n < 4; n++ {
					ts.write(t0, unit.PayloadMPEG4Video(mpeg4Key))
				}
				wantDetail = "it took no video for 0 seconds"
			}
			second := e.spawner.next(t)
			second.next(t, proto.MsgConfig)
			second.nextOpen(t)
			eventually(t, "running again", func() bool {
				st := e.svc.Status()
				return st.State == StateRunning && st.Cameras == 1
			})
			eventually(t, "the first worker gone", first.gone)
			if !e.logs.has("the detection worker stopped: " + wantDetail) {
				e.logs.mu.Lock()
				defer e.logs.mu.Unlock()
				t.Errorf("the log does not say %q:\n%s", wantDetail, strings.Join(e.logs.lines, "\n"))
			}
			if how == "stops reading" && !first.killed.Load() {
				t.Errorf("a worker that stopped reading was not killed")
			}
			if e.paths.open("front_sub") != 1 {
				t.Errorf("%d readers on the path after the restart, want 1", e.paths.open("front_sub"))
			}
		})
	}
}

// Five failures in a row are the error state, with the last cause; it
// keeps trying, and a worker that comes up clears it.
func TestFiveFailuresAreAnError(t *testing.T) {
	e := newEnv(t)
	bad := true
	e.spawner.prepare = func(_ int, w *fakeWorker) {
		if bad {
			w.answer = false
			go func() {
				w.next(t, proto.MsgConfig)
				_ = w.w.JSON(proto.MsgFatal, proto.Fatal{Error: "This model's output ([1 7 9]) is not a layout the recorder reads."})
			}()
		}
	}
	e.svc.Start()
	for i := 0; i < 4; i++ {
		e.spawner.next(t)
		if st := e.svc.Status(); st.State == StateError {
			t.Fatalf("the error state after %d failures", i)
		}
	}
	eventually(t, "the error state", func() bool { return e.svc.Status().State == StateError })
	want := "The detection worker keeps stopping: This model's output ([1 7 9]) is not a layout the recorder reads."
	if st := e.svc.Status(); st.Detail != want {
		t.Errorf("detail = %q, want %q", st.Detail, want)
	}
	if n := e.spawner.count(); n != 5 {
		t.Errorf("%d workers were started before the error state, want 5", n)
	}
	// It tries again, less often, and still says what is wrong.
	eventually(t, "a sixth try", func() bool { return e.spawner.count() >= 6 })
	if st := e.svc.Status(); st.State != StateError {
		t.Errorf("state while trying again = %s", st.State)
	}
	e.spawner.mu.Lock()
	bad = false
	e.spawner.mu.Unlock()
	eventually(t, "running", func() bool { return e.svc.Status().State == StateRunning })
}

// A worker that cannot be started at all counts the same.
func TestWorkerThatCannotStart(t *testing.T) {
	e := newEnv(t)
	e.spawner.fail = errors.New("fork/exec /usr/local/bin/raikada: permission denied")
	e.svc.Start()
	eventually(t, "the error state", func() bool { return e.svc.Status().State == StateError })
	if st := e.svc.Status(); !strings.Contains(st.Detail, "keeps stopping: it could not be started: fork/exec") {
		t.Errorf("detail = %q", st.Detail)
	}
}

func personAt(x float64, score float32) []proto.Detection {
	return []proto.Detection{{Label: "person", Score: score, Box: [4]float32{float32(x), 0.3, 0.1, 0.4}}}
}

// A sequence of results becomes one person event with the payload of
// the contract, its best picture as a row and a file, and one
// replacement when a better picture arrives.
func TestResultsBecomeOneEventWithItsBestPicture(t *testing.T) {
	e := newEnv(t)
	e.camera("cam-a", "front", true)
	e.mpeg4("front_sub")
	e.svc.Start()
	w := e.spawner.next(t)
	cam := w.nextOpen(t).Cam
	eventually(t, "watched", func() bool { return e.svc.Status().Cameras == 1 })

	small, big := picture(t, 32, 24), picture(t, 64, 48)
	at := t0
	send := func(dets []proto.Detection, pic []byte, ms float64) {
		e.setNow(at)
		w.result(t, proto.Result{
			Cam: cam, At: at.UnixMicro(), Width: 640, Height: 360,
			Motion: true, Inferred: true, InferMS: ms, Detections: dets,
		}, pic)
		at = at.Add(200 * time.Millisecond)
	}
	for i := 0; i < 30; i++ { // 6 s of nothing
		send(nil, nil, 40)
	}
	send(personAt(0.10, 0.8), small, 42)
	send(personAt(0.14, 0.8), nil, 42)
	eventAt := at
	send(personAt(0.18, 0.8), nil, 42)

	var ev *store.Event
	eventually(t, "the event", func() bool {
		rows, _, err := e.st.Events.List(context.Background(), store.ListEventsFilter{Limit: 10})
		if err != nil || len(rows) == 0 {
			return false
		}
		ev = rows[0]
		return true
	})
	if ev.CameraID != "cam-a" || ev.TypeID != "person" || ev.Source != "local_detection" || ev.Severity != "info" {
		t.Errorf("event = %+v", ev)
	}
	if !ev.OccurredAt.Equal(eventAt) {
		t.Errorf("event at %s, want the picture's time %s", ev.OccurredAt, eventAt)
	}
	var payload defs.LocalDetectionPayload
	mustJSON(t, []byte(ev.PayloadJSON), &payload)
	d := payload.Detection
	if payload.Model != "yolo26n" || d.Label != "person" || d.Kind != "person" || d.TrackID == "" ||
		d.Stationary || d.SeenSeconds != 0 || len(payload.Others) != 0 {
		t.Errorf("payload = %+v", payload)
	}
	if d.Score < 0.79 || d.Score > 0.81 || d.Box[0] < 0.179 || d.Box[0] > 0.181 || d.Box[2] < 0.099 || d.Box[2] > 0.101 {
		t.Errorf("detection = %+v", d)
	}

	// The best picture so far: the small one.
	var row *store.EventSnapshot
	eventually(t, "the best row", func() bool {
		r, err := e.st.EventSnapshots.Get(context.Background(), ev.ID, SnapshotKindBest)
		row = r
		return err == nil
	})
	wantPath := filepath.Join(e.root, "front", "2026-12-02", ev.ID+"-best.jpg")
	if row.Path != wantPath || row.Width != 32 || row.Height != 24 || row.SizeBytes != int64(len(small)) {
		t.Errorf("row = %+v, want %s 32x24 %d bytes", row, wantPath, len(small))
	}
	if got, err := os.ReadFile(wantPath); err != nil || string(got) != string(small) {
		t.Errorf("the file is not the small picture (%v)", err)
	}

	// Current lists the person.
	var cur defs.LocalDetections
	mustJSON(t, e.svc.Current("cam-a", at), &cur)
	if cur.Model != "yolo26n" || len(cur.Objects) != 1 || cur.Objects[0].TrackID != d.TrackID || !cur.AsOf.Equal(eventAt) {
		t.Errorf("current = %+v", cur)
	}
	eventually(t, "the status", func() bool { return e.svc.Status().Objects == 1 })
	if st := e.svc.Status(); st.PictureMS < 40 || st.PictureMS > 42 || st.Behind {
		t.Errorf("status = %+v, want about 40 ms and not behind", st)
	}

	// A better picture, then the person leaves: the file and the row
	// are replaced, once.
	send([]proto.Detection{{Label: "person", Score: 0.9, Box: [4]float32{0.3, 0.2, 0.2, 0.6}}}, big, 42)
	for i := 0; i < 12; i++ {
		send(nil, nil, 40)
	}
	eventually(t, "the replacement", func() bool {
		r, err := e.st.EventSnapshots.Get(context.Background(), ev.ID, SnapshotKindBest)
		row = r
		return err == nil && r.Width == 64
	})
	if row.Path != wantPath || row.Height != 48 || row.SizeBytes != int64(len(big)) {
		t.Errorf("row after the replacement = %+v", row)
	}
	if got, err := os.ReadFile(wantPath); err != nil || string(got) != string(big) {
		t.Errorf("the file is not the big picture (%v)", err)
	}
	entries, err := os.ReadDir(filepath.Dir(wantPath))
	if err != nil || len(entries) != 1 {
		t.Errorf("the folder holds %d files, want only the picture (%v)", len(entries), err)
	}
	rows, _, _ := e.st.Events.List(context.Background(), store.ListEventsFilter{Limit: 10})
	if len(rows) != 1 {
		t.Errorf("%d events, want one", len(rows))
	}
	var none defs.LocalDetections
	mustJSON(t, e.svc.Current("cam-a", at), &none)
	if none.Objects == nil || len(none.Objects) != 0 {
		t.Errorf("current after the person left = %+v, want an empty list", none)
	}
}

// More than half the pictures with motion skipped is "behind".
func TestBehind(t *testing.T) {
	e := newEnv(t)
	e.camera("cam-a", "front", true)
	e.mpeg4("front_sub")
	e.svc.Start()
	w := e.spawner.next(t)
	cam := w.nextOpen(t).Cam
	eventually(t, "watched", func() bool { return e.svc.Status().Cameras == 1 })
	for i := 0; i < 5; i++ {
		w.result(t, proto.Result{Cam: cam, At: t0.UnixMicro(), Motion: true, Inferred: true, Skipped: 3, InferMS: 900}, nil)
	}
	eventually(t, "behind", func() bool { return e.svc.Status().Behind })
	if ms := e.svc.Status().PictureMS; ms != 900 {
		t.Errorf("%v ms a picture, want 900", ms)
	}
	// A minute later that is forgotten.
	e.setNow(t0.Add(61 * time.Second))
	if st := e.svc.Status(); st.Behind || st.PictureMS != 0 {
		t.Errorf("a minute later: %+v", st)
	}
}

// Current answers for a fresh result, and with nil for a stale one, an
// unknown camera, and when detection is off.
func TestCurrent(t *testing.T) {
	e := newEnv(t)
	if e.svc.Current("cam-a", t0) != nil {
		t.Errorf("an answer before Start")
	}
	e.camera("cam-a", "front", true)
	e.mpeg4("front_sub")
	e.svc.Start()
	w := e.spawner.next(t)
	cam := w.nextOpen(t).Cam
	eventually(t, "watched", func() bool { return e.svc.Status().Cameras == 1 })
	if e.svc.Current("cam-a", t0) != nil {
		t.Errorf("an answer before any result")
	}
	w.result(t, proto.Result{Cam: cam, At: t0.UnixMicro(), Motion: true, Inferred: true}, nil)
	eventually(t, "a fresh answer", func() bool { return e.svc.Current("cam-a", t0.Add(time.Second)) != nil })

	var cur defs.LocalDetections
	raw := e.svc.Current("cam-a", t0.Add(10*time.Second))
	mustJSON(t, raw, &cur)
	if !strings.Contains(string(raw), `"objects":[]`) || !cur.AsOf.Equal(t0) || cur.Model != "yolo26n" {
		t.Errorf("current = %s", raw)
	}
	if e.svc.Current("cam-a", t0.Add(-time.Hour)) == nil {
		t.Errorf("no answer for a time before the last result")
	}
	if e.svc.Current("cam-a", t0.Add(10*time.Second+time.Millisecond)) != nil {
		t.Errorf("an answer from a result more than 10 s old")
	}
	if e.svc.Current("cam-b", t0) != nil {
		t.Errorf("an answer for an unknown camera")
	}
	e.svc.Stop()
	if e.svc.Current("cam-a", t0.Add(time.Second)) != nil {
		t.Errorf("an answer after Stop")
	}
	if st := e.svc.Status(); st.State != StateOff {
		t.Errorf("state after Stop = %s", st.State)
	}
}

// Stop ends the worker by closing its input, gives the readers back,
// and leaves no goroutine; a worker that does not leave is killed.
func TestStopLeavesNothingBehind(t *testing.T) {
	for _, stubborn := range []bool{false, true} {
		name := "worker leaves"
		if stubborn {
			name = "worker has to be killed"
		}
		t.Run(name, func(t *testing.T) {
			before := len(detectGoroutines())
			e := newEnv(t)
			e.camera("cam-a", "front", true)
			e.camera("cam-b", "yard", false)
			e.mpeg4("front_sub")
			e.mpeg4("yard")
			e.spawner.prepare = func(_ int, w *fakeWorker) { w.ignoreClose = stubborn }
			e.svc.Start()
			w := e.spawner.next(t)
			eventually(t, "two cameras watched", func() bool { return e.svc.Status().Cameras == 2 })

			began := time.Now()
			e.svc.Stop()
			if d := time.Since(began); d > 2*time.Second {
				t.Errorf("Stop took %s", d)
			}
			if !w.gone() {
				t.Fatalf("the worker is still there after Stop")
			}
			if w.killed.Load() != stubborn {
				t.Errorf("killed = %v, want %v", w.killed.Load(), stubborn)
			}
			if n := e.paths.total(); n != 0 {
				t.Errorf("%d readers are still on the paths", n)
			}
			if st := e.svc.Status(); st.State != StateOff || st.Cameras != 0 {
				t.Errorf("status after Stop = %+v", st)
			}
			eventually(t, "no goroutine of the service left", func() bool { return len(detectGoroutines()) <= before })
			if left := detectGoroutines(); len(left) > before {
				t.Errorf("goroutines left:\n%s", strings.Join(left, "\n\n"))
			}
			e.svc.Stop() // a second Stop changes nothing

			// And it can be started again.
			e.svc.Start()
			e.spawner.next(t)
			eventually(t, "running again", func() bool {
				st := e.svc.Status()
				return st.State == StateRunning && st.Cameras == 2
			})
		})
	}
}

// Stop during a download does not wait for it.
func TestStopWhileDownloading(t *testing.T) {
	e := newEnv(t)
	e.svc.d.Models = &blockingModels{fakeModels: e.models, release: make(chan struct{})}
	e.svc.Start()
	eventually(t, "downloading", func() bool { return e.svc.Status().Downloading })
	began := time.Now()
	e.svc.Stop()
	if d := time.Since(began); d > time.Second {
		t.Errorf("Stop took %s", d)
	}
	if e.spawner.count() != 0 {
		t.Errorf("a worker was started")
	}
}

func TestStatusJSONShape(t *testing.T) {
	// The wire shapes of 5.1 marshal with the names the client reads.
	raw, err := json.Marshal(defs.LocalDetectionPayload{
		Detection: defs.DetectedObject{TrackID: "a-1", Label: "truck", Kind: "vehicle", Score: 0.5, Box: [4]float64{0.1, 0.2, 0.3, 0.4}, Stationary: true, SeenSeconds: 7},
		Model:     "yolo26n",
	})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"detection":{"track_id":"a-1","label":"truck","kind":"vehicle","score":0.5,"box":[0.1,0.2,0.3,0.4],"stationary":true,"seen_seconds":7},"model":"yolo26n"}`
	if string(raw) != want {
		t.Errorf("payload = %s\nwant      %s", raw, want)
	}
}
