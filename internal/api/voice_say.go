// Package api: saying a reply through a camera's loudspeaker while it
// is still being written.
//
// The model's text arrives in small pieces. A splitter cuts it into
// sentences; each finished sentence is turned into speech and played
// while the next is still arriving. Speech for sentence n+1 is made
// while sentence n plays, and sentences are played in the order they
// were written.
package api //nolint:revive

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/bluenviron/mediamtx/internal/camvendor"
	"github.com/bluenviron/mediamtx/internal/logger"
	"github.com/bluenviron/mediamtx/internal/tts"
)

// voiceSplitter cuts streamed text into sentences. A sentence ends at
// ".", "!" or "?" followed by white space, or where flush is called.
// voiceEndMark is taken out wherever it stands. Each sentence is made
// sayable with tts.Clean; one that cleans to nothing is skipped. After
// voiceReplySentences sentences the rest is dropped.
type voiceSplitter struct {
	// emit is given each sentence, ready to say.
	emit func(sentence string)
	buf  string
	// emitted counts the sentences given to emit.
	emitted int
	// ended: the text carried voiceEndMark.
	ended bool
}

// write adds a piece of text and emits the sentences it completes.
func (s *voiceSplitter) write(delta string) {
	s.buf += delta
	s.unmark()
	for {
		end := voiceSentenceEnd(s.buf)
		if end < 0 {
			return
		}
		sentence := s.buf[:end]
		s.buf = s.buf[end:]
		s.out(sentence)
	}
}

// flush ends the text so far: what is waiting is a sentence.
func (s *voiceSplitter) flush() {
	s.unmark()
	// A mark the model did not finish writing is not said either.
	for n := len(voiceEndMark) - 1; n >= 2; n-- {
		if strings.HasSuffix(strings.TrimRightFunc(s.buf, unicode.IsSpace), voiceEndMark[:n]) {
			s.buf = strings.TrimSuffix(strings.TrimRightFunc(s.buf, unicode.IsSpace), voiceEndMark[:n])
			break
		}
	}
	rest := s.buf
	s.buf = ""
	s.out(rest)
}

func (s *voiceSplitter) unmark() {
	if strings.Contains(s.buf, voiceEndMark) {
		s.ended = true
		s.buf = strings.ReplaceAll(s.buf, voiceEndMark, " ")
	}
}

func (s *voiceSplitter) out(sentence string) {
	if s.emitted >= voiceReplySentences {
		return
	}
	clean, err := tts.Clean(sentence, voiceSentenceChars)
	if err != nil {
		return
	}
	s.emitted++
	s.emit(clean)
}

// voiceSentenceEnd returns where the first finished sentence of text
// ends (just after its end mark), or -1 when none is finished yet. An
// end mark at the very end of the text is not one yet: the white space
// that proves it may still be coming.
func voiceSentenceEnd(text string) int {
	for i := 0; i < len(text); i++ {
		switch text[i] {
		case '.', '!', '?':
			if i+1 >= len(text) {
				return -1
			}
			if r, _ := utf8.DecodeRuneInString(text[i+1:]); unicode.IsSpace(r) {
				return i + 1
			}
		}
	}
	return -1
}

// errVoiceLoudspeaker: the loudspeaker failed, was opened again and
// failed again.
var errVoiceLoudspeaker = errors.New("the camera's loudspeaker failed twice")

// errVoiceSynthesis: two sentences in a row could not be made into speech.
var errVoiceSynthesis = errors.New("the voice failed twice in a row")

// voiceClip is one sentence as speech.
type voiceClip struct {
	text string
	pcm  []int16
	rate int
	err  error
}

// voiceOpened is the answer of opening the loudspeaker.
type voiceOpened struct {
	sess camvendor.TalkSession
	rate int
	err  error
}

// voiceReply says the sentences of one reply. say hands it a sentence
// and never blocks; finish waits until everything was played.
type voiceReply struct {
	c   *voiceConv
	ctx context.Context
	// texts are the sentences to say, clips the same as speech.
	texts chan string
	clips chan voiceClip
	// abort is closed when nothing more will be played.
	abort chan struct{}
	done  chan struct{}

	// What follows belongs to the playing goroutine until done is closed.

	said   []string
	played time.Duration
	err    error
}

// startReply opens the loudspeaker, in the background, and gets ready
// to say what say is given. The loudspeaker is held only for the reply:
// some cameras quieten their microphone while it is open.
func (c *voiceConv) startReply(ctx context.Context) *voiceReply {
	r := &voiceReply{
		c: c, ctx: ctx,
		// A reply has at most voiceReplySentences sentences, so say
		// never waits.
		texts: make(chan string, voiceReplySentences),
		clips: make(chan voiceClip, 1),
		abort: make(chan struct{}),
		done:  make(chan struct{}),
	}
	opened := make(chan voiceOpened, 1)
	go func() { opened <- c.openLoudspeaker(ctx) }()
	go r.synthesize()
	go r.play(opened)
	return r
}

// say hands over one sentence.
func (r *voiceReply) say(sentence string) {
	select {
	case r.texts <- sentence:
	default:
		// More than a reply may hold: dropped.
	}
}

// finish says that no more sentences come, waits until the last one was
// played and the loudspeaker is closed, and returns what was said.
func (r *voiceReply) finish() (said []string, played time.Duration, err error) {
	close(r.texts)
	<-r.done
	return r.said, r.played, r.err
}

// synthesize turns sentences into speech, one ahead of the playing.
func (r *voiceReply) synthesize() {
	defer close(r.clips)
	for text := range r.texts {
		select {
		case <-r.abort:
			continue
		default:
		}
		sctx, cancel := context.WithTimeout(r.ctx, guardSpeakSynthTimeout)
		pcm, rate, err := r.c.means.speaker.Synthesize(sctx, text)
		cancel()
		if err == nil && (len(pcm) == 0 || rate <= 0) {
			err = errors.New("the speech engine produced no audio")
		}
		if err == nil {
			if most := rate * guardSpeakMaxSeconds; len(pcm) > most {
				pcm = pcm[:most]
			}
		}
		select {
		case r.clips <- voiceClip{text: text, pcm: pcm, rate: rate, err: err}:
		case <-r.abort:
		}
	}
}

// play sends the speech to the loudspeaker, in order. A send that fails
// has the loudspeaker opened again, once, and the sentence said again;
// a second failure ends the reply.
func (r *voiceReply) play(opened <-chan voiceOpened) {
	c := r.c
	a := c.a
	first := <-opened
	sess, rate, openErr := first.sess, first.rate, first.err
	defer func() {
		if sess != nil {
			sess.Close()
		}
		close(r.done)
	}()
	fail := func(err error) {
		if r.err == nil {
			r.err = err
			close(r.abort)
		}
	}
	for clip := range r.clips {
		if r.err != nil || r.ctx.Err() != nil {
			continue
		}
		if clip.err != nil {
			c.synthFails++
			a.Log(logger.Warn, "conversation: a sentence could not be turned into speech and was skipped: %v", clip.err)
			if c.synthFails >= 2 {
				fail(errVoiceSynthesis)
			}
			continue
		}
		c.synthFails = 0
		sentenceSaid := false
		for attempt := 0; attempt < 2 && !sentenceSaid && r.ctx.Err() == nil; attempt++ {
			if sess == nil && openErr == nil {
				again := c.openLoudspeaker(r.ctx)
				sess, rate, openErr = again.sess, again.rate, again.err
			}
			if openErr != nil {
				// Talker errors are safe to log by contract.
				a.Log(logger.Warn, "conversation: the loudspeaker of camera %s could not be opened: %v", c.cameraID, openErr)
				openErr = nil
				continue
			}
			audio := speakBytes(tts.Resample(clip.pcm, clip.rate, rate), rate)
			sent, err := a.speakSend(r.ctx, sess, audio, rate)
			lead := 2 * int(int64(rate)*int64(guardSpeakLeadIn)/int64(time.Second))
			if err == nil {
				r.played += pcmDuration(sent, rate)
				sentenceSaid = true
				break
			}
			if r.ctx.Err() != nil {
				// Cut by a person or by the recorder stopping. What was
				// heard of it is still part of what was said.
				if sent > lead {
					r.played += pcmDuration(sent, rate)
					r.said = append(r.said, clip.text)
				}
				break
			}
			a.Log(logger.Warn, "conversation: the loudspeaker of camera %s closed while speaking", c.cameraID)
			sess.Close()
			sess = nil
			// Whatever was believed about this camera was wrong: ask again.
			a.talk.forget(c.cameraID)
		}
		switch {
		case sentenceSaid:
			r.said = append(r.said, clip.text)
		case r.ctx.Err() == nil:
			fail(errVoiceLoudspeaker)
		}
	}
}

// openLoudspeaker opens the camera's loudspeaker for one reply. The
// camera is held only while it opens, as speak does.
func (c *voiceConv) openLoudspeaker(ctx context.Context) voiceOpened {
	a := c.a
	unlock := a.guard().lock(c.cameraID)
	octx, cancel := context.WithTimeout(ctx, talkOpenTimeout)
	sess, err := c.means.talker.OpenTalk(octx, c.means.cam)
	cancel()
	unlock()
	if err != nil {
		return voiceOpened{err: err}
	}
	rate := sess.Info().SampleRate
	if rate <= 0 {
		rate = guardSpeakDefaultRate
	}
	return voiceOpened{sess: sess, rate: rate}
}
