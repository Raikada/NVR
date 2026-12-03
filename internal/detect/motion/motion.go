// Package motion decides whether a camera's picture has changed enough
// to be worth running the detector on.
//
// It is the detection worker's gate, in plain Go: a small grey picture
// is compared with a background that slowly follows the scene. It does
// not drive recording.
package motion

// Fixed values. They are not settings.
const (
	// GridMaxWidth is the widest grey picture the gate works on.
	GridMaxWidth = 160
	// PixelThreshold is how far (of 255) a pixel must be from the
	// background to count as changed.
	PixelThreshold = 25
	// MinChangedPixels and MinChangedShare: there is motion when the
	// changed pixels are at least the larger of the two.
	MinChangedPixels = 8
	MinChangedShare  = 0.002
	// LightingShare: more of the grid than this changing at once is a
	// lighting change (a lamp, the camera switching to night mode),
	// not motion. The background is started again from that picture.
	LightingShare = 0.6
	// How fast the background follows the picture, without and with
	// motion.
	WeightStill  = 0.1
	WeightMotion = 0.02
)

// GridSize returns the size of the grey picture for a picture of
// w x h: the same shape, at most GridMaxWidth wide, never enlarged.
func GridSize(w, h int) (gw, gh int) {
	if w <= 0 || h <= 0 {
		return 0, 0
	}
	if w <= GridMaxWidth {
		return w, h
	}
	gw = GridMaxWidth
	gh = (h*gw + w/2) / w
	if gh < 1 {
		gh = 1
	}
	return gw, gh
}

// GreyFromRGB reduces a packed RGB picture (3 bytes a pixel, rows of
// stride bytes) to the grey grid of GridSize, averaging the pixels
// each cell covers. dst is reused when it is large enough.
func GreyFromRGB(dst []byte, rgb []byte, w, h, stride int) (grey []byte, gw, gh int) {
	gw, gh = GridSize(w, h)
	if gw == 0 || len(rgb) < (h-1)*stride+w*3 {
		return dst[:0], 0, 0
	}
	if cap(dst) < gw*gh {
		dst = make([]byte, gw*gh)
	}
	dst = dst[:gw*gh]
	for gy := 0; gy < gh; gy++ {
		y0 := gy * h / gh
		y1 := (gy + 1) * h / gh
		if y1 <= y0 {
			y1 = y0 + 1
		}
		for gx := 0; gx < gw; gx++ {
			x0 := gx * w / gw
			x1 := (gx + 1) * w / gw
			if x1 <= x0 {
				x1 = x0 + 1
			}
			var sum, n uint32
			for y := y0; y < y1; y++ {
				row := rgb[y*stride+x0*3 : y*stride+x1*3]
				for i := 0; i+2 < len(row); i += 3 {
					// Rec. 601 luma in 8-bit fixed point.
					sum += (77*uint32(row[i]) + 150*uint32(row[i+1]) + 29*uint32(row[i+2])) >> 8
					n++
				}
			}
			dst[gy*gw+gx] = byte(sum / n)
		}
	}
	return dst, gw, gh
}

// Gate holds one camera's background. It is for one goroutine.
type Gate struct {
	w, h int
	bg   []float32
}

// New returns a gate with no background yet.
func New() *Gate {
	return &Gate{}
}

// Reset forgets the background, as after a break in the video.
func (g *Gate) Reset() {
	g.w, g.h = 0, 0
	g.bg = g.bg[:0]
}

// Feed takes the next grey picture (w x h, one byte a pixel) and
// reports whether it shows motion. The first picture, a picture of a
// new size and a lighting change start the background and are not
// motion.
func (g *Gate) Feed(grey []byte, w, h int) bool {
	n := w * h
	if n <= 0 || len(grey) < n {
		return false
	}
	if g.w != w || g.h != h || len(g.bg) != n {
		g.start(grey, w, h)
		return false
	}

	changed := 0
	for i := 0; i < n; i++ {
		d := float32(grey[i]) - g.bg[i]
		if d < 0 {
			d = -d
		}
		if d > PixelThreshold {
			changed++
		}
	}

	if float64(changed) > LightingShare*float64(n) {
		g.start(grey, w, h)
		return false
	}

	need := int(MinChangedShare*float64(n) + 0.5)
	if need < MinChangedPixels {
		need = MinChangedPixels
	}
	moved := changed >= need

	weight := float32(WeightStill)
	if moved {
		weight = WeightMotion
	}
	for i := 0; i < n; i++ {
		g.bg[i] += (float32(grey[i]) - g.bg[i]) * weight
	}
	return moved
}

func (g *Gate) start(grey []byte, w, h int) {
	n := w * h
	if cap(g.bg) < n {
		g.bg = make([]float32, n)
	}
	g.bg = g.bg[:n]
	for i := 0; i < n; i++ {
		g.bg[i] = float32(grey[i])
	}
	g.w, g.h = w, h
}
