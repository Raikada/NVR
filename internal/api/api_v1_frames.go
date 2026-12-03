package api //nolint:revive

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/bluenviron/mediamtx/internal/conf"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/frames"
	"github.com/bluenviron/mediamtx/internal/rbac"
	"github.com/bluenviron/mediamtx/internal/recordstore"
)

const (
	// framesTimeout bounds one frame request. Decoding is a group of
	// pictures per frame, so a full request is seconds, not minutes.
	framesTimeout = 45 * time.Second
	// framesDefaultMax is the frame cap when the caller names none.
	framesDefaultMax = 16
	// contactSheetDefaultCount and contactSheetTileWidth shape a
	// sheet when the caller does not.
	contactSheetDefaultCount = 16
	contactSheetTileWidth    = 320
	contactSheetMaxTileWidth = 640
)

func (a *API) registerV1Frames(r gin.IRouter) {
	perm := rbac.RequirePerm(rbac.PermRecordingPlayback, a.auditEmitter())
	r.GET("/cameras/:id/frames", perm, a.onV1CameraFrames)
	r.GET("/cameras/:id/contact-sheet", perm, a.onV1CameraContactSheet)
}

var errCameraNotFound = errors.New("camera not found")

// cameraRecordPath resolves a camera id to its recording path.
func (a *API) cameraRecordPath(cameraID string) (*conf.Path, string, error) {
	a.mutex.RLock()
	c := a.Conf
	a.mutex.RUnlock()
	if c == nil {
		return nil, "", errors.New("recorder configuration not loaded")
	}

	pathName := ""
	a.synthesize()
	reg := a.recordingRegistry()
	reg.mu.Lock()
	if reg.pathNameByCameraID != nil {
		pathName = reg.pathNameByCameraID[cameraID]
	}
	reg.mu.Unlock()
	if pathName == "" {
		if name, ok := pathNameFromCameraID(c.Paths, cameraID); ok {
			pathName = name
		}
	}
	if pathName == "" {
		return nil, "", errCameraNotFound
	}
	pathConf, _, err := conf.FindPathConf(c.Paths, pathName)
	if err != nil {
		return nil, "", errCameraNotFound
	}
	return pathConf, pathName, nil
}

// recordedSegments lists the recorded files of a camera that may hold
// footage in [from, to).
func (a *API) recordedSegments(cameraID string, from, to time.Time) ([]frames.Segment, error) {
	pathConf, pathName, err := a.cameraRecordPath(cameraID)
	if err != nil {
		return nil, err
	}
	segs, err := recordstore.FindSegments(pathConf, pathName, &from, &to)
	if err != nil {
		// No recordings for the range is an empty answer, not a fault.
		return nil, nil //nolint:nilerr
	}
	out := make([]frames.Segment, 0, len(segs))
	for _, s := range segs {
		out = append(out, frames.Segment{Path: s.Fpath, Start: s.Start})
	}
	return out, nil
}

// cameraFrames decodes frames of one camera. It is the one way in for
// everything that looks at recorded pictures: these endpoints and the
// assistant's frame tools.
func (a *API) cameraFrames(ctx context.Context, cameraID string, req frames.Request) ([]frames.Frame, error) {
	segs, err := a.recordedSegments(cameraID, req.From, req.To)
	if err != nil {
		return nil, err
	}
	req.Segments = segs
	ctx, cancel := context.WithTimeout(ctx, framesTimeout)
	defer cancel()
	return frames.Extract(ctx, req)
}

func parseFrameRange(ctx *gin.Context) (time.Time, time.Time, error) {
	from, err := parseAtTimestamp(ctx.Query("from"))
	if err != nil {
		return time.Time{}, time.Time{}, errors.New("from must be an RFC3339 time")
	}
	to, err := parseAtTimestamp(ctx.Query("to"))
	if err != nil {
		return time.Time{}, time.Time{}, errors.New("to must be an RFC3339 time")
	}
	if !to.After(from) {
		return time.Time{}, time.Time{}, errors.New("to must be after from")
	}
	return from, to, nil
}

func parseIntQuery(ctx *gin.Context, name string, def, lo, hi int) (int, error) {
	v := ctx.Query(name)
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < lo || n > hi {
		return 0, fmt.Errorf("%s must be a whole number from %d to %d", name, lo, hi)
	}
	return n, nil
}

// parseCrop reads "x,y,w,h" in fractions of the picture.
func parseCrop(v string) (*frames.Rect, error) {
	if v == "" {
		return nil, nil
	}
	parts := strings.Split(v, ",")
	if len(parts) != 4 {
		return nil, errors.New("crop must be x,y,w,h in fractions of the picture")
	}
	var f [4]float64
	for i, p := range parts {
		n, err := strconv.ParseFloat(strings.TrimSpace(p), 64)
		if err != nil {
			return nil, errors.New("crop must be x,y,w,h in fractions of the picture")
		}
		f[i] = n
	}
	r := &frames.Rect{X: f[0], Y: f[1], W: f[2], H: f[3]}
	if !r.Valid() {
		return nil, errors.New("crop must lie inside the picture: x, y, w and h from 0 to 1")
	}
	return r, nil
}

func (a *API) writeFramesError(ctx *gin.Context, err error) {
	switch {
	case errors.Is(err, errCameraNotFound):
		a.writeError(ctx, http.StatusNotFound, err)
	case errors.Is(err, frames.ErrBadRequest):
		a.writeError(ctx, http.StatusBadRequest, err)
	case errors.Is(err, context.DeadlineExceeded):
		a.writeError(ctx, http.StatusGatewayTimeout,
			errors.New("decoding took too long; ask for fewer frames or a shorter range"))
	default:
		a.writeError(ctx, http.StatusInternalServerError, err)
	}
}

// onV1CameraFrames serves GET /v1/cameras/{id}/frames.
//
// Query: from, to (RFC3339, required); at (repeatable, exact times)
// or every (seconds between frames, decimals allowed);
// mode=exact|keyframes; max (1..120, default 16); width (pixels,
// default 640); crop=x,y,w,h in fractions of the picture.
func (a *API) onV1CameraFrames(ctx *gin.Context) {
	cameraID := ctx.Param("id")
	from, to, err := parseFrameRange(ctx)
	if err != nil {
		a.writeError(ctx, http.StatusBadRequest, err)
		return
	}
	req := frames.Request{From: from, To: to}

	switch defs.FrameMode(ctx.DefaultQuery("mode", string(defs.FrameModeExact))) {
	case defs.FrameModeExact:
		req.Mode = frames.ModeExact
	case defs.FrameModeKeyframes:
		req.Mode = frames.ModeKeyframes
	default:
		a.writeError(ctx, http.StatusBadRequest, errors.New("mode must be exact or keyframes"))
		return
	}
	for _, v := range ctx.QueryArray("at") {
		t, perr := parseAtTimestamp(v)
		if perr != nil {
			a.writeError(ctx, http.StatusBadRequest, errors.New("at must be an RFC3339 time"))
			return
		}
		req.Times = append(req.Times, t)
	}
	if v := ctx.Query("every"); v != "" {
		secs, perr := strconv.ParseFloat(v, 64)
		if perr != nil || secs <= 0 || secs > 86400 {
			a.writeError(ctx, http.StatusBadRequest, errors.New("every must be a number of seconds above 0"))
			return
		}
		req.Every = time.Duration(secs * float64(time.Second))
	}
	if req.Mode == frames.ModeExact && len(req.Times) == 0 && req.Every == 0 {
		a.writeError(ctx, http.StatusBadRequest, errors.New("give at times or every, or use mode=keyframes"))
		return
	}
	if req.Max, err = parseIntQuery(ctx, "max", framesDefaultMax, 1, frames.MaxFrames); err != nil {
		a.writeError(ctx, http.StatusBadRequest, err)
		return
	}
	if req.Width, err = parseIntQuery(ctx, "width", frames.DefaultWidth, 16, frames.MaxWidth); err != nil {
		a.writeError(ctx, http.StatusBadRequest, err)
		return
	}
	if req.Crop, err = parseCrop(ctx.Query("crop")); err != nil {
		a.writeError(ctx, http.StatusBadRequest, err)
		return
	}

	got, err := a.cameraFrames(ctx.Request.Context(), cameraID, req)
	if err != nil {
		a.writeFramesError(ctx, err)
		return
	}
	out := defs.FrameSequence{
		CameraID: cameraID,
		From:     from,
		To:       to,
		Mode:     defs.FrameMode(req.Mode),
		Items:    make([]defs.DecodedFrame, 0, len(got)),
	}
	for _, f := range got {
		jpg, jerr := frames.JPEG(f.Image, 0)
		if jerr != nil {
			a.writeError(ctx, http.StatusInternalServerError, jerr)
			return
		}
		out.Items = append(out.Items, defs.DecodedFrame{
			At:       f.At.UTC(),
			Keyframe: f.Keyframe,
			Width:    f.Image.Bounds().Dx(),
			Height:   f.Image.Bounds().Dy(),
			JPEG:     jpg,
		})
	}
	if len(got) > 0 {
		a.auditView(ctx, auditActionFramesAccessed, "frames", cameraID, from, to, len(got))
	}
	ctx.Header("Cache-Control", "no-store")
	ctx.JSON(http.StatusOK, out)
}

// cameraContactSheet decodes count frames spread evenly over the
// range and tiles them. A nil sheet means the range has no footage.
func (a *API) cameraContactSheet(
	ctx context.Context,
	cameraID string,
	from, to time.Time,
	count, tileWidth int,
) (*defs.ContactSheet, error) {
	if count <= 0 {
		count = contactSheetDefaultCount
	}
	if count > frames.MaxSheetFrames {
		count = frames.MaxSheetFrames
	}
	if tileWidth <= 0 {
		tileWidth = contactSheetTileWidth
	}
	every := to.Sub(from) / time.Duration(count)
	if every <= 0 {
		every = time.Millisecond
	}
	got, err := a.cameraFrames(ctx, cameraID, frames.Request{
		From: from, To: to, Every: every, Max: count, Width: tileWidth,
	})
	if err != nil {
		return nil, err
	}
	sheet, cells := frames.ContactSheet(got, 0, time.Local)
	if sheet == nil {
		return nil, nil
	}
	jpg, err := frames.JPEG(sheet, 0)
	if err != nil {
		return nil, err
	}
	out := &defs.ContactSheet{
		CameraID: cameraID,
		From:     from,
		To:       to,
		Width:    sheet.Bounds().Dx(),
		Height:   sheet.Bounds().Dy(),
		JPEG:     jpg,
		Cells:    make([]defs.ContactSheetCell, 0, len(cells)),
	}
	for _, c := range cells {
		out.Cells = append(out.Cells, defs.ContactSheetCell{
			Index: c.Index, At: c.At.UTC(),
			X: c.Rect.Min.X, Y: c.Rect.Min.Y, Width: c.Rect.Dx(), Height: c.Rect.Dy(),
		})
	}
	return out, nil
}

// onV1CameraContactSheet serves GET /v1/cameras/{id}/contact-sheet.
//
// Query: from, to (RFC3339, required); count (1..36, default 16);
// width (pixels per frame, default 320); format=json|jpeg.
func (a *API) onV1CameraContactSheet(ctx *gin.Context) {
	cameraID := ctx.Param("id")
	from, to, err := parseFrameRange(ctx)
	if err != nil {
		a.writeError(ctx, http.StatusBadRequest, err)
		return
	}
	count, err := parseIntQuery(ctx, "count", contactSheetDefaultCount, 1, frames.MaxSheetFrames)
	if err != nil {
		a.writeError(ctx, http.StatusBadRequest, err)
		return
	}
	width, err := parseIntQuery(ctx, "width", contactSheetTileWidth, 64, contactSheetMaxTileWidth)
	if err != nil {
		a.writeError(ctx, http.StatusBadRequest, err)
		return
	}
	format := ctx.DefaultQuery("format", "json")
	if format != "json" && format != "jpeg" {
		a.writeError(ctx, http.StatusBadRequest, errors.New("format must be json or jpeg"))
		return
	}

	sheet, err := a.cameraContactSheet(ctx.Request.Context(), cameraID, from, to, count, width)
	if err != nil {
		a.writeFramesError(ctx, err)
		return
	}
	if sheet == nil {
		a.writeError(ctx, http.StatusNotFound, errors.New("no footage in that range"))
		return
	}
	a.auditView(ctx, auditActionFramesAccessed, "contact_sheet", cameraID, from, to, len(sheet.Cells))
	ctx.Header("Cache-Control", "no-store")
	if format == "jpeg" {
		ctx.Data(http.StatusOK, "image/jpeg", sheet.JPEG)
		return
	}
	ctx.JSON(http.StatusOK, sheet)
}
