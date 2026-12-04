// Tests of the guard tools. Cameras are fakes: a recording PTZ client
// (NewPTZClientFn), a recording output driver (API.Vendors) and a
// capture function (SetSnapshotCapture). Nothing here reaches a camera
// or a model provider.
package api //nolint:revive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/ai"
	"github.com/bluenviron/mediamtx/internal/cameras"
	"github.com/bluenviron/mediamtx/internal/camvendor"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/frames"
	"github.com/bluenviron/mediamtx/internal/onvif"
	"github.com/bluenviron/mediamtx/internal/rbac"
	"github.com/bluenviron/mediamtx/internal/store"
)

// guardPTZ is a camera's PTZ service: it records what it is told and
// keeps presets like a camera does.
type guardPTZ struct {
	mu      sync.Mutex
	calls   []string
	presets []onvif.PTZPreset
	// fail makes the named call ("move", "stop", "home", "goto",
	// "presets", "set") return an error that is no answer: the camera
	// may or may not have done it. refuse makes it answer with a fault:
	// it did not do it.
	fail   map[string]bool
	refuse map[string]bool
	// limits are the time limits timed moves gave the camera.
	limits []time.Duration
	// stopCtxErr is the state of the context Stop was last given.
	stopCtxErr error
	stops      int
}

func (p *guardPTZ) note(call, what string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, what)
	if p.refuse[call] {
		return &onvif.SOAPFault{Code: "ter:ActionNotSupported", Reason: "not now"}
	}
	if p.fail[call] {
		return errors.New("the camera did not answer")
	}
	return nil
}

func (p *guardPTZ) seen() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.calls...)
}

func (p *guardPTZ) forget() {
	p.mu.Lock()
	p.calls = nil
	p.mu.Unlock()
}

func (p *guardPTZ) ContinuousMove(_ context.Context, _ string, x, y, z float64) error {
	return p.note("move", fmt.Sprintf("move:%g,%g,%g", x, y, z))
}

func (p *guardPTZ) ContinuousMoveFor(_ context.Context, _ string, x, y, z float64, limit time.Duration) error {
	p.mu.Lock()
	p.limits = append(p.limits, limit)
	p.mu.Unlock()
	return p.note("move", fmt.Sprintf("move:%g,%g,%g", x, y, z))
}

func (p *guardPTZ) Stop(ctx context.Context, _ string) error {
	p.mu.Lock()
	p.stopCtxErr = ctx.Err()
	p.stops++
	p.mu.Unlock()
	return p.note("stop", "stop")
}

func (p *guardPTZ) GotoHome(context.Context, string) error { return p.note("home", "home") }

func (p *guardPTZ) GetPresets(context.Context, string) ([]onvif.PTZPreset, error) {
	if err := p.note("presets", "presets"); err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]onvif.PTZPreset(nil), p.presets...), nil
}

func (p *guardPTZ) GotoPreset(_ context.Context, _, token string) error {
	return p.note("goto", "goto:"+token)
}

func (p *guardPTZ) SetPreset(_ context.Context, _, name string) (string, error) {
	if err := p.note("set", "set:"+name); err != nil {
		return "", err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	token := fmt.Sprintf("P%d", len(p.presets)+1)
	p.presets = append(p.presets, onvif.PTZPreset{Token: token, Name: name})
	return token, nil
}

func (p *guardPTZ) SetPresetAt(_ context.Context, _, token, name string) (string, error) {
	if err := p.note("set", "setat:"+token+":"+name); err != nil {
		return "", err
	}
	return token, nil
}

// guardDriver is a camera driver that has outputs to switch.
type guardDriver struct {
	id string
	// outputs is what each camera has, by camera id; a camera not in
	// it has none.
	mu      sync.Mutex
	outputs map[string][]camvendor.Output
	// hold, when set, makes SetOutput for the camera holdCam wait until
	// it is closed, like a camera that does not answer.
	hold    chan struct{}
	holdCam string
	// cams are the cameras as SetOutput was given them.
	cams []camvendor.Camera
	// probeErr and setErr make the next calls fail; setErrs counts
	// down how many more SetOutput calls fail (-1: all of them).
	probeErr error
	setErr   error
	setErrs  int
	probes   []string
	sets     []string
	// switched is told of every successful switch.
	switched chan string
}

func (d *guardDriver) ID() string                  { return d.id }
func (d *guardDriver) Name() string                { return "Fake " + d.id }
func (d *guardDriver) Matches(string, string) bool { return true }

func (d *guardDriver) ProbeOutputs(_ context.Context, cam camvendor.Camera) ([]camvendor.Output, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.probes = append(d.probes, cam.ID)
	if d.probeErr != nil {
		return nil, d.probeErr
	}
	outs := d.outputs[cam.ID]
	if len(outs) == 0 {
		return nil, camvendor.ErrUnsupported
	}
	return append([]camvendor.Output(nil), outs...), nil
}

func (d *guardDriver) SetOutput(_ context.Context, cam camvendor.Camera, out camvendor.Output, on bool) error {
	d.mu.Lock()
	hold := d.hold
	if cam.ID != d.holdCam {
		hold = nil
	}
	d.mu.Unlock()
	if hold != nil {
		<-hold
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.cams = append(d.cams, cam)
	if d.setErr != nil && d.setErrs != 0 {
		if d.setErrs > 0 {
			d.setErrs--
		}
		d.sets = append(d.sets, fmt.Sprintf("%s:%s:%v:failed", cam.ID, out.Kind, on))
		return d.setErr
	}
	call := fmt.Sprintf("%s:%s:%v", cam.ID, out.Kind, on)
	d.sets = append(d.sets, call)
	if d.switched != nil {
		select {
		case d.switched <- call:
		default:
		}
	}
	return nil
}

func (d *guardDriver) seen() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.sets...)
}

func (d *guardDriver) probed() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.probes...)
}

type guardEnv struct {
	*caseTestEnv
	ptz    *guardPTZ
	driver *guardDriver
	clock  *autoClock
	// waits are the durations timed moves waited for.
	waits []time.Duration
	// ptzCam can pan, tilt and zoom and has a siren and a light;
	// fixedCam has none of that.
	ptzCam, fixedCam string
}

// newGuardEnv builds the assistant's test bench with two cameras: a
// "Gate" camera that can do everything and a "Shed" camera that can
// only be looked at.
func newGuardEnv(t *testing.T) *guardEnv {
	t.Helper()
	freshAuditLog(t)
	env := &guardEnv{
		caseTestEnv: newCaseChatEnv(t),
		ptz:         &guardPTZ{presets: []onvif.PTZPreset{{Token: "P1", Name: "Gate"}, {Token: "P2", Name: "Driveway"}}},
		clock:       &autoClock{t: time.Now().Truncate(time.Second)},
		ptzCam:      "cam-gate", fixedCam: "cam-shed",
	}
	a := env.api
	ctx := context.Background()
	a.CamerasService = cameras.NewService(a.Store, a.Vault, cameras.NewBus(), nil)
	require.NoError(t, a.CamerasService.Insert(ctx, &store.Camera{
		ID: env.ptzCam, Name: "gate", DisplayName: "Gate", SourceType: "rtsp",
		SourceURL: "rtsp://192.0.2.1/s", OnvifXAddr: "http://192.0.2.1/onvif/device_service", Enabled: true,
	}, "admin", "pw"))
	require.NoError(t, a.Store.CameraCapabilities.Upsert(ctx, &store.CameraCapabilities{
		CameraID: env.ptzCam, ProfilesJSON: "[]", SelectedProfileToken: "Profile000", HasPTZ: true,
	}))
	require.NoError(t, a.CamerasService.Insert(ctx, &store.Camera{
		ID: env.fixedCam, Name: "shed", DisplayName: "Shed", SourceType: "rtsp",
		SourceURL: "rtsp://192.0.2.2/s", Enabled: true,
	}, "admin", "pw"))
	require.NoError(t, a.Store.CameraCapabilities.Upsert(ctx, &store.CameraCapabilities{
		CameraID: env.fixedCam, ProfilesJSON: "[]", SelectedProfileToken: "Profile000",
	}))
	a.NewPTZClientFn = func(xaddr, username, password string) PTZController {
		require.Equal(t, "http://192.0.2.1/onvif/device_service", xaddr)
		require.Equal(t, "admin", username)
		require.Equal(t, "pw", password)
		return env.ptz
	}
	env.driver = &guardDriver{id: "fake", outputs: map[string][]camvendor.Output{
		env.ptzCam: {{Kind: camvendor.OutputSiren, Via: "fake"}, {Kind: camvendor.OutputLight, Via: "fake"}},
	}}
	a.Vendors = camvendor.NewRegistry(nil, env.driver)

	g := a.guard()
	g.mu.Lock()
	g.now = env.clock.Now
	g.after = func(d time.Duration) <-chan time.Time {
		env.waits = append(env.waits, d)
		ch := make(chan time.Time, 1)
		ch <- time.Time{}
		return ch
	}
	g.mu.Unlock()
	t.Cleanup(func() {
		guardStatesMu.Lock()
		delete(guardStates, a)
		guardStatesMu.Unlock()
	})
	return env
}

// box is a toolbox as a conversation or a job would have it.
func (e *guardEnv) box(role rbac.Role, onBehalfOf, correlationID string) *aiToolbox {
	return &aiToolbox{
		api: e.api, role: role, actorID: "copilot:claude-opus-5-5", onBehalfOf: onBehalfOf, correlationID: correlationID,
	}
}

func guardCall(box *aiToolbox, name string, in map[string]any) ai.ToolResult {
	return box.Call(context.Background(), ai.ToolCall{ID: "t1", Name: name, Input: toolInput(in)})
}

func guardJSON(t *testing.T, res ai.ToolResult) map[string]any {
	t.Helper()
	var out map[string]any
	require.NoError(t, json.Unmarshal([]byte(res.Text), &out), res.Text)
	return out
}

func (e *guardEnv) action(t *testing.T, camera, kind string) *store.CameraGuardAction {
	t.Helper()
	row, err := e.api.Store.CameraCapabilities.GetGuardAction(context.Background(), camera, kind)
	require.NoError(t, err)
	return row
}

func guardDetailOf(t *testing.T, row *store.CameraGuardAction) guardActionDetail {
	t.Helper()
	require.NotNil(t, row)
	var d guardActionDetail
	require.NoError(t, json.Unmarshal([]byte(row.DetailJSON), &d))
	return d
}

// one returns the single audit entry of an action under a correlation id.
func oneAudit(t *testing.T, correlationID, action string) defs.AuditLogEntry {
	t.Helper()
	list := taskAudit(t, correlationID)[action]
	require.Len(t, list, 1, "audit entries of %s", action)
	return list[0]
}

// The guard tools stand together in every list, and in the plain chat
// only the three tools about models follow them. There
// were five until talk_with joined them, right after speak.
func TestGuardToolsAreTheLastFiveTools(t *testing.T) {
	require.Equal(t, []string{"look_live", "move_camera", "sound_siren", "set_light", "speak", "talk_with"}, toolNames(aiToolDefsOf(guardTools, rbac.RoleAdmin)))
	all := toolNames(aiToolDefs(rbac.RoleAdmin))
	require.Equal(t, []string{"list_models", "install_model", "remove_model", "get_camera_settings", "set_camera_settings", "get_retention", "set_retention"}, all[len(all)-7:])
	require.Equal(t, []string{"look_live", "move_camera", "sound_siren", "set_light", "speak", "talk_with"}, all[len(all)-13:len(all)-7])
	// The case chat and the jobs get them through the same list.
	require.Subset(t, toolNames(aiToolDefsOf(caseChatTools, aiServiceRole)), []string{"look_live", "move_camera", "sound_siren", "set_light", "speak", "talk_with"})
	// The read tools were not changed by joining the lists.
	require.Equal(t, "list_cameras", aiTools[0].def.Name)
	// The memory tools, delegate and raise_alert stand between the
	// tools that read and the guard tools.
	require.Len(t, aiTools, len(aiReadTools)+len(memoryTools)+2+len(guardTools)+len(modelTools)+len(settingsTools))
	require.Equal(t, "raise_alert", aiTools[len(aiReadTools)+len(memoryTools)+1].def.Name)
	require.Len(t, aiJobTools, len(aiTools)-len(settingsTools))
	require.Equal(t, "remember", aiTools[len(aiReadTools)].def.Name)
	require.Equal(t, aiDelegateToolName, aiTools[len(aiReadTools)+len(memoryTools)].def.Name)

	// speak and talk_with are the two tools that make a sound with
	// words, and the prompt says how to use them.
	var speaking []string
	for _, name := range all {
		if strings.Contains(name, "speak") || strings.Contains(name, "talk") || strings.Contains(name, "say") {
			speaking = append(speaking, name)
		}
	}
	require.Equal(t, []string{"speak", "talk_with"}, speaking)
	require.Contains(t, aiSystemPrompt, "speak says a short sentence through a camera's loudspeaker")
	require.Contains(t, aiSystemPrompt, "talk_with starts a short spoken conversation with whoever is at a camera")
	require.Contains(t, aiSystemPrompt, "Six act on a camera right now")
	require.NotContains(t, aiSystemPrompt, "cannot speak")
}

func TestGuardToolsFollowThePersonsPermissions(t *testing.T) {
	env := newGuardEnv(t)

	// A viewer may watch live, so may look; the rest is not shown.
	viewer := toolNames(aiToolDefs(rbac.RoleViewer))
	require.Contains(t, viewer, "look_live")
	for _, name := range []string{"move_camera", "sound_siren", "set_light", "speak", "talk_with"} {
		require.NotContains(t, viewer, name)
	}
	// Someone who reads the logs and may not watch gets none.
	for _, name := range toolNames(aiToolDefs(rbac.RoleAudit)) {
		require.NotContains(t, []string{"look_live", "move_camera", "sound_siren", "set_light", "speak", "talk_with"}, name)
	}
	for _, role := range []rbac.Role{rbac.RoleOperator, rbac.RoleAdmin, rbac.RoleOwner} {
		require.Subset(t, toolNames(aiToolDefs(role)), []string{"look_live", "move_camera", "sound_siren", "set_light", "speak", "talk_with"}, role)
	}

	// A model that asks for a tool it was not shown is refused, and
	// nothing reaches the camera.
	box := env.box(rbac.RoleViewer, "user-1", "corr-viewer")
	for name, in := range map[string]map[string]any{
		"move_camera": {"camera": env.ptzCam, "preset": "Gate"},
		"sound_siren": {"camera": env.ptzCam},
		"set_light":   {"camera": env.ptzCam, "on": true},
		"speak":       {"camera": env.ptzCam, "text": "Hello."},
	} {
		res := guardCall(box, name, in)
		require.True(t, res.IsError, name)
		require.Contains(t, res.Text, "not allowed")
	}
	require.Empty(t, env.ptz.seen())
	require.Empty(t, env.driver.seen())
	denied := taskAudit(t, "corr-viewer")[auditActionAIToolCalled]
	require.Len(t, denied, 4)
	for _, e := range denied {
		require.Equal(t, defs.AuditOutcomeDenied, e.Outcome)
	}
}

func TestLookLive(t *testing.T) {
	env := newGuardEnv(t)
	a := env.api
	big, err := frames.JPEG(image.NewRGBA(image.Rect(0, 0, 1920, 1080)), 0)
	require.NoError(t, err)
	var asked []string
	a.SetSnapshotCapture(func(_ context.Context, id string) ([]byte, error) {
		asked = append(asked, id)
		if id == env.fixedCam {
			return nil, errors.New("rtsp://admin:pw@192.0.2.2/s: timeout")
		}
		return big, nil
	})
	box := env.box(rbac.RoleOperator, "user-1", "corr-look")

	res := guardCall(box, "look_live", map[string]any{"camera": env.ptzCam})
	require.False(t, res.IsError, res.Text)
	require.Equal(t, "Looked at Gate live", res.Summary)
	require.Equal(t, 1, res.Frames)
	require.Len(t, res.Images, 1)
	cfg, _, err := image.DecodeConfig(bytes.NewReader(res.Images[0]))
	require.NoError(t, err)
	require.Equal(t, aiFrameWidth, cfg.Width, "scaled to the width the model is shown")
	out := guardJSON(t, res)
	require.Equal(t, env.ptzCam, out["camera"])
	at, err := time.Parse(time.RFC3339, out["at"].(string))
	require.NoError(t, err)
	require.True(t, at.Equal(env.clock.Now()))

	// A failed capture is an error that names the camera and nothing
	// of how the recorder reaches it.
	res = guardCall(box, "look_live", map[string]any{"camera": env.fixedCam})
	require.True(t, res.IsError)
	require.Equal(t, "The recorder could not get a picture from Shed just now.", res.Text)

	// An unknown camera, and no camera.
	res = guardCall(box, "look_live", map[string]any{"camera": "ghost"})
	require.True(t, res.IsError)
	require.Contains(t, res.Text, "no camera with that id")
	res = guardCall(box, "look_live", map[string]any{})
	require.True(t, res.IsError)
	require.Equal(t, []string{env.ptzCam, env.fixedCam}, asked)

	// A picture that is not a picture.
	a.SetSnapshotCapture(func(context.Context, string) ([]byte, error) { return []byte("not a jpeg"), nil })
	res = guardCall(box, "look_live", map[string]any{"camera": env.ptzCam})
	require.True(t, res.IsError)

	// No capture function at all.
	a.SetSnapshotCapture(nil)
	res = guardCall(box, "look_live", map[string]any{"camera": env.ptzCam})
	require.True(t, res.IsError)
	require.Equal(t, "The recorder could not get a picture from Gate just now.", res.Text)

	audit := taskAudit(t, "corr-look")
	calls := audit[auditActionAIToolCalled]
	require.Len(t, calls, 6)
	require.Equal(t, defs.AuditOutcomeSuccess, calls[0].Outcome)
	require.Equal(t, "ok", calls[0].Attributes["result"])
	require.Equal(t, env.ptzCam, calls[0].Attributes["camera"])
	require.Equal(t, "1", calls[0].Attributes["frame_count"])
	require.Equal(t, defs.AuditOutcomeFailure, calls[1].Outcome)
	require.Equal(t, "failed", calls[1].Attributes["result"])
	// Looking is in the viewing log, like a person's.
	viewed := audit[auditActionFramesAccessed]
	require.Len(t, viewed, 1)
	require.Equal(t, defs.AuditActorKindAI, viewed[0].ActorKind)
	require.Equal(t, "ai_live", viewed[0].Attributes["source"])
	require.Equal(t, "user-1", viewed[0].Attributes["on_behalf_of"])
}

func TestMoveCameraInAConversation(t *testing.T) {
	env := newGuardEnv(t)
	box := env.box(rbac.RoleOperator, "user-1", "corr-move")

	// Only the camera: the presets, and nothing moves.
	res := guardCall(box, "move_camera", map[string]any{"camera": env.ptzCam})
	require.False(t, res.IsError, res.Text)
	require.JSONEq(t, `{"camera":"cam-gate","presets":["Gate","Driveway"]}`, res.Text)
	require.Equal(t, "Listed 2 presets of Gate", res.Summary)
	require.Equal(t, []string{"presets"}, env.ptz.seen())
	env.ptz.forget()

	// A preset by name, whatever the case.
	res = guardCall(box, "move_camera", map[string]any{"camera": env.ptzCam, "preset": "driveway"})
	require.False(t, res.IsError, res.Text)
	require.JSONEq(t, `{"camera":"cam-gate","moved":"to preset Driveway"}`, res.Text)
	require.Equal(t, "Moved Gate to preset Driveway", res.Summary)
	require.Equal(t, []string{"presets", "goto:P2"}, env.ptz.seen())
	env.ptz.forget()

	// A preset by token, and home.
	res = guardCall(box, "move_camera", map[string]any{"camera": env.ptzCam, "preset": "P1"})
	require.False(t, res.IsError, res.Text)
	require.Equal(t, "Moved Gate to preset Gate", res.Summary)
	res = guardCall(box, "move_camera", map[string]any{"camera": env.ptzCam, "preset": "Home"})
	require.False(t, res.IsError, res.Text)
	require.JSONEq(t, `{"camera":"cam-gate","moved":"to its home position"}`, res.Text)
	require.Equal(t, []string{"presets", "goto:P1", "presets", "home"}, env.ptz.seen())
	env.ptz.forget()

	// An unknown preset names the ones there are.
	res = guardCall(box, "move_camera", map[string]any{"camera": env.ptzCam, "preset": "Roof"})
	require.True(t, res.IsError)
	require.Equal(t, `Gate has no preset "Roof"; it has: Gate, Driveway, home`, res.Text)
	env.ptz.forget()

	// Speeds: it turns, waits, and stops.
	res = guardCall(box, "move_camera", map[string]any{"camera": env.ptzCam, "pan": 0.5})
	require.False(t, res.IsError, res.Text)
	require.JSONEq(t, `{"camera":"cam-gate","moved":"pan 0.5, tilt 0, zoom 0 for 1 s"}`, res.Text)
	require.Equal(t, "Moved Gate", res.Summary)
	require.Equal(t, []string{"move:0.5,0,0", "stop"}, env.ptz.seen())
	require.Equal(t, []time.Duration{time.Second}, env.waits)
	require.Equal(t, []time.Duration{time.Second}, env.ptz.limits, "the camera is given the same limit")
	env.ptz.forget()

	// Longer than the limit is cut to it, and the result says the time used.
	res = guardCall(box, "move_camera", map[string]any{"camera": env.ptzCam, "tilt": -1, "zoom": 0.25, "seconds": 60})
	require.False(t, res.IsError, res.Text)
	require.JSONEq(t, `{"camera":"cam-gate","moved":"pan 0, tilt -1, zoom 0.25 for 5 s"}`, res.Text)
	require.Equal(t, 5*time.Second, env.waits[1])
	require.Equal(t, []string{"move:0,-1,0.25", "stop"}, env.ptz.seen())
	env.ptz.forget()

	// A person's move is not undone: nothing is saved and nothing is planned.
	require.Nil(t, env.action(t, env.ptzCam, store.GuardActionPTZReturn))
	for _, c := range env.ptz.seen() {
		require.NotContains(t, c, "set")
	}

	// What is refused before the camera is touched.
	for _, in := range []map[string]any{
		{"camera": env.ptzCam, "preset": "Gate", "pan": 0.5},
		{"camera": env.ptzCam, "pan": 1.5},
		{"camera": env.ptzCam, "tilt": -2},
		{"camera": env.ptzCam, "zoom": 0.5, "seconds": 0.05},
		{"camera": env.ptzCam, "zoom": 0.5, "seconds": -1},
		{"camera": env.ptzCam, "pan": 0, "tilt": 0},
		{"camera": "ghost", "pan": 0.5},
		{"camera": env.ptzCam, "direction": "left"},
	} {
		res = guardCall(box, "move_camera", in)
		require.True(t, res.IsError, "%v", in)
	}
	require.Empty(t, env.ptz.seen())

	// A camera that does not turn: a plain statement, not an error.
	res = guardCall(box, "move_camera", map[string]any{"camera": env.fixedCam, "pan": 0.5})
	require.False(t, res.IsError)
	require.Equal(t, "Shed cannot be moved: it is not a camera that pans, tilts or zooms. Nothing was done.", res.Text)
	require.Equal(t, "Shed cannot be moved", res.Summary)
	require.Empty(t, env.ptz.seen())

	// A camera that does not answer.
	env.ptz.fail = map[string]bool{"goto": true}
	res = guardCall(box, "move_camera", map[string]any{"camera": env.ptzCam, "preset": "Gate"})
	require.True(t, res.IsError)
	require.Contains(t, res.Text, "Gate did not confirm the move")
	env.ptz.fail = nil

	audit := taskAudit(t, "corr-move")
	moved := audit[auditActionAICameraMoved]
	require.Len(t, moved, 6, "five moves and the one that failed")
	require.Equal(t, defs.AuditActorKindAI, moved[0].ActorKind)
	require.Equal(t, "copilot:claude-opus-5-5", moved[0].ActorID)
	require.Equal(t, "camera", moved[0].ResourceKind)
	require.Equal(t, env.ptzCam, moved[0].ResourceID)
	require.Equal(t, "preset Driveway", moved[0].Attributes["to"])
	require.Equal(t, "user-1", moved[0].Attributes["on_behalf_of"])
	require.NotContains(t, moved[0].Attributes, "returns_at")
	require.Equal(t, "home", moved[2].Attributes["to"])
	require.Equal(t, "pan 0.5, tilt 0, zoom 0 for 1 s", moved[3].Attributes["to"])
	require.Equal(t, defs.AuditOutcomeFailure, moved[5].Outcome)

	calls := audit[auditActionAIToolCalled]
	byResult := map[string]int{}
	for _, c := range calls {
		byResult[c.Attributes["result"]]++
		require.Equal(t, "move_camera", c.ResourceID)
	}
	require.Equal(t, 6, byResult["ok"])
	require.Equal(t, 1, byResult["unsupported"])
	require.Equal(t, 9, byResult["failed"])
	require.Equal(t, 1, byResult[""], "input that could not be read at all")
	var timed defs.AuditLogEntry
	for _, c := range calls {
		if c.Attributes["seconds"] == "5" {
			timed = c
		}
	}
	require.Equal(t, "0", timed.Attributes["pan"])
	require.Equal(t, "-1", timed.Attributes["tilt"])
	require.Equal(t, "0.25", timed.Attributes["zoom"])
	var unsupported defs.AuditLogEntry
	for _, c := range calls {
		if c.Attributes["result"] == "unsupported" {
			unsupported = c
		}
	}
	require.Equal(t, defs.AuditOutcomeSuccess, unsupported.Outcome, "a camera that cannot is not a failure")
}

func TestMoveCameraAlwaysStops(t *testing.T) {
	env := newGuardEnv(t)
	box := env.box(rbac.RoleOperator, "user-1", "corr-stop")

	// The turn is cancelled while the camera is turning.
	ctx, cancel := context.WithCancel(context.Background())
	g := env.api.guard()
	g.mu.Lock()
	g.after = func(time.Duration) <-chan time.Time {
		cancel()
		return make(chan time.Time) // never fires
	}
	g.mu.Unlock()
	res := box.Call(ctx, ai.ToolCall{ID: "t1", Name: "move_camera", Input: toolInput(map[string]any{"camera": env.ptzCam, "pan": 1, "seconds": 3})})
	require.True(t, res.IsError)
	require.Equal(t, []string{"move:1,0,0", "stop"}, env.ptz.seen())
	require.NoError(t, env.ptz.stopCtxErr, "Stop is sent on a context of its own")
	env.ptz.forget()

	// The camera refuses to start turning: Stop is sent all the same.
	env.ptz.refuse = map[string]bool{"move": true}
	res = guardCall(box, "move_camera", map[string]any{"camera": env.ptzCam, "pan": 1})
	require.True(t, res.IsError)
	require.Contains(t, res.Text, "Gate did not move")
	require.Equal(t, []string{"move:1,0,0", "stop"}, env.ptz.seen())
	env.ptz.forget()
	env.ptz.refuse = nil

	// A Stop the camera does not confirm is sent again, then reported,
	// not hidden.
	env.ptz.fail = map[string]bool{"stop": true}
	g.mu.Lock()
	g.after = func(time.Duration) <-chan time.Time {
		ch := make(chan time.Time, 1)
		ch <- time.Time{}
		return ch
	}
	g.mu.Unlock()
	res = guardCall(box, "move_camera", map[string]any{"camera": env.ptzCam, "pan": 1})
	require.True(t, res.IsError)
	require.Contains(t, res.Text, "Gate started turning")
	require.Contains(t, res.Text, "told to stop")
	require.Equal(t, []string{"move:1,0,0", "stop", "stop", "stop"}, env.ptz.seen())
	moved := taskAudit(t, "corr-stop")[auditActionAICameraMoved]
	require.Len(t, moved, 3)
	require.Equal(t, "yes", moved[0].Attributes["moved"], "cancelled part way, it had turned")
	require.Equal(t, "no", moved[1].Attributes["moved"])
	require.Equal(t, "yes", moved[2].Attributes["moved"])
}

func TestMoveCameraOnItsOwnGoesBack(t *testing.T) {
	env := newGuardEnv(t)
	a := env.api
	ctx := context.Background()
	box := env.box(aiServiceRole, autoOnBehalfOf, "corr-own")
	box.actorID = "notifications:claude-opus-5-5"
	started := env.clock.Now()

	// The first move saves where the camera points and plans the way back.
	res := guardCall(box, "move_camera", map[string]any{"camera": env.ptzCam, "preset": "Driveway"})
	require.False(t, res.IsError, res.Text)
	require.Equal(t, []string{"presets", "presets", "set:Raikada return", "goto:P2"}, env.ptz.seen())
	back := started.Add(guardPTZReturnAfter)
	out := guardJSON(t, res)
	require.Equal(t, "to preset Driveway", out["moved"])
	require.Equal(t, back.Local().Format(time.RFC3339), out["returns_at"])
	require.Equal(t, "Moved Gate to preset Driveway; it goes back at "+back.Local().Format("15:04"), res.Summary)

	row := env.action(t, env.ptzCam, store.GuardActionPTZReturn)
	require.NotNil(t, row)
	require.True(t, row.UndoAt.Equal(back))
	detail := guardDetailOf(t, row)
	require.Equal(t, "P3", detail.PresetToken)
	require.False(t, detail.Home)
	require.Equal(t, "notifications:claude-opus-5-5", detail.ActorID)
	require.Equal(t, "corr-own", detail.CorrelationID)
	require.Equal(t, autoOnBehalfOf, detail.OnBehalfOf)

	// The preset the recorder keeps for itself is not offered as a place to go.
	res = guardCall(box, "move_camera", map[string]any{"camera": env.ptzCam})
	require.JSONEq(t, `{"camera":"cam-gate","presets":["Gate","Driveway"]}`, res.Text)
	env.ptz.forget()

	// A second move a minute later pushes the time and saves nothing:
	// the way back is still to where the camera was at first.
	env.clock.Advance(time.Minute)
	res = guardCall(box, "move_camera", map[string]any{"camera": env.ptzCam, "pan": -0.5, "seconds": 0.5})
	require.False(t, res.IsError, res.Text)
	require.Equal(t, []string{"move:-0.5,0,0", "stop"}, env.ptz.seen())
	row = env.action(t, env.ptzCam, store.GuardActionPTZReturn)
	require.True(t, row.UndoAt.Equal(started.Add(time.Minute+guardPTZReturnAfter)))
	require.Equal(t, "P3", guardDetailOf(t, row).PresetToken)
	env.ptz.forget()

	// Not yet due: nothing happens.
	env.clock.Advance(guardPTZReturnAfter - time.Second)
	a.guardUndoDue(ctx, started)
	require.Empty(t, env.ptz.seen())
	require.NotNil(t, env.action(t, env.ptzCam, store.GuardActionPTZReturn))

	// Due: the camera is sent back and the plan is gone.
	env.clock.Advance(time.Second)
	a.guardUndoDue(ctx, started)
	require.Equal(t, []string{"goto:P3"}, env.ptz.seen())
	require.Nil(t, env.action(t, env.ptzCam, store.GuardActionPTZReturn))
	a.guardUndoDue(ctx, started)
	require.Equal(t, []string{"goto:P3"}, env.ptz.seen(), "it is sent back once")

	audit := taskAudit(t, "corr-own")
	moved := audit[auditActionAICameraMoved]
	require.Len(t, moved, 2)
	require.Equal(t, back.UTC().Format(time.RFC3339), moved[0].Attributes["returns_at"])
	require.Equal(t, autoOnBehalfOf, moved[0].Attributes["on_behalf_of"])
	returned := oneAudit(t, "corr-own", auditActionAICameraReturned)
	require.Equal(t, defs.AuditActorKindAI, returned.ActorKind)
	require.Equal(t, "notifications:claude-opus-5-5", returned.ActorID, "recorded under the actor that moved it")
	require.Equal(t, env.ptzCam, returned.ResourceID)
	require.Equal(t, "preset", returned.Attributes["to"])
	require.Equal(t, "timer", returned.Attributes["why"])
	require.Equal(t, autoOnBehalfOf, returned.Attributes["on_behalf_of"])
	env.ptz.forget()

	// The next time, the camera already has the preset: it is written over.
	res = guardCall(box, "move_camera", map[string]any{"camera": env.ptzCam, "preset": "home"})
	require.False(t, res.IsError, res.Text)
	require.Equal(t, []string{"presets", "presets", "setat:P3:Raikada return", "home"}, env.ptz.seen())
	require.Equal(t, "P3", guardDetailOf(t, env.action(t, env.ptzCam, store.GuardActionPTZReturn)).PresetToken)
}

func TestMoveCameraOnItsOwnWhenThePositionCannotBeSaved(t *testing.T) {
	env := newGuardEnv(t)
	a := env.api
	box := env.box(aiServiceRole, autoOnBehalfOf, "corr-home")
	started := env.clock.Now()

	// The camera will not save a preset: the way back is its home position.
	env.ptz.fail = map[string]bool{"set": true}
	res := guardCall(box, "move_camera", map[string]any{"camera": env.ptzCam, "preset": "Gate"})
	require.False(t, res.IsError, res.Text)
	detail := guardDetailOf(t, env.action(t, env.ptzCam, store.GuardActionPTZReturn))
	require.True(t, detail.Home)
	require.Empty(t, detail.PresetToken)
	env.ptz.forget()

	env.clock.Advance(guardPTZReturnAfter)
	a.guardUndoDue(context.Background(), started)
	require.Equal(t, []string{"home"}, env.ptz.seen())
	require.Equal(t, "home", oneAudit(t, "corr-home", auditActionAICameraReturned).Attributes["to"])
	env.ptz.forget()

	// A move the camera refuses leaves no plan to go back from where it
	// never went.
	env.ptz.fail = nil
	env.ptz.refuse = map[string]bool{"goto": true}
	res = guardCall(box, "move_camera", map[string]any{"camera": env.ptzCam, "preset": "Gate"})
	require.True(t, res.IsError)
	require.Contains(t, res.Text, "Gate did not move")
	require.Nil(t, env.action(t, env.ptzCam, store.GuardActionPTZReturn))
}

// A move the camera did not answer may have happened all the same: the
// way back stays planned, and the camera is sent back.
func TestMoveCameraOnItsOwnThatGetsNoAnswerStillGoesBack(t *testing.T) {
	env := newGuardEnv(t)
	a := env.api
	ctx := context.Background()
	box := env.box(aiServiceRole, autoOnBehalfOf, "corr-lost")
	started := env.clock.Now()
	back := started.Add(guardPTZReturnAfter)

	// To a preset: the answer is lost.
	env.ptz.fail = map[string]bool{"goto": true}
	res := guardCall(box, "move_camera", map[string]any{"camera": env.ptzCam, "preset": "Gate"})
	require.True(t, res.IsError)
	require.Equal(t, "Gate did not confirm the move, so it may or may not have moved: the camera did not answer; it is sent back at "+
		back.Local().Format("15:04")+" all the same", res.Text)
	row := env.action(t, env.ptzCam, store.GuardActionPTZReturn)
	require.NotNil(t, row, "the way back is kept")
	require.True(t, row.UndoAt.Equal(back))
	failed := oneAudit(t, "corr-lost", auditActionAICameraMoved)
	require.Equal(t, defs.AuditOutcomeFailure, failed.Outcome)
	require.Equal(t, "unknown", failed.Attributes["moved"])
	require.Equal(t, back.UTC().Format(time.RFC3339), failed.Attributes["returns_at"])
	env.ptz.fail = nil
	env.ptz.forget()
	env.clock.Advance(guardPTZReturnAfter)
	a.guardUndoDue(ctx, started)
	require.Equal(t, []string{"goto:P3"}, env.ptz.seen())
	require.Nil(t, env.action(t, env.ptzCam, store.GuardActionPTZReturn))
	env.ptz.forget()

	// A timed turn that is cancelled part way has turned the camera.
	cctx, cancel := context.WithCancel(ctx)
	g := a.guard()
	g.mu.Lock()
	g.after = func(time.Duration) <-chan time.Time {
		cancel()
		return make(chan time.Time)
	}
	g.mu.Unlock()
	res = box.Call(cctx, ai.ToolCall{ID: "t1", Name: "move_camera", Input: toolInput(map[string]any{"camera": env.ptzCam, "pan": 1, "seconds": 2})})
	require.True(t, res.IsError)
	require.NotNil(t, env.action(t, env.ptzCam, store.GuardActionPTZReturn), "the way back is kept")
	env.ptz.forget()

	// So has one whose Stop is never confirmed.
	_, err := a.Store.CameraCapabilities.DeleteGuardAction(ctx, env.ptzCam, store.GuardActionPTZReturn)
	require.NoError(t, err)
	g.mu.Lock()
	g.after = func(time.Duration) <-chan time.Time {
		ch := make(chan time.Time, 1)
		ch <- time.Time{}
		return ch
	}
	g.mu.Unlock()
	env.ptz.fail = map[string]bool{"stop": true}
	res = guardCall(box, "move_camera", map[string]any{"camera": env.ptzCam, "pan": 1, "seconds": 2})
	require.True(t, res.IsError)
	require.Equal(t, 2*time.Second, env.ptz.limits[len(env.ptz.limits)-1], "the camera stops by itself after the same time")
	require.NotNil(t, env.action(t, env.ptzCam, store.GuardActionPTZReturn), "the way back is kept")
}

// Each call to the camera has its own time: slow answers to the calls
// before the move do not use up the move's.
func TestMoveCameraGivesEachCallItsOwnTime(t *testing.T) {
	env := newGuardEnv(t)
	box := env.box(aiServiceRole, autoOnBehalfOf, "corr-slow")
	slow := &deadlinePTZ{guardPTZ: env.ptz}
	env.api.NewPTZClientFn = func(string, string, string) PTZController { return slow }

	res := guardCall(box, "move_camera", map[string]any{"camera": env.ptzCam, "preset": "Gate"})
	require.False(t, res.IsError, res.Text)
	require.Len(t, slow.deadlines, 4, "presets, presets, set, goto")
	for i := 1; i < len(slow.deadlines); i++ {
		require.True(t, slow.deadlines[i].After(slow.deadlines[i-1]), "call %d has a later deadline than the one before", i)
	}
}

// deadlinePTZ notes the deadline of each call's context and takes a
// little time over each call.
type deadlinePTZ struct {
	*guardPTZ
	deadlines []time.Time
}

func (p *deadlinePTZ) took(ctx context.Context) {
	d, _ := ctx.Deadline()
	p.deadlines = append(p.deadlines, d)
	time.Sleep(5 * time.Millisecond)
}

func (p *deadlinePTZ) GetPresets(ctx context.Context, profile string) ([]onvif.PTZPreset, error) {
	p.took(ctx)
	return p.guardPTZ.GetPresets(ctx, profile)
}

func (p *deadlinePTZ) SetPreset(ctx context.Context, profile, name string) (string, error) {
	p.took(ctx)
	return p.guardPTZ.SetPreset(ctx, profile, name)
}

func (p *deadlinePTZ) GotoPreset(ctx context.Context, profile, token string) error {
	p.took(ctx)
	return p.guardPTZ.GotoPreset(ctx, profile, token)
}

// A name is looked for before a token, so a preset named like another
// preset's token is the one chosen.
func TestMoveCameraFindsAPresetByNameBeforeToken(t *testing.T) {
	env := newGuardEnv(t)
	box := env.box(rbac.RoleOperator, "user-1", "corr-preset")
	env.ptz.presets = []onvif.PTZPreset{
		{Token: "2", Name: "Gate"}, {Token: "5", Name: "2"}, {Token: "7", Name: "yard"}, {Token: "8", Name: "Yard"}, {Token: "9"},
	}
	for asked, token := range map[string]string{
		"2":    "5", // the preset named "2", not the one whose token is "2"
		"Yard": "8", // the name as written before the name in another case
		"YARD": "7",
		"gate": "2",
		"9":    "9", // a token when no name fits
		"7":    "7",
	} {
		env.ptz.forget()
		res := guardCall(box, "move_camera", map[string]any{"camera": env.ptzCam, "preset": asked})
		require.False(t, res.IsError, res.Text)
		require.Equal(t, []string{"presets", "goto:" + token}, env.ptz.seen(), "asked for %q", asked)
	}

	// "home" is the home position, unless the camera has a preset of
	// that name.
	env.ptz.forget()
	res := guardCall(box, "move_camera", map[string]any{"camera": env.ptzCam, "preset": "home"})
	require.False(t, res.IsError, res.Text)
	require.Equal(t, []string{"presets", "home"}, env.ptz.seen())
	env.ptz.presets = append(env.ptz.presets, onvif.PTZPreset{Token: "11", Name: "Home"})
	env.ptz.forget()
	res = guardCall(box, "move_camera", map[string]any{"camera": env.ptzCam, "preset": "home"})
	require.False(t, res.IsError, res.Text)
	require.Equal(t, "Moved Gate to preset Home", res.Summary)
	require.Equal(t, []string{"presets", "goto:11"}, env.ptz.seen())

	// The home position needs no list of presets from the camera.
	env.ptz.presets = nil
	env.ptz.fail = map[string]bool{"presets": true}
	env.ptz.forget()
	res = guardCall(box, "move_camera", map[string]any{"camera": env.ptzCam, "preset": "home"})
	require.False(t, res.IsError, res.Text)
	require.Equal(t, []string{"presets", "home"}, env.ptz.seen())
}

func TestAPersonMovingTheCameraCancelsTheWayBack(t *testing.T) {
	env := newGuardEnv(t)
	a := env.api
	ctx := context.Background()
	own := env.box(aiServiceRole, autoOnBehalfOf, "corr-cancel")
	started := env.clock.Now()
	planned := func() bool { return env.action(t, env.ptzCam, store.GuardActionPTZReturn) != nil }
	plan := func() {
		t.Helper()
		res := guardCall(own, "move_camera", map[string]any{"camera": env.ptzCam, "preset": "Gate"})
		require.False(t, res.IsError, res.Text)
		require.True(t, planned())
	}

	// In a conversation, through the same tool.
	plan()
	person := env.box(rbac.RoleOperator, "user-1", "corr-person")
	res := guardCall(person, "move_camera", map[string]any{"camera": env.ptzCam, "preset": "Driveway"})
	require.False(t, res.IsError, res.Text)
	require.NotContains(t, res.Text, "returns_at")
	require.False(t, planned())

	// Listing the presets moves nothing and cancels nothing.
	plan()
	res = guardCall(person, "move_camera", map[string]any{"camera": env.ptzCam})
	require.False(t, res.IsError, res.Text)
	require.True(t, planned())

	// In the client, through the PTZ routes.
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set(rbac.ClaimsContextKey, rbac.Claims{UserID: "user-1", Username: "ethan", Role: rbac.RoleOperator})
	})
	a.registerV1PTZ(r.Group("/v1"))
	send := func(path, body string) int {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, "/v1/cameras/"+env.ptzCam+"/ptz/"+path, strings.NewReader(body))
		require.NoError(t, err)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code
	}
	post := func(path, body string) {
		t.Helper()
		require.Equal(t, http.StatusOK, send(path, body))
	}
	post("stop", `{}`)
	require.True(t, planned(), "stopping is not deciding where it points")

	// A move that moves nothing, and moves the camera did not make,
	// cancel nothing: the camera still points where the assistant left it.
	post("move", `{}`)
	require.True(t, planned(), "no speed is no move")
	post("move", ``)
	require.True(t, planned(), "no body is no move")
	env.ptz.fail = map[string]bool{"move": true, "home": true, "goto": true}
	require.Equal(t, http.StatusBadGateway, send("move", `{"pan":0.5}`))
	require.Equal(t, http.StatusBadGateway, send("home", `{}`))
	require.Equal(t, http.StatusBadGateway, send("presets/P1/goto", `{}`))
	require.True(t, planned())
	res = guardCall(person, "move_camera", map[string]any{"camera": env.ptzCam, "preset": "Driveway"})
	require.True(t, res.IsError)
	require.True(t, planned(), "a person's move in chat that failed cancels nothing")
	res = guardCall(person, "move_camera", map[string]any{"camera": env.ptzCam, "pan": 0.5})
	require.True(t, res.IsError)
	require.True(t, planned())
	env.ptz.fail = nil
	// A turn that started and then went wrong did move the camera.
	env.ptz.fail = map[string]bool{"stop": true}
	res = guardCall(person, "move_camera", map[string]any{"camera": env.ptzCam, "pan": 0.5})
	require.True(t, res.IsError)
	require.False(t, planned())
	env.ptz.fail = nil
	plan()
	post("move", `{"pan":0.5}`)
	require.False(t, planned())
	plan()
	post("home", `{}`)
	require.False(t, planned())
	plan()
	post("presets/P1/goto", `{}`)
	require.False(t, planned())

	// With the plan gone, nothing sends the camera back.
	env.ptz.forget()
	env.clock.Advance(time.Hour)
	a.guardUndoDue(ctx, started)
	require.Empty(t, env.ptz.seen())
	require.Empty(t, taskAudit(t, "corr-cancel")[auditActionAICameraReturned])
}

func TestSoundSiren(t *testing.T) {
	env := newGuardEnv(t)
	a := env.api
	ctx := context.Background()
	box := env.box(rbac.RoleOperator, "user-1", "corr-siren")
	started := env.clock.Now()

	// The default: ten seconds.
	res := guardCall(box, "sound_siren", map[string]any{"camera": env.ptzCam})
	require.False(t, res.IsError, res.Text)
	require.Equal(t, "Sounded the siren at Gate for 10 s", res.Summary)
	out := guardJSON(t, res)
	require.Equal(t, "on", out["siren"])
	require.Equal(t, env.ptzCam, out["camera"])
	require.Equal(t, started.Add(10*time.Second).Local().Format(time.RFC3339), out["until"])
	require.Equal(t, []string{"cam-gate:siren:true"}, env.driver.seen())
	row := env.action(t, env.ptzCam, store.GuardActionSiren)
	require.NotNil(t, row)
	require.True(t, row.UndoAt.Equal(started.Add(10*time.Second)))
	detail := guardDetailOf(t, row)
	require.Equal(t, camvendor.Output{Kind: camvendor.OutputSiren, Via: "fake"}, *detail.Output)
	require.Equal(t, "user-1", detail.OnBehalfOf)

	// A call while it is on replaces the time. Longer than the limit is
	// cut to it, and the result says the time used.
	env.clock.Advance(4 * time.Second)
	res = guardCall(box, "sound_siren", map[string]any{"camera": env.ptzCam, "seconds": 600})
	require.False(t, res.IsError, res.Text)
	require.Equal(t, "Sounded the siren at Gate for 30 s", res.Summary)
	require.EqualValues(t, 30, guardJSON(t, res)["seconds"])
	row = env.action(t, env.ptzCam, store.GuardActionSiren)
	require.True(t, row.UndoAt.Equal(started.Add(34*time.Second)))

	// It is not switched off at the first time, only at the second.
	env.clock.Advance(20 * time.Second)
	a.guardUndoDue(ctx, started)
	require.Len(t, env.driver.seen(), 2)
	env.clock.Advance(10 * time.Second)
	a.guardUndoDue(ctx, started)
	require.Equal(t, []string{"cam-gate:siren:true", "cam-gate:siren:true", "cam-gate:siren:false"}, env.driver.seen())
	require.Nil(t, env.action(t, env.ptzCam, store.GuardActionSiren))
	a.guardUndoDue(ctx, started)
	require.Len(t, env.driver.seen(), 3, "it is switched off once")

	// Zero stops it now.
	res = guardCall(box, "sound_siren", map[string]any{"camera": env.ptzCam, "seconds": 5})
	require.False(t, res.IsError, res.Text)
	res = guardCall(box, "sound_siren", map[string]any{"camera": env.ptzCam, "seconds": 0})
	require.False(t, res.IsError, res.Text)
	require.JSONEq(t, `{"camera":"cam-gate","siren":"off"}`, res.Text)
	require.Equal(t, "Stopped the siren at Gate", res.Summary)
	require.Nil(t, env.action(t, env.ptzCam, store.GuardActionSiren))
	require.Equal(t, "cam-gate:siren:false", env.driver.seen()[4])

	// A camera with no siren: a plain statement, nothing switched.
	n := len(env.driver.seen())
	res = guardCall(box, "sound_siren", map[string]any{"camera": env.fixedCam})
	require.False(t, res.IsError)
	require.Equal(t, "Shed has no siren the recorder can sound. Nothing was done.", res.Text)
	require.Equal(t, "Shed has no siren", res.Summary)
	require.Len(t, env.driver.seen(), n)
	require.Nil(t, env.action(t, env.fixedCam, store.GuardActionSiren))

	// Bad input.
	for _, in := range []map[string]any{
		{"camera": env.ptzCam, "seconds": -5},
		{"camera": "ghost"},
		{},
		{"camera": env.ptzCam, "loud": true},
	} {
		res = guardCall(box, "sound_siren", in)
		require.True(t, res.IsError, "%v", in)
	}
	require.Len(t, env.driver.seen(), n)

	// A siren that will not switch on leaves nothing to switch off.
	env.driver.setErr, env.driver.setErrs = &camvendor.RefusedError{Msg: "the camera refused to switch its siren"}, 1
	res = guardCall(box, "sound_siren", map[string]any{"camera": env.ptzCam})
	require.True(t, res.IsError)
	require.Equal(t, "the siren at Gate could not be switched on: the camera refused to switch its siren", res.Text)
	require.Nil(t, env.action(t, env.ptzCam, store.GuardActionSiren))

	audit := taskAudit(t, "corr-siren")
	sounded := audit[auditActionAISirenSounded]
	require.Len(t, sounded, 4, "three that sounded and the one refused")
	require.Equal(t, defs.AuditOutcomeFailure, sounded[3].Outcome)
	require.Equal(t, "the camera refused to switch its siren", sounded[3].Attributes["error"])
	require.NotContains(t, sounded[3].Attributes, "switch_off")
	require.Equal(t, defs.AuditActorKindAI, sounded[0].ActorKind)
	require.Equal(t, "camera", sounded[0].ResourceKind)
	require.Equal(t, env.ptzCam, sounded[0].ResourceID)
	require.Equal(t, "10", sounded[0].Attributes["seconds"])
	require.Equal(t, "fake", sounded[0].Attributes["via"])
	require.Equal(t, "user-1", sounded[0].Attributes["on_behalf_of"])
	require.Equal(t, "30", sounded[1].Attributes["seconds"])
	stopped := audit[auditActionAISirenStopped]
	require.Len(t, stopped, 2)
	require.Equal(t, "timer", stopped[0].Attributes["why"])
	require.Equal(t, "copilot:claude-opus-5-5", stopped[0].ActorID)
	require.Equal(t, "user-1", stopped[0].Attributes["on_behalf_of"])
	require.Equal(t, "asked", stopped[1].Attributes["why"])

	calls := audit[auditActionAIToolCalled]
	require.Equal(t, "30", calls[1].Attributes["seconds"], "the time actually used")
	var unsupported int
	for _, c := range calls {
		if c.Attributes["result"] == "unsupported" {
			unsupported++
			require.Equal(t, defs.AuditOutcomeSuccess, c.Outcome)
			require.Equal(t, env.fixedCam, c.Attributes["camera"])
		}
	}
	require.Equal(t, 1, unsupported)
}

func TestSetLight(t *testing.T) {
	env := newGuardEnv(t)
	a := env.api
	ctx := context.Background()
	box := env.box(aiServiceRole, autoOnBehalfOf, "corr-light")
	started := env.clock.Now()

	res := guardCall(box, "set_light", map[string]any{"camera": env.ptzCam, "on": true})
	require.False(t, res.IsError, res.Text)
	require.Equal(t, "Switched the light on at Gate for 60 s", res.Summary)
	out := guardJSON(t, res)
	require.Equal(t, "on", out["light"])
	require.Equal(t, started.Add(time.Minute).Local().Format(time.RFC3339), out["until"])
	row := env.action(t, env.ptzCam, store.GuardActionLight)
	require.True(t, row.UndoAt.Equal(started.Add(time.Minute)))

	// Cut to the longest it may stay on.
	res = guardCall(box, "set_light", map[string]any{"camera": env.ptzCam, "on": true, "seconds": 3600})
	require.False(t, res.IsError, res.Text)
	require.Equal(t, "Switched the light on at Gate for 300 s", res.Summary)
	require.True(t, env.action(t, env.ptzCam, store.GuardActionLight).UndoAt.Equal(started.Add(5*time.Minute)))

	// Off now; seconds is not looked at.
	res = guardCall(box, "set_light", map[string]any{"camera": env.ptzCam, "on": false, "seconds": 0})
	require.False(t, res.IsError, res.Text)
	require.JSONEq(t, `{"camera":"cam-gate","light":"off"}`, res.Text)
	require.Equal(t, "Switched the light off at Gate", res.Summary)
	require.Nil(t, env.action(t, env.ptzCam, store.GuardActionLight))
	require.Equal(t, []string{"cam-gate:light:true", "cam-gate:light:true", "cam-gate:light:false"}, env.driver.seen())

	// On, and switched off by the recorder when the time is up.
	res = guardCall(box, "set_light", map[string]any{"camera": env.ptzCam, "on": true, "seconds": 2})
	require.False(t, res.IsError, res.Text)
	env.clock.Advance(time.Second)
	a.guardUndoDue(ctx, started)
	require.Len(t, env.driver.seen(), 4)
	env.clock.Advance(time.Second)
	a.guardUndoDue(ctx, started)
	require.Equal(t, "cam-gate:light:false", env.driver.seen()[4])
	require.Nil(t, env.action(t, env.ptzCam, store.GuardActionLight))

	// A siren and a light on one camera are separate.
	guardCall(box, "set_light", map[string]any{"camera": env.ptzCam, "on": true})
	guardCall(box, "sound_siren", map[string]any{"camera": env.ptzCam, "seconds": 5})
	require.NotNil(t, env.action(t, env.ptzCam, store.GuardActionLight))
	require.NotNil(t, env.action(t, env.ptzCam, store.GuardActionSiren))
	env.clock.Advance(5 * time.Second)
	a.guardUndoDue(ctx, started)
	require.Nil(t, env.action(t, env.ptzCam, store.GuardActionSiren))
	require.NotNil(t, env.action(t, env.ptzCam, store.GuardActionLight))

	// No light; bad input.
	res = guardCall(box, "set_light", map[string]any{"camera": env.fixedCam, "on": true})
	require.False(t, res.IsError)
	require.Equal(t, "Shed has no light the recorder can switch. Nothing was done.", res.Text)
	require.Equal(t, "Shed has no light", res.Summary)
	for _, in := range []map[string]any{
		{"camera": env.ptzCam},
		{"camera": env.ptzCam, "on": true, "seconds": 0},
		{"camera": env.ptzCam, "on": true, "seconds": -1},
		{"camera": "ghost", "on": true},
	} {
		res = guardCall(box, "set_light", in)
		require.True(t, res.IsError, "%v", in)
	}

	audit := taskAudit(t, "corr-light")[auditActionAILightSwitched]
	require.Len(t, audit, 6)
	require.Equal(t, map[string]string{"on": "true", "seconds": "60", "via": "fake", "why": "asked", "on_behalf_of": "auto"}, audit[0].Attributes)
	require.Equal(t, "300", audit[1].Attributes["seconds"])
	require.Equal(t, map[string]string{"on": "false", "via": "fake", "why": "asked", "on_behalf_of": "auto"}, audit[2].Attributes)
	require.Equal(t, map[string]string{"on": "false", "via": "fake", "why": "timer", "on_behalf_of": "auto"}, audit[4].Attributes)
	require.Equal(t, "camera", audit[4].ResourceKind)
	require.Equal(t, env.ptzCam, audit[4].ResourceID)
}

// What was on when the recorder stopped is switched off when it starts
// again: a new RunGuard on the same database finds the overdue rows.
func TestRunGuardPutsThingsRightAfterARestart(t *testing.T) {
	env := newGuardEnv(t)
	a := env.api
	ctx := context.Background()
	env.driver.switched = make(chan string, 8)
	box := env.box(aiServiceRole, autoOnBehalfOf, "corr-restart")
	box.actorID = "investigation:claude-opus-5-5"

	require.False(t, guardCall(box, "sound_siren", map[string]any{"camera": env.ptzCam, "seconds": 30}).IsError)
	require.False(t, guardCall(box, "set_light", map[string]any{"camera": env.ptzCam, "on": true, "seconds": 300}).IsError)
	require.False(t, guardCall(box, "move_camera", map[string]any{"camera": env.ptzCam, "preset": "Driveway"}).IsError)
	<-env.driver.switched
	<-env.driver.switched
	env.ptz.forget()

	// The recorder is down for an hour. Nothing in memory survives:
	// the state the tools used is thrown away.
	guardStatesMu.Lock()
	delete(guardStates, a)
	guardStatesMu.Unlock()
	env.clock.Advance(time.Hour)
	g := a.guard()
	g.mu.Lock()
	g.now = env.clock.Now
	g.mu.Unlock()

	runCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		a.RunGuard(runCtx)
		close(done)
	}()
	t.Cleanup(func() {
		stop()
		<-done
	})

	got := map[string]bool{}
	for len(got) < 2 {
		select {
		case call := <-env.driver.switched:
			got[call] = true
		case <-time.After(autoWait):
			require.FailNow(t, "the outputs were not switched off after the restart", "%v", got)
		}
	}
	require.True(t, got["cam-gate:siren:false"])
	require.True(t, got["cam-gate:light:false"])
	require.True(t, waitFor(func() bool { return len(env.ptz.seen()) == 1 }), "the camera was not sent back")
	require.Equal(t, []string{"goto:P3"}, env.ptz.seen())
	require.True(t, waitFor(func() bool {
		list, err := a.Store.CameraCapabilities.ListGuardActionsDue(ctx, env.clock.Now())
		return err == nil && len(list) == 0
	}))
	stop()
	<-done

	audit := taskAudit(t, "corr-restart")
	stopped := oneAudit(t, "corr-restart", auditActionAISirenStopped)
	require.Equal(t, "restart", stopped.Attributes["why"])
	require.Equal(t, "investigation:claude-opus-5-5", stopped.ActorID)
	var off []defs.AuditLogEntry
	for _, e := range audit[auditActionAILightSwitched] {
		if e.Attributes["on"] == "false" {
			off = append(off, e)
		}
	}
	require.Len(t, off, 1)
	require.Equal(t, "restart", off[0].Attributes["why"])
	require.Equal(t, "restart", oneAudit(t, "corr-restart", auditActionAICameraReturned).Attributes["why"])
}

func TestGuardUndoTriesAgainThenGivesUp(t *testing.T) {
	env := newGuardEnv(t)
	a := env.api
	ctx := context.Background()
	box := env.box(aiServiceRole, autoOnBehalfOf, "corr-retry")
	started := env.clock.Now()
	offs := func() (failed, done int) {
		for _, c := range env.driver.seen() {
			switch c {
			case "cam-gate:siren:false:failed":
				failed++
			case "cam-gate:siren:false":
				done++
			}
		}
		return
	}

	// The camera does not answer the first attempt to switch it off.
	require.False(t, guardCall(box, "sound_siren", map[string]any{"camera": env.ptzCam, "seconds": 10}).IsError)
	env.driver.setErr, env.driver.setErrs = errors.New("the camera's web service did not answer"), 1
	env.clock.Advance(10 * time.Second)
	a.guardUndoDue(ctx, started)
	failed, done := offs()
	require.Equal(t, 1, failed)
	require.Equal(t, 0, done)
	require.NotNil(t, env.action(t, env.ptzCam, store.GuardActionSiren), "the row is kept")

	// Not again within five seconds.
	env.clock.Advance(4 * time.Second)
	a.guardUndoDue(ctx, started)
	failed, _ = offs()
	require.Equal(t, 1, failed)

	// Then it is, and this time the camera answers.
	env.clock.Advance(time.Second)
	a.guardUndoDue(ctx, started)
	failed, done = offs()
	require.Equal(t, 1, failed)
	require.Equal(t, 1, done)
	require.Nil(t, env.action(t, env.ptzCam, store.GuardActionSiren))
	stopped := oneAudit(t, "corr-retry", auditActionAISirenStopped)
	require.Equal(t, defs.AuditOutcomeSuccess, stopped.Outcome)

	// A camera that never answers is tried every five seconds for two
	// minutes, then given up on, and the log says so.
	box = env.box(aiServiceRole, autoOnBehalfOf, "corr-giveup")
	require.False(t, guardCall(box, "set_light", map[string]any{"camera": env.ptzCam, "on": true, "seconds": 1}).IsError)
	env.driver.setErr, env.driver.setErrs = errors.New("the camera's web service did not answer"), -1
	env.clock.Advance(time.Second)
	attempts := 0
	for i := 0; i < 200 && env.action(t, env.ptzCam, store.GuardActionLight) != nil; i++ {
		before := len(env.driver.seen())
		a.guardUndoDue(ctx, started)
		attempts += len(env.driver.seen()) - before
		env.clock.Advance(time.Second)
	}
	require.Nil(t, env.action(t, env.ptzCam, store.GuardActionLight), "the row is removed in the end")
	require.Equal(t, int(guardUndoGiveUp/guardUndoRetry)+1, attempts)
	var gaveUp []defs.AuditLogEntry
	for _, e := range taskAudit(t, "corr-giveup")[auditActionAILightSwitched] {
		if e.Outcome == defs.AuditOutcomeFailure {
			gaveUp = append(gaveUp, e)
		}
	}
	require.Len(t, gaveUp, 1)
	require.Equal(t, "false", gaveUp[0].Attributes["on"])
	require.Equal(t, "the camera's web service did not answer", gaveUp[0].Attributes["error"])
}

// A switch-on the camera did not answer may have worked. The switch-off
// is kept and brought forward, so a siren or light that did come on
// does not stay on.
func TestASwitchOnThatGetsNoAnswerIsSwitchedOff(t *testing.T) {
	env := newGuardEnv(t)
	a := env.api
	ctx := context.Background()
	box := env.box(rbac.RoleOperator, "user-1", "corr-lost-on")
	started := env.clock.Now()

	env.driver.setErr, env.driver.setErrs = errors.New("the camera's web service did not answer"), 1
	res := guardCall(box, "sound_siren", map[string]any{"camera": env.ptzCam, "seconds": 30})
	require.True(t, res.IsError)
	require.Equal(t, "the siren at Gate did not confirm that it switched on (the camera's web service did not answer); "+
		"the recorder is switching it off in case it did", res.Text)
	row := env.action(t, env.ptzCam, store.GuardActionSiren)
	require.NotNil(t, row, "the switch-off is kept")
	require.True(t, row.UndoAt.Equal(started), "and is due now, not in 30 s")
	require.True(t, guardDetailOf(t, row).Unconfirmed)
	failed := oneAudit(t, "corr-lost-on", auditActionAISirenSounded)
	require.Equal(t, defs.AuditOutcomeFailure, failed.Outcome)
	require.Equal(t, "30", failed.Attributes["seconds"])
	require.Equal(t, "planned", failed.Attributes["switch_off"])
	require.Equal(t, "the camera's web service did not answer", failed.Attributes["error"])

	a.guardUndoDue(ctx, started)
	require.Equal(t, []string{"cam-gate:siren:true:failed", "cam-gate:siren:false"}, env.driver.seen())
	require.Nil(t, env.action(t, env.ptzCam, store.GuardActionSiren))
	stopped := oneAudit(t, "corr-lost-on", auditActionAISirenStopped)
	require.Equal(t, "unconfirmed", stopped.Attributes["why"])
	require.Equal(t, defs.AuditOutcomeSuccess, stopped.Outcome)

	// The same for a light whose request was cut off by the turn ending.
	env.driver.setErr, env.driver.setErrs = context.Canceled, 1
	res = guardCall(box, "set_light", map[string]any{"camera": env.ptzCam, "on": true, "seconds": 60})
	require.True(t, res.IsError)
	row = env.action(t, env.ptzCam, store.GuardActionLight)
	require.NotNil(t, row, "the switch-off is kept")
	require.True(t, row.UndoAt.Equal(env.clock.Now()))
	require.True(t, guardDetailOf(t, row).Unconfirmed)
	a.guardUndoDue(ctx, started)
	require.Nil(t, env.action(t, env.ptzCam, store.GuardActionLight))
	seen := env.driver.seen()
	require.Equal(t, "cam-gate:light:false", seen[len(seen)-1])

	// A light that was already on keeps its earlier switch-off.
	require.False(t, guardCall(box, "set_light", map[string]any{"camera": env.ptzCam, "on": true, "seconds": 120}).IsError)
	first := env.action(t, env.ptzCam, store.GuardActionLight).UndoAt
	env.clock.Advance(time.Second)
	env.driver.setErr, env.driver.setErrs = errors.New("the camera's web service did not answer"), 1
	res = guardCall(box, "set_light", map[string]any{"camera": env.ptzCam, "on": true, "seconds": 10})
	require.True(t, res.IsError)
	row = env.action(t, env.ptzCam, store.GuardActionLight)
	require.NotNil(t, row)
	require.True(t, row.UndoAt.Equal(first))
	require.False(t, guardDetailOf(t, row).Unconfirmed)
}

// What is remembered of a failed switch-off does not outlive the plan
// it belonged to: a later plan gets all its attempts.
func TestGuardUndoForgetsFailuresOfAnEarlierPlan(t *testing.T) {
	env := newGuardEnv(t)
	a := env.api
	ctx := context.Background()
	box := env.box(aiServiceRole, autoOnBehalfOf, "corr-stale")
	started := env.clock.Now()
	noAnswer := errors.New("the camera's web service did not answer")

	// The light is due and the camera misses the switch-off once.
	require.False(t, guardCall(box, "set_light", map[string]any{"camera": env.ptzCam, "on": true, "seconds": 10}).IsError)
	env.clock.Advance(10 * time.Second)
	env.driver.setErr, env.driver.setErrs = noAnswer, 1
	a.guardUndoDue(ctx, started)
	require.NotNil(t, env.action(t, env.ptzCam, store.GuardActionLight))

	// Before the next attempt the assistant switches it on again for
	// five minutes.
	env.clock.Advance(time.Second)
	require.False(t, guardCall(box, "set_light", map[string]any{"camera": env.ptzCam, "on": true, "seconds": 300}).IsError)

	// When that is due the camera misses one attempt again. It is not
	// given up on: it is tried again five seconds later.
	env.clock.Advance(300 * time.Second)
	env.driver.setErr, env.driver.setErrs = noAnswer, 1
	a.guardUndoDue(ctx, started)
	require.NotNil(t, env.action(t, env.ptzCam, store.GuardActionLight), "one miss is not giving up")
	env.clock.Advance(guardUndoRetry)
	a.guardUndoDue(ctx, started)
	require.Nil(t, env.action(t, env.ptzCam, store.GuardActionLight))
	seen := env.driver.seen()
	require.Equal(t, "cam-gate:light:false", seen[len(seen)-1])
	for _, e := range taskAudit(t, "corr-stale")[auditActionAILightSwitched] {
		require.Equal(t, defs.AuditOutcomeSuccess, e.Outcome)
	}
}

// A camera that does not answer holds up only its own switch-off.
func TestGuardUndoOfOneCameraDoesNotWaitForAnother(t *testing.T) {
	env := newGuardEnv(t)
	a := env.api
	ctx := context.Background()
	started := env.clock.Now()
	// The shed gets a siren too.
	env.driver.mu.Lock()
	env.driver.outputs[env.fixedCam] = []camvendor.Output{{Kind: camvendor.OutputSiren, Via: "fake"}}
	env.driver.mu.Unlock()
	box := env.box(aiServiceRole, autoOnBehalfOf, "corr-apart")
	require.False(t, guardCall(box, "set_light", map[string]any{"camera": env.ptzCam, "on": true, "seconds": 5}).IsError)
	require.False(t, guardCall(box, "sound_siren", map[string]any{"camera": env.fixedCam, "seconds": 10}).IsError)

	// The gate camera stops answering; both are due, the gate's first.
	hold := make(chan struct{})
	env.driver.mu.Lock()
	env.driver.hold, env.driver.holdCam = hold, env.ptzCam
	env.driver.switched = make(chan string, 4)
	env.driver.mu.Unlock()
	env.clock.Advance(10 * time.Second)
	a.guardStartUndos(ctx, started)
	select {
	case call := <-env.driver.switched:
		require.Equal(t, "cam-shed:siren:false", call)
	case <-time.After(autoWait):
		require.FailNow(t, "the shed's siren waited for the gate camera")
	}
	require.True(t, waitFor(func() bool { return env.action(t, env.fixedCam, store.GuardActionSiren) == nil }))
	require.NotNil(t, env.action(t, env.ptzCam, store.GuardActionLight))

	// While the gate's switch-off is still out, a second one is not started.
	a.guardStartUndos(ctx, started)
	close(hold)
	a.guard().undos.Wait()
	require.Nil(t, env.action(t, env.ptzCam, store.GuardActionLight))
	offs := 0
	for _, c := range env.driver.seen() {
		if c == "cam-gate:light:false" {
			offs++
		}
	}
	require.Equal(t, 1, offs)
}

// A driver is told which channel of a shared device a camera is.
func TestGuardVendorCameraSaysWhichChannel(t *testing.T) {
	env := newGuardEnv(t)
	a := env.api
	ctx := context.Background()
	add := func(id, source string) *store.Camera {
		t.Helper()
		row := &store.Camera{ID: id, Name: id, DisplayName: id, SourceType: "rtsp", SourceURL: source, Enabled: true}
		require.NoError(t, a.CamerasService.Insert(ctx, row, "admin", "pw"))
		return row
	}
	front := add("cam-front", "rtsp://192.0.2.60/cam/realmonitor?channel=1&subtype=0")
	back := add("cam-back", "rtsp://192.0.2.60:554/cam/realmonitor?channel=2&subtype=0")
	side := add("cam-side", "rtsp://192.0.2.60/live/side")
	alone := add("cam-alone", "rtsp://192.0.2.61/live")

	cam := a.guardVendorCamera(ctx, front)
	require.Equal(t, 1, cam.Channel)
	cam = a.guardVendorCamera(ctx, back)
	require.Equal(t, "192.0.2.60", cam.Host)
	require.Equal(t, 2, cam.Channel)
	cam = a.guardVendorCamera(ctx, side)
	require.Equal(t, 0, cam.Channel)
	require.True(t, cam.HostShared, "another camera is at the same address")
	cam = a.guardVendorCamera(ctx, alone)
	require.Equal(t, 0, cam.Channel)
	require.False(t, cam.HostShared)

	// The switch call is given it too.
	env.driver.mu.Lock()
	env.driver.outputs["cam-back"] = []camvendor.Output{{Kind: camvendor.OutputSiren, Via: "fake"}}
	env.driver.mu.Unlock()
	box := env.box(rbac.RoleOperator, "user-1", "corr-channel")
	require.False(t, guardCall(box, "sound_siren", map[string]any{"camera": "cam-back", "seconds": 5}).IsError)
	env.driver.mu.Lock()
	last := env.driver.cams[len(env.driver.cams)-1]
	env.driver.mu.Unlock()
	require.Equal(t, "cam-back", last.ID)
	require.Equal(t, 2, last.Channel)
}

func TestGuardOutputsAreAskedOnceAndStored(t *testing.T) {
	env := newGuardEnv(t)
	a := env.api
	ctx := context.Background()
	repo := a.Store.CameraCapabilities
	gate, err := a.Store.Cameras.GetByID(ctx, env.ptzCam)
	require.NoError(t, err)
	shed, err := a.Store.Cameras.GetByID(ctx, env.fixedCam)
	require.NoError(t, err)

	// Never asked: the camera is asked and the answer stored.
	outs, err := a.guardOutputs(ctx, gate)
	require.NoError(t, err)
	require.Equal(t, []camvendor.Output{{Kind: camvendor.OutputSiren, Via: "fake"}, {Kind: camvendor.OutputLight, Via: "fake"}}, outs)
	stored, at, err := repo.GetGuardOutputs(ctx, env.ptzCam)
	require.NoError(t, err)
	require.JSONEq(t, `[{"kind":"siren","via":"fake"},{"kind":"light","via":"fake"}]`, stored)
	require.True(t, at.Equal(env.clock.Now()))

	// "Has none" is an answer too, and is stored.
	outs, err = a.guardOutputs(ctx, shed)
	require.NoError(t, err)
	require.Empty(t, outs)
	stored, at, err = repo.GetGuardOutputs(ctx, env.fixedCam)
	require.NoError(t, err)
	require.Equal(t, "[]", stored)
	require.False(t, at.IsZero())
	require.Equal(t, []string{env.ptzCam, env.fixedCam}, env.driver.probed())

	// While the answer is fresh the camera is not asked again.
	env.clock.Advance(guardProbeMaxAge - time.Minute)
	_, err = a.guardOutputs(ctx, gate)
	require.NoError(t, err)
	require.Len(t, env.driver.probed(), 2)

	// After a day it is, and what changed is picked up.
	env.clock.Advance(2 * time.Minute)
	env.driver.mu.Lock()
	env.driver.outputs[env.ptzCam] = []camvendor.Output{{Kind: camvendor.OutputLight, Via: "fake"}}
	env.driver.mu.Unlock()
	outs, err = a.guardOutputs(ctx, gate)
	require.NoError(t, err)
	require.Equal(t, []camvendor.Output{{Kind: camvendor.OutputLight, Via: "fake"}}, outs)
	require.Len(t, env.driver.probed(), 3)

	// A camera that cannot be asked keeps its last answer and is not
	// stored again, so it is asked again next time.
	env.clock.Advance(guardProbeMaxAge + time.Minute)
	env.driver.mu.Lock()
	env.driver.probeErr = errors.New("the camera's web service did not answer")
	env.driver.mu.Unlock()
	_, before, _ := repo.GetGuardOutputs(ctx, env.ptzCam)
	outs, err = a.guardOutputs(ctx, gate)
	require.NoError(t, err)
	require.Equal(t, []camvendor.Output{{Kind: camvendor.OutputLight, Via: "fake"}}, outs)
	_, after, _ := repo.GetGuardOutputs(ctx, env.ptzCam)
	require.True(t, after.Equal(before))
	require.Len(t, env.driver.probed(), 4)

	// One that was never asked and cannot be: an error, nothing stored,
	// and the tool says the camera could not be asked.
	require.NoError(t, a.CamerasService.Insert(ctx, &store.Camera{
		ID: "cam-new", Name: "new", DisplayName: "Porch", SourceType: "rtsp", SourceURL: "rtsp://192.0.2.3/s", Enabled: true,
	}, "admin", "pw"))
	box := env.box(rbac.RoleAdmin, "user-1", "corr-ask")
	res := guardCall(box, "sound_siren", map[string]any{"camera": "cam-new"})
	require.True(t, res.IsError)
	require.Equal(t, "the recorder could not ask Porch what it has (Fake fake: the camera's web service did not answer)", res.Text)
	_, at, err = repo.GetGuardOutputs(ctx, "cam-new")
	require.NoError(t, err)
	require.True(t, at.IsZero())

	// A camera the recorder does not connect to has nothing, without asking.
	require.NoError(t, a.Store.Cameras.Insert(ctx, &store.Camera{
		ID: "cam-push", Name: "push", DisplayName: "Pushed", SourceType: "rtmp", SourceURL: "rtmp://192.0.2.9/live", Enabled: true,
	}))
	n := len(env.driver.probed())
	res = guardCall(box, "set_light", map[string]any{"camera": "cam-push", "on": true})
	require.False(t, res.IsError)
	require.Equal(t, "Pushed has no light", res.Summary)
	require.Len(t, env.driver.probed(), n)
}

// The camera's maker's driver is asked first, and the first driver
// that offers a kind is the one that switches it.
func TestGuardOutputsFirstDriverWinsAKind(t *testing.T) {
	env := newGuardEnv(t)
	a := env.api
	ctx := context.Background()
	maker := &guardDriver{id: "maker", outputs: map[string][]camvendor.Output{
		env.ptzCam: {{Kind: camvendor.OutputSiren, Via: "maker"}},
	}}
	standard := &guardDriver{id: "standard", outputs: map[string][]camvendor.Output{
		env.ptzCam: {{Kind: camvendor.OutputSiren, Via: "standard", Token: "Relay1"}, {Kind: camvendor.OutputLight, Via: "standard", Token: "Lamp"}},
	}}
	a.Vendors = camvendor.NewRegistry(standard, maker)
	gate, err := a.Store.Cameras.GetByID(ctx, env.ptzCam)
	require.NoError(t, err)

	outs, err := a.guardOutputs(ctx, gate)
	require.NoError(t, err)
	require.Equal(t, []camvendor.Output{
		{Kind: camvendor.OutputSiren, Via: "maker"},
		{Kind: camvendor.OutputLight, Via: "standard", Token: "Lamp"},
	}, outs)

	box := env.box(rbac.RoleAdmin, "user-1", "corr-first")
	require.False(t, guardCall(box, "sound_siren", map[string]any{"camera": env.ptzCam, "seconds": 1}).IsError)
	require.False(t, guardCall(box, "set_light", map[string]any{"camera": env.ptzCam, "on": true}).IsError)
	require.Equal(t, []string{"cam-gate:siren:true"}, maker.seen())
	require.Equal(t, []string{"cam-gate:light:true"}, standard.seen())
	require.Equal(t, "maker", oneAudit(t, "corr-first", auditActionAISirenSounded).Attributes["via"])
}

func TestListCamerasSaysWhatEachCanDo(t *testing.T) {
	env := newGuardEnv(t)
	a := env.api
	ctx := context.Background()
	box := env.box(rbac.RoleViewer, "user-1", "corr-list")
	type row struct {
		ID  string   `json:"id"`
		Can []string `json:"can"`
	}
	list := func() map[string][]string {
		t.Helper()
		res := guardCall(box, "list_cameras", nil)
		require.False(t, res.IsError, res.Text)
		var out struct {
			Cameras []row `json:"cameras"`
		}
		require.NoError(t, json.Unmarshal([]byte(res.Text), &out))
		got := map[string][]string{}
		for _, c := range out.Cameras {
			got[c.ID] = c.Can
		}
		return got
	}

	// Before any camera was asked what it has: listing does not ask.
	got := list()
	require.Equal(t, []string{"look", "move"}, got[env.ptzCam])
	require.Equal(t, []string{"look"}, got[env.fixedCam])
	require.Empty(t, env.driver.probed())

	// RunGuard asks every camera once when the recorder starts.
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		a.RunGuard(runCtx)
		close(done)
	}()
	require.True(t, waitFor(func() bool {
		_, at, err := a.Store.CameraCapabilities.GetGuardOutputs(ctx, env.fixedCam)
		_, at2, err2 := a.Store.CameraCapabilities.GetGuardOutputs(ctx, env.ptzCam)
		return err == nil && err2 == nil && !at.IsZero() && !at2.IsZero()
	}), "the cameras were not asked")
	stop()
	<-done

	got = list()
	require.Equal(t, []string{"look", "move", "siren", "light"}, got[env.ptzCam])
	require.Equal(t, []string{"look"}, got[env.fixedCam])
	require.ElementsMatch(t, []string{env.ptzCam, env.fixedCam}, env.driver.probed(), "each camera is asked once")
}

// A job with only the guard tools, as smart notifications runs one:
// the model looks, switches the light on and says what it did.
func TestGuardToolsInAHeadlessTurn(t *testing.T) {
	env := newGuardEnv(t)
	a := env.api
	jpg, err := frames.JPEG(image.NewRGBA(image.Rect(0, 0, 64, 36)), 0)
	require.NoError(t, err)
	a.SetSnapshotCapture(func(context.Context, string) ([]byte, error) { return jpg, nil })

	env.provider.script = func(step int, _ []ai.ToolResult) ai.Turn {
		switch step {
		case 0:
			return ai.Turn{Stop: ai.StopToolUse, ToolCalls: []ai.ToolCall{
				{ID: "t1", Name: "look_live", Input: toolInput(map[string]any{"camera": env.ptzCam})},
			}}
		case 1:
			return ai.Turn{Stop: ai.StopToolUse, ToolCalls: []ai.ToolCall{
				{ID: "t2", Name: "set_light", Input: toolInput(map[string]any{"camera": env.ptzCam, "on": true, "seconds": 30})},
				{ID: "t3", Name: "sound_siren", Input: toolInput(map[string]any{"camera": env.fixedCam})},
				{ID: "t4", Name: "search_events", Input: toolInput(map[string]any{"from": "2026-12-01T00:00:00Z", "to": "2026-12-02T00:00:00Z"})},
			}}
		}
		return ai.Turn{Text: "I switched the light on at the gate.", Stop: ai.StopEnd}
	}
	var summaries []string
	res, err := a.runAITask(context.Background(), aiTaskSpec{
		Task: "notifications", Model: "claude-opus-5-5", Brief: "A person is at the gate.", System: "You are the guard.",
		Tools: guardTools, OnBehalfOf: autoOnBehalfOf, CorrelationID: "ev-1", Timeout: time.Minute,
		OnEvent: func(e defs.AIChatEvent) {
			if e.Tool != nil && e.Tool.State == "finished" {
				summaries = append(summaries, e.Tool.Summary)
			}
		},
	})
	require.NoError(t, err)
	require.Equal(t, "I switched the light on at the gate.", res.Text)
	require.Equal(t, []string{"look_live", "move_camera", "sound_siren", "set_light", "speak", "talk_with"}, toolNames(env.provider.cfg.Tools))
	require.Equal(t, []string{"Looked at Gate live", "Switched the light on at Gate for 30 s", "Shed has no siren", "search_events"}, summaries)

	// The picture reached the model; the camera without a siren was a
	// plain answer; a tool the job does not have was refused.
	require.Len(t, env.provider.results, 2)
	require.Len(t, env.provider.results[0][0].Images, 1)
	second := env.provider.results[1]
	require.False(t, second[0].IsError)
	require.False(t, second[1].IsError)
	require.Contains(t, second[1].Text, "has no siren")
	require.True(t, second[2].IsError)
	require.Equal(t, []string{"cam-gate:light:true"}, env.driver.seen())

	audit := taskAudit(t, "ev-1")
	require.Len(t, audit[auditActionAIToolCalled], 4)
	light := oneAudit(t, "ev-1", auditActionAILightSwitched)
	require.Equal(t, "notifications:claude-opus-5-5", light.ActorID)
	require.Equal(t, autoOnBehalfOf, light.Attributes["on_behalf_of"])
	require.Equal(t, "notifications:claude-opus-5-5", guardDetailOf(t, env.action(t, env.ptzCam, store.GuardActionLight)).ActorID)
}
