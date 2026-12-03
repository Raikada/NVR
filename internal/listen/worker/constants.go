package worker

import "time"

// Fixed values of the local hearing. They are not settings.
const (
	// sampleRate is the rate everything is heard at, in samples a second.
	sampleRate = 16000
	// vadWindow is one voice-activity step: 512 samples, 32 ms.
	vadWindow = 512
	// vadContext is the tail of the previous window put in front of the
	// next one.
	vadContext = 64
	// speechOn: a probability at or above it is speech.
	speechOn = 0.5
	// speechOff: a probability below it is silence. Between the two a
	// window counts as what the one before it was.
	speechOff = 0.35
	// minSpeech: shorter bursts are not an utterance.
	minSpeech = 250 * time.Millisecond
	// preRoll is the sound kept from before speech was noticed.
	preRoll = 320 * time.Millisecond
	// aheadSilence is the silence after which transcription starts
	// early, before it is known that the person has finished.
	aheadSilence = 320 * time.Millisecond
	// endSilence is the silence that ends the turn.
	endSilence = 700 * time.Millisecond
	// maxUtterance: a longer utterance is cut and transcribed.
	maxUtterance = 20 * time.Second
	// tokensPerSecond bounds what one utterance can become: the token
	// limit is the seconds of sound times this, rounded up.
	tokensPerSecond = 15
	// threads is the number of ONNX Runtime threads of each model.
	threads = 2
)

// Further fixed values.
const (
	// windowTime is how long one voice-activity window lasts.
	windowTime = time.Second * vadWindow / sampleRate
	// vadStateSize is the size of the voice-activity model's memory:
	// [2, 1, 128].
	vadStateSize = 2 * 1 * 128
	// minEncoderSamples: a shorter utterance is padded with silence to
	// this length (1 s) before the speech model hears it.
	minEncoderSamples = sampleRate
	// maxDecodeFailures in a row end the hearing.
	maxDecodeFailures = 50
	// The speech model's fixed token numbers.
	tokenStart = 1
	tokenEnd   = 2
)

// windowsFor is how many whole windows cover d: d rounded up to
// windows.
func windowsFor(d time.Duration) int {
	return int((d + windowTime - 1) / windowTime)
}

// tokenLimit is how many tokens an utterance of this many samples may
// become.
func tokenLimit(samples int) int {
	n := (samples*tokensPerSecond + sampleRate - 1) / sampleRate
	if n < 1 {
		n = 1
	}
	return n
}
