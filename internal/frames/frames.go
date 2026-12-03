// Package frames decodes still frames out of recorded segments with
// the in-binary libav libraries: frames at requested times, keyframe
// sweeps, and contact sheets.
//
// It only reads segment files. Time inside a segment is segment-local
// (the first sample is at zero), so a frame's wall-clock time is the
// segment's start plus its presentation time.
//
// Decoding is kept to the group of pictures around each requested
// time: packets are read in order and buffered from the last keyframe,
// and the decoder runs only once a packet at or past the wanted time
// arrives. A seek ahead is tried when the next wanted time is far
// away; where the container cannot seek (fragmented MP4 without an
// index) reading simply continues, which is slower but gives the same
// frames.
package frames

import (
	"context"
	"errors"
	"fmt"
	"image"
	"sort"
	"time"

	"github.com/asticode/go-astiav"
)

// Limits that hold whatever a caller asks for.
const (
	// MaxFrames is the most frames one call returns.
	MaxFrames = 120
	// MaxWidth is the widest frame returned.
	MaxWidth = 3840
	// DefaultWidth is used when no width is asked for.
	DefaultWidth = 640
)

// seekAhead is how far ahead the next wanted time must be before a
// seek is tried instead of reading on.
var seekAhead = 4 * time.Second

// tailTolerance is how far past the last frame of a segment a
// requested time may be and still get that last frame.
const tailTolerance = time.Second

// Mode selects which frames are returned.
type Mode string

const (
	// ModeExact returns the first frame at or after each wanted time.
	ModeExact Mode = "exact"
	// ModeKeyframes returns keyframes only and decodes nothing else.
	ModeKeyframes Mode = "keyframes"
)

// Segment is one recorded file and the wall-clock time of its start.
type Segment struct {
	Path  string
	Start time.Time
}

// Rect is a region of the picture in fractions of its width and
// height, origin top left.
type Rect struct {
	X, Y, W, H float64
}

// Valid reports whether the region lies inside the picture and is
// not empty.
func (r Rect) Valid() bool {
	return r.W > 0 && r.H > 0 && r.X >= 0 && r.Y >= 0 && r.X+r.W <= 1.0000001 && r.Y+r.H <= 1.0000001
}

// Request says which frames to decode.
type Request struct {
	// Segments are the recorded files that may hold the range, in
	// time order.
	Segments []Segment
	// From and To bound the range. To is exclusive.
	From, To time.Time
	// Times are the wanted times (ModeExact). When empty, times are
	// From, From+Every, ... up to To.
	Times []time.Time
	// Every is the spacing between frames. In ModeKeyframes it is the
	// least spacing between keyframes returned; zero returns every
	// keyframe.
	Every time.Duration
	Mode  Mode
	// Max caps the number of frames; zero or more than MaxFrames
	// means MaxFrames.
	Max int
	// Width is the width of the returned picture in pixels. It is
	// never more than the source allows. Zero means DefaultWidth.
	Width int
	// Crop, when set, returns only that region. Width then applies to
	// the region, so a crop is a zoom up to the source resolution.
	Crop *Rect
}

// Frame is one decoded picture.
type Frame struct {
	// At is the wall-clock time of the picture.
	At time.Time
	// Keyframe is true when the picture is a keyframe.
	Keyframe bool
	Image    *image.RGBA
}

// ErrBadRequest marks a request that cannot be served as asked.
var ErrBadRequest = errors.New("invalid frame request")

// Extract decodes the frames the request asks for, in time order.
// A time with no footage yields no frame; that is not an error.
func Extract(ctx context.Context, req Request) ([]Frame, error) {
	if !req.To.After(req.From) {
		return nil, fmt.Errorf("%w: the range is empty", ErrBadRequest)
	}
	if req.Crop != nil && !req.Crop.Valid() {
		return nil, fmt.Errorf("%w: the crop region is outside the picture", ErrBadRequest)
	}
	if req.Every < 0 {
		return nil, fmt.Errorf("%w: the spacing is negative", ErrBadRequest)
	}
	limit := req.Max
	if limit <= 0 || limit > MaxFrames {
		limit = MaxFrames
	}
	width := req.Width
	if width <= 0 {
		width = DefaultWidth
	}
	if width > MaxWidth {
		width = MaxWidth
	}

	mode := req.Mode
	if mode == "" {
		mode = ModeExact
	}

	var times []time.Time
	switch mode {
	case ModeExact:
		times = append(times, req.Times...)
		if len(times) == 0 {
			if req.Every <= 0 {
				return nil, fmt.Errorf("%w: give times or a spacing", ErrBadRequest)
			}
			for t := req.From; t.Before(req.To) && len(times) < limit; t = t.Add(req.Every) {
				times = append(times, t)
			}
		}
		sort.Slice(times, func(i, j int) bool { return times[i].Before(times[j]) })
		kept := times[:0]
		for _, t := range times {
			if t.Before(req.From) || !t.Before(req.To) {
				continue
			}
			kept = append(kept, t)
		}
		times = kept
		if len(times) > limit {
			times = times[:limit]
		}
	case ModeKeyframes:
	default:
		return nil, fmt.Errorf("%w: unknown mode %q", ErrBadRequest, mode)
	}

	segs := append([]Segment(nil), req.Segments...)
	sort.Slice(segs, func(i, j int) bool { return segs[i].Start.Before(segs[j].Start) })

	conv := &converter{width: width, crop: req.Crop}
	defer conv.free()

	var out []Frame
	nextKey := req.From
	for i, seg := range segs {
		if len(out) >= limit {
			break
		}
		if err := ctx.Err(); err != nil {
			return out, err
		}
		if !seg.Start.Before(req.To) {
			break
		}
		// A segment's footage ends where the next one starts.
		end := req.To
		if i+1 < len(segs) && segs[i+1].Start.Before(end) {
			end = segs[i+1].Start
		}
		if !end.After(req.From) {
			continue
		}

		emit := func(f *astiav.Frame, at time.Time, key bool) error {
			img, err := conv.convert(f)
			if err != nil {
				return err
			}
			out = append(out, Frame{At: at, Keyframe: key, Image: img})
			return nil
		}

		var err error
		if mode == ModeKeyframes {
			from := req.From
			if nextKey.After(from) {
				from = nextKey
			}
			var last time.Time
			last, err = sweepKeyframes(ctx, seg, from, end, req.Every, limit-len(out), emit)
			if !last.IsZero() {
				nextKey = last.Add(req.Every)
			}
		} else {
			var mine []time.Time
			for _, t := range times {
				if !t.Before(seg.Start) && t.Before(end) {
					mine = append(mine, t)
				}
			}
			// A time before the first segment in range belongs to no
			// footage; times in this segment's span are served from it.
			if len(mine) == 0 {
				continue
			}
			err = framesAt(ctx, seg, mine, emit)
		}
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return out, err
			}
			// One unreadable segment (still being written, cut short by
			// a power loss) does not void the rest of the range.
			continue
		}
	}
	return out, nil
}

// input is an open segment with its video stream and a decoder.
type input struct {
	fc     *astiav.FormatContext
	stream *astiav.Stream
	codec  *astiav.Codec
	dec    *astiav.CodecContext
	pkt    *astiav.Packet
	frame  *astiav.Frame
	tb     float64
}

func openInput(path string) (*input, error) {
	fc := astiav.AllocFormatContext()
	if fc == nil {
		return nil, errors.New("allocating format context failed")
	}
	if err := fc.OpenInput(path, nil, nil); err != nil {
		fc.Free()
		return nil, fmt.Errorf("opening segment: %w", err)
	}
	in := &input{fc: fc}
	if err := fc.FindStreamInfo(nil); err != nil {
		in.close()
		return nil, fmt.Errorf("reading stream info: %w", err)
	}
	for _, s := range fc.Streams() {
		if s.CodecParameters().MediaType() == astiav.MediaTypeVideo {
			in.stream = s
			break
		}
	}
	if in.stream == nil {
		in.close()
		return nil, errors.New("segment has no video stream")
	}
	in.codec = astiav.FindDecoder(in.stream.CodecParameters().CodecID())
	if in.codec == nil {
		in.close()
		return nil, errors.New("no decoder for the segment's video codec")
	}
	in.tb = in.stream.TimeBase().Float64()
	if in.tb <= 0 {
		in.close()
		return nil, errors.New("segment has no usable time base")
	}
	in.pkt = astiav.AllocPacket()
	in.frame = astiav.AllocFrame()
	return in, nil
}

func (in *input) close() {
	if in.dec != nil {
		in.dec.Free()
		in.dec = nil
	}
	if in.pkt != nil {
		in.pkt.Free()
	}
	if in.frame != nil {
		in.frame.Free()
	}
	if in.fc != nil {
		in.fc.CloseInput()
		in.fc.Free()
		in.fc = nil
	}
}

// resetDecoder gives a decoder with no state, as needed before
// feeding it a group of pictures from its keyframe.
func (in *input) resetDecoder() error {
	if in.dec != nil {
		in.dec.Free()
		in.dec = nil
	}
	dec := astiav.AllocCodecContext(in.codec)
	if dec == nil {
		return errors.New("allocating decoder failed")
	}
	if err := in.stream.CodecParameters().ToCodecContext(dec); err != nil {
		dec.Free()
		return fmt.Errorf("configuring decoder: %w", err)
	}
	if err := dec.Open(in.codec, nil); err != nil {
		dec.Free()
		return fmt.Errorf("opening decoder: %w", err)
	}
	in.dec = dec
	return nil
}

// offset converts a stream timestamp to time since the segment start.
func (in *input) offset(ts int64) time.Duration {
	if ts == astiav.NoPtsValue {
		return -1
	}
	return time.Duration(float64(ts) * in.tb * float64(time.Second))
}

func (in *input) seek(d time.Duration) {
	if d < 0 {
		d = 0
	}
	// Stream index -1: the timestamp is in microseconds.
	_ = in.fc.SeekFrame(-1, d.Microseconds(), astiav.NewSeekFlags(astiav.SeekFlagBackward))
}

// readVideo reads the next video packet into in.pkt. io.EOF-like end
// is reported as (false, nil).
func (in *input) readVideo(ctx context.Context) (bool, error) {
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		in.pkt.Unref()
		err := in.fc.ReadFrame(in.pkt)
		if errors.Is(err, astiav.ErrEof) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("reading packet: %w", err)
		}
		if in.pkt.StreamIndex() == in.stream.Index() {
			return true, nil
		}
	}
}

func pktTime(p *astiav.Packet) int64 {
	if ts := p.Pts(); ts != astiav.NoPtsValue {
		return ts
	}
	return p.Dts()
}

// send feeds one packet (nil flushes) and hands every frame that
// comes out to fn. fn returning false stops early.
func (in *input) send(p *astiav.Packet, fn func(*astiav.Frame) (bool, error)) (bool, error) {
	if err := in.dec.SendPacket(p); err != nil && !errors.Is(err, astiav.ErrEagain) {
		if p == nil {
			return true, nil
		}
		// A damaged packet is skipped; the pictures that follow may
		// still decode.
		return true, nil
	}
	for {
		err := in.dec.ReceiveFrame(in.frame)
		if errors.Is(err, astiav.ErrEagain) || errors.Is(err, astiav.ErrEof) {
			return true, nil
		}
		if err != nil {
			return true, nil
		}
		more, ferr := fn(in.frame)
		in.frame.Unref()
		if ferr != nil || !more {
			return false, ferr
		}
	}
}

type emitFunc func(f *astiav.Frame, at time.Time, key bool) error

// framesAt emits, for each wanted time (ascending, all inside the
// segment's span), the first frame at or after it. One frame serves
// every wanted time it covers.
func framesAt(ctx context.Context, seg Segment, want []time.Time, emit emitFunc) error {
	in, err := openInput(seg.Path)
	if err != nil {
		return err
	}
	defer in.close()

	targets := make([]time.Duration, len(want))
	for i, t := range want {
		targets[i] = t.Sub(seg.Start)
	}
	ti := 0

	last := astiav.AllocFrame()
	defer last.Free()
	haveLast := false
	var lastOff time.Duration

	onFrame := func(f *astiav.Frame) (bool, error) {
		off := in.offset(f.Pts())
		if off < 0 {
			return true, nil
		}
		last.Unref()
		if err := last.Ref(f); err == nil {
			haveLast = true
			lastOff = off
		}
		if off < targets[ti] {
			return true, nil
		}
		if err := emit(f, seg.Start.Add(off), f.Flags().Has(astiav.FrameFlagKey)); err != nil {
			return false, err
		}
		for ti < len(targets) && targets[ti] <= off {
			ti++
		}
		return ti < len(targets), nil
	}

	var gop []*astiav.Packet
	freeGop := func() {
		for _, p := range gop {
			p.Free()
		}
		gop = gop[:0]
	}
	defer freeGop()

	decoding := false
	canSeek := true
	sought := false
	var soughtFrom time.Duration

	if targets[0] > seekAhead {
		in.seek(targets[0])
	}

	for ti < len(targets) {
		ok, err := in.readVideo(ctx)
		if err != nil {
			return err
		}
		if !ok {
			break
		}
		off := in.offset(pktTime(in.pkt))
		key := in.pkt.Flags().Has(astiav.PacketFlagKey)

		switch {
		case key:
			if decoding {
				// Pictures the decoder still holds belong before this
				// keyframe; take them before starting over.
				more, derr := in.send(nil, onFrame)
				if derr != nil {
					return derr
				}
				decoding = false
				if !more || ti >= len(targets) {
					return nil
				}
			}
			freeGop()
			if sought {
				if off <= soughtFrom {
					canSeek = false
				}
				sought = false
			} else if canSeek && targets[ti]-off > seekAhead {
				sought = true
				soughtFrom = off
				in.seek(targets[ti])
				continue
			}
			gop = append(gop, in.pkt.Clone())
		case decoding:
			more, derr := in.send(in.pkt, onFrame)
			if derr != nil {
				return derr
			}
			if !more {
				return nil
			}
			continue
		case len(gop) == 0:
			// Not at a keyframe yet; nothing can be decoded from here.
			continue
		default:
			gop = append(gop, in.pkt.Clone())
		}

		if off >= targets[ti] {
			if err := in.resetDecoder(); err != nil {
				return err
			}
			decoding = true
			for _, p := range gop {
				more, derr := in.send(p, onFrame)
				if derr != nil {
					return derr
				}
				if !more {
					return nil
				}
			}
			freeGop()
		}
	}

	if ti >= len(targets) {
		return nil
	}

	// End of the segment with times still wanted: decode what is
	// buffered, then let the last picture serve a time just past it.
	if !decoding && len(gop) > 0 {
		if err := in.resetDecoder(); err != nil {
			return err
		}
		decoding = true
		for _, p := range gop {
			more, derr := in.send(p, onFrame)
			if derr != nil {
				return derr
			}
			if !more {
				return nil
			}
		}
	}
	if decoding {
		more, derr := in.send(nil, onFrame)
		if derr != nil {
			return derr
		}
		if !more {
			return nil
		}
	}
	if ti < len(targets) && haveLast && targets[ti]-lastOff <= tailTolerance {
		return emit(last, seg.Start.Add(lastOff), last.Flags().Has(astiav.FrameFlagKey))
	}
	return nil
}

// sweepKeyframes emits keyframes of the segment in [from, to), at
// least `every` apart, decoding only those. It returns the time of
// the last keyframe emitted.
func sweepKeyframes(
	ctx context.Context,
	seg Segment,
	from, to time.Time,
	every time.Duration,
	limit int,
	emit emitFunc,
) (time.Time, error) {
	var lastAt time.Time
	if limit <= 0 {
		return lastAt, nil
	}
	in, err := openInput(seg.Path)
	if err != nil {
		return lastAt, err
	}
	defer in.close()

	next := from.Sub(seg.Start)
	end := to.Sub(seg.Start)
	canSeek := true
	sought := false
	var soughtFrom time.Duration
	count := 0

	if next > seekAhead {
		in.seek(next)
	}

	for count < limit {
		ok, err := in.readVideo(ctx)
		if err != nil {
			return lastAt, err
		}
		if !ok {
			break
		}
		if !in.pkt.Flags().Has(astiav.PacketFlagKey) {
			continue
		}
		off := in.offset(pktTime(in.pkt))
		if off < 0 {
			continue
		}
		if sought {
			if off <= soughtFrom {
				canSeek = false
			}
			sought = false
		}
		if off >= end {
			break
		}
		if off < next {
			continue
		}

		if err := in.resetDecoder(); err != nil {
			return lastAt, err
		}
		got := false
		take := func(f *astiav.Frame) (bool, error) {
			got = true
			return false, emit(f, seg.Start.Add(off), true)
		}
		more, derr := in.send(in.pkt, take)
		if derr != nil {
			return lastAt, derr
		}
		if more && !got {
			if _, derr = in.send(nil, take); derr != nil {
				return lastAt, derr
			}
		}
		if !got {
			continue
		}
		count++
		lastAt = seg.Start.Add(off)
		next = off + every
		if every <= 0 {
			next = off + 1
		}
		if canSeek && every > seekAhead && next < end {
			sought = true
			soughtFrom = off
			in.seek(next)
		}
	}
	return lastAt, nil
}

// converter turns decoded frames into RGBA pictures of the wanted
// width, cropped when asked. The scaler is kept between frames of
// the same shape.
type converter struct {
	width int
	crop  *Rect

	sws              *astiav.SoftwareScaleContext
	dst              *astiav.Frame
	srcW, srcH       int
	srcFmt           astiav.PixelFormat
	scaledW, scaledH int
}

func (c *converter) free() {
	if c.sws != nil {
		c.sws.Free()
		c.sws = nil
	}
	if c.dst != nil {
		c.dst.Free()
		c.dst = nil
	}
}

func (c *converter) convert(f *astiav.Frame) (*image.RGBA, error) {
	w, h := f.Width(), f.Height()
	if w <= 0 || h <= 0 {
		return nil, fmt.Errorf("decoded frame has invalid size %dx%d", w, h)
	}
	if c.sws == nil || w != c.srcW || h != c.srcH || f.PixelFormat() != c.srcFmt {
		c.free()
		// The whole picture is scaled so that the wanted region comes
		// out at the wanted width, never above the source resolution.
		region := 1.0
		if c.crop != nil {
			region = c.crop.W
		}
		sw := int(float64(c.width)/region + 0.5)
		if sw > w {
			sw = w
		}
		if sw < 2 {
			sw = 2
		}
		sh := int(float64(h)*float64(sw)/float64(w) + 0.5)
		if sh < 2 {
			sh = 2
		}
		sws, err := astiav.CreateSoftwareScaleContext(
			w, h, f.PixelFormat(),
			sw, sh, astiav.PixelFormatRgba,
			astiav.NewSoftwareScaleContextFlags(astiav.SoftwareScaleContextFlagBilinear),
		)
		if err != nil {
			return nil, fmt.Errorf("creating scaler: %w", err)
		}
		dst := astiav.AllocFrame()
		dst.SetWidth(sw)
		dst.SetHeight(sh)
		dst.SetPixelFormat(astiav.PixelFormatRgba)
		if err := dst.AllocBuffer(1); err != nil {
			sws.Free()
			dst.Free()
			return nil, fmt.Errorf("allocating picture: %w", err)
		}
		c.sws, c.dst = sws, dst
		c.srcW, c.srcH, c.srcFmt = w, h, f.PixelFormat()
		c.scaledW, c.scaledH = sw, sh
	}
	if err := c.sws.ScaleFrame(f, c.dst); err != nil {
		return nil, fmt.Errorf("scaling frame: %w", err)
	}
	full := image.NewRGBA(image.Rect(0, 0, c.scaledW, c.scaledH))
	if err := c.dst.Data().ToImage(full); err != nil {
		return nil, fmt.Errorf("reading picture: %w", err)
	}
	// Camera video has no transparency; make sure the alpha channel
	// says so whatever the scaler wrote.
	for i := 3; i < len(full.Pix); i += 4 {
		full.Pix[i] = 0xff
	}
	if c.crop == nil {
		return full, nil
	}
	r := image.Rect(
		int(c.crop.X*float64(c.scaledW)+0.5),
		int(c.crop.Y*float64(c.scaledH)+0.5),
		int((c.crop.X+c.crop.W)*float64(c.scaledW)+0.5),
		int((c.crop.Y+c.crop.H)*float64(c.scaledH)+0.5),
	).Intersect(full.Bounds())
	if r.Empty() {
		return nil, fmt.Errorf("%w: the crop region is empty at this resolution", ErrBadRequest)
	}
	out := image.NewRGBA(image.Rect(0, 0, r.Dx(), r.Dy()))
	for y := 0; y < r.Dy(); y++ {
		src := full.Pix[full.PixOffset(r.Min.X, r.Min.Y+y):]
		copy(out.Pix[y*out.Stride:y*out.Stride+r.Dx()*4], src[:r.Dx()*4])
	}
	return out, nil
}
