package detect

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"

	"github.com/bluenviron/mediamtx/internal/conf"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/detect/proto"
	"github.com/bluenviron/mediamtx/internal/events"
	"github.com/bluenviron/mediamtx/internal/externalcmd"
	"github.com/bluenviron/mediamtx/internal/logger"
	"github.com/bluenviron/mediamtx/internal/modellib"
	"github.com/bluenviron/mediamtx/internal/store"
	"github.com/bluenviron/mediamtx/internal/stream"
	"github.com/bluenviron/mediamtx/internal/unit"
)

// ---- models ----

type fakeModels struct {
	mu       sync.Mutex
	dirs     map[string]string
	fail     error // returned by Ensure while set
	ensured  []string
	actors   []modellib.Actor
	progress map[string][2]int64 // done, total while "installing"
	labels   []string
	input    int
	sizes    map[string]int64
	// installed is what Path answers with: models that are there
	// without having been ensured.
	installed map[string]string
}

func newFakeModels() *fakeModels {
	return &fakeModels{
		dirs: map[string]string{
			modellib.IDOnnxRuntime: "/models/onnxruntime/1",
			modellib.IDDetector:    "/models/yolo26n/1",
		},
		labels:    []string{"person", "car"},
		input:     640,
		progress:  map[string][2]int64{},
		installed: map[string]string{},
		sizes:     map[string]int64{modellib.IDOnnxRuntime: 24_000_000, modellib.IDDetector: 10_000_000},
	}
}

func (m *fakeModels) Ensure(_ context.Context, id string, by modellib.Actor) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensured = append(m.ensured, id)
	m.actors = append(m.actors, by)
	if m.fail != nil {
		return "", m.fail
	}
	return m.dirs[id], nil
}

func (m *fakeModels) Progress(id string) (int64, int64, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.progress[id]
	return p[0], p[1], ok
}

func (m *fakeModels) Entry(id string) (modellib.Entry, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.dirs[id]; !ok {
		return modellib.Entry{}, false
	}
	e := modellib.Entry{ID: id, Files: map[string]modellib.File{modellib.PlatformAny: {Size: m.sizes[id]}}}
	if id == modellib.IDDetector {
		e.Labels, e.InputSize = m.labels, m.input
	}
	return e, true
}

func (m *fakeModels) Path(id string) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	dir, ok := m.installed[id]
	return dir, ok
}

// install makes the face models "installed"; remove takes them away.
func (m *fakeModels) installFace() {
	m.mu.Lock()
	m.installed[modellib.IDFace] = "/models/face/1"
	m.mu.Unlock()
}

func (m *fakeModels) removeFace() {
	m.mu.Lock()
	delete(m.installed, modellib.IDFace)
	m.mu.Unlock()
}

func (m *fakeModels) setFail(err error) {
	m.mu.Lock()
	m.fail = err
	m.mu.Unlock()
}

func (m *fakeModels) calls() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.ensured...)
}

// ---- cameras ----

type fakeCameras struct {
	st  *store.Store
	mu  sync.Mutex
	sub map[string]string
}

func (c *fakeCameras) List(ctx context.Context, f store.ListCamerasFilter) ([]*store.Camera, error) {
	return c.st.Cameras.List(ctx, f)
}

func (c *fakeCameras) SubStreamURL(_ context.Context, id string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sub[id], nil
}

// ---- paths ----

// testStream is a real stream a test writes units into.
type testStream struct {
	strm  *stream.Stream
	sub   *stream.SubStream
	medi  *description.Media
	forma format.Format
}

func newTestStream(t testing.TB, forma format.Format) *testStream {
	t.Helper()
	medi := &description.Media{Type: description.MediaTypeVideo, Formats: []format.Format{forma}}
	strm := &stream.Stream{
		Desc:              &description.Session{Medias: []*description.Media{medi}},
		WriteQueueSize:    512,
		RTPMaxPayloadSize: 1450,
		Parent:            nopLog{},
	}
	if err := strm.Initialize(); err != nil {
		t.Fatalf("stream: %v", err)
	}
	sub := &stream.SubStream{Stream: strm}
	if err := sub.Initialize(); err != nil {
		t.Fatalf("sub stream: %v", err)
	}
	t.Cleanup(strm.Close)
	return &testStream{strm: strm, sub: sub, medi: medi, forma: forma}
}

func (ts *testStream) write(at time.Time, p unit.Payload) {
	ts.sub.WriteUnit(ts.medi, ts.forma, &unit.Unit{NTP: at, Payload: p})
}

type nopLog struct{}

func (nopLog) Log(logger.Level, string, ...any) {}

type fakePaths struct {
	mu      sync.Mutex
	streams map[string]*testStream
	asked   []string
	readers map[string][]defs.Reader // by path name, those not removed
	removed int
}

func newFakePaths() *fakePaths {
	return &fakePaths{streams: map[string]*testStream{}, readers: map[string][]defs.Reader{}}
}

func (p *fakePaths) set(name string, ts *testStream) {
	p.mu.Lock()
	if ts == nil {
		delete(p.streams, name)
	} else {
		p.streams[name] = ts
	}
	p.mu.Unlock()
}

func (p *fakePaths) AddReader(req defs.PathAddReaderReq) (*defs.PathAddReaderRes, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	name := req.AccessRequest.Name
	p.asked = append(p.asked, name)
	if !req.AccessRequest.SkipAuth {
		return nil, errors.New("detection must read without authenticating")
	}
	ts := p.streams[name]
	if ts == nil {
		return nil, &defs.PathNoStreamAvailableError{PathName: name}
	}
	p.readers[name] = append(p.readers[name], req.Author)
	return &defs.PathAddReaderRes{Path: &fakePath{p: p, name: name}, Stream: ts.strm}, nil
}

// open says how many readers a path has now.
func (p *fakePaths) open(name string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.readers[name])
}

func (p *fakePaths) total() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, r := range p.readers {
		n += len(r)
	}
	return n
}

func (p *fakePaths) askedFor(name string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, a := range p.asked {
		if a == name {
			n++
		}
	}
	return n
}

// lose closes a path's readers, as a path does when its stream ends.
func (p *fakePaths) lose(name string) {
	p.mu.Lock()
	readers := p.readers[name]
	delete(p.readers, name)
	p.mu.Unlock()
	for _, r := range readers {
		r.Close()
	}
}

type fakePath struct {
	p    *fakePaths
	name string
}

func (f *fakePath) Name() string                            { return f.name }
func (f *fakePath) SafeConf() *conf.Path                    { return &conf.Path{} }
func (f *fakePath) ExternalCmdEnv() externalcmd.Environment { return nil }
func (f *fakePath) RemovePublisher(defs.PathRemovePublisherReq) {
}

func (f *fakePath) RemoveReader(req defs.PathRemoveReaderReq) {
	f.p.mu.Lock()
	defer f.p.mu.Unlock()
	f.p.removed++
	list := f.p.readers[f.name]
	for i, r := range list {
		if r == req.Author {
			f.p.readers[f.name] = append(list[:i], list[i+1:]...)
			break
		}
	}
}

// ---- the worker ----

type received struct {
	t proto.MsgType
	p []byte
}

// fakeWorker is a worker that speaks the real protocol over pipes and
// does what the test tells it.
type fakeWorker struct {
	inR  *io.PipeReader
	inW  *io.PipeWriter
	outR *io.PipeReader
	outW *io.PipeWriter
	w    *proto.Writer

	got chan received
	// answer: reply to the config with Ready by itself.
	answer bool
	// faces and faceError are what that Ready says about face
	// recognition when the config names the face models.
	faces     bool
	faceError string
	// paused: read nothing more from the input.
	paused atomic.Bool
	// ignoreClose: stay after the input closed, until killed.
	ignoreClose bool

	mu      sync.Mutex
	stderr  string
	exitErr error
	exited  chan struct{}
	once    sync.Once
	killed  atomic.Bool
}

func newFakeWorker() *fakeWorker {
	w := &fakeWorker{got: make(chan received, 8192), exited: make(chan struct{}), answer: true, faces: true}
	w.inR, w.inW = io.Pipe()
	w.outR, w.outW = io.Pipe()
	w.w = proto.NewWriter(w.outW)
	return w
}

func (w *fakeWorker) start() {
	go func() {
		rd := proto.NewReader(w.inR)
		for {
			for w.paused.Load() {
				select {
				case <-w.exited:
					return
				case <-time.After(time.Millisecond):
				}
			}
			t, p, err := rd.Next()
			if err != nil {
				if !w.ignoreClose {
					w.exit(nil)
				}
				return
			}
			select {
			case w.got <- received{t, append([]byte(nil), p...)}:
			default:
			}
			if t == proto.MsgConfig && w.answer {
				var cfg proto.Config
				_ = json.Unmarshal(p, &cfg)
				ready := proto.Ready{Version: proto.Version, Input: [2]int{640, 640}, Layout: "rows6"}
				if cfg.FaceFinder != "" {
					ready.Faces, ready.FaceError = w.faces, w.faceError
				}
				_ = w.w.JSON(proto.MsgReady, ready)
			}
		}
	}()
}

// exit ends the worker as a process ends: its pipes close.
func (w *fakeWorker) exit(err error) {
	w.once.Do(func() {
		w.mu.Lock()
		w.exitErr = err
		w.mu.Unlock()
		w.outW.Close()
		w.inR.CloseWithError(io.ErrClosedPipe)
		close(w.exited)
	})
}

func (w *fakeWorker) process() *Process {
	return &Process{
		In:  w.inW,
		Out: w.outR,
		Wait: func() error {
			<-w.exited
			w.mu.Lock()
			defer w.mu.Unlock()
			return w.exitErr
		},
		Kill: func() {
			select {
			case <-w.exited:
			default:
				w.killed.Store(true)
				w.exit(errors.New("signal: killed"))
			}
		},
		Stderr: func() string {
			w.mu.Lock()
			defer w.mu.Unlock()
			return w.stderr
		},
	}
}

func (w *fakeWorker) gone() bool {
	select {
	case <-w.exited:
		return true
	default:
		return false
	}
}

// next returns the next message of a type, skipping others.
func (w *fakeWorker) next(t testing.TB, typ proto.MsgType) []byte {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case m := <-w.got:
			if m.t == typ {
				return m.p
			}
		case <-deadline:
			t.Fatalf("the worker got no message of type %d within 5 s", typ)
		}
	}
}

func (w *fakeWorker) nextOpen(t testing.TB) proto.Open {
	t.Helper()
	var o proto.Open
	mustJSON(t, w.next(t, proto.MsgOpen), &o)
	return o
}

func (w *fakeWorker) nextUnit(t testing.TB) proto.Unit {
	t.Helper()
	u, err := proto.DecodeUnit(w.next(t, proto.MsgUnit))
	if err != nil {
		t.Fatal(err)
	}
	return u
}

// result sends one result.
func (w *fakeWorker) result(t testing.TB, r proto.Result, picture []byte) {
	t.Helper()
	if err := w.w.Result(r, picture); err != nil {
		t.Fatalf("sending a result: %v", err)
	}
}

// spawner hands out fake workers and remembers them.
type spawner struct {
	mu      sync.Mutex
	all     []*fakeWorker
	ch      chan *fakeWorker
	prepare func(n int, w *fakeWorker) // called before a worker starts
	fail    error
}

func newSpawner() *spawner { return &spawner{ch: make(chan *fakeWorker, 64)} }

func (s *spawner) spawn() (*Process, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail != nil {
		return nil, s.fail
	}
	w := newFakeWorker()
	if s.prepare != nil {
		s.prepare(len(s.all), w)
	}
	s.all = append(s.all, w)
	w.start()
	s.ch <- w
	return w.process(), nil
}

func (s *spawner) next(t testing.TB) *fakeWorker {
	t.Helper()
	select {
	case w := <-s.ch:
		return w
	case <-time.After(5 * time.Second):
		t.Fatal("no worker was started within 5 s")
		return nil
	}
}

func (s *spawner) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.all)
}

func (s *spawner) workers() []*fakeWorker {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*fakeWorker(nil), s.all...)
}

// ---- the environment ----

type env struct {
	t       testing.TB
	st      *store.Store
	evs     *events.Service
	models  *fakeModels
	cams    *fakeCameras
	paths   *fakePaths
	spawner *spawner
	root    string
	svc     *Service
	now     atomic.Int64 // unix microseconds
	logs    *logs
}

type logs struct {
	mu    sync.Mutex
	lines []string
}

func (l *logs) Log(_ logger.Level, format string, args ...any) {
	l.mu.Lock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
	l.mu.Unlock()
}

func (l *logs) has(part string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, line := range l.lines {
		if strings.Contains(line, part) {
			return true
		}
	}
	return false
}

var t0 = time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

// fastTiming is the service's times shortened so tests need not wait.
func fastTiming() timing {
	return timing{
		ready:       400 * time.Millisecond,
		restart:     20 * time.Millisecond,
		restartMax:  80 * time.Millisecond,
		steady:      time.Hour,
		failWindow:  10 * time.Minute,
		failLimit:   5,
		failWait:    150 * time.Millisecond,
		modelRetry:  []time.Duration{40 * time.Millisecond, 80 * time.Millisecond},
		reconcile:   60 * time.Millisecond,
		reopen:      40 * time.Millisecond,
		writeStall:  300 * time.Millisecond,
		tick:        10 * time.Millisecond,
		stopGrace:   200 * time.Millisecond,
		stopWait:    3 * time.Second,
		eventInsert: 5 * time.Second,
	}
}

func newEnv(t testing.TB) *env {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "recorder.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	e := &env{
		t:       t,
		st:      st,
		evs:     events.NewService(st.Events, st.EventRetention, nil, events.NewBus()),
		models:  newFakeModels(),
		cams:    &fakeCameras{st: st, sub: map[string]string{}},
		paths:   newFakePaths(),
		spawner: newSpawner(),
		root:    filepath.Join(dir, "snapshots"),
		logs:    &logs{},
	}
	e.now.Store(t0.UnixMicro())
	e.svc = New(Deps{
		Models:    e.models,
		Cameras:   e.cams,
		Paths:     e.paths,
		Events:    e.evs,
		Shots:     st.EventSnapshots,
		MediaRoot: func() string { return e.root },
		Spawn:     e.spawner.spawn,
		Log:       e.logs,
		Now:       func() time.Time { return time.UnixMicro(e.now.Load()) },
	})
	e.svc.t = fastTiming()
	t.Cleanup(e.svc.Stop)
	return e
}

func (e *env) setNow(at time.Time) { e.now.Store(at.UnixMicro()) }

// camera adds a camera; with sub it has a low-resolution stream.
func (e *env) camera(id, name string, sub bool) {
	e.t.Helper()
	err := e.st.Cameras.Insert(context.Background(), &store.Camera{
		ID: id, Name: name, SourceType: "rtsp", SourceURL: "rtsp://192.0.2.1/" + name, Enabled: true,
	})
	if err != nil {
		e.t.Fatalf("insert camera: %v", err)
	}
	if sub {
		e.cams.mu.Lock()
		e.cams.sub[id] = "rtsp://192.0.2.1/" + name + "/sub"
		e.cams.mu.Unlock()
	}
}

// mpeg4 makes a path with an MPEG-4 video stream.
func (e *env) mpeg4(path string) *testStream {
	e.t.Helper()
	ts := newTestStream(e.t, &format.MPEG4Video{PayloadTyp: 96, ProfileLevelID: 1, Config: mpeg4Config})
	e.paths.set(path, ts)
	return ts
}

// A made-up MPEG-4 configuration (a video object layer start code and
// a few bytes), a keyframe and a picture that needs the one before.
var (
	mpeg4Config = []byte{0, 0, 1, 0xb0, 1, 0, 0, 1, 0xb5, 9, 0, 0, 1, 0, 0, 0, 1, 0x20, 0x86, 0x84}
	mpeg4Key    = []byte{0, 0, 1, 0xb6, 0x10, 1, 2, 3}
	mpeg4Delta  = []byte{0, 0, 1, 0xb6, 0x50, 4, 5, 6}
)

func mustJSON(t testing.TB, p []byte, v any) {
	t.Helper()
	if err := json.Unmarshal(p, v); err != nil {
		t.Fatalf("%v in %s", err, p)
	}
}

// eventually waits until ok is true.
func eventually(t testing.TB, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("not within 5 s: %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// picture makes a real JPEG of a size.
func picture(t testing.TB, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{uint8(x * 3), uint8(y * 5), 90, 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 80}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// detectGoroutines returns the stacks of goroutines running this
// package's code, other than the tests' own.
func detectGoroutines() []string {
	buf := make([]byte, 4<<20)
	buf = buf[:runtime.Stack(buf, true)]
	var out []string
	for _, g := range strings.Split(string(buf), "\n\n") {
		if !strings.Contains(g, "internal/detect.") {
			continue
		}
		if strings.Contains(g, "_test.go") || strings.Contains(g, "testing.") {
			continue
		}
		out = append(out, g)
	}
	return out
}
