package api //nolint:revive

import (
	"bytes"
	"encoding/json"
	"image"
	"image/draw"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/frames/framestest"
)

func decodeJPEGToRGBA(t *testing.T, b []byte) *image.RGBA {
	t.Helper()
	img, err := jpeg.Decode(bytes.NewReader(b))
	require.NoError(t, err)
	out := image.NewRGBA(img.Bounds())
	draw.Draw(out, out.Bounds(), img, img.Bounds().Min, draw.Src)
	return out
}

func TestCameraFramesAndContactSheet(t *testing.T) {
	gin.SetMode(gin.TestMode)
	dir := t.TempDir()
	a := newTestAPI(t, dir)
	r := gin.New()
	r.GET("/v1/cameras/:id/frames", a.onV1CameraFrames)
	r.GET("/v1/cameras/:id/contact-sheet", a.onV1CameraContactSheet)
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)

	// Two 5-second recordings, 10 frames a second, a minute apart.
	start := time.Date(2026, 12, 1, 14, 0, 0, 0, time.Local)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "cam1"), 0o755))
	framestest.WriteSegment(t, filepath.Join(dir, "cam1", "2026-12-01_14-00-00-000000.mp4"), 50, true)
	framestest.WriteSegment(t, filepath.Join(dir, "cam1", "2026-12-01_14-01-00-000000.mp4"), 50, true)
	cam := cameraIDFromPathName("cam1")

	get := func(path string, q url.Values) *http.Response {
		t.Helper()
		res, err := http.Get(srv.URL + path + "?" + q.Encode())
		require.NoError(t, err)
		t.Cleanup(func() { res.Body.Close() })
		return res
	}
	rng := func(fromSec, toSec int) url.Values {
		return url.Values{
			"from": {start.Add(time.Duration(fromSec) * time.Second).Format(time.RFC3339Nano)},
			"to":   {start.Add(time.Duration(toSec) * time.Second).Format(time.RFC3339Nano)},
		}
	}

	// Frames every 1.5 s across both recordings and the gap.
	q := rng(0, 65)
	q.Set("every", "1.5")
	q.Set("max", "120")
	q.Set("width", "64")
	res := get("/v1/cameras/"+cam+"/frames", q)
	require.Equal(t, http.StatusOK, res.StatusCode)
	var seq defs.FrameSequence
	require.NoError(t, json.NewDecoder(res.Body).Decode(&seq))
	require.Equal(t, cam, seq.CameraID)
	require.Equal(t, defs.FrameModeExact, seq.Mode)
	// 0, 1.5, 3, 4.5 in the first; 60, 61.5, 63, 64.5 in the second.
	var got []int
	for _, f := range seq.Items {
		require.Equal(t, 64, f.Width)
		got = append(got, framestest.FrameIndex(decodeJPEGToRGBA(t, f.JPEG)))
	}
	require.Equal(t, []int{0, 15, 30, 45, 0, 15, 30, 45}, got)
	require.True(t, seq.Items[5].At.Equal(start.Add(61500*time.Millisecond)))

	// Exact times, cropped to the lower right quarter.
	q = rng(0, 5)
	q.Add("at", start.Add(2300*time.Millisecond).Format(time.RFC3339Nano))
	q.Set("crop", "0.5,0.5,0.5,0.5")
	res = get("/v1/cameras/"+cam+"/frames", q)
	require.Equal(t, http.StatusOK, res.StatusCode)
	require.NoError(t, json.NewDecoder(res.Body).Decode(&seq))
	require.Len(t, seq.Items, 1)
	require.Equal(t, 32, seq.Items[0].Width)
	require.Equal(t, 24, seq.Items[0].Height)
	require.Equal(t, 23, framestest.FrameIndex(decodeJPEGToRGBA(t, seq.Items[0].JPEG)))

	// Keyframes only.
	q = rng(0, 5)
	q.Set("mode", "keyframes")
	res = get("/v1/cameras/"+cam+"/frames", q)
	require.Equal(t, http.StatusOK, res.StatusCode)
	require.NoError(t, json.NewDecoder(res.Body).Decode(&seq))
	require.Len(t, seq.Items, 5)
	for _, f := range seq.Items {
		require.True(t, f.Keyframe)
	}

	// A range with no footage is an empty list, not an error.
	res = get("/v1/cameras/"+cam+"/frames", func() url.Values { v := rng(600, 700); v.Set("every", "10"); return v }())
	require.Equal(t, http.StatusOK, res.StatusCode)
	require.NoError(t, json.NewDecoder(res.Body).Decode(&seq))
	require.Empty(t, seq.Items)

	// Contact sheet as JSON and as a bare picture.
	q = rng(0, 5)
	q.Set("count", "4")
	q.Set("width", "64")
	res = get("/v1/cameras/"+cam+"/contact-sheet", q)
	require.Equal(t, http.StatusOK, res.StatusCode)
	var sheet defs.ContactSheet
	require.NoError(t, json.NewDecoder(res.Body).Decode(&sheet))
	require.Len(t, sheet.Cells, 4)
	pic := decodeJPEGToRGBA(t, sheet.JPEG)
	require.Equal(t, sheet.Width, pic.Bounds().Dx())
	require.Equal(t, sheet.Height, pic.Bounds().Dy())
	require.Equal(t, 2, sheet.Cells[1].Index)
	require.True(t, sheet.Cells[1].At.Equal(start.Add(1300*time.Millisecond)))

	q.Set("format", "jpeg")
	res = get("/v1/cameras/"+cam+"/contact-sheet", q)
	require.Equal(t, http.StatusOK, res.StatusCode)
	require.Equal(t, "image/jpeg", res.Header.Get("Content-Type"))

	res = get("/v1/cameras/"+cam+"/contact-sheet", rng(600, 700))
	require.Equal(t, http.StatusNotFound, res.StatusCode)

	// Bad requests.
	for name, v := range map[string]url.Values{
		"no spacing or times": rng(0, 5),
		"range backwards":     func() url.Values { v := rng(5, 0); v.Set("every", "1"); return v }(),
		"crop outside":        func() url.Values { v := rng(0, 5); v.Set("every", "1"); v.Set("crop", "0.9,0,0.5,0.5"); return v }(),
		"max too high":        func() url.Values { v := rng(0, 5); v.Set("every", "1"); v.Set("max", "5000"); return v }(),
		"unknown mode":        func() url.Values { v := rng(0, 5); v.Set("mode", "all"); return v }(),
	} {
		res = get("/v1/cameras/"+cam+"/frames", v)
		require.Equal(t, http.StatusBadRequest, res.StatusCode, name)
	}
	q = rng(0, 5)
	q.Set("every", "1")
	res = get("/v1/cameras/ghost/frames", q)
	require.Equal(t, http.StatusNotFound, res.StatusCode)
}
