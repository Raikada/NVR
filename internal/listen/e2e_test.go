package listen

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5/pkg/format"

	"github.com/bluenviron/mediamtx/internal/detect"
	"github.com/bluenviron/mediamtx/internal/detect/detecttest"
	"github.com/bluenviron/mediamtx/internal/listen/listentest"
	"github.com/bluenviron/mediamtx/internal/logger"
	"github.com/bluenviron/mediamtx/internal/modellib"
	"github.com/bluenviron/mediamtx/internal/modellib/modellibtest"
	"github.com/bluenviron/mediamtx/internal/tts"
	"github.com/bluenviron/mediamtx/internal/unit"
	"github.com/bluenviron/mediamtx/internal/voice"
)

// The whole way with a real worker process: a camera's G.711 on a
// path, read by the microphone, through the hearing into the worker
// (real decoding, the real ONNX Runtime, the small test models), and
// back as a speech start and a final.
func TestEndToEndWithTheRealWorker(t *testing.T) {
	lib := detecttest.RuntimeLibrary(t)
	m := listentest.WriteModels(t, t.TempDir(), listentest.Variant{Mask: true})

	paths := newFakePaths()
	sound := audioMedia(&format.G711{PayloadTyp: 0, MULaw: true, SampleRate: 8000, ChannelCount: 1})
	ts := newTestStream(t, videoMedia(), sound)
	paths.streams["door"] = ts

	mic, err := OpenMic(paths, "door", nopLog{})
	if err != nil {
		t.Fatal(err)
	}
	defer mic.Close()

	var waited sync.WaitGroup
	logs := &logLines{}
	l := New(Options{
		Files: func() (Files, error) {
			return Files{RuntimeLib: lib, Encoder: m.Encoder, Decoder: m.Decoder, Tokens: m.Tokens, VAD: m.VAD}, nil
		},
		Spawn: spawnAs("worker", &waited),
		Log:   logs.log,
	})
	h, err := l.Listen(context.Background(), mic.Format())
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	mic.Start(func(frame []byte, at time.Time) { _ = h.Write(frame, at) })

	if v := heardNext(t, h); v.Kind != voice.HeardReady {
		t.Fatalf("heard %+v, want ready", v)
	}

	at := time.Now().Add(-time.Minute)
	send := func(pcm []int16) {
		for _, f := range listentest.Frames(listentest.MuLaw(pcm), 160) {
			ts.write(sound, at, unit.PayloadG711(f))
			at = at.Add(20 * time.Millisecond)
			time.Sleep(4 * time.Millisecond) // five times as fast as a camera
		}
	}
	// The greeting, while muted: a loud tone nobody hears.
	send(listentest.Tone(8000, 1, 0.8))
	h.Mute(false)
	send(make([]int16, 4000))
	speechAt := at
	send(listentest.Tone(8000, 1.5, 0.8))
	speechEnd := at
	send(make([]int16, 8000))

	if v := heardNext(t, h); v.Kind != voice.HeardSpeechStart {
		t.Fatalf("heard %+v, want a speech start", v)
	}
	v := heardNext(t, h)
	if v.Kind != voice.HeardFinal || v.Text != listentest.Sentence {
		t.Fatalf("heard %+v, want %q", v, listentest.Sentence)
	}
	if d := v.Started.Sub(speechAt); d < -100*time.Millisecond || d > 100*time.Millisecond {
		t.Errorf("the speech began at %v, want about %v", v.Started, speechAt)
	}
	if d := v.Ended.Sub(speechEnd); d < -100*time.Millisecond || d > 100*time.Millisecond {
		t.Errorf("the speech ended at %v, want about %v", v.Ended, speechEnd)
	}

	// While the assistant answers, the microphone is muted; afterwards
	// the next thing said is heard as a new turn.
	h.Mute(true)
	send(listentest.Tone(8000, 1, 0.8))
	h.Mute(false)
	send(make([]int16, 2400))
	send(listentest.Tone(8000, 1, 0.8))
	send(make([]int16, 8000))
	if v := heardNext(t, h); v.Kind != voice.HeardSpeechStart {
		t.Fatalf("heard %+v, want a second speech start", v)
	}
	if v := heardNext(t, h); v.Kind != voice.HeardFinal || v.Text != listentest.Sentence {
		t.Fatalf("heard %+v, want a second final", v)
	}

	h.Close()
	heardClosed(t, h)
	waited.Wait()
	mic.Close()
	if paths.open("door") != 0 {
		t.Fatalf("the path still has %d readers", paths.open("door"))
	}
	if logs.has("dropped") {
		t.Errorf("sound was dropped: %v", logs.lines)
	}
	noGoroutinesLeft(t)
}

// A model file that is not what the worker expects ends the hearing
// with the worker's own plain sentence.
func TestEndToEndWithAWrongModelFile(t *testing.T) {
	lib := detecttest.RuntimeLibrary(t)
	m := listentest.WriteModels(t, t.TempDir(), listentest.Variant{})
	l := New(Options{
		Files: func() (Files, error) {
			// The encoder where the voice-activity file should be.
			return Files{RuntimeLib: lib, Encoder: m.Encoder, Decoder: m.Decoder, Tokens: m.Tokens, VAD: m.Encoder}, nil
		},
		Spawn: spawnAs("worker", nil),
	})
	h, err := l.Listen(context.Background(), pcmu)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	v := heardNext(t, h)
	want := "The voice-activity file is not the model this recorder expects: it has no input called \"input\""
	if v.Kind != voice.HeardFailed || !strings.HasPrefix(v.Text, want) {
		t.Fatalf("heard %+v, want a failure starting with %q", v, want)
	}
	heardClosed(t, h)
	noGoroutinesLeft(t)
}

// The real models, when the shared test cache holds them: the
// installed voice says a sentence, a real worker process hears it as a
// camera's G.711, and the final has the word that matters in it.
//
// Nothing is downloaded here unless RAIKADA_TEST_DOWNLOAD=1 (see
// modellibtest); without the files the test is skipped.
func TestRealModelsHearTheRealVoice(t *testing.T) {
	dirs := modellibtest.Need(t, modellib.IDOnnxRuntime, modellib.IDSpeech, modellib.IDSpeechEngine, modellib.IDVoice)
	encoder, decoder, tokens, vad, err := modellib.SpeechFiles(dirs[1])
	if err != nil {
		t.Fatal(err)
	}
	bin, libDir, err := modellib.SpeechEngine(dirs[2])
	if err != nil {
		t.Fatal(err)
	}
	model, voiceTokens, dataDir, err := modellib.VoiceFiles(dirs[3])
	if err != nil {
		t.Fatal(err)
	}
	speaker := tts.Voice{Bin: bin, LibDir: libDir, Model: model, Tokens: voiceTokens, DataDir: dataDir, Name: modellib.IDVoice}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	pcm, rate, err := speaker.Synthesize(ctx, "I have a parcel for you.")
	if err != nil {
		t.Fatal(err)
	}
	// As a door camera sends it: G.711 mu-law at 8 kHz in 20 ms frames,
	// with quiet before and after.
	low := tts.Resample(pcm, rate, 8000)
	quiet := make([]int16, 8000)
	all := append(append(append([]int16(nil), quiet...), low...), quiet...)
	all = append(all, quiet...)
	frames := listentest.Frames(listentest.MuLaw(all), 160)

	l := New(Options{
		Files: func() (Files, error) {
			return Files{
				RuntimeLib: modellib.RuntimeLib(dirs[0]),
				Encoder:    encoder, Decoder: decoder, Tokens: tokens, VAD: vad,
			}, nil
		},
		Spawn: func() (*detect.Process, error) { return spawnAs("worker", nil)() },
		Log:   func(_ logger.Level, format string, args ...any) { t.Logf(format, args...) },
	})
	h, err := l.Listen(ctx, pcmu)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if v := heardNext(t, h); v.Kind != voice.HeardReady {
		t.Fatalf("heard %+v, want ready", v)
	}
	h.Mute(false)

	// At the speed of a camera, so that nothing is dropped.
	go func() {
		at := time.Now()
		tick := time.NewTicker(20 * time.Millisecond)
		defer tick.Stop()
		for _, f := range frames {
			if h.Write(f, at) != nil {
				return
			}
			at = at.Add(20 * time.Millisecond)
			<-tick.C
		}
	}()

	sawStart := false
	for {
		select {
		case v, ok := <-h.Heard():
			if !ok {
				t.Fatal("the hearing ended before a final")
			}
			switch v.Kind {
			case voice.HeardSpeechStart:
				sawStart = true
			case voice.HeardFailed:
				t.Fatalf("the hearing failed: %s", v.Text)
			case voice.HeardFinal:
				t.Logf("heard %q", v.Text)
				if !sawStart {
					t.Error("a final without a speech start")
				}
				if !strings.Contains(strings.ToLower(v.Text), "parcel") {
					t.Fatalf("heard %q, want it to contain \"parcel\"", v.Text)
				}
				if !v.Ended.After(v.Started) {
					t.Errorf("it began %v and ended %v", v.Started, v.Ended)
				}
				return
			}
		case <-ctx.Done():
			t.Fatal("no final within two minutes")
		}
	}
}
