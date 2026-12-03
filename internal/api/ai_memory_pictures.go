// Package api: the pictures of the people and vehicles the assistant
// remembers.
//
// A picture is kept as a JPEG under MemoryDir, in a folder per profile,
// with a row that says what it is. For a person, local face recognition
// looks at the picture when it is added and keeps a description of the
// face (an embedding) with the row; while face recognition is not
// running the picture waits as "pending" and RunMemoryUpkeep does it
// later. An embedding never leaves the database: no answer, log line,
// audit entry or tool result carries one.
package api //nolint:revive

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"image"
	"image/draw"
	"image/jpeg"
	"image/png"
	"io/fs"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/detect"
	"github.com/bluenviron/mediamtx/internal/frames"
	"github.com/bluenviron/mediamtx/internal/logger"
	"github.com/bluenviron/mediamtx/internal/store"
)

const (
	// memoryUpkeepEvery is how often pictures waiting for face
	// recognition are looked at.
	memoryUpkeepEvery = time.Minute
	// memorySuggestedEvery is how often the profiles the assistant made
	// itself are tidied.
	memorySuggestedEvery = time.Hour
	// memoryStrayAfter: a picture file no row names is removed at start
	// when it is older than this (left by a crash between the file and
	// the row).
	memoryStrayAfter = time.Hour
	// memoryFaceGrow is how much of a face's box is added on every side
	// when a profile keeps one face of an event's picture.
	memoryFaceGrow = 0.6
	// memoryPictureQuality is the JPEG quality pictures are stored at.
	memoryPictureQuality = 90

	memoryNoFace = "No face could be found in this picture. Use one where the face is clear and at least 40 pixels wide."
)

// The sources of a profile picture.
const (
	memoryPictureUpload = "upload"
	memoryPictureEvent  = "event"
	// memoryPictureFootage is a frame the assistant chose from recorded
	// footage.
	memoryPictureFootage = "footage"
)

var errMemoryNoFolder = &memoryError{
	status: http.StatusServiceUnavailable,
	text:   "Pictures cannot be kept: this recorder has no folder for the assistant's memory.",
}

// memoryFile is where a stored picture is, from its row's path. It is
// empty for a path that would leave the memory folder.
func (a *API) memoryFile(rel string) string {
	if a.MemoryDir == "" || rel == "" {
		return ""
	}
	clean := filepath.Clean(filepath.FromSlash(rel))
	if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return ""
	}
	return filepath.Join(a.MemoryDir, clean)
}

func (a *API) memoryRemoveFile(rel string) {
	if path := a.memoryFile(rel); path != "" {
		_ = os.Remove(path)
	}
}

// memoryRemoveFolder removes a profile's folder once it is empty.
func (a *API) memoryRemoveFolder(profileID string) {
	if path := a.memoryFile(profileID); path != "" {
		_ = os.Remove(path)
	}
}

// decodePicture reads an uploaded JPEG or PNG and turns a JPEG the way
// its EXIF orientation says, so a phone's picture is upright.
func decodePicture(data []byte) (*image.RGBA, error) {
	isJPEG := len(data) > 3 && data[0] == 0xFF && data[1] == 0xD8 && data[2] == 0xFF
	isPNG := len(data) > 8 && bytes.Equal(data[:8], []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A})
	if !isJPEG && !isPNG {
		return nil, memErrf(http.StatusUnsupportedMediaType, "Use a JPEG or PNG picture.")
	}
	decodeConfig, decode := png.DecodeConfig, png.Decode
	if isJPEG {
		decodeConfig, decode = jpeg.DecodeConfig, jpeg.Decode
	}
	cfg, err := decodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, memErrf(http.StatusBadRequest, "The picture could not be read.")
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width*cfg.Height > aiEventSnapshotMaxPixels {
		return nil, memErrf(http.StatusBadRequest, "The picture is too large: at most 40 million pixels.")
	}
	src, err := decode(bytes.NewReader(data))
	if err != nil {
		return nil, memErrf(http.StatusBadRequest, "The picture could not be read.")
	}
	rgba := image.NewRGBA(image.Rect(0, 0, src.Bounds().Dx(), src.Bounds().Dy()))
	draw.Draw(rgba, rgba.Bounds(), src, src.Bounds().Min, draw.Src)
	if isJPEG {
		rgba = turnPicture(rgba, exifOrientation(data))
	}
	return rgba, nil
}

// exifOrientation reads the orientation tag of a JPEG's EXIF block: 1
// to 8, or 1 when there is none or it cannot be read.
func exifOrientation(data []byte) int {
	// Walk the segments that come before the picture data.
	for i := 2; i+4 <= len(data); {
		if data[i] != 0xFF {
			return 1
		}
		marker := data[i+1]
		if marker == 0xFF {
			i++ // padding
			continue
		}
		if marker == 0xDA || marker == 0xD9 {
			return 1 // the picture data starts: no EXIF block
		}
		size := int(binary.BigEndian.Uint16(data[i+2:]))
		if size < 2 || i+2+size > len(data) {
			return 1
		}
		seg := data[i+4 : i+2+size]
		if marker == 0xE1 && len(seg) > 6 && string(seg[:6]) == "Exif\x00\x00" {
			return tiffOrientation(seg[6:])
		}
		i += 2 + size
	}
	return 1
}

// tiffOrientation finds tag 0x0112 in the first directory of a TIFF block.
func tiffOrientation(t []byte) int {
	if len(t) < 8 {
		return 1
	}
	var order binary.ByteOrder
	switch string(t[:2]) {
	case "II":
		order = binary.LittleEndian
	case "MM":
		order = binary.BigEndian
	default:
		return 1
	}
	if order.Uint16(t[2:]) != 42 {
		return 1
	}
	dir := int(order.Uint32(t[4:]))
	if dir < 8 || dir+2 > len(t) {
		return 1
	}
	n := int(order.Uint16(t[dir:]))
	for k := 0; k < n; k++ {
		e := dir + 2 + 12*k
		if e+12 > len(t) {
			return 1
		}
		if order.Uint16(t[e:]) != 0x0112 {
			continue
		}
		// A SHORT, one value, kept in the entry itself.
		if order.Uint16(t[e+2:]) != 3 || order.Uint32(t[e+4:]) != 1 {
			return 1
		}
		if v := int(order.Uint16(t[e+8:])); v >= 1 && v <= 8 {
			return v
		}
		return 1
	}
	return 1
}

// turnPicture turns a picture upright from its EXIF orientation. The
// mirrored values (2, 4, 5, 7) are treated as the turn next to them
// (1, 3, 6, 8): a mirrored face is still an upright face.
func turnPicture(src *image.RGBA, orientation int) *image.RGBA {
	w, h := src.Bounds().Dx(), src.Bounds().Dy()
	at := func(x, y int) []byte { return src.Pix[y*src.Stride+x*4 : y*src.Stride+x*4+4] }
	switch orientation {
	case 3, 4: // half a turn
		dst := image.NewRGBA(image.Rect(0, 0, w, h))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				copy(dst.Pix[(h-1-y)*dst.Stride+(w-1-x)*4:], at(x, y))
			}
		}
		return dst
	case 5, 6: // a quarter turn clockwise
		dst := image.NewRGBA(image.Rect(0, 0, h, w))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				copy(dst.Pix[x*dst.Stride+(h-1-y)*4:], at(x, y))
			}
		}
		return dst
	case 7, 8: // a quarter turn the other way
		dst := image.NewRGBA(image.Rect(0, 0, h, w))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				copy(dst.Pix[(w-1-x)*dst.Stride+y*4:], at(x, y))
			}
		}
		return dst
	}
	return src
}

// fitPicture scales a picture down so its longer side is at most long.
// Each output pixel is the average of the source pixels it covers.
func fitPicture(src *image.RGBA, long int) *image.RGBA {
	sw, sh := src.Bounds().Dx(), src.Bounds().Dy()
	if sw <= long && sh <= long {
		return src
	}
	dw, dh := long, max(1, sh*long/sw)
	if sh > sw {
		dw, dh = max(1, sw*long/sh), long
	}
	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
	for y := 0; y < dh; y++ {
		y0 := y * sh / dh
		y1 := max((y+1)*sh/dh, y0+1)
		for x := 0; x < dw; x++ {
			x0 := x * sw / dw
			x1 := max((x+1)*sw/dw, x0+1)
			var r, g, b, n uint32
			for sy := y0; sy < y1; sy++ {
				row := src.Pix[sy*src.Stride+x0*4 : sy*src.Stride+x1*4]
				for i := 0; i < len(row); i += 4 {
					r += uint32(row[i])
					g += uint32(row[i+1])
					b += uint32(row[i+2])
					n++
				}
			}
			o := dst.Pix[y*dst.Stride+x*4:]
			o[0], o[1], o[2], o[3] = uint8(r/n), uint8(g/n), uint8(b/n), 0xFF
		}
	}
	return dst
}

// cropPicture cuts a box, given as fractions of the picture and grown
// by grow of its own size on every side, out of a picture.
func cropPicture(src *image.RGBA, box [4]float64, grow float64) *image.RGBA {
	w, h := float64(src.Bounds().Dx()), float64(src.Bounds().Dy())
	x0 := int(math.Round((box[0] - box[2]*grow) * w))
	y0 := int(math.Round((box[1] - box[3]*grow) * h))
	x1 := int(math.Round((box[0] + box[2]*(1+grow)) * w))
	y1 := int(math.Round((box[1] + box[3]*(1+grow)) * h))
	r := image.Rect(x0, y0, x1, y1).Intersect(src.Bounds())
	if r.Dx() < 1 || r.Dy() < 1 {
		return src
	}
	dst := image.NewRGBA(image.Rect(0, 0, r.Dx(), r.Dy()))
	draw.Draw(dst, dst.Bounds(), src, r.Min, draw.Src)
	return dst
}

// memoryPicture is a picture made ready to be kept: scaled, written as
// a JPEG, and, for a person, looked at by face recognition.
type memoryPicture struct {
	img *image.RGBA
	jpg []byte
	// faceState is "" for a vehicle; for a person ok, no_face or pending
	// (face recognition is not running, or could not read it just now).
	faceState, faceModel string
	embedding            []float32
}

// memoryReadyPicture scales a picture, writes it as a JPEG and, for a
// person while face recognition is ready, looks for the face in it.
func (a *API) memoryReadyPicture(ctx context.Context, profile *store.AIProfile, img *image.RGBA) (*memoryPicture, error) {
	img = fitPicture(img, aiPictureLongSide)
	jpg, err := frames.JPEG(img, memoryPictureQuality)
	if err != nil {
		return nil, err
	}
	out := &memoryPicture{img: img, jpg: jpg}
	if profile.Kind != defs.AIMemoryPerson {
		return out, nil
	}
	out.faceState = defs.AIPictureFacePending
	if st := a.faceStatus(); st.State == defs.AIFaceReady {
		switch emb, found, ferr := a.largestFace(ctx, jpg); {
		case ferr != nil:
			// Face recognition stopped in the middle, or could not
			// read this picture now: the picture waits, and the
			// upkeep pass tries it again.
			if !a.facesStopped(ctx, ferr) {
				a.Log(logger.Warn, "assistant memory: face recognition could not read a new picture of %s, it will be tried again: %v", profile.Name, ferr)
			}
		case !found:
			out.faceState, out.faceModel = defs.AIPictureFaceNone, st.Model
		default:
			out.faceState, out.faceModel, out.embedding = defs.AIPictureFaceOK, st.Model, emb
		}
	}
	return out, nil
}

// memoryStorePicture keeps a picture of a profile: scaled, written as
// a JPEG, and, for a person, looked at by face recognition. id is the
// id to give it; empty makes one up.
//
// For a person while face recognition is ready and no face is found:
// with keepWithoutFace the picture is kept all the same, marked
// "no_face" (a picture the assistant keeps of a sighting: someone seen
// from behind is still someone to know again by their looks); without
// it nothing is kept (422), so a person who uploads a picture is told
// it will not help face recognition. While face recognition is not
// ready the picture is kept as "pending". A vehicle's picture has no
// face state.
//
// Working on its own the assistant can only add a picture to a profile
// it suggested: no picture a camera took becomes part of a confirmed
// identity without a person.
func (a *API) memoryStorePicture(
	ctx context.Context, by memoryBy, profile *store.AIProfile, id string, img *image.RGBA, source, eventID string,
	keepWithoutFace bool,
) (*store.AIProfilePicture, error) {
	if by.onItsOwn() && profile.Trust != defs.AITrustSuggested {
		return nil, errMemoryOnlyAPerson
	}
	if a.MemoryDir == "" {
		return nil, errMemoryNoFolder
	}
	ready, err := a.memoryReadyPicture(ctx, profile, img)
	if err != nil {
		return nil, err
	}
	return a.memoryStoreReady(ctx, by, profile, id, ready, source, eventID, keepWithoutFace, time.Time{})
}

// memoryStoreReady keeps a picture that memoryReadyPicture made, under
// the rules of memoryStorePicture. at is when the picture was taken;
// zero means now.
func (a *API) memoryStoreReady(
	ctx context.Context, by memoryBy, profile *store.AIProfile, id string, ready *memoryPicture, source, eventID string,
	keepWithoutFace bool, at time.Time,
) (*store.AIProfilePicture, error) {
	if by.onItsOwn() && profile.Trust != defs.AITrustSuggested {
		return nil, errMemoryOnlyAPerson
	}
	if a.MemoryDir == "" {
		return nil, errMemoryNoFolder
	}
	have, err := a.Store.AIProfiles.Pictures(ctx, profile.ID)
	if err != nil {
		return nil, err
	}
	if len(have) >= aiProfilePicturesMax {
		return nil, memErrf(http.StatusConflict, "%s already has %d pictures. Remove one first.", profile.Name, aiProfilePicturesMax)
	}
	if ready.faceState == defs.AIPictureFaceNone && !keepWithoutFace {
		return nil, memErrf(http.StatusUnprocessableEntity, memoryNoFace)
	}
	img, jpg := ready.img, ready.jpg
	if id == "" {
		id = uuid.NewString()
	}
	row := &store.AIProfilePicture{
		ID: id, ProfileID: profile.ID, Path: profile.ID + "/" + id + ".jpg",
		Width: img.Bounds().Dx(), Height: img.Bounds().Dy(), SizeBytes: int64(len(jpg)),
		Source: source, EventID: eventID,
		FaceState: ready.faceState, FaceModel: ready.faceModel, Embedding: ready.embedding,
		CreatedAt: at,
	}

	path := a.memoryFile(row.Path)
	if path == "" {
		return nil, errMemoryNoFolder
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, jpg, 0o600); err != nil {
		return nil, err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return nil, err
	}
	// On its own the store checks the trust again as it writes: the
	// profile read earlier may have been confirmed since (the face
	// model ran in between).
	add := a.Store.AIProfiles.AddPicture
	if by.onItsOwn() {
		add = a.Store.AIProfiles.AddPictureToSuggested
	}
	if err := add(ctx, row); err != nil {
		_ = os.Remove(path)
		if errors.Is(err, store.ErrAIProfileNotSuggested) {
			return nil, errMemoryOnlyAPerson
		}
		return nil, memoryNotFound(err, "profile")
	}
	row.Embedding = nil
	a.auditMemory(by, auditActionMemoryPictureAdded, profile.Kind, profile.ID, profile.Name, map[string]string{
		"picture": row.ID, "source": source, "event_id": eventID, "face": row.FaceState,
	})
	return row, nil
}

// largestFace finds the faces in a picture and returns the embedding
// of the largest. found is false when there is none.
func (a *API) largestFace(ctx context.Context, jpg []byte) (embedding []float32, found bool, err error) {
	faces, err := a.Faces.Faces(ctx, jpg, nil)
	if err != nil {
		return nil, false, err
	}
	best, area := -1, 0.0
	for i := range faces {
		if len(faces[i].Embedding) == 0 {
			continue
		}
		if sz := faces[i].Box[2] * faces[i].Box[3]; best < 0 || sz > area {
			best, area = i, sz
		}
	}
	if best < 0 {
		return nil, false, nil
	}
	return faces[best].Embedding, true, nil
}

// memoryUploadPicture keeps an uploaded JPEG or PNG as a picture of a profile.
func (a *API) memoryUploadPicture(ctx context.Context, by memoryBy, profileID string, data []byte) (*store.AIProfilePicture, error) {
	if a.Store == nil {
		return nil, errMemoryUnavailable
	}
	profile, err := a.Store.AIProfiles.Get(ctx, profileID)
	if err != nil {
		return nil, memoryNotFound(err, "profile")
	}
	img, err := decodePicture(data)
	if err != nil {
		return nil, err
	}
	return a.memoryStorePicture(ctx, by, profile, "", img, memoryPictureUpload, "", false)
}

// memoryEventPictureKinds are an event's stored pictures in the order
// a profile takes one: the first there is.
func memoryEventPictureKinds(profileKind string) []string {
	if profileKind == defs.AIMemoryVehicle {
		return []string{"vehicle", "best", "full"}
	}
	return []string{"face", "best", "full"}
}

// memoryEventPicture keeps an event's picture as a picture of a
// profile ("use this face"). For a person, face is the index of one
// face in the event's recognition: the picture kept is then that
// face's box with room around it, so the profile holds that person
// only. id is the id to give the picture; empty makes one up.
func (a *API) memoryEventPicture(ctx context.Context, by memoryBy, profileID, id, eventID string, face *int) (*store.AIProfilePicture, error) {
	if a.Store == nil {
		return nil, errMemoryUnavailable
	}
	profile, err := a.Store.AIProfiles.Get(ctx, profileID)
	if err != nil {
		return nil, memoryNotFound(err, "profile")
	}
	if eventID == "" {
		return nil, memErrf(http.StatusBadRequest, "Say which event's picture to use.")
	}
	ev, err := a.Store.Events.GetByID(ctx, eventID)
	if err != nil || ev == nil {
		return nil, memErrf(http.StatusNotFound, "There is no event with that id; it may have been removed by event retention.")
	}
	var box *[4]float64
	kinds := memoryEventPictureKinds(profile.Kind)
	if face != nil {
		if profile.Kind != defs.AIMemoryPerson {
			return nil, memErrf(http.StatusBadRequest, "Only a person's picture is cut to a face.")
		}
		var rec defs.EventRecognition
		if ev.RecognisedJSON != "" {
			_ = json.Unmarshal([]byte(ev.RecognisedJSON), &rec)
		}
		if *face < 0 || *face >= len(rec.Faces) {
			return nil, memErrf(http.StatusBadRequest, "This event has no face with that number.")
		}
		box = &rec.Faces[*face].Box
		// The box is a place in the picture the faces were found in.
		kinds = []string{"face"}
	}
	var data []byte
	for _, kind := range kinds {
		row, gerr := a.Store.EventSnapshots.Get(ctx, eventID, kind)
		if gerr != nil || row == nil {
			continue
		}
		fi, serr := os.Stat(row.Path)
		if serr != nil || fi.Size() == 0 || fi.Size() > aiPictureMaxBytes {
			continue
		}
		if data, err = os.ReadFile(row.Path); err == nil && len(data) > 0 {
			break
		}
		data = nil
	}
	if data == nil {
		return nil, memErrf(http.StatusNotFound, "This event has no picture.")
	}
	img, err := decodePicture(data)
	if err != nil {
		return nil, memErrf(http.StatusNotFound, "This event has no picture.")
	}
	if box != nil {
		img = cropPicture(img, *box, memoryFaceGrow)
	}
	return a.memoryStorePicture(ctx, by, profile, id, img, memoryPictureEvent, eventID, false)
}

// memoryFootagePicture keeps one frame of a camera's recorded footage
// as a picture of a profile: the frame at `at`, cut to crop when it is
// given. A person's picture is kept whether or not a face is found in
// it: the assistant chose the frame for what it shows.
func (a *API) memoryFootagePicture(
	ctx context.Context, by memoryBy, profileID, id, cameraID string, at time.Time, crop *frames.Rect,
) (*store.AIProfilePicture, error) {
	if a.Store == nil {
		return nil, errMemoryUnavailable
	}
	profile, err := a.Store.AIProfiles.Get(ctx, profileID)
	if err != nil {
		return nil, memoryNotFound(err, "profile")
	}
	if by.onItsOwn() && profile.Trust != defs.AITrustSuggested {
		return nil, errMemoryOnlyAPerson
	}
	got, err := a.cameraFrames(ctx, cameraID, frames.Request{
		From: at, To: at.Add(time.Second), Times: []time.Time{at}, Mode: frames.ModeExact, Max: 1,
		Width: frames.MaxWidth, Crop: crop,
	})
	if err != nil {
		return nil, memErrf(http.StatusNotFound, "The frame could not be read: %s", err.Error())
	}
	if len(got) == 0 || got[0].Image == nil {
		return nil, memErrf(http.StatusNotFound, "No footage was recorded on that camera at that moment.")
	}
	return a.memoryStorePicture(ctx, by, profile, id, got[0].Image, memoryPictureFootage, "", true)
}

func (a *API) memoryDeletePicture(ctx context.Context, by memoryBy, id string) error {
	if a.Store == nil {
		return errMemoryUnavailable
	}
	pic, err := a.Store.AIProfiles.GetPicture(ctx, id)
	if err != nil {
		return memoryNotFound(err, "picture")
	}
	kind, name := "profile", ""
	if p, perr := a.Store.AIProfiles.Get(ctx, pic.ProfileID); perr == nil {
		kind, name = p.Kind, p.Name
		if by.onItsOwn() && p.Trust != defs.AITrustSuggested {
			return errMemoryOnlyAPerson
		}
	}
	path, err := a.Store.AIProfiles.DeletePicture(ctx, id)
	if err != nil {
		return memoryNotFound(err, "picture")
	}
	a.memoryRemoveFile(path)
	a.auditMemory(by, auditActionMemoryPictureRemoved, kind, pic.ProfileID, name, map[string]string{"picture": id})
	return nil
}

// profilePictureJPEG reads one stored profile picture, scaled to width
// (0 = as stored).
func (a *API) profilePictureJPEG(ctx context.Context, pictureID string, width int) ([]byte, error) {
	if a.Store == nil {
		return nil, errMemoryUnavailable
	}
	pic, err := a.Store.AIProfiles.GetPicture(ctx, pictureID)
	if err != nil {
		return nil, memoryNotFound(err, "picture")
	}
	path := a.memoryFile(pic.Path)
	if path == "" {
		return nil, errMemoryNoFolder
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, memErrf(http.StatusNotFound, "The picture's file is gone.")
		}
		return nil, err
	}
	if width <= 0 {
		return data, nil
	}
	return scaleDownJPEG(data, width)
}

// ---- upkeep ------------------------------------------------------------------

// RunMemoryUpkeep looks after the assistant's profiles and their
// pictures until ctx ends: once at start it removes picture files a
// crash left without a row, every minute it has face recognition look
// at the pictures that are still waiting for it, and at start and every
// hour it tidies the profiles the assistant suggested
// (memorySuggestedUpkeep). It never touches anything
// outside MemoryDir. Core starts it.
func (a *API) RunMemoryUpkeep(ctx context.Context) {
	if a.Store == nil {
		<-ctx.Done()
		return
	}
	a.memorySweepFiles(ctx, time.Now())
	a.memoryEmbedPending(ctx)
	suggested := time.Now()
	a.memorySuggestedUpkeep(ctx, suggested)
	ticker := time.NewTicker(memoryUpkeepEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			a.memoryEmbedPending(ctx)
			if now.Sub(suggested) >= memorySuggestedEvery {
				suggested = now
				a.memorySuggestedUpkeep(ctx, now)
			}
		}
	}
}

// memorySweepFiles removes the *.jpg files under MemoryDir that no row
// names and that are older than an hour.
func (a *API) memorySweepFiles(ctx context.Context, now time.Time) {
	if a.MemoryDir == "" || a.Store == nil {
		return
	}
	pictures, err := a.Store.AIProfiles.AllPictures(ctx)
	if err != nil {
		return
	}
	named := map[string]bool{}
	for _, p := range pictures {
		if path := a.memoryFile(p.Path); path != "" {
			named[path] = true
		}
	}
	removed := 0
	_ = filepath.WalkDir(a.MemoryDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !d.Type().IsRegular() || filepath.Ext(path) != ".jpg" || named[path] {
			return nil
		}
		if info, ierr := d.Info(); ierr == nil && now.Sub(info.ModTime()) > memoryStrayAfter {
			if os.Remove(path) == nil {
				removed++
			}
		}
		return nil
	})
	if removed > 0 {
		a.Log(logger.Info, "assistant memory: removed %d picture files that belonged to nothing", removed)
	}
}

// memoryEmbedPending has face recognition look at the pictures of
// people that are waiting for it, or that were looked at by another
// face model. A picture in which no face is found stays, marked so.
func (a *API) memoryEmbedPending(ctx context.Context) {
	if a.Store == nil || a.Faces == nil {
		return
	}
	st := a.Faces.FaceStatus()
	if st.State != defs.AIFaceReady || st.Model == "" {
		return
	}
	waiting, err := a.Store.AIProfiles.PendingFacePictures(ctx, st.Model)
	if err != nil {
		return
	}
	for _, pic := range waiting {
		if ctx.Err() != nil {
			return
		}
		path := a.memoryFile(pic.Path)
		if path == "" {
			continue
		}
		jpg, rerr := os.ReadFile(path)
		if rerr != nil {
			continue
		}
		emb, found, ferr := a.largestFace(ctx, jpg)
		switch {
		case ferr != nil && a.facesStopped(ctx, ferr):
			// Face recognition stopped: the rest waits for the next pass.
			return
		case ferr != nil:
			// This picture could not be read. The others are not held
			// up by it, and it is not tried for ever.
			if memoryFaceFailed.again(pic.ID) {
				continue
			}
			a.Log(logger.Warn, "assistant memory: face recognition could not read picture %s in %d tries, so it counts as having no face: %v",
				pic.ID, memoryFaceTries, ferr)
			_ = a.Store.AIProfiles.SetPictureFace(ctx, pic.ID, defs.AIPictureFaceNone, st.Model, nil)
		case !found:
			_ = a.Store.AIProfiles.SetPictureFace(ctx, pic.ID, defs.AIPictureFaceNone, st.Model, nil)
		default:
			_ = a.Store.AIProfiles.SetPictureFace(ctx, pic.ID, defs.AIPictureFaceOK, st.Model, emb)
		}
		if ferr == nil {
			memoryFaceFailed.forget(pic.ID)
		}
	}
}

// facesStopped says whether an error of face recognition means that it
// is not running (or that the work was called off), and not that one
// picture could not be read.
func (a *API) facesStopped(ctx context.Context, err error) bool {
	return ctx.Err() != nil || errors.Is(err, detect.ErrFacesUnavailable) ||
		a.Faces == nil || a.Faces.FaceStatus().State != defs.AIFaceReady
}

// memoryFaceTries is how many passes try a waiting picture that face
// recognition answers with an error before it counts as having no face.
const memoryFaceTries = 3

// memoryFaceFailed counts, per waiting picture, the passes in which
// face recognition could not read it. It is kept in memory only: after
// a restart a picture gets its tries again.
var memoryFaceFailed = &faceFailures{n: map[string]int{}}

type faceFailures struct {
	mu sync.Mutex
	n  map[string]int
}

// again counts one more failure of a picture and says whether it is to
// be tried again.
func (f *faceFailures) again(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.n[id]++
	if f.n[id] < memoryFaceTries {
		return true
	}
	delete(f.n, id)
	return false
}

func (f *faceFailures) forget(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.n, id)
}
