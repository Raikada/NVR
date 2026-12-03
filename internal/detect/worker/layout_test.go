package worker

import (
	"math"
	"strings"
	"testing"
)

var twoLabels = []string{"person", "car"}

// With two labels a transposed yolo output has rows of six, which is
// the other layout; the yolo tests use three.
var threeLabels = []string{"person", "car", "dog"}

func near(a, b float32) bool { return math.Abs(float64(a-b)) < 0.0005 }

func TestLayoutOf(t *testing.T) {
	cases := []struct {
		dims    []int64
		classes int
		want    layout
	}{
		{[]int64{1, 300, 6}, 80, layout{name: layoutRows6}},
		{[]int64{1, 2, 6}, 2, layout{name: layoutRows6}},
		{[]int64{-1, -1, 6}, 80, layout{name: layoutRows6}},
		{[]int64{1, 84, 8400}, 80, layout{name: layoutYolo}},
		{[]int64{1, 84, -1}, 80, layout{name: layoutYolo}},
		{[]int64{1, 8400, 84}, 80, layout{name: layoutYolo, transposed: true}},
		{[]int64{1, 6, 2100}, 2, layout{name: layoutYolo}},
	}
	for _, c := range cases {
		got, err := layoutOf(c.dims, c.classes)
		if err != nil || got != c.want {
			t.Errorf("layoutOf(%v, %d) = %+v, %v; want %+v", c.dims, c.classes, got, err, c.want)
		}
	}

	for _, dims := range [][]int64{
		{1, 85, 8400},     // one value a box too many for 80 labels
		{1, 25200, 85},    // YOLOv5: a separate objectness column
		{1, 1000},         // a classifier
		{2, 300, 6},       // a batch of two
		{1, 3, 80, 80, 7}, // raw heads
		{},
	} {
		_, err := layoutOf(dims, 80)
		if err == nil {
			t.Errorf("layoutOf(%v) was accepted", dims)
			continue
		}
		if !strings.HasPrefix(err.Error(), "This model's output (") ||
			!strings.HasSuffix(err.Error(), ") is not a layout the recorder reads.") {
			t.Errorf("layoutOf(%v): %q is not the sentence a person is shown", dims, err)
		}
	}
	_, err := layoutOf([]int64{1, 85, 8400}, 80)
	if err.Error() != "This model's output ([1 85 8400]) is not a layout the recorder reads." {
		t.Errorf("sentence: %q", err)
	}
}

func TestFit(t *testing.T) {
	cases := []struct {
		srcW, srcH, inW, inH int
		w, h, padX, padY     int
	}{
		{64, 48, 320, 320, 320, 240, 0, 40},
		{1920, 1080, 640, 640, 640, 360, 0, 140},
		{1080, 1920, 640, 640, 360, 640, 140, 0},
		{640, 640, 640, 640, 640, 640, 0, 0},
		{640, 480, 640, 384, 512, 384, 64, 0},
		{4000, 2, 320, 320, 320, 2, 0, 159},
	}
	for _, c := range cases {
		lb := fit(c.srcW, c.srcH, c.inW, c.inH)
		if lb.w != c.w || lb.h != c.h || lb.padX() != c.padX || lb.padY() != c.padY {
			t.Errorf("fit(%dx%d in %dx%d) = %dx%d pad %d,%d; want %dx%d pad %d,%d",
				c.srcW, c.srcH, c.inW, c.inH, lb.w, lb.h, lb.padX(), lb.padY(), c.w, c.h, c.padX, c.padY)
		}
	}
}

func TestDecodeRows6(t *testing.T) {
	lb := fit(64, 48, 320, 320) // 320x240, 40 px of bar above and below
	l := layout{name: layoutRows6}
	data := []float32{
		32, 96, 160, 224, 0.9, 0, // a person
		160, 96, 288, 224, 0.2, 1, // too weak
		0, 0, 100, 100, 0.8, 2, // a class the labels do not have
		0, 0, 100, 100, 0.8, -1, // a class below zero
		-50, 20, 400, 300, 0.6, 1, // a car reaching past the picture on every side
		0, 0, 320, 30, 0.7, 1, // wholly inside the upper bar
		10, 50, 10, 90, 0.7, 1, // no width
	}
	dets, err := decode(l, data, []int64{1, 7, 6}, twoLabels, lb)
	if err != nil {
		t.Fatal(err)
	}
	if len(dets) != 2 {
		t.Fatalf("%d detections, want 2: %+v", len(dets), dets)
	}
	p := dets[0]
	if p.Label != "person" || !near(p.Score, 0.9) ||
		!near(p.Box[0], 0.1) || !near(p.Box[1], 56.0/240) || !near(p.Box[2], 0.4) || !near(p.Box[3], 128.0/240) {
		t.Errorf("person: %+v", p)
	}
	c := dets[1]
	if c.Label != "car" || c.Box != [4]float32{0, 0, 1, 1} {
		t.Errorf("clipped car: %+v", c)
	}

	// The best 50 are kept, best first.
	var many []float32
	for i := 0; i < 80; i++ {
		many = append(many, 10, 50, 60, 100, 0.4+float32(i)*0.005, 0)
	}
	dets, err = decode(l, many, []int64{1, 80, 6}, twoLabels, lb)
	if err != nil {
		t.Fatal(err)
	}
	if len(dets) != maxDetections {
		t.Fatalf("%d detections kept, want %d", len(dets), maxDetections)
	}
	if !near(dets[0].Score, 0.4+79*0.005) || !near(dets[49].Score, 0.4+30*0.005) {
		t.Errorf("kept scores %v .. %v", dets[0].Score, dets[49].Score)
	}

	// A score that is not a number is dropped, not kept.
	nan := float32(math.NaN())
	dets, err = decode(l, []float32{0, 0, 10, 10, nan, 0, nan, 50, 100, 100, 0.9, 0}, []int64{1, 2, 6}, twoLabels, lb)
	if err != nil || len(dets) != 0 {
		t.Errorf("NaN rows: %+v, %v", dets, err)
	}

	// So is a row whose class is not a number, is infinite, or is
	// outside the labels: none is kept, and none is given a label.
	inf := float32(math.Inf(1))
	for _, class := range []float32{nan, inf, -inf, -1, 2, 1.6, 1e30} {
		dets, err = decode(l, []float32{10, 50, 60, 100, 0.9, class}, []int64{1, 1, 6}, twoLabels, lb)
		if err != nil || len(dets) != 0 {
			t.Errorf("class %v: %+v, %v", class, dets, err)
		}
	}
	// The last class is still read, also when a little under its number.
	dets, err = decode(l, []float32{10, 50, 60, 100, 0.9, 0.7}, []int64{1, 1, 6}, twoLabels, lb)
	if err != nil || len(dets) != 1 || dets[0].Label != twoLabels[1] {
		t.Errorf("class 0.7: %+v, %v", dets, err)
	}

	// An output that does not hold what its shape says is an error.
	if _, err := decode(l, data[:10], []int64{1, 7, 6}, twoLabels, lb); err == nil {
		t.Error("a short output was decoded")
	}
	if _, err := decode(l, data, []int64{1, 7, 5}, twoLabels, lb); err == nil {
		t.Error("rows of five were decoded")
	}
	if _, err := decode(l, data, []int64{7, 6}, twoLabels, lb); err == nil {
		t.Error("a flat output was decoded")
	}
}

// yoloOutput lays boxes out as [1,4+C,N], or [1,N,4+C] when transposed.
// A box is cx, cy, w, h and one score per class.
func yoloOutput(boxes [][]float32, transposed bool) ([]float32, []int64) {
	n, rows := len(boxes), len(boxes[0])
	data := make([]float32, n*rows)
	for i, b := range boxes {
		for k, v := range b {
			if transposed {
				data[i*rows+k] = v
			} else {
				data[k*n+i] = v
			}
		}
	}
	if transposed {
		return data, []int64{1, int64(n), int64(rows)}
	}
	return data, []int64{1, int64(rows), int64(n)}
}

func TestDecodeYolo(t *testing.T) {
	lb := fit(640, 640, 640, 640)
	boxes := [][]float32{
		{100, 100, 80, 80, 0.9, 0.1, 0},  // a person
		{104, 100, 80, 80, 0.8, 0.05, 0}, // the same person again: dropped as an overlap
		{104, 100, 80, 80, 0.1, 0.7, 0},  // a car in the same place: another class, kept
		{400, 400, 100, 60, 0.2, 0.6, 0}, // a car
		{300, 300, 50, 50, 0.3, 0.2, 0},  // nothing scores enough
		{600, 320, 200, 100, 0.5, 0, 0},  // a person reaching past the right edge
		// Nothing, twice more: with eight boxes neither way round can be
		// taken for the other, or for rows of six.
		{50, 500, 20, 20, 0.1, 0.1, 0.1},
		{50, 550, 20, 20, 0.2, 0.1, 0.3},
	}
	for _, transposed := range []bool{false, true} {
		data, dims := yoloOutput(boxes, transposed)
		l, err := layoutOf(dims, len(threeLabels))
		if err != nil {
			t.Fatal(err)
		}
		if l.name != layoutYolo || l.transposed != transposed {
			t.Fatalf("layout for %v: %+v", dims, l)
		}
		dets, err := decode(l, data, dims, threeLabels, lb)
		if err != nil {
			t.Fatal(err)
		}
		if len(dets) != 4 {
			t.Fatalf("transposed=%v: %d detections, want 4: %+v", transposed, len(dets), dets)
		}
		want := []struct {
			label string
			score float32
			box   [4]float32
		}{
			{"person", 0.9, [4]float32{60.0 / 640, 60.0 / 640, 80.0 / 640, 80.0 / 640}},
			{"car", 0.7, [4]float32{64.0 / 640, 60.0 / 640, 80.0 / 640, 80.0 / 640}},
			{"car", 0.6, [4]float32{350.0 / 640, 370.0 / 640, 100.0 / 640, 60.0 / 640}},
			{"person", 0.5, [4]float32{500.0 / 640, 270.0 / 640, 140.0 / 640, 100.0 / 640}},
		}
		for i, w := range want {
			d := dets[i]
			if d.Label != w.label || !near(d.Score, w.score) ||
				!near(d.Box[0], w.box[0]) || !near(d.Box[1], w.box[1]) ||
				!near(d.Box[2], w.box[2]) || !near(d.Box[3], w.box[3]) {
				t.Errorf("transposed=%v detection %d: %+v, want %+v", transposed, i, d, w)
			}
		}
	}

	// Boxes of one class that overlap less than the limit both stay.
	data, dims := yoloOutput([][]float32{
		{100, 100, 80, 80, 0.9, 0, 0},
		{150, 100, 80, 80, 0.8, 0, 0}, // IoU 30/130
	}, false)
	dets, err := decode(layout{name: layoutYolo}, data, dims, threeLabels, lb)
	if err != nil || len(dets) != 2 {
		t.Errorf("two people side by side: %+v, %v", dets, err)
	}

	// The shape must agree with the labels.
	if _, err := decode(layout{name: layoutYolo}, data, dims, twoLabels, lb); err == nil {
		t.Error("an output for three classes was decoded with two labels")
	}
	if _, err := decode(layout{name: "other"}, data, dims, threeLabels, lb); err == nil {
		t.Error("an unknown layout was decoded")
	}
}

func TestIoU(t *testing.T) {
	a := candidate{x1: 0, y1: 0, x2: 10, y2: 10}
	if v := iou(a, a); !near(v, 1) {
		t.Errorf("a box with itself: %v", v)
	}
	if v := iou(a, candidate{x1: 5, y1: 0, x2: 15, y2: 10}); !near(v, 1.0/3) {
		t.Errorf("half overlap: %v", v)
	}
	if v := iou(a, candidate{x1: 10, y1: 0, x2: 20, y2: 10}); v != 0 {
		t.Errorf("touching boxes: %v", v)
	}
	if v := iou(candidate{}, candidate{}); v != 0 {
		t.Errorf("empty boxes: %v", v)
	}
}

func TestLetterboxFill(t *testing.T) {
	// A 4x2 picture in an 8x8 input: scaled size 8x4, two rows of bar
	// above and below. The test picture is already 8x4.
	lb := fit(4, 2, 8, 8)
	if lb.w != 8 || lb.h != 4 || lb.padY() != 2 {
		t.Fatalf("letterbox %+v", lb)
	}
	const stride = 8*3 + 2
	rgb := make([]byte, 4*stride)
	for y := 0; y < 4; y++ {
		for x := 0; x < 8; x++ {
			rgb[y*stride+x*3] = 255       // red
			rgb[y*stride+x*3+1] = byte(x) // green says the column
			rgb[y*stride+x*3+2] = byte(y) // blue says the row
		}
	}
	dst := make([]float32, 3*8*8)
	lb.fill(dst, rgb, stride)
	const pad = float32(114) / 255
	for p := 0; p < 3; p++ {
		for y := 0; y < 8; y++ {
			for x := 0; x < 8; x++ {
				got := dst[p*64+y*8+x]
				var want float32
				switch {
				case y < 2 || y >= 6:
					want = pad
				case p == 0:
					want = 1
				case p == 1:
					want = float32(x) / 255
				default:
					want = float32(y-2) / 255
				}
				if got != want {
					t.Fatalf("plane %d at %d,%d: %v, want %v", p, x, y, got, want)
				}
			}
		}
	}
}

func TestLayoutOfOutputsScoresBoxes(t *testing.T) {
	// The shapes of YOLO26n as published for Transformers.js.
	l, err := layoutOfOutputs([][]int64{{-1, 300, 80}, {-1, 300, 4}}, 80)
	if err != nil || l != (layout{name: layoutScoresBoxes, scores: 0, boxes: 1}) {
		t.Fatalf("got %+v, %v", l, err)
	}
	// The other way round, and with an output that is not read.
	l, err = layoutOfOutputs([][]int64{nil, {1, 300, 4}, {1, 300, 80}}, 80)
	if err != nil || l != (layout{name: layoutScoresBoxes, scores: 2, boxes: 1}) {
		t.Fatalf("got %+v, %v", l, err)
	}
	if got := l.outputs(); len(got) != 2 || got[0] != 2 || got[1] != 1 {
		t.Fatalf("outputs() = %v", got)
	}
	// A first output that is read on its own wins.
	l, err = layoutOfOutputs([][]int64{{1, 300, 6}, {1, 300, 4}}, 80)
	if err != nil || l.name != layoutRows6 || len(l.outputs()) != 1 {
		t.Fatalf("got %+v, %v", l, err)
	}
	for _, outs := range [][][]int64{
		{{-1, 300, 80}},               // no boxes
		{{-1, 300, 80}, {-1, 100, 4}}, // not the same boxes
		{{-1, 300, 81}, {-1, 300, 4}}, // not the labels
		{{2, 300, 80}, {2, 300, 4}},   // more than one picture
		{},
	} {
		_, err := layoutOfOutputs(outs, 80)
		if err == nil || !strings.HasSuffix(err.Error(), ") is not a layout the recorder reads.") {
			t.Errorf("layoutOfOutputs(%v): %v", outs, err)
		}
	}
	_, err = layoutOfOutputs([][]int64{{-1, 300, 80}}, 80)
	if err.Error() != "This model's output ([-1 300 80]) is not a layout the recorder reads." {
		t.Fatalf("the sentence is %q", err)
	}
}

func TestDecodeScoresBoxes(t *testing.T) {
	// A 640x480 picture in a 640x640 input: bars of 80 above and below.
	lb := fit(640, 480, 640, 640)
	nan := float32(math.NaN())
	scores := []float32{
		-9, 2, // car, sigmoid(2) = 0.88
		3, -9, // person, sigmoid(3) = 0.95
		-1, -2, // best is sigmoid(-1) = 0.27: under minScore
		nan, nan, // not numbers
		4, 5, // inside the top bar only: no box
	}
	boxes := []float32{
		0.5, 0.5, 0.25, 0.25, // the middle
		0.25, 0.5, 0.5, 1, // taller than the picture: clipped
		0.5, 0.5, 0.1, 0.1,
		0.5, 0.5, 0.1, 0.1,
		0.5, 0.05, 0.1, 0.05,
	}
	dets, err := decodeScoresBoxes(scores, []int64{1, 5, 2}, boxes, []int64{1, 5, 4}, twoLabels, lb)
	if err != nil {
		t.Fatal(err)
	}
	if len(dets) != 2 {
		t.Fatalf("got %d detections: %+v", len(dets), dets)
	}
	near := func(a, b float32) bool { return math.Abs(float64(a-b)) < 1e-3 }
	p, c := dets[0], dets[1]
	if p.Label != twoLabels[0] || !near(p.Score, 0.9526) ||
		!near(p.Box[0], 0) || !near(p.Box[1], 0) || !near(p.Box[2], 0.5) || !near(p.Box[3], 1) {
		t.Errorf("first: %+v", p)
	}
	// cx 320, cy 320, 160 wide and high in the input; the picture is
	// rows 80..560, so y runs from (240-80)/480 for 160/480.
	if c.Label != twoLabels[1] || !near(c.Score, 0.8808) ||
		!near(c.Box[0], 0.375) || !near(c.Box[1], 1.0/3) || !near(c.Box[2], 0.25) || !near(c.Box[3], 1.0/3) {
		t.Errorf("second: %+v", c)
	}

	// No more than maxDetections, best first.
	var ms, mb []float32
	for i := 0; i < 80; i++ {
		ms = append(ms, float32(i)/10, -9)
		mb = append(mb, 0.5, 0.5, 0.2, 0.2)
	}
	dets, err = decodeScoresBoxes(ms, []int64{1, 80, 2}, mb, []int64{1, 80, 4}, twoLabels, lb)
	if err != nil || len(dets) != maxDetections || dets[0].Score < dets[1].Score {
		t.Fatalf("got %d, %v", len(dets), err)
	}

	for _, bad := range []struct{ sd, bd []int64 }{
		{[]int64{1, 5, 3}, []int64{1, 5, 4}},
		{[]int64{1, 5, 2}, []int64{1, 4, 4}},
		{[]int64{1, 5, 2}, []int64{1, 5, 5}},
		{[]int64{5, 2}, []int64{1, 5, 4}},
		{[]int64{1, 6, 2}, []int64{1, 6, 4}}, // more boxes than values
	} {
		if _, err := decodeScoresBoxes(scores, bad.sd, boxes, bad.bd, twoLabels, lb); err == nil {
			t.Errorf("%v and %v were accepted", bad.sd, bad.bd)
		}
	}
}
