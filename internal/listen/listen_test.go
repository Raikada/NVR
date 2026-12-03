package listen

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/bluenviron/mediamtx/internal/detect"
	"github.com/bluenviron/mediamtx/internal/listen/proto"
	"github.com/bluenviron/mediamtx/internal/voice"
)

// started opens a hearing on a fake worker and brings it to ready.
func started(t *testing.T, logs *logLines) (*fakeWorker, voice.Hearing) {
	t.Helper()
	f := newFakeWorker(t)
	o := Options{Files: someFiles, Spawn: f.spawn}
	if logs != nil {
		o.Log = logs.log
	}
	h, err := New(o).Listen(context.Background(), pcmu)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Close)
	f.config()
	f.say(proto.MsgReady, proto.Ready{Version: proto.Version})
	if v := heardNext(t, h); v.Kind != voice.HeardReady {
		t.Fatalf("heard %+v, want ready", v)
	}
	return f, h
}

func TestLocalIsAListener(t *testing.T) {
	var l voice.Listener = New(Options{})
	if l.Name() != "moonshine-base-en" {
		t.Fatalf("it is called %q", l.Name())
	}
}

// The way of one utterance: the worker is told what to load and what
// sound to expect, says it is ready, is unmuted, gets the frames with
// their times, and what it hears is passed on.
func TestHearingDeliversReadyStartAndFinal(t *testing.T) {
	f := newFakeWorker(t)
	aac := voice.AudioFormat{Codec: voice.CodecAAC, SampleRate: 16000, Channels: 1, Config: []byte{0x14, 0x08}}
	h, err := New(Options{Files: someFiles, Spawn: f.spawn}).Listen(context.Background(), aac)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	cfg := f.config()
	want := proto.Config{
		Version: proto.Version, RuntimeLib: "/m/rt.so", Encoder: "/m/enc", Decoder: "/m/dec", Tokens: "/m/tok",
		VAD: "/m/vad", Codec: "aac", SampleRate: 16000, Channels: 1, CodecData: []byte{0x14, 0x08},
	}
	if cfg.Version != want.Version || cfg.RuntimeLib != want.RuntimeLib || cfg.Encoder != want.Encoder ||
		cfg.Decoder != want.Decoder || cfg.Tokens != want.Tokens || cfg.VAD != want.VAD || cfg.Codec != want.Codec ||
		cfg.SampleRate != want.SampleRate || cfg.Channels != want.Channels || string(cfg.CodecData) != string(want.CodecData) {
		t.Fatalf("the worker was configured with %+v", cfg)
	}

	// Sound before the worker is ready, and while muted, goes nowhere.
	at := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	if err := h.Write([]byte{1}, at); err != nil {
		t.Fatal(err)
	}
	f.say(proto.MsgReady, proto.Ready{Version: proto.Version})
	if v := heardNext(t, h); v.Kind != voice.HeardReady {
		t.Fatalf("heard %+v, want ready", v)
	}
	if err := h.Write([]byte{2}, at); err != nil {
		t.Fatal(err)
	}

	h.Mute(false)
	if m := f.mute(); m.On || m.Turn != 1 {
		t.Fatalf("mute message %+v", m)
	}
	frame := []byte{3, 4, 5}
	if err := h.Write(frame, at); err != nil {
		t.Fatal(err)
	}
	frame[0] = 99 // the hearing took a copy
	if a := f.audio(); string(a.Data) != string([]byte{3, 4, 5}) || !a.At.Equal(at) {
		t.Fatalf("the worker got %v at %v", a.Data, a.At)
	}

	f.say(proto.MsgSpeechStart, proto.SpeechStart{Turn: 1})
	if v := heardNext(t, h); v.Kind != voice.HeardSpeechStart {
		t.Fatalf("heard %+v, want a speech start", v)
	}
	f.say(proto.MsgFinal, proto.Final{
		Turn: 1, Text: "I have a parcel for you",
		Started: at.UnixMicro(), Ended: at.Add(1500 * time.Millisecond).UnixMicro(),
	})
	v := heardNext(t, h)
	if v.Kind != voice.HeardFinal || v.Text != "I have a parcel for you" ||
		!v.Started.Equal(at) || !v.Ended.Equal(at.Add(1500*time.Millisecond)) {
		t.Fatalf("heard %+v", v)
	}
	// No words made out is still a final.
	f.say(proto.MsgFinal, proto.Final{Turn: 1})
	if v := heardNext(t, h); v.Kind != voice.HeardFinal || v.Text != "" {
		t.Fatalf("heard %+v", v)
	}
}

// Nothing is delivered for sound that arrived while muted: not when
// the worker says it while muted, and not when what it says is about
// sound from before the last mute or unmute.
func TestHearingDropsWhatWasHeardWhileMuted(t *testing.T) {
	f, h := started(t, nil)

	// A hearing starts muted.
	f.say(proto.MsgSpeechStart, proto.SpeechStart{Turn: 0})
	f.say(proto.MsgFinal, proto.Final{Turn: 0, Text: "said while muted from the start"})

	h.Mute(false) // turn 1
	f.mute()
	f.say(proto.MsgFinal, proto.Final{Turn: 0, Text: "from before the unmute"})
	f.say(proto.MsgFinal, proto.Final{Turn: 1, Text: "one"})
	if v := heardNext(t, h); v.Text != "one" {
		t.Fatalf("heard %+v, want only what was said while listening", v)
	}

	h.Mute(true) // turn 2
	if m := f.mute(); !m.On || m.Turn != 2 {
		t.Fatalf("mute message %+v", m)
	}
	f.say(proto.MsgSpeechStart, proto.SpeechStart{Turn: 1})
	f.say(proto.MsgFinal, proto.Final{Turn: 1, Text: "finished too late"})
	f.say(proto.MsgFinal, proto.Final{Turn: 2, Text: "the loudspeaker"})

	h.Mute(false) // turn 3
	if m := f.mute(); m.On || m.Turn != 3 {
		t.Fatalf("mute message %+v", m)
	}
	// The final of turn 1 arriving only now is still from before.
	f.say(proto.MsgFinal, proto.Final{Turn: 1, Text: "finished much too late"})
	f.say(proto.MsgFinal, proto.Final{Turn: 3, Text: "two"})
	if v := heardNext(t, h); v.Kind != voice.HeardFinal || v.Text != "two" {
		t.Fatalf("heard %+v, want only what was said while listening", v)
	}

	// Muting also throws away the sound still waiting for the worker.
	h.Mute(true)
	f.mute()
	_ = h.Write([]byte{7}, time.Now())
	h.Mute(false)
	f.mute()
	_ = h.Write([]byte{8}, time.Now())
	if a := f.audio(); a.Data[0] != 8 {
		t.Fatalf("the worker got frame %d, which was written while muted", a.Data[0])
	}
}

func TestHearingFailures(t *testing.T) {
	cases := []struct {
		name string
		do   func(f *fakeWorker)
		want string
	}{
		{"the worker dies", func(f *fakeWorker) { f.die() }, "The speech worker stopped unexpectedly."},
		{"the worker gives up", func(f *fakeWorker) {
			f.say(proto.MsgFatal, proto.Fatal{Error: "The camera's sound could not be decoded."})
		}, "The camera's sound could not be decoded."},
		{"the worker gives up without a word", func(f *fakeWorker) {
			f.say(proto.MsgFatal, proto.Fatal{})
		}, "The speech worker stopped unexpectedly."},
		{"a message cut short", func(f *fakeWorker) {
			_, _ = f.outW.Write([]byte{0, 0, 0, 9, byte(proto.MsgFinal), '{'})
			f.die()
		}, "The speech worker sent something the recorder could not read."},
		{"a final that is not one", func(f *fakeWorker) {
			f.say(proto.MsgFinal, "not an object")
		}, "The speech worker sent something the recorder could not read."},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			logs := &logLines{}
			f, h := started(t, logs)
			f.stderr = "speech worker: something only the log should see\n"
			h.Mute(false)
			c.do(f)
			v := heardNext(t, h)
			if v.Kind != voice.HeardFailed || v.Text != c.want {
				t.Fatalf("heard %+v, want it to fail with %q", v, c.want)
			}
			heardClosed(t, h)
			if err := h.Write([]byte{1}, time.Now()); err == nil {
				t.Error("a hearing that is over still takes sound")
			}
			h.Mute(true) // does nothing, and does not hang
			if kills, waits := f.counts(); kills == 0 || waits != 1 {
				t.Errorf("the worker was killed %d times and waited for %d times", kills, waits)
			}
			// What the worker wrote for people is in the log and not in
			// the sentence.
			if !logs.has("something only the log should see") {
				t.Errorf("the worker's own words are not in the log: %v", logs.lines)
			}
			h.Close()
			h.Close()
			noGoroutinesLeft(t)
		})
	}
}

func TestHearingFailsWhenTheWorkerIsNotReadyInTime(t *testing.T) {
	f := newFakeWorker(t)
	l := New(Options{Files: someFiles, Spawn: f.spawn})
	l.t.ready = 50 * time.Millisecond
	h, err := l.Listen(context.Background(), pcmu)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if v := heardNext(t, h); v.Kind != voice.HeardFailed || v.Text != "The speech model took too long to load." {
		t.Fatalf("heard %+v", v)
	}
	heardClosed(t, h)

	// A worker of another version is not listened to.
	f = newFakeWorker(t)
	h, err = New(Options{Files: someFiles, Spawn: f.spawn}).Listen(context.Background(), pcmu)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	f.say(proto.MsgReady, proto.Ready{Version: proto.Version + 1})
	if v := heardNext(t, h); v.Kind != voice.HeardFailed ||
		v.Text != "The recorder and its speech worker do not speak the same version." {
		t.Fatalf("heard %+v", v)
	}
	heardClosed(t, h)
}

// Close and the context ending both end the worker and wait for it,
// and neither is a failure.
func TestHearingCloseAndContext(t *testing.T) {
	t.Run("close", func(t *testing.T) {
		f, h := started(t, nil)
		h.Mute(false)
		_ = h.Write([]byte{1}, time.Now())
		h.Close()
		heardClosed(t, h)
		if kills, waits := f.counts(); kills == 0 || waits != 1 {
			t.Fatalf("the worker was killed %d times and waited for %d times", kills, waits)
		}
		h.Close() // twice is fine
		if err := h.Write([]byte{1}, time.Now()); err == nil {
			t.Error("a closed hearing still takes sound")
		}
		noGoroutinesLeft(t)
	})
	t.Run("close before ready", func(t *testing.T) {
		f := newFakeWorker(t)
		h, err := New(Options{Files: someFiles, Spawn: f.spawn}).Listen(context.Background(), pcmu)
		if err != nil {
			t.Fatal(err)
		}
		h.Close()
		heardClosed(t, h)
		if _, waits := f.counts(); waits != 1 {
			t.Fatalf("the worker was waited for %d times", waits)
		}
		noGoroutinesLeft(t)
	})
	t.Run("context", func(t *testing.T) {
		f := newFakeWorker(t)
		ctx, cancel := context.WithCancel(context.Background())
		h, err := New(Options{Files: someFiles, Spawn: f.spawn}).Listen(ctx, pcmu)
		if err != nil {
			t.Fatal(err)
		}
		f.config()
		cancel()
		heardClosed(t, h)
		if kills, waits := f.counts(); kills == 0 || waits != 1 {
			t.Fatalf("the worker was killed %d times and waited for %d times", kills, waits)
		}
		h.Close()
		noGoroutinesLeft(t)
	})
	t.Run("nobody takes what is heard", func(t *testing.T) {
		// A full channel does not keep Close from returning.
		f, h := started(t, nil)
		h.Mute(false)
		f.mute()
		for i := 0; i < heardBuffer+8; i++ {
			f.say(proto.MsgSpeechStart, proto.SpeechStart{Turn: 1})
		}
		done := make(chan struct{})
		go func() { h.Close(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("Close hangs when nobody takes what was heard")
		}
		noGoroutinesLeft(t)
	})
}

func TestListenRefusals(t *testing.T) {
	spawned := 0
	spawn := func() (*detect.Process, error) {
		spawned++
		return nil, errors.New("fork/exec /usr/bin/raikada: no such file or directory")
	}
	logs := &logLines{}

	// Sound it cannot decode: the worker is not even started.
	_, err := New(Options{Files: someFiles, Spawn: spawn}).Listen(context.Background(),
		voice.AudioFormat{Codec: "g726", SampleRate: 8000, Channels: 1})
	if err == nil || err.Error() != "This camera's sound is in a format the recorder cannot listen to (g726)." {
		t.Fatalf("an unknown codec: %v", err)
	}
	if err := Supports(voice.AudioFormat{Codec: "g726"}); err == nil {
		t.Fatal("Supports accepts an unknown codec")
	}
	if err := Supports(pcmu); err != nil {
		t.Fatalf("Supports refuses G.711: %v", err)
	}

	// The speech model is not installed: the sentence is passed on.
	notInstalled := errors.New("The speech model is not installed.") //nolint:revive,staticcheck
	_, err = New(Options{Files: func() (Files, error) { return Files{}, notInstalled }, Spawn: spawn}).
		Listen(context.Background(), pcmu)
	if !errors.Is(err, notInstalled) {
		t.Fatalf("no speech model: %v", err)
	}
	if _, err = New(Options{Spawn: spawn}).Listen(context.Background(), pcmu); err == nil ||
		err.Error() != "The speech model is not installed." {
		t.Fatalf("nobody to ask for the files: %v", err)
	}
	if spawned != 0 {
		t.Fatalf("the worker was started %d times for nothing", spawned)
	}

	// The worker does not start: a plain sentence, the reason in the
	// log.
	_, err = New(Options{Files: someFiles, Spawn: spawn, Log: logs.log}).Listen(context.Background(), pcmu)
	if err == nil || err.Error() != "The speech worker could not be started." {
		t.Fatalf("a worker that does not start: %v", err)
	}
	if !logs.has("no such file or directory") {
		t.Errorf("the reason is not in the log: %v", logs.lines)
	}

	// A context that has already ended.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err = New(Options{Files: someFiles, Spawn: spawn}).Listen(ctx, pcmu); !errors.Is(err, context.Canceled) {
		t.Fatalf("an ended context: %v", err)
	}
	noGoroutinesLeft(t)
}

// A real worker process that stops reading: Write never blocks, the
// queue stays at about two seconds of sound, and Close ends the
// process and waits for it.
func TestWriteNeverBlocksOnAStalledWorker(t *testing.T) {
	var waited sync.WaitGroup
	logs := &logLines{}
	l := New(Options{Files: someFiles, Spawn: spawnAs("stall", &waited), Log: logs.log})
	hr, err := l.Listen(context.Background(), pcmu)
	if err != nil {
		t.Fatal(err)
	}
	defer hr.Close()
	if v := heardNext(t, hr); v.Kind != voice.HeardReady {
		t.Fatalf("heard %+v, want ready", v)
	}
	hr.Mute(false)

	// Ten minutes of 20 ms frames, far more than a pipe holds.
	frame := make([]byte, 160)
	at := time.Now()
	start := time.Now()
	slowest := time.Duration(0)
	for i := 0; i < 30000; i++ {
		before := time.Now()
		if err := hr.Write(frame, at); err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
		if d := time.Since(before); d > slowest {
			slowest = d
		}
		at = at.Add(20 * time.Millisecond)
	}
	if took := time.Since(start); took > 5*time.Second || slowest > time.Second {
		t.Fatalf("30000 writes took %v, the slowest %v", took, slowest)
	}
	h := hr.(*hearing)
	h.mu.Lock()
	queued, dropped := len(h.sound), h.dropped
	h.mu.Unlock()
	// Two seconds of 20 ms frames.
	if queued > 101 || queued < 50 {
		t.Errorf("%d frames are waiting, want about 100", queued)
	}
	if dropped < 25000 {
		t.Errorf("%d frames were dropped", dropped)
	}

	closed := time.Now()
	hr.Close()
	if took := time.Since(closed); took > 3*time.Second {
		t.Fatalf("Close took %v", took)
	}
	heardClosed(t, hr)
	// The process has ended and was collected.
	done := make(chan struct{})
	go func() { waited.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the worker process was not waited for")
	}
	if !logs.has("frames of sound were dropped") || !logs.has("the stalling worker is stalling") {
		t.Errorf("the log says %v", logs.lines)
	}
	noGoroutinesLeft(t)
}

// A worker that takes nothing for too long is given up on.
func TestHearingGivesUpOnAStalledWorker(t *testing.T) {
	var waited sync.WaitGroup
	l := New(Options{Files: someFiles, Spawn: spawnAs("stall", &waited)})
	l.t.stall, l.t.tick = 200*time.Millisecond, 20*time.Millisecond
	h, err := l.Listen(context.Background(), pcmu)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if v := heardNext(t, h); v.Kind != voice.HeardReady {
		t.Fatalf("heard %+v, want ready", v)
	}
	h.Mute(false)
	frame := make([]byte, 1400)
	at := time.Now()
	for i := 0; i < 400; i++ { // more than the pipe to the worker holds
		_ = h.Write(frame, at)
		at = at.Add(time.Millisecond)
	}
	if v := heardNext(t, h); v.Kind != voice.HeardFailed || v.Text != "The speech worker stopped responding." {
		t.Fatalf("heard %+v", v)
	}
	heardClosed(t, h)
	waited.Wait()
	noGoroutinesLeft(t)
}
