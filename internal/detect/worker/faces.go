package worker

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"image/jpeg"
	"math"
	"sort"

	"github.com/bluenviron/mediamtx/internal/detect/proto"
)

// Fixed values of face recognition. They are not settings.
const (
	// faceFinderSize is the width and height of the finder's input.
	faceFinderSize = 640
	// faceCloseSize is what a picture is scaled to fit for the second
	// look, for a face too large for the finder's range.
	faceCloseSize = 320
	// faceAlignedSize is the width and height of the picture of one
	// face the embedder takes.
	faceAlignedSize = 112
	// faceMinScore is the lowest score of a face that is kept.
	faceMinScore = 0.7
	// faceNMSIoU is the overlap from which two boxes are one face.
	faceNMSIoU = 0.3
	// faceMinSide is the shorter side, in pixels of the original
	// picture, below which a face is too small to describe.
	faceMinSide = 40
	// faceMax is how many faces one request answers with, the largest.
	faceMax = 8
	// faceMaxPixels is the largest picture a faces request may hold.
	faceMaxPixels = 34_000_000
)

// faceStrides are the three scales the finder answers at.
var faceStrides = [3]int{8, 16, 32}

// faceFinderOutputs are the finder's twelve outputs, by name.
var faceFinderOutputs = []string{
	"cls_8", "cls_16", "cls_32",
	"obj_8", "obj_16", "obj_32",
	"bbox_8", "bbox_16", "bbox_32",
	"kps_8", "kps_16", "kps_32",
}

// faceTemplate is where the five landmarks of a face belong in the
// 112x112 picture the embedder takes: right eye, left eye, tip of the
// nose, right and left corner of the mouth.
var faceTemplate = [5][2]float64{
	{38.2946, 51.6963}, {73.5318, 51.5014}, {56.0252, 71.7366}, {41.5493, 92.3655}, {70.7299, 92.2041},
}

// rawFace is one face as the finder gives it, in pixels: of the
// finder's input after decodeYuNet, of the original picture after
// findFaces has mapped it back.
type rawFace struct {
	box       [4]float64 // x, y, width, height
	score     float32
	landmarks [5][2]float64
}

func clampUnit(v float32) float32 {
	switch {
	case !(v > 0): // also not a number
		return 0
	case v > 1:
		return 1
	}
	return v
}

// yuNetOutputSize is how many numbers a finder output holds for an
// input of inputW x inputH: per cell one (cls, obj), four (bbox) or
// ten (kps).
func yuNetOutputSize(name string, inputW, inputH int) (int, bool) {
	for _, s := range faceStrides {
		n := (inputW / s) * (inputH / s)
		switch name {
		case fmt.Sprintf("cls_%d", s), fmt.Sprintf("obj_%d", s):
			return n, true
		case fmt.Sprintf("bbox_%d", s):
			return 4 * n, true
		case fmt.Sprintf("kps_%d", s):
			return 10 * n, true
		}
	}
	return 0, false
}

// checkYuNet reports, in a sentence, a finder answer that does not
// have the twelve outputs in their sizes.
func checkYuNet(out map[string][]float32, inputW, inputH int) error {
	for _, name := range faceFinderOutputs {
		want, _ := yuNetOutputSize(name, inputW, inputH)
		got, ok := out[name]
		if !ok {
			return fmt.Errorf("The face finder gave no output named %s.", name) //nolint:revive,staticcheck
		}
		if len(got) != want {
			return fmt.Errorf("The face finder's output %s has %d numbers, not the %d expected.", name, len(got), want) //nolint:revive,staticcheck
		}
	}
	return nil
}

// decodeYuNet turns the finder's twelve outputs into faces, in pixels
// of its input: the faces scoring minScore or more, the best first,
// with those dropped that overlap a better one by more than nmsIoU.
// An output that is missing or too short gives no faces at its stride.
func decodeYuNet(out map[string][]float32, inputW, inputH int, minScore, nmsIoU float32) []rawFace {
	var faces []rawFace
	for _, s := range faceStrides {
		cols, rows := inputW/s, inputH/s
		n := cols * rows
		cls, obj := out[fmt.Sprintf("cls_%d", s)], out[fmt.Sprintf("obj_%d", s)]
		bbox, kps := out[fmt.Sprintf("bbox_%d", s)], out[fmt.Sprintf("kps_%d", s)]
		if n == 0 || len(cls) < n || len(obj) < n || len(bbox) < 4*n || len(kps) < 10*n {
			continue
		}
		fs := float64(s)
		for r := 0; r < rows; r++ {
			for c := 0; c < cols; c++ {
				idx := r*cols + c
				score := float32(math.Sqrt(float64(clampUnit(cls[idx]) * clampUnit(obj[idx]))))
				if score < minScore {
					continue
				}
				cx := (float64(c) + float64(bbox[idx*4])) * fs
				cy := (float64(r) + float64(bbox[idx*4+1])) * fs
				w := math.Exp(float64(bbox[idx*4+2])) * fs
				h := math.Exp(float64(bbox[idx*4+3])) * fs
				if !finite(cx, cy, w, h) {
					continue
				}
				f := rawFace{box: [4]float64{cx - w/2, cy - h/2, w, h}, score: score}
				ok := true
				for k := 0; k < 5; k++ {
					x := (float64(kps[idx*10+2*k]) + float64(c)) * fs
					y := (float64(kps[idx*10+2*k+1]) + float64(r)) * fs
					if !finite(x, y) {
						ok = false
						break
					}
					f.landmarks[k] = [2]float64{x, y}
				}
				if ok {
					faces = append(faces, f)
				}
			}
		}
	}
	return dropFaceOverlaps(faces, nmsIoU)
}

func finite(vs ...float64) bool {
	for _, v := range vs {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return false
		}
	}
	return true
}

// faceIoU is how much two boxes overlap: the area they share over the
// area they cover together.
func faceIoU(a, b [4]float64) float64 {
	x1, y1 := math.Max(a[0], b[0]), math.Max(a[1], b[1])
	x2, y2 := math.Min(a[0]+a[2], b[0]+b[2]), math.Min(a[1]+a[3], b[1]+b[3])
	if x2 <= x1 || y2 <= y1 {
		return 0
	}
	inter := (x2 - x1) * (y2 - y1)
	union := a[2]*a[3] + b[2]*b[3] - inter
	if union <= 0 {
		return 0
	}
	return inter / union
}

// dropFaceOverlaps sorts the faces best first and drops each that
// overlaps a better one by more than maxIoU.
func dropFaceOverlaps(faces []rawFace, maxIoU float32) []rawFace {
	sort.SliceStable(faces, func(i, j int) bool { return faces[i].score > faces[j].score })
	var kept []rawFace
	for _, f := range faces {
		dup := false
		for _, k := range kept {
			if faceIoU(f.box, k.box) > float64(maxIoU) {
				dup = true
				break
			}
		}
		if !dup {
			kept = append(kept, f)
		}
	}
	return kept
}

// similarityTransform returns the rotation, uniform scale and shift
// (no mirroring) that best takes src to dst in the least-squares
// sense, as the 2x3 matrix m with
//
//	x' = m[0][0]*x + m[0][1]*y + m[0][2]
//	y' = m[1][0]*x + m[1][1]*y + m[1][2]
//
// It is the closed form of Umeyama's method with the rotation kept a
// rotation. Points that all lie on one spot give a shift only.
func similarityTransform(src, dst [5][2]float64) [2][3]float64 {
	var ms, md [2]float64
	for i := range src {
		ms[0] += src[i][0]
		ms[1] += src[i][1]
		md[0] += dst[i][0]
		md[1] += dst[i][1]
	}
	n := float64(len(src))
	ms[0], ms[1], md[0], md[1] = ms[0]/n, ms[1]/n, md[0]/n, md[1]/n

	var a, b, spread float64
	for i := range src {
		sx, sy := src[i][0]-ms[0], src[i][1]-ms[1]
		dx, dy := dst[i][0]-md[0], dst[i][1]-md[1]
		a += sx*dx + sy*dy
		b += sx*dy - sy*dx
		spread += sx*sx + sy*sy
	}
	cos, sin := 1.0, 0.0 // scale times the cosine and the sine of the turn
	if spread > 1e-12 {
		cos, sin = a/spread, b/spread
	}
	return [2][3]float64{
		{cos, -sin, md[0] - (cos*ms[0] - sin*ms[1])},
		{sin, cos, md[1] - (sin*ms[0] + cos*ms[1])},
	}
}

// toRGBA returns the picture as packed RGBA whose first pixel is at
// 0,0. A picture that already is one is returned as it is.
func toRGBA(img image.Image) *image.RGBA {
	if r, ok := img.(*image.RGBA); ok && r.Rect.Min == (image.Point{}) {
		return r
	}
	b := img.Bounds()
	out := image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(out, out.Rect, img, b.Min, draw.Src)
	return out
}

// alignFace cuts one face out of the picture, turned, scaled and
// shifted so that its five landmarks (in pixels of the picture) lie
// where the embedder expects them. The answer is the embedder's input:
// 3*112*112 numbers, the red plane, then green, then blue, each 0..255.
// It is sampled from the picture with bilinear interpolation; what
// lies outside the picture is zero.
func alignFace(img image.Image, landmarks [5][2]float64) []float32 {
	const size = faceAlignedSize
	src := toRGBA(img)
	w, h := src.Rect.Dx(), src.Rect.Dy()
	m := similarityTransform(landmarks, faceTemplate)
	out := make([]float32, 3*size*size)
	det := m[0][0]*m[0][0] + m[1][0]*m[1][0]
	if det < 1e-12 || !finite(det, m[0][2], m[1][2]) {
		return out
	}
	// The inverse: from a pixel of the answer to a place in the picture.
	ia, ib := m[0][0]/det, m[1][0]/det
	plane := size * size
	for v := 0; v < size; v++ {
		for u := 0; u < size; u++ {
			du, dv := float64(u)-m[0][2], float64(v)-m[1][2]
			x := ia*du + ib*dv
			y := -ib*du + ia*dv
			x0, y0 := math.Floor(x), math.Floor(y)
			if x0 < -1 || y0 < -1 || x0 >= float64(w) || y0 >= float64(h) {
				continue
			}
			fx, fy := x-x0, y-y0
			xi, yi := int(x0), int(y0)
			var rgb [3]float64
			for _, tap := range [4]struct {
				x, y int
				wt   float64
			}{
				{xi, yi, (1 - fx) * (1 - fy)},
				{xi + 1, yi, fx * (1 - fy)},
				{xi, yi + 1, (1 - fx) * fy},
				{xi + 1, yi + 1, fx * fy},
			} {
				if tap.wt == 0 || tap.x < 0 || tap.y < 0 || tap.x >= w || tap.y >= h {
					continue
				}
				o := tap.y*src.Stride + tap.x*4
				rgb[0] += tap.wt * float64(src.Pix[o])
				rgb[1] += tap.wt * float64(src.Pix[o+1])
				rgb[2] += tap.wt * float64(src.Pix[o+2])
			}
			i := v*size + u
			out[i] = float32(rgb[0])
			out[plane+i] = float32(rgb[1])
			out[2*plane+i] = float32(rgb[2])
		}
	}
	return out
}

// fillFinderInput writes the part rect of the picture, scaled to w x h
// (each source pixel counted once: the average of the pixels a target
// pixel covers), to the top left of the finder's input and zero
// everywhere else. The input is 3*640*640 numbers: the blue plane,
// then green, then red, each 0..255.
func fillFinderInput(dst []float32, src *image.RGBA, rect image.Rectangle, w, h int) {
	const size = faceFinderSize
	for i := range dst {
		dst[i] = 0
	}
	rect = rect.Intersect(src.Rect)
	if rect.Empty() || w < 1 || h < 1 {
		return
	}
	w, h = min(w, size), min(h, size)
	plane := size * size
	// span returns the source pixels [from, to) target pixel i covers.
	span := func(i, target, source int) (int, int) {
		from := i * source / target
		to := (i + 1) * source / target
		if to <= from {
			to = from + 1
		}
		return from, min(to, source)
	}
	sw, sh := rect.Dx(), rect.Dy()
	for y := 0; y < h; y++ {
		y0, y1 := span(y, h, sh)
		for x := 0; x < w; x++ {
			x0, x1 := span(x, w, sw)
			var r, g, b, n uint32
			for sy := y0; sy < y1; sy++ {
				o := (rect.Min.Y+sy-src.Rect.Min.Y)*src.Stride + (rect.Min.X+x0-src.Rect.Min.X)*4
				for sx := x0; sx < x1; sx++ {
					r += uint32(src.Pix[o])
					g += uint32(src.Pix[o+1])
					b += uint32(src.Pix[o+2])
					n++
					o += 4
				}
			}
			if n == 0 {
				continue
			}
			i := y*size + x
			dst[i] = float32(b) / float32(n)
			dst[plane+i] = float32(g) / float32(n)
			dst[2*plane+i] = float32(r) / float32(n)
		}
	}
}

// faceModels is the two models as the pipeline uses them. The real
// ones run in ONNX Runtime (faceSessions); tests give their own.
type faceModels interface {
	// find runs the finder on its input (see fillFinderInput) and
	// returns its twelve outputs by name.
	find(input []float32) (map[string][]float32, error)
	// embed runs the embedder on one aligned face (see alignFace) and
	// returns its numbers.
	embed(input []float32) ([]float32, error)
}

// regionRect turns a region given as fractions of the picture into
// pixels, kept inside the picture.
func regionRect(region [4]float64, w, h int) image.Rectangle {
	if !finite(region[0], region[1], region[2], region[3]) || region[2] <= 0 || region[3] <= 0 {
		return image.Rectangle{}
	}
	// Far outside the picture is outside it, whatever the numbers.
	for i, v := range region {
		region[i] = math.Max(-4, math.Min(4, v))
	}
	x0 := int(math.Round(region[0] * float64(w)))
	y0 := int(math.Round(region[1] * float64(h)))
	x1 := int(math.Round((region[0] + region[2]) * float64(w)))
	y1 := int(math.Round((region[1] + region[3]) * float64(h)))
	return image.Rect(clampInt(x0, 0, w), clampInt(y0, 0, h), clampInt(x1, 0, w), clampInt(y1, 0, h))
}

// scaledToFit returns the size of w x h scaled to fit a square of
// side, never enlarged, and the scale used.
func scaledToFit(w, h, side int) (int, int, float64) {
	scale := math.Min(1, math.Min(float64(side)/float64(w), float64(side)/float64(h)))
	sw := clampInt(int(math.Round(float64(w)*scale)), 1, side)
	sh := clampInt(int(math.Round(float64(h)*scale)), 1, side)
	return sw, sh, scale
}

// findInRegion runs the finder on one part of the picture and returns
// the faces in pixels of the whole picture. A part in which nothing is
// found is looked at once more, smaller, when it is large: a face that
// fills the picture is larger than the finder's range.
func findInRegion(m faceModels, input []float32, src *image.RGBA, rect image.Rectangle) ([]rawFace, error) {
	if rect.Dx() < 1 || rect.Dy() < 1 {
		return nil, nil
	}
	look := func(side int) ([]rawFace, int, int, error) {
		sw, sh, _ := scaledToFit(rect.Dx(), rect.Dy(), side)
		fillFinderInput(input, src, rect, sw, sh)
		out, err := m.find(input)
		if err != nil {
			return nil, 0, 0, err
		}
		if err := checkYuNet(out, faceFinderSize, faceFinderSize); err != nil {
			return nil, 0, 0, err
		}
		faces := decodeYuNet(out, faceFinderSize, faceFinderSize, faceMinScore, faceNMSIoU)
		// Back to pixels of the whole picture. The two sides are
		// rounded to whole pixels separately, so each has its own
		// scale.
		kx, ky := float64(rect.Dx())/float64(sw), float64(rect.Dy())/float64(sh)
		ox, oy := float64(rect.Min.X), float64(rect.Min.Y)
		for i := range faces {
			f := &faces[i]
			f.box = [4]float64{f.box[0]*kx + ox, f.box[1]*ky + oy, f.box[2] * kx, f.box[3] * ky}
			for k := range f.landmarks {
				f.landmarks[k] = [2]float64{f.landmarks[k][0]*kx + ox, f.landmarks[k][1]*ky + oy}
			}
		}
		return faces, sw, sh, nil
	}
	faces, sw, sh, err := look(faceFinderSize)
	if err != nil {
		return nil, err
	}
	if len(faces) == 0 && max(sw, sh) > faceCloseSize {
		faces, _, _, err = look(faceCloseSize)
		if err != nil {
			return nil, err
		}
	}
	return faces, nil
}

// decodeFacePicture decodes the JPEG of a faces request. Every failure
// is a sentence for a person.
func decodeFacePicture(data []byte) (*image.RGBA, error) {
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, errors.New("The picture could not be read: it is not a JPEG the recorder can open.") //nolint:revive,staticcheck
	}
	if cfg.Width < 1 || cfg.Height < 1 || cfg.Width*cfg.Height > faceMaxPixels {
		return nil, fmt.Errorf("The picture is too large to look for faces in (%dx%d).", cfg.Width, cfg.Height) //nolint:revive,staticcheck
	}
	img, err := jpeg.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, errors.New("The picture could not be read: it is not a JPEG the recorder can open.") //nolint:revive,staticcheck
	}
	return toRGBA(img), nil
}

// findFaces answers one faces request: it decodes the picture, finds
// the faces in each region (the whole picture when there are none),
// keeps the largest, and describes each with the embedder.
func findFaces(m faceModels, input []float32, req proto.FacesRequest, data []byte) proto.FaceResult {
	res := proto.FaceResult{ID: req.ID, Faces: []proto.Face{}}
	src, err := decodeFacePicture(data)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	w, h := src.Rect.Dx(), src.Rect.Dy()
	res.Width, res.Height = w, h

	rects := []image.Rectangle{src.Rect}
	if len(req.Regions) > 0 {
		rects = rects[:0]
		for _, r := range req.Regions {
			rects = append(rects, regionRect(r, w, h))
		}
	}
	var all []rawFace
	for _, rect := range rects {
		faces, err := findInRegion(m, input, src, rect)
		if err != nil {
			res.Error = err.Error()
			return res
		}
		for _, f := range faces {
			if math.Min(f.box[2], f.box[3]) >= faceMinSide {
				all = append(all, f)
			}
		}
	}
	// A face seen in two regions that overlap is one face.
	all = dropFaceOverlaps(all, faceNMSIoU)
	sort.SliceStable(all, func(i, j int) bool { return all[i].box[2]*all[i].box[3] > all[j].box[2]*all[j].box[3] })
	if len(all) > faceMax {
		all = all[:faceMax]
	}

	fw, fh := float64(w), float64(h)
	for _, f := range all {
		// From the picture itself, not from the scaled copy the
		// finder saw: the embedder gets every pixel there is.
		emb, err := m.embed(alignFace(src, f.landmarks))
		if err == nil {
			emb, err = unitLength(emb)
		}
		if err != nil {
			res.Faces = []proto.Face{}
			res.Error = err.Error()
			return res
		}
		x0, y0 := math.Max(0, f.box[0]), math.Max(0, f.box[1])
		x1, y1 := math.Min(fw, f.box[0]+f.box[2]), math.Min(fh, f.box[1]+f.box[3])
		face := proto.Face{
			Box:       [4]float64{x0 / fw, y0 / fh, math.Max(0, x1-x0) / fw, math.Max(0, y1-y0) / fh},
			Score:     float64(f.score),
			Embedding: emb,
		}
		for k, p := range f.landmarks {
			face.Landmarks[k] = [2]float64{p[0] / fw, p[1] / fh}
		}
		res.Faces = append(res.Faces, face)
	}
	return res
}

// unitLength checks that the embedder gave FaceEmbeddingSize numbers
// and scales them to length one.
func unitLength(v []float32) ([]float32, error) {
	if len(v) != proto.FaceEmbeddingSize {
		return nil, fmt.Errorf("The face model described a face with %d numbers, not the %d expected.", //nolint:revive,staticcheck
			len(v), proto.FaceEmbeddingSize)
	}
	var sum float64
	for _, x := range v {
		sum += float64(x) * float64(x)
	}
	norm := math.Sqrt(sum)
	if !(norm > 1e-12) || math.IsInf(norm, 0) {
		return nil, errors.New("The face model gave a description of a face that cannot be used.") //nolint:revive,staticcheck
	}
	out := make([]float32, len(v))
	for i, x := range v {
		out[i] = float32(float64(x) / norm)
	}
	return out, nil
}
