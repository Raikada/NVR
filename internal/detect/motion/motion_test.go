package motion

import (
	"math/rand"
	"testing"
)

const tw, th = 160, 90

// scene returns a grey picture at the given level with a little
// sensor noise.
func scene(rng *rand.Rand, level int) []byte {
	p := make([]byte, tw*th)
	for i := range p {
		p[i] = byte(level + rng.Intn(7) - 3)
	}
	return p
}

func block(p []byte, x, y, size int, v byte) {
	for yy := y; yy < y+size && yy < th; yy++ {
		for xx := x; xx < x+size && xx < tw; xx++ {
			p[yy*tw+xx] = v
		}
	}
}

func TestStillScene(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	g := New()
	for i := 0; i < 200; i++ {
		if g.Feed(scene(rng, 120), tw, th) {
			t.Fatalf("motion in a still scene at picture %d", i)
		}
	}
}

func TestMovingBlock(t *testing.T) {
	rng := rand.New(rand.NewSource(2))
	g := New()
	for i := 0; i < 20; i++ {
		if g.Feed(scene(rng, 120), tw, th) {
			t.Fatalf("motion before anything moved (picture %d)", i)
		}
	}
	for i := 0; i < 30; i++ {
		p := scene(rng, 120)
		block(p, 10+i*4, 30, 20, 30)
		if !g.Feed(p, tw, th) {
			t.Fatalf("no motion while the block moves (step %d)", i)
		}
	}
	// The block has gone: the background was held back while it moved,
	// so the empty scene is still again at once.
	for i := 0; i < 20; i++ {
		if g.Feed(scene(rng, 120), tw, th) {
			t.Fatalf("motion after the block left (picture %d)", i)
		}
	}
}

func TestSmallestMotion(t *testing.T) {
	rng := rand.New(rand.NewSource(3))
	// 160x90 = 14400 cells; 0.2 % is 29 cells.
	g := New()
	g.Feed(scene(rng, 120), tw, th)
	p := scene(rng, 120)
	block(p, 50, 50, 5, 220) // 25 cells
	if g.Feed(p, tw, th) {
		t.Fatal("25 changed cells of 14400 counted as motion")
	}
	g = New()
	g.Feed(scene(rng, 120), tw, th)
	p = scene(rng, 120)
	block(p, 50, 50, 6, 220) // 36 cells
	if !g.Feed(p, tw, th) {
		t.Fatal("36 changed cells of 14400 did not count as motion")
	}

	// On a tiny grid the floor of 8 cells applies.
	small := make([]byte, 20*10)
	g = New()
	g.Feed(small, 20, 10)
	p2 := make([]byte, 20*10)
	for i := 0; i < 7; i++ {
		p2[i] = 200
	}
	if g.Feed(p2, 20, 10) {
		t.Fatal("7 changed cells counted as motion")
	}
	g = New()
	g.Feed(small, 20, 10)
	p2[7] = 200
	if !g.Feed(p2, 20, 10) {
		t.Fatal("8 changed cells did not count as motion")
	}
}

func TestLightingChange(t *testing.T) {
	rng := rand.New(rand.NewSource(4))
	g := New()
	for i := 0; i < 10; i++ {
		g.Feed(scene(rng, 60), tw, th)
	}
	// The lamp comes on: everything is brighter at once.
	if g.Feed(scene(rng, 180), tw, th) {
		t.Fatal("a lighting change counted as motion")
	}
	// The background was started again from the bright picture, so
	// the scene is still from the next picture on.
	for i := 0; i < 10; i++ {
		if g.Feed(scene(rng, 180), tw, th) {
			t.Fatalf("motion after the lighting change (picture %d)", i)
		}
	}
	// And something moving in the new light is seen.
	p := scene(rng, 180)
	block(p, 40, 20, 20, 20)
	if !g.Feed(p, tw, th) {
		t.Fatal("no motion for a block after the lighting change")
	}
}

func TestSlowDriftAbsorbed(t *testing.T) {
	rng := rand.New(rand.NewSource(5))
	g := New()
	// Dawn: one level brighter every picture, from 40 to 220.
	for level := 40; level <= 220; level++ {
		if g.Feed(scene(rng, level), tw, th) {
			t.Fatalf("slow brightening counted as motion at level %d", level)
		}
	}
}

func TestResetAndSizeChange(t *testing.T) {
	rng := rand.New(rand.NewSource(6))
	g := New()
	g.Feed(scene(rng, 100), tw, th)
	g.Reset()
	p := scene(rng, 100)
	block(p, 40, 20, 30, 250)
	if g.Feed(p, tw, th) {
		t.Fatal("the first picture after a reset counted as motion")
	}
	// A picture of another size starts over as well.
	if g.Feed(make([]byte, 80*45), 80, 45) {
		t.Fatal("a picture of a new size counted as motion")
	}
	// Bad input is never motion.
	if g.Feed(nil, 0, 0) || g.Feed(make([]byte, 3), 80, 45) {
		t.Fatal("bad input counted as motion")
	}
}

func TestGreyFromRGB(t *testing.T) {
	if w, h := GridSize(1920, 1080); w != 160 || h != 90 {
		t.Fatalf("grid of 1920x1080 is %dx%d", w, h)
	}
	if w, h := GridSize(64, 48); w != 64 || h != 48 {
		t.Fatalf("grid of 64x48 is %dx%d", w, h)
	}
	if w, h := GridSize(640, 2); w != 160 || h != 1 {
		t.Fatalf("grid of 640x2 is %dx%d", w, h)
	}

	// 320x240 with padded rows: left half red, right half white.
	const w, h, stride = 320, 240, 320*3 + 5
	rgb := make([]byte, h*stride)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			o := y*stride + x*3
			if x < w/2 {
				rgb[o] = 255
			} else {
				rgb[o], rgb[o+1], rgb[o+2] = 255, 255, 255
			}
		}
	}
	grey, gw, gh := GreyFromRGB(nil, rgb, w, h, stride)
	if gw != 160 || gh != 120 || len(grey) != 160*120 {
		t.Fatalf("grid %dx%d, %d bytes", gw, gh, len(grey))
	}
	if v := grey[60*160+10]; v < 74 || v > 78 {
		t.Fatalf("red came out as grey %d, want about 76", v)
	}
	if v := grey[60*160+150]; v < 253 {
		t.Fatalf("white came out as grey %d", v)
	}
	// The buffer is reused.
	again, _, _ := GreyFromRGB(grey, rgb, w, h, stride)
	if &again[0] != &grey[0] {
		t.Fatal("the buffer was not reused")
	}
	// A buffer too short for the picture gives nothing.
	if g, gw, _ := GreyFromRGB(nil, rgb[:100], w, h, stride); len(g) != 0 || gw != 0 {
		t.Fatal("a short picture was reduced")
	}
}
