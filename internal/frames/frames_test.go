package frames

import (
	"context"
	"errors"
	"image"
	"path/filepath"
	"testing"
	"time"

	"github.com/bluenviron/mediamtx/internal/frames/framestest"
)

const (
	testW = framestest.Width
	testH = framestest.Height
)

func writeTestSegment(t *testing.T, path string, n int, fragmented bool) {
	t.Helper()
	framestest.WriteSegment(t, path, n, fragmented)
}

func frameIndex(img *image.RGBA) int { return framestest.FrameIndex(img) }

func indexes(fr []Frame) []int {
	out := make([]int, len(fr))
	for i, f := range fr {
		out[i] = frameIndex(f.Image)
	}
	return out
}

func equal(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func withSeekAhead(t *testing.T, d time.Duration) {
	t.Helper()
	old := seekAhead
	seekAhead = d
	t.Cleanup(func() { seekAhead = old })
}

var testStart = time.Date(2026, 12, 1, 14, 0, 0, 0, time.UTC)

func at(ms int) time.Time { return testStart.Add(time.Duration(ms) * time.Millisecond) }

func TestExtractFramesAtTimes(t *testing.T) {
	for _, tc := range []struct {
		name       string
		fragmented bool
		seekAhead  time.Duration
	}{
		{"plain mp4, seeking", false, 300 * time.Millisecond},
		{"fragmented mp4, seeking tried", true, 300 * time.Millisecond},
		{"fragmented mp4, reading on", true, time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withSeekAhead(t, tc.seekAhead)
			path := filepath.Join(t.TempDir(), "seg.mp4")
			writeTestSegment(t, path, 50, tc.fragmented)

			got, err := Extract(context.Background(), Request{
				Segments: []Segment{{Path: path, Start: testStart}},
				From:     testStart,
				To:       at(5000),
				// Mid group, on a keyframe, between frames, far ahead.
				Times: []time.Time{at(300), at(1000), at(1250), at(4700)},
				Width: testW,
			})
			if err != nil {
				t.Fatal(err)
			}
			if want := []int{3, 10, 13, 47}; !equal(indexes(got), want) {
				t.Fatalf("frames %v, want %v", indexes(got), want)
			}
			if !got[1].Keyframe || got[0].Keyframe {
				t.Fatalf("keyframe flags wrong: %v %v", got[0].Keyframe, got[1].Keyframe)
			}
			if !got[2].At.Equal(at(1300)) {
				t.Fatalf("time of frame 13 is %s, want %s", got[2].At, at(1300))
			}
		})
	}
}

func TestExtractEverySpacingAndCap(t *testing.T) {
	path := filepath.Join(t.TempDir(), "seg.mp4")
	writeTestSegment(t, path, 50, true)
	got, err := Extract(context.Background(), Request{
		Segments: []Segment{{Path: path, Start: testStart}},
		From:     at(1000), To: at(5000),
		Every: 500 * time.Millisecond,
		Max:   4,
		Width: testW,
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := []int{10, 15, 20, 25}; !equal(indexes(got), want) {
		t.Fatalf("frames %v, want %v", indexes(got), want)
	}
}

func TestExtractAcrossSegmentsAndGaps(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a.mp4"), filepath.Join(dir, "b.mp4")
	writeTestSegment(t, a, 20, true) // 14:00:00 – 14:00:02
	writeTestSegment(t, b, 20, true) // 14:00:10 – 14:00:12
	got, err := Extract(context.Background(), Request{
		Segments: []Segment{{Path: b, Start: at(10000)}, {Path: a, Start: testStart}},
		From:     testStart, To: at(20000),
		// In a; just past a's last frame; in the gap; in b; past b.
		Times: []time.Time{at(500), at(2400), at(6000), at(10700), at(15000)},
		Width: testW,
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := []int{5, 19, 7}; !equal(indexes(got), want) {
		t.Fatalf("frames %v, want %v", indexes(got), want)
	}
	if !got[2].At.Equal(at(10700)) {
		t.Fatalf("frame from the second segment is at %s", got[2].At)
	}
}

func TestExtractKeyframes(t *testing.T) {
	for _, ahead := range []time.Duration{300 * time.Millisecond, time.Hour} {
		withSeekAhead(t, ahead)
		dir := t.TempDir()
		a, b := filepath.Join(dir, "a.mp4"), filepath.Join(dir, "b.mp4")
		writeTestSegment(t, a, 50, true)
		writeTestSegment(t, b, 30, true)
		segs := []Segment{{Path: a, Start: testStart}, {Path: b, Start: at(5000)}}

		all, err := Extract(context.Background(), Request{
			Segments: segs, From: at(500), To: at(8000), Mode: ModeKeyframes, Width: testW,
		})
		if err != nil {
			t.Fatal(err)
		}
		if want := []int{10, 20, 30, 40, 0, 10, 20}; !equal(indexes(all), want) {
			t.Fatalf("keyframes %v, want %v", indexes(all), want)
		}
		for _, f := range all {
			if !f.Keyframe {
				t.Fatal("a keyframe sweep returned a frame not marked as one")
			}
		}

		spaced, err := Extract(context.Background(), Request{
			Segments: segs, From: testStart, To: at(8000), Mode: ModeKeyframes,
			Every: 2 * time.Second, Width: testW,
		})
		if err != nil {
			t.Fatal(err)
		}
		// 0 s, 2 s, 4 s of the first file; 6 s is 1 s into the second.
		if want := []int{0, 20, 40, 10}; !equal(indexes(spaced), want) {
			t.Fatalf("spaced keyframes %v, want %v", indexes(spaced), want)
		}
	}
}

func TestExtractWidthAndCrop(t *testing.T) {
	path := filepath.Join(t.TempDir(), "seg.mp4")
	writeTestSegment(t, path, 10, false)
	base := Request{
		Segments: []Segment{{Path: path, Start: testStart}},
		From:     testStart, To: at(1000), Times: []time.Time{at(200)},
	}

	small := base
	small.Width = 32
	got, err := Extract(context.Background(), small)
	if err != nil || len(got) != 1 {
		t.Fatalf("got %d frames, err %v", len(got), err)
	}
	if b := got[0].Image.Bounds(); b.Dx() != 32 || b.Dy() != 24 {
		t.Fatalf("scaled size %v, want 32x24", b)
	}

	// Wider than the source: the source size is the ceiling.
	big := base
	big.Width = 1920
	got, err = Extract(context.Background(), big)
	if err != nil || len(got) != 1 {
		t.Fatalf("got %d frames, err %v", len(got), err)
	}
	if b := got[0].Image.Bounds(); b.Dx() != testW || b.Dy() != testH {
		t.Fatalf("size %v, want source size", b)
	}

	crop := base
	crop.Width = 640
	crop.Crop = &Rect{X: 0.5, Y: 0.5, W: 0.5, H: 0.5}
	got, err = Extract(context.Background(), crop)
	if err != nil || len(got) != 1 {
		t.Fatalf("got %d frames, err %v", len(got), err)
	}
	if b := got[0].Image.Bounds(); b.Dx() != testW/2 || b.Dy() != testH/2 {
		t.Fatalf("crop size %v, want %dx%d", b, testW/2, testH/2)
	}
	if frameIndex(got[0].Image) != 2 {
		t.Fatalf("crop shows frame %d, want 2", frameIndex(got[0].Image))
	}

	bad := base
	bad.Crop = &Rect{X: 0.8, Y: 0, W: 0.5, H: 0.5}
	if _, err := Extract(context.Background(), bad); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("crop outside the picture: err %v", err)
	}
}

func TestExtractSkipsUnreadableSegment(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "good.mp4")
	writeTestSegment(t, good, 20, true)
	got, err := Extract(context.Background(), Request{
		Segments: []Segment{
			{Path: filepath.Join(dir, "missing.mp4"), Start: testStart},
			{Path: good, Start: at(10000)},
		},
		From: testStart, To: at(12000),
		Times: []time.Time{at(500), at(10500)},
		Width: testW,
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := []int{5}; !equal(indexes(got), want) {
		t.Fatalf("frames %v, want %v", indexes(got), want)
	}
}

func TestExtractRejectsBadRequests(t *testing.T) {
	for name, req := range map[string]Request{
		"empty range":         {From: at(1000), To: at(1000), Every: time.Second},
		"no times or spacing": {From: testStart, To: at(1000)},
		"unknown mode":        {From: testStart, To: at(1000), Mode: "all"},
	} {
		if _, err := Extract(context.Background(), req); !errors.Is(err, ErrBadRequest) {
			t.Errorf("%s: err %v", name, err)
		}
	}
}

func TestContactSheet(t *testing.T) {
	path := filepath.Join(t.TempDir(), "seg.mp4")
	writeTestSegment(t, path, 50, true)
	fr, err := Extract(context.Background(), Request{
		Segments: []Segment{{Path: path, Start: testStart}},
		From:     testStart, To: at(5000), Every: time.Second, Width: testW,
	})
	if err != nil || len(fr) != 5 {
		t.Fatalf("got %d frames, err %v", len(fr), err)
	}
	sheet, cells := ContactSheet(fr, 0, time.UTC)
	if len(cells) != 5 {
		t.Fatalf("%d cells", len(cells))
	}
	// Five frames go three across, two down.
	if cells[3].Rect.Min.X != cells[0].Rect.Min.X || cells[3].Rect.Min.Y <= cells[0].Rect.Max.Y {
		t.Fatalf("fourth frame is not under the first: %v %v", cells[0].Rect, cells[3].Rect)
	}
	for i, c := range cells {
		if !c.Rect.In(sheet.Bounds()) {
			t.Fatalf("cell %d outside the sheet", i)
		}
		mid := sheet.RGBAAt(c.Rect.Min.X+c.Rect.Dx()/2, c.Rect.Min.Y+c.Rect.Dy()/2)
		want := fr[i].Image.RGBAAt(testW/2, testH/2)
		if mid != want {
			t.Fatalf("cell %d shows %v, want %v", i, mid, want)
		}
	}
	// The label strip above the first frame has light text on it.
	lit := 0
	for y := cells[0].Rect.Min.Y - 12; y < cells[0].Rect.Min.Y; y++ {
		for x := cells[0].Rect.Min.X; x < cells[0].Rect.Max.X; x++ {
			if sheet.RGBAAt(x, y).R > 0xc0 {
				lit++
			}
		}
	}
	if lit < 20 {
		t.Fatalf("no label drawn (%d light pixels)", lit)
	}
	if jpg, err := JPEG(sheet, 0); err != nil || len(jpg) < 100 || jpg[0] != 0xff || jpg[1] != 0xd8 {
		t.Fatalf("jpeg: %d bytes, err %v", len(jpg), err)
	}
	if s, c := ContactSheet(nil, 0, nil); s != nil || c != nil {
		t.Fatal("an empty sheet should be nil")
	}
}
