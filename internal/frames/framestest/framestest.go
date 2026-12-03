// Package framestest writes small real video files for tests that
// decode recordings. It is imported by tests only.
package framestest

import (
	"errors"
	"image"
	"testing"

	"github.com/asticode/go-astiav"
)

// The test picture: 64x48, 10 frames a second, a keyframe every 10.
const (
	Width  = 64
	Height = 48
	FPS    = 10
	GOP    = 10
)

// WriteSegment encodes n frames at 10 fps, a keyframe every 10
// frames. The lower right of frame i has luma 16+4*i, so a decoded
// picture says which frame it is.
func WriteSegment(t testing.TB, path string, n int, fragmented bool) {
	t.Helper()
	codec := astiav.FindEncoder(astiav.CodecIDMpeg4)
	if codec == nil {
		t.Fatal("mpeg4 encoder missing from the libav build")
	}
	oc, err := astiav.AllocOutputFormatContext(nil, "mp4", path)
	if err != nil {
		t.Fatal(err)
	}
	defer oc.Free()

	enc := astiav.AllocCodecContext(codec)
	defer enc.Free()
	enc.SetWidth(Width)
	enc.SetHeight(Height)
	enc.SetPixelFormat(astiav.PixelFormatYuv420P)
	enc.SetTimeBase(astiav.NewRational(1, FPS))
	enc.SetFramerate(astiav.NewRational(FPS, 1))
	enc.SetGopSize(GOP)
	enc.SetMaxBFrames(0)
	enc.SetBitRate(400000)
	enc.SetFlags(enc.Flags().Add(astiav.CodecContextFlagGlobalHeader))
	if err := enc.Open(codec, nil); err != nil {
		t.Fatal(err)
	}

	st := oc.NewStream(nil)
	if err := st.CodecParameters().FromCodecContext(enc); err != nil {
		t.Fatal(err)
	}
	st.SetTimeBase(enc.TimeBase())

	pb, err := astiav.OpenIOContext(path, astiav.NewIOContextFlags(astiav.IOContextFlagWrite), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer pb.Close() //nolint:errcheck
	oc.SetPb(pb)

	var opts *astiav.Dictionary
	if fragmented {
		opts = astiav.NewDictionary()
		defer opts.Free()
		if err := opts.Set("movflags", "frag_keyframe+empty_moov+default_base_moof", 0); err != nil {
			t.Fatal(err)
		}
	}
	if err := oc.WriteHeader(opts); err != nil {
		t.Fatal(err)
	}

	pkt := astiav.AllocPacket()
	defer pkt.Free()
	drain := func() {
		for {
			err := enc.ReceivePacket(pkt)
			if errors.Is(err, astiav.ErrEagain) || errors.Is(err, astiav.ErrEof) {
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			pkt.SetStreamIndex(st.Index())
			pkt.RescaleTs(enc.TimeBase(), st.TimeBase())
			if err := oc.WriteInterleavedFrame(pkt); err != nil {
				t.Fatal(err)
			}
			pkt.Unref()
		}
	}

	for i := 0; i < n; i++ {
		f := astiav.AllocFrame()
		f.SetWidth(Width)
		f.SetHeight(Height)
		f.SetPixelFormat(astiav.PixelFormatYuv420P)
		if err := f.AllocBuffer(1); err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, Width*Height*3/2)
		// Most of the picture carries the frame number; the rest stays
		// the same so the encoder keeps predicting between keyframes.
		for y := 0; y < Height; y++ {
			for x := 0; x < Width; x++ {
				v := byte(60 + (x*7+y*13)%90)
				if x >= 16 && y >= 16 {
					v = byte(16 + 4*i)
				}
				buf[y*Width+x] = v
			}
		}
		for j := Width * Height; j < len(buf); j++ {
			buf[j] = 128
		}
		if err := f.Data().SetBytes(buf, 1); err != nil {
			t.Fatal(err)
		}
		f.SetPts(int64(i))
		if err := enc.SendFrame(f); err != nil {
			t.Fatal(err)
		}
		f.Free()
		drain()
	}
	if err := enc.SendFrame(nil); err != nil {
		t.Fatal(err)
	}
	drain()
	if err := oc.WriteTrailer(); err != nil {
		t.Fatal(err)
	}
}

// FrameIndex reads back which test frame a picture is.
func FrameIndex(img *image.RGBA) int {
	b := img.Bounds()
	c := img.RGBAAt(b.Min.X+b.Dx()/2, b.Min.Y+b.Dy()/2)
	luma := float64(c.G)*219/255 + 16
	return int((luma-16)/4 + 0.5)
}
