package worker

import (
	"bytes"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/asticode/go-astiav"

	"github.com/bluenviron/mediamtx/internal/detect/detecttest"
	"github.com/bluenviron/mediamtx/internal/detect/proto"
	"github.com/bluenviron/mediamtx/internal/modellib"
	"github.com/bluenviron/mediamtx/internal/modellib/modellibtest"
)

var t0 = time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

// message is one message the worker wrote.
type message struct {
	typ proto.MsgType
	p   []byte
}

// lockedBuffer is the worker's standard error in a test.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// run is a worker running Main over in-memory pipes.
type run struct {
	t      *testing.T
	in     *io.PipeWriter
	w      *proto.Writer
	msgs   chan message
	exit   chan int
	stderr *lockedBuffer
	ended  bool
}

func startWorker(t *testing.T) *run {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	r := &run{
		t:      t,
		in:     inW,
		w:      proto.NewWriter(inW),
		msgs:   make(chan message, 4096),
		exit:   make(chan int, 1),
		stderr: &lockedBuffer{},
	}
	go func() {
		code := Main(inR, outW, r.stderr)
		outW.Close()
		// A worker that left early no longer reads: let the test's
		// writes fail instead of blocking.
		inR.Close()
		r.exit <- code
	}()
	go func() {
		defer close(r.msgs)
		rd := proto.NewReader(outR)
		for {
			typ, p, err := rd.Next()
			if err != nil {
				if err != io.EOF {
					t.Errorf("reading the worker's output: %v", err)
				}
				return
			}
			r.msgs <- message{typ, append([]byte(nil), p...)}
		}
	}()
	t.Cleanup(func() {
		if !r.ended {
			r.in.Close()
			<-r.exit
		}
	})
	return r
}

// next returns the worker's next message.
func (r *run) next() message {
	r.t.Helper()
	select {
	case m, ok := <-r.msgs:
		if !ok {
			r.t.Fatalf("the worker's output ended; it said: %s", r.stderr.String())
		}
		return m
	case <-time.After(30 * time.Second):
		r.t.Fatal("no message from the worker in 30 s")
	}
	return message{}
}

// end closes the worker's input and returns what it still wrote and
// its exit status.
func (r *run) end() ([]message, int) {
	r.t.Helper()
	r.in.Close()
	var rest []message
	for m := range r.msgs {
		rest = append(rest, m)
	}
	r.ended = true
	select {
	case code := <-r.exit:
		return rest, code
	case <-time.After(30 * time.Second):
		r.t.Fatal("the worker did not leave within 30 s of the end of its input")
	}
	return nil, -1
}

// testConfig writes the test model and returns a configuration for it
// with the real ONNX Runtime.
func testConfig(t *testing.T) proto.Config {
	t.Helper()
	lib := detecttest.RuntimeLibrary(t)
	model := filepath.Join(t.TempDir(), "model.onnx")
	labels := detecttest.WriteModel(t, model)
	return proto.Config{
		Version:    proto.Version,
		RuntimeLib: lib,
		Model:      model,
		Labels:     labels,
		InputSize:  640,
		Threads:    2,
	}
}

// ready starts a worker on the test model and takes its Ready.
func ready(t *testing.T) *run {
	t.Helper()
	r := startWorker(t)
	if err := r.w.JSON(proto.MsgConfig, testConfig(t)); err != nil {
		t.Fatal(err)
	}
	m := r.next()
	if m.typ != proto.MsgReady {
		t.Fatalf("first message has type %d (%s), want ready", m.typ, m.p)
	}
	var rd proto.Ready
	if err := json.Unmarshal(m.p, &rd); err != nil {
		t.Fatal(err)
	}
	if rd.Version != proto.Version || rd.Input != [2]int{320, 320} || rd.Layout != "rows6" {
		t.Fatalf("ready: %+v, want version %d, input 320x320, layout rows6", rd, proto.Version)
	}
	return r
}

func (r *run) open(cam uint16, codec string, sparse bool) {
	r.t.Helper()
	if err := r.w.JSON(proto.MsgOpen, proto.Open{Cam: cam, Codec: codec, Sparse: sparse}); err != nil {
		r.t.Fatal(err)
	}
}

func (r *run) send(units ...proto.Unit) {
	r.t.Helper()
	for _, u := range units {
		if err := r.w.Unit(u); err != nil {
			r.t.Fatal(err)
		}
	}
}

// result is a decoded MsgResult.
type result struct {
	proto.Result
	picture []byte
}

func (r result) at() time.Time { return time.UnixMicro(r.At) }

// split sorts the worker's messages into results and camera errors.
func split(t *testing.T, msgs []message) (results []result, camErrors []proto.CamError) {
	t.Helper()
	for _, m := range msgs {
		switch m.typ {
		case proto.MsgResult:
			res, pic, err := proto.DecodeResult(m.p)
			if err != nil {
				t.Fatal(err)
			}
			results = append(results, result{res, pic})
		case proto.MsgCamError:
			var ce proto.CamError
			if err := json.Unmarshal(m.p, &ce); err != nil {
				t.Fatal(err)
			}
			camErrors = append(camErrors, ce)
		default:
			t.Fatalf("unexpected message of type %d: %s", m.typ, m.p)
		}
	}
	return results, camErrors
}

func find(dets []proto.Detection, label string) (proto.Detection, bool) {
	for _, d := range dets {
		if d.Label == label {
			return d, true
		}
	}
	return proto.Detection{}, false
}

func boxNear(got, want [4]float32, by float64) bool {
	for i := range got {
		if math.Abs(float64(got[i]-want[i])) > by {
			return false
		}
	}
	return true
}

func TestReadyThenEndOfInput(t *testing.T) {
	r := ready(t)
	rest, code := r.end()
	if code != 0 {
		t.Fatalf("exit status %d at the end of input, want 0; the worker said: %s", code, r.stderr.String())
	}
	if len(rest) != 0 {
		t.Fatalf("%d messages after ready with no camera", len(rest))
	}
}

func TestNoInputAtAll(t *testing.T) {
	r := startWorker(t)
	rest, code := r.end()
	if code != 0 || len(rest) != 0 {
		t.Fatalf("exit status %d and %d messages for an empty input, want 0 and none", code, len(rest))
	}
}

// The box of the test model's row 0, mapped back from a 320x320 input
// to a 64x48 picture.
var personBox = [4]float32{0.1, 0.2333, 0.4, 0.5333}

// The box of row 1.
var carBox = [4]float32{0.5, 0.2333, 0.4, 0.5333}

func TestStillThenMovingRed(t *testing.T) {
	r := ready(t)
	r.open(3, "mpeg4", false)
	units := detecttest.Video(t, 3, t0, 20, 20, "red")
	// The first picture alone, until the detector has been over it;
	// then the rest as fast as the pipe takes them.
	r.send(units[0])
	msgs := []message{r.next()}
	r.send(units[1:]...)
	rest, code := r.end()
	msgs = append(msgs, rest...)
	if code != 0 {
		t.Fatalf("exit status %d; the worker said: %s", code, r.stderr.String())
	}
	results, camErrors := split(t, msgs)
	if len(camErrors) != 0 {
		t.Fatalf("camera errors: %+v", camErrors)
	}
	// 40 pictures at 10 a second, one examined every 200 ms: 20. The
	// test sends them far faster than a camera would, so the detector
	// may be handed a newer picture before it started on the last
	// one; those are counted, not lost.
	total := 0
	for _, res := range results {
		total += 1 + res.Skipped
	}
	if total != 20 {
		t.Fatalf("%d results and skipped pictures, want 20", total)
	}

	moveStart := t0.Add(2 * time.Second)
	var last, lastPicture time.Time
	people, pictures := 0, 0
	for i, res := range results {
		if res.Cam != 3 || res.Width != 64 || res.Height != 48 {
			t.Fatalf("result %d: camera %d, %dx%d", i, res.Cam, res.Width, res.Height)
		}
		if off := res.at().Sub(t0); off%(200*time.Millisecond) != 0 || (i > 0 && !res.at().After(last)) {
			t.Fatalf("result %d is of %v, after one of %v", i, off, last.Sub(t0))
		}
		last = res.at()
		if res.at().Before(moveStart) && res.Skipped != 0 {
			t.Fatalf("still picture %d reports %d skipped pictures", i, res.Skipped)
		}
		if i == 0 {
			if !res.Inferred || res.Motion || len(res.Detections) != 0 {
				t.Fatalf("the first picture: %+v; want the detector run, no motion, nothing found", res.Result)
			}
			continue
		}
		if res.at().Before(moveStart) {
			if res.Motion || res.Inferred || len(res.Detections) != 0 || len(res.picture) != 0 {
				t.Fatalf("still picture %d: %+v", i, res.Result)
			}
			continue
		}
		if !res.Motion {
			t.Fatalf("no motion in moving picture %d: %+v", i, res.Result)
		}
		if !res.Inferred {
			t.Fatalf("moving picture %d has a result but the detector did not run: %+v", i, res.Result)
		}
		if res.InferMS <= 0 {
			t.Errorf("result %d: the detector ran in %v ms", i, res.InferMS)
		}
		d, ok := find(res.Detections, "person")
		if !ok || len(res.Detections) != 1 {
			t.Fatalf("moving picture %d: %+v, want one person", i, res.Detections)
		}
		people++
		if d.Score < 0.9 || !boxNear(d.Box, personBox, 0.01) {
			t.Fatalf("person %+v, want box %v with a score near 1", d, personBox)
		}
		if len(res.picture) == 0 {
			continue
		}
		pictures++
		if !lastPicture.IsZero() && res.at().Sub(lastPicture) < 500*time.Millisecond {
			t.Fatalf("two pictures %v apart", res.at().Sub(lastPicture))
		}
		lastPicture = res.at()
		img, err := jpeg.Decode(bytes.NewReader(res.picture))
		if err != nil {
			t.Fatalf("the attached picture does not decode: %v", err)
		}
		if b := img.Bounds(); b.Dx() != 320 || b.Dy() != 240 {
			t.Fatalf("the attached picture is %dx%d, want 320x240", b.Dx(), b.Dy())
		}
		// The block is red in the picture too.
		red := 0
		for py := 70; py < 170; py += 10 {
			for px := 5; px < 320; px += 5 {
				cr, cg, cb, _ := img.At(px, py).RGBA()
				if cr>>8 > 180 && cg>>8 < 90 && cb>>8 < 90 {
					red++
				}
			}
		}
		if red < 50 {
			t.Fatalf("the attached picture shows no red block (%d red samples)", red)
		}
	}
	if people == 0 {
		t.Fatal("no person was found while the red block moved")
	}
	if pictures == 0 {
		t.Fatal("no picture was attached to a result with a person")
	}
}

func TestBlueIsCar(t *testing.T) {
	r := ready(t)
	r.open(1, "mpeg4", false)
	r.send(detecttest.Video(t, 1, t0, 10, 20, "blue")...)
	msgs, code := r.end()
	if code != 0 {
		t.Fatalf("exit status %d; the worker said: %s", code, r.stderr.String())
	}
	results, _ := split(t, msgs)
	cars := 0
	for _, res := range results {
		if _, ok := find(res.Detections, "person"); ok {
			t.Fatalf("a blue block was called a person: %+v", res.Detections)
		}
		if d, ok := find(res.Detections, "car"); ok {
			cars++
			if d.Score < 0.9 || !boxNear(d.Box, carBox, 0.01) {
				t.Fatalf("car %+v, want box %v with a score near 1", d, carBox)
			}
		}
	}
	if cars == 0 {
		t.Fatal("no car was found for a blue block: the colour channels are in the wrong order")
	}
}

func TestClips(t *testing.T) {
	for _, codec := range []string{"h264", "h265"} {
		t.Run(codec, func(t *testing.T) {
			r := ready(t)
			r.open(9, codec, false)
			units := detecttest.Clip(t, 9, codec, t0)
			if len(units) != 30 {
				t.Fatalf("the clip has %d pictures, want 30", len(units))
			}
			if !units[0].Key {
				t.Fatal("the clip does not start with a keyframe")
			}
			r.send(units...)
			msgs, code := r.end()
			if code != 0 {
				t.Fatalf("exit status %d; the worker said: %s", code, r.stderr.String())
			}
			results, camErrors := split(t, msgs)
			if len(camErrors) != 0 {
				t.Fatalf("camera errors: %+v", camErrors)
			}
			if len(results) == 0 {
				t.Fatal("no result for the clip")
			}
			inferred := false
			for _, res := range results {
				if res.Width != 1920 || res.Height != 1080 {
					t.Fatalf("the picture is %dx%d, want 1920x1080", res.Width, res.Height)
				}
				inferred = inferred || res.Inferred
			}
			if !inferred {
				t.Fatal("the detector ran on no picture of the clip")
			}
			t.Logf("%d results for %d pictures over %v", len(results), len(units), units[len(units)-1].At.Sub(units[0].At))
		})
	}
}

func TestSparseExaminesEveryKeyframe(t *testing.T) {
	r := ready(t)
	r.open(2, "mpeg4", true)
	// Keyframes only, 100 ms apart by their times: closer than the
	// 200 ms of a full stream, and still every one is examined.
	var keys []proto.Unit
	for start := 0; start < 4; start++ {
		units := detecttest.Video(t, 2, t0.Add(time.Duration(start)*100*time.Millisecond), 1, 0, "red")
		if !units[0].Key {
			t.Fatal("the first picture of a video is not a keyframe")
		}
		keys = append(keys, units[0])
	}
	r.send(keys...)
	msgs, code := r.end()
	if code != 0 {
		t.Fatalf("exit status %d; the worker said: %s", code, r.stderr.String())
	}
	results, camErrors := split(t, msgs)
	if len(camErrors) != 0 {
		t.Fatalf("camera errors: %+v", camErrors)
	}
	if len(results) != 4 {
		t.Fatalf("%d results for 4 keyframes", len(results))
	}
	for i, res := range results {
		if want := t0.Add(time.Duration(i) * 100 * time.Millisecond); !res.at().Equal(want) {
			t.Fatalf("result %d is of %v, want %v", i, res.at().Sub(t0), want.Sub(t0))
		}
	}
}

func TestCorruptUnit(t *testing.T) {
	r := ready(t)
	r.open(4, "mpeg4", false)
	units := detecttest.Video(t, 4, t0, 40, 0, "red")
	// Picture 13 arrives damaged: the worker reports it once, drops
	// the pictures that depend on it, and carries on from the next
	// keyframe (picture 20).
	bad := units[13]
	bad.Data = corrupt(bad.Data)
	r.send(units[:13]...)
	r.send(bad)
	r.send(units[14:]...)
	msgs, code := r.end()
	if code != 0 {
		t.Fatalf("exit status %d; the worker said: %s", code, r.stderr.String())
	}
	results, camErrors := split(t, msgs)
	if len(camErrors) != 1 || camErrors[0].Cam != 4 || camErrors[0].Error == "" {
		t.Fatalf("camera errors: %+v, want one for camera 4", camErrors)
	}
	t.Logf("the worker reported: %s", camErrors[0].Error)
	before, after := 0, 0
	for _, res := range results {
		off := res.at().Sub(t0)
		switch {
		case off < 1300*time.Millisecond:
			before++
		case off < 2*time.Second:
			t.Fatalf("a result for %v, between the damaged picture and the next keyframe", off)
		default:
			after++
		}
	}
	if before != 7 {
		t.Errorf("%d results before the damaged picture, want 7", before)
	}
	if after != 10 {
		t.Errorf("%d results after the next keyframe, want 10", after)
	}

	// The order on the wire: the error comes before the results that
	// follow the keyframe.
	seenErr := false
	for _, m := range msgs {
		if m.typ == proto.MsgCamError {
			seenErr = true
			continue
		}
		res, _, _ := proto.DecodeResult(m.p)
		if !seenErr && time.UnixMicro(res.At).Sub(t0) >= 2*time.Second {
			t.Fatal("results after the keyframe came before the error")
		}
	}
}

// corrupt returns a unit the decoder must refuse: nothing of it is
// video.
func corrupt(data []byte) []byte {
	out := make([]byte, len(data))
	for i := range out {
		out[i] = byte(0x55 + i*7)
	}
	return out
}

func TestUnknownCodecAndCamera(t *testing.T) {
	r := ready(t)
	r.open(5, "vp9", false)
	m := r.next()
	var ce proto.CamError
	if m.typ != proto.MsgCamError || json.Unmarshal(m.p, &ce) != nil || ce.Cam != 5 || !strings.Contains(ce.Error, "vp9") {
		t.Fatalf("opening a vp9 camera: type %d %s", m.typ, m.p)
	}
	// Units of a camera that is not open, and of one that was closed,
	// are ignored.
	units := detecttest.Video(t, 6, t0, 4, 0, "red")
	r.send(units...)
	r.open(6, "mpeg4", false)
	if err := r.w.JSON(proto.MsgClose, proto.Close{Cam: 6}); err != nil {
		t.Fatal(err)
	}
	r.send(units...)
	// A message of a type the worker does not know is passed over.
	if err := r.w.JSON(proto.MsgType(40), map[string]int{"x": 1}); err != nil {
		t.Fatal(err)
	}
	rest, code := r.end()
	if code != 0 || len(rest) != 0 {
		t.Fatalf("exit status %d and %d messages, want 0 and none", code, len(rest))
	}
}

func TestReopenStartsOver(t *testing.T) {
	r := ready(t)
	units := detecttest.Video(t, 7, t0, 6, 0, "red")
	r.open(7, "mpeg4", false)
	r.send(units...)
	// Opened again (as after the recorder reconnects to the camera):
	// the first picture is examined by the detector again.
	r.open(7, "mpeg4", false)
	r.send(units...)
	msgs, code := r.end()
	if code != 0 {
		t.Fatalf("exit status %d", code)
	}
	results, _ := split(t, msgs)
	inferred := 0
	for _, res := range results {
		if res.Inferred {
			inferred++
		}
	}
	// The first run's waiting picture may have been dropped by the
	// reopening; the second run's first picture never is.
	if inferred < 1 || inferred > 2 {
		t.Fatalf("the detector ran on %d pictures, want 1 or 2", inferred)
	}
}

func TestFatalPaths(t *testing.T) {
	good := testConfig(t)
	dir := t.TempDir()
	notALibrary := filepath.Join(dir, "libonnxruntime.so")
	if err := os.WriteFile(notALibrary, []byte("this is not a shared library"), 0o640); err != nil {
		t.Fatal(err)
	}
	notAModel := filepath.Join(dir, "model.onnx")
	if err := os.WriteFile(notAModel, []byte("this is not a model"), 0o640); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name     string
		change   func(c *proto.Config)
		sentence string
	}{
		{"missing library", func(c *proto.Config) { c.RuntimeLib = filepath.Join(dir, "nowhere.so") },
			"The detection runtime is missing ("},
		{"missing model", func(c *proto.Config) { c.Model = filepath.Join(dir, "nowhere.onnx") },
			"The detection model is missing ("},
		{"wrong version", func(c *proto.Config) { c.Version = proto.Version + 1 },
			"The recorder and its detection worker do not speak the same version (recorder 2, worker 1)."},
		{"not a library", func(c *proto.Config) { c.RuntimeLib = notALibrary },
			"The detection runtime could not be loaded: "},
		{"not a model", func(c *proto.Config) { c.Model = notAModel },
			"The detection model could not be opened: "},
		{"no labels", func(c *proto.Config) { c.Labels = nil },
			"The detection model has no list of what it finds."},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg := good
			c.change(&cfg)
			r := startWorker(t)
			if err := r.w.JSON(proto.MsgConfig, cfg); err != nil {
				t.Fatal(err)
			}
			m := r.next()
			var f proto.Fatal
			if m.typ != proto.MsgFatal || json.Unmarshal(m.p, &f) != nil {
				t.Fatalf("got type %d %s, want a fatal message", m.typ, m.p)
			}
			if !strings.HasPrefix(f.Error, c.sentence) {
				t.Fatalf("the sentence is %q, want it to start %q", f.Error, c.sentence)
			}
			if !strings.HasSuffix(f.Error, ".") || strings.Contains(f.Error, "\n") {
				t.Fatalf("%q is not one plain sentence", f.Error)
			}
			rest, code := r.end()
			if code != 2 {
				t.Fatalf("exit status %d after a fatal error, want 2", code)
			}
			if len(rest) != 0 {
				t.Fatalf("%d messages after the fatal one", len(rest))
			}
			if !strings.Contains(r.stderr.String(), f.Error) {
				t.Fatalf("the sentence is not on standard error: %q", r.stderr.String())
			}
		})
	}

	// Something other than a configuration first.
	r := startWorker(t)
	if err := r.w.JSON(proto.MsgOpen, proto.Open{Cam: 1, Codec: "h264"}); err != nil {
		t.Fatal(err)
	}
	if m := r.next(); m.typ != proto.MsgFatal {
		t.Fatalf("got type %d, want a fatal message", m.typ)
	}
	if _, code := r.end(); code != 2 {
		t.Fatalf("exit status %d, want 2", code)
	}

	// After every failure the runtime is free again: a good
	// configuration still starts.
	ready(t).end()
}

func TestInputCutShort(t *testing.T) {
	r := ready(t)
	// A message that says it is 100 bytes long and then ends.
	if _, err := r.in.Write([]byte{0, 0, 0, 100, byte(proto.MsgUnit), 1, 2, 3}); err != nil {
		t.Fatal(err)
	}
	rest, code := r.end()
	if code != 2 {
		t.Fatalf("exit status %d for an input cut short, want 2", code)
	}
	if len(rest) != 1 || rest[0].typ != proto.MsgFatal {
		t.Fatalf("messages %+v, want one fatal message", rest)
	}
}

// workerGoroutines counts goroutines that are running this package's
// code, other than the test's own.
func workerGoroutines() (int, string) {
	buf := make([]byte, 1<<20)
	buf = buf[:runtime.Stack(buf, true)]
	n := 0
	var found []string
	for _, g := range strings.Split(string(buf), "\n\n") {
		if strings.Contains(g, "detect/worker.(*engine)") ||
			strings.Contains(g, "detect/worker.(*camera)") ||
			strings.Contains(g, "detect/worker.Main") {
			n++
			found = append(found, g)
		}
	}
	return n, strings.Join(found, "\n\n")
}

func TestEndOfInputLeavesNothingRunning(t *testing.T) {
	r := ready(t)
	r.open(1, "mpeg4", false)
	r.open(2, "mpeg4", false)
	r.send(detecttest.Video(t, 1, t0, 5, 10, "red")...)
	r.send(detecttest.Video(t, 2, t0, 5, 10, "blue")...)
	msgs, code := r.end()
	if code != 0 {
		t.Fatalf("exit status %d; the worker said: %s", code, r.stderr.String())
	}
	results, _ := split(t, msgs)
	perCam := map[uint16]int{}
	lastAt := map[uint16]time.Time{}
	lastInferred := map[uint16]bool{}
	for _, res := range results {
		perCam[res.Cam] += 1 + res.Skipped
		lastAt[res.Cam] = res.at()
		lastInferred[res.Cam] = res.Inferred
	}
	// 15 pictures a camera, 8 of them examined. What was waiting when
	// the input ended was finished before the worker left: the last
	// examined picture of each camera (at 1.4 s, the block moving) has
	// its result, from the detector.
	for cam := uint16(1); cam <= 2; cam++ {
		if perCam[cam] != 8 {
			t.Fatalf("camera %d: %d results and skipped pictures, want 8", cam, perCam[cam])
		}
		if lastAt[cam].Sub(t0) != 1400*time.Millisecond || !lastInferred[cam] {
			t.Fatalf("camera %d: the last result is of %v (detector ran: %v)",
				cam, lastAt[cam].Sub(t0), lastInferred[cam])
		}
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		n, stacks := workerGoroutines()
		if n == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d goroutines of the worker are still running:\n%s", n, stacks)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// frameOf turns a Go picture into a libav frame, as a decoder would
// hand it over.
func frameOf(t testing.TB, img *image.RGBA) *astiav.Frame {
	t.Helper()
	f := astiav.AllocFrame()
	f.SetWidth(img.Bounds().Dx())
	f.SetHeight(img.Bounds().Dy())
	f.SetPixelFormat(astiav.PixelFormatRgba)
	if err := f.AllocBuffer(1); err != nil {
		t.Fatal(err)
	}
	if err := f.Data().FromImage(img); err != nil {
		t.Fatal(err)
	}
	return f
}

// scene is a grey picture with a block of the given colour at x.
func scene(x int, c color.RGBA) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, 160, 120))
	for i := 0; i < len(img.Pix); i += 4 {
		img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = 128, 128, 128, 255
	}
	if c.A != 0 {
		for y := 30; y < 90; y++ {
			for xx := x; xx < x+60; xx++ {
				img.SetRGBA(xx, y, c)
			}
		}
	}
	return img
}

// testEngine is an engine on the test model writing into a buffer,
// for tests that hand it pictures directly.
func testEngine(t *testing.T) (*engine, *bytes.Buffer) {
	t.Helper()
	det, err := openDetector(testConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	out := &bytes.Buffer{}
	e := newEngine(proto.NewWriter(out), io.Discard, det)
	t.Cleanup(e.shutdown)
	return e, out
}

func resultsIn(t *testing.T, out *bytes.Buffer) []result {
	t.Helper()
	var msgs []message
	rd := proto.NewReader(out)
	for {
		typ, p, err := rd.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		msgs = append(msgs, message{typ, append([]byte(nil), p...)})
	}
	results, _ := split(t, msgs)
	return results
}

// waitIdle waits until the detector has nothing waiting or running.
func waitIdle(t *testing.T, e *engine) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		e.mu.Lock()
		busy := false
		for _, q := range e.order {
			busy = busy || len(q.items) > 0
		}
		e.mu.Unlock()
		if !busy {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the detector did not finish in 30 s")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestRecheckWhileSomethingIsThere(t *testing.T) {
	e, out := testEngine(t)
	red := color.RGBA{R: 255, A: 255}

	feed := func(cam uint16, img *image.RGBA, seconds int) {
		e.open(proto.Open{Cam: cam, Codec: "h264"})
		c := e.cams[cam]
		f := frameOf(t, img)
		defer f.Free()
		for i := 0; i <= seconds*5; i++ {
			if err := e.picture(c, f, t0.Add(time.Duration(i)*200*time.Millisecond)); err != nil {
				t.Fatal(err)
			}
			// One at a time, so that what the detector found is
			// known when the next picture comes.
			waitIdle(t, e)
		}
	}
	// Camera 1: a red block that never moves, for 25 s. Camera 2: an
	// empty scene.
	feed(1, scene(40, red), 25)
	feed(2, scene(0, color.RGBA{}), 25)
	e.drain()

	var ranAt [3][]time.Duration
	count := map[uint16]int{}
	for _, res := range resultsIn(t, out) {
		count[res.Cam]++
		if res.Motion {
			t.Fatalf("motion in a scene where nothing moves: %+v", res.Result)
		}
		if res.Inferred {
			ranAt[res.Cam] = append(ranAt[res.Cam], res.at().Sub(t0))
		}
	}
	if count[1] != 126 || count[2] != 126 {
		t.Fatalf("results per camera %v, want 126 each", count)
	}
	// Something there: the first picture, then every 10 s.
	want := []time.Duration{0, 10 * time.Second, 20 * time.Second}
	if len(ranAt[1]) != 3 || ranAt[1][0] != want[0] || ranAt[1][1] != want[1] || ranAt[1][2] != want[2] {
		t.Fatalf("with something in view the detector ran at %v, want %v", ranAt[1], want)
	}
	// Nothing there: the first picture only.
	if len(ranAt[2]) != 1 || ranAt[2][0] != 0 {
		t.Fatalf("with nothing in view the detector ran at %v, want only at 0", ranAt[2])
	}
}

func TestWaitingPlaceAndTurns(t *testing.T) {
	// An engine whose detector is not running, so that what waits can
	// be looked at.
	out := &bytes.Buffer{}
	e := &engine{
		w:    proto.NewWriter(out),
		errw: io.Discard,
		det:  &detector{inW: 320, inH: 320},
		cams: map[uint16]*camera{},
	}
	e.cond = sync.NewCond(&e.mu)
	defer func() {
		for _, c := range e.cams {
			c.free()
		}
	}()
	red := color.RGBA{R: 255, A: 255}
	for cam := uint16(1); cam <= 3; cam++ {
		e.open(proto.Open{Cam: cam, Codec: "h264"})
	}
	show := func(cam uint16, x int, c color.RGBA, ms int) {
		f := frameOf(t, scene(x, c))
		defer f.Free()
		if err := e.picture(e.cams[cam], f, t0.Add(time.Duration(ms)*time.Millisecond)); err != nil {
			t.Fatal(err)
		}
	}

	// Camera 1: the first picture waits. Two pictures with motion
	// follow before the detector gets to it, each replacing the one
	// before. Then the block is gone again (no motion): that result
	// waits its turn behind the waiting picture, until a third picture
	// with motion replaces that one too and nothing is in its way.
	none := color.RGBA{}
	show(1, 0, none, 0)
	show(1, 0, red, 200)
	show(1, 20, red, 400)
	show(1, 0, none, 600)
	q1 := e.cams[1].q
	if len(q1.items) != 2 || q1.skipped != 2 || out.Len() != 0 ||
		q1.items[0].state != itemWaiting || q1.items[0].at.Sub(t0) != 400*time.Millisecond ||
		q1.items[1].state != itemReady || q1.items[1].res.Motion {
		t.Fatalf("camera 1 holds %d items with %d skipped and %d bytes were written; want 2, 2 and 0",
			len(q1.items), q1.skipped, out.Len())
	}
	show(1, 60, red, 800)
	// Before 200 ms have passed nothing is examined.
	show(1, 90, red, 900)
	if len(q1.items) != 1 || q1.skipped != 0 || out.Len() == 0 ||
		q1.items[0].state != itemWaiting || q1.items[0].at.Sub(t0) != 800*time.Millisecond {
		t.Fatalf("camera 1 holds %d items with %d skipped and %d bytes were written; want 1, 0 and some",
			len(q1.items), q1.skipped, out.Len())
	}
	// Cameras 2 and 3: a first picture each.
	show(2, 0, none, 0)
	show(3, 0, none, 0)

	// The cameras are taken in turn: 1, 2, 3.
	e.mu.Lock()
	var turns []*camQueue
	for {
		q, it := e.take()
		if it == nil {
			break
		}
		turns = append(turns, q)
		it.state = itemReady
		it.res.Inferred = true
		e.flush(q)
	}
	e.mu.Unlock()
	if len(turns) != 3 || turns[0] != e.cams[1].q || turns[1] != e.cams[2].q || turns[2] != e.cams[3].q {
		t.Fatalf("the cameras were not taken in turn: %d turns", len(turns))
	}

	// More for cameras 1 and 3: the turn after 3 is 1's.
	show(3, 0, red, 200)
	show(1, 0, red, 1000)
	e.mu.Lock()
	q, it := e.take()
	e.mu.Unlock()
	if q != e.cams[1].q || it == nil {
		t.Fatal("after camera 3 the turn is camera 1's")
	}
	e.mu.Lock()
	it.state = itemReady
	e.flush(q)
	q, it = e.take()
	if q != e.cams[3].q || it == nil {
		t.Fatal("then camera 3's")
	}
	it.state = itemReady
	e.flush(q)
	e.mu.Unlock()

	// On the wire, camera 1's results are in the order of their
	// pictures and the skipped count is on the first one written.
	var ats []time.Duration
	skipped := -1
	for _, res := range resultsIn(t, out) {
		if res.Cam != 1 {
			continue
		}
		if skipped < 0 {
			skipped = res.Skipped
		} else if res.Skipped != 0 {
			t.Fatalf("skipped pictures were reported twice: %+v", res.Result)
		}
		ats = append(ats, res.at().Sub(t0))
	}
	if skipped != 3 {
		t.Fatalf("%d skipped pictures reported, want 3", skipped)
	}
	wantAts := []time.Duration{600 * time.Millisecond, 800 * time.Millisecond, time.Second}
	if len(ats) != 3 || ats[0] != wantAts[0] || ats[1] != wantAts[1] || ats[2] != wantAts[2] {
		t.Fatalf("camera 1's results are of %v, want %v", ats, wantAts)
	}
}

// TestRealDetector runs the real default detector on a real street
// picture, through the same code a decoded picture takes. It needs the
// shared test cache (see modellibtest) and is skipped without it.
func TestRealDetector(t *testing.T) {
	dirs := modellibtest.Need(t, modellib.IDOnnxRuntime, modellib.IDDetector)
	picture := modellibtest.File(t, "city-streets.jpg",
		"https://huggingface.co/datasets/Xenova/transformers.js-docs/resolve/542437c29cc5273cfd29e25c77696f2b349badd7/city-streets.jpg",
		"23138717208f27df044467fe56d660887e25072490f1ba0c80871860de836cc0", 139197)

	var entry modellib.Entry
	for _, e := range modellib.Builtin() {
		if e.ID == modellib.IDDetector {
			entry = e
		}
	}
	if len(entry.Labels) == 0 {
		t.Fatal("the catalog's detector has no labels")
	}
	det, err := openDetector(proto.Config{
		Version:    proto.Version,
		RuntimeLib: modellib.RuntimeLib(dirs[0]),
		Model:      modellib.DetectorModel(dirs[1]),
		Labels:     entry.Labels,
		InputSize:  entry.InputSize,
		Threads:    2,
	})
	if err != nil {
		t.Fatal(err)
	}
	out := &bytes.Buffer{}
	e := newEngine(proto.NewWriter(out), io.Discard, det)
	defer e.shutdown()
	if det.layout.name != layoutRows6 {
		t.Fatalf("the detector's layout is %q, want rows6", det.layout.name)
	}

	raw, err := os.ReadFile(picture)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := jpeg.Decode(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	b := decoded.Bounds()
	img := image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	for y := 0; y < b.Dy(); y++ {
		for x := 0; x < b.Dx(); x++ {
			img.Set(x, y, decoded.At(b.Min.X+x, b.Min.Y+y))
		}
	}
	f := frameOf(t, img)
	defer f.Free()

	e.open(proto.Open{Cam: 1, Codec: "h264"})
	if err := e.picture(e.cams[1], f, t0); err != nil {
		t.Fatal(err)
	}
	e.drain()
	results := resultsIn(t, out)
	if len(results) != 1 || !results[0].Inferred {
		t.Fatalf("results: %+v", results)
	}
	res := results[0]
	if res.Width != b.Dx() || res.Height != b.Dy() {
		t.Fatalf("the picture is %dx%d, the result says %dx%d", b.Dx(), b.Dy(), res.Width, res.Height)
	}
	best := map[string]float32{}
	for _, d := range res.Detections {
		if d.Score > best[d.Label] {
			best[d.Label] = d.Score
		}
		if d.Box[0] < 0 || d.Box[1] < 0 || d.Box[0]+d.Box[2] > 1.0001 || d.Box[1]+d.Box[3] > 1.0001 {
			t.Errorf("a box outside the picture: %+v", d)
		}
	}
	t.Logf("%d detections in %.0f ms: %v", len(res.Detections), res.InferMS, best)
	if best["person"] < 0.5 || best["car"] < 0.5 {
		t.Fatalf("want a person and a car at 0.5 or more, got %v", best)
	}
	if len(res.picture) == 0 {
		t.Fatal("no picture attached to a result with a good detection")
	}
}
