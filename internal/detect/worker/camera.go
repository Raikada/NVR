package worker

import (
	"errors"
	"fmt"
	"time"

	"github.com/asticode/go-astiav"

	"github.com/bluenviron/mediamtx/internal/detect/motion"
	"github.com/bluenviron/mediamtx/internal/detect/proto"
)

// inputPadding is the zeroed space libav wants after the bytes of a
// packet (AV_INPUT_BUFFER_PADDING_SIZE).
const inputPadding = 64

// codecFor maps the protocol's codec names to libav decoders.
func codecFor(name string) (*astiav.Codec, error) {
	var id astiav.CodecID
	switch name {
	case "h264":
		id = astiav.CodecIDH264
	case "h265":
		id = astiav.CodecIDHevc
	case "mpeg4":
		id = astiav.CodecIDMpeg4
	default:
		return nil, fmt.Errorf("the worker does not decode %q video", name)
	}
	c := astiav.FindDecoder(id)
	if c == nil {
		return nil, fmt.Errorf("this build has no %s decoder", name)
	}
	return c, nil
}

// camera is one camera's decoder, scaler and motion gate. Everything
// here belongs to the goroutine that reads the recorder's messages;
// what the detector's goroutine shares is in camQueue.
type camera struct {
	id     uint16
	codec  *astiav.Codec
	sparse bool

	dec   *astiav.CodecContext
	pkt   *astiav.Packet
	frame *astiav.Frame
	buf   []byte
	// waitKey: units are ignored until one that can be decoded on its
	// own, at the start and after an error.
	waitKey bool
	// lastErr is when a decoding error was last reported (by the clock).
	lastErr time.Time

	sws    *astiav.SoftwareScaleContext
	dst    *astiav.Frame
	srcW   int
	srcH   int
	srcFmt astiav.PixelFormat
	lb     letterbox

	gate *motion.Gate
	grey []byte
	// examined: a picture of this camera has been examined; lastExam
	// is that picture's time.
	examined bool
	lastExam time.Time
	// lastInfer is the time of the last picture given to the detector.
	lastInfer time.Time

	q *camQueue
}

func newCamera(o proto.Open) (*camera, error) {
	codec, err := codecFor(o.Codec)
	if err != nil {
		return nil, err
	}
	return &camera{
		id:      o.Cam,
		codec:   codec,
		sparse:  o.Sparse,
		pkt:     astiav.AllocPacket(),
		frame:   astiav.AllocFrame(),
		waitKey: true,
		gate:    motion.New(),
		q:       &camQueue{},
	}, nil
}

// free releases everything libav holds for the camera.
func (c *camera) free() {
	c.freeDecoder()
	c.freeScaler()
	if c.pkt != nil {
		c.pkt.Free()
		c.pkt = nil
	}
	if c.frame != nil {
		c.frame.Free()
		c.frame = nil
	}
}

func (c *camera) freeDecoder() {
	if c.dec != nil {
		c.dec.Free()
		c.dec = nil
	}
}

func (c *camera) freeScaler() {
	if c.sws != nil {
		c.sws.Free()
		c.sws = nil
	}
	if c.dst != nil {
		c.dst.Free()
		c.dst = nil
	}
}

func (c *camera) openDecoder() error {
	dec := astiav.AllocCodecContext(c.codec)
	if dec == nil {
		return errors.New("allocating a decoder failed")
	}
	// One thread: the detector has the processor threads, and frame
	// threads would hold pictures back.
	dec.SetThreadCount(1)
	// Pictures come out as soon as they are decoded.
	dec.SetFlags(dec.Flags().Add(astiav.CodecContextFlagLowDelay))
	if err := dec.Open(c.codec, nil); err != nil {
		dec.Free()
		return fmt.Errorf("opening the decoder: %w", err)
	}
	c.dec = dec
	return nil
}

// decode feeds one unit to the decoder and hands every picture that
// comes out to fn with its time. Units are ignored until the first
// one that can be decoded on its own. After an error the caller calls
// failed.
func (c *camera) decode(u proto.Unit, fn func(f *astiav.Frame, at time.Time)) error {
	if c.waitKey {
		if !u.Key {
			return nil
		}
		c.waitKey = false
	}
	if len(u.Data) == 0 {
		return errors.New("an empty video unit was received")
	}
	if c.dec == nil {
		if err := c.openDecoder(); err != nil {
			return err
		}
	}

	// libav reads a little past the end of a packet, so the bytes are
	// handed over with zeroed padding that is not counted in the size.
	c.buf = append(c.buf[:0], u.Data...)
	for i := 0; i < inputPadding; i++ {
		c.buf = append(c.buf, 0)
	}
	c.pkt.Unref()
	if err := c.pkt.FromData(c.buf); err != nil {
		return fmt.Errorf("allocating a packet: %w", err)
	}
	c.pkt.SetSize(len(u.Data))
	at := u.At.UnixMicro()
	c.pkt.SetPts(at)
	c.pkt.SetDts(at)
	if u.Key {
		c.pkt.SetFlags(c.pkt.Flags().Add(astiav.PacketFlagKey))
	}
	err := c.dec.SendPacket(c.pkt)
	c.pkt.Unref()
	if err != nil && !errors.Is(err, astiav.ErrEagain) {
		return fmt.Errorf("decoding: %w", err)
	}
	got, err := c.receive(u.At, fn)
	if err != nil {
		return err
	}

	if c.sparse {
		// Only keyframes arrive, seconds apart: take the picture out
		// now instead of when the next one pushes it out, and start
		// the next keyframe with a decoder that remembers nothing.
		if !got {
			if err := c.dec.SendPacket(nil); err == nil {
				if _, err := c.receive(u.At, fn); err != nil {
					c.freeDecoder()
					return err
				}
			}
		}
		c.freeDecoder()
	}
	return nil
}

// receive takes the pictures the decoder has ready.
func (c *camera) receive(unitAt time.Time, fn func(f *astiav.Frame, at time.Time)) (bool, error) {
	got := false
	for {
		err := c.dec.ReceiveFrame(c.frame)
		if errors.Is(err, astiav.ErrEagain) || errors.Is(err, astiav.ErrEof) {
			return got, nil
		}
		if err != nil {
			return got, fmt.Errorf("decoding: %w", err)
		}
		at := unitAt
		if pts := c.frame.Pts(); pts != astiav.NoPtsValue {
			at = time.UnixMicro(pts)
		}
		got = true
		fn(c.frame, at)
		c.frame.Unref()
	}
}

// failed puts the camera back to waiting for a unit that can be
// decoded on its own, with a new decoder and a new background.
func (c *camera) failed() {
	c.freeDecoder()
	c.waitKey = true
	c.gate.Reset()
}

// scale returns the picture as packed RGB (3 bytes a pixel, no row
// padding), scaled to fit the model's input with its shape kept. The
// bytes are a new slice the caller may keep.
func (c *camera) scale(f *astiav.Frame, inW, inH int) ([]byte, letterbox, error) {
	w, h := f.Width(), f.Height()
	if w <= 0 || h <= 0 {
		return nil, letterbox{}, fmt.Errorf("the decoded picture has size %dx%d", w, h)
	}
	if c.sws == nil || w != c.srcW || h != c.srcH || f.PixelFormat() != c.srcFmt {
		c.freeScaler()
		lb := fit(w, h, inW, inH)
		sws, err := astiav.CreateSoftwareScaleContext(
			w, h, f.PixelFormat(),
			lb.w, lb.h, astiav.PixelFormatRgb24,
			astiav.NewSoftwareScaleContextFlags(astiav.SoftwareScaleContextFlagBilinear),
		)
		if err != nil {
			return nil, letterbox{}, fmt.Errorf("making a scaler: %w", err)
		}
		dst := astiav.AllocFrame()
		dst.SetWidth(lb.w)
		dst.SetHeight(lb.h)
		dst.SetPixelFormat(astiav.PixelFormatRgb24)
		if err := dst.AllocBuffer(1); err != nil {
			sws.Free()
			dst.Free()
			return nil, letterbox{}, fmt.Errorf("allocating a picture: %w", err)
		}
		c.sws, c.dst = sws, dst
		c.srcW, c.srcH, c.srcFmt = w, h, f.PixelFormat()
		c.lb = lb
		// A picture of another size is another scene to the gate.
		c.gate.Reset()
	}
	if err := c.sws.ScaleFrame(f, c.dst); err != nil {
		return nil, letterbox{}, fmt.Errorf("scaling a picture: %w", err)
	}
	rgb, err := c.dst.Data().Bytes(1)
	if err != nil {
		return nil, letterbox{}, fmt.Errorf("reading a picture: %w", err)
	}
	if len(rgb) < c.lb.w*c.lb.h*3 {
		return nil, letterbox{}, errors.New("the scaled picture is cut short")
	}
	return rgb, c.lb, nil
}
