package api //nolint:revive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/jpeg"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/ai"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/events"
	"github.com/bluenviron/mediamtx/internal/store"
)

// watchModel stands in for the assistant's model. A conversation that
// asks for structured output is a look at a vehicle or, with the
// person prompt, at a person; one with tools is the turn of a standing
// instruction.
type watchModel struct {
	mu sync.Mutex
	// vehicle answers a vehicle look; n counts them from 0.
	vehicle func(n int, text string) (ai.Turn, error)
	// person answers a look at a person; n counts them from 0. Nil says
	// that nobody is in the picture, so nothing is written.
	person       func(n int, text string) (ai.Turn, error)
	personLooks  []string
	personImages []int
	// turn answers an instruction's turn: n is which turn, from 0, and
	// step counts its replies.
	turn func(n, step int, results []ai.ToolResult) ai.Turn

	looks      []string
	lookImages []int
	lookConfig []ai.ConversationConfig
	briefs     []string
	turnImages []int
	turnConfig []ai.ConversationConfig
}

func (m *watchModel) ListModels(context.Context) ([]ai.ModelInfo, error) {
	return []ai.ModelInfo{{ID: "claude-opus-5-5"}}, nil
}

func (m *watchModel) NewConversation(cfg ai.ConversationConfig) ai.Conversation {
	return &watchConv{m: m, cfg: cfg}
}

func (m *watchModel) counts() (looks, turns int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.looks), len(m.briefs)
}

func (m *watchModel) brief(n int) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.briefs[n]
}

type watchConv struct {
	m    *watchModel
	cfg  ai.ConversationConfig
	n    int
	step int
}

func (c *watchConv) first(text string, images [][]byte, onText func(string)) (*ai.Turn, error) {
	m := c.m
	if c.cfg.Output != nil && c.cfg.System == aiPersonPrompt {
		m.mu.Lock()
		n := len(m.personLooks)
		m.personLooks = append(m.personLooks, text)
		m.personImages = append(m.personImages, len(images))
		script := m.person
		m.mu.Unlock()
		if script == nil {
			script = func(int, string) (ai.Turn, error) {
				return personAnswer(personReply{Confidence: "no", NothingSeen: true})
			}
		}
		t, err := script(n, text)
		if err != nil {
			return nil, err
		}
		return finishTurn(&t, c.cfg.Model), nil
	}
	if c.cfg.Output != nil {
		m.mu.Lock()
		n := len(m.looks)
		m.looks = append(m.looks, text)
		m.lookImages = append(m.lookImages, len(images))
		m.lookConfig = append(m.lookConfig, c.cfg)
		script := m.vehicle
		m.mu.Unlock()
		t, err := script(n, text)
		if err != nil {
			return nil, err
		}
		return finishTurn(&t, c.cfg.Model), nil
	}
	m.mu.Lock()
	c.n = len(m.briefs)
	m.briefs = append(m.briefs, text)
	m.turnImages = append(m.turnImages, len(images))
	m.turnConfig = append(m.turnConfig, c.cfg)
	m.mu.Unlock()
	return c.reply(nil, onText)
}

func (c *watchConv) reply(results []ai.ToolResult, onText func(string)) (*ai.Turn, error) {
	c.m.mu.Lock()
	script := c.m.turn
	c.m.mu.Unlock()
	t := script(c.n, c.step, results)
	c.step++
	if t.Text != "" && onText != nil {
		onText(t.Text)
	}
	return finishTurn(&t, c.cfg.Model), nil
}

func (c *watchConv) SendUser(_ context.Context, text string, onText func(string)) (*ai.Turn, error) {
	return c.first(text, nil, onText)
}

func (c *watchConv) SendUserImages(_ context.Context, text string, images [][]byte, onText func(string)) (*ai.Turn, error) {
	return c.first(text, images, onText)
}

func (c *watchConv) SendToolResults(_ context.Context, _ []ai.ToolCall, results []ai.ToolResult, onText func(string)) (*ai.Turn, error) {
	return c.reply(results, onText)
}

func (c *watchConv) Continue(_ context.Context, onText func(string)) (*ai.Turn, error) {
	return c.reply(nil, onText)
}

// vehicleAnswer is a well-formed answer to a vehicle look.
func vehicleAnswer(r vehicleReply) (ai.Turn, error) {
	b, _ := json.Marshal(r)
	return ai.Turn{Text: string(b), Stop: ai.StopEnd}, nil
}

// personAnswer is a well-formed answer to a look at a person.
func personAnswer(r personReply) (ai.Turn, error) {
	b, _ := json.Marshal(r)
	return ai.Turn{Text: string(b), Stop: ai.StopEnd}, nil
}

func (m *watchModel) peopleLooked() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.personLooks)
}

// seqFaces stands in for local face recognition. Each look gets the
// next entry of results; the last one is given again after that.
type seqFaces struct {
	mu      sync.Mutex
	status  defs.AIFaceStatus
	results [][]FoundFace
	err     error
	calls   int
	regions [][][4]float64
	widths  []int
}

func (f *seqFaces) Faces(_ context.Context, jpg []byte, regions [][4]float64) ([]FoundFace, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(jpg))
	if err != nil {
		return nil, errors.New("the picture given to face recognition is not a JPEG")
	}
	f.widths = append(f.widths, cfg.Width)
	f.regions = append(f.regions, regions)
	n := f.calls
	f.calls++
	if f.err != nil || len(f.results) == 0 {
		return nil, f.err
	}
	return f.results[min(n, len(f.results)-1)], nil
}

func (f *seqFaces) FaceStatus() defs.AIFaceStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.status
}

// finds sets what the next looks find, and counts looks from zero again.
func (f *seqFaces) finds(results ...[]FoundFace) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.results, f.calls, f.regions, f.widths = results, 0, nil, nil
}

func (f *seqFaces) looked() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// faceLike is one found face whose similarity to the face enrolled
// with unit(1) is the one given.
func faceLike(similarity float64) []FoundFace {
	return []FoundFace{{Box: [4]float64{0.4, 0.2, 0.1, 0.2}, Score: 0.95, Embedding: unit(similarity)}}
}

// strangerFace is a face unlike every enrolled one.
func strangerFace() []FoundFace {
	return []FoundFace{{Box: [4]float64{0.6, 0.3, 0.1, 0.15}, Score: 0.9, Embedding: []float32{0, 1, 0, 0}}}
}

// watchEnv is the speak bench (a "Gate" camera with a loudspeaker and
// a "Shed" camera without, the events service, a folder for event
// pictures) with the watch parts wired to fakes: the assistant's
// model, the camera's picture, face recognition and local detection.
// Its clock starts at noon of today in the recorder's zone and only
// moves when a test moves it; nothing waits between looks.
type watchEnv struct {
	*speakEnv
	model *watchModel
	faces *seqFaces
	now   *autoClock
	// door has the loudspeaker; drive does not.
	door, drive string

	mu       sync.Mutex
	shot     []byte
	captures map[string]int
	detected json.RawMessage
}

func newWatchEnv(t *testing.T) *watchEnv {
	t.Helper()
	env := &watchEnv{speakEnv: newSpeakEnv(t), faces: &seqFaces{}, captures: map[string]int{}}
	a := env.api
	env.door, env.drive = env.ptzCam, env.fixedCam
	today := time.Now()
	env.now = &autoClock{t: time.Date(today.Year(), today.Month(), today.Day(), 12, 0, 0, 0, time.Local)}

	env.model = &watchModel{
		vehicle: func(int, string) (ai.Turn, error) {
			return vehicleAnswer(vehicleReply{Confidence: "no", Description: "grey car"})
		},
		turn: func(int, int, []ai.ToolResult) ai.Turn { return ai.Turn{Text: "Nothing to do."} },
	}
	useProvider(t, env.model)

	env.faces.status = defs.AIFaceStatus{State: defs.AIFaceReady, Model: fakeFaceModel}
	a.Faces = env.faces
	a.MemoryDir = filepath.Join(t.TempDir(), "memory")
	env.shot = buildTestJPEG(t, 640, 360)
	a.SetSnapshotCapture(func(_ context.Context, cameraID string) ([]byte, error) {
		env.mu.Lock()
		defer env.mu.Unlock()
		env.captures[cameraID]++
		return env.shot, nil
	})
	a.Detections = func(string, time.Time) json.RawMessage {
		env.mu.Lock()
		defer env.mu.Unlock()
		return env.detected
	}

	w := a.watch()
	w.mu.Lock()
	w.now, w.faceEvery = env.now.Now, 0
	w.mu.Unlock()
	t.Cleanup(func() {
		watchStatesMu.Lock()
		delete(watchStates, a)
		watchStatesMu.Unlock()
	})
	return env
}

func (e *watchEnv) captured(camera string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.captures[camera]
}

// person puts a person on file with one enrolled face.
func (e *watchEnv) person(t *testing.T, name string, embedding []float32) *store.AIProfile {
	t.Helper()
	ctx := context.Background()
	p := &store.AIProfile{Kind: defs.AIMemoryPerson, Name: name, Description: "Ethan's wife"}
	require.NoError(t, e.api.Store.AIProfiles.Insert(ctx, p))
	require.NoError(t, e.api.Store.AIProfiles.AddPicture(ctx, &store.AIProfilePicture{
		ProfileID: p.ID, Path: p.ID + "/face.jpg", Width: 64, Height: 64, SizeBytes: 1, Source: "upload",
		FaceState: defs.AIPictureFaceOK, FaceModel: fakeFaceModel, Embedding: embedding,
	}))
	return p
}

// vehicle puts a vehicle on file, with a picture when asked.
func (e *watchEnv) vehicle(t *testing.T, name, ownerID, plate string, picture bool) *store.AIProfile {
	t.Helper()
	ctx := context.Background()
	key, _ := plateKey(plate)
	p := &store.AIProfile{
		Kind: defs.AIMemoryVehicle, Name: name, Description: "white pickup", OwnerID: ownerID, Plate: plate, PlateKey: key,
	}
	require.NoError(t, e.api.Store.AIProfiles.Insert(ctx, p))
	if picture {
		rel := filepath.Join(p.ID, "ref.jpg")
		full := filepath.Join(e.api.MemoryDir, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o750))
		require.NoError(t, os.WriteFile(full, buildTestJPEG(t, 800, 450), 0o640))
		require.NoError(t, e.api.Store.AIProfiles.AddPicture(ctx, &store.AIProfilePicture{
			ProfileID: p.ID, Path: filepath.ToSlash(rel), Width: 800, Height: 450, SizeBytes: 1, Source: "upload",
		}))
	}
	return p
}

func (e *watchEnv) instruction(t *testing.T, text, repeat string, profiles, cameras []string) *store.AIInstruction {
	t.Helper()
	in := &store.AIInstruction{Text: text, Repeat: repeat, ProfileIDs: profiles, CameraIDs: cameras}
	require.NoError(t, e.api.Store.AIInstructions.Insert(context.Background(), in))
	return in
}

func (e *watchEnv) instructionNow(t *testing.T, id string) *store.AIInstruction {
	t.Helper()
	in, err := e.api.Store.AIInstructions.Get(context.Background(), id)
	require.NoError(t, err)
	return in
}

// event stores a camera's report at the bench's clock and returns the
// event it became, as the bus would carry it.
func (e *watchEnv) event(t *testing.T, camera, typ string) events.Event {
	t.Helper()
	at := e.now.Now().UTC()
	ev := &events.Event{
		CameraID: camera, TypeID: typ, Source: "onvif", OccurredAt: at, ReceivedAt: at, Severity: "info",
		PayloadJSON: json.RawMessage(`{}`),
	}
	require.NoError(t, e.api.EventsService.Insert(context.Background(), ev))
	return *ev
}

func (e *watchEnv) stored(t *testing.T, id string) *events.Event {
	t.Helper()
	ev, err := e.api.EventsService.Get(context.Background(), id)
	require.NoError(t, err)
	return ev
}

func (e *watchEnv) picture(t *testing.T, eventID, kind string) *store.EventSnapshot {
	t.Helper()
	row, err := e.api.Store.EventSnapshots.Get(context.Background(), eventID, kind)
	if errors.Is(err, store.ErrEventSnapshotNotFound) {
		return nil
	}
	require.NoError(t, err)
	return row
}

func stepsBy(ev *events.Event, by, said string) []defs.EventStep {
	var out []defs.EventStep
	for _, s := range ev.Steps {
		if s.By == by && s.Said == said {
			out = append(out, s)
		}
	}
	return out
}

// ---- standing instructions: when one applies -----------------------------------

func TestInstructionApplies(t *testing.T) {
	const (
		makayla = "p-makayla"
		sam     = "p-sam"
		truck   = "v-truck"
		van     = "v-van"
		gone    = "p-gone"
		door    = "cam-door"
		drive   = "cam-drive"
	)
	kinds := map[string]string{
		makayla: defs.AIMemoryPerson, sam: defs.AIMemoryPerson, truck: defs.AIMemoryVehicle, van: defs.AIMemoryVehicle,
	}
	names := map[string]string{makayla: "Makayla", sam: "Sam", truck: "Makayla's truck", van: "The van"}
	face := func(id, match string) defs.EventFace {
		return defs.EventFace{ProfileID: id, Name: names[id], Match: match, Similarity: 0.5}
	}
	seen := func(id, match string) *defs.EventVehicle {
		return &defs.EventVehicle{ProfileID: id, Name: names[id], Match: match}
	}
	for _, c := range []struct {
		name     string
		profiles []string
		cameras  []string
		facts    instructionFacts
		want     bool
		why      string
	}{
		{name: "no profiles, every camera", facts: instructionFacts{CameraID: door}, want: true, why: "every event"},
		{name: "no profiles, at its camera", cameras: []string{door}, facts: instructionFacts{CameraID: door}, want: true},
		{name: "no profiles, at another camera", cameras: []string{door}, facts: instructionFacts{CameraID: drive}},
		{name: "a camera that was removed", cameras: []string{"cam-removed"}, facts: instructionFacts{CameraID: door}},
		{
			name: "a sure face", profiles: []string{makayla},
			facts: instructionFacts{CameraID: door, Faces: []defs.EventFace{face(makayla, defs.FaceMatchSure)}},
			want:  true, why: "recognised Makayla by face",
		},
		{
			name: "a sure face at another camera", profiles: []string{makayla}, cameras: []string{door},
			facts: instructionFacts{CameraID: drive, Faces: []defs.EventFace{face(makayla, defs.FaceMatchSure)}},
		},
		{
			name: "a sure face of someone else", profiles: []string{makayla},
			facts: instructionFacts{CameraID: door, Faces: []defs.EventFace{face(sam, defs.FaceMatchSure)}},
		},
		{
			name: "one of two people", profiles: []string{makayla, sam},
			facts: instructionFacts{CameraID: door, Faces: []defs.EventFace{face(sam, defs.FaceMatchSure)}},
			want:  true, why: "recognised Sam by face",
		},
		{
			name: "a possible face alone", profiles: []string{makayla},
			facts: instructionFacts{CameraID: door, Faces: []defs.EventFace{face(makayla, defs.FaceMatchPossible)}},
		},
		{
			name: "a possible face and her vehicle a moment ago", profiles: []string{makayla},
			facts: instructionFacts{
				CameraID: door, Faces: []defs.EventFace{face(makayla, defs.FaceMatchPossible)},
				VehicleOfSeen: map[string]bool{makayla: true},
			},
			want: true, why: "may be Makayla",
		},
		{
			name: "a possible face and someone else's vehicle", profiles: []string{makayla},
			facts: instructionFacts{
				CameraID: door, Faces: []defs.EventFace{face(makayla, defs.FaceMatchPossible)},
				VehicleOfSeen: map[string]bool{sam: true},
			},
		},
		{
			name: "an unknown face", profiles: []string{makayla},
			facts: instructionFacts{CameraID: door, Faces: []defs.EventFace{{Match: defs.FaceMatchUnknown}}},
		},
		{
			name: "her vehicle alone never stands for a person", profiles: []string{makayla},
			facts: instructionFacts{
				CameraID: door, Vehicle: seen(truck, defs.VehicleMatchSure), VehicleOfSeen: map[string]bool{makayla: true},
			},
		},
		{
			name: "her vehicle alone, the vehicle listed beside her", profiles: []string{makayla, truck},
			facts: instructionFacts{
				CameraID: door, Vehicle: seen(truck, defs.VehicleMatchSure), VehicleOfSeen: map[string]bool{makayla: true},
			},
		},
		{
			name: "the vehicle listed beside her, and her face", profiles: []string{truck, makayla},
			facts: instructionFacts{CameraID: door, Faces: []defs.EventFace{face(makayla, defs.FaceMatchSure)}},
			want:  true, why: "recognised Makayla by face",
		},
		{
			name: "a vehicle by its plate", profiles: []string{truck},
			facts: instructionFacts{CameraID: drive, Vehicle: seen(truck, defs.VehicleMatchSure)},
			want:  true, why: "by its plate",
		},
		{
			name: "a vehicle by its look", profiles: []string{truck},
			facts: instructionFacts{CameraID: drive, Vehicle: seen(truck, defs.VehicleMatchLikely)},
			want:  true, why: "looks like Makayla's truck",
		},
		{
			name: "a vehicle that matched nothing", profiles: []string{truck},
			facts: instructionFacts{CameraID: drive, Vehicle: &defs.EventVehicle{Match: defs.VehicleMatchNone}},
		},
		{
			name: "another vehicle", profiles: []string{truck},
			facts: instructionFacts{CameraID: drive, Vehicle: seen(van, defs.VehicleMatchSure)},
		},
		{
			name: "one of two vehicles", profiles: []string{truck, van},
			facts: instructionFacts{CameraID: drive, Vehicle: seen(van, defs.VehicleMatchSure)},
			want:  true,
		},
		{
			name: "a vehicle instruction and a face", profiles: []string{truck},
			facts: instructionFacts{CameraID: drive, Faces: []defs.EventFace{face(makayla, defs.FaceMatchSure)}},
		},
		{
			name: "a profile that was removed", profiles: []string{gone},
			facts: instructionFacts{CameraID: door, Faces: []defs.EventFace{face(gone, defs.FaceMatchSure)}},
		},
		{
			name: "a removed person beside a vehicle leaves the vehicle", profiles: []string{gone, truck},
			facts: instructionFacts{CameraID: drive, Vehicle: seen(truck, defs.VehicleMatchSure)},
			want:  true,
		},
		{name: "every profile removed, nothing recognised", profiles: []string{gone}, facts: instructionFacts{CameraID: door}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := c.facts
			f.Kinds, f.Names = kinds, names
			got, why := instructionApplies(&store.AIInstruction{ProfileIDs: c.profiles, CameraIDs: c.cameras}, f)
			require.Equal(t, c.want, got)
			if c.want {
				require.NotEmpty(t, why)
				require.Contains(t, why, c.why)
			} else {
				require.Empty(t, why)
			}
		})
	}
	ok, _ := instructionApplies(nil, instructionFacts{})
	require.False(t, ok)
}

// ---- faces ---------------------------------------------------------------------

// With nobody on file there is nothing to match, so the camera is not
// even asked for a picture; the same while face recognition is not
// running.
func TestWatchFacesLooksOnlyWhenThereIsSomeoneToRecognise(t *testing.T) {
	env := newWatchEnv(t)
	ctx := context.Background()
	env.faces.finds(faceLike(1))

	ev := env.event(t, env.door, "person")
	env.api.watchFaces(ctx, ev)
	require.Zero(t, env.captured(env.door), "nobody is on file")
	require.Zero(t, env.faces.looked())

	env.person(t, "Makayla", unit(1))
	for _, state := range []string{defs.AIFaceStarting, defs.AIFaceNotInstalled, defs.AIFaceDetectionOff, defs.AIFaceError} {
		env.faces.mu.Lock()
		env.faces.status = defs.AIFaceStatus{State: state}
		env.faces.mu.Unlock()
		env.now.Advance(time.Hour)
		env.api.watchFaces(ctx, env.event(t, env.door, "person"))
		require.Zero(t, env.captured(env.door), state)
	}
	env.api.Faces = nil
	env.now.Advance(time.Hour)
	env.api.watchFaces(ctx, env.event(t, env.door, "person"))
	require.Zero(t, env.captured(env.door))
	require.Nil(t, env.stored(t, ev.ID).Recognised)

	// Events of another kind are not looked at for faces.
	env.api.Faces = env.faces
	env.faces.mu.Lock()
	env.faces.status = defs.AIFaceStatus{State: defs.AIFaceReady, Model: fakeFaceModel}
	env.faces.mu.Unlock()
	env.api.watchFaces(ctx, env.event(t, env.drive, "vehicle"))
	require.Zero(t, env.captured(env.drive))
}

func TestWatchFacesNoFaceInFourLooksWritesNothing(t *testing.T) {
	env := newWatchEnv(t)
	env.person(t, "Makayla", unit(1))
	env.faces.finds(nil)

	ev := env.event(t, env.door, "person")
	env.api.watchFaces(context.Background(), ev)
	require.Equal(t, watchFaceTries, env.captured(env.door))
	require.Equal(t, watchFaceTries, env.faces.looked())
	got := env.stored(t, ev.ID)
	require.Nil(t, got.Recognised)
	require.Empty(t, stepsBy(got, defs.EventByFaceRecognition, defs.EventSaidFace))
	require.Nil(t, env.picture(t, ev.ID, faceSnapshotKind))
}

// The first look sees a face that may be hers; the second is sure. The
// event ends with one step and one picture, those of the better look,
// and looking stops there.
func TestWatchFacesABetterLookReplacesTheStepAndThePicture(t *testing.T) {
	env := newWatchEnv(t)
	makayla := env.person(t, "Makayla", unit(1))
	env.mu.Lock()
	env.shot = buildTestJPEG(t, 2400, 1350)
	env.detected, _ = json.Marshal(defs.LocalDetections{Objects: []defs.DetectedObject{
		{Label: "chair", Kind: "object", Box: [4]float64{0, 0, 0.9, 0.9}},
		{Label: "person", Kind: "person", Box: [4]float64{0.5, 0.2, 0.2, 0.5}},
	}})
	env.mu.Unlock()
	env.faces.finds(faceLike(0.40), faceLike(0.80), faceLike(0.99))

	bus, cancel := env.api.EventsService.Subscribe()
	defer cancel()
	ev := env.event(t, env.door, "person")
	env.api.watchFaces(context.Background(), ev)

	require.Equal(t, 2, env.captured(env.door), "the full-resolution picture is taken through snapshotCapture, once a look")
	require.Equal(t, 2, env.faces.looked(), "looking stops when every face is a sure match")
	env.faces.mu.Lock()
	require.Equal(t, []int{2400, 2400}, env.faces.widths, "faces are looked for in the full picture")
	require.Len(t, env.faces.regions[0], 1, "only where detection sees a person")
	region := env.faces.regions[0][0]
	env.faces.mu.Unlock()
	require.InDeltaSlice(t, []float64{0.48, 0.15, 0.24, 0.60}, region[:], 1e-9, "the person's box grown by a tenth")

	got := env.stored(t, ev.ID)
	require.NotNil(t, got.Recognised)
	require.Len(t, got.Recognised.Faces, 1)
	face := got.Recognised.Faces[0]
	require.Equal(t, defs.FaceMatchSure, face.Match)
	require.Equal(t, makayla.ID, face.ProfileID)
	require.Equal(t, "Makayla", face.Name)
	require.InDelta(t, 0.80, face.Similarity, 1e-9)
	require.Equal(t, [4]float64{0.4, 0.2, 0.1, 0.2}, face.Box)
	steps := stepsBy(got, defs.EventByFaceRecognition, defs.EventSaidFace)
	require.Len(t, steps, 1, "the later look replaces the step")
	require.Equal(t, "Makayla (face match)", steps[0].Text)
	require.Equal(t, "Makayla", steps[0].Label)
	require.InDelta(t, 0.80, steps[0].Score, 1e-9)
	require.Equal(t, fakeFaceModel, steps[0].Model)
	require.Equal(t, "person", got.TypeID)

	row := env.picture(t, ev.ID, faceSnapshotKind)
	require.NotNil(t, row)
	require.Equal(t, watchFaceFrameWidth, row.Width, "the kept picture is at most 1920 wide")
	require.Equal(t, 1080, row.Height)
	require.Equal(t, filepath.Join(env.root, "gate", ev.ReceivedAt.UTC().Format("2006-01-02"), ev.ID+"-face.jpg"), row.Path)
	data, err := os.ReadFile(row.Path)
	require.NoError(t, err)
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(data))
	require.NoError(t, err)
	require.Equal(t, 1920, cfg.Width)

	// Two "recognised" messages went out, and the first said "possibly".
	var texts []string
	for done := false; !done; {
		select {
		case msg := <-bus:
			if msg.Change == events.Recognised {
				s := stepsBy(&msg, defs.EventByFaceRecognition, defs.EventSaidFace)
				require.Len(t, s, 1)
				texts = append(texts, s[0].Text)
			}
		default:
			done = true
		}
	}
	require.Equal(t, []string{"Possibly Makayla", "Makayla (face match)"}, texts)

	// A look that is no better changes nothing.
	env.faces.finds(faceLike(0.60))
	env.now.Advance(time.Minute)
	repeat := *got
	repeat.Change = events.Repeated
	env.api.watchFaces(context.Background(), repeat)
	require.Zero(t, env.faces.looked(), "an event with a sure face is not looked at again")
}

// A repeat of an event whose face is not sure yet looks once more, but
// only when the last look was more than five seconds ago, and an event
// never gets more than twelve looks.
func TestWatchFacesARepeatLooksAgainWithinLimits(t *testing.T) {
	env := newWatchEnv(t)
	env.person(t, "Makayla", unit(1))
	env.faces.finds(strangerFace())
	ctx := context.Background()

	ev := env.event(t, env.door, "person")
	env.api.watchFaces(ctx, ev)
	require.Equal(t, watchFaceTries, env.captured(env.door))

	repeat := ev
	repeat.Change = events.Repeated
	env.api.watchFaces(ctx, repeat)
	require.Equal(t, watchFaceTries, env.captured(env.door), "the last look was a moment ago")
	env.now.Advance(watchFaceAgainAfter)
	env.api.watchFaces(ctx, repeat)
	require.Equal(t, watchFaceTries, env.captured(env.door), "exactly five seconds is not more than five")

	for i := watchFaceTries + 1; i <= watchFaceTriesMax; i++ {
		env.now.Advance(watchFaceAgainAfter + time.Second)
		env.api.watchFaces(ctx, repeat)
		require.Equal(t, i, env.captured(env.door), "a repeat gets one look")
	}
	for i := 0; i < 3; i++ {
		env.now.Advance(time.Minute)
		env.api.watchFaces(ctx, repeat)
	}
	require.Equal(t, watchFaceTriesMax, env.captured(env.door), "never more than twelve looks at one event")

	// The assistant's judgement and a recognition are not reports.
	for _, change := range []events.Change{events.Judged, events.Recognised} {
		other := env.event(t, env.drive, "person")
		other.Change = change
		env.api.watchFaces(ctx, other)
	}
	require.Zero(t, env.captured(env.drive))
}

// A face nobody matches is a box on the event and nothing else: no
// name, no profile, no embedding, and nothing new in the memory.
func TestWatchFacesAnUnknownFaceIsOnlyABox(t *testing.T) {
	env := newWatchEnv(t)
	env.person(t, "Makayla", unit(1))
	env.faces.finds(strangerFace())
	ctx := context.Background()
	st := env.api.Store

	ev := env.event(t, env.door, "doorbell")
	env.api.watchFaces(ctx, ev)

	got := env.stored(t, ev.ID)
	require.NotNil(t, got.Recognised)
	require.Equal(t, []defs.EventFace{{Box: [4]float64{0.6, 0.3, 0.1, 0.15}, Match: defs.FaceMatchUnknown}}, got.Recognised.Faces)
	steps := stepsBy(got, defs.EventByFaceRecognition, defs.EventSaidFace)
	require.Len(t, steps, 1)
	require.Equal(t, "A face that is not on file", steps[0].Text)
	require.Empty(t, steps[0].Label)
	require.Zero(t, steps[0].Score)
	require.NotNil(t, env.picture(t, ev.ID, faceSnapshotKind))

	row, err := st.Events.GetByID(ctx, ev.ID)
	require.NoError(t, err)
	require.JSONEq(t, `{"faces":[{"box":[0.6,0.3,0.1,0.15],"match":"unknown"}]}`, row.RecognisedJSON)
	require.Empty(t, row.Known)
	require.NotContains(t, row.StepsJSON, "embedding")

	people, err := st.AIProfiles.List(ctx, "")
	require.NoError(t, err)
	require.Len(t, people, 1, "no profile is made for a stranger")
	pictures, err := st.AIProfiles.AllPictures(ctx)
	require.NoError(t, err)
	require.Len(t, pictures, 1)
	notes, err := st.AINotes.List(ctx)
	require.NoError(t, err)
	require.Empty(t, notes)
}

func TestFaceStepWords(t *testing.T) {
	sure := defs.EventFace{Match: defs.FaceMatchSure, ProfileID: "a", Name: "Makayla", Similarity: 0.7}
	maybe := defs.EventFace{Match: defs.FaceMatchPossible, ProfileID: "b", Name: "Sam", Similarity: 0.4}
	unknown := defs.EventFace{Match: defs.FaceMatchUnknown}

	label, score, text := faceStepWords([]defs.EventFace{unknown, maybe, sure, unknown})
	require.Equal(t, "Makayla", label)
	require.InDelta(t, 0.7, score, 1e-9)
	require.Equal(t, "Makayla (face match); possibly Sam; 2 faces that are not on file", text)

	label, score, text = faceStepWords([]defs.EventFace{maybe})
	require.Equal(t, "Sam", label)
	require.InDelta(t, 0.4, score, 1e-9)
	require.Equal(t, "Possibly Sam", text)

	label, score, text = faceStepWords([]defs.EventFace{unknown})
	require.Empty(t, label)
	require.Zero(t, score)
	require.Equal(t, "A face that is not on file", text)
}

func TestGrowBoxStaysInsideThePicture(t *testing.T) {
	require.InDeltaSlice(t, []float64{0.18, 0.27, 0.24, 0.36}, slice4(growBox([4]float64{0.2, 0.3, 0.2, 0.3}, 0.10)), 1e-9)
	require.InDeltaSlice(t, []float64{0, 0, 0.6, 1}, slice4(growBox([4]float64{0, 0.1, 0.5, 0.9}, 0.20)), 1e-9)
}

func slice4(b [4]float64) []float64 { return b[:] }

// awaitRecognition returns at once when no look is due, when the first
// look is over, and at the limit otherwise.
func TestAwaitRecognition(t *testing.T) {
	env := newWatchEnv(t)
	ctx := context.Background()
	a := env.api
	within := func(limit time.Duration, f func()) time.Duration {
		t.Helper()
		done := make(chan struct{})
		start := time.Now()
		go func() {
			defer close(done)
			f()
		}()
		select {
		case <-done:
		case <-time.After(limit):
			require.Fail(t, "awaitRecognition did not return")
		}
		return time.Since(start)
	}
	const long = 30 * time.Second

	// Nobody on file: nothing to wait for.
	within(time.Second, func() { a.awaitRecognition(ctx, "ev-none", long) })
	env.person(t, "Makayla", unit(1))
	// Face recognition not running, and no event named.
	a.Faces = nil
	within(time.Second, func() { a.awaitRecognition(ctx, "ev-off", long) })
	a.Faces = env.faces
	within(time.Second, func() { a.awaitRecognition(ctx, "", long) })

	// A look is due and none comes: the limit.
	took := within(5*time.Second, func() { a.awaitRecognition(ctx, "ev-never", 60*time.Millisecond) })
	require.GreaterOrEqual(t, took, 60*time.Millisecond)

	// The look comes: it returns when the first look is over.
	env.faces.finds(faceLike(0.9))
	ev := env.event(t, env.door, "person")
	waited := make(chan struct{})
	go func() {
		defer close(waited)
		a.awaitRecognition(ctx, ev.ID, long)
	}()
	a.watchFaces(ctx, ev)
	select {
	case <-waited:
	case <-time.After(5 * time.Second):
		require.Fail(t, "awaitRecognition did not return after the look")
	}
	require.NotNil(t, env.stored(t, ev.ID).Recognised)
	// And at once for an event whose look is already over.
	within(time.Second, func() { a.awaitRecognition(ctx, ev.ID, long) })

	// A cancelled caller is not held.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	within(time.Second, func() { a.awaitRecognition(cctx, "ev-cancelled", long) })
}

// ---- vehicles and plates ---------------------------------------------------------

func TestVehicleDecision(t *testing.T) {
	truck := &store.AIProfile{ID: "v-truck", Kind: defs.AIMemoryVehicle, Name: "Makayla's truck", OwnerID: "p-m", PlateKey: "ABC1234"}
	van := &store.AIProfile{ID: "v-van", Kind: defs.AIMemoryVehicle, Name: "The van"}
	twin1 := &store.AIProfile{ID: "v-t1", Kind: defs.AIMemoryVehicle, Name: "Twin one", PlateKey: "SAME11"}
	twin2 := &store.AIProfile{ID: "v-t2", Kind: defs.AIMemoryVehicle, Name: "Twin two", PlateKey: "SAME11"}
	profiles := []*store.AIProfile{truck, van, twin1, twin2}
	owners := map[string]string{"p-m": "Makayla"}

	for _, c := range []struct {
		name  string
		reply vehicleReply
		want  defs.EventVehicle
		text  string
	}{
		{
			name:  "the plate on file, and the model chose the same vehicle",
			reply: vehicleReply{Vehicle: "v-truck", Confidence: "sure", Plate: "abc 1234", PlateReadable: true, Description: "white pickup"},
			want: defs.EventVehicle{
				Match: defs.VehicleMatchSure, How: defs.VehicleHowLookAndPlate, ProfileID: "v-truck", Name: "Makayla's truck",
				OwnerID: "p-m", OwnerName: "Makayla", Plate: "ABC1234", PlateReadable: true, Description: "white pickup",
			},
			text: "Makayla's truck (plate ABC1234)",
		},
		{
			name:  "the plate wins when the model chose nothing",
			reply: vehicleReply{Confidence: "no", Plate: "ABC-1234", PlateReadable: true, Description: "white pickup"},
			want: defs.EventVehicle{
				Match: defs.VehicleMatchSure, How: defs.VehicleHowPlate, ProfileID: "v-truck", Name: "Makayla's truck",
				OwnerID: "p-m", OwnerName: "Makayla", Plate: "ABC1234", PlateReadable: true, Description: "white pickup",
			},
			text: "Makayla's truck (plate ABC1234)",
		},
		{
			name:  "the plate wins over another vehicle the model chose",
			reply: vehicleReply{Vehicle: "v-van", Confidence: "sure", Plate: "ABC1234", PlateReadable: true, Description: "white pickup"},
			want: defs.EventVehicle{
				Match: defs.VehicleMatchSure, How: defs.VehicleHowPlate, ProfileID: "v-truck", Name: "Makayla's truck",
				OwnerID: "p-m", OwnerName: "Makayla", Plate: "ABC1234", PlateReadable: true, Description: "white pickup",
			},
			text: "Makayla's truck (plate ABC1234)",
		},
		{
			name:  "a different plate is a different vehicle",
			reply: vehicleReply{Vehicle: "v-truck", Confidence: "sure", Plate: "7XYZ123", PlateReadable: true, Description: "white pickup"},
			want:  defs.EventVehicle{Match: defs.VehicleMatchNone, Plate: "7XYZ123", PlateReadable: true, Description: "white pickup"},
			text:  "White pickup, plate 7XYZ123",
		},
		{
			name:  "by look alone it is likely at most, whatever the model claims",
			reply: vehicleReply{Vehicle: "vehicle:v-truck", Confidence: "sure", Description: "white pickup"},
			want: defs.EventVehicle{
				Match: defs.VehicleMatchLikely, How: defs.VehicleHowLook, ProfileID: "v-truck", Name: "Makayla's truck",
				OwnerID: "p-m", OwnerName: "Makayla", Description: "white pickup",
			},
			text: "Looks like Makayla's truck; plate not readable",
		},
		{
			name:  "by look, a vehicle with no plate on file, and a plate that was read",
			reply: vehicleReply{Vehicle: "v-van", Confidence: "likely", Plate: "VAN 77", PlateReadable: true, Description: "blue van"},
			want: defs.EventVehicle{
				Match: defs.VehicleMatchLikely, How: defs.VehicleHowLook, ProfileID: "v-van", Name: "The van",
				Plate: "VAN77", PlateReadable: true, Description: "blue van",
			},
			text: "Looks like The van; plate VAN77",
		},
		{
			name:  "confidence no means none, even with an id",
			reply: vehicleReply{Vehicle: "v-truck", Confidence: "no", Description: "white pickup"},
			want:  defs.EventVehicle{Match: defs.VehicleMatchNone, Description: "white pickup"},
			text:  "White pickup; plate not readable",
		},
		{
			name:  "an id that is not on file",
			reply: vehicleReply{Vehicle: "v-made-up", Confidence: "sure", Description: "red car"},
			want:  defs.EventVehicle{Match: defs.VehicleMatchNone, Description: "red car"},
			text:  "Red car; plate not readable",
		},
		{
			name:  "a plate the model did not call readable is not kept",
			reply: vehicleReply{Confidence: "no", Plate: "ABC1234", PlateReadable: false, Description: "white pickup"},
			want:  defs.EventVehicle{Match: defs.VehicleMatchNone, Description: "white pickup"},
			text:  "White pickup; plate not readable",
		},
		{
			name:  "a plate that is no plate is not readable",
			reply: vehicleReply{Vehicle: "v-truck", Confidence: "likely", Plate: "?", PlateReadable: true},
			want: defs.EventVehicle{
				Match: defs.VehicleMatchLikely, How: defs.VehicleHowLook, ProfileID: "v-truck", Name: "Makayla's truck",
				OwnerID: "p-m", OwnerName: "Makayla",
			},
			text: "Looks like Makayla's truck; plate not readable",
		},
		{
			name:  "a plate too long to be one",
			reply: vehicleReply{Confidence: "no", Plate: "CALL 0800 123 456 NOW", PlateReadable: true, Description: "van with lettering"},
			want:  defs.EventVehicle{Match: defs.VehicleMatchNone, Description: "van with lettering"},
			text:  "Van with lettering; plate not readable",
		},
		{
			name:  "a plate two vehicles share settles nothing",
			reply: vehicleReply{Confidence: "no", Plate: "SAME11", PlateReadable: true},
			want:  defs.EventVehicle{Match: defs.VehicleMatchNone, Plate: "SAME11", PlateReadable: true},
			text:  "A vehicle, plate SAME11",
		},
		{
			name:  "a plate two vehicles share, and the model chose one by look",
			reply: vehicleReply{Vehicle: "v-t2", Confidence: "likely", Plate: "SAME11", PlateReadable: true},
			want: defs.EventVehicle{
				Match: defs.VehicleMatchLikely, How: defs.VehicleHowLook, ProfileID: "v-t2", Name: "Twin two",
				Plate: "SAME11", PlateReadable: true,
			},
			text: "Looks like Twin two; plate SAME11",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, text, fresh := vehicleDecision(c.reply, profiles, owners, "claude-opus-5-5")
			require.NotNil(t, got)
			require.Nil(t, fresh, "nothing here is both worth keeping and clear")
			want := c.want
			want.Model = "claude-opus-5-5"
			if want.ProfileID != "" {
				want.Trust = defs.AITrustConfirmed
			}
			require.Equal(t, want, *got)
			require.Equal(t, c.text, text)
		})
	}

	got, text, fresh := vehicleDecision(vehicleReply{
		NothingSeen: true, Vehicle: "v-truck", Confidence: "sure", Plate: "ABC1234", PlateReadable: true, Keep: true, Clear: true,
	}, profiles, owners, "m")
	require.Nil(t, got, "nothing seen means nothing is written")
	require.Empty(t, text)
	require.Nil(t, fresh)
}

// One look: the picture is cut to the vehicle, kept on the event, and
// sent with the pictures of the vehicles on file in one structured call.
func TestWatchVehicleLooksOnceAndWritesWhatTheCodeDecides(t *testing.T) {
	env := newWatchEnv(t)
	ctx := context.Background()
	makayla := env.person(t, "Makayla", unit(1))
	truck := env.vehicle(t, "Makayla's truck", makayla.ID, "ABC 1234", true)
	van := env.vehicle(t, "The van", "", "", false)
	env.mu.Lock()
	env.shot = buildTestJPEG(t, 2000, 1000)
	env.detected, _ = json.Marshal(defs.LocalDetections{Objects: []defs.DetectedObject{
		{Label: "person", Kind: "person", Box: [4]float64{0, 0, 1, 1}},
		{Label: "car", Kind: "vehicle", Box: [4]float64{0.1, 0.1, 0.1, 0.1}},
		{Label: "truck", Kind: "vehicle", Box: [4]float64{0.25, 0.25, 0.5, 0.5}},
	}})
	env.mu.Unlock()
	env.model.vehicle = func(int, string) (ai.Turn, error) {
		return vehicleAnswer(vehicleReply{
			Vehicle: truck.ID, Confidence: "sure", Plate: "ABC 1234", PlateReadable: true, Description: "white pickup",
		})
	}

	ev := env.event(t, env.drive, "vehicle")
	env.api.watchVehicle(ctx, ev)

	looks, turns := env.model.counts()
	require.Equal(t, 1, looks)
	require.Zero(t, turns)
	require.Equal(t, 1, env.captured(env.drive))
	env.model.mu.Lock()
	text, images, cfg := env.model.looks[0], env.model.lookImages[0], env.model.lookConfig[0]
	env.model.mu.Unlock()
	require.Equal(t, aiVehiclePrompt, cfg.System)
	require.Equal(t, "claude-opus-5-5", cfg.Model)
	require.NotNil(t, cfg.Output)
	require.Equal(t, 2, images, "the crop, then the one vehicle that has a picture")
	require.Contains(t, text, "Picture 1: the vehicle the camera just reported.")
	require.Contains(t, text, "Picture 2: [vehicle:"+truck.ID+"] Makayla's truck")
	require.Contains(t, text, "- [vehicle:"+truck.ID+"] Makayla's truck: white pickup; plate ABC1234; belongs to Makayla")
	require.Contains(t, text, "- [vehicle:"+van.ID+"] The van: white pickup\n", "a vehicle without a picture is listed too")

	got := env.stored(t, ev.ID)
	require.NotNil(t, got.Recognised)
	require.Equal(t, &defs.EventVehicle{
		Match: defs.VehicleMatchSure, How: defs.VehicleHowLookAndPlate, ProfileID: truck.ID, Name: "Makayla's truck",
		OwnerID: makayla.ID, OwnerName: "Makayla", Plate: "ABC1234", PlateReadable: true, Description: "white pickup",
		Model: "claude-opus-5-5", Trust: defs.AITrustConfirmed,
	}, got.Recognised.Vehicle)
	steps := stepsBy(got, defs.EventByAssistant, defs.EventSaidVehicle)
	require.Len(t, steps, 1)
	require.Equal(t, "Makayla's truck (plate ABC1234)", steps[0].Text)
	require.Equal(t, "Makayla's truck", steps[0].Label)
	require.Equal(t, "claude-opus-5-5", steps[0].Model)
	require.Equal(t, "vehicle", got.TypeID)
	require.Nil(t, got.Assistant, "a recognition is not a judgement")

	// The kept picture is the largest vehicle, grown by a fifth:
	// 0.25..0.75 of 2000x1000 becomes 0.15..0.85, so 1400x700, scaled to
	// 1280 wide.
	row := env.picture(t, ev.ID, vehicleSnapshotKind)
	require.NotNil(t, row)
	require.Equal(t, watchVehicleCropWidth, row.Width)
	require.Equal(t, 640, row.Height)
	require.True(t, strings.HasSuffix(row.Path, ev.ID+"-vehicle.jpg"))

	// The picture shown to the model is in the viewing log, and the
	// call ran as the recognition task.
	FlushViewAudit()
	audit := taskAudit(t, ev.ID)
	require.Len(t, audit[auditActionAISessionStarted], 1)
	require.Equal(t, "recognition:claude-opus-5-5", audit[auditActionAISessionStarted][0].ActorID)
	require.Len(t, audit[auditActionFramesAccessed], 1)

	// A repeat of the event is not looked at again.
	repeat := *got
	repeat.Change = events.Repeated
	env.api.watchVehicle(ctx, repeat)
	looks, _ = env.model.counts()
	require.Equal(t, 1, looks)
}

func TestWatchVehicleWritesNothingWhenThereIsNothingToWrite(t *testing.T) {
	env := newWatchEnv(t)
	ctx := context.Background()
	truck := env.vehicle(t, "Makayla's truck", "", "ABC1234", false)

	// Nothing seen.
	env.model.vehicle = func(int, string) (ai.Turn, error) {
		return vehicleAnswer(vehicleReply{NothingSeen: true, Vehicle: truck.ID, Confidence: "sure"})
	}
	ev := env.event(t, env.drive, "vehicle")
	env.api.watchVehicle(ctx, ev)
	require.Nil(t, env.stored(t, ev.ID).Recognised)

	// The provider fails: nothing is written and it is not tried again.
	env.model.vehicle = func(int, string) (ai.Turn, error) { return ai.Turn{}, errors.New("the provider is down") }
	env.now.Advance(time.Hour)
	ev = env.event(t, env.drive, "vehicle")
	env.api.watchVehicle(ctx, ev)
	looks, _ := env.model.counts()
	require.Equal(t, 2, looks)
	require.Nil(t, env.stored(t, ev.ID).Recognised)
	require.Empty(t, stepsBy(env.stored(t, ev.ID), defs.EventByAssistant, defs.EventSaidVehicle))

	// A reply that is not the object asked for.
	env.model.vehicle = func(int, string) (ai.Turn, error) { return ai.Turn{Text: "It is a truck.", Stop: ai.StopEnd}, nil }
	env.now.Advance(time.Hour)
	ev = env.event(t, env.drive, "vehicle")
	env.api.watchVehicle(ctx, ev)
	require.Nil(t, env.stored(t, ev.ID).Recognised)

	// A plate that is no plate is recorded as not readable, never guessed.
	env.model.vehicle = func(int, string) (ai.Turn, error) {
		return vehicleAnswer(vehicleReply{Confidence: "no", Plate: "#", PlateReadable: true, Description: "white pickup"})
	}
	env.now.Advance(time.Hour)
	ev = env.event(t, env.drive, "vehicle")
	env.api.watchVehicle(ctx, ev)
	got := env.stored(t, ev.ID)
	require.NotNil(t, got.Recognised)
	require.False(t, got.Recognised.Vehicle.PlateReadable)
	require.Empty(t, got.Recognised.Vehicle.Plate)
	require.Equal(t, "White pickup; plate not readable", stepsBy(got, defs.EventByAssistant, defs.EventSaidVehicle)[0].Text)
	row, err := env.api.Store.Events.GetByID(ctx, ev.ID)
	require.NoError(t, err)
	require.Empty(t, row.Plate)

	// Other kinds of event are not looked at.
	before, _ := env.model.counts()
	env.api.watchVehicle(ctx, env.event(t, env.door, "person"))
	after, _ := env.model.counts()
	require.Equal(t, before, after)
}

func TestWatchVehicleNeedsTheAssistant(t *testing.T) {
	env := newWatchEnv(t)
	ctx := context.Background()
	off := false
	_, _, err := env.api.Extensions.Update(ctx, aiExtensionID, defs.ExtensionUpdate{Enabled: &off})
	require.NoError(t, err)

	ev := env.event(t, env.drive, "vehicle")
	env.api.watchVehicle(ctx, ev)
	looks, _ := env.model.counts()
	require.Zero(t, looks, "no call while the assistant is off")
	require.Zero(t, env.captured(env.drive))
	require.Nil(t, env.stored(t, ev.ID).Recognised)
	require.Nil(t, env.picture(t, ev.ID, vehicleSnapshotKind))
}

func TestWatchQueueDropsTheOldest(t *testing.T) {
	var q watchQueue
	for i := 0; i < watchVehicleQueue; i++ {
		require.Nil(t, q.push(events.Event{ID: string(rune('a' + i))}, watchVehicleQueue))
	}
	dropped := q.push(events.Event{ID: "newest"}, watchVehicleQueue)
	require.NotNil(t, dropped)
	require.Equal(t, "a", dropped.ID)
	require.Len(t, q.items, watchVehicleQueue)
	first, ok := q.pop()
	require.True(t, ok)
	require.Equal(t, "b", first.ID)
	var last events.Event
	for {
		ev, ok := q.pop()
		if !ok {
			break
		}
		last = ev
	}
	require.Equal(t, "newest", last.ID)
}

// While one vehicle is being looked at, the others wait in line, and
// the line gives up its oldest.
func TestWatchVehiclesWaitInLine(t *testing.T) {
	env := newWatchEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	release := make(chan struct{})
	started := make(chan struct{}, 32)
	env.model.vehicle = func(int, string) (ai.Turn, error) {
		started <- struct{}{}
		<-release
		return vehicleAnswer(vehicleReply{Confidence: "no", Description: "grey car"})
	}
	var ids []string
	next := func() events.Event {
		env.now.Advance(time.Hour)
		ev := env.event(t, env.drive, "vehicle")
		ids = append(ids, ev.ID)
		return ev
	}
	env.api.watchEvent(ctx, next())
	<-started
	// One is being looked at; nine more arrive, one more than the line holds.
	for i := 0; i < watchVehicleQueue+1; i++ {
		env.api.watchEvent(ctx, next())
	}
	close(release)
	w := env.api.watch()
	w.work.Wait()
	cancel()

	looks, _ := env.model.counts()
	require.Equal(t, 1+watchVehicleQueue, looks)
	for i, id := range ids {
		rec := env.stored(t, id).Recognised
		if i == 1 {
			require.Nil(t, rec, "the oldest in line was given up")
		} else {
			require.NotNil(t, rec, "event %d", i)
		}
	}
}

// ---- the bus ---------------------------------------------------------------------

// RunWatch follows the bus: a person event is looked at, the name ends
// on that same event, and the "recognised" message it causes starts
// nothing.
func TestRunWatchRecognisesOnTheSameEvent(t *testing.T) {
	env := newWatchEnv(t)
	makayla := env.person(t, "Makayla", unit(1))
	env.faces.finds(faceLike(0.9))
	ctx, cancel := context.WithCancel(context.Background())
	// Subscribed before anything is published, as RunWatch does at start.
	bus, unsubscribe := env.api.EventsService.Subscribe()
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		env.api.watchBus(ctx, bus)
	}()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			<-stopped
			unsubscribe()
		})
	}
	t.Cleanup(stop)

	ev := env.event(t, env.door, "person")
	require.True(t, waitFor(func() bool { return env.stored(t, ev.ID).Recognised != nil }), "the event was not recognised")
	// The "recognised" message is on the bus by now; give it its turn.
	probe := env.event(t, env.drive, "tamper")
	require.NotEmpty(t, probe.ID)
	stop()

	got := env.stored(t, ev.ID)
	require.Equal(t, makayla.ID, got.Recognised.Faces[0].ProfileID)
	require.Equal(t, 1, got.Reports, "a recognition is not a report")
	all, _, err := env.api.Store.Events.List(context.Background(), store.ListEventsFilter{TypeIDs: []string{"person"}, CameraIDs: []string{env.door}, Limit: 50})
	require.NoError(t, err)
	recognised := 0
	for _, row := range all {
		if row.RecognisedJSON != "" {
			recognised++
		}
	}
	require.Equal(t, 1, recognised)
	require.Equal(t, 1, env.faces.looked(), "one look: every face was sure, and the recognised message started none")

	// Motion and a camera going offline are never looked at.
	before := env.captured(env.door)
	env.api.watchEvent(context.Background(), events.Event{ID: "ev-motion", CameraID: env.door, TypeID: "motion", Source: "onvif"})
	env.api.watchEvent(context.Background(), events.Event{ID: "ev-ai", CameraID: env.door, TypeID: "person", Source: store.EventSourceAI})
	env.api.watch().work.Wait()
	require.Equal(t, before, env.captured(env.door))
}

func TestWatchKeepPictureReplacesTheOneBefore(t *testing.T) {
	env := newWatchEnv(t)
	ctx := context.Background()
	ev := env.event(t, env.door, "person")
	require.NoError(t, env.api.watchKeepPicture(ctx, &ev, faceSnapshotKind, buildTestJPEG(t, 320, 180)))
	first := env.picture(t, ev.ID, faceSnapshotKind)
	require.Equal(t, 320, first.Width)
	require.NoError(t, env.api.watchKeepPicture(ctx, &ev, faceSnapshotKind, buildTestJPEG(t, 640, 360)))
	second := env.picture(t, ev.ID, faceSnapshotKind)
	require.Equal(t, 640, second.Width)
	require.Equal(t, first.Path, second.Path)
	rows, err := env.api.Store.EventSnapshots.ListByEvent(ctx, ev.ID)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	entries, err := os.ReadDir(filepath.Dir(second.Path))
	require.NoError(t, err)
	require.Len(t, entries, 1, "no temporary file is left behind")
	require.Error(t, env.api.watchKeepPicture(ctx, &ev, faceSnapshotKind, []byte("not a picture")))

	img := env.api.watchEventPicture(ctx, ev.ID)
	require.NotNil(t, img)
	cfg, _, err := image.DecodeConfig(bytes.NewReader(img))
	require.NoError(t, err)
	require.Equal(t, 640, cfg.Width)
	require.Nil(t, env.api.watchEventPicture(ctx, "ev-none"))
}

// heldCapture makes the camera's picture wait: entered gets a value
// each time a look asks for the picture, and the look goes on when
// release is closed.
func (e *watchEnv) heldCapture() (entered chan struct{}, release chan struct{}) {
	entered, release = make(chan struct{}, 64), make(chan struct{})
	e.api.SetSnapshotCapture(func(_ context.Context, cameraID string) ([]byte, error) {
		entered <- struct{}{}
		<-release
		e.mu.Lock()
		defer e.mu.Unlock()
		e.captures[cameraID]++
		return e.shot, nil
	})
	return entered, release
}

// A second report of the occurrence that comes while the first look is
// under way does not end the wait for the name.
func TestARepeatDuringTheFirstLookDoesNotEndTheWait(t *testing.T) {
	env := newWatchEnv(t)
	env.person(t, "Makayla", unit(1))
	env.faces.finds(faceLike(0.9))
	ctx := context.Background()
	entered, release := env.heldCapture()

	ev := env.event(t, env.door, "person")
	done := make(chan struct{})
	go func() {
		defer close(done)
		env.api.watchFaces(ctx, ev)
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		require.Fail(t, "the first look did not start")
	}

	repeat := ev
	repeat.Change = events.Repeated
	env.api.watchFaces(ctx, repeat)
	look := env.api.watch().looksOf(ev.ID)
	select {
	case <-look.first:
		require.Fail(t, "the first look is still under way, and the wait for it was ended")
	default:
	}
	waited := make(chan struct{})
	go func() {
		defer close(waited)
		env.api.awaitRecognition(ctx, ev.ID, 30*time.Second)
	}()
	select {
	case <-waited:
		require.Fail(t, "awaitRecognition returned before the first look was over")
	case <-time.After(50 * time.Millisecond):
	}

	close(release)
	for _, c := range []chan struct{}{done, waited} {
		select {
		case <-c:
		case <-time.After(5 * time.Second):
			require.Fail(t, "the look did not finish")
		}
	}
	require.NotNil(t, env.stored(t, ev.ID).Recognised, "the name is on the event when the wait ends")

	// A repeat with no look due says so at once.
	other := env.event(t, env.drive, "person")
	env.api.watchFaces(ctx, other)
	again := other
	again.Change = events.Repeated
	env.api.watchFaces(ctx, again)
	select {
	case <-env.api.watch().looksOf(other.ID).first:
	default:
		require.Fail(t, "no look is due, and the wait was not ended")
	}
}

// Two reports of one occurrence come moments apart and in any order:
// the event gets its four looks when the repeat is first, too.
func TestARepeatAheadOfTheNewEventStillGetsFourLooks(t *testing.T) {
	ctx := context.Background()

	// The repeat is looking when the new event's report comes.
	env := newWatchEnv(t)
	env.person(t, "Makayla", unit(1))
	env.faces.finds(strangerFace())
	entered, release := env.heldCapture()
	ev := env.event(t, env.door, "person")
	repeat := ev
	repeat.Change = events.Repeated
	done := make(chan struct{})
	go func() {
		defer close(done)
		env.api.watchFaces(ctx, repeat)
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		require.Fail(t, "the look did not start")
	}
	env.api.watchFaces(ctx, ev)
	close(release)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		require.Fail(t, "the looks did not finish")
	}
	require.Equal(t, watchFaceTries, env.captured(env.door))

	// The repeat is the only report that reaches the looks.
	alone := newWatchEnv(t)
	alone.person(t, "Makayla", unit(1))
	alone.faces.finds(strangerFace())
	ev = alone.event(t, alone.door, "person")
	repeat = ev
	repeat.Change = events.Repeated
	alone.api.watchFaces(ctx, repeat)
	require.Equal(t, watchFaceTries, alone.captured(alone.door))
}

// A look that is only a possible match does not replace a sure one,
// however alike its best face is.
func TestWatchFacesASureMatchIsNotGivenUpForAPossibleOne(t *testing.T) {
	env := newWatchEnv(t)
	makayla := env.person(t, "Makayla", []float32{1, 0, 0, 0})
	env.person(t, "Sister", []float32{0, 1, 0, 0})
	// like is a face with the given likeness to Makayla and to her sister.
	like := func(m, s float64) FoundFace {
		return FoundFace{
			Box: [4]float64{0.4, 0.2, 0.1, 0.2}, Score: 0.95,
			Embedding: []float32{float32(m), float32(s), 0, float32(sqrt(1 - m*m - s*s))},
		}
	}
	stranger := FoundFace{Box: [4]float64{0.6, 0.3, 0.1, 0.15}, Score: 0.9, Embedding: []float32{0, 0, 1, 0}}
	env.faces.finds(
		[]FoundFace{like(0.50, 0.40), stranger}, // sure: ten points ahead of the sister
		[]FoundFace{like(0.52, 0.49), stranger}, // more alike, but the sister is as likely
	)

	ev := env.event(t, env.door, "person")
	env.api.watchFaces(context.Background(), ev)
	require.Equal(t, watchFaceTries, env.faces.looked(), "the face nobody knows keeps the looks going")

	got := env.stored(t, ev.ID)
	require.NotNil(t, got.Recognised)
	require.Len(t, got.Recognised.Faces, 2)
	face := got.Recognised.Faces[0]
	require.Equal(t, defs.FaceMatchSure, face.Match)
	require.Equal(t, makayla.ID, face.ProfileID)
	require.InDelta(t, 0.50, face.Similarity, 1e-9)
	steps := stepsBy(got, defs.EventByFaceRecognition, defs.EventSaidFace)
	require.Len(t, steps, 1)
	require.Contains(t, steps[0].Text, "Makayla (face match)")
}
