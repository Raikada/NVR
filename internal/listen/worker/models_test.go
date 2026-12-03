package worker

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bluenviron/mediamtx/internal/detect/detecttest"
	"github.com/bluenviron/mediamtx/internal/listen/listentest"
	"github.com/bluenviron/mediamtx/internal/listen/proto"
)

// testConfig writes a set of test models and returns the configuration
// that names them. It skips the test on a machine without an ONNX
// Runtime library.
func testConfig(t *testing.T, v listentest.Variant) proto.Config {
	t.Helper()
	lib := detecttest.RuntimeLibrary(t)
	m := listentest.WriteModels(t, t.TempDir(), v)
	return proto.Config{
		Version: proto.Version, RuntimeLib: lib,
		Encoder: m.Encoder, Decoder: m.Decoder, Tokens: m.Tokens, VAD: m.VAD,
		Codec: "pcmu", SampleRate: 8000, Channels: 1,
	}
}

// The three files in the real ONNX Runtime, in both forms each may
// have: they pass the checks, the voice-activity model is given its
// context and memory and the rate in the form the file asks for, and
// the decoder's loop runs from an empty memory with the true-or-false
// flag to the end mark.
func TestModelsInTheRealRuntime(t *testing.T) {
	variants := map[string]listentest.Variant{
		"plain":                      {},
		"with masks, rate as a list": {Mask: true, RateList: true},
	}
	for name, v := range variants {
		t.Run(name, func(t *testing.T) {
			cfg := testConfig(t, v)
			m, err := openModels(cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer m.close()
			if m.encLayout.mask != v.Mask || (m.decLayout.mask >= 0) != v.Mask {
				t.Fatalf("masks: encoder %v, decoder at %d", m.encLayout.mask, m.decLayout.mask)
			}
			if m.decLayout.layers() != listentest.Layers || m.decLayout.heads[0] != listentest.Heads ||
				m.decLayout.headSize[0] != listentest.HeadSize || int(m.decLayout.vocabulary) != len(m.tokens) {
				t.Fatalf("the decoder was read as %+v", m.decLayout)
			}

			// The test voice-activity model answers with the loudest
			// sample and adds one to its memory.
			input := make([]float32, vadContext+vadWindow)
			input[3], input[400] = 0.25, 0.75
			state := make([]float32, vadStateSize)
			state[5] = 2
			p, next, err := m.inferVAD(input, state)
			if err != nil {
				t.Fatal(err)
			}
			if p != 0.75 || len(next) != vadStateSize || next[0] != 1 || next[5] != 3 {
				t.Fatalf("probability %v, memory %v...", p, next[:6])
			}

			// Shorter than a second (padded) and longer.
			for _, n := range []int{4000, 3 * sampleRate} {
				text, err := m.transcribe(make([]float32, n), nil)
				if err != nil {
					t.Fatalf("%d samples: %v", n, err)
				}
				if text != listentest.Sentence {
					t.Fatalf("%d samples: heard %q, want %q", n, text, listentest.Sentence)
				}
			}
			// The token limit cuts it: a tenth of a second is 2 tokens.
			if text, err := m.transcribe(make([]float32, sampleRate/10), nil); err != nil || text != "I have" {
				t.Fatalf("a tenth of a second: %q (%v)", text, err)
			}
			// Told to stop, it stops.
			asked := 0
			_, err = m.transcribe(make([]float32, sampleRate), func() bool { asked++; return asked > 2 })
			if !errors.Is(err, errStopped) {
				t.Fatalf("stopped: %v", err)
			}
		})
	}
}

// A file that is not the one expected is refused when it is loaded,
// with a sentence that starts with which file it is.
func TestOpenModelsRefusesWrongFiles(t *testing.T) {
	good := testConfig(t, listentest.Variant{})
	cases := []struct {
		name   string
		change func(c *proto.Config)
		want   string
	}{
		{"the encoder as the voice-activity file", func(c *proto.Config) { c.VAD = c.Encoder },
			notTheVAD + `it has no input called "input"`},
		{"the voice-activity file as the encoder", func(c *proto.Config) { c.Encoder = c.VAD },
			notTheEncoder + "it has 3 inputs where one or two are expected."},
		{"the encoder as the decoder", func(c *proto.Config) { c.Decoder = c.Encoder },
			notTheDecoder + "it has 1 inputs where 3 plus 4 per layer are expected."},
		{"another token list", func(c *proto.Config) {
			path := filepath.Join(t.TempDir(), "tokens.txt")
			if err := os.WriteFile(path, tokenFile("<unk>", "<s>", "</s>", "a", "b"), 0o600); err != nil {
				t.Fatal(err)
			}
			c.Tokens = path
		}, notTheDecoder + "it scores 9 tokens but the token list has 5."},
		{"a token list that is not one", func(c *proto.Config) { c.Tokens = c.VAD }, notTheTokens},
		{"no decoder", func(c *proto.Config) { c.Decoder = filepath.Join(t.TempDir(), "nothing") },
			"The speech model's decoder is missing."},
		{"no voice-activity file", func(c *proto.Config) { c.VAD = "" }, "The voice-activity file is missing."},
		{"no runtime", func(c *proto.Config) { c.RuntimeLib = "/nowhere/libonnxruntime.so" },
			"The detection engine (ONNX Runtime), which the speech model runs on, is missing."},
		{"a file that is no model", func(c *proto.Config) { c.Encoder = c.Tokens },
			"The speech model's encoder could not be opened: "},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg := good
			c.change(&cfg)
			m, err := openModels(cfg)
			if err == nil {
				m.close()
				t.Fatalf("it opened, want %q", c.want)
			}
			if !strings.HasPrefix(err.Error(), c.want) || !strings.HasSuffix(err.Error(), ".") {
				t.Fatalf("got %q, want it to start with %q", err, c.want)
			}
		})
	}
	// After every refusal the runtime is free again.
	m, err := openModels(good)
	if err != nil {
		t.Fatalf("the good files after the bad ones: %v", err)
	}
	m.close()
}

// pipes runs Main on a pair of pipes and returns what to write to, the
// messages it writes and its exit status.
func pipes(t *testing.T) (*proto.Writer, io.Closer, <-chan said, <-chan int) {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	msgs := make(chan said, 64)
	status := make(chan int, 1)
	go func() {
		status <- Main(inR, outW, io.Discard)
		outW.Close()
	}()
	go func() {
		defer close(msgs)
		rd := proto.NewReader(bufio.NewReader(outR))
		for {
			typ, p, err := rd.Next()
			if err != nil {
				return
			}
			msgs <- said{typ, append([]byte(nil), p...)}
		}
	}()
	t.Cleanup(func() { inW.Close() })
	return proto.NewWriter(inW), inW, msgs, status
}

func nextOf(t *testing.T, msgs <-chan said, want proto.MsgType, v any) {
	t.Helper()
	select {
	case m, ok := <-msgs:
		if !ok {
			t.Fatalf("the worker's output ended, want a message of type %d", want)
		}
		if m.t != want {
			t.Fatalf("a message of type %d (%s), want type %d", m.t, m.p, want)
		}
		if err := json.Unmarshal(m.p, v); err != nil {
			t.Fatal(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatalf("no message of type %d within 20 s", want)
	}
}

func statusOf(t *testing.T, status <-chan int) int {
	t.Helper()
	select {
	case s := <-status:
		return s
	case <-time.After(20 * time.Second):
		t.Fatal("the worker did not end within 20 s")
	}
	return -1
}

// The whole worker, with the real decoding and the real ONNX Runtime
// on the test models: a camera's G.711 goes in, a tone counts as
// speech, and the speech start and the final come out.
func TestMainHearsAnUtterance(t *testing.T) {
	cfg := testConfig(t, listentest.Variant{})
	w, in, msgs, status := pipes(t)
	if err := w.JSON(proto.MsgConfig, cfg); err != nil {
		t.Fatal(err)
	}
	var ready proto.Ready
	nextOf(t, msgs, proto.MsgReady, &ready)
	if ready.Version != proto.Version {
		t.Fatalf("ready %+v", ready)
	}

	at := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	send := func(pcm []int16) {
		for _, f := range listentest.Frames(listentest.MuLaw(pcm), 160) {
			if err := w.Audio(proto.Audio{At: at, Data: f}); err != nil {
				t.Fatal(err)
			}
			at = at.Add(20 * time.Millisecond)
		}
	}
	// Muted, a tone is not heard.
	send(listentest.Tone(8000, 1, 0.8))
	if err := w.JSON(proto.MsgMute, proto.Mute{On: false, Turn: 1}); err != nil {
		t.Fatal(err)
	}
	send(make([]int16, 4000)) // half a second of quiet
	speechAt := at
	send(listentest.Tone(8000, 1.5, 0.8))
	speechEnd := at
	send(make([]int16, 8000)) // a second of quiet: the turn ends

	var start proto.SpeechStart
	nextOf(t, msgs, proto.MsgSpeechStart, &start)
	var final proto.Final
	nextOf(t, msgs, proto.MsgFinal, &final)
	if start.Turn != 1 || final.Turn != 1 || final.Text != listentest.Sentence {
		t.Fatalf("start %+v, final %+v", start, final)
	}
	for what, pair := range map[string][2]time.Time{
		"began": {time.UnixMicro(final.Started), speechAt},
		"ended": {time.UnixMicro(final.Ended), speechEnd},
	} {
		if d := pair[0].Sub(pair[1]); d < -100*time.Millisecond || d > 100*time.Millisecond {
			t.Errorf("the speech %s at %v, want about %v", what, pair[0].UTC(), pair[1])
		}
	}

	// Its input ending is how it is asked to leave.
	in.Close()
	if s := statusOf(t, status); s != exitOK {
		t.Fatalf("exit status %d", s)
	}
	if _, more := <-msgs; more {
		t.Fatal("it said more after the final")
	}
}

func TestMainRefusesABadStart(t *testing.T) {
	good := testConfig(t, listentest.Variant{})
	cases := []struct {
		name  string
		first func(w *proto.Writer) error
		want  string
	}{
		{"not a configuration first", func(w *proto.Writer) error {
			return w.JSON(proto.MsgMute, proto.Mute{})
		}, "The recorder did not start the speech worker the way it expects."},
		{"another version", func(w *proto.Writer) error {
			c := good
			c.Version = proto.Version + 1
			return w.JSON(proto.MsgConfig, c)
		}, "The recorder and its speech worker do not speak the same version (recorder 2, worker 1)."},
		{"sound it cannot decode", func(w *proto.Writer) error {
			c := good
			c.Codec = "g726"
			return w.JSON(proto.MsgConfig, c)
		}, "This camera's sound is in a format the recorder cannot listen to (g726)."},
		{"no speech model", func(w *proto.Writer) error {
			c := good
			c.Encoder = "/nowhere/encoder_model.ort"
			return w.JSON(proto.MsgConfig, c)
		}, "The speech model's encoder is missing."},
		{"a wrong file", func(w *proto.Writer) error {
			c := good
			c.VAD = c.Decoder
			return w.JSON(proto.MsgConfig, c)
		}, notTheVAD + `it has no input called "input"`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w, _, msgs, status := pipes(t)
			if err := c.first(w); err != nil {
				t.Fatal(err)
			}
			var f proto.Fatal
			nextOf(t, msgs, proto.MsgFatal, &f)
			if !strings.HasPrefix(f.Error, c.want) || !strings.HasSuffix(f.Error, ".") {
				t.Fatalf("it said %q, want %q", f.Error, c.want)
			}
			if s := statusOf(t, status); s != exitFatal {
				t.Fatalf("exit status %d, want %d", s, exitFatal)
			}
		})
	}

	// No input at all is a clean end.
	_, in, _, status := pipes(t)
	in.Close()
	if s := statusOf(t, status); s != exitOK {
		t.Fatalf("with no input: exit status %d", s)
	}
}
