// Package voice is the seam between a spoken conversation and whatever
// hears and speaks for it: listening is sound in, text out; saying is
// text in, sound out.
//
// The recorder's own hearing (internal/listen) and voice (internal/tts)
// are behind it today. A hosted voice service would be a second
// implementation of the same two interfaces.
package voice

import (
	"context"
	"time"
)

// AudioFormat describes the coded sound a camera's microphone sends.
type AudioFormat struct {
	Codec      string // one of the Codec* values
	SampleRate int    // of the coded sound, e.g. 8000
	Channels   int
	Config     []byte // CodecAAC: the AudioSpecificConfig; empty otherwise
}

// Codecs a camera's microphone may send.
const (
	CodecPCMU = "pcmu" // G.711 mu-law
	CodecPCMA = "pcma" // G.711 A-law
	CodecAAC  = "aac"  // MPEG-4 audio, one access unit per frame
	CodecOpus = "opus" // one packet per frame
	CodecLPCM = "lpcm" // 16-bit big-endian PCM
)

// HeardKind says what a Heard tells.
type HeardKind string

// Kinds of Heard.
const (
	HeardReady       HeardKind = "ready"        // it can hear now (sent once)
	HeardSpeechStart HeardKind = "speech_start" // someone started to speak
	HeardFinal       HeardKind = "final"        // they stopped; Text is what they said, "" when no words were made out
	HeardFailed      HeardKind = "failed"       // it cannot hear any more; Text is one plain sentence
)

// Heard is one thing a hearing tells whoever holds the conversation.
type Heard struct {
	Kind    HeardKind
	Text    string
	Started time.Time // HeardFinal: when the speech began and ended, on the clock the frames carried
	Ended   time.Time
}

// Listener turns a camera's sound into what was said. Deciding when a
// person started and stopped speaking is the Listener's own business,
// so that a hosted service can use its own way of doing it.
type Listener interface {
	// Listen opens one hearing for one conversation. It returns quickly:
	// loading goes on in the background and HeardReady says when it is done.
	Listen(ctx context.Context, f AudioFormat) (Hearing, error)
	// Name is a short name for audit entries, e.g. "moonshine-base-en".
	Name() string
}

// Hearing is one conversation's worth of listening.
type Hearing interface {
	// Write hands over one coded frame and the time it was captured. It
	// never blocks: when the hearing cannot keep up, sound is dropped. It
	// returns an error only once the hearing is over.
	Write(frame []byte, at time.Time) error
	// Mute(true): from now on sound is ignored and anything half heard is
	// thrown away. Mute(false): listening starts afresh. A hearing starts
	// muted.
	Mute(on bool)
	// Heard is closed when the hearing is over (Close, the context, or a
	// failure, in which case one HeardFailed comes first). Nothing is
	// delivered for sound that arrived while muted.
	Heard() <-chan Heard
	// Close ends the hearing and frees what it held. Safe to call twice.
	Close()
}

// Speaker turns one sentence into sound.
type Speaker interface {
	Synthesize(ctx context.Context, text string) (pcm []int16, rate int, err error)
	Name() string
}
