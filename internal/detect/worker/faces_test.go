package worker

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"math"
	"strings"
	"testing"

	"github.com/bluenviron/mediamtx/internal/detect/detecttest"
	"github.com/bluenviron/mediamtx/internal/detect/proto"
)

// emptyYuNet is the finder's twelve outputs for a 640x640 input, all
// zero.
func emptyYuNet() map[string][]float32 {
	out := map[string][]float32{}
	for _, name := range faceFinderOutputs {
		n, _ := yuNetOutputSize(name, faceFinderSize, faceFinderSize)
		out[name] = make([]float32, n)
	}
	return out
}

// cellFace is a face written into one cell of the finder's outputs.
type cellFace struct {
	stride, col, row int
	cls, obj         float32
	bbox             [4]float32
	kps              [10]float32
}

func (c cellFace) put(out map[string][]float32) {
	idx := c.row*(faceFinderSize/c.stride) + c.col
	out[fmt.Sprintf("cls_%d", c.stride)][idx] = c.cls
	out[fmt.Sprintf("obj_%d", c.stride)][idx] = c.obj
	copy(out[fmt.Sprintf("bbox_%d", c.stride)][idx*4:], c.bbox[:])
	copy(out[fmt.Sprintf("kps_%d", c.stride)][idx*10:], c.kps[:])
}

func within(a, b, by float64) bool { return math.Abs(a-b) <= by }

func TestDecodeYuNetOneCellAtEachStride(t *testing.T) {
	for _, s := range []int{8, 16, 32} {
		t.Run(fmt.Sprintf("stride %d", s), func(t *testing.T) {
			out := emptyYuNet()
			c := cellFace{
				stride: s, col: 5, row: 3, cls: 0.81, obj: 1,
				bbox: [4]float32{0.25, 0.5, float32(math.Log(2)), float32(math.Log(3))},
				kps:  [10]float32{-0.5, -0.25, 0.5, -0.25, 0, 0.125, -0.375, 0.5, 0.375, 0.5},
			}
			c.put(out)
			faces := decodeYuNet(out, faceFinderSize, faceFinderSize, faceMinScore, faceNMSIoU)
			if len(faces) != 1 {
				t.Fatalf("%d faces, want 1", len(faces))
			}
			f, fs := faces[0], float64(s)
			// cx = (c + bbox0)*s, cy = (r + bbox1)*s, w = exp(bbox2)*s, h = exp(bbox3)*s.
			cx, cy, w, h := (5+0.25)*fs, (3+0.5)*fs, 2*fs, 3*fs
			want := [4]float64{cx - w/2, cy - h/2, w, h}
			for i := range want {
				if !within(f.box[i], want[i], 1e-3) {
					t.Errorf("box = %v, want %v", f.box, want)
					break
				}
			}
			if !within(float64(f.score), 0.9, 1e-6) {
				t.Errorf("score = %v, want sqrt(0.81*1) = 0.9", f.score)
			}
			for k := 0; k < 5; k++ {
				x := (float64(c.kps[2*k]) + 5) * fs
				y := (float64(c.kps[2*k+1]) + 3) * fs
				if !within(f.landmarks[k][0], x, 1e-3) || !within(f.landmarks[k][1], y, 1e-3) {
					t.Errorf("landmark %d = %v, want %v, %v", k, f.landmarks[k], x, y)
				}
			}
		})
	}
}

func TestDecodeYuNetScores(t *testing.T) {
	// score returns the score of a cell with these two numbers, or
	// false when the cell is no face at all.
	score := func(cls, obj float32) (float32, bool) {
		out := emptyYuNet()
		cellFace{stride: 16, col: 1, row: 1, cls: cls, obj: obj}.put(out)
		faces := decodeYuNet(out, faceFinderSize, faceFinderSize, 1e-6, faceNMSIoU)
		if len(faces) != 1 {
			return 0, false
		}
		return faces[0].score, true
	}
	cases := []struct {
		cls, obj, want float32
	}{
		{0.64, 0.25, 0.4}, // the square root of the product
		{1, 1, 1},
		{7, 0.49, 0.7},  // cls above 1 counts as 1
		{0.36, 12, 0.6}, // and so does obj
		{-3, 0.9, 0},    // below 0 counts as 0
		{0.9, -0.5, 0},
		{float32(math.NaN()), 1, 0},
	}
	for _, c := range cases {
		got, ok := score(c.cls, c.obj)
		if c.want == 0 {
			if ok {
				t.Errorf("cls %v, obj %v: a face of score %v, want none", c.cls, c.obj, got)
			}
			continue
		}
		if !ok || !within(float64(got), float64(c.want), 1e-6) {
			t.Errorf("cls %v, obj %v: score %v, want %v", c.cls, c.obj, got, c.want)
		}
	}
}

func TestDecodeYuNetOverlapsAndFloor(t *testing.T) {
	// Two neighbouring cells that describe nearly the same box are one
	// face: the better one.
	out := emptyYuNet()
	wide := float32(math.Log(6))
	cellFace{stride: 16, col: 10, row: 10, cls: 0.9, obj: 0.9, bbox: [4]float32{0.5, 0.5, wide, wide}}.put(out)
	cellFace{stride: 16, col: 11, row: 10, cls: 1, obj: 1, bbox: [4]float32{-0.4, 0.5, wide, wide}}.put(out)
	// And one far away is another.
	cellFace{stride: 16, col: 30, row: 30, cls: 0.8, obj: 0.8, bbox: [4]float32{0.5, 0.5, wide, wide}}.put(out)
	faces := decodeYuNet(out, faceFinderSize, faceFinderSize, faceMinScore, faceNMSIoU)
	if len(faces) != 2 {
		t.Fatalf("%d faces, want 2", len(faces))
	}
	if faces[0].score != 1 || !within(float64(faces[1].score), 0.8, 1e-6) {
		t.Errorf("scores %v and %v, want 1 (the better of the two that overlap) and 0.8", faces[0].score, faces[1].score)
	}

	// Nothing reaches the floor: no faces.
	out = emptyYuNet()
	cellFace{stride: 8, col: 3, row: 3, cls: 0.69, obj: 0.69}.put(out)
	cellFace{stride: 32, col: 3, row: 3, cls: 1, obj: 0.4}.put(out)
	if faces := decodeYuNet(out, faceFinderSize, faceFinderSize, faceMinScore, faceNMSIoU); len(faces) != 0 {
		t.Errorf("%d faces from scores under the floor, want none", len(faces))
	}
	// A box that is not a number is not a face.
	out = emptyYuNet()
	cellFace{stride: 8, col: 3, row: 3, cls: 1, obj: 1, bbox: [4]float32{0, 0, float32(math.Inf(1)), 0}}.put(out)
	if faces := decodeYuNet(out, faceFinderSize, faceFinderSize, faceMinScore, faceNMSIoU); len(faces) != 0 {
		t.Errorf("a box of infinite width was kept")
	}
	// Outputs that are missing or short give nothing, and no panic.
	out = emptyYuNet()
	delete(out, "kps_8")
	out["bbox_16"] = out["bbox_16"][:10]
	cellFace{stride: 32, col: 3, row: 3, cls: 1, obj: 1}.put(out)
	if faces := decodeYuNet(out, faceFinderSize, faceFinderSize, faceMinScore, faceNMSIoU); len(faces) != 1 {
		t.Errorf("%d faces, want the one of the stride whose outputs are whole", len(faces))
	}
	if err := checkYuNet(out, faceFinderSize, faceFinderSize); err == nil ||
		err.Error() != "The face finder's output bbox_16 has 10 numbers, not the 6400 expected." {
		t.Errorf("checkYuNet = %v", err)
	}
	out["bbox_16"] = make([]float32, 6400)
	if err := checkYuNet(out, faceFinderSize, faceFinderSize); err == nil ||
		err.Error() != "The face finder gave no output named kps_8." {
		t.Errorf("checkYuNet = %v", err)
	}
	if err := checkYuNet(emptyYuNet(), faceFinderSize, faceFinderSize); err != nil {
		t.Errorf("checkYuNet on whole outputs: %v", err)
	}
}

// apply runs a 2x3 transform on a point.
func apply(m [2][3]float64, p [2]float64) [2]float64 {
	return [2]float64{m[0][0]*p[0] + m[0][1]*p[1] + m[0][2], m[1][0]*p[0] + m[1][1]*p[1] + m[1][2]}
}

// similarity is the transform that turns by angle, scales and shifts.
func similarity(angle, scale, tx, ty float64) [2][3]float64 {
	c, s := scale*math.Cos(angle), scale*math.Sin(angle)
	return [2][3]float64{{c, -s, tx}, {s, c, ty}}
}

func TestSimilarityTransformGivesAKnownTransformBack(t *testing.T) {
	for _, c := range []struct{ angle, scale, tx, ty float64 }{
		{0, 1, 0, 0},
		{0.3, 2.5, 400, -120},
		{-1.2, 0.4, -33.5, 71.25},
		{math.Pi, 3, 1000, 2000},
		{math.Pi / 2, 1, 5, 5},
	} {
		// The landmarks are the template moved by a known transform;
		// what takes them back to the template is its inverse.
		forward := similarity(c.angle, c.scale, c.tx, c.ty)
		var landmarks [5][2]float64
		for i, p := range faceTemplate {
			landmarks[i] = apply(forward, p)
		}
		got := similarityTransform(landmarks, faceTemplate)
		for i, p := range faceTemplate {
			back := apply(got, landmarks[i])
			if !within(back[0], p[0], 1e-6) || !within(back[1], p[1], 1e-6) {
				t.Errorf("%+v: landmark %d lands at %v, want %v", c, i, back, p)
			}
		}
		// And from the template to the landmarks it is the transform
		// itself, number for number.
		got = similarityTransform(faceTemplate, landmarks)
		for r := 0; r < 2; r++ {
			for k := 0; k < 3; k++ {
				if !within(got[r][k], forward[r][k], 1e-6) {
					t.Errorf("%+v: transform = %v, want %v", c, got, forward)
				}
			}
		}
	}

	// A mirrored face is not turned into a mirror image: the answer
	// stays a rotation with a positive scale.
	var mirrored [5][2]float64
	for i, p := range faceTemplate {
		mirrored[i] = [2]float64{112 - p[0], p[1]}
	}
	m := similarityTransform(mirrored, faceTemplate)
	if det := m[0][0]*m[1][1] - m[0][1]*m[1][0]; det <= 0 {
		t.Errorf("a mirrored face gave a transform that mirrors (determinant %v)", det)
	}
	// Five landmarks on one spot give a shift and nothing else.
	var spot [5][2]float64
	for i := range spot {
		spot[i] = [2]float64{10, 20}
	}
	m = similarityTransform(spot, faceTemplate)
	if m[0][0] != 1 || m[0][1] != 0 || m[1][0] != 0 || m[1][1] != 1 {
		t.Errorf("landmarks on one spot gave %v", m)
	}
}

// dotColours tell the five dots apart: each is brightest in a
// different mix of the three colours.
var dotColours = [5]color.RGBA{
	{255, 0, 0, 255}, {0, 255, 0, 255}, {0, 0, 255, 255}, {255, 255, 0, 255}, {0, 255, 255, 255},
}

func TestAlignFacePutsTheLandmarksOnTheTemplate(t *testing.T) {
	for _, c := range []struct{ angle, scale, tx, ty float64 }{
		{0, 1, 0, 0},
		{0.35, 2.2, 300, 40},
		{-0.6, 1.5, 120, 260},
	} {
		forward := similarity(c.angle, c.scale, c.tx, c.ty)
		img := image.NewRGBA(image.Rect(0, 0, 800, 600))
		var landmarks [5][2]float64
		for i, p := range faceTemplate {
			landmarks[i] = apply(forward, p)
			// A dot of radius 3 scaled with the face.
			rad := 3 * c.scale
			for y := int(landmarks[i][1] - rad - 1); y <= int(landmarks[i][1]+rad+1); y++ {
				for x := int(landmarks[i][0] - rad - 1); x <= int(landmarks[i][0]+rad+1); x++ {
					if math.Hypot(float64(x)-landmarks[i][0], float64(y)-landmarks[i][1]) <= rad {
						img.SetRGBA(x, y, dotColours[i])
					}
				}
			}
		}
		out := alignFace(img, landmarks)
		if len(out) != 3*112*112 {
			t.Fatalf("%d numbers, want 3*112*112", len(out))
		}
		const plane = 112 * 112
		for i, want := range faceTemplate {
			// The centre of the pixels that have this dot's colour.
			var sx, sy, n float64
			for p := 0; p < plane; p++ {
				r, g, b := out[p] > 128, out[plane+p] > 128, out[2*plane+p] > 128
				col := dotColours[i]
				if r == (col.R > 0) && g == (col.G > 0) && b == (col.B > 0) {
					sx += float64(p % 112)
					sy += float64(p / 112)
					n++
				}
			}
			if n == 0 {
				t.Errorf("%+v: dot %d is not in the aligned face", c, i)
				continue
			}
			if !within(sx/n, want[0], 1) || !within(sy/n, want[1], 1) {
				t.Errorf("%+v: dot %d is at %.2f, %.2f, want within 1 px of %v", c, i, sx/n, sy/n, want)
			}
		}
	}
}

func uniform(w, h int, c color.RGBA) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for i := 0; i < len(img.Pix); i += 4 {
		img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = c.R, c.G, c.B, c.A
	}
	return img
}

func TestAlignFaceIsRGBAndZeroOutside(t *testing.T) {
	const plane = 112 * 112
	// A pure red picture, the face exactly where the template is.
	out := alignFace(uniform(112, 112, color.RGBA{255, 0, 0, 255}), faceTemplate)
	for p := 0; p < plane; p++ {
		if out[p] < 254.99 || out[plane+p] != 0 || out[2*plane+p] != 0 {
			t.Fatalf("pixel %d = %v, %v, %v; want plane 0 (red) 255 and planes 1 and 2 zero",
				p, out[p], out[plane+p], out[2*plane+p])
		}
	}
	// The same through a picture that is not RGBA (what a JPEG decodes to).
	ycc := image.NewYCbCr(image.Rect(0, 0, 112, 112), image.YCbCrSubsampleRatio420)
	y, cb, cr := color.RGBToYCbCr(255, 0, 0)
	for i := range ycc.Y {
		ycc.Y[i] = y
	}
	for i := range ycc.Cb {
		ycc.Cb[i], ycc.Cr[i] = cb, cr
	}
	out = alignFace(ycc, faceTemplate)
	if out[plane/2] < 250 || out[plane+plane/2] > 5 || out[2*plane+plane/2] > 5 {
		t.Errorf("a red YCbCr picture gave %v, %v, %v", out[plane/2], out[plane+plane/2], out[2*plane+plane/2])
	}

	// A face half out of the picture: what lies outside is zero.
	var shifted [5][2]float64
	for i, p := range faceTemplate {
		shifted[i] = [2]float64{p[0] - 56, p[1]}
	}
	out = alignFace(uniform(112, 112, color.RGBA{200, 200, 200, 255}), shifted)
	if left, right := out[56*112+10], out[56*112+100]; left != 0 || !within(float64(right), 200, 0.01) {
		t.Errorf("left = %v (outside the picture, want 0), right = %v (inside, want 200)", left, right)
	}
}

func TestFillFinderInputIsBGRTopLeftAndPaddedWithZero(t *testing.T) {
	const plane = faceFinderSize * faceFinderSize
	dst := make([]float32, 3*plane)
	for i := range dst {
		dst[i] = 99 // what a picture before left behind
	}
	// A pure red picture of 200x100, as it is.
	src := uniform(200, 100, color.RGBA{255, 0, 0, 255})
	fillFinderInput(dst, src, src.Rect, 200, 100)
	for _, p := range []int{0, 199, 99*faceFinderSize + 199} {
		if dst[p] != 0 || dst[plane+p] != 0 || dst[2*plane+p] != 255 {
			t.Fatalf("pixel %d = %v, %v, %v; want plane 2 (red) 255 and planes 0 and 1 zero (BGR)",
				p, dst[p], dst[plane+p], dst[2*plane+p])
		}
	}
	// Right of it and below it: zero in every plane.
	for _, p := range []int{200, 100 * faceFinderSize, plane - 1} {
		if dst[p] != 0 || dst[plane+p] != 0 || dst[2*plane+p] != 0 {
			t.Errorf("pixel %d outside the picture = %v, %v, %v; want zero", p, dst[p], dst[plane+p], dst[2*plane+p])
		}
	}
	// Blue goes to plane 0.
	src = uniform(64, 64, color.RGBA{0, 0, 255, 255})
	fillFinderInput(dst, src, src.Rect, 64, 64)
	if dst[0] != 255 || dst[plane] != 0 || dst[2*plane] != 0 {
		t.Errorf("a blue picture gave %v, %v, %v", dst[0], dst[plane], dst[2*plane])
	}

	// Scaled down, a part of the picture: the left half is white and
	// the right half black, 1280 wide; the right half alone is black.
	src = uniform(1280, 640, color.RGBA{0, 0, 0, 255})
	for y := 0; y < 640; y++ {
		for x := 0; x < 640; x++ {
			src.SetRGBA(x, y, color.RGBA{255, 255, 255, 255})
		}
	}
	fillFinderInput(dst, src, src.Rect, 640, 320)
	if dst[10] != 255 || dst[630] != 0 || dst[319*faceFinderSize+10] != 255 || dst[320*faceFinderSize+10] != 0 {
		t.Errorf("the scaled picture is not where it belongs: %v %v %v %v",
			dst[10], dst[630], dst[319*faceFinderSize+10], dst[320*faceFinderSize+10])
	}
	fillFinderInput(dst, src, image.Rect(640, 0, 1280, 640), 640, 640)
	if dst[10] != 0 || dst[plane-1] != 0 {
		t.Errorf("the right half alone is not black")
	}
	// Every pixel counts when scaling down: a checkerboard is grey.
	src = image.NewRGBA(image.Rect(0, 0, 128, 128))
	for y := 0; y < 128; y++ {
		for x := 0; x < 128; x++ {
			if (x+y)%2 == 0 {
				src.SetRGBA(x, y, color.RGBA{255, 255, 255, 255})
			}
		}
	}
	fillFinderInput(dst, src, src.Rect, 64, 64)
	if !within(float64(dst[5*faceFinderSize+5]), 127.5, 0.01) {
		t.Errorf("a checkerboard scaled to half is %v, want 127.5", dst[5*faceFinderSize+5])
	}
}

// fakeFaces is the two models as a test wants them.
type fakeFaces struct {
	// answer gives the faces for one run of the finder, in pixels of
	// its input, from the run's number and the input.
	answer func(run int, input []float32) []detecttest.FinderFace
	runs   int
	// embedded is every aligned face the embedder was given.
	embedded [][]float32
	embedErr error
	size     int
}

func (f *fakeFaces) find(input []float32) (map[string][]float32, error) {
	faces := f.answer(f.runs, input)
	f.runs++
	out := map[string][]float32{}
	for _, o := range detecttest.FaceFinderOutputs(faces...) {
		n := 1
		for _, d := range o.Dims {
			n *= int(d)
		}
		v := make([]float32, n)
		for i, x := range o.Values {
			v[i] = x
		}
		out[o.Name] = v
	}
	return out, nil
}

func (f *fakeFaces) embed(input []float32) ([]float32, error) {
	if f.embedErr != nil {
		return nil, f.embedErr
	}
	f.embedded = append(f.embedded, append([]float32(nil), input...))
	size := f.size
	if size == 0 {
		size = proto.FaceEmbeddingSize
	}
	out := make([]float32, size)
	// The answer depends on the face: its mean red, green and blue.
	const plane = faceAlignedSize * faceAlignedSize
	for c := 0; c < 3 && c < size; c++ {
		var sum float64
		for _, v := range input[c*plane : (c+1)*plane] {
			sum += float64(v)
		}
		out[c] = float32(sum/plane) + 1
	}
	return out, nil
}

func jpegOf(t testing.TB, img image.Image) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func faceInput() []float32 { return make([]float32, 3*faceFinderSize*faceFinderSize) }

func length(v []float32) float64 {
	var sum float64
	for _, x := range v {
		sum += float64(x) * float64(x)
	}
	return math.Sqrt(sum)
}

func TestFindFacesWholePicture(t *testing.T) {
	// 1280x960 is scaled by a half for the finder, so a face it sees
	// at 100,80 of 80x80 is at 200,160 of 160x160 in the picture.
	seen := detecttest.FinderFace{X: 100, Y: 80, W: 80, H: 80, Score: 0.9}
	m := &fakeFaces{answer: func(int, []float32) []detecttest.FinderFace { return []detecttest.FinderFace{seen} }}
	img := uniform(1280, 960, color.RGBA{0, 0, 200, 255})
	// The face's own pixels are red, so the embedder can be seen to
	// have been given this part of the picture, in RGB.
	for y := 160; y < 320; y++ {
		for x := 200; x < 360; x++ {
			img.SetRGBA(x, y, color.RGBA{250, 0, 0, 255})
		}
	}
	res := findFaces(m, faceInput(), proto.FacesRequest{ID: 41}, jpegOf(t, img))
	if res.Error != "" || res.ID != 41 || res.Width != 1280 || res.Height != 960 || len(res.Faces) != 1 {
		t.Fatalf("result = %+v", res)
	}
	if m.runs != 1 {
		t.Errorf("the finder ran %d times, want once", m.runs)
	}
	f := res.Faces[0]
	want := [4]float64{200.0 / 1280, 160.0 / 960, 160.0 / 1280, 160.0 / 960}
	for i := range want {
		if !within(f.Box[i], want[i], 1e-3) {
			t.Errorf("box = %v, want %v", f.Box, want)
			break
		}
	}
	if !within(f.Score, 0.9, 1e-5) {
		t.Errorf("score = %v", f.Score)
	}
	for k, p := range seen.Landmarks() {
		if !within(f.Landmarks[k][0], p[0]*2/1280, 1e-3) || !within(f.Landmarks[k][1], p[1]*2/960, 1e-3) {
			t.Errorf("landmark %d = %v, want %v, %v", k, f.Landmarks[k], p[0]*2/1280, p[1]*2/960)
		}
	}
	if len(f.Embedding) != proto.FaceEmbeddingSize || !within(length(f.Embedding), 1, 1e-5) {
		t.Errorf("the embedding has %d numbers of length %v, want 128 of length 1", len(f.Embedding), length(f.Embedding))
	}
	// Mostly red: the aligned face was cut from the red part, at full
	// resolution, red first.
	if !(f.Embedding[0] > 0.99 && f.Embedding[1] < 0.1 && f.Embedding[2] < 0.1) {
		t.Errorf("the embedder did not get the face's own pixels in RGB: %v", f.Embedding[:3])
	}
	if len(m.embedded) != 1 || len(m.embedded[0]) != 3*112*112 {
		t.Fatalf("the embedder was given %d pictures", len(m.embedded))
	}
}

func TestFindFacesSecondLookForACloseFace(t *testing.T) {
	// Nothing at the first look; the second, at half the size, finds a
	// face that fills the picture.
	var sizes []bool
	m := &fakeFaces{answer: func(run int, input []float32) []detecttest.FinderFace {
		// Is there picture at 400,400 of the input? Only at the
		// first look: the second fits 320x320.
		sizes = append(sizes, input[2*faceFinderSize*faceFinderSize+400*faceFinderSize+400] > 0)
		if run == 0 {
			return nil
		}
		return []detecttest.FinderFace{{X: 40, Y: 30, W: 240, H: 260, Score: 0.95}}
	}}
	img := uniform(1280, 1280, color.RGBA{180, 120, 100, 255})
	res := findFaces(m, faceInput(), proto.FacesRequest{}, jpegOf(t, img))
	if res.Error != "" || len(res.Faces) != 1 {
		t.Fatalf("result = %+v", res)
	}
	if len(sizes) != 2 || !sizes[0] || sizes[1] {
		t.Errorf("the looks were %v, want one at 640 and one that fits 320", sizes)
	}
	// 320 of 1280: a factor of four.
	want := [4]float64{160.0 / 1280, 120.0 / 1280, 960.0 / 1280, 1040.0 / 1280}
	for i := range want {
		if !within(res.Faces[0].Box[i], want[i], 1e-3) {
			t.Errorf("box = %v, want %v", res.Faces[0].Box, want)
			break
		}
	}

	// A small picture in which nothing is found is not looked at twice.
	m = &fakeFaces{answer: func(int, []float32) []detecttest.FinderFace { return nil }}
	res = findFaces(m, faceInput(), proto.FacesRequest{}, jpegOf(t, uniform(300, 200, color.RGBA{9, 9, 9, 255})))
	if res.Error != "" || len(res.Faces) != 0 || res.Faces == nil || m.runs != 1 {
		t.Errorf("result = %+v after %d runs, want no faces after one", res, m.runs)
	}
}

func TestFindFacesRegionsSmallFacesAndTheEightLargest(t *testing.T) {
	img := uniform(2000, 1000, color.RGBA{100, 100, 100, 255})
	data := jpegOf(t, img)

	// Two regions that overlap, each 600x600 of the picture (so the
	// finder sees them as they are): the same face is in both.
	t.Run("one face in two regions", func(t *testing.T) {
		m := &fakeFaces{answer: func(run int, _ []float32) []detecttest.FinderFace {
			if run == 0 { // region at x 200: the face at 500..600 of the picture
				return []detecttest.FinderFace{{X: 300, Y: 100, W: 100, H: 120, Score: 0.9}}
			}
			// region at x 400: the same face, seen a little differently
			return []detecttest.FinderFace{{X: 102, Y: 101, W: 100, H: 120, Score: 0.8}}
		}}
		res := findFaces(m, faceInput(), proto.FacesRequest{Regions: [][4]float64{
			{0.1, 0.2, 0.3, 0.6}, {0.2, 0.2, 0.3, 0.6},
		}}, data)
		if res.Error != "" || len(res.Faces) != 1 || m.runs != 2 {
			t.Fatalf("result = %+v after %d runs, want one face after two", res, m.runs)
		}
		f := res.Faces[0]
		want := [4]float64{500.0 / 2000, 300.0 / 1000, 100.0 / 2000, 120.0 / 1000}
		for i := range want {
			if !within(f.Box[i], want[i], 1e-3) {
				t.Errorf("box = %v, want %v (the better of the two, in fractions of the whole picture)", f.Box, want)
				break
			}
		}
		if !within(f.Score, 0.9, 1e-5) {
			t.Errorf("score = %v, want the better one's", f.Score)
		}
	})

	t.Run("a region is kept inside the picture and an empty one skipped", func(t *testing.T) {
		m := &fakeFaces{answer: func(int, []float32) []detecttest.FinderFace {
			return []detecttest.FinderFace{{X: 10, Y: 10, W: 80, H: 80, Score: 0.9}}
		}}
		res := findFaces(m, faceInput(), proto.FacesRequest{Regions: [][4]float64{
			{0.9, 0.8, 0.5, 0.5},      // sticks out: 200x200 at 1800,800
			{1.5, 1.5, 0.2, 0.2},      // wholly outside
			{0.5, 0.5, 0, 0},          // nothing
			{math.NaN(), 0, 0.5, 0.5}, // not a region
		}}, data)
		if res.Error != "" || len(res.Faces) != 1 || m.runs != 1 {
			t.Fatalf("result = %+v after %d runs", res, m.runs)
		}
		if b := res.Faces[0].Box; !within(b[0], 1810.0/2000, 1e-3) || !within(b[1], 810.0/1000, 1e-3) {
			t.Errorf("box = %v, want it at 1810, 810 of the picture", b)
		}
	})

	t.Run("small faces are dropped and the eight largest kept", func(t *testing.T) {
		m := &fakeFaces{answer: func(int, []float32) []detecttest.FinderFace {
			var faces []detecttest.FinderFace
			// Ten faces side by side in a region the finder sees as
			// it is, from 30 px wide up; under 40 px is too small.
			for i := 0; i < 10; i++ {
				side := float64(30 + 4*i)
				faces = append(faces, detecttest.FinderFace{X: float64(10 + 62*i), Y: 20 + float64(i%2)*100, W: side, H: side + 10, Score: 0.9})
			}
			// And one wide but flat: its shorter side is too short.
			faces = append(faces, detecttest.FinderFace{X: 20, Y: 400, W: 200, H: 39, Score: 0.99})
			return faces
		}}
		res := findFaces(m, faceInput(), proto.FacesRequest{Regions: [][4]float64{{0, 0, 0.32, 0.64}}}, data)
		if res.Error != "" {
			t.Fatal(res.Error)
		}
		// Sides 30, 34, 38 are too small; 42 ... 66 are seven faces.
		if len(res.Faces) != 7 {
			t.Fatalf("%d faces, want the 7 that are at least 40 px", len(res.Faces))
		}
		for i := 1; i < len(res.Faces); i++ {
			a, b := res.Faces[i-1].Box, res.Faces[i].Box
			if a[2]*a[3] < b[2]*b[3] {
				t.Errorf("the faces are not largest first")
			}
		}
		if w := res.Faces[0].Box[2] * 2000; !within(w, 66, 0.5) {
			t.Errorf("the largest face is %v px wide, want 66", w)
		}

		// Twelve that are all large enough: eight are kept.
		m = &fakeFaces{answer: func(int, []float32) []detecttest.FinderFace {
			var faces []detecttest.FinderFace
			for i := 0; i < 12; i++ {
				side := float64(40 + i)
				faces = append(faces, detecttest.FinderFace{X: float64(10 + 150*(i%4)), Y: float64(10 + 150*(i/4)), W: side, H: side, Score: 0.9})
			}
			return faces
		}}
		res = findFaces(m, faceInput(), proto.FacesRequest{Regions: [][4]float64{{0, 0, 0.32, 0.64}}}, data)
		if len(res.Faces) != 8 {
			t.Fatalf("%d faces, want 8", len(res.Faces))
		}
		if w := res.Faces[7].Box[2] * 2000; !within(w, 44, 0.5) {
			t.Errorf("the smallest face kept is %v px wide, want 44 (the four smallest are left out)", w)
		}
	})
}

func TestFindFacesFailuresAreSentences(t *testing.T) {
	one := func(int, []float32) []detecttest.FinderFace {
		return []detecttest.FinderFace{{X: 10, Y: 10, W: 80, H: 80, Score: 0.9}}
	}
	good := jpegOf(t, uniform(320, 240, color.RGBA{50, 60, 70, 255}))

	res := findFaces(&fakeFaces{answer: one}, faceInput(), proto.FacesRequest{ID: 7}, []byte("this is not a picture"))
	if res.ID != 7 || res.Error != "The picture could not be read: it is not a JPEG the recorder can open." || len(res.Faces) != 0 {
		t.Errorf("not a picture: %+v", res)
	}
	res = findFaces(&fakeFaces{answer: one}, faceInput(), proto.FacesRequest{}, good[:len(good)/2])
	if !strings.HasPrefix(res.Error, "The picture could not be read") || len(res.Faces) != 0 {
		t.Errorf("half a picture: %+v", res)
	}
	res = findFaces(&fakeFaces{answer: one}, faceInput(), proto.FacesRequest{}, nil)
	if !strings.HasPrefix(res.Error, "The picture could not be read") {
		t.Errorf("no picture: %+v", res)
	}

	res = findFaces(&fakeFaces{answer: one, embedErr: errors.New("The face model failed on a face: boom.")},
		faceInput(), proto.FacesRequest{}, good)
	if res.Error != "The face model failed on a face: boom." || len(res.Faces) != 0 {
		t.Errorf("a failing embedder: %+v", res)
	}
	res = findFaces(&fakeFaces{answer: one, size: 64}, faceInput(), proto.FacesRequest{}, good)
	if res.Error != "The face model described a face with 64 numbers, not the 128 expected." || len(res.Faces) != 0 {
		t.Errorf("a short embedding: %+v", res)
	}
	if _, err := unitLength(make([]float32, 128)); err == nil {
		t.Errorf("an embedding of zeros was accepted")
	}
}

func info(name string, dims ...int64) tensorInfo {
	return tensorInfo{name: name, floats: true, dims: dims}
}

func finderInfo() (ins, outs []tensorInfo) {
	ins = []tensorInfo{info("input", 1, 3, 640, 640)}
	for _, o := range detecttest.FaceFinderOutputs() {
		outs = append(outs, info(o.Name, o.Dims...))
	}
	return ins, outs
}

func TestCheckFinderInfo(t *testing.T) {
	ins, outs := finderInfo()
	if err := checkFinderInfo(ins, outs); err != nil {
		t.Fatalf("the right shapes: %v", err)
	}
	// Open dimensions are accepted: the input is given at 640x640
	// anyway, and an open output is checked when the model has run.
	open := append([]tensorInfo(nil), outs...)
	open[0] = info("cls_8", -1, -1, 1)
	if err := checkFinderInfo([]tensorInfo{info("input", -1, 3, -1, -1)}, open); err != nil {
		t.Errorf("open dimensions: %v", err)
	}

	without := func(name string) []tensorInfo {
		var out []tensorInfo
		for _, o := range outs {
			if o.name != name {
				out = append(out, o)
			}
		}
		return out
	}
	change := func(name string, to tensorInfo) []tensorInfo {
		out := append([]tensorInfo(nil), outs...)
		for i := range out {
			if out[i].name == name {
				out[i] = to
			}
		}
		return out
	}
	const p = "The face finder file is not the model this recorder expects: "
	cases := []struct {
		name      string
		ins, outs []tensorInfo
		want      string
	}{
		{"another model", []tensorInfo{info("images", 1, 3, 640, 640)}, []tensorInfo{info("scores", 1, 100), info("boxes", 1, 100, 4)},
			p + "it has no output named cls_8 (it has: boxes, scores)."},
		{"one output missing", ins, without("kps_16"),
			p + "it has no output named kps_16 (it has: bbox_16, bbox_32, bbox_8, cls_16, cls_32, cls_8, kps_32, kps_8, obj_16, obj_32, obj_8)."},
		{"no outputs", ins, nil, p + "it has no output named cls_8 (it has: none)."},
		{"input size", []tensorInfo{info("input", 1, 3, 320, 320)}, outs, p + "its input is [1 3 320 320], not [1 3 640 640]."},
		{"input rank", []tensorInfo{info("input", 3, 640, 640)}, outs, p + "its input is [3 640 640], not [1 3 640 640]."},
		{"two inputs", []tensorInfo{info("a", 1, 3, 640, 640), info("b", 1)}, outs, p + "it has 2 inputs, not one."},
		{"no input", nil, outs, p + "it has 0 inputs, not one."},
		{"input type", []tensorInfo{{name: "input", dims: []int64{1, 3, 640, 640}}}, outs,
			p + "its input input is not a tensor of 32-bit floats."},
		{"output type", ins, change("obj_32", tensorInfo{name: "obj_32", dims: []int64{1, 400, 1}}),
			p + "its output obj_32 is not a tensor of 32-bit floats."},
		{"output size", ins, change("bbox_16", info("bbox_16", 1, 1600, 5)),
			p + "its output bbox_16 is [1 1600 5], which is 8000 numbers and not the 6400 expected."},
	}
	for _, c := range cases {
		err := checkFinderInfo(c.ins, c.outs)
		if err == nil || err.Error() != c.want {
			t.Errorf("%s: %v\nwant %s", c.name, err, c.want)
		}
	}
}

func TestCheckEmbedderInfo(t *testing.T) {
	in := []tensorInfo{info("data", 1, 3, 112, 112)}
	if err := checkEmbedderInfo(in, []tensorInfo{info("fc1", 1, 128)}); err != nil {
		t.Fatalf("the right shapes: %v", err)
	}
	if err := checkEmbedderInfo([]tensorInfo{info("data", -1, 3, 112, 112)}, []tensorInfo{info("fc1", -1, 128)}); err != nil {
		t.Errorf("open dimensions: %v", err)
	}
	const p = "The face recognition file is not the model this recorder expects: "
	cases := []struct {
		name      string
		ins, outs []tensorInfo
		want      string
	}{
		{"64 numbers", in, []tensorInfo{info("fc1", 1, 64)}, p + "its output is [1 64], which is 64 numbers and not the 128 expected."},
		{"input size", []tensorInfo{info("data", 1, 3, 160, 160)}, []tensorInfo{info("fc1", 1, 128)},
			p + "its input is [1 3 160 160], not [1 3 112 112]."},
		{"two outputs", in, []tensorInfo{info("fc1", 1, 128), info("aux", 1, 2)}, p + "it has 2 outputs, not one (it has: aux, fc1)."},
		{"no output", in, nil, p + "it has 0 outputs, not one (it has: none)."},
		{"output type", in, []tensorInfo{{name: "fc1", dims: []int64{1, 128}}}, p + "its output fc1 is not a tensor of 32-bit floats."},
		{"two inputs", append(in, in[0]), []tensorInfo{info("fc1", 1, 128)}, p + "it has 2 inputs, not one."},
	}
	for _, c := range cases {
		err := checkEmbedderInfo(c.ins, c.outs)
		if err == nil || err.Error() != c.want {
			t.Errorf("%s: %v\nwant %s", c.name, err, c.want)
		}
	}
}
