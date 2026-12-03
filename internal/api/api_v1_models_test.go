package api //nolint:revive

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/extensions"
	"github.com/bluenviron/mediamtx/internal/modellib"
	"github.com/bluenviron/mediamtx/internal/rbac"
	"github.com/bluenviron/mediamtx/internal/store"
)

// fakeDetectionExtension stands in for the Local detection card: only
// its id and whether it is on matter to the model library.
type fakeDetectionExtension struct{}

func (fakeDetectionExtension) Info() extensions.Info {
	return extensions.Info{
		ID: defs.ModelUserLocalDetection, Section: defs.ExtensionSectionDetection, Name: "Local detection",
		Summary: "A stand-in.", Schema: json.RawMessage(`{"type":"object","properties":{}}`),
	}
}
func (fakeDetectionExtension) Requirements(context.Context) []defs.ExtensionRequirement { return nil }
func (fakeDetectionExtension) Apply(context.Context, bool, map[string]any) error        { return nil }
func (fakeDetectionExtension) Status(context.Context) defs.ExtensionStatus {
	return defs.ExtensionStatus{}
}

// modelsTestEnv is the three model routes over a library whose catalog
// points at a local test server.
type modelsTestEnv struct {
	api  *API
	srv  *httptest.Server
	role rbac.Role
	// anonymous, when set, leaves the request without a signed-in
	// person.
	anonymous bool

	mu      sync.Mutex
	hold    chan struct{} // when set, downloads wait for it
	fetches int
}

const (
	testModelRuntime = modellib.IDOnnxRuntime // used by local detection
	testModelVoice   = modellib.IDVoice       // used when the assistant speaks
	testModelBroken  = "broken"               // its download answers 404
	testModelArmOnly = "arm-only"             // no build for the test's platform
)

func newModelsTestEnv(t *testing.T, withLibrary bool) *modelsTestEnv {
	t.Helper()
	gin.SetMode(gin.TestMode)
	defaultAuditBuffer().Clear()
	defaultAuditChain().resetForTests()
	t.Cleanup(func() { defaultAuditChain().resetForTests() })

	env := &modelsTestEnv{role: rbac.RoleAdmin}
	body := []byte("the bytes of a model")
	sum := sha256.Sum256(body)
	files := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		env.mu.Lock()
		hold := env.hold
		env.fetches++
		env.mu.Unlock()
		if r.URL.Path == "/missing" {
			http.NotFound(w, r)
			return
		}
		if hold != nil {
			select {
			case <-hold:
			case <-r.Context().Done():
				return
			}
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(files.Close)

	file := func(path string) modellib.File {
		return modellib.File{
			URL: files.URL + path, SHA256: hex.EncodeToString(sum[:]), Size: int64(len(body)), As: "model.bin",
		}
	}
	entry := func(id, name string, kind defs.ModelKind, key, path string) modellib.Entry {
		return modellib.Entry{
			ID: id, Kind: kind, Name: name, Summary: "For tests.", Version: "1.0",
			Source: "https://example.test/" + id, License: "MIT",
			Files: map[string]modellib.File{key: file(path)},
		}
	}

	a := newTestAPI(t, t.TempDir())
	st, err := store.Open(":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { st.Close() })
	a.Store = st
	a.Extensions = extensions.NewRegistry(ExtensionStore{Repo: st.Extensions})
	if withLibrary {
		lib, err := modellib.New(modellib.Options{
			Dir:      filepath.Join(t.TempDir(), "models"),
			Platform: "linux/amd64",
			Catalog: []modellib.Entry{
				entry(testModelRuntime, "Test runtime", defs.ModelKindRuntime, modellib.PlatformAny, "/runtime"),
				entry(testModelVoice, "Test voice", defs.ModelKindVoice, modellib.PlatformAny, "/voice"),
				entry(testModelBroken, "Broken", defs.ModelKindDetector, modellib.PlatformAny, "/missing"),
				entry(testModelArmOnly, "Arm only", defs.ModelKindRuntime, "linux/arm64", "/arm"),
			},
		})
		require.NoError(t, err)
		t.Cleanup(lib.Close)
		a.Models = lib
	}
	env.api = a

	r := gin.New()
	r.Use(func(c *gin.Context) {
		if env.anonymous {
			return
		}
		c.Set(rbac.ClaimsContextKey, rbac.Claims{UserID: "user-1", Username: "ethan", Role: env.role})
		setPrincipalOnContext(c, &Principal{Sub: "user-1", PrincipalKind: defs.AuditActorKindLocalUser})
	})
	g := r.Group("/v1")
	a.registerV1Models(g)
	a.registerV1Extensions(g)
	env.srv = httptest.NewServer(r)
	t.Cleanup(env.srv.Close)
	return env
}

func (e *modelsTestEnv) do(t *testing.T, method, path string, body any) (int, []byte) {
	t.Helper()
	var rd bytes.Buffer
	if body != nil {
		require.NoError(t, json.NewEncoder(&rd).Encode(body))
	}
	req, err := http.NewRequest(method, e.srv.URL+path, &rd)
	require.NoError(t, err)
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer res.Body.Close()
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(res.Body)
	return res.StatusCode, buf.Bytes()
}

func (e *modelsTestEnv) list(t *testing.T) map[string]defs.Model {
	t.Helper()
	status, body := e.do(t, http.MethodGet, "/v1/models", nil)
	require.Equal(t, http.StatusOK, status, string(body))
	var out defs.ModelList
	require.NoError(t, json.Unmarshal(body, &out))
	byID := map[string]defs.Model{}
	for _, m := range out.Items {
		byID[m.ID] = m
	}
	return byID
}

func (e *modelsTestEnv) waitState(t *testing.T, id string, want defs.ModelState) defs.Model {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		m := e.list(t)[id]
		if m.State == want {
			return m
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s is %s, not %s", id, m.State, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// waitModelAudit returns the audit entries of an action once there is
// one. A listing can show the new state a moment before the entry is
// written.
func waitModelAudit(t *testing.T, action string) []defs.AuditLogEntry {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if got := auditActions(t)[action]; len(got) > 0 || time.Now().After(deadline) {
			return got
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func apiErrorText(t *testing.T, body []byte) string {
	t.Helper()
	var e defs.APIError
	require.NoError(t, json.Unmarshal(body, &e), string(body))
	return e.Error
}

func TestModelsList(t *testing.T) {
	env := newModelsTestEnv(t, true)
	status, body := env.do(t, http.MethodGet, "/v1/models", nil)
	require.Equal(t, http.StatusOK, status)

	var out defs.ModelList
	require.NoError(t, json.Unmarshal(body, &out))
	require.Len(t, out.Items, 4)
	var ids []string
	for _, m := range out.Items {
		ids = append(ids, m.ID)
	}
	require.Equal(t, []string{testModelRuntime, testModelVoice, testModelBroken, testModelArmOnly}, ids,
		"in catalog order")

	rt := out.Items[0]
	require.Equal(t, defs.ModelKindRuntime, rt.Kind)
	require.Equal(t, "Test runtime", rt.Name)
	require.Equal(t, "1.0", rt.Version)
	require.Equal(t, "https://example.test/"+testModelRuntime, rt.Source)
	require.Equal(t, "MIT", rt.License)
	require.True(t, rt.Supported)
	require.Len(t, rt.SHA256, 64)
	require.Positive(t, rt.SizeBytes)
	require.Equal(t, defs.ModelStateAvailable, rt.State)
	require.Equal(t, []string{defs.ModelUserLocalDetection, defs.ModelUserConversation}, rt.UsedBy)
	require.Equal(t, []string{defs.ModelUserSpeak, defs.ModelUserConversation}, out.Items[1].UsedBy)

	arm := out.Items[3]
	require.False(t, arm.Supported)
	require.Empty(t, arm.SHA256)

	// used_by is a list on the wire even when nothing uses the model.
	var raw struct {
		Items []map[string]json.RawMessage `json:"items"`
	}
	require.NoError(t, json.Unmarshal(body, &raw))
	require.JSONEq(t, `[]`, string(raw.Items[2]["used_by"]))
	require.NotContains(t, raw.Items[0], "done_bytes")
	require.NotContains(t, raw.Items[0], "error")
	require.NotContains(t, raw.Items[0], "installed_at")
}

func TestModelsFixedUsers(t *testing.T) {
	require.Equal(t, map[string][]string{
		modellib.IDOnnxRuntime:  {defs.ModelUserLocalDetection, defs.ModelUserConversation},
		modellib.IDDetector:     {defs.ModelUserLocalDetection},
		modellib.IDSpeechEngine: {defs.ModelUserSpeak, defs.ModelUserConversation},
		modellib.IDVoice:        {defs.ModelUserSpeak, defs.ModelUserConversation},
		modellib.IDFace:         {defs.ModelUserFaceRecognition},
		modellib.IDSpeech:       {defs.ModelUserConversation},
	}, modelUsers)
	for _, e := range modellib.Builtin() {
		require.NotEmpty(t, modelUsers[e.ID], "%s has no user", e.ID)
	}
}

// The face model is listed as used by face recognition, and it can
// always be removed: removing it is how face recognition is turned off,
// also while local detection is on.
func TestModelsListShowsTheFaceModelUsedByFaceRecognition(t *testing.T) {
	env := newModelsTestEnv(t, false)
	a := env.api
	lib, err := modellib.New(modellib.Options{Dir: filepath.Join(t.TempDir(), "models"), Platform: "linux/amd64"})
	require.NoError(t, err)
	t.Cleanup(lib.Close)
	a.mutex.Lock()
	a.Models = lib
	a.mutex.Unlock()

	status, body := env.do(t, http.MethodGet, "/v1/models", nil)
	require.Equal(t, http.StatusOK, status, string(body))
	var out defs.ModelList
	require.NoError(t, json.Unmarshal(body, &out))
	var face *defs.Model
	for i := range out.Items {
		if out.Items[i].ID == modellib.IDFace {
			face = &out.Items[i]
		}
	}
	require.NotNil(t, face, "the face model is in the list")
	require.Equal(t, defs.ModelKindFace, face.Kind)
	require.Equal(t, []string{defs.ModelUserFaceRecognition}, face.UsedBy)
	require.Equal(t, defs.ModelStateAvailable, face.State, "nothing is downloaded until someone installs it")

	require.NoError(t, a.Extensions.Register(fakeDetectionExtension{}))
	on := true
	_, _, err = a.Extensions.Update(context.Background(), defs.ModelUserLocalDetection, defs.ExtensionUpdate{Enabled: &on})
	require.NoError(t, err)
	require.True(t, a.modelInUse(context.Background(), modellib.IDDetector))
	require.False(t, a.modelInUse(context.Background(), modellib.IDFace), "removing the face model is never refused")
}

func TestModelInstallThenListShowsInstalled(t *testing.T) {
	env := newModelsTestEnv(t, true)
	hold := make(chan struct{})
	env.mu.Lock()
	env.hold = hold
	env.mu.Unlock()

	status, body := env.do(t, http.MethodPost, "/v1/models/"+testModelRuntime+"/install", nil)
	require.Equal(t, http.StatusAccepted, status, string(body))
	var m defs.Model
	require.NoError(t, json.Unmarshal(body, &m))
	require.Equal(t, testModelRuntime, m.ID)
	require.Equal(t, defs.ModelStateInstalling, m.State)
	require.Equal(t, m.SizeBytes, m.TotalBytes)
	require.Equal(t, []string{defs.ModelUserLocalDetection, defs.ModelUserConversation}, m.UsedBy)

	// Asked again while it downloads: still one download.
	status, _ = env.do(t, http.MethodPost, "/v1/models/"+testModelRuntime+"/install", nil)
	require.Equal(t, http.StatusAccepted, status)
	require.Equal(t, defs.ModelStateInstalling, env.list(t)[testModelRuntime].State)

	// Removing it now is refused.
	status, body = env.do(t, http.MethodDelete, "/v1/models/"+testModelRuntime, nil)
	require.Equal(t, http.StatusConflict, status)
	require.Equal(t, "It is still downloading.", apiErrorText(t, body))

	close(hold)
	got := env.waitState(t, testModelRuntime, defs.ModelStateInstalled)
	require.NotNil(t, got.InstalledAt)
	require.Zero(t, got.TotalBytes)
	env.mu.Lock()
	require.Equal(t, 1, env.fetches)
	env.mu.Unlock()

	// Already installed: 200, and nothing is fetched.
	status, body = env.do(t, http.MethodPost, "/v1/models/"+testModelRuntime+"/install", nil)
	require.Equal(t, http.StatusOK, status, string(body))
	require.NoError(t, json.Unmarshal(body, &m))
	require.Equal(t, defs.ModelStateInstalled, m.State)
	env.mu.Lock()
	require.Equal(t, 1, env.fetches)
	env.mu.Unlock()

	installed := waitModelAudit(t, auditActionModelInstalled)
	require.Len(t, installed, 1, "one entry for one install, however often it was asked for")
	e := installed[0]
	require.Equal(t, defs.AuditOutcomeSuccess, e.Outcome)
	require.Equal(t, defs.AuditActorKindLocalUser, e.ActorKind)
	require.Equal(t, "user-1", e.ActorID)
	require.Equal(t, "model", e.ResourceKind)
	require.Equal(t, testModelRuntime, e.ResourceID)
	require.NotEmpty(t, e.SourceIP)
	require.Equal(t, map[string]string{
		"model":   testModelRuntime,
		"version": "1.0",
		"source":  "https://example.test/" + testModelRuntime,
		"sha256":  got.SHA256,
		"bytes":   strconv.FormatInt(got.SizeBytes, 10),
	}, e.Attributes)
}

func TestModelInstallFailureIsShownAndAudited(t *testing.T) {
	env := newModelsTestEnv(t, true)
	status, _ := env.do(t, http.MethodPost, "/v1/models/"+testModelBroken+"/install", nil)
	require.Equal(t, http.StatusAccepted, status)
	m := env.waitState(t, testModelBroken, defs.ModelStateFailed)
	require.Contains(t, m.Error, "the server answered 404")

	failed := waitModelAudit(t, auditActionModelInstalled)
	require.Len(t, failed, 1)
	require.Equal(t, defs.AuditOutcomeFailure, failed[0].Outcome)
	require.Equal(t, "user-1", failed[0].ActorID)
	require.Equal(t, m.Error, failed[0].Attributes["error"])
	require.NotContains(t, failed[0].Attributes, "for")
}

func TestModelInstallByAFeatureIsAuditedWithItsActor(t *testing.T) {
	env := newModelsTestEnv(t, true)
	// What the detection card does, and what the speak tool does: they
	// go to the library directly, and the hook the API set records it.
	_, err := env.api.Models.Ensure(context.Background(), testModelRuntime, modellib.Actor{
		Kind: defs.AuditActorKindSystem, ID: "recorder", For: defs.ModelUserLocalDetection,
	})
	require.NoError(t, err)
	_, err = env.api.Models.Ensure(context.Background(), testModelVoice, modellib.Actor{
		Kind: defs.AuditActorKindAI, ID: "ai:assistant", For: defs.ModelUserSpeak, CorrelationID: "conv-7",
	})
	require.NoError(t, err)

	installed := auditActions(t)[auditActionModelInstalled]
	require.Len(t, installed, 2)
	byModel := map[string]defs.AuditLogEntry{}
	for _, e := range installed {
		byModel[e.ResourceID] = e
	}
	det := byModel[testModelRuntime]
	require.Equal(t, defs.AuditActorKindSystem, det.ActorKind)
	require.Equal(t, "recorder", det.ActorID)
	require.Equal(t, defs.ModelUserLocalDetection, det.Attributes["for"])
	require.Equal(t, defs.AuditOutcomeSuccess, det.Outcome)

	voice := byModel[testModelVoice]
	require.Equal(t, defs.AuditActorKindAI, voice.ActorKind)
	require.Equal(t, "ai:assistant", voice.ActorID)
	require.Equal(t, defs.ModelUserSpeak, voice.Attributes["for"])
	require.Equal(t, "conv-7", voice.CorrelationID)
}

func TestModelUnknownAndUnsupported(t *testing.T) {
	env := newModelsTestEnv(t, true)
	status, body := env.do(t, http.MethodPost, "/v1/models/nope/install", nil)
	require.Equal(t, http.StatusNotFound, status)
	require.Equal(t, "there is no such model", apiErrorText(t, body))
	status, _ = env.do(t, http.MethodDelete, "/v1/models/nope", nil)
	require.Equal(t, http.StatusNotFound, status)

	status, body = env.do(t, http.MethodPost, "/v1/models/"+testModelArmOnly+"/install", nil)
	require.Equal(t, http.StatusConflict, status)
	require.Equal(t, "There is no build of this for this recorder's processor.", apiErrorText(t, body))
	require.Equal(t, defs.ModelStateAvailable, env.list(t)[testModelArmOnly].State)
	require.Empty(t, auditActions(t)[auditActionModelInstalled])
}

func TestModelDelete(t *testing.T) {
	env := newModelsTestEnv(t, true)
	_, err := env.api.Models.Ensure(context.Background(), testModelVoice, modellib.Actor{ID: "setup"})
	require.NoError(t, err)
	defaultAuditBuffer().Clear()
	defaultAuditChain().resetForTests()

	status, body := env.do(t, http.MethodDelete, "/v1/models/"+testModelVoice, nil)
	require.Equal(t, http.StatusNoContent, status, string(body))
	require.Empty(t, body)
	m := env.list(t)[testModelVoice]
	require.Equal(t, defs.ModelStateAvailable, m.State)
	require.Nil(t, m.InstalledAt)
	_, ok := env.api.Models.Path(testModelVoice)
	require.False(t, ok)

	removed := auditActions(t)[auditActionModelRemoved]
	require.Len(t, removed, 1)
	e := removed[0]
	require.Equal(t, defs.AuditOutcomeSuccess, e.Outcome)
	require.Equal(t, defs.AuditActorKindLocalUser, e.ActorKind)
	require.Equal(t, "user-1", e.ActorID)
	require.Equal(t, "model", e.ResourceKind)
	require.Equal(t, testModelVoice, e.ResourceID)
	require.Equal(t, testModelVoice, e.Attributes["model"])
	require.Equal(t, "1.0", e.Attributes["version"])
	require.Equal(t, m.SHA256, e.Attributes["sha256"])

	// Not installed: still 204, and nothing more in the log.
	status, _ = env.do(t, http.MethodDelete, "/v1/models/"+testModelVoice, nil)
	require.Equal(t, http.StatusNoContent, status)
	require.Len(t, auditActions(t)[auditActionModelRemoved], 1)
}

func TestModelDeleteRefusedWhileLocalDetectionIsOn(t *testing.T) {
	env := newModelsTestEnv(t, true)
	for _, id := range []string{testModelRuntime, testModelVoice} {
		_, err := env.api.Models.Ensure(context.Background(), id, modellib.Actor{ID: "setup"})
		require.NoError(t, err)
	}

	// The card is not registered: it counts as off.
	require.False(t, env.api.modelInUse(context.Background(), testModelRuntime))

	require.NoError(t, env.api.Extensions.Register(fakeDetectionExtension{}))
	on, off := true, false
	status, body := env.do(t, http.MethodPatch, "/v1/extensions/"+defs.ModelUserLocalDetection,
		defs.ExtensionUpdate{Enabled: &on})
	require.Equal(t, http.StatusOK, status, string(body))

	status, body = env.do(t, http.MethodDelete, "/v1/models/"+testModelRuntime, nil)
	require.Equal(t, http.StatusConflict, status)
	require.Equal(t, "Local detection is using this. Switch it off first.", apiErrorText(t, body))
	_, ok := env.api.Models.Path(testModelRuntime)
	require.True(t, ok, "it is still installed")
	require.Empty(t, auditActions(t)[auditActionModelRemoved])

	// The voice is not local detection's: it can go at any time.
	status, _ = env.do(t, http.MethodDelete, "/v1/models/"+testModelVoice, nil)
	require.Equal(t, http.StatusNoContent, status)

	status, _ = env.do(t, http.MethodPatch, "/v1/extensions/"+defs.ModelUserLocalDetection,
		defs.ExtensionUpdate{Enabled: &off})
	require.Equal(t, http.StatusOK, status)
	status, _ = env.do(t, http.MethodDelete, "/v1/models/"+testModelRuntime, nil)
	require.Equal(t, http.StatusNoContent, status)
	_, ok = env.api.Models.Path(testModelRuntime)
	require.False(t, ok)
}

func TestModelsPermissions(t *testing.T) {
	env := newModelsTestEnv(t, true)
	_, err := env.api.Models.Ensure(context.Background(), testModelVoice, modellib.Actor{ID: "setup"})
	require.NoError(t, err)

	for _, role := range []rbac.Role{rbac.RoleViewer, rbac.RoleOperator} {
		env.role = role
		wantList := http.StatusForbidden
		if rbac.HasPermission(role, rbac.PermSystemSettingsRead) {
			wantList = http.StatusOK
		}
		status, _ := env.do(t, http.MethodGet, "/v1/models", nil)
		require.Equal(t, wantList, status, "%s list", role)
		status, _ = env.do(t, http.MethodPost, "/v1/models/"+testModelRuntime+"/install", nil)
		require.Equal(t, http.StatusForbidden, status, "%s install", role)
		status, _ = env.do(t, http.MethodDelete, "/v1/models/"+testModelVoice, nil)
		require.Equal(t, http.StatusForbidden, status, "%s delete", role)
	}

	env.anonymous = true
	for _, req := range [][2]string{
		{http.MethodGet, "/v1/models"},
		{http.MethodPost, "/v1/models/" + testModelRuntime + "/install"},
		{http.MethodDelete, "/v1/models/" + testModelVoice},
	} {
		status, _ := env.do(t, req[0], req[1], nil)
		require.Equal(t, http.StatusUnauthorized, status, "%s %s", req[0], req[1])
	}

	// Nothing happened in all of that.
	env.anonymous, env.role = false, rbac.RoleAdmin
	models := env.list(t)
	require.Equal(t, defs.ModelStateAvailable, models[testModelRuntime].State)
	require.Equal(t, defs.ModelStateInstalled, models[testModelVoice].State)
	env.mu.Lock()
	require.Equal(t, 1, env.fetches, "only the setup download")
	env.mu.Unlock()
}

func TestModelsWithoutALibrary(t *testing.T) {
	env := newModelsTestEnv(t, false)
	for _, req := range [][2]string{
		{http.MethodGet, "/v1/models"},
		{http.MethodPost, "/v1/models/" + testModelRuntime + "/install"},
		{http.MethodDelete, "/v1/models/" + testModelRuntime},
	} {
		status, body := env.do(t, req[0], req[1], nil)
		require.Equal(t, http.StatusServiceUnavailable, status, "%s %s", req[0], req[1])
		require.Equal(t, "the model library is not available: the recorder has no data directory",
			apiErrorText(t, body))
	}
}

// An install a feature starts while the recorder is still starting,
// before the routes are registered, is recorded: the hook is set where
// the library is handed to the API.
func TestModelInstallBeforeRoutesIsAudited(t *testing.T) {
	env := newModelsTestEnv(t, false)
	files := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(files.Close)
	lib, err := modellib.New(modellib.Options{
		Dir:      filepath.Join(t.TempDir(), "models"),
		Platform: "linux/amd64",
		Catalog: []modellib.Entry{{
			ID: testModelRuntime, Kind: defs.ModelKindRuntime, Name: "Test runtime", Summary: "For tests.",
			Version: "1.0", Source: "https://example.test/runtime", License: "MIT",
			Files: map[string]modellib.File{modellib.PlatformAny: {
				URL: files.URL + "/missing", SHA256: strconv.Itoa(0), Size: 1, As: "model.bin",
			}},
		}},
	})
	require.NoError(t, err)
	t.Cleanup(lib.Close)

	// What core does, and nothing else: no route has been registered
	// with this library.
	env.api.SetModels(lib)
	_, err = lib.Ensure(context.Background(), testModelRuntime, modellib.Actor{
		Kind: defs.AuditActorKindSystem, ID: "recorder", For: defs.ModelUserLocalDetection,
	})
	require.Error(t, err)

	failed := waitModelAudit(t, auditActionModelInstalled)
	require.Len(t, failed, 1)
	require.Equal(t, defs.AuditOutcomeFailure, failed[0].Outcome)
	require.Equal(t, defs.AuditActorKindSystem, failed[0].ActorKind)
	require.Equal(t, defs.ModelUserLocalDetection, failed[0].Attributes["for"])
}

// Installing the speech model is what switches conversations at the
// doorbell on, so asking for it also asks for the three other things a
// conversation needs. Installing anything else asks for nothing more.
func TestInstallingTheSpeechModelAsksForTheRestOfAConversation(t *testing.T) {
	if !modellib.Supported() {
		t.Skip("there is no speech engine for this processor")
	}
	env := newModelsTestEnv(t, true)
	env.api.SetModels(voiceLibrary(t, env.api))

	list := env.list(t)
	require.Len(t, list, 4)
	for _, m := range list {
		require.Equal(t, defs.ModelStateAvailable, m.State, m.ID)
	}
	require.Equal(t, defs.ModelKindSpeech, list[modellib.IDSpeech].Kind)
	require.Equal(t, []string{defs.ModelUserConversation}, list[modellib.IDSpeech].UsedBy)
	require.Equal(t, []string{defs.ModelUserLocalDetection, defs.ModelUserConversation}, list[modellib.IDOnnxRuntime].UsedBy)
	require.Equal(t, []string{defs.ModelUserSpeak, defs.ModelUserConversation}, list[modellib.IDSpeechEngine].UsedBy)
	require.Equal(t, []string{defs.ModelUserSpeak, defs.ModelUserConversation}, list[modellib.IDVoice].UsedBy)

	// The voice alone: nothing else is asked for.
	status, body := env.do(t, http.MethodPost, "/v1/models/"+modellib.IDVoice+"/install", nil)
	require.Contains(t, []int{http.StatusOK, http.StatusAccepted}, status, string(body))
	env.waitState(t, modellib.IDVoice, defs.ModelStateInstalled)
	for _, id := range []string{modellib.IDSpeech, modellib.IDOnnxRuntime, modellib.IDSpeechEngine} {
		require.Equal(t, defs.ModelStateAvailable, env.list(t)[id].State, id)
	}

	// The speech model: the runtime and the speech engine come with it.
	status, body = env.do(t, http.MethodPost, "/v1/models/"+modellib.IDSpeech+"/install", nil)
	require.Contains(t, []int{http.StatusOK, http.StatusAccepted}, status, string(body))
	var m defs.Model
	require.NoError(t, json.Unmarshal(body, &m))
	require.Equal(t, modellib.IDSpeech, m.ID)
	require.Equal(t, []string{defs.ModelUserConversation}, m.UsedBy)
	for _, id := range []string{modellib.IDSpeech, modellib.IDOnnxRuntime, modellib.IDSpeechEngine, modellib.IDVoice} {
		env.waitState(t, id, defs.ModelStateInstalled)
	}

	// The audit log says who asked and, for what came along, what for.
	var installed []defs.AuditLogEntry
	deadline := time.Now().Add(10 * time.Second)
	for {
		installed = auditActions(t)[auditActionModelInstalled]
		if len(installed) >= 4 || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	require.Len(t, installed, 4)
	why := map[string]string{}
	for _, e := range installed {
		require.Equal(t, "user-1", e.ActorID, e.ResourceID)
		why[e.ResourceID] = e.Attributes["for"]
	}
	require.Equal(t, map[string]string{
		modellib.IDVoice: "", modellib.IDSpeech: "",
		modellib.IDOnnxRuntime: defs.ModelUserConversation, modellib.IDSpeechEngine: defs.ModelUserConversation,
	}, why)

	// Removing the speech model is how conversations are switched off,
	// and is never refused.
	require.False(t, env.api.modelInUse(context.Background(), modellib.IDSpeech))
	status, body = env.do(t, http.MethodDelete, "/v1/models/"+modellib.IDSpeech, nil)
	require.Equal(t, http.StatusNoContent, status, string(body))
	require.Equal(t, defs.ModelStateAvailable, env.list(t)[modellib.IDSpeech].State)

	// A request that fails asks for nothing.
	status, _ = env.do(t, http.MethodPost, "/v1/models/nothing-like-it/install", nil)
	require.Equal(t, http.StatusNotFound, status)
}
