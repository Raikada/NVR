package worker

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/bluenviron/mediamtx/internal/listen/proto"
)

// said is one message the worker wrote.
type said struct {
	t proto.MsgType
	p []byte
}

// rig is a hearer with a made-up voice-activity model and a made-up
// speech model. The voice-activity model answers with the first sample
// of its window, so a test writes the probabilities it wants as sound.
type rig struct {
	t    *testing.T
	h    *hearer
	out  chan said
	errw *bytes.Buffer
	pw   *io.PipeWriter

	mu    sync.Mutex
	calls []int // samples of every transcription started
	// hold, when set, makes a transcription wait until it is closed or
	// the transcription is stopped.
	hold    chan struct{}
	stopped int
	text    func(samples []float32) (string, error)
	vadErr  error

	at time.Time // the capture time of the next sample
}

var rigStart = time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)

func newRig(t *testing.T) *rig {
	t.Helper()
	pr, pw := io.Pipe()
	r := &rig{t: t, out: make(chan said, 64), errw: &bytes.Buffer{}, pw: pw, at: rigStart}
	r.text = func([]float32) (string, error) { return "hello there", nil }
	go func() {
		defer close(r.out)
		rd := proto.NewReader(bufio.NewReader(pr))
		for {
			typ, p, err := rd.Next()
			if err != nil {
				return
			}
			r.out <- said{typ, append([]byte(nil), p...)}
		}
	}()
	infer := func(input, _ []float32) (float32, []float32, error) {
		if r.vadErr != nil {
			return 0, nil, r.vadErr
		}
		return input[vadContext], make([]float32, vadStateSize), nil
	}
	transcribe := func(samples []float32, stop func() bool) (string, error) {
		r.mu.Lock()
		r.calls = append(r.calls, len(samples))
		hold := r.hold
		text := r.text
		r.mu.Unlock()
		for hold != nil {
			select {
			case <-hold:
				hold = nil
			case <-time.After(time.Millisecond):
				if stop() {
					r.mu.Lock()
					r.stopped++
					r.mu.Unlock()
					return "", errStopped
				}
			}
		}
		if stop() {
			r.mu.Lock()
			r.stopped++
			r.mu.Unlock()
			return "", errStopped
		}
		return text(samples)
	}
	r.h = newHearer(proto.NewWriter(pw), r.errw, infer, transcribe)
	t.Cleanup(func() {
		r.h.shutdown()
		pw.Close()
	})
	return r
}

// feed gives the hearer windows of sound whose probability of speech
// is p, in frames of 20 ms as a camera sends them.
func (r *rig) feed(windows int, p float32) {
	samples := make([]float32, windows*vadWindow)
	for i := range samples {
		samples[i] = p
	}
	for len(samples) > 0 {
		n := 320
		if n > len(samples) {
			n = len(samples)
		}
		r.h.sound(samples[:n], r.at)
		r.at = r.at.Add(time.Duration(n) * time.Second / sampleRate)
		samples = samples[n:]
	}
}

func (r *rig) next(want proto.MsgType) []byte {
	r.t.Helper()
	select {
	case m, ok := <-r.out:
		if !ok {
			r.t.Fatalf("the output ended, want a message of type %d", want)
		}
		if m.t != want {
			r.t.Fatalf("a message of type %d (%s), want type %d", m.t, m.p, want)
		}
		return m.p
	case <-time.After(5 * time.Second):
		r.t.Fatalf("no message of type %d within 5 s", want)
	}
	return nil
}

func (r *rig) final() proto.Final {
	r.t.Helper()
	var f proto.Final
	if err := json.Unmarshal(r.next(proto.MsgFinal), &f); err != nil {
		r.t.Fatal(err)
	}
	return f
}

func (r *rig) nothing(what string) {
	r.t.Helper()
	select {
	case m := <-r.out:
		r.t.Fatalf("%s: a message of type %d (%s)", what, m.t, m.p)
	case <-time.After(60 * time.Millisecond):
	}
}

func (r *rig) started() []int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]int(nil), r.calls...)
}

func (r *rig) waitFor(what string, ok func() bool) {
	r.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			r.t.Fatalf("not within 5 s: %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func near(got int64, want time.Time) bool {
	d := time.UnixMicro(got).Sub(want)
	return d > -40*time.Millisecond && d < 40*time.Millisecond
}

// A worker starts muted and hears nothing until it is told to listen.
func TestHearerStartsMuted(t *testing.T) {
	r := newRig(t)
	r.feed(40, 0.9)
	r.feed(40, 0)
	r.nothing("while muted")
	if n := len(r.started()); n != 0 {
		t.Fatalf("%d transcriptions were started while muted", n)
	}
}

// One utterance: the speech start, then one final whose text comes
// from the transcription that was started early, in the pause.
func TestHearerUtterance(t *testing.T) {
	r := newRig(t)
	r.h.mute(proto.Mute{On: false, Turn: 1})
	r.feed(30, 0) // 0.96 s of quiet
	speechAt := r.at
	r.feed(25, 0.9) // 0.8 s of speech
	var start proto.SpeechStart
	if err := json.Unmarshal(r.next(proto.MsgSpeechStart), &start); err != nil || start.Turn != 1 {
		t.Fatalf("speech start %+v (%v)", start, err)
	}
	speechEnd := r.at
	r.feed(10, 0) // the pause in which transcription starts early
	r.waitFor("the early transcription", func() bool { return len(r.started()) == 1 })
	r.nothing("before the turn has ended")
	r.feed(12, 0) // the turn ends
	f := r.final()
	if f.Turn != 1 || f.Text != "hello there" {
		t.Fatalf("final %+v", f)
	}
	if !near(f.Started, speechAt) || !near(f.Ended, speechEnd) {
		t.Errorf("it began %v and ended %v, want about %v and %v",
			time.UnixMicro(f.Started).UTC(), time.UnixMicro(f.Ended).UTC(), speechAt, speechEnd)
	}
	// One transcription, of the pre-roll, the speech and the pause:
	// 10 + 25 + 10 windows.
	calls := r.started()
	if len(calls) != 1 || calls[0] != 45*vadWindow {
		t.Fatalf("transcriptions of %v samples, want one of %d", calls, 45*vadWindow)
	}
	r.feed(60, 0)
	r.nothing("in the quiet after")
	// What is kept is only the pre-roll.
	if len(r.h.buf) > (windowsFor(preRoll)+1)*vadWindow {
		t.Errorf("%d samples are kept in quiet", len(r.h.buf))
	}
}

// When the person goes on after a pause, the early transcription is
// stopped and thrown away; the final is of everything they said.
func TestHearerThrowsTheEarlyTranscriptionAwayWhenSpeechResumes(t *testing.T) {
	r := newRig(t)
	r.hold = make(chan struct{})
	r.text = func(samples []float32) (string, error) {
		if len(samples) == 30*vadWindow {
			return "the first half only", nil
		}
		return "the whole of it", nil
	}
	r.h.mute(proto.Mute{On: false, Turn: 1})
	r.feed(20, 0.9) // from the very first window: no pre-roll to keep
	r.next(proto.MsgSpeechStart)
	r.feed(10, 0)
	r.waitFor("the early transcription", func() bool { return len(r.started()) == 1 })
	r.feed(20, 0.9) // they go on
	r.waitFor("the early transcription to be stopped", func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.stopped == 1
	})
	r.feed(22, 0)
	r.waitFor("the second transcription", func() bool { return len(r.started()) == 2 })
	close(r.hold)
	f := r.final()
	if f.Text != "the whole of it" {
		t.Fatalf("final %+v", f)
	}
	calls := r.started()
	if calls[0] != 30*vadWindow || calls[1] != 60*vadWindow {
		t.Fatalf("transcriptions of %v samples", calls)
	}
	r.nothing("after the final")
}

// Muting throws away what is half heard, even when its transcription
// is under way, and listening starts afresh afterwards.
func TestHearerMuteResetsEverything(t *testing.T) {
	r := newRig(t)
	hold := make(chan struct{})
	r.hold = hold
	r.h.mute(proto.Mute{On: false, Turn: 1})
	r.feed(20, 0.9)
	r.next(proto.MsgSpeechStart)
	r.feed(22, 0) // the turn has ended; the final waits for the transcription
	r.waitFor("the transcription", func() bool { return len(r.started()) == 1 })
	r.h.mute(proto.Mute{On: true, Turn: 2})
	r.waitFor("the transcription to be stopped", func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.stopped == 1
	})
	close(hold)
	r.feed(40, 0.9) // the loudspeaker, while muted
	r.nothing("after muting")
	if len(r.h.buf) != 0 || r.h.turn.n != 0 || r.h.fed != 0 {
		t.Fatalf("muted, it still holds %d samples and counts %d windows", len(r.h.buf), r.h.turn.n)
	}

	r.mu.Lock()
	r.hold = nil
	r.mu.Unlock()
	r.h.mute(proto.Mute{On: false, Turn: 3})
	r.feed(5, 0) // the pre-roll does not reach back before the unmute
	r.feed(20, 0.9)
	var start proto.SpeechStart
	if err := json.Unmarshal(r.next(proto.MsgSpeechStart), &start); err != nil || start.Turn != 3 {
		t.Fatalf("speech start %+v (%v)", start, err)
	}
	r.feed(22, 0)
	f := r.final()
	if f.Turn != 3 || f.Text != "hello there" {
		t.Fatalf("final %+v", f)
	}
	calls := r.started()
	if len(calls) != 2 || calls[1] != 35*vadWindow {
		t.Fatalf("transcriptions of %v samples, want the second of %d", calls, 35*vadWindow)
	}
}

// A long utterance is cut and transcribed, and what follows is heard
// as the next one.
func TestHearerCutsALongUtterance(t *testing.T) {
	r := newRig(t)
	r.h.mute(proto.Mute{On: false, Turn: 1})
	r.feed(windowsFor(maxUtterance)+20, 0.9)
	r.next(proto.MsgSpeechStart)
	// The cut's final comes when its transcription is done; the start
	// of what follows is said at once. Either may be first.
	var finals, starts int
	for i := 0; i < 2; i++ {
		select {
		case m := <-r.out:
			switch m.t {
			case proto.MsgFinal:
				var f proto.Final
				if err := json.Unmarshal(m.p, &f); err != nil || f.Text != "hello there" {
					t.Fatalf("final %s (%v)", m.p, err)
				}
				finals++
			case proto.MsgSpeechStart:
				starts++
			}
		case <-time.After(5 * time.Second):
			t.Fatal("no message within 5 s")
		}
	}
	if finals != 1 || starts != 1 {
		t.Fatalf("%d finals and %d speech starts after the cut, want one of each", finals, starts)
	}
	if calls := r.started(); len(calls) != 1 || calls[0] != windowsFor(maxUtterance)*vadWindow {
		t.Fatalf("transcriptions of %v samples", calls)
	}
	if len(r.h.buf) > 30*vadWindow {
		t.Fatalf("%d samples are kept after the cut", len(r.h.buf))
	}
}

// Text without a letter or a digit is no words.
func TestHearerFinalWithoutWords(t *testing.T) {
	r := newRig(t)
	r.text = func([]float32) (string, error) { return "...", nil }
	r.h.mute(proto.Mute{On: false, Turn: 1})
	r.feed(20, 0.9)
	r.next(proto.MsgSpeechStart)
	r.feed(22, 0)
	if f := r.final(); f.Text != "" || f.Turn != 1 {
		t.Fatalf("final %+v, want no text", f)
	}
}

func TestHearerModelFailuresAreFatal(t *testing.T) {
	r := newRig(t)
	r.text = func([]float32) (string, error) { return "", errors.New("inference broke at node 12") }
	r.h.mute(proto.Mute{On: false, Turn: 1})
	r.feed(20, 0.9)
	r.next(proto.MsgSpeechStart)
	r.feed(22, 0)
	var f proto.Fatal
	if err := json.Unmarshal(r.next(proto.MsgFatal), &f); err != nil || f.Error != "The speech model failed on what was said." {
		t.Fatalf("fatal %+v (%v)", f, err)
	}
	if !r.h.over() {
		t.Fatal("the worker would go on")
	}
	r.feed(40, 0.9)
	r.nothing("after a fatal error")

	r = newRig(t)
	r.vadErr = errors.New("inference broke")
	r.h.mute(proto.Mute{On: false, Turn: 1})
	r.feed(2, 0.9)
	if err := json.Unmarshal(r.next(proto.MsgFatal), &f); err != nil ||
		f.Error != "The recorder could not tell speech from other sound on this camera." {
		t.Fatalf("fatal %+v (%v)", f, err)
	}
	// What went wrong inside is for the log, not for the sentence.
	if !bytes.Contains(r.errw.Bytes(), []byte("inference broke")) {
		t.Errorf("the log says %q", r.errw.String())
	}
}

// serve: frames that do not decode are skipped, and 50 in a row end
// the hearing with a plain sentence.
func TestServeGivesUpOnSoundThatDoesNotDecode(t *testing.T) {
	run := func(bad, good int) (int, []said) {
		var in bytes.Buffer
		w := proto.NewWriter(&in)
		_ = w.JSON(proto.MsgMute, proto.Mute{On: false, Turn: 1})
		for i := 0; i < bad; i++ {
			_ = w.Audio(proto.Audio{At: rigStart, Data: []byte{0}})
		}
		for i := 0; i < good; i++ {
			_ = w.Audio(proto.Audio{At: rigStart, Data: []byte{1}})
		}
		for i := 0; i < bad; i++ {
			_ = w.Audio(proto.Audio{At: rigStart, Data: []byte{0}})
		}
		_ = w.JSON(99, struct{}{}) // a message of a kind it does not know

		var out bytes.Buffer
		h := newHearer(proto.NewWriter(&out), io.Discard,
			func(_, _ []float32) (float32, []float32, error) { return 0, make([]float32, vadStateSize), nil },
			func([]float32, func() bool) (string, error) { return "", nil })
		defer h.shutdown()
		decode := func(data []byte) ([]float32, error) {
			if data[0] == 0 {
				return nil, errors.New("not sound")
			}
			return make([]float32, 320), nil
		}
		status := serve(proto.NewReader(&in), h, decode, io.Discard)
		var msgs []said
		rd := proto.NewReader(&out)
		for {
			typ, p, err := rd.Next()
			if err != nil {
				break
			}
			msgs = append(msgs, said{typ, append([]byte(nil), p...)})
		}
		return status, msgs
	}

	// 49 bad frames, a good one, and 49 more: it goes on.
	status, msgs := run(49, 1)
	if status != exitOK || len(msgs) != 0 {
		t.Fatalf("status %d and %d messages, want it to go on", status, len(msgs))
	}
	// 50 in a row: it gives up.
	status, msgs = run(50, 0)
	if status != exitFatal || len(msgs) != 1 || msgs[0].t != proto.MsgFatal {
		t.Fatalf("status %d, messages %v", status, msgs)
	}
	var f proto.Fatal
	if err := json.Unmarshal(msgs[0].p, &f); err != nil || f.Error != "The camera's sound could not be decoded." {
		t.Fatalf("fatal %+v (%v)", f, err)
	}
}
