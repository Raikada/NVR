package api

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"testing"
)

// A camera's own picture is written again even when it already fits,
// and one that is cut short is refused rather than sent on.
func TestScaleDownJPEGAlwaysWritesAgain(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 720, 576))
	for y := 0; y < 576; y++ {
		for x := 0; x < 720; x++ {
			img.Set(x, y, color.RGBA{uint8(x), uint8(y), uint8(x ^ y), 0xFF})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatal(err)
	}
	// What some cameras add after the picture.
	whole := append(append([]byte(nil), buf.Bytes()...), []byte("camera trailer")...)

	out, err := scaleDownJPEG(whole, aiFrameWidth)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(out, whole) || bytes.Contains(out, []byte("camera trailer")) {
		t.Fatal("the camera's file was passed on as it was")
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(out))
	if err != nil || cfg.Width != 720 || cfg.Height != 576 {
		t.Fatalf("got %dx%d, %v", cfg.Width, cfg.Height, err)
	}

	// The header is whole, the picture is not.
	if _, err := scaleDownJPEG(buf.Bytes()[:buf.Len()/3], aiFrameWidth); err == nil {
		t.Fatal("a picture cut short was accepted")
	}
}
