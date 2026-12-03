package worker

import (
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bluenviron/mediamtx/internal/listen/proto"
)

// transcribeFunc writes down what is said in samples. stop is asked
// from time to time; when it says yes the result is errStopped.
type transcribeFunc func(samples []float32, stop func() bool) (string, error)

// job is one stretch of sound to transcribe.
type job struct {
	samples  []float32
	from, to int64 // the windows it covers
	turn     uint32
	// dropped: nobody wants the result any more.
	dropped atomic.Bool

	// Under hearer.mu:
	done  bool
	text  string
	final *proto.Final // set once the turn has ended on this stretch
}

// hearer is the worker's listening: sound in, speech starts and finals
// out. Sound and mutes are given by one goroutine (the one that reads
// the recorder's messages); transcription runs on a second, so that
// listening goes on while it works.
type hearer struct {
	out        *proto.Writer
	errw       io.Writer
	vad        *vad
	turn       *turnMachine
	transcribe transcribeFunc

	// Of the reading goroutine:
	muted bool
	// buf is the sound from window bufStart on.
	buf      []float32
	bufStart int64
	// fed is how many samples the voice-activity model was given since
	// the last mute message; anchorAt is the capture time of sample
	// anchorSample.
	fed          int64
	anchorSample int64
	anchorAt     time.Time
	started      time.Time // when the utterance going on began
	ahead        *job      // the early transcription of the current pause

	// turnNo is the Turn of the last mute message.
	turnNo atomic.Uint32
	// lost: the recorder no longer reads; failed: a fatal message was
	// sent.
	lost   atomic.Bool
	failed atomic.Bool

	mu      sync.Mutex
	cond    *sync.Cond
	queue   []*job
	closing bool
	wg      sync.WaitGroup
}

func newHearer(out *proto.Writer, errw io.Writer, infer vadInfer, transcribe transcribeFunc) *hearer {
	h := &hearer{
		out: out, errw: errw,
		vad: newVAD(infer), turn: newTurnMachine(),
		transcribe: transcribe,
		muted:      true,
	}
	h.cond = sync.NewCond(&h.mu)
	h.wg.Add(1)
	go h.work()
	return h
}

// shutdown stops transcription and waits for it.
func (h *hearer) shutdown() {
	h.mu.Lock()
	h.closing = true
	for _, j := range h.queue {
		j.dropped.Store(true)
	}
	h.cond.Broadcast()
	h.mu.Unlock()
	h.wg.Wait()
}

// send writes one message to the recorder.
func (h *hearer) send(t proto.MsgType, v any) {
	if h.lost.Load() || h.failed.Load() {
		return
	}
	if err := h.out.JSON(t, v); err != nil {
		h.lost.Store(true)
	}
}

// fatal reports that the worker cannot go on. Only the first call says
// anything.
func (h *hearer) fatal(sentence string) {
	if h.failed.Swap(true) {
		return
	}
	fmt.Fprintln(h.errw, "speech worker:", sentence)
	if !h.lost.Load() {
		if err := h.out.JSON(proto.MsgFatal, proto.Fatal{Error: sentence}); err != nil {
			h.lost.Store(true)
		}
	}
}

// over reports whether the worker should end.
func (h *hearer) over() bool { return h.lost.Load() || h.failed.Load() }

// mute takes a mute message. Either way everything half heard is
// thrown away: muting ends listening, and unmuting starts it afresh.
func (h *hearer) mute(m proto.Mute) {
	h.turnNo.Store(m.Turn)
	h.muted = m.On
	if h.ahead != nil {
		h.ahead.dropped.Store(true)
		h.ahead = nil
	}
	h.vad.reset()
	h.turn.reset()
	h.buf, h.bufStart = h.buf[:0], 0
	h.fed, h.anchorSample, h.anchorAt = 0, 0, time.Time{}
	h.started = time.Time{}
}

// wanted reports whether a job's result is still of use: it was not
// dropped and no mute message came after it.
func (h *hearer) wanted(j *job) bool {
	return !j.dropped.Load() && j.turn == h.turnNo.Load()
}

// timeOf is the capture time of a sample, by the last frame's time.
func (h *hearer) timeOf(sample int64) time.Time {
	return h.anchorAt.Add(time.Duration(sample-h.anchorSample) * time.Second / sampleRate)
}

// sound takes decoded sound (16 kHz, one channel) and the time its
// first sample was captured.
func (h *hearer) sound(samples []float32, at time.Time) {
	if h.muted || len(samples) == 0 || h.over() {
		return
	}
	h.anchorSample, h.anchorAt = h.fed, at
	h.fed += int64(len(samples))
	err := h.vad.feed(samples, func(window []float32, p float32) {
		h.buf = append(h.buf, window...)
		for _, ev := range h.turn.feed(p) {
			h.event(ev)
		}
		h.trim()
	})
	if err != nil {
		fmt.Fprintln(h.errw, "speech worker: the voice-activity model:", err)
		h.fatal("The recorder could not tell speech from other sound on this camera.")
	}
}

// trim drops the sound no utterance can reach back to any more.
func (h *hearer) trim() {
	keep := h.turn.keep()
	if drop := keep - h.bufStart; drop > 0 {
		n := copy(h.buf, h.buf[drop*vadWindow:])
		h.buf = h.buf[:n]
		h.bufStart = keep
	}
}

// stretch copies the sound of windows [from, to).
func (h *hearer) stretch(from, to int64) []float32 {
	a, b := (from-h.bufStart)*vadWindow, (to-h.bufStart)*vadWindow
	if a < 0 {
		a = 0
	}
	if b > int64(len(h.buf)) {
		b = int64(len(h.buf))
	}
	if a >= b {
		return nil
	}
	return append([]float32(nil), h.buf[a:b]...)
}

func (h *hearer) event(ev turnEvent) {
	switch ev.kind {
	case turnSpeechStart:
		h.started = h.timeOf(ev.spoken * vadWindow)
		h.send(proto.MsgSpeechStart, proto.SpeechStart{Turn: h.turnNo.Load()})

	case turnAhead:
		h.ahead = h.enqueue(ev.from, ev.to, nil)

	case turnResumed:
		if h.ahead != nil {
			h.ahead.dropped.Store(true)
			h.ahead = nil
		}

	case turnFinal:
		fin := &proto.Final{
			Turn:    h.turnNo.Load(),
			Started: h.started.UnixMicro(),
			Ended:   h.timeOf(ev.spoken * vadWindow).UnixMicro(),
		}
		ahead := h.ahead
		h.ahead = nil
		if ahead != nil && ahead.from == ev.from && ahead.to == ev.to {
			// What was started early is the answer.
			h.mu.Lock()
			ahead.final = fin
			if ahead.done {
				h.deliver(ahead)
			}
			h.mu.Unlock()
			return
		}
		if ahead != nil {
			ahead.dropped.Store(true)
		}
		h.enqueue(ev.from, ev.to, fin)
	}
}

// enqueue hands a stretch of sound to the transcribing goroutine.
func (h *hearer) enqueue(from, to int64, fin *proto.Final) *job {
	j := &job{samples: h.stretch(from, to), from: from, to: to, turn: h.turnNo.Load(), final: fin}
	h.mu.Lock()
	h.queue = append(h.queue, j)
	h.cond.Signal()
	h.mu.Unlock()
	return j
}

// deliver sends a finished job's text as the final. The caller holds
// mu.
func (h *hearer) deliver(j *job) {
	if !h.wanted(j) {
		return
	}
	fin := *j.final
	if hasWords(j.text) {
		fin.Text = j.text
	}
	h.send(proto.MsgFinal, fin)
}

// work is the transcribing goroutine.
func (h *hearer) work() {
	defer h.wg.Done()
	for {
		h.mu.Lock()
		for len(h.queue) == 0 && !h.closing {
			h.cond.Wait()
		}
		if h.closing {
			h.mu.Unlock()
			return
		}
		j := h.queue[0]
		h.queue = h.queue[1:]
		h.mu.Unlock()

		if !h.wanted(j) || h.over() {
			continue
		}
		stop := func() bool {
			if !h.wanted(j) || h.over() {
				return true
			}
			h.mu.Lock()
			defer h.mu.Unlock()
			return h.closing
		}
		text := ""
		if len(j.samples) > 0 {
			var err error
			text, err = h.transcribe(j.samples, stop)
			if errors.Is(err, errStopped) {
				continue
			}
			if err != nil {
				fmt.Fprintln(h.errw, "speech worker: transcribing:", err)
				h.fatal("The speech model failed on what was said.")
				continue
			}
		}
		h.mu.Lock()
		j.done, j.text = true, text
		if j.final != nil {
			h.deliver(j)
		}
		h.mu.Unlock()
	}
}
