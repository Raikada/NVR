package api //nolint:revive

import (
	"context"
	"encoding/json"
	"net/http"
	"runtime"
	"strconv"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/detect"
	"github.com/bluenviron/mediamtx/internal/modellib"
)

// fakeDetector stands in for detect.Service behind the card.
type fakeDetector struct {
	mu      sync.Mutex
	starts  int
	stops   int
	running bool
	status  detect.Status
}

func (f *fakeDetector) Start() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.starts++
	f.running = true
}

func (f *fakeDetector) Stop() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stops++
	f.running = false
}

func (f *fakeDetector) Status() detect.Status {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.status
}

func (f *fakeDetector) set(st detect.Status) {
	f.mu.Lock()
	f.status = st
	f.mu.Unlock()
}

func (f *fakeDetector) counts() (starts, stops int, running bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.starts, f.stops, f.running
}

// localDetectionEnv is the real card over a fake service, behind the
// extension and model routes.
type localDetectionEnv struct {
	*modelsTestEnv
	det       *fakeDetector
	supported bool
}

func newLocalDetectionEnv(t *testing.T, withLibrary bool) *localDetectionEnv {
	t.Helper()
	env := &localDetectionEnv{modelsTestEnv: newModelsTestEnv(t, withLibrary), det: &fakeDetector{}, supported: true}
	card := &LocalDetectionExtension{api: env.api, svc: env.det, supported: func() bool { return env.supported }}
	require.NoError(t, env.api.Extensions.Register(card))
	return env
}

func (e *localDetectionEnv) card(t *testing.T) defs.Extension {
	t.Helper()
	status, body := e.do(t, http.MethodGet, "/v1/extensions", nil)
	require.Equal(t, http.StatusOK, status, string(body))
	var list defs.ExtensionList
	require.NoError(t, json.Unmarshal(body, &list))
	for _, x := range list.Items {
		if x.ID == "local_detection" {
			return x
		}
	}
	t.Fatalf("the Local detection card is not listed: %s", body)
	return defs.Extension{}
}

func (e *localDetectionEnv) turn(t *testing.T, on bool) (int, []byte) {
	t.Helper()
	return e.do(t, http.MethodPatch, "/v1/extensions/local_detection", defs.ExtensionUpdate{Enabled: &on})
}

func TestLocalDetectionCard(t *testing.T) {
	env := newLocalDetectionEnv(t, true)
	x := env.card(t)
	require.Equal(t, defs.ExtensionSectionDetection, x.Section)
	require.Equal(t, "Local detection", x.Name)
	require.Equal(t, "Looks at every camera's video on this recorder, with no cloud service, and says what is in it. It "+
		"raises an event when a person, a vehicle or an animal appears or starts moving, and when a bag "+
		"(backpack, handbag, suitcase), a knife or a baseball bat appears. It also recognises more than "+
		"fifty everyday things such as chairs, bottles, TVs and plants. Those never raise an event; when "+
		"one is moved it is noted on the recorded footage, so you can search for it. When a camera has "+
		"already reported motion, what local detection finds is added to that same event instead of "+
		"making a second one. The first time it is switched on it downloads a detection model (about "+
		"34 MB). It watches each camera's low-resolution stream where there is one, runs at low priority "+
		"and skips pictures rather than slow recording down.", x.Summary)
	require.False(t, x.Enabled)
	require.Empty(t, x.Settings, "a switch and no settings")
	require.JSONEq(t, `{"type":"object","properties":{}}`, string(x.SettingsSchema))
	require.Equal(t, defs.ExtensionStateOff, x.Status.State)
	require.Equal(t, []defs.ExtensionRequirement{
		{
			Label: "A 64-bit Linux recorder (Intel/AMD or ARM)", Met: true,
			Detail: "This recorder: " + runtime.GOOS + "/" + runtime.GOARCH + ", " +
				strconv.Itoa(runtime.NumCPU()) + " processor threads",
		},
		{Label: "The model library", Met: true},
	}, x.Requirements)

	// The card of the real catalog is the first of the Detection
	// section, which is the first section of the page.
	status, body := env.do(t, http.MethodGet, "/v1/extensions", nil)
	require.Equal(t, http.StatusOK, status)
	var list defs.ExtensionList
	require.NoError(t, json.Unmarshal(body, &list))
	require.Equal(t, "local_detection", list.Items[0].ID)

	// A setting is refused: there are none.
	status, _ = env.do(t, http.MethodPatch, "/v1/extensions/local_detection",
		defs.ExtensionUpdate{Settings: map[string]any{"threshold": 0.5}})
	require.Equal(t, http.StatusBadRequest, status)
}

func TestLocalDetectionCannotBeSwitchedOnWhenUnsupported(t *testing.T) {
	env := newLocalDetectionEnv(t, true)
	env.supported = false
	x := env.card(t)
	require.False(t, x.Requirements[0].Met)
	require.Contains(t, x.Requirements[0].Detail, "This recorder: ")

	status, body := env.turn(t, true)
	require.Equal(t, http.StatusConflict, status, string(body))
	require.Contains(t, apiErrorText(t, body), "A 64-bit Linux recorder (Intel/AMD or ARM)")
	starts, _, _ := env.det.counts()
	require.Zero(t, starts)
	require.False(t, env.card(t).Enabled)
	require.Empty(t, auditActions(t)[auditActionExtensionEnabled])
}

func TestLocalDetectionWithoutAModelLibrary(t *testing.T) {
	env := newLocalDetectionEnv(t, false)
	x := env.card(t)
	require.Equal(t, defs.ExtensionRequirement{
		Label: "The model library", Met: false, Detail: "The recorder has no data directory.",
	}, x.Requirements[1])
	status, body := env.turn(t, true)
	require.Equal(t, http.StatusConflict, status, string(body))
	require.Contains(t, apiErrorText(t, body), "The model library")
	starts, _, _ := env.det.counts()
	require.Zero(t, starts)

	// The card core builds when there is no library has no service.
	card := NewLocalDetectionExtension(env.api, nil)
	require.False(t, card.Requirements(context.Background())[1].Met)
	require.NoError(t, card.Apply(context.Background(), true, nil))
	require.NoError(t, card.Apply(context.Background(), false, nil))
	st := card.Status(context.Background())
	require.Equal(t, defs.ExtensionStateError, st.State)
	require.Equal(t, "The recorder has no data directory.", st.Detail)
}

// A card that was on before the recorder moved to a machine without a
// build does not start the service, and says why.
func TestLocalDetectionStoredOnButUnsupported(t *testing.T) {
	env := newLocalDetectionEnv(t, true)
	status, _ := env.turn(t, true)
	require.Equal(t, http.StatusOK, status)
	env.supported = false
	env.api.Extensions.Start(context.Background())
	_, _, running := env.det.counts()
	require.False(t, running)
	st := env.card(t).Status
	require.Equal(t, defs.ExtensionStateError, st.State)
	require.Equal(t, "There is no build of the detector for this recorder's processor ("+modellib.Platform()+").", st.Detail)
}

func TestLocalDetectionOnAndOff(t *testing.T) {
	env := newLocalDetectionEnv(t, true)
	env.det.set(detect.Status{State: detect.StateRunning})

	status, body := env.turn(t, true)
	require.Equal(t, http.StatusOK, status, string(body))
	starts, stops, running := env.det.counts()
	require.Equal(t, 1, starts)
	require.True(t, running)
	require.True(t, env.card(t).Enabled)

	entries := auditActions(t)[auditActionExtensionEnabled]
	require.Len(t, entries, 1)
	require.Equal(t, "local_detection", entries[0].ResourceID)
	require.Equal(t, "user-1", entries[0].ActorID)

	// Stored on: a restart of the recorder starts it again.
	env.api.Extensions.Start(context.Background())
	starts, _, _ = env.det.counts()
	require.Equal(t, 2, starts)

	status, _ = env.turn(t, false)
	require.Equal(t, http.StatusOK, status)
	_, stopsAfter, running := env.det.counts()
	require.Equal(t, stops+1, stopsAfter)
	require.False(t, running)
	require.Equal(t, defs.ExtensionStateOff, env.card(t).Status.State)
	require.Len(t, auditActions(t)[auditActionExtensionDisabled], 1)
}

func TestLocalDetectionStatusSentences(t *testing.T) {
	env := newLocalDetectionEnv(t, true)
	status, _ := env.turn(t, true)
	require.Equal(t, http.StatusOK, status)

	for _, tc := range []struct {
		name string
		in   detect.Status
		want defs.ExtensionStatus
	}{
		{
			"running",
			detect.Status{State: detect.StateRunning, Cameras: 6, Objects: 2, PictureMS: 41.4},
			defs.ExtensionStatus{State: defs.ExtensionStateRunning, Metrics: []defs.ExtensionMetric{
				{Label: "Cameras watched", Value: "6"},
				{Label: "In view now", Value: "2"},
				{Label: "Speed", Value: "41 ms a picture"},
			}},
		},
		{
			"running, nothing examined yet",
			detect.Status{State: detect.StateRunning},
			defs.ExtensionStatus{State: defs.ExtensionStateRunning, Metrics: []defs.ExtensionMetric{
				{Label: "Cameras watched", Value: "0"},
				{Label: "In view now", Value: "0"},
				{Label: "Speed", Value: "Not measured yet"},
			}},
		},
		{
			"cannot keep up",
			detect.Status{State: detect.StateRunning, Cameras: 16, PictureMS: 480, Behind: true},
			defs.ExtensionStatus{
				State:  defs.ExtensionStateRunning,
				Detail: "This recorder's processor cannot keep up with every camera, so some pictures are skipped.",
				Metrics: []defs.ExtensionMetric{
					{Label: "Cameras watched", Value: "16"},
					{Label: "In view now", Value: "0"},
					{Label: "Speed", Value: "480 ms a picture"},
				},
			},
		},
		{
			"downloading",
			detect.Status{
				State: detect.StateSettingUp, Detail: "Getting what detection needs.",
				Downloading: true, DoneBytes: 12_300_000, TotalBytes: 33_644_090,
			},
			defs.ExtensionStatus{
				State:  defs.ExtensionStateNeedsSetup,
				Detail: "Downloading what detection needs (12 of 34 MB).",
			},
		},
		{
			"starting the worker",
			detect.Status{State: detect.StateSettingUp, Detail: "Starting the detection worker."},
			defs.ExtensionStatus{State: defs.ExtensionStateNeedsSetup, Detail: "Starting the detection worker."},
		},
		{
			"the worker keeps stopping",
			detect.Status{State: detect.StateError, Detail: "The detection worker keeps stopping: it ended (exit status 2)"},
			defs.ExtensionStatus{
				State:  defs.ExtensionStateError,
				Detail: "The detection worker keeps stopping: it ended (exit status 2)",
			},
		},
		{
			"the service says it is off though the card is on",
			detect.Status{State: detect.StateOff},
			defs.ExtensionStatus{State: defs.ExtensionStateError, Detail: "The detection service is not running."},
		},
	} {
		env.det.set(tc.in)
		require.Equal(t, tc.want, env.card(t).Status, tc.name)
	}
}

// The model routes refuse to remove what the real card is using while
// it is on.
func TestModelDeleteRefusedWhileTheRealCardIsOn(t *testing.T) {
	env := newLocalDetectionEnv(t, true)
	status, _ := env.do(t, http.MethodPost, "/v1/models/"+testModelRuntime+"/install", nil)
	require.Equal(t, http.StatusAccepted, status)
	env.waitState(t, testModelRuntime, defs.ModelStateInstalled)

	require.False(t, env.api.modelInUse(context.Background(), testModelRuntime), "the card is off")
	status, _ = env.turn(t, true)
	require.Equal(t, http.StatusOK, status)
	require.True(t, env.api.modelInUse(context.Background(), testModelRuntime))
	require.False(t, env.api.modelInUse(context.Background(), testModelVoice), "the voice is not detection's")

	status, body := env.do(t, http.MethodDelete, "/v1/models/"+testModelRuntime, nil)
	require.Equal(t, http.StatusConflict, status)
	require.Equal(t, "Local detection is using this. Switch it off first.", apiErrorText(t, body))
	_, ok := env.api.Models.Path(testModelRuntime)
	require.True(t, ok, "it is still installed")

	status, _ = env.turn(t, false)
	require.Equal(t, http.StatusOK, status)
	status, _ = env.do(t, http.MethodDelete, "/v1/models/"+testModelRuntime, nil)
	require.Equal(t, http.StatusNoContent, status)
}

// The constructor core uses keeps a real service.
func TestNewLocalDetectionExtensionKeepsTheService(t *testing.T) {
	env := newModelsTestEnv(t, true)
	card := NewLocalDetectionExtension(env.api, detect.New(detect.Deps{}))
	require.NotNil(t, card.svc)
	require.True(t, card.Requirements(context.Background())[1].Met)
	require.Equal(t, "local_detection", card.Info().ID)
	// Off: the service says so, and the card would not be asked.
	require.NoError(t, card.Apply(context.Background(), false, nil))
}

// The face finder is the detection service seen through the memory's
// own interface. A recorder without a detection service has none; one
// whose detection is off says so and finds nothing.
func TestNewFaceFinder(t *testing.T) {
	require.Nil(t, NewFaceFinder(nil), "no detection service, no face finder")

	finder := NewFaceFinder(detect.New(detect.Deps{}))
	require.NotNil(t, finder)
	st := finder.FaceStatus()
	require.Equal(t, defs.AIFaceDetectionOff, st.State)
	require.NotEmpty(t, st.Detail)
	require.Empty(t, st.Model)
	faces, err := finder.Faces(context.Background(), []byte{0xFF, 0xD8, 0xFF}, nil)
	require.ErrorIs(t, err, detect.ErrFacesUnavailable)
	require.Empty(t, faces)

	// The states have the same names on both sides.
	require.Equal(t, detect.FaceStateReady, defs.AIFaceReady)
	require.Equal(t, detect.FaceStateNotInstalled, defs.AIFaceNotInstalled)
	require.Equal(t, detect.FaceStateDetectionOff, defs.AIFaceDetectionOff)
	require.Equal(t, detect.FaceStateStarting, defs.AIFaceStarting)
	require.Equal(t, detect.FaceStateError, defs.AIFaceError)

	// With it wired and nothing enrolled, the API reports that state.
	a := &API{Faces: finder}
	require.Equal(t, defs.AIFaceDetectionOff, a.faceStatus().State)
	require.False(t, a.facesWanted(context.Background()))
}
