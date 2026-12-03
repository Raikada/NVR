package listen

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"

	"github.com/bluenviron/mediamtx/internal/conf"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/detect"
	"github.com/bluenviron/mediamtx/internal/externalcmd"
	"github.com/bluenviron/mediamtx/internal/listen/proto"
	"github.com/bluenviron/mediamtx/internal/listen/worker"
	"github.com/bluenviron/mediamtx/internal/logger"
	"github.com/bluenviron/mediamtx/internal/stream"
	"github.com/bluenviron/mediamtx/internal/unit"
	"github.com/bluenviron/mediamtx/internal/voice"
)

// envAs makes the test binary run as a worker, so tests have a real
// worker process without building the recorder: "worker" is the speech
// worker itself, "stall" one that says it is ready and then never
// reads another byte.
const envAs = "RAIKADA_LISTEN_TEST_AS"

func TestMain(m *testing.M) {
	switch os.Getenv(envAs) {
	case "worker":
		os.Exit(worker.Main(os.Stdin, os.Stdout, os.Stderr))
	case "stall":
		// Take the configuration, answer, and hang.
		if _, _, err := proto.NewReader(os.Stdin).Next(); err != nil {
			os.Exit(3)
		}
		_ = proto.NewWriter(os.Stdout).JSON(proto.MsgReady, proto.Ready{Version: proto.Version})
		fmt.Fprintln(os.Stderr, "the stalling worker is stalling")
		select {}
	}
	os.Exit(m.Run())
}

// spawnAs starts the test binary in one of its worker modes. waited
// counts the workers that have ended and been collected.
func spawnAs(mode string, waited *sync.WaitGroup) func() (*detect.Process, error) {
	return func() (*detect.Process, error) {
		p, err := detect.Command(os.Args[0], nil, []string{envAs + "=" + mode})
		if err != nil {
			return nil, err
		}
		if waited != nil {
			waited.Add(1)
			wait := p.Wait
			p.Wait = func() error {
				defer waited.Done()
				return wait()
			}
		}
		return p, nil
	}
}

var pcmu = voice.AudioFormat{Codec: voice.CodecPCMU, SampleRate: 8000, Channels: 1}

func someFiles() (Files, error) {
	return Files{RuntimeLib: "/m/rt.so", Encoder: "/m/enc", Decoder: "/m/dec", Tokens: "/m/tok", VAD: "/m/vad"}, nil
}

// logLines collects what a Local logs.
type logLines struct {
	mu    sync.Mutex
	lines []string
}

func (l *logLines) log(_ logger.Level, format string, args ...any) {
	l.mu.Lock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
	l.mu.Unlock()
}

func (l *logLines) has(part string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, line := range l.lines {
		if strings.Contains(line, part) {
			return true
		}
	}
	return false
}

type received struct {
	t proto.MsgType
	p []byte
}

// fakeWorker is a worker that speaks the real protocol over pipes and
// does what the test tells it.
type fakeWorker struct {
	t    *testing.T
	inR  *io.PipeReader
	inW  *io.PipeWriter
	outR *io.PipeReader
	outW *io.PipeWriter
	w    *proto.Writer
	got  chan received

	mu     sync.Mutex
	kills  int
	waits  int
	dead   chan struct{}
	stderr string
}

func newFakeWorker(t *testing.T) *fakeWorker {
	t.Helper()
	f := &fakeWorker{t: t, got: make(chan received, 1024), dead: make(chan struct{})}
	f.inR, f.inW = io.Pipe()
	f.outR, f.outW = io.Pipe()
	f.w = proto.NewWriter(f.outW)
	go func() {
		defer close(f.got)
		rd := proto.NewReader(bufio.NewReader(f.inR))
		for {
			typ, p, err := rd.Next()
			if err != nil {
				return
			}
			f.got <- received{typ, append([]byte(nil), p...)}
		}
	}()
	t.Cleanup(f.die)
	return f
}

// die ends the worker as a process ends: its pipes close.
func (f *fakeWorker) die() {
	f.mu.Lock()
	defer f.mu.Unlock()
	select {
	case <-f.dead:
		return
	default:
	}
	close(f.dead)
	f.inR.Close()
	f.outW.Close()
}

func (f *fakeWorker) spawn() (*detect.Process, error) {
	return &detect.Process{
		In:  f.inW,
		Out: f.outR,
		Wait: func() error {
			<-f.dead
			f.mu.Lock()
			f.waits++
			f.mu.Unlock()
			return errors.New("signal: killed")
		},
		Kill: func() {
			f.mu.Lock()
			f.kills++
			f.mu.Unlock()
			f.die()
		},
		Stderr: func() string { return f.stderr },
	}, nil
}

func (f *fakeWorker) counts() (kills, waits int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.kills, f.waits
}

// next returns the next message the recorder sent.
func (f *fakeWorker) next(want proto.MsgType) []byte {
	f.t.Helper()
	select {
	case m, ok := <-f.got:
		if !ok {
			f.t.Fatalf("the recorder's side closed, want a message of type %d", want)
		}
		if m.t != want {
			f.t.Fatalf("the recorder sent type %d (%s), want type %d", m.t, m.p, want)
		}
		return m.p
	case <-time.After(5 * time.Second):
		f.t.Fatalf("the recorder sent no message of type %d within 5 s", want)
	}
	return nil
}

func (f *fakeWorker) config() proto.Config {
	f.t.Helper()
	var c proto.Config
	if err := json.Unmarshal(f.next(proto.MsgConfig), &c); err != nil {
		f.t.Fatal(err)
	}
	return c
}

func (f *fakeWorker) mute() proto.Mute {
	f.t.Helper()
	var m proto.Mute
	if err := json.Unmarshal(f.next(proto.MsgMute), &m); err != nil {
		f.t.Fatal(err)
	}
	return m
}

func (f *fakeWorker) audio() proto.Audio {
	f.t.Helper()
	a, err := proto.DecodeAudio(f.next(proto.MsgAudio))
	if err != nil {
		f.t.Fatal(err)
	}
	return a
}

func (f *fakeWorker) say(t proto.MsgType, v any) {
	f.t.Helper()
	if err := f.w.JSON(t, v); err != nil {
		f.t.Fatalf("the fake worker could not write: %v", err)
	}
}

// heardNext returns the next thing a hearing tells.
func heardNext(t *testing.T, h voice.Hearing) voice.Heard {
	t.Helper()
	select {
	case v, ok := <-h.Heard():
		if !ok {
			t.Fatal("the hearing is over, want something heard")
		}
		return v
	case <-time.After(20 * time.Second):
		t.Fatal("nothing heard within 20 s")
	}
	return voice.Heard{}
}

// heardClosed checks that a hearing is over without another word.
func heardClosed(t *testing.T, h voice.Hearing) {
	t.Helper()
	select {
	case v, ok := <-h.Heard():
		if ok {
			t.Fatalf("heard %+v, want the hearing to be over", v)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the hearing is not over after 5 s")
	}
}

// listenGoroutines returns the stacks of goroutines running this
// package's code, other than the tests' own.
func listenGoroutines() []string {
	buf := make([]byte, 4<<20)
	buf = buf[:runtime.Stack(buf, true)]
	var out []string
	for _, g := range strings.Split(string(buf), "\n\n") {
		if !strings.Contains(g, "internal/listen.") && !strings.Contains(g, "internal/listen/proto.") {
			continue
		}
		if strings.Contains(g, "_test.go") || strings.Contains(g, "testing.") {
			continue
		}
		out = append(out, g)
	}
	return out
}

// noGoroutinesLeft waits for this package's goroutines to end.
func noGoroutinesLeft(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		left := listenGoroutines()
		if len(left) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d goroutines of the hearing are left:\n%s", len(left), strings.Join(left, "\n\n"))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// ---- a camera's stream ----

type nopLog struct{}

func (nopLog) Log(logger.Level, string, ...any) {}

type testStream struct {
	strm *stream.Stream
	sub  *stream.SubStream
	desc *description.Session
}

func newTestStream(t testing.TB, medias ...*description.Media) *testStream {
	t.Helper()
	desc := &description.Session{Medias: medias}
	strm := &stream.Stream{
		Desc:              desc,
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
	return &testStream{strm: strm, sub: sub, desc: desc}
}

func (ts *testStream) write(medi *description.Media, at time.Time, p unit.Payload) {
	ts.sub.WriteUnit(medi, medi.Formats[0], &unit.Unit{NTP: at, Payload: p})
}

func audioMedia(formats ...format.Format) *description.Media {
	return &description.Media{Type: description.MediaTypeAudio, Formats: formats}
}

func backChannel(formats ...format.Format) *description.Media {
	return &description.Media{Type: description.MediaTypeAudio, IsBackChannel: true, Formats: formats}
}

func videoMedia() *description.Media {
	return &description.Media{Type: description.MediaTypeVideo, Formats: []format.Format{
		&format.H264{PayloadTyp: 96, PacketizationMode: 1},
	}}
}

type fakePaths struct {
	mu      sync.Mutex
	streams map[string]*testStream
	asked   []defs.PathAddReaderReq
	readers map[string][]defs.Reader // by path name, those not removed
	removed int
}

func newFakePaths() *fakePaths {
	return &fakePaths{streams: map[string]*testStream{}, readers: map[string][]defs.Reader{}}
}

func (p *fakePaths) AddReader(req defs.PathAddReaderReq) (*defs.PathAddReaderRes, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	name := req.AccessRequest.Name
	p.asked = append(p.asked, req)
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
