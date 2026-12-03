// Package listen is the recorder's own hearing: it turns the sound of a
// camera's microphone into what was said, on this machine.
//
// The work is done by a sibling process, `raikada worker listen`
// (internal/listen/worker), one per conversation: it decodes the sound,
// tells speech from other sound, decides when the person has finished,
// and writes down what they said. This package is the recorder's side
// of it: it starts the worker, feeds it, and passes on what it heard.
// It also reads a camera's microphone from the camera's stream (Mic).
//
// Sound is never written to disk and never leaves the recorder.
package listen

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/bluenviron/mediamtx/internal/detect"
	"github.com/bluenviron/mediamtx/internal/listen/proto"
	"github.com/bluenviron/mediamtx/internal/listen/worker"
	"github.com/bluenviron/mediamtx/internal/logger"
	"github.com/bluenviron/mediamtx/internal/voice"
)

// localName is what the local hearing is called in audit entries.
const localName = "moonshine-base-en"

// Fixed values of the recorder's side.
const (
	// queueSpan is about how much sound waits for the worker at most;
	// beyond it the oldest is dropped.
	queueSpan = 2 * time.Second
	// queueFrames bounds the queue when frames carry times that say
	// nothing (the smallest frames are 10 ms long).
	queueFrames = 256
	// heardBuffer is how many things heard may wait to be taken.
	heardBuffer = 32
)

// What a hearing says when it fails.
const (
	sentenceNotStarted = "The speech worker could not be started."
	sentenceDied       = "The speech worker stopped unexpectedly."
	sentenceUnreadable = "The speech worker sent something the recorder could not read."
	sentenceVersion    = "The recorder and its speech worker do not speak the same version."
	sentenceNotReady   = "The speech model took too long to load."
	sentenceStalled    = "The speech worker stopped responding."
)

// errOver is what Write returns once a hearing is over.
var errOver = errors.New("the hearing is over")

// timing is how long the recorder's side waits for things. Tests
// shorten it.
type timing struct {
	ready time.Duration // for the worker to load its models
	stall time.Duration // a write to the worker may take this long
	tick  time.Duration // how often the two are looked at
}

func defaultTiming() timing {
	return timing{ready: 90 * time.Second, stall: 10 * time.Second, tick: time.Second}
}

// Files are the installed files the local hearing needs.
type Files struct{ RuntimeLib, Encoder, Decoder, Tokens, VAD string }

// Options are what a Local is made with.
type Options struct {
	// Files is asked at every Listen. Its error is one plain sentence
	// (for example that the speech model is not installed).
	Files func() (Files, error)
	// Spawn starts the worker; nil starts this program with the
	// arguments "worker", "listen" (as detect's spawnSelf does).
	Spawn func() (*detect.Process, error)
	// Log may be nil.
	Log func(level logger.Level, format string, args ...any)
}

// Local is the recorder's own hearing. It is a voice.Listener.
type Local struct {
	o Options
	t timing
}

var _ voice.Listener = (*Local)(nil)

// New returns the local hearing.
func New(o Options) *Local {
	return &Local{o: o, t: defaultTiming()}
}

// Name implements voice.Listener.
func (l *Local) Name() string { return localName }

// Supports says, in one plain sentence, why a format cannot be listened
// to; nil when it can.
func Supports(f voice.AudioFormat) error {
	return worker.CanDecode(f)
}

// spawnSelf starts this binary as `raikada worker listen`.
func spawnSelf() (*detect.Process, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, errors.New("the recorder cannot find its own program file: " + err.Error())
	}
	return detect.Command(exe, []string{"worker", "listen"}, nil)
}

func (l *Local) logf(level logger.Level, format string, args ...any) {
	if l.o.Log != nil {
		l.o.Log(level, format, args...)
	}
}

// Listen implements voice.Listener. It starts one worker for this
// hearing and returns; the worker loads its models in the background
// and voice.HeardReady says when it can hear.
func (l *Local) Listen(ctx context.Context, f voice.AudioFormat) (voice.Hearing, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := Supports(f); err != nil {
		return nil, err
	}
	if l.o.Files == nil {
		return nil, errors.New("The speech model is not installed.") //nolint:revive,staticcheck
	}
	files, err := l.o.Files()
	if err != nil {
		return nil, err
	}
	spawn := l.o.Spawn
	if spawn == nil {
		spawn = spawnSelf
	}
	proc, err := spawn()
	if err != nil {
		l.logf(logger.Warn, "the speech worker could not be started: %v", err)
		return nil, errors.New(sentenceNotStarted)
	}

	h := &hearing{
		l:       l,
		proc:    proc,
		heard:   make(chan voice.Heard, heardBuffer),
		closing: make(chan struct{}),
		done:    make(chan struct{}),
		wake:    make(chan struct{}, 1),
		muted:   true,
	}
	h.control = append(h.control, outgoing{t: proto.MsgConfig, v: proto.Config{
		Version:    proto.Version,
		RuntimeLib: files.RuntimeLib,
		Encoder:    files.Encoder,
		Decoder:    files.Decoder,
		Tokens:     files.Tokens,
		VAD:        files.VAD,
		Codec:      f.Codec,
		SampleRate: f.SampleRate,
		Channels:   f.Channels,
		CodecData:  f.Config,
	}})
	go h.run(ctx)
	return h, nil
}

// outgoing is one message that is not sound, on its way to the worker.
type outgoing struct {
	t proto.MsgType
	v any
}

// frame is one coded frame on its way to the worker.
type frame struct {
	data []byte
	at   time.Time
}

// message is one message of the worker.
type message struct {
	t proto.MsgType
	p []byte
}

// hearing is one worker and what goes in and out of it.
type hearing struct {
	l    *Local
	proc *detect.Process

	heard     chan voice.Heard
	closing   chan struct{} // closed by Close
	closeOnce sync.Once
	done      chan struct{} // closed when everything of the hearing has ended
	wake      chan struct{} // tells the writing goroutine there is something to write

	mu   sync.Mutex
	over bool
	// ready: the worker has loaded its models. Until then it reads
	// nothing, so no sound is queued for it.
	ready bool
	muted bool
	// turn counts the mutes and unmutes; the worker echoes it, so what
	// it reports about sound from before the last one can be told.
	turn uint32
	// control holds the messages that must not be lost, sound the
	// frames that may be.
	control []outgoing
	sound   []frame
	dropped int
	// writingSince is when the write to the worker now under way
	// began; zero when none is.
	writingSince time.Time
}

// Write implements voice.Hearing.
func (h *hearing) Write(data []byte, at time.Time) error {
	h.mu.Lock()
	if h.over {
		h.mu.Unlock()
		return errOver
	}
	if h.muted || !h.ready || len(data) == 0 {
		h.mu.Unlock()
		return nil
	}
	h.sound = append(h.sound, frame{data: append([]byte(nil), data...), at: at})
	// The oldest sound goes when the worker cannot keep up.
	for len(h.sound) > 1 &&
		(len(h.sound) > queueFrames || at.Sub(h.sound[0].at) > queueSpan) {
		h.sound[0] = frame{}
		h.sound = h.sound[1:]
		h.dropped++
	}
	h.mu.Unlock()
	h.poke()
	return nil
}

// Mute implements voice.Hearing.
func (h *hearing) Mute(on bool) {
	h.mu.Lock()
	if h.over {
		h.mu.Unlock()
		return
	}
	h.muted = on
	h.turn++
	// Sound from before is not heard after.
	h.sound = nil
	h.control = append(h.control, outgoing{t: proto.MsgMute, v: proto.Mute{On: on, Turn: h.turn}})
	h.mu.Unlock()
	h.poke()
}

// Heard implements voice.Hearing.
func (h *hearing) Heard() <-chan voice.Heard { return h.heard }

// Close implements voice.Hearing. It returns when the worker has gone.
func (h *hearing) Close() {
	h.closeOnce.Do(func() { close(h.closing) })
	<-h.done
}

func (h *hearing) poke() {
	select {
	case h.wake <- struct{}{}:
	default:
	}
}

// next takes the next thing to write: messages that are not sound
// first.
func (h *hearing) next() (outgoing, frame, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.control) > 0 {
		c := h.control[0]
		h.control = h.control[1:]
		h.writingSince = time.Now()
		return c, frame{}, true
	}
	if len(h.sound) > 0 {
		f := h.sound[0]
		h.sound[0] = frame{}
		h.sound = h.sound[1:]
		h.writingSince = time.Now()
		return outgoing{}, f, true
	}
	h.writingSince = time.Time{}
	return outgoing{}, frame{}, false
}

// write is the writing goroutine: it empties the queues into the
// worker until stop closes or the worker takes no more.
func (h *hearing) write(stop <-chan struct{}, failed chan<- error) {
	w := proto.NewWriter(h.proc.In)
	for {
		c, f, ok := h.next()
		if !ok {
			select {
			case <-h.wake:
				continue
			case <-stop:
				return
			}
		}
		var err error
		if c.t != 0 {
			err = w.JSON(c.t, c.v)
		} else {
			err = w.Audio(proto.Audio{At: f.at, Data: f.data})
		}
		if err != nil {
			failed <- err
			return
		}
		select {
		case <-stop:
			return
		default:
		}
	}
}

// stalled reports whether a write to the worker has been under way for
// longer than limit.
func (h *hearing) stalled(limit time.Duration) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return !h.writingSince.IsZero() && time.Since(h.writingSince) > limit
}

// tell hands one thing heard to whoever holds the conversation. It
// waits for room, but not once the hearing is being closed.
func (h *hearing) tell(ctx context.Context, v voice.Heard) {
	select {
	case h.heard <- v:
	case <-h.closing:
	case <-ctx.Done():
	}
}

// current reports whether something the worker says about a turn is
// about sound the conversation is listening to now.
func (h *hearing) current(turn uint32) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return !h.muted && turn == h.turn
}

// run is the hearing's life: it passes on what the worker says until
// the hearing is closed, its context ends or the worker fails, and then
// ends the worker and waits for it.
func (h *hearing) run(ctx context.Context) {
	defer close(h.done)
	t := h.l.t

	msgs := make(chan message, 16)
	readerDone := make(chan struct{})
	var readErr error
	stop := make(chan struct{})
	go func() {
		defer close(readerDone)
		defer close(msgs)
		rd := proto.NewReader(bufio.NewReaderSize(h.proc.Out, 16<<10))
		for {
			typ, p, err := rd.Next()
			if err != nil {
				readErr = err
				return
			}
			select {
			case msgs <- message{typ, append([]byte(nil), p...)}:
			case <-stop:
				// Keep reading to the end so the worker is never
				// blocked on its output while it is being stopped.
			}
		}
	}()
	writeFailed := make(chan error, 1)
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		h.write(stop, writeFailed)
	}()

	readyTimer := time.NewTimer(t.ready)
	defer readyTimer.Stop()
	tick := time.NewTicker(t.tick)
	defer tick.Stop()

	ready := false
	// failure is the sentence of a hearing that failed; "" when it was
	// closed.
	failure := ""
loop:
	for {
		select {
		case <-ctx.Done():
			break loop
		case <-h.closing:
			break loop

		case m, ok := <-msgs:
			if !ok {
				// The worker's output ended without a last word.
				failure = sentenceDied
				if readErr != nil && !errors.Is(readErr, io.EOF) {
					failure = sentenceUnreadable
				}
				break loop
			}
			switch m.t {
			case proto.MsgReady:
				var r proto.Ready
				if err := json.Unmarshal(m.p, &r); err != nil || r.Version != proto.Version {
					failure = sentenceVersion
					break loop
				}
				if !ready {
					ready = true
					readyTimer.Stop()
					h.mu.Lock()
					h.ready = true
					h.mu.Unlock()
					h.tell(ctx, voice.Heard{Kind: voice.HeardReady})
				}
			case proto.MsgSpeechStart:
				var s proto.SpeechStart
				if err := json.Unmarshal(m.p, &s); err != nil {
					failure = sentenceUnreadable
					break loop
				}
				if ready && h.current(s.Turn) {
					h.tell(ctx, voice.Heard{Kind: voice.HeardSpeechStart})
				}
			case proto.MsgFinal:
				var f proto.Final
				if err := json.Unmarshal(m.p, &f); err != nil {
					failure = sentenceUnreadable
					break loop
				}
				if ready && h.current(f.Turn) {
					h.tell(ctx, voice.Heard{
						Kind:    voice.HeardFinal,
						Text:    f.Text,
						Started: time.UnixMicro(f.Started),
						Ended:   time.UnixMicro(f.Ended),
					})
				}
			case proto.MsgFatal:
				var f proto.Fatal
				if err := json.Unmarshal(m.p, &f); err != nil || strings.TrimSpace(f.Error) == "" {
					failure = sentenceDied
				} else {
					failure = f.Error
				}
				break loop
			}

		case <-writeFailed:
			// The worker no longer takes input: it has ended or is
			// about to. What it said last, if anything, says more than
			// the write error, so the reader is left to find it.
			writeFailed = nil

		case <-readyTimer.C:
			if !ready {
				failure = sentenceNotReady
				break loop
			}

		case <-tick.C:
			if ready && h.stalled(t.stall) {
				failure = sentenceStalled
				break loop
			}
		}
	}

	// From here on nothing is taken in.
	h.mu.Lock()
	h.over = true
	h.sound, h.control = nil, nil
	dropped := h.dropped
	h.mu.Unlock()

	// A conversation has no use for a worker that is slow to leave: it
	// is killed, which also frees a write that was stuck.
	close(stop)
	h.proc.Kill()
	_ = h.proc.In.Close()
	<-readerDone
	<-writerDone
	err := h.proc.Wait()

	if said := strings.TrimSpace(h.proc.Stderr()); said != "" {
		h.l.logf(logger.Info, "the speech worker said: %s", said)
	}
	if dropped > 0 {
		h.l.logf(logger.Warn, "the speech worker could not keep up: %d frames of sound were dropped", dropped)
	}
	if failure != "" {
		h.l.logf(logger.Warn, "the hearing failed: %s (the worker ended: %v)", failure, err)
		h.tell(ctx, voice.Heard{Kind: voice.HeardFailed, Text: failure})
	}
	close(h.heard)
}
