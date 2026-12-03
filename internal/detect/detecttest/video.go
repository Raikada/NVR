package detecttest

import (
	"encoding/binary"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/asticode/go-astiav"

	"github.com/bluenviron/mediamtx/internal/detect/proto"
)

// The pictures Video makes.
const (
	VideoWidth  = 64
	VideoHeight = 48
	VideoFPS    = 10
	// VideoGOP is the number of pictures from one keyframe to the next.
	VideoGOP = 10
	// BlockSize is the side of the coloured block, and BlockY its top.
	BlockSize = 24
	BlockY    = 12
)

// Video encodes 64x48 MPEG-4 pictures (the only video encoder in our
// libav build) at 10 fps and returns them as proto.Unit values with
// At = start + n*100 ms: grey for `still` pictures, then a 24x24 block
// of the given colour ("red" or "blue") that moves from left to right
// for `moving` pictures. The configuration is in front of every
// keyframe.
func Video(t testing.TB, cam uint16, start time.Time, still, moving int, colour string) []proto.Unit {
	t.Helper()
	// The block in limited-range BT.601.
	var by, bu, bv byte
	switch colour {
	case "red":
		by, bu, bv = 81, 90, 240
	case "blue":
		by, bu, bv = 41, 240, 110
	default:
		t.Fatalf("detecttest: colour %q is not red or blue", colour)
	}

	codec := astiav.FindEncoder(astiav.CodecIDMpeg4)
	if codec == nil {
		t.Fatal("detecttest: the mpeg4 encoder is missing from the libav build")
	}
	enc := astiav.AllocCodecContext(codec)
	defer enc.Free()
	enc.SetWidth(VideoWidth)
	enc.SetHeight(VideoHeight)
	enc.SetPixelFormat(astiav.PixelFormatYuv420P)
	enc.SetTimeBase(astiav.NewRational(1, VideoFPS))
	enc.SetFramerate(astiav.NewRational(VideoFPS, 1))
	enc.SetGopSize(VideoGOP)
	enc.SetMaxBFrames(0)
	enc.SetBitRate(400000)
	// The configuration is kept out of the pictures so that it can be
	// put in front of the keyframes here, as the recorder does.
	enc.SetFlags(enc.Flags().Add(astiav.CodecContextFlagGlobalHeader))
	if err := enc.Open(codec, nil); err != nil {
		t.Fatalf("detecttest: opening the encoder: %v", err)
	}
	config := append([]byte(nil), enc.ExtraData()...)
	if len(config) == 0 {
		t.Fatal("detecttest: the encoder gave no configuration")
	}

	var units []proto.Unit
	pkt := astiav.AllocPacket()
	defer pkt.Free()
	drain := func() {
		for {
			err := enc.ReceivePacket(pkt)
			if errors.Is(err, astiav.ErrEagain) || errors.Is(err, astiav.ErrEof) {
				return
			}
			if err != nil {
				t.Fatalf("detecttest: encoding: %v", err)
			}
			key := pkt.Flags().Has(astiav.PacketFlagKey)
			var data []byte
			if key {
				data = append(data, config...)
			}
			data = append(data, pkt.Data()...)
			units = append(units, proto.Unit{
				Cam:  cam,
				Key:  key,
				At:   start.Add(time.Duration(pkt.Pts()) * time.Second / VideoFPS),
				Data: data,
			})
			pkt.Unref()
		}
	}

	const cw, ch = VideoWidth / 2, VideoHeight / 2
	total := still + moving
	for i := 0; i < total; i++ {
		buf := make([]byte, VideoWidth*VideoHeight+2*cw*ch)
		yp := buf[:VideoWidth*VideoHeight]
		up := buf[VideoWidth*VideoHeight : VideoWidth*VideoHeight+cw*ch]
		vp := buf[VideoWidth*VideoHeight+cw*ch:]
		for j := range yp {
			yp[j] = 126
		}
		for j := range up {
			up[j], vp[j] = 128, 128
		}
		if i >= still {
			// From the left edge to the right edge over the moving
			// pictures, on even columns so the colour planes line up.
			x := 0
			if moving > 1 {
				x = (VideoWidth - BlockSize) * (i - still) / (moving - 1)
			}
			x &^= 1
			for y := BlockY; y < BlockY+BlockSize; y++ {
				for xx := x; xx < x+BlockSize; xx++ {
					yp[y*VideoWidth+xx] = by
					up[(y/2)*cw+xx/2] = bu
					vp[(y/2)*cw+xx/2] = bv
				}
			}
		}

		f := astiav.AllocFrame()
		f.SetWidth(VideoWidth)
		f.SetHeight(VideoHeight)
		f.SetPixelFormat(astiav.PixelFormatYuv420P)
		if err := f.AllocBuffer(1); err != nil {
			t.Fatalf("detecttest: %v", err)
		}
		if err := f.Data().SetBytes(buf, 1); err != nil {
			t.Fatalf("detecttest: %v", err)
		}
		f.SetPts(int64(i))
		if err := enc.SendFrame(f); err != nil {
			t.Fatalf("detecttest: encoding: %v", err)
		}
		f.Free()
		drain()
	}
	if err := enc.SendFrame(nil); err != nil {
		t.Fatalf("detecttest: encoding: %v", err)
	}
	drain()
	if len(units) != total {
		t.Fatalf("detecttest: %d pictures encoded, want %d", len(units), total)
	}
	return units
}

// Clip returns the units of internal/stream/offline_h264.mp4 or
// offline_h265.mp4 (1920x1080, 30 pictures), converted to Annex B.
// Read-only use of those files.
func Clip(t testing.TB, cam uint16, codec string, start time.Time) []proto.Unit {
	t.Helper()
	var want astiav.CodecID
	switch codec {
	case "h264":
		want = astiav.CodecIDH264
	case "h265":
		want = astiav.CodecIDHevc
	default:
		t.Fatalf("detecttest: there is no clip for codec %q", codec)
	}
	root := moduleRoot()
	if root == "" {
		t.Fatal("detecttest: no go.mod above the test's folder")
	}
	path := filepath.Join(root, "internal", "stream", "offline_"+codec+".mp4")

	fc := astiav.AllocFormatContext()
	if fc == nil {
		t.Fatal("detecttest: allocating a format context failed")
	}
	defer fc.Free()
	if err := fc.OpenInput(path, nil, nil); err != nil {
		t.Fatalf("detecttest: opening %s: %v", path, err)
	}
	defer fc.CloseInput()
	if err := fc.FindStreamInfo(nil); err != nil {
		t.Fatalf("detecttest: reading %s: %v", path, err)
	}
	var st *astiav.Stream
	for _, s := range fc.Streams() {
		if s.CodecParameters().MediaType() == astiav.MediaTypeVideo && s.CodecParameters().CodecID() == want {
			st = s
			break
		}
	}
	if st == nil {
		t.Fatalf("detecttest: %s has no %s video", path, codec)
	}
	sets, lengthSize, err := parameterSets(codec, st.CodecParameters().ExtraData())
	if err != nil {
		t.Fatalf("detecttest: %s: %v", path, err)
	}
	tb := st.TimeBase().Float64()

	var units []proto.Unit
	pkt := astiav.AllocPacket()
	defer pkt.Free()
	for {
		err := fc.ReadFrame(pkt)
		if errors.Is(err, astiav.ErrEof) {
			break
		}
		if err != nil {
			t.Fatalf("detecttest: reading %s: %v", path, err)
		}
		if pkt.StreamIndex() == st.Index() {
			key := pkt.Flags().Has(astiav.PacketFlagKey)
			var data []byte
			if key {
				data = append(data, sets...)
			}
			data, err = appendAnnexB(data, pkt.Data(), lengthSize)
			if err != nil {
				t.Fatalf("detecttest: %s: %v", path, err)
			}
			ts := pkt.Pts()
			if ts == astiav.NoPtsValue {
				ts = pkt.Dts()
			}
			units = append(units, proto.Unit{
				Cam:  cam,
				Key:  key,
				At:   start.Add(time.Duration(float64(ts) * tb * float64(time.Second))),
				Data: data,
			})
		}
		pkt.Unref()
	}
	if len(units) == 0 {
		t.Fatalf("detecttest: %s holds no pictures", path)
	}
	return units
}

var startCode = []byte{0, 0, 0, 1}

// parameterSets reads an MP4 decoder configuration (avcC or hvcC) and
// returns its parameter sets in Annex B and the size of the length in
// front of each NAL unit in the samples.
func parameterSets(codec string, extra []byte) (sets []byte, lengthSize int, err error) {
	bad := errors.New("the decoder configuration is cut short")
	take := func(p []byte, n int) ([]byte, []byte, error) {
		if len(p) < n {
			return nil, nil, bad
		}
		return p[:n], p[n:], nil
	}
	nal := func(p []byte) ([]byte, error) {
		var l, unit []byte
		var err error
		if l, p, err = take(p, 2); err != nil {
			return nil, err
		}
		if unit, p, err = take(p, int(binary.BigEndian.Uint16(l))); err != nil {
			return nil, err
		}
		sets = append(append(sets, startCode...), unit...)
		return p, nil
	}

	switch codec {
	case "h264":
		if len(extra) < 7 || extra[0] != 1 {
			return nil, 0, errors.New("the H.264 configuration is not an avcC box")
		}
		lengthSize = int(extra[4]&3) + 1
		p := extra[5:]
		count := int(p[0] & 0x1f)
		p = p[1:]
		for i := 0; i < count; i++ {
			if p, err = nal(p); err != nil {
				return nil, 0, err
			}
		}
		if len(p) < 1 {
			return nil, 0, bad
		}
		count = int(p[0])
		p = p[1:]
		for i := 0; i < count; i++ {
			if p, err = nal(p); err != nil {
				return nil, 0, err
			}
		}
	case "h265":
		if len(extra) < 23 || extra[0] != 1 {
			return nil, 0, errors.New("the H.265 configuration is not an hvcC box")
		}
		lengthSize = int(extra[21]&3) + 1
		arrays := int(extra[22])
		p := extra[23:]
		for a := 0; a < arrays; a++ {
			var head []byte
			if head, p, err = take(p, 3); err != nil {
				return nil, 0, err
			}
			count := int(binary.BigEndian.Uint16(head[1:]))
			for i := 0; i < count; i++ {
				if p, err = nal(p); err != nil {
					return nil, 0, err
				}
			}
		}
	}
	if len(sets) == 0 {
		return nil, 0, errors.New("the decoder configuration holds no parameter sets")
	}
	return sets, lengthSize, nil
}

// appendAnnexB appends a sample of length-prefixed NAL units to dst
// with 4-byte start codes in place of the lengths.
func appendAnnexB(dst, sample []byte, lengthSize int) ([]byte, error) {
	for len(sample) > 0 {
		if len(sample) < lengthSize {
			return nil, errors.New("a sample is cut short")
		}
		n := 0
		for i := 0; i < lengthSize; i++ {
			n = n<<8 | int(sample[i])
		}
		sample = sample[lengthSize:]
		if n > len(sample) {
			return nil, errors.New("a sample is cut short")
		}
		dst = append(append(dst, startCode...), sample[:n]...)
		sample = sample[n:]
	}
	return dst, nil
}
