package api //nolint:revive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/detect"
	"github.com/bluenviron/mediamtx/internal/rbac"
	"github.com/bluenviron/mediamtx/internal/store"
)

// fakeFaces stands in for local face recognition: it reports the
// status it is given and finds the faces it is given in every picture.
type fakeFaces struct {
	mu     sync.Mutex
	status defs.AIFaceStatus
	faces  []FoundFace
	err    error
	calls  int
}

const fakeFaceModel = "face-model-of-the-test"

func (f *fakeFaces) Faces(_ context.Context, jpg []byte, _ [][4]float64) ([]FoundFace, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if len(jpg) < 3 || jpg[0] != 0xFF || jpg[1] != 0xD8 {
		return nil, errors.New("the picture given to face recognition is not a JPEG")
	}
	return f.faces, f.err
}

func (f *fakeFaces) FaceStatus() defs.AIFaceStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.status
}

func (f *fakeFaces) set(state string, faces ...FoundFace) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status = defs.AIFaceStatus{State: state}
	if state == defs.AIFaceReady {
		f.status.Model = fakeFaceModel
	}
	f.faces = faces
}

// unit is a face embedding of the test: a unit vector whose similarity
// to the first axis is the one given. The rest of it is on the third
// axis, so it is unlike the second and the fourth.
func unit(similarity float64) []float32 {
	rest := float32(0)
	if similarity < 1 {
		rest = float32(sqrt(1 - similarity*similarity))
	}
	return []float32{float32(similarity), 0, rest, 0}
}

func sqrt(v float64) float64 {
	z := v
	for i := 0; i < 40 && z > 0; i++ {
		z = (z + v/z) / 2
	}
	return z
}

// memoryEnv is the case chat environment with two cameras, a folder for
// profile pictures and a fake face finder that is ready and finds one
// face in every picture.
type memoryEnv struct {
	*caseTestEnv
	faces *fakeFaces
	door  string // "Doorbell"
	drive string // "Driveway"
}

func newMemoryEnv(t *testing.T) *memoryEnv {
	t.Helper()
	// The audit log is one per process: the tests here count its entries.
	freshAuditLog(t)
	env := &memoryEnv{caseTestEnv: newCaseChatEnv(t), faces: &fakeFaces{}}
	env.door, env.drive = env.cam1, env.cam2
	for id, name := range map[string]string{env.door: "Doorbell", env.drive: "Driveway"} {
		require.NoError(t, env.api.Store.Cameras.Insert(context.Background(), &store.Camera{
			ID: id, Name: strings.ToLower(name), DisplayName: name, SourceType: "rtsp", SourceURL: "rtsp://example.invalid/s", Enabled: true,
		}))
	}
	env.faces.set(defs.AIFaceReady, FoundFace{Box: [4]float64{0.4, 0.3, 0.2, 0.3}, Score: 0.9, Embedding: unit(1)})
	env.api.Faces = env.faces
	env.api.MemoryDir = filepath.Join(t.TempDir(), "memory")
	return env
}

// raw sends a body as it is, with its own content type.
func (e *memoryEnv) raw(t *testing.T, path, contentType string, body []byte) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, e.srv.URL+path, bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", contentType)
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer res.Body.Close()
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(res.Body)
	return res.StatusCode, buf.String()
}

func (e *memoryEnv) person(t *testing.T, name string) defs.AIProfile {
	t.Helper()
	var p defs.AIProfile
	code, body := e.call(t, http.MethodPost, "/v1/ai/memory/profiles", map[string]any{"kind": "person", "name": name}, &p)
	require.Equal(t, http.StatusCreated, code, body)
	return p
}

func (e *memoryEnv) vehicle(t *testing.T, name, ownerID, plate string) defs.AIProfile {
	t.Helper()
	var p defs.AIProfile
	code, body := e.call(t, http.MethodPost, "/v1/ai/memory/profiles",
		map[string]any{"kind": "vehicle", "name": name, "owner_id": ownerID, "plate": plate, "description": "white pickup"}, &p)
	require.Equal(t, http.StatusCreated, code, body)
	return p
}

func (e *memoryEnv) picture(t *testing.T, profileID string, body []byte) defs.AIProfilePicture {
	t.Helper()
	code, raw := e.raw(t, "/v1/ai/memory/profiles/"+profileID+"/pictures", "image/jpeg", body)
	require.Equal(t, http.StatusCreated, code, raw)
	var pic defs.AIProfilePicture
	require.NoError(t, json.Unmarshal([]byte(raw), &pic))
	return pic
}

func (e *memoryEnv) memory(t *testing.T) defs.AIMemory {
	t.Helper()
	var m defs.AIMemory
	code, body := e.call(t, http.MethodGet, "/v1/ai/memory", nil, &m)
	require.Equal(t, http.StatusOK, code, body)
	require.NotContains(t, strings.ToLower(body), "embedding")
	return m
}

// memoryAudit returns the memory.* audit entries by action, oldest first.
func memoryAudit(t *testing.T) map[string][]defs.AuditLogEntry {
	t.Helper()
	out := map[string][]defs.AuditLogEntry{}
	for action, list := range auditActions(t) {
		if strings.HasPrefix(action, "memory.") {
			out[action] = list
		}
	}
	return out
}

func picJPEG(t *testing.T, w, h int, at func(x, y int) color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, at(x, y))
		}
	}
	var buf bytes.Buffer
	require.NoError(t, jpeg.Encode(&buf, img, &jpeg.Options{Quality: 95}))
	return buf.Bytes()
}

func grey(int, int) color.RGBA { return color.RGBA{120, 120, 120, 255} }

// withOrientation puts an EXIF block that says the given orientation
// at the front of a JPEG.
func withOrientation(jpg []byte, orientation byte) []byte {
	tiff := []byte{
		'M', 'M', 0, 42, 0, 0, 0, 8, // big endian, first directory at 8
		0, 1, // one entry
		0x01, 0x12, 0, 3, 0, 0, 0, 1, 0, orientation, 0, 0, // orientation, SHORT, one value
		0, 0, 0, 0, // no further directory
	}
	seg := append([]byte("Exif\x00\x00"), tiff...)
	out := append([]byte{}, jpg[:2]...)
	out = append(out, 0xFF, 0xE1, byte((len(seg)+2)>>8), byte(len(seg)+2))
	out = append(out, seg...)
	return append(out, jpg[2:]...)
}

func decodeStored(t *testing.T, path string) image.Image {
	t.Helper()
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	img, err := jpeg.Decode(bytes.NewReader(raw))
	require.NoError(t, err)
	return img
}

func TestMemoryNotes(t *testing.T) {
	env := newMemoryEnv(t)
	ctx := context.Background()

	var n defs.AINote
	code, body := env.call(t, http.MethodPost, "/v1/ai/memory/notes", map[string]any{"text": "  Bins go out on Thursday night.  "}, &n)
	require.Equal(t, http.StatusCreated, code, body)
	require.Equal(t, "Bins go out on Thursday night.", n.Text)
	require.Equal(t, defs.AINoteByPerson, n.Source)
	require.Empty(t, n.CameraID)
	require.Equal(t, defs.CaseActorUser, n.WrittenBy.Kind)
	require.Equal(t, "ethan", n.WrittenBy.Name)

	var about defs.AINote
	code, body = env.call(t, http.MethodPost, "/v1/ai/memory/notes", map[string]any{"text": "The gate sticks.", "camera_id": env.drive}, &about)
	require.Equal(t, http.StatusCreated, code, body)
	require.Equal(t, env.drive, about.CameraID)

	// Refusals.
	for _, c := range []struct {
		in   map[string]any
		code int
		say  string
	}{
		{map[string]any{"text": "   "}, 400, "must not be empty"},
		{map[string]any{"text": strings.Repeat("x", aiNoteMaxChars+1)}, 400, "at most 400 characters"},
		{map[string]any{"text": "A note.", "camera_id": "no-such-camera"}, 400, "no camera with that id"},
		{map[string]any{"text": "A note.", "source": "assistant"}, 400, "not valid"},
	} {
		code, body = env.call(t, http.MethodPost, "/v1/ai/memory/notes", c.in, nil)
		require.Equal(t, c.code, code, body)
		require.Contains(t, body, c.say)
	}

	// Change the text, then the camera.
	code, body = env.call(t, http.MethodPatch, "/v1/ai/memory/notes/"+n.ID, map[string]any{"text": "Bins go out on Wednesday night."}, &n)
	require.Equal(t, http.StatusOK, code, body)
	require.Equal(t, "Bins go out on Wednesday night.", n.Text)
	require.Empty(t, n.CameraID, "a field that was not sent stays")
	code, body = env.call(t, http.MethodPatch, "/v1/ai/memory/notes/"+n.ID, map[string]any{"camera_id": env.door}, &n)
	require.Equal(t, http.StatusOK, code, body)
	require.Equal(t, env.door, n.CameraID)
	require.Equal(t, "Bins go out on Wednesday night.", n.Text)
	code, body = env.call(t, http.MethodPatch, "/v1/ai/memory/notes/"+n.ID, map[string]any{"camera_id": "nope"}, nil)
	require.Equal(t, http.StatusBadRequest, code, body)
	code, body = env.call(t, http.MethodPatch, "/v1/ai/memory/notes/no-such-note", map[string]any{"text": "x"}, nil)
	require.Equal(t, http.StatusNotFound, code, body)

	require.Len(t, env.memory(t).Notes, 2)

	// A scope takes forty notes from people and no more.
	for i := 0; i < aiNotesToldPerScope; i++ {
		require.NoError(t, env.api.Store.AINotes.Insert(ctx, &store.AINote{Text: fmt.Sprint("note ", i), Source: defs.AINoteByPerson}))
	}
	code, body = env.call(t, http.MethodPost, "/v1/ai/memory/notes", map[string]any{"text": "One too many."}, nil)
	require.Equal(t, http.StatusConflict, code, body)
	require.Contains(t, body, "already 40 notes about the whole site")
	// Another scope still has room, and a full scope takes no note moved into it.
	code, body = env.call(t, http.MethodPost, "/v1/ai/memory/notes", map[string]any{"text": "Room here.", "camera_id": env.drive}, nil)
	require.Equal(t, http.StatusCreated, code, body)
	code, body = env.call(t, http.MethodPatch, "/v1/ai/memory/notes/"+about.ID, map[string]any{"camera_id": ""}, nil)
	require.Equal(t, http.StatusConflict, code, body)

	code, body = env.call(t, http.MethodDelete, "/v1/ai/memory/notes/"+n.ID, nil, nil)
	require.Equal(t, http.StatusNoContent, code, body)
	code, _ = env.call(t, http.MethodDelete, "/v1/ai/memory/notes/"+n.ID, nil, nil)
	require.Equal(t, http.StatusNotFound, code)

	// The audit log says who did what, with the start of the text.
	audit := memoryAudit(t)
	require.Len(t, audit[auditActionMemoryRemembered], 3)
	first := audit[auditActionMemoryRemembered][0]
	require.Equal(t, defs.AuditActorKindLocalUser, first.ActorKind)
	require.Equal(t, "user-1", first.ActorID)
	require.Equal(t, "note", first.Attributes["kind"])
	require.Equal(t, "Bins go out on Thursday night.", first.Attributes["text"])
	require.Len(t, audit[auditActionMemoryUpdated], 2)
	require.Len(t, audit[auditActionMemoryForgotten], 1)
}

func TestMemoryProfiles(t *testing.T) {
	env := newMemoryEnv(t)
	ctx := context.Background()

	makayla := env.person(t, "Makayla")
	require.Equal(t, "person", makayla.Kind)
	require.NotNil(t, makayla.Pictures, "the list is never null")
	require.Zero(t, makayla.Faces)

	// The name is taken whatever its case, per kind.
	code, body := env.call(t, http.MethodPost, "/v1/ai/memory/profiles", map[string]any{"kind": "person", "name": "MAKAYLA"}, nil)
	require.Equal(t, http.StatusConflict, code, body)
	require.Contains(t, body, "already in the assistant's memory")
	code, body = env.call(t, http.MethodPost, "/v1/ai/memory/profiles", map[string]any{"kind": "vehicle", "name": "Makayla"}, nil)
	require.Equal(t, http.StatusCreated, code, body)

	truck := env.vehicle(t, "Makayla's truck", makayla.ID, "abc-1234")
	require.Equal(t, makayla.ID, truck.OwnerID)
	require.Equal(t, "Makayla", truck.OwnerName)
	require.Equal(t, "abc-1234", truck.Plate, "the plate is kept as it was written")
	row, err := env.api.Store.AIProfiles.Get(ctx, truck.ID)
	require.NoError(t, err)
	require.Equal(t, "ABC1234", row.PlateKey)

	for _, c := range []struct {
		in  map[string]any
		say string
	}{
		{map[string]any{"kind": "person", "name": " "}, "must not be empty"},
		{map[string]any{"kind": "person", "name": strings.Repeat("n", aiProfileNameMax+1)}, "at most 60 characters"},
		{map[string]any{"kind": "person", "name": "A", "description": strings.Repeat("d", aiProfileDescMax+1)}, "at most 600 characters"},
		{map[string]any{"kind": "person", "name": "A", "notes": strings.Repeat("d", aiProfileNotesMax+1)}, "at most 1000 characters"},
		{map[string]any{"kind": "animal", "name": "Rex"}, "person or vehicle"},
		{map[string]any{"kind": "person", "name": "Ethan", "owner_id": makayla.ID}, "Only a vehicle belongs to a person"},
		{map[string]any{"kind": "person", "name": "Ethan", "plate": "ABC123"}, "Only a vehicle has a plate"},
		{map[string]any{"kind": "vehicle", "name": "Van", "owner_id": truck.ID}, "must be a person"},
		{map[string]any{"kind": "vehicle", "name": "Van", "owner_id": "nobody"}, "must be a person"},
		{map[string]any{"kind": "vehicle", "name": "Van", "plate": "-"}, "not a plate"},
		{map[string]any{"kind": "vehicle", "name": "Van", "colour": "blue"}, "not valid"},
	} {
		code, body = env.call(t, http.MethodPost, "/v1/ai/memory/profiles", c.in, nil)
		require.Equal(t, http.StatusBadRequest, code, body)
		require.Contains(t, body, c.say)
	}

	// Changes: only what was sent; the kind cannot be changed.
	var got defs.AIProfile
	code, body = env.call(t, http.MethodPatch, "/v1/ai/memory/profiles/"+truck.ID, map[string]any{"plate": "XYZ 999", "notes": "Parks on the left."}, &got)
	require.Equal(t, http.StatusOK, code, body)
	require.Equal(t, "XYZ 999", got.Plate)
	require.Equal(t, "Parks on the left.", got.Notes)
	require.Equal(t, "white pickup", got.Description)
	require.Equal(t, makayla.ID, got.OwnerID)
	code, body = env.call(t, http.MethodPatch, "/v1/ai/memory/profiles/"+truck.ID, map[string]any{"kind": "person"}, nil)
	require.Equal(t, http.StatusBadRequest, code, body)
	code, body = env.call(t, http.MethodPatch, "/v1/ai/memory/profiles/"+truck.ID, map[string]any{"name": "makayla"}, nil)
	require.Equal(t, http.StatusConflict, code, body, "another vehicle has that name")
	code, body = env.call(t, http.MethodPatch, "/v1/ai/memory/profiles/"+makayla.ID, map[string]any{"owner_id": makayla.ID}, nil)
	require.Equal(t, http.StatusBadRequest, code, body)
	code, body = env.call(t, http.MethodPatch, "/v1/ai/memory/profiles/"+truck.ID, map[string]any{"owner_id": ""}, &got)
	require.Equal(t, http.StatusOK, code, body)
	require.Empty(t, got.OwnerID)
	code, _ = env.call(t, http.MethodPatch, "/v1/ai/memory/profiles/nobody", map[string]any{"name": "x"}, nil)
	require.Equal(t, http.StatusNotFound, code)

	m := env.memory(t)
	require.Len(t, m.People, 1)
	require.Len(t, m.Vehicles, 2)
	require.Equal(t, defs.AIFaceReady, m.Face.State)

	// Fifty of a kind and no more.
	for i := 0; i < aiProfilesPerKind-1; i++ {
		require.NoError(t, env.api.Store.AIProfiles.Insert(ctx, &store.AIProfile{Kind: "person", Name: fmt.Sprint("person ", i)}))
	}
	code, body = env.call(t, http.MethodPost, "/v1/ai/memory/profiles", map[string]any{"kind": "person", "name": "One too many"}, nil)
	require.Equal(t, http.StatusConflict, code, body)
	require.Contains(t, body, "already 50 people")
}

// Deleting a profile removes its pictures (rows and files) and every
// standing instruction that names it, and says which.
func TestMemoryProfileDeleteTakesPicturesAndInstructions(t *testing.T) {
	env := newMemoryEnv(t)
	ctx := context.Background()
	makayla, ethan := env.person(t, "Makayla"), env.person(t, "Ethan")
	pic := env.picture(t, makayla.ID, picJPEG(t, 64, 48, grey))
	file := filepath.Join(env.api.MemoryDir, makayla.ID, pic.ID+".jpg")
	require.FileExists(t, file)

	post := func(text string, profiles ...string) defs.AIInstruction {
		var in defs.AIInstruction
		code, body := env.call(t, http.MethodPost, "/v1/ai/memory/instructions",
			map[string]any{"text": text, "repeat": "daily", "profile_ids": profiles}, &in)
		require.Equal(t, http.StatusCreated, code, body)
		return in
	}
	hers, both, his := post("Welcome Makayla home.", makayla.ID), post("Greet them.", ethan.ID, makayla.ID), post("Greet Ethan.", ethan.ID)

	var gone defs.AIProfileDeleted
	code, body := env.call(t, http.MethodDelete, "/v1/ai/memory/profiles/"+makayla.ID, nil, &gone)
	require.Equal(t, http.StatusOK, code, body)
	require.ElementsMatch(t, []string{hers.ID, both.ID}, gone.DeletedInstructions)
	require.NoFileExists(t, file)
	require.NoDirExists(t, filepath.Dir(file))
	_, err := env.api.Store.AIProfiles.GetPicture(ctx, pic.ID)
	require.ErrorIs(t, err, store.ErrAIMemoryNotFound)
	m := env.memory(t)
	require.Len(t, m.People, 1)
	require.Len(t, m.Instructions, 1)
	require.Equal(t, his.ID, m.Instructions[0].ID)

	// Nothing went with Ethan but his own instruction; the list is never null.
	code, body = env.call(t, http.MethodDelete, "/v1/ai/memory/instructions/"+his.ID, nil, nil)
	require.Equal(t, http.StatusNoContent, code, body)
	code, body = env.call(t, http.MethodDelete, "/v1/ai/memory/profiles/"+ethan.ID, nil, &gone)
	require.Equal(t, http.StatusOK, code, body)
	require.Contains(t, body, `"deleted_instructions":[]`)
	code, _ = env.call(t, http.MethodDelete, "/v1/ai/memory/profiles/"+ethan.ID, nil, nil)
	require.Equal(t, http.StatusNotFound, code)

	forgotten := memoryAudit(t)[auditActionMemoryForgotten]
	require.Len(t, forgotten, 5, "two profiles and three instructions")
	require.Equal(t, "Makayla", forgotten[0].Attributes["name"])
	require.Equal(t, "2", forgotten[0].Attributes["instructions"])
}

func TestMemoryInstructions(t *testing.T) {
	env := newMemoryEnv(t)
	ctx := context.Background()
	makayla := env.person(t, "Makayla")

	var in defs.AIInstruction
	code, body := env.call(t, http.MethodPost, "/v1/ai/memory/instructions", map[string]any{
		"text": "Welcome Makayla home.", "repeat": "daily", "profile_ids": []string{makayla.ID, makayla.ID}, "camera_ids": []string{env.door},
	}, &in)
	require.Equal(t, http.StatusCreated, code, body)
	require.Equal(t, []string{makayla.ID}, in.ProfileIDs, "a repeated id is kept once")
	require.Equal(t, []string{env.door}, in.CameraIDs)
	require.True(t, in.Due)
	require.Nil(t, in.LastDoneAt)

	var bare defs.AIInstruction
	code, body = env.call(t, http.MethodPost, "/v1/ai/memory/instructions", map[string]any{"text": "Switch the light on for visitors.", "repeat": "each_time"}, &bare)
	require.Equal(t, http.StatusCreated, code, body)
	require.Contains(t, body, `"profile_ids":[]`)
	require.Contains(t, body, `"camera_ids":[]`)

	for _, c := range []struct {
		in  map[string]any
		say string
	}{
		{map[string]any{"text": "", "repeat": "daily"}, "must not be empty"},
		{map[string]any{"text": strings.Repeat("x", aiInstructionMaxChars+1), "repeat": "daily"}, "at most 600 characters"},
		{map[string]any{"text": "Greet.", "repeat": "weekly"}, "each_time, hourly, daily or once"},
		{map[string]any{"text": "Greet."}, "each_time, hourly, daily or once"},
		{map[string]any{"text": "Greet.", "repeat": "daily", "profile_ids": []string{"nobody"}}, "not in the assistant's memory"},
		{map[string]any{"text": "Greet.", "repeat": "daily", "camera_ids": []string{"nowhere"}}, "does not exist"},
		{map[string]any{"text": "Greet.", "repeat": "daily", "enabled": true}, "not valid"},
	} {
		code, body = env.call(t, http.MethodPost, "/v1/ai/memory/instructions", c.in, nil)
		require.Equal(t, http.StatusBadRequest, code, body)
		require.Contains(t, body, c.say)
	}

	// Done today: not due. Changing it does not make it due again;
	// "make it due again" does.
	require.NoError(t, env.api.markInstructionDone(ctx, in.ID, time.Now(), "ev-1", "Said hello.",
		defs.CaseActor{Kind: defs.CaseActorAI, ID: "instruction:model", OnBehalfOf: "auto"}))
	code, body = env.call(t, http.MethodPatch, "/v1/ai/memory/instructions/"+in.ID,
		map[string]any{"text": "Welcome Makayla home warmly.", "camera_ids": []string{}}, &in)
	require.Equal(t, http.StatusOK, code, body)
	require.Equal(t, "Welcome Makayla home warmly.", in.Text)
	require.Empty(t, in.CameraIDs)
	require.Equal(t, []string{makayla.ID}, in.ProfileIDs)
	require.False(t, in.Due)
	require.NotNil(t, in.LastDoneAt)
	require.Equal(t, "ev-1", in.LastEventID)
	require.Equal(t, "Said hello.", in.LastNote)
	code, body = env.call(t, http.MethodPatch, "/v1/ai/memory/instructions/"+in.ID, map[string]any{"repeat": "sometimes"}, nil)
	require.Equal(t, http.StatusBadRequest, code, body)
	code, body = env.call(t, http.MethodPatch, "/v1/ai/memory/instructions/"+in.ID, map[string]any{"clear_done": true}, &in)
	require.Equal(t, http.StatusOK, code, body)
	require.True(t, in.Due)
	require.Nil(t, in.LastDoneAt)
	require.Empty(t, in.LastEventID)
	code, _ = env.call(t, http.MethodPatch, "/v1/ai/memory/instructions/none", map[string]any{"text": "x"}, nil)
	require.Equal(t, http.StatusNotFound, code)

	done := memoryAudit(t)[auditActionMemoryInstructionDone]
	require.Len(t, done, 1)
	require.Equal(t, defs.AuditActorKindAI, done[0].ActorKind)
	require.Equal(t, "auto", done[0].Attributes["on_behalf_of"])
	require.Equal(t, "ev-1", done[0].Attributes["event_id"])

	// Thirty and no more.
	for i := 0; i < aiInstructionsMax-2; i++ {
		require.NoError(t, env.api.Store.AIInstructions.Insert(ctx, &store.AIInstruction{Text: fmt.Sprint("do ", i), Repeat: "once"}))
	}
	code, body = env.call(t, http.MethodPost, "/v1/ai/memory/instructions", map[string]any{"text": "One too many.", "repeat": "once"}, nil)
	require.Equal(t, http.StatusConflict, code, body)
	require.Contains(t, body, "already 30 standing instructions")

	code, body = env.call(t, http.MethodDelete, "/v1/ai/memory/instructions/"+bare.ID, nil, nil)
	require.Equal(t, http.StatusNoContent, code, body)
	code, _ = env.call(t, http.MethodDelete, "/v1/ai/memory/instructions/"+bare.ID, nil, nil)
	require.Equal(t, http.StatusNotFound, code)
}

func TestMemoryPictures(t *testing.T) {
	env := newMemoryEnv(t)
	ctx := context.Background()
	makayla := env.person(t, "Makayla")
	path := "/v1/ai/memory/profiles/" + makayla.ID + "/pictures"

	// A PNG, larger than is kept: stored as a JPEG, scaled, with the face on file.
	var buf bytes.Buffer
	require.NoError(t, png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 2560, 1280))))
	code, body := env.raw(t, path, "image/png", buf.Bytes())
	require.Equal(t, http.StatusCreated, code, body)
	require.NotContains(t, strings.ToLower(body), "embedding")
	var pic defs.AIProfilePicture
	require.NoError(t, json.Unmarshal([]byte(body), &pic))
	require.Equal(t, 1280, pic.Width)
	require.Equal(t, 640, pic.Height)
	require.Equal(t, "upload", pic.Source)
	require.Equal(t, defs.AIPictureFaceOK, pic.Face)
	file := filepath.Join(env.api.MemoryDir, makayla.ID, pic.ID+".jpg")
	info, err := os.Stat(file)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	dir, err := os.Stat(filepath.Dir(file))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o700), dir.Mode().Perm())
	require.Equal(t, 1280, decodeStored(t, file).Bounds().Dx())
	row, err := env.api.Store.AIProfiles.GetPicture(ctx, pic.ID)
	require.NoError(t, err)
	require.Equal(t, fakeFaceModel, row.FaceModel)
	require.Equal(t, unit(1), row.Embedding)

	// Reading it back: as stored, and at one of the three widths.
	res, raw := env.do(t, http.MethodGet, "/v1/ai/memory/pictures/"+pic.ID, nil)
	require.Equal(t, http.StatusOK, res.StatusCode)
	require.Equal(t, "image/jpeg", res.Header.Get("Content-Type"))
	require.Equal(t, "private, no-store", res.Header.Get("Cache-Control"))
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(raw))
	require.NoError(t, err)
	require.Equal(t, 1280, cfg.Width)
	for query, want := range map[string]int{"?w=128": 128, "?w=256": 256, "?w=512": 512, "?w=300": 1280} {
		_, raw = env.do(t, http.MethodGet, "/v1/ai/memory/pictures/"+pic.ID+query, nil)
		cfg, err = jpeg.DecodeConfig(bytes.NewReader(raw))
		require.NoError(t, err)
		require.Equal(t, want, cfg.Width, query)
	}
	res, _ = env.do(t, http.MethodGet, "/v1/ai/memory/pictures/none", nil)
	require.Equal(t, http.StatusNotFound, res.StatusCode)

	// A phone's picture lying on its side (EXIF orientation 6) is stored upright.
	sideways := withOrientation(picJPEG(t, 40, 20, func(x, _ int) color.RGBA {
		if x < 20 {
			return color.RGBA{220, 20, 20, 255}
		}
		return color.RGBA{20, 20, 220, 255}
	}), 6)
	require.Equal(t, 6, exifOrientation(sideways))
	up := env.picture(t, makayla.ID, sideways)
	require.Equal(t, 20, up.Width)
	require.Equal(t, 40, up.Height)
	img := decodeStored(t, filepath.Join(env.api.MemoryDir, makayla.ID, up.ID+".jpg"))
	r, _, b, _ := img.At(10, 5).RGBA()
	require.Greater(t, r, b, "what was the left of the picture is now its top")
	r, _, b, _ = img.At(10, 35).RGBA()
	require.Greater(t, b, r)

	// Not a picture, and too large a body.
	code, body = env.raw(t, path, "image/jpeg", []byte("GIF89a this is not a JPEG or a PNG"))
	require.Equal(t, http.StatusUnsupportedMediaType, code, body)
	require.Contains(t, body, "Use a JPEG or PNG picture.")
	code, body = env.raw(t, path, "image/jpeg", make([]byte, aiPictureMaxBytes+1))
	require.Equal(t, http.StatusRequestEntityTooLarge, code, body)
	code, body = env.raw(t, "/v1/ai/memory/profiles/nobody/pictures", "image/jpeg", picJPEG(t, 32, 32, grey))
	require.Equal(t, http.StatusNotFound, code, body)

	// No face: nothing is kept.
	env.faces.set(defs.AIFaceReady)
	code, body = env.raw(t, path, "image/jpeg", picJPEG(t, 64, 64, grey))
	require.Equal(t, http.StatusUnprocessableEntity, code, body)
	require.Contains(t, body, "No face could be found in this picture. Use one where the face is clear and at least 40 pixels wide.")
	have, err := env.api.Store.AIProfiles.Pictures(ctx, makayla.ID)
	require.NoError(t, err)
	require.Len(t, have, 2)
	files, err := os.ReadDir(filepath.Join(env.api.MemoryDir, makayla.ID))
	require.NoError(t, err)
	require.Len(t, files, 2)

	// A vehicle's picture has no face state, and nobody looks for one.
	truck := env.vehicle(t, "Truck", "", "")
	calls := env.faces.calls
	code, body = env.raw(t, "/v1/ai/memory/profiles/"+truck.ID+"/pictures", "image/jpeg", picJPEG(t, 64, 64, grey))
	require.Equal(t, http.StatusCreated, code, body)
	require.Contains(t, body, `"face":""`)
	require.Equal(t, calls, env.faces.calls)

	// Eight pictures and no more.
	env.faces.set(defs.AIFaceReady, FoundFace{Box: [4]float64{0, 0, 1, 1}, Embedding: unit(1)})
	for i := 2; i < aiProfilePicturesMax; i++ {
		env.picture(t, makayla.ID, picJPEG(t, 32, 32, grey))
	}
	code, body = env.raw(t, path, "image/jpeg", picJPEG(t, 32, 32, grey))
	require.Equal(t, http.StatusConflict, code, body)
	require.Contains(t, body, "already has 8 pictures")

	m := env.memory(t)
	require.Len(t, m.People[0].Pictures, 8)
	require.Equal(t, 8, m.People[0].Faces)

	// Removing one removes its file.
	code, body = env.call(t, http.MethodDelete, "/v1/ai/memory/pictures/"+pic.ID, nil, nil)
	require.Equal(t, http.StatusNoContent, code, body)
	require.NoFileExists(t, file)
	code, _ = env.call(t, http.MethodDelete, "/v1/ai/memory/pictures/"+pic.ID, nil, nil)
	require.Equal(t, http.StatusNotFound, code)

	audit := memoryAudit(t)
	require.Len(t, audit[auditActionMemoryPictureAdded], 9)
	require.Len(t, audit[auditActionMemoryPictureRemoved], 1)
	for _, list := range audit {
		for _, e := range list {
			for k, v := range e.Attributes {
				require.NotContains(t, strings.ToLower(k+v), "embedding")
			}
		}
	}
}

// While face recognition is not running a person's picture is kept as
// "pending", and the upkeep pass reads the face later. A picture in
// which no face is found then stays, marked so.
func TestMemoryPendingPicturesAreReadLater(t *testing.T) {
	env := newMemoryEnv(t)
	ctx := context.Background()
	makayla := env.person(t, "Makayla")

	env.faces.set(defs.AIFaceDetectionOff)
	first := env.picture(t, makayla.ID, picJPEG(t, 64, 64, grey))
	second := env.picture(t, makayla.ID, picJPEG(t, 48, 48, grey))
	require.Equal(t, defs.AIPictureFacePending, first.Face)
	require.Zero(t, env.faces.calls, "nothing is asked of face recognition while it is not ready")
	require.Equal(t, defs.AIFaceDetectionOff, env.memory(t).Face.State)
	n, err := env.api.enrolledFaces(ctx)
	require.NoError(t, err)
	require.Zero(t, n)

	// Still not ready: the pass does nothing.
	env.api.memoryEmbedPending(ctx)
	require.Zero(t, env.faces.calls)

	env.faces.set(defs.AIFaceReady, FoundFace{Box: [4]float64{0.1, 0.1, 0.2, 0.2}, Embedding: unit(0.5)},
		FoundFace{Box: [4]float64{0.4, 0.4, 0.5, 0.5}, Embedding: unit(1)})
	env.api.memoryEmbedPending(ctx)
	row, err := env.api.Store.AIProfiles.GetPicture(ctx, first.ID)
	require.NoError(t, err)
	require.Equal(t, defs.AIPictureFaceOK, row.FaceState)
	require.Equal(t, unit(1), row.Embedding, "the largest face is the one kept")
	n, err = env.api.enrolledFaces(ctx)
	require.NoError(t, err)
	require.Equal(t, 2, n)

	// Another face model: the pictures are read again, and one without a face stays.
	env.faces.mu.Lock()
	env.faces.status.Model, env.faces.faces = "another-face-model", nil
	env.faces.mu.Unlock()
	n, err = env.api.enrolledFaces(ctx)
	require.NoError(t, err)
	require.Zero(t, n, "faces read by another model are not compared")
	env.api.memoryEmbedPending(ctx)
	row, err = env.api.Store.AIProfiles.GetPicture(ctx, second.ID)
	require.NoError(t, err)
	require.Equal(t, defs.AIPictureFaceNone, row.FaceState)
	require.Nil(t, row.Embedding)
	require.FileExists(t, filepath.Join(env.api.MemoryDir, makayla.ID, second.ID+".jpg"))
	require.Equal(t, defs.AIPictureFaceNone, env.memory(t).People[0].Pictures[1].Face)

	// Without face recognition at all, it says so.
	env.api.Faces = nil
	require.Equal(t, defs.AIFaceNotInstalled, env.memory(t).Face.State)
	third := env.picture(t, makayla.ID, picJPEG(t, 48, 48, grey))
	require.Equal(t, defs.AIPictureFacePending, third.Face)
}

// "Use this face": an event's picture becomes a picture of a profile,
// cut to the face the person chose.
func TestMemoryUseThisFace(t *testing.T) {
	env := newMemoryEnv(t)
	ctx := context.Background()
	makayla := env.person(t, "Makayla")
	truck := env.vehicle(t, "Truck", "", "")
	path := "/v1/ai/memory/profiles/" + makayla.ID + "/pictures"

	dir := t.TempDir()
	event := func(id string, kinds map[string][2]int, rec *defs.EventRecognition) {
		t.Helper()
		require.NoError(t, env.api.Store.Events.Insert(ctx, &store.Event{
			ID: id, CameraID: env.door, TypeID: "person", Source: "detect", OccurredAt: time.Now().UTC(),
			Severity: "info", PayloadJSON: `{}`, ExpiresAt: time.Now().Add(time.Hour),
		}))
		for kind, size := range kinds {
			file := filepath.Join(dir, id+"-"+kind+".jpg")
			data := picJPEG(t, size[0], size[1], grey)
			require.NoError(t, os.WriteFile(file, data, 0o600))
			require.NoError(t, env.api.Store.EventSnapshots.Insert(ctx, &store.EventSnapshot{
				EventID: id, Kind: kind, Width: size[0], Height: size[1], Path: file, SizeBytes: int64(len(data)), FetchedAt: time.Now(),
			}))
		}
		if rec != nil {
			raw, err := json.Marshal(rec)
			require.NoError(t, err)
			_, err = env.api.Store.Events.SetRecognised(ctx, id, string(raw), "", "", "[]")
			require.NoError(t, err)
		}
	}
	event("ev-face", map[string][2]int{"face": {200, 100}, "best": {300, 200}, "vehicle": {120, 90}}, &defs.EventRecognition{
		Faces: []defs.EventFace{
			{Box: [4]float64{0.5, 0.5, 0.1, 0.2}, Match: defs.FaceMatchUnknown},
			{Box: [4]float64{0.9, 0.0, 0.1, 0.2}, Match: defs.FaceMatchUnknown},
		},
	})
	event("ev-best", map[string][2]int{"best": {300, 200}, "full": {640, 360}}, nil)
	event("ev-none", nil, nil)

	post := func(profilePath string, in map[string]any) (int, string, defs.AIProfilePicture) {
		raw, err := json.Marshal(in)
		require.NoError(t, err)
		code, body := env.raw(t, profilePath, "application/json", raw)
		var pic defs.AIProfilePicture
		if code == http.StatusCreated {
			require.NoError(t, json.Unmarshal([]byte(body), &pic))
		}
		return code, body, pic
	}

	// The chosen face, with 60% of its size around it: 20x20 pixels grow to 44x44.
	code, body, pic := post(path, map[string]any{"event_id": "ev-face", "face": 0})
	require.Equal(t, http.StatusCreated, code, body)
	require.Equal(t, [2]int{44, 44}, [2]int{pic.Width, pic.Height})
	require.Equal(t, "event", pic.Source)
	require.Equal(t, "ev-face", pic.EventID)
	require.Equal(t, defs.AIPictureFaceOK, pic.Face)
	// A face at the edge is cut at the edge.
	code, body, pic = post(path, map[string]any{"event_id": "ev-face", "face": 1})
	require.Equal(t, http.StatusCreated, code, body)
	require.Equal(t, [2]int{32, 32}, [2]int{pic.Width, pic.Height})
	// Without a face number: the whole face picture.
	code, body, pic = post(path, map[string]any{"event_id": "ev-face"})
	require.Equal(t, http.StatusCreated, code, body)
	require.Equal(t, [2]int{200, 100}, [2]int{pic.Width, pic.Height})
	// No face picture: the best one; a vehicle takes the vehicle picture.
	code, body, pic = post(path, map[string]any{"event_id": "ev-best"})
	require.Equal(t, http.StatusCreated, code, body)
	require.Equal(t, 300, pic.Width)
	code, body, pic = post("/v1/ai/memory/profiles/"+truck.ID+"/pictures", map[string]any{"event_id": "ev-face"})
	require.Equal(t, http.StatusCreated, code, body)
	require.Equal(t, 120, pic.Width)
	require.Empty(t, pic.Face)

	for _, c := range []struct {
		path string
		in   map[string]any
		code int
		say  string
	}{
		{path, map[string]any{"event_id": "ev-none"}, 404, "This event has no picture."},
		{path, map[string]any{"event_id": "ev-best", "face": 0}, 400, "no face with that number"},
		{path, map[string]any{"event_id": "ev-face", "face": 2}, 400, "no face with that number"},
		{path, map[string]any{"event_id": "no-such-event"}, 404, "no event with that id"},
		{path, map[string]any{}, 400, "which event"},
		{path, map[string]any{"event_id": "ev-face", "crop": true}, 400, "not valid"},
		{"/v1/ai/memory/profiles/" + truck.ID + "/pictures", map[string]any{"event_id": "ev-face", "face": 0}, 400, "Only a person's picture"},
		{"/v1/ai/memory/profiles/nobody/pictures", map[string]any{"event_id": "ev-face"}, 404, "no person or vehicle"},
	} {
		code, body, _ = post(c.path, c.in)
		require.Equal(t, c.code, code, body)
		require.Contains(t, body, c.say)
	}
}

// Every route is for an administrator or the owner: a viewer may read
// the recorder's settings but not who the household is.
func TestMemoryRoutesNeedAnAdmin(t *testing.T) {
	env := newMemoryEnv(t)
	makayla := env.person(t, "Makayla")
	pic := env.picture(t, makayla.ID, picJPEG(t, 32, 32, grey))
	routes := [][2]string{
		{http.MethodGet, "/v1/ai/memory"},
		{http.MethodPost, "/v1/ai/memory/notes"},
		{http.MethodPatch, "/v1/ai/memory/notes/x"},
		{http.MethodDelete, "/v1/ai/memory/notes/x"},
		{http.MethodPost, "/v1/ai/memory/profiles"},
		{http.MethodPatch, "/v1/ai/memory/profiles/" + makayla.ID},
		{http.MethodDelete, "/v1/ai/memory/profiles/" + makayla.ID},
		{http.MethodPost, "/v1/ai/memory/profiles/" + makayla.ID + "/pictures"},
		{http.MethodGet, "/v1/ai/memory/pictures/" + pic.ID},
		{http.MethodDelete, "/v1/ai/memory/pictures/" + pic.ID},
		{http.MethodPost, "/v1/ai/memory/profiles/" + makayla.ID + "/confirm"},
		{http.MethodPost, "/v1/ai/memory/profiles/" + makayla.ID + "/merge"},
		{http.MethodPost, "/v1/ai/memory/pictures/" + pic.ID + "/move"},
		{http.MethodPost, "/v1/ai/memory/instructions"},
		{http.MethodPatch, "/v1/ai/memory/instructions/x"},
		{http.MethodDelete, "/v1/ai/memory/instructions/x"},
	}
	for _, role := range []rbac.Role{rbac.RoleViewer, rbac.RoleOperator, rbac.RoleAudit} {
		env.role = role
		for _, r := range routes {
			res, body := env.do(t, r[0], r[1], map[string]any{"text": "x"})
			require.Equal(t, http.StatusForbidden, res.StatusCode, "%s %s as %s: %s", r[0], r[1], role, body)
		}
	}
	env.role = rbac.RoleOwner
	require.Len(t, env.memory(t).People, 1, "nothing was changed, and the owner may read it")

	// Without a sign-in no route answers.
	r := gin.New()
	env.api.registerV1AI(r.Group("/v1"))
	open := httptest.NewServer(r)
	defer open.Close()
	for _, route := range routes {
		req, err := http.NewRequest(route[0], open.URL+route[1], strings.NewReader(`{"text":"x"}`))
		require.NoError(t, err)
		res, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		res.Body.Close()
		require.Equal(t, http.StatusUnauthorized, res.StatusCode, "%s %s", route[0], route[1])
	}
}

// At start the upkeep removes picture files a crash left without a
// row, once they are an hour old, and nothing else.
func TestMemorySweepRemovesStrayPictureFiles(t *testing.T) {
	env := newMemoryEnv(t)
	ctx := context.Background()
	makayla := env.person(t, "Makayla")
	pic := env.picture(t, makayla.ID, picJPEG(t, 32, 32, grey))
	dir := filepath.Join(env.api.MemoryDir, makayla.ID)
	kept := filepath.Join(dir, pic.ID+".jpg")
	stray, fresh, other := filepath.Join(dir, "stray.jpg"), filepath.Join(dir, "fresh.jpg"), filepath.Join(dir, "notes.txt")
	for _, f := range []string{stray, fresh, other} {
		require.NoError(t, os.WriteFile(f, []byte("x"), 0o600))
	}
	old := time.Now().Add(-2 * time.Hour)
	for _, f := range []string{kept, stray, other} {
		require.NoError(t, os.Chtimes(f, old, old))
	}
	outside := filepath.Join(filepath.Dir(env.api.MemoryDir), "outside.jpg")
	require.NoError(t, os.WriteFile(outside, []byte("x"), 0o600))
	require.NoError(t, os.Chtimes(outside, old, old))

	env.api.memorySweepFiles(ctx, time.Now())
	require.NoFileExists(t, stray)
	require.FileExists(t, kept, "a picture a row names stays")
	require.FileExists(t, fresh, "a file that may still be getting its row stays")
	require.FileExists(t, other, "only picture files are removed")
	require.FileExists(t, outside, "nothing outside the memory folder is touched")

	// The loop ends with its context.
	rctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { env.api.RunMemoryUpkeep(rctx); close(done) }()
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the upkeep did not stop")
	}
}

func TestPlateKey(t *testing.T) {
	for _, c := range []struct {
		in, key string
		ok      bool
	}{
		{"abc 1234", "ABC1234", true},
		{" AB-12 cd ", "AB12CD", true},
		{"7xyz·123", "7XYZ123", true},
		{"A", "A", false},
		{"", "", false},
		{"--", "", false},
		{"ABCDEFGHIJ", "ABCDEFGHIJ", true},
		{"ABCDEFGHIJK", "ABCDEFGHIJK", false},
		{"ÄB 12", "B12", true},
	} {
		key, ok := plateKey(c.in)
		require.Equal(t, c.key, key, c.in)
		require.Equal(t, c.ok, ok, c.in)
	}
}

func TestInstructionDue(t *testing.T) {
	// A zone that is not UTC: Chicago is six hours behind in December.
	loc, err := time.LoadLocation("America/Chicago")
	require.NoError(t, err)
	at := func(s string) time.Time {
		v, perr := time.ParseInLocation("2006-01-02 15:04", s, loc)
		require.NoError(t, perr)
		return v
	}
	done := func(s string) *time.Time { v := at(s); return &v }
	now := at("2026-12-03 08:00")
	for _, c := range []struct {
		name   string
		repeat string
		last   *time.Time
		now    time.Time
		due    bool
	}{
		{"each time, never done", defs.AIRepeatEachTime, nil, now, true},
		{"each time, done a second ago", defs.AIRepeatEachTime, done("2026-12-03 07:59"), now, true},
		{"hourly, never done", defs.AIRepeatHourly, nil, now, true},
		{"hourly, done 59 minutes ago", defs.AIRepeatHourly, done("2026-12-03 07:01"), now, false},
		{"hourly, done exactly an hour ago", defs.AIRepeatHourly, done("2026-12-03 07:00"), now, false},
		{"hourly, done 61 minutes ago", defs.AIRepeatHourly, done("2026-12-03 06:59"), now, true},
		{"daily, never done", defs.AIRepeatDaily, nil, now, true},
		{"daily, done earlier today", defs.AIRepeatDaily, done("2026-12-03 00:01"), now, false},
		{"daily, done late yesterday", defs.AIRepeatDaily, done("2026-12-02 23:59"), at("2026-12-03 00:01"), true},
		// 23:30 and 00:30 local are the same day in UTC (05:30 and 06:30):
		// the recorder's zone decides, not UTC.
		{"daily, across local midnight", defs.AIRepeatDaily, done("2026-12-02 23:30"), at("2026-12-03 00:30"), true},
		// 17:30 and 18:30 local are two days in UTC (23:30 and 00:30).
		{"daily, across UTC midnight only", defs.AIRepeatDaily, done("2026-12-02 17:30"), at("2026-12-02 18:30"), false},
		{"once, never done", defs.AIRepeatOnce, nil, now, true},
		{"once, done long ago", defs.AIRepeatOnce, done("2025-01-01 00:00"), now, false},
		{"an unknown repeat", "weekly", nil, now, false},
	} {
		in := &store.AIInstruction{Repeat: c.repeat, LastDoneAt: c.last}
		require.Equal(t, c.due, instructionDue(in, c.now, loc), c.name)
	}
	require.False(t, instructionDue(nil, now, loc))
	// The time is compared as a moment: one stored in UTC gives the same answer.
	last := at("2026-12-02 23:30").UTC()
	require.True(t, instructionDue(&store.AIInstruction{Repeat: defs.AIRepeatDaily, LastDoneAt: &last}, at("2026-12-03 00:30").UTC(), loc))
}

func TestFaceSimilarity(t *testing.T) {
	require.InDelta(t, 1, faceSimilarity(unit(1), unit(1)), 1e-6)
	require.InDelta(t, 0.5, faceSimilarity(unit(1), unit(0.5)), 1e-6)
	require.Zero(t, faceSimilarity(unit(1), []float32{1, 0}), "a length mismatch is no match")
	require.Zero(t, faceSimilarity(nil, nil))
}

func TestMatchFaces(t *testing.T) {
	env := newMemoryEnv(t)
	ctx := context.Background()
	a := env.api
	enrol := func(name, model string, embeddings ...[]float32) string {
		p := &store.AIProfile{Kind: "person", Name: name}
		require.NoError(t, a.Store.AIProfiles.Insert(ctx, p))
		for _, e := range embeddings {
			require.NoError(t, a.Store.AIProfiles.AddPicture(ctx, &store.AIProfilePicture{
				ProfileID: p.ID, Path: p.ID + "/" + fmt.Sprint(len(e), time.Now().UnixNano()) + ".jpg", Width: 1, Height: 1,
				Source: "upload", FaceState: defs.AIPictureFaceOK, FaceModel: model, Embedding: e,
			}))
		}
		return p.ID
	}
	// Makayla is the first axis, Ethan the second; a third person was
	// enrolled under another face model, on the first axis too.
	makayla := enrol("Makayla", fakeFaceModel, []float32{0, 0, 0, 1}, unit(1))
	ethan := enrol("Ethan", fakeFaceModel, []float32{0, 1, 0, 0})
	enrol("Old model", "an-older-face-model", unit(1))
	n, err := a.enrolledFaces(ctx)
	require.NoError(t, err)
	require.Equal(t, 3, n, "the face of another model is not counted")

	face := func(e []float32) FoundFace { return FoundFace{Box: [4]float64{0.1, 0.2, 0.3, 0.4}, Embedding: e} }
	one := func(e []float32) defs.EventFace {
		got, merr := a.matchFaces(ctx, []FoundFace{face(e)})
		require.NoError(t, merr)
		require.Len(t, got, 1)
		require.Equal(t, [4]float64{0.1, 0.2, 0.3, 0.4}, got[0].Box)
		return got[0]
	}

	// Sure: the best over her pictures, well ahead of Ethan.
	got := one(unit(0.8))
	require.Equal(t, defs.EventFace{
		Box: got.Box, Match: defs.FaceMatchSure, ProfileID: makayla, Name: "Makayla", Similarity: 0.8,
	}, got)
	// Possible: above OpenCV's line, below the sure one.
	got = one(unit(0.4))
	require.Equal(t, defs.FaceMatchPossible, got.Match)
	require.Equal(t, makayla, got.ProfileID)
	require.Equal(t, 0.4, got.Similarity)
	// Unknown: no profile, no name, no similarity.
	got = one(unit(0))
	require.Equal(t, defs.EventFace{Box: got.Box, Match: defs.FaceMatchUnknown}, got)
	got = one(unit(0.3))
	require.Equal(t, defs.FaceMatchUnknown, got.Match)
	// The lead rule: 0.72 for Makayla and 0.69 for Ethan is not sure.
	got = one([]float32{0.72, 0.69, 0.07, 0})
	require.Equal(t, defs.FaceMatchPossible, got.Match)
	require.Equal(t, makayla, got.ProfileID)
	// The thresholds themselves.
	require.Equal(t, defs.FaceMatchSure, one(unit(faceMatchSure+0.001)).Match)
	require.Equal(t, defs.FaceMatchPossible, one(unit(faceMatchSure-0.001)).Match)
	require.Equal(t, defs.FaceMatchPossible, one(unit(faceMatchPossible+0.001)).Match)
	require.Equal(t, defs.FaceMatchUnknown, one(unit(faceMatchPossible-0.001)).Match)
	// An embedding of another length matches nobody.
	require.Equal(t, defs.FaceMatchUnknown, one([]float32{1, 0}).Match)

	// Two faces claiming Makayla: the lower one is only possible. Ethan is his own.
	list, err := a.matchFaces(ctx, []FoundFace{face(unit(0.7)), face(unit(0.9)), face([]float32{0, 1, 0, 0})})
	require.NoError(t, err)
	require.Equal(t, defs.FaceMatchPossible, list[0].Match)
	require.Equal(t, makayla, list[0].ProfileID)
	require.Equal(t, defs.FaceMatchSure, list[1].Match)
	require.Equal(t, defs.FaceMatchSure, list[2].Match)
	require.Equal(t, ethan, list[2].ProfileID)

	// Nothing is stored by matching, and nothing found gives nothing.
	list, err = a.matchFaces(ctx, nil)
	require.NoError(t, err)
	require.Empty(t, list)
	pictures, err := a.Store.AIProfiles.AllPictures(ctx)
	require.NoError(t, err)
	require.Len(t, pictures, 4)

	// Without face recognition every face is unknown.
	a.Faces = nil
	require.Equal(t, defs.FaceMatchUnknown, one(unit(1)).Match)
	n, err = a.enrolledFaces(ctx)
	require.NoError(t, err)
	require.Zero(t, n)
}

// A camera that was removed stays in an instruction and never matches.
// The instruction can still be edited; only a camera that is newly
// named has to exist.
func TestMemoryInstructionWithARemovedCameraCanBeEdited(t *testing.T) {
	env := newMemoryEnv(t)
	ctx := context.Background()
	gone := "cam-that-was-removed"
	row := &store.AIInstruction{Text: "Say hello.", Repeat: defs.AIRepeatDaily, CameraIDs: []string{env.door, gone}}
	require.NoError(t, env.api.Store.AIInstructions.Insert(ctx, row))
	path := "/v1/ai/memory/instructions/" + row.ID

	var in defs.AIInstruction
	code, body := env.call(t, http.MethodPatch, path, map[string]any{"text": "Say hello warmly."}, &in)
	require.Equal(t, http.StatusOK, code, body)
	require.Equal(t, "Say hello warmly.", in.Text)
	require.Equal(t, []string{env.door, gone}, in.CameraIDs)
	code, body = env.call(t, http.MethodPatch, path, map[string]any{"repeat": "once"}, &in)
	require.Equal(t, http.StatusOK, code, body)
	// The list as the client sends it, the removed camera still ticked.
	code, body = env.call(t, http.MethodPatch, path, map[string]any{"camera_ids": []string{gone}}, &in)
	require.Equal(t, http.StatusOK, code, body)
	require.Equal(t, []string{gone}, in.CameraIDs)

	// A camera that is newly named must exist, and one taken off does
	// not come back.
	code, body = env.call(t, http.MethodPatch, path, map[string]any{"camera_ids": []string{gone, "nowhere"}}, nil)
	require.Equal(t, http.StatusBadRequest, code, body)
	require.Contains(t, body, "does not exist")
	code, body = env.call(t, http.MethodPatch, path, map[string]any{"camera_ids": []string{}}, &in)
	require.Equal(t, http.StatusOK, code, body)
	code, body = env.call(t, http.MethodPatch, path, map[string]any{"camera_ids": []string{gone}}, nil)
	require.Equal(t, http.StatusBadRequest, code, body)
}

// A waiting picture that face recognition cannot read does not hold up
// the ones behind it, and is not tried for ever.
func TestMemoryAPictureThatCannotBeReadDoesNotBlockTheOthers(t *testing.T) {
	env := newMemoryEnv(t)
	ctx := context.Background()
	makayla := env.person(t, "Makayla")
	env.faces.set(defs.AIFaceDetectionOff)
	bad := env.picture(t, makayla.ID, picJPEG(t, 64, 64, grey))
	good := env.picture(t, makayla.ID, picJPEG(t, 48, 48, grey))
	state := func(id string) string {
		t.Helper()
		row, err := env.api.Store.AIProfiles.GetPicture(ctx, id)
		require.NoError(t, err)
		return row.FaceState
	}

	// Face recognition that stopped: the pass ends, and nothing counts
	// against a picture.
	env.faces.set(defs.AIFaceReady, FoundFace{Box: [4]float64{0.1, 0.1, 0.2, 0.2}, Embedding: unit(1)})
	env.faces.mu.Lock()
	env.faces.err = detect.ErrFacesUnavailable
	env.faces.mu.Unlock()
	for i := 0; i < memoryFaceTries+1; i++ {
		env.api.memoryEmbedPending(ctx)
	}
	require.Equal(t, defs.AIPictureFacePending, state(bad.ID))
	require.Equal(t, defs.AIPictureFacePending, state(good.ID))
	env.faces.mu.Lock()
	env.faces.err = nil
	env.faces.mu.Unlock()

	// The file of the oldest was cut short: the fake, like the worker,
	// answers it with an error every time.
	require.NoError(t, os.WriteFile(filepath.Join(env.api.MemoryDir, makayla.ID, bad.ID+".jpg"), []byte("cut"), 0o600))
	env.api.memoryEmbedPending(ctx)
	require.Equal(t, defs.AIPictureFaceOK, state(good.ID), "the picture behind the bad one is read")
	require.Equal(t, defs.AIPictureFacePending, state(bad.ID), "the bad one is tried again")
	for i := 1; i < memoryFaceTries; i++ {
		require.Equal(t, defs.AIPictureFacePending, state(bad.ID))
		env.api.memoryEmbedPending(ctx)
	}
	require.Equal(t, defs.AIPictureFaceNone, state(bad.ID), "after three tries it counts as having no face")
	calls := env.faces.calls
	env.api.memoryEmbedPending(ctx)
	require.Equal(t, calls, env.faces.calls, "and it is left alone")
}
