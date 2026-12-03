package worker

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"

	"github.com/asticode/go-astiav"

	"github.com/bluenviron/mediamtx/internal/voice"
)

// inputPadding is the zeroed space libav wants after the bytes of a
// packet (AV_INPUT_BUFFER_PADDING_SIZE).
const inputPadding = 64

// opusRate is the rate Opus is always decoded at.
const opusRate = 48000

// soundCodec maps a format's codec to libav's decoder.
func soundCodec(codec string) (astiav.CodecID, bool) {
	switch codec {
	case voice.CodecPCMU:
		return astiav.CodecIDPcmMulaw, true
	case voice.CodecPCMA:
		return astiav.CodecIDPcmAlaw, true
	case voice.CodecAAC:
		return astiav.CodecIDAac, true
	case voice.CodecOpus:
		return astiav.CodecIDOpus, true
	case voice.CodecLPCM:
		return astiav.CodecIDPcmS16Be, true
	}
	return 0, false
}

// CanDecode says, in one plain sentence, why the worker cannot decode a
// format; nil when it can. It opens nothing.
func CanDecode(f voice.AudioFormat) error {
	name := f.Codec
	if name == "" {
		name = "unknown"
	}
	id, ok := soundCodec(f.Codec)
	if !ok || astiav.FindDecoder(id) == nil {
		return fmt.Errorf("This camera's sound is in a format the recorder cannot listen to (%s).", name) //nolint:revive,staticcheck
	}
	if f.Codec == voice.CodecAAC {
		if len(f.Config) == 0 {
			return errors.New("This camera does not say how its sound is coded, so the recorder cannot listen to it.") //nolint:revive,staticcheck
		}
		return nil
	}
	if f.Channels != 1 && f.Channels != 2 {
		return fmt.Errorf("This camera's sound has %d channels, which the recorder cannot listen to.", f.Channels) //nolint:revive,staticcheck
	}
	if f.SampleRate < 8000 || f.SampleRate > 192000 {
		return fmt.Errorf("This camera's sound is sampled %d times a second, which the recorder cannot listen to.", f.SampleRate) //nolint:revive,staticcheck
	}
	return nil
}

// soundDecoder turns coded frames into sound the models take: 16 kHz,
// one channel, float32 between -1 and 1. It belongs to one goroutine.
type soundDecoder struct {
	dec   *astiav.CodecContext
	pkt   *astiav.Packet
	frame *astiav.Frame
	dst   *astiav.Frame
	swr   *astiav.SoftwareResampleContext
	buf   []byte
	out   []float32
}

func newSoundDecoder(f voice.AudioFormat) (*soundDecoder, error) {
	if err := CanDecode(f); err != nil {
		return nil, err
	}
	id, _ := soundCodec(f.Codec)
	codec := astiav.FindDecoder(id)
	dec := astiav.AllocCodecContext(codec)
	if dec == nil {
		return nil, errors.New("The recorder could not set up a decoder for the camera's sound.") //nolint:revive,staticcheck
	}
	layout := astiav.ChannelLayoutMono
	if f.Channels == 2 {
		layout = astiav.ChannelLayoutStereo
	}
	switch f.Codec {
	case voice.CodecAAC:
		// The configuration says the rate and the channels.
		if err := dec.SetExtraData(f.Config); err != nil {
			dec.Free()
			return nil, errors.New("The recorder could not set up a decoder for the camera's sound.") //nolint:revive,staticcheck
		}
	case voice.CodecOpus:
		dec.SetSampleRate(opusRate)
		dec.SetChannelLayout(layout)
	default:
		dec.SetSampleRate(f.SampleRate)
		dec.SetChannelLayout(layout)
	}
	dec.SetThreadCount(1)
	if err := dec.Open(codec, nil); err != nil {
		dec.Free()
		return nil, fmt.Errorf("The recorder could not open a decoder for the camera's sound (%s).", f.Codec) //nolint:revive,staticcheck
	}
	return &soundDecoder{
		dec:   dec,
		pkt:   astiav.AllocPacket(),
		frame: astiav.AllocFrame(),
		dst:   astiav.AllocFrame(),
	}, nil
}

// free releases everything libav holds.
func (d *soundDecoder) free() {
	if d.swr != nil {
		d.swr.Free()
		d.swr = nil
	}
	for _, f := range []*astiav.Frame{d.frame, d.dst} {
		if f != nil {
			f.Free()
		}
	}
	d.frame, d.dst = nil, nil
	if d.pkt != nil {
		d.pkt.Free()
		d.pkt = nil
	}
	if d.dec != nil {
		d.dec.Free()
		d.dec = nil
	}
}

// decode decodes one coded frame. The samples returned are valid until
// the next call; there may be none yet.
func (d *soundDecoder) decode(data []byte) ([]float32, error) {
	if len(data) == 0 {
		return nil, errors.New("an empty frame of sound was received")
	}
	// libav reads a little past the end of a packet, so the bytes are
	// handed over with zeroed padding that is not counted in the size.
	d.buf = append(d.buf[:0], data...)
	for i := 0; i < inputPadding; i++ {
		d.buf = append(d.buf, 0)
	}
	d.pkt.Unref()
	if err := d.pkt.FromData(d.buf); err != nil {
		return nil, fmt.Errorf("allocating a packet: %w", err)
	}
	d.pkt.SetSize(len(data))
	err := d.dec.SendPacket(d.pkt)
	d.pkt.Unref()
	if err != nil && !errors.Is(err, astiav.ErrEagain) {
		return nil, fmt.Errorf("decoding: %w", err)
	}

	d.out = d.out[:0]
	for {
		err := d.dec.ReceiveFrame(d.frame)
		if errors.Is(err, astiav.ErrEagain) || errors.Is(err, astiav.ErrEof) {
			return d.out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("decoding: %w", err)
		}
		err = d.resample()
		d.frame.Unref()
		if err != nil {
			return nil, err
		}
	}
}

// resample adds the decoded frame to out at 16 kHz, one channel.
func (d *soundDecoder) resample() error {
	if d.frame.NbSamples() <= 0 {
		return nil
	}
	convert := func() error {
		if d.swr == nil {
			d.swr = astiav.AllocSoftwareResampleContext()
			if d.swr == nil {
				return errors.New("allocating a resampler failed")
			}
		}
		d.dst.Unref()
		d.dst.SetChannelLayout(astiav.ChannelLayoutMono)
		d.dst.SetSampleRate(sampleRate)
		d.dst.SetSampleFormat(astiav.SampleFormatFlt)
		return d.swr.ConvertFrame(d.frame, d.dst)
	}
	if err := convert(); err != nil {
		// The sound changed its rate or channels on the way: start
		// again with a resampler made for what it is now.
		d.swr.Free()
		d.swr = nil
		if err = convert(); err != nil {
			return fmt.Errorf("resampling: %w", err)
		}
	}
	defer d.dst.Unref()
	n := d.dst.NbSamples()
	if n <= 0 {
		return nil
	}
	raw, err := d.dst.Data().Bytes(1)
	if err != nil {
		return fmt.Errorf("reading resampled sound: %w", err)
	}
	if len(raw) < 4*n {
		return errors.New("the resampled sound is cut short")
	}
	for i := 0; i < n; i++ {
		// Both processors the recorder is built for are little-endian.
		v := math.Float32frombits(binary.LittleEndian.Uint32(raw[4*i:]))
		// Two loud channels mixed into one can come out above full
		// scale; so can sound that was coded too loud.
		switch {
		case v > 1:
			v = 1
		case v < -1:
			v = -1
		case math.IsNaN(float64(v)):
			v = 0
		}
		d.out = append(d.out, v)
	}
	return nil
}
