package worker

import "github.com/bluenviron/mediamtx/internal/voice"

// SampleRate is the rate a Decoder gives sound at.
const SampleRate = sampleRate

// Decoder turns a camera's coded sound into 16 kHz, one channel,
// float32 between -1 and 1, for a hearing that does not run in the
// worker (a hosted one). It belongs to one goroutine.
type Decoder struct{ d *soundDecoder }

// NewDecoder opens a decoder for a format. Its error is one plain
// sentence.
func NewDecoder(f voice.AudioFormat) (*Decoder, error) {
	d, err := newSoundDecoder(f)
	if err != nil {
		return nil, err
	}
	return &Decoder{d: d}, nil
}

// Decode decodes one coded frame. The samples are valid until the next
// call; there may be none yet.
func (d *Decoder) Decode(data []byte) ([]float32, error) { return d.d.decode(data) }

// Close frees what the decoder held.
func (d *Decoder) Close() { d.d.free() }
