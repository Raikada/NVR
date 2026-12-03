package worker

import (
	"encoding/binary"
	"math"
	"strings"
	"testing"

	"github.com/asticode/go-astiav"

	"github.com/bluenviron/mediamtx/internal/listen/listentest"
	"github.com/bluenviron/mediamtx/internal/voice"
)

func rms(samples []float32) float64 {
	if len(samples) == 0 {
		return 0
	}
	var sum float64
	for _, s := range samples {
		sum += float64(s) * float64(s)
	}
	return math.Sqrt(sum / float64(len(samples)))
}

// decodeAll decodes frames one after another and returns all the sound.
func decodeAll(t *testing.T, f voice.AudioFormat, frames [][]byte) []float32 {
	t.Helper()
	d, err := newSoundDecoder(f)
	if err != nil {
		t.Fatal(err)
	}
	defer d.free()
	var all []float32
	for i, fr := range frames {
		out, err := d.decode(fr)
		if err != nil {
			t.Fatalf("frame %d: %v", i, err)
		}
		all = append(all, out...)
	}
	return all
}

// A 440 Hz tone coded as G.711 mu-law at 8 kHz comes out at 16 kHz,
// one channel, as long and as loud as it went in.
func TestMuLawToneIsDecodedTo16kMono(t *testing.T) {
	const amplitude = 0.5
	pcm := listentest.Tone(8000, 2, amplitude)
	frames := listentest.Frames(listentest.MuLaw(pcm), 160) // 20 ms each
	if len(frames) != 100 {
		t.Fatalf("%d frames", len(frames))
	}
	got := decodeAll(t, voice.AudioFormat{Codec: voice.CodecPCMU, SampleRate: 8000, Channels: 1}, frames)

	// Twice the samples, less what the resampler still holds back.
	if len(got) < 2*len(pcm)-200 || len(got) > 2*len(pcm) {
		t.Fatalf("%d samples came out of %d, want about %d", len(got), len(pcm), 2*len(pcm))
	}
	for i, s := range got {
		if s < -1 || s > 1 || math.IsNaN(float64(s)) {
			t.Fatalf("sample %d is %v, outside -1..1", i, s)
		}
	}
	// A sine of this height has this energy.
	want := amplitude / math.Sqrt2
	if e := rms(got[1000:]); math.Abs(e-want) > 0.03 {
		t.Fatalf("the energy is %.3f, want about %.3f", e, want)
	}
	// And it is still 440 Hz at the new rate: 880 crossings of zero a
	// second.
	crossings := 0
	body := got[1000:17000]
	for i := 1; i < len(body); i++ {
		if (body[i-1] < 0) != (body[i] < 0) {
			crossings++
		}
	}
	if crossings < 870 || crossings > 890 {
		t.Fatalf("%d zero crossings in a second, want about 880", crossings)
	}
}

// 16-bit big-endian PCM in two channels at 48 kHz: the other codec
// that can be made without an encoder.
func TestStereoLPCMIsDecodedTo16kMono(t *testing.T) {
	pcm := listentest.Tone(48000, 1, 0.25)
	raw := make([]byte, 0, 4*len(pcm))
	for _, s := range pcm {
		raw = binary.BigEndian.AppendUint16(raw, uint16(s))
		raw = binary.BigEndian.AppendUint16(raw, uint16(s))
	}
	got := decodeAll(t, voice.AudioFormat{Codec: voice.CodecLPCM, SampleRate: 48000, Channels: 2},
		listentest.Frames(raw, 4*960))
	if len(got) < 16000-200 || len(got) > 16000 {
		t.Fatalf("%d samples came out, want about 16000", len(got))
	}
	// Two channels become one by adding them and dividing by the root
	// of two, so the same tone on both comes out that much louder:
	// 0.25 x 1.41 high, which is an energy of 0.25.
	if e := rms(got[1000:]); math.Abs(e-0.25) > 0.02 {
		t.Fatalf("the energy is %.3f, want about 0.250", e)
	}
	for i, s := range got {
		if s < -1 || s > 1 {
			t.Fatalf("sample %d is %v, outside -1..1", i, s)
		}
	}
}

func TestCanDecode(t *testing.T) {
	good := []voice.AudioFormat{
		{Codec: voice.CodecPCMU, SampleRate: 8000, Channels: 1},
		{Codec: voice.CodecPCMA, SampleRate: 8000, Channels: 1},
		{Codec: voice.CodecPCMA, SampleRate: 16000, Channels: 2},
		{Codec: voice.CodecLPCM, SampleRate: 44100, Channels: 2},
		{Codec: voice.CodecOpus, SampleRate: 48000, Channels: 2},
		{Codec: voice.CodecAAC, SampleRate: 16000, Channels: 1, Config: []byte{0x14, 0x08}},
	}
	for _, f := range good {
		if err := CanDecode(f); err != nil {
			t.Errorf("%+v: %v", f, err)
		}
		// Each of them opens, too: this build has the decoder.
		d, err := newSoundDecoder(f)
		if err != nil {
			t.Errorf("%+v does not open: %v", f, err)
			continue
		}
		d.free()
	}

	bad := []struct {
		f    voice.AudioFormat
		want string
	}{
		{voice.AudioFormat{Codec: "g726", SampleRate: 8000, Channels: 1},
			"This camera's sound is in a format the recorder cannot listen to (g726)."},
		{voice.AudioFormat{}, "This camera's sound is in a format the recorder cannot listen to (unknown)."},
		{voice.AudioFormat{Codec: voice.CodecAAC, SampleRate: 16000, Channels: 1},
			"This camera does not say how its sound is coded, so the recorder cannot listen to it."},
		{voice.AudioFormat{Codec: voice.CodecPCMU, SampleRate: 8000, Channels: 6},
			"This camera's sound has 6 channels, which the recorder cannot listen to."},
		{voice.AudioFormat{Codec: voice.CodecPCMU, SampleRate: 8000},
			"This camera's sound has 0 channels, which the recorder cannot listen to."},
		{voice.AudioFormat{Codec: voice.CodecLPCM, SampleRate: 100, Channels: 1},
			"This camera's sound is sampled 100 times a second, which the recorder cannot listen to."},
	}
	for _, c := range bad {
		err := CanDecode(c.f)
		if err == nil || err.Error() != c.want {
			t.Errorf("%+v: %v, want %q", c.f, err, c.want)
		}
		if _, err := newSoundDecoder(c.f); err == nil {
			t.Errorf("%+v opened", c.f)
		}
	}
}

// A frame that is not sound is an error, and the decoder goes on with
// the next one.
func TestDecoderGoesOnAfterABadFrame(t *testing.T) {
	// libav would write a line for every bad frame.
	astiav.SetLogLevel(astiav.LogLevelFatal)
	d, err := newSoundDecoder(voice.AudioFormat{Codec: voice.CodecAAC, SampleRate: 16000, Channels: 1, Config: []byte{0x14, 0x08}})
	if err != nil {
		t.Fatal(err)
	}
	defer d.free()
	if _, err := d.decode(nil); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Fatalf("an empty frame: %v", err)
	}
	failures := 0
	for i := 0; i < 5; i++ {
		if _, err := d.decode([]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}); err != nil {
			failures++
		}
	}
	if failures == 0 {
		t.Fatal("noise was decoded as AAC without a single error")
	}
}
