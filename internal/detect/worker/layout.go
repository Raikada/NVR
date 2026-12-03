package worker

import (
	"fmt"
	"math"
	"sort"

	"github.com/bluenviron/mediamtx/internal/detect/proto"
)

// Fixed values of the detector. They are not settings.
const (
	// minScore is the lowest score a detection is kept at.
	minScore = 0.35
	// maxDetections is the most detections kept for one picture.
	maxDetections = 50
	// overlapIoU is the overlap at which the weaker of two boxes of
	// one class is dropped (layout "yolo" only).
	overlapIoU = 0.45
	// padValue is the grey of the bars around the picture.
	padValue = 114
)

// Names of the output layouts, as sent in proto.Ready.
const (
	layoutRows6       = "rows6"
	layoutYolo        = "yolo"
	layoutScoresBoxes = "scores_boxes"
)

// layout is how a model's output is read.
type layout struct {
	// name is layoutRows6, layoutYolo or layoutScoresBoxes.
	name string
	// transposed (yolo only) is true for [1,N,4+C] in place of
	// [1,4+C,N].
	transposed bool
	// scores and boxes (scores_boxes only) are which of the model's
	// outputs hold the class scores and the boxes. For the other
	// layouts both are zero: the first output is read.
	scores, boxes int
}

// outputs says which of the model's outputs the layout reads, in the
// order decodeOutputs takes them.
func (l layout) outputs() []int {
	if l.name == layoutScoresBoxes {
		return []int{l.scores, l.boxes}
	}
	return []int{0}
}

// layoutOfOutputs decides the layout from the shapes of all of a
// model's outputs. The first output alone is tried first (layoutOf).
// Failing that, a pair of outputs is looked for:
//
//	scores_boxes: [1,N,C] with C labels, one score per class before
//	       the sigmoid, and [1,N,4], cx,cy,w,h as fractions of the
//	       input (YOLO26 as published for Transformers.js, RT-DETR).
//	       Nothing overlaps, so nothing is filtered.
//
// The error names the first output's shape, as layoutOf does.
func layoutOfOutputs(outs [][]int64, classes int) (layout, error) {
	if len(outs) == 0 {
		return layout{}, fmt.Errorf("This model's output (%v) is not a layout the recorder reads.", []int64(nil)) //nolint:revive,staticcheck
	}
	l, err := layoutOf(outs[0], classes)
	if err == nil {
		return l, nil
	}
	scores, boxes := -1, -1
	for i, d := range outs {
		if len(d) != 3 || d[0] > 1 {
			continue
		}
		switch {
		case boxes < 0 && d[2] == 4:
			boxes = i
		case scores < 0 && classes > 0 && d[2] == int64(classes):
			scores = i
		}
	}
	if scores >= 0 && boxes >= 0 {
		sn, bn := outs[scores][1], outs[boxes][1]
		// The two must describe the same boxes, where the model says
		// how many there are.
		if sn <= 0 || bn <= 0 || sn == bn {
			return layout{name: layoutScoresBoxes, scores: scores, boxes: boxes}, nil
		}
	}
	return layout{}, err
}

// layoutOf decides the layout from the shape of the first output and
// the number of labels, never from the model's name.
//
//	rows6: [1,N,6], rows x1,y1,x2,y2,score,class in input pixels
//	       (YOLO26, YOLOv10). Nothing overlaps, so nothing is filtered.
//	yolo:  [1,4+C,N] with C labels, or the same transposed: cx,cy,w,h
//	       then one score per class (YOLOv8, YOLO11).
//
// A dimension the model leaves open is given as zero or less.
func layoutOf(dims []int64, classes int) (layout, error) {
	if len(dims) == 3 && dims[0] <= 1 {
		rows := int64(4 + classes)
		switch {
		case dims[2] == 6:
			return layout{name: layoutRows6}, nil
		case classes > 0 && dims[1] == rows:
			return layout{name: layoutYolo}, nil
		case classes > 0 && dims[2] == rows:
			return layout{name: layoutYolo, transposed: true}, nil
		}
	}
	return layout{}, fmt.Errorf("This model's output (%v) is not a layout the recorder reads.", dims) //nolint:revive,staticcheck
}

// letterbox says where the camera's picture sits inside the model's
// input: scaled to w x h and centred, with bars around it.
type letterbox struct {
	inW, inH int // the model's input
	w, h     int // the scaled picture
}

// fit returns the letterbox of a srcW x srcH picture in an inW x inH
// input: as large as fits, the shape kept.
func fit(srcW, srcH, inW, inH int) letterbox {
	lb := letterbox{inW: inW, inH: inH}
	if srcW <= 0 || srcH <= 0 || inW <= 0 || inH <= 0 {
		return lb
	}
	// Compare inW/srcW with inH/srcH without dividing.
	if inW*srcH <= inH*srcW {
		lb.w = inW
		lb.h = (srcH*inW + srcW/2) / srcW
	} else {
		lb.h = inH
		lb.w = (srcW*inH + srcH/2) / srcH
	}
	lb.w = clampInt(lb.w, 2, inW)
	lb.h = clampInt(lb.h, 2, inH)
	return lb
}

func clampInt(v, lo, hi int) int {
	if hi < lo {
		hi = lo
	}
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func (lb letterbox) padX() int { return (lb.inW - lb.w) / 2 }
func (lb letterbox) padY() int { return (lb.inH - lb.h) / 2 }

// box maps corners in input pixels back to fractions of the camera's
// picture, clipped to it. ok is false when nothing of the box is
// inside the picture.
func (lb letterbox) box(x1, y1, x2, y2 float32) (b [4]float32, ok bool) {
	if lb.w <= 0 || lb.h <= 0 {
		return b, false
	}
	fx1 := clamp01((x1 - float32(lb.padX())) / float32(lb.w))
	fy1 := clamp01((y1 - float32(lb.padY())) / float32(lb.h))
	fx2 := clamp01((x2 - float32(lb.padX())) / float32(lb.w))
	fy2 := clamp01((y2 - float32(lb.padY())) / float32(lb.h))
	if !(fx2 > fx1) || !(fy2 > fy1) {
		return b, false
	}
	return [4]float32{fx1, fy1, fx2 - fx1, fy2 - fy1}, true
}

func clamp01(v float32) float32 {
	// A NaN fails both comparisons and is returned as it is; box
	// then rejects it.
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

// candidate is a detection still in input pixels.
type candidate struct {
	x1, y1, x2, y2 float32
	score          float32
	class          int
}

// decode reads a model's output into detections: scores under
// minScore and classes outside the labels are dropped, the
// maxDetections best are kept, and boxes are mapped back through the
// letterbox. dims is the output's real shape.
func decode(l layout, data []float32, dims []int64, labels []string, lb letterbox) ([]proto.Detection, error) {
	if len(dims) != 3 {
		return nil, fmt.Errorf("the model's output has shape %v, want three dimensions", dims)
	}
	var cands []candidate
	switch l.name {
	case layoutRows6:
		n := int(dims[1])
		if dims[2] != 6 || n < 0 || len(data) < n*6 {
			return nil, fmt.Errorf("the model's output has shape %v and %d values, want [1,N,6]", dims, len(data))
		}
		for i := 0; i < n; i++ {
			r := data[i*6 : i*6+6]
			score := r[4]
			if !(score >= minScore) {
				continue
			}
			// Compared as a number first: a class that is not a
			// number, or is infinite, fails this and never reaches
			// the conversion, whose result for it differs by
			// processor.
			if !(r[5] >= 0 && r[5] < float32(len(labels))) {
				continue
			}
			class := int(r[5] + 0.5)
			if class >= len(labels) {
				continue
			}
			cands = append(cands, candidate{r[0], r[1], r[2], r[3], score, class})
		}
	case layoutYolo:
		rows := 4 + len(labels)
		n := int(dims[2])
		if l.transposed {
			n = int(dims[1])
		}
		if n < 0 || len(data) < n*rows ||
			(!l.transposed && int(dims[1]) != rows) || (l.transposed && int(dims[2]) != rows) {
			return nil, fmt.Errorf("the model's output has shape %v and %d values, want %d values a box", dims, len(data), rows)
		}
		at := func(i, k int) float32 {
			if l.transposed {
				return data[i*rows+k]
			}
			return data[k*n+i]
		}
		for i := 0; i < n; i++ {
			best, class := float32(0), -1
			for c := 0; c < len(labels); c++ {
				if s := at(i, 4+c); s > best {
					best, class = s, c
				}
			}
			if class < 0 || !(best >= minScore) {
				continue
			}
			cx, cy, w, h := at(i, 0), at(i, 1), at(i, 2), at(i, 3)
			cands = append(cands, candidate{cx - w/2, cy - h/2, cx + w/2, cy + h/2, best, class})
		}
	default:
		return nil, fmt.Errorf("unknown layout %q", l.name)
	}

	return finish(cands, l.name == layoutYolo, labels, lb), nil
}

// decodeScoresBoxes reads the two outputs of layout scores_boxes:
// scores is [1,N,C], one value per class that a sigmoid turns into a
// score, and boxes is [1,N,4], cx,cy,w,h as fractions of the model's
// input. The best class of each box is kept.
func decodeScoresBoxes(
	scores []float32, sdims []int64, boxes []float32, bdims []int64, labels []string, lb letterbox,
) ([]proto.Detection, error) {
	classes := len(labels)
	if len(sdims) != 3 || len(bdims) != 3 || classes == 0 ||
		int(sdims[2]) != classes || bdims[2] != 4 || sdims[1] != bdims[1] || sdims[1] < 0 {
		return nil, fmt.Errorf("the model's outputs have shapes %v and %v, want [1,N,%d] and [1,N,4]", sdims, bdims, classes)
	}
	n := int(sdims[1])
	if len(scores) < n*classes || len(boxes) < n*4 {
		return nil, fmt.Errorf("the model's outputs have shapes %v and %v but %d and %d values", sdims, bdims, len(scores), len(boxes))
	}
	// A score of minScore is this value before the sigmoid, so the
	// sigmoid is only worked out for what is kept.
	floor := float32(math.Log(minScore / (1 - minScore)))
	var cands []candidate
	for i := 0; i < n; i++ {
		row := scores[i*classes : (i+1)*classes]
		best, class := float32(0), -1
		for c, v := range row {
			// A value that is not a number fails this.
			if v >= floor && (class < 0 || v > best) {
				best, class = v, c
			}
		}
		if class < 0 {
			continue
		}
		b := boxes[i*4 : i*4+4]
		cx, cy := b[0]*float32(lb.inW), b[1]*float32(lb.inH)
		w, h := b[2]*float32(lb.inW), b[3]*float32(lb.inH)
		score := float32(1 / (1 + math.Exp(-float64(best))))
		cands = append(cands, candidate{cx - w/2, cy - h/2, cx + w/2, cy + h/2, score, class})
	}
	return finish(cands, false, labels, lb), nil
}

// finish sorts candidates best first, drops overlapping ones when
// asked, keeps the maxDetections best and maps their boxes back
// through the letterbox.
func finish(cands []candidate, overlaps bool, labels []string, lb letterbox) []proto.Detection {
	sort.SliceStable(cands, func(i, j int) bool { return cands[i].score > cands[j].score })
	if overlaps {
		cands = dropOverlaps(cands)
	}

	var out []proto.Detection
	for _, c := range cands {
		if len(out) == maxDetections {
			break
		}
		b, ok := lb.box(c.x1, c.y1, c.x2, c.y2)
		if !ok {
			continue
		}
		out = append(out, proto.Detection{Label: labels[c.class], Score: c.score, Box: b})
	}
	return out
}

// dropOverlaps keeps, of boxes of one class that overlap by
// overlapIoU or more, the one with the best score. cands is sorted
// best first and stays so.
func dropOverlaps(cands []candidate) []candidate {
	kept := cands[:0:0]
	for _, c := range cands {
		ok := true
		for _, k := range kept {
			if k.class == c.class && iou(k, c) >= overlapIoU {
				ok = false
				break
			}
		}
		if ok {
			kept = append(kept, c)
		}
	}
	return kept
}

func iou(a, b candidate) float32 {
	ix := minF(a.x2, b.x2) - maxF(a.x1, b.x1)
	iy := minF(a.y2, b.y2) - maxF(a.y1, b.y1)
	if ix <= 0 || iy <= 0 {
		return 0
	}
	inter := ix * iy
	union := (a.x2-a.x1)*(a.y2-a.y1) + (b.x2-b.x1)*(b.y2-b.y1) - inter
	if union <= 0 {
		return 0
	}
	return inter / union
}

func minF(a, b float32) float32 {
	if a < b {
		return a
	}
	return b
}

func maxF(a, b float32) float32 {
	if a > b {
		return a
	}
	return b
}

// fill writes a packed RGB picture of lb.w x lb.h (rows of stride
// bytes) into the model's input: planar, red first, divided by 255,
// centred, with grey bars. dst holds 3*inW*inH values.
func (lb letterbox) fill(dst []float32, rgb []byte, stride int) {
	plane := lb.inW * lb.inH
	const pad = float32(padValue) / 255
	for i := range dst {
		dst[i] = pad
	}
	px, py := lb.padX(), lb.padY()
	for y := 0; y < lb.h; y++ {
		row := rgb[y*stride : y*stride+lb.w*3]
		o := (y+py)*lb.inW + px
		for x := 0; x < lb.w; x++ {
			dst[o+x] = float32(row[x*3]) / 255
			dst[plane+o+x] = float32(row[x*3+1]) / 255
			dst[2*plane+o+x] = float32(row[x*3+2]) / 255
		}
	}
}
