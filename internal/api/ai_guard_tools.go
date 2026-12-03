// Package api: the assistant's guard tools.
//
// Five tools let the assistant do what a guard at the screens can do:
// look at a camera now, turn a camera, switch a camera's light, sound
// its siren and say a sentence through its loudspeaker (speak, in
// ai_speak_tool.go). No setting gates them. In a person's conversation
// they need that person's permission; working on its own (auto
// investigations, smart notifications) the assistant has them all.
//
// Whatever is switched on is switched off again, and a camera the
// assistant turned on its own is sent back, by RunGuard. What has to
// be undone is a row in the database (camera_guard_actions), not a
// timer in memory, so it is still undone after a restart. A timed
// turn is the one thing the recorder times itself; the camera is told
// the same limit, so it stops even if the recorder's Stop never comes.
//
// A command the camera did not answer may still have been carried
// out. Only a camera's own refusal counts as "nothing happened"; after
// any other failure the switch-off or the way back stays planned.
package api //nolint:revive

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bluenviron/mediamtx/internal/ai"
	"github.com/bluenviron/mediamtx/internal/camvendor"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/logger"
	"github.com/bluenviron/mediamtx/internal/onvif"
	"github.com/bluenviron/mediamtx/internal/rbac"
	"github.com/bluenviron/mediamtx/internal/store"
)

// Fixed limits of the guard tools. They are not settings.
const (
	// guardPTZMaxMoveSeconds is the longest one pan, tilt or zoom runs.
	guardPTZMaxMoveSeconds = 5
	guardPTZMinMoveSeconds = 0.2
	// guardPTZReturnAfter is how long a camera the assistant turned on
	// its own stays turned before it is sent back.
	guardPTZReturnAfter = 2 * time.Minute
	// guardSirenMaxSeconds and guardLightMaxSeconds are the longest a
	// siren sounds and a light stays on from one call.
	guardSirenMaxSeconds     = 30
	guardSirenDefaultSeconds = 10
	guardLightMaxSeconds     = 300
	guardLightDefaultSeconds = 60
	// guardProbeMaxAge is how long what a camera said it has is believed.
	guardProbeMaxAge = 24 * time.Hour

	// guardProbeTimeout bounds asking one camera what it has.
	guardProbeTimeout = 6 * time.Second
	// guardCameraTimeout bounds one command to a camera.
	guardCameraTimeout = 8 * time.Second
	// guardStopTimeout bounds the Stop that ends a move. It runs on a
	// context of its own, so a cancelled turn still stops the camera.
	// A Stop the camera does not confirm is sent guardStopTries times.
	guardStopTimeout = 5 * time.Second
	guardStopTries   = 3
	// guardTick is how often RunGuard looks for something to undo.
	guardTick = time.Second
	// A camera that does not answer an undo is tried again every
	// guardUndoRetry for guardUndoGiveUp, then given up on.
	guardUndoRetry  = 5 * time.Second
	guardUndoGiveUp = 2 * time.Minute
	// guardProbeEvery is how often RunGuard looks for cameras it has
	// not asked yet, or not for guardProbeMaxAge.
	guardProbeEvery = time.Hour

	// guardReturnPreset is the camera preset the position is saved
	// under before the assistant turns a camera on its own.
	guardReturnPreset = "Raikada return"
)

// Audit actions of the guard tools. Each call also writes
// ai.tool.called like every tool.
const (
	auditActionAICameraMoved    = "ai.camera.moved"
	auditActionAICameraReturned = "ai.camera.returned"
	auditActionAISirenSounded   = "ai.siren.sounded"
	auditActionAISirenStopped   = "ai.siren.stopped"
	auditActionAILightSwitched  = "ai.light.switched"
	// ai.camera.spoke (auditActionAICameraSpoke) is beside the speak tool.
)

// guardTools are the tools that act on a camera, in a fixed order.
// aiTools ends with them, so every conversation and job has them.
var guardTools = []aiTool{
	{
		def: ai.ToolDef{
			Name: "look_live",
			Description: "Take one picture from a camera's live stream, as it is right now. " +
				"Use it to see what is happening at this moment; use get_frames for anything in the past.",
			Properties: map[string]any{
				"camera": prop("string", descCamera),
			},
			Required: []string{"camera"},
		},
		perm: rbac.PermCameraLiveView,
		run:  toolLookLive,
	},
	{
		def: ai.ToolDef{
			Name: "move_camera",
			Description: "Turn a camera that can pan, tilt or zoom (list_cameras shows \"move\" for it). " +
				"Give only the camera to list its presets without moving it. Give \"preset\" to go to a saved position, " +
				"or pan, tilt and zoom speeds with \"seconds\" to turn it for a moment; it always stops afterwards. " +
				"Look with look_live after moving to see where it points. A camera with no such ability is left alone and the result says so.",
			Properties: map[string]any{
				"camera":  prop("string", descCamera),
				"preset":  prop("string", "A preset's name or token, or \"home\" for the camera's home position."),
				"pan":     prop("number", "Speed and direction of the turn sideways, -1 (left) to 1 (right)."),
				"tilt":    prop("number", "Speed and direction of the turn up or down, -1 (down) to 1 (up)."),
				"zoom":    prop("number", "Speed and direction of the zoom, -1 (out) to 1 (in)."),
				"seconds": prop("number", "How long a pan, tilt or zoom runs, 0.2 to 5. Default 1."),
			},
			Required: []string{"camera"},
		},
		perm:         rbac.PermCameraPTZ,
		run:          toolMoveCamera,
		acts:         true,
		afterRestart: moveAfterRestart,
	},
	{
		def: ai.ToolDef{
			Name: "sound_siren",
			Description: "Sound the camera's siren or alarm output for a number of seconds; it stops by itself. " +
				"It is loud and the whole street hears it: only for someone plainly doing harm right now, or when the person you are helping asks. " +
				"Give 0 seconds to stop it now. A camera with no siren is left alone and the result says so.",
			Properties: map[string]any{
				"camera":  prop("string", descCamera),
				"seconds": prop("integer", "How long it sounds, 0 to 30. Default 10. 0 stops it now."),
			},
			Required: []string{"camera"},
		},
		perm:         rbac.PermCameraOutput,
		run:          toolSoundSiren,
		acts:         true,
		afterRestart: sirenAfterRestart,
	},
	{
		def: ai.ToolDef{
			Name: "set_light",
			Description: "Switch the camera's light on for a number of seconds (it goes off by itself), or off now. " +
				"A camera with no light is left alone and the result says so.",
			Properties: map[string]any{
				"camera":  prop("string", descCamera),
				"on":      prop("boolean", "true to switch it on, false to switch it off."),
				"seconds": prop("integer", "How long it stays on, 1 to 300. Default 60. Used only when on is true."),
			},
			Required: []string{"camera", "on"},
		},
		perm:         rbac.PermCameraOutput,
		run:          toolSetLight,
		acts:         true,
		afterRestart: lightAfterRestart,
	},
	speakTool,
	talkWithTool,
}

// guardState is what the guard tools keep in memory for one API: a
// lock per camera, so two turns cannot fight over one camera, and how
// often an undo has failed. Nothing here decides when something is
// undone; that is in the database.
type guardState struct {
	mu      sync.Mutex
	cameras map[string]*sync.Mutex
	retries map[string]*guardRetry
	// undoing are the rows an undo is running for now, and undos
	// counts them, so each row has one at a time and RunGuard can wait
	// for them when it stops.
	undoing map[string]bool
	undos   sync.WaitGroup
	// now is the clock and after is how a timed move waits; tests
	// replace them.
	now   func() time.Time
	after func(time.Duration) <-chan time.Time
}

// guardRetry is an undo the camera did not answer.
type guardRetry struct {
	first, next time.Time
}

// retryOf returns what is remembered of failed undos of a row, or nil.
// A record older than the row's time is from before a tool planned the
// row anew; it is dropped, so the new plan gets all its attempts. The
// caller holds g.mu.
func (g *guardState) retryOf(key string, undoAt time.Time) *guardRetry {
	retry := g.retries[key]
	if retry != nil && retry.first.Before(undoAt) {
		delete(g.retries, key)
		return nil
	}
	return retry
}

var (
	guardStatesMu sync.Mutex
	guardStates   = map[*API]*guardState{}
)

func (a *API) guard() *guardState {
	guardStatesMu.Lock()
	defer guardStatesMu.Unlock()
	g := guardStates[a]
	if g == nil {
		g = &guardState{
			cameras: map[string]*sync.Mutex{}, retries: map[string]*guardRetry{}, undoing: map[string]bool{},
			now: time.Now, after: time.After,
		}
		guardStates[a] = g
	}
	return g
}

// lock takes a camera for one guard action and returns the unlock.
func (g *guardState) lock(cameraID string) func() {
	g.mu.Lock()
	m := g.cameras[cameraID]
	if m == nil {
		m = &sync.Mutex{}
		g.cameras[cameraID] = m
	}
	g.mu.Unlock()
	m.Lock()
	return m.Unlock
}

func (g *guardState) clock() time.Time {
	g.mu.Lock()
	now := g.now
	g.mu.Unlock()
	return now()
}

// guardActionDetail is detail_json of a camera_guard_actions row:
// what the undo needs, and who to record it under.
type guardActionDetail struct {
	// Output is the siren or light to switch off.
	Output *camvendor.Output `json:"output,omitempty"`
	// PresetToken is the preset a turned camera goes back to; Home
	// means its home position instead (the position could not be saved).
	PresetToken string `json:"preset_token"`
	Home        bool   `json:"home"`
	// Unconfirmed marks a switch-off planned because a switch-on got no
	// answer: the output may or may not be on.
	Unconfirmed   bool   `json:"unconfirmed,omitempty"`
	ActorID       string `json:"actor_id"`
	CorrelationID string `json:"correlation_id"`
	OnBehalfOf    string `json:"on_behalf_of"`
}

func (t *aiToolbox) guardDetail() guardActionDetail {
	return guardActionDetail{ActorID: t.actorID, CorrelationID: t.correlationID, OnBehalfOf: t.onBehalfOf}
}

func (d guardActionDetail) json() string {
	b, err := json.Marshal(d)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// onItsOwn reports whether nobody asked: the assistant is working as
// auto investigations or smart notifications.
func (t *aiToolbox) onItsOwn() bool { return t.onBehalfOf == autoOnBehalfOf }

// guardAudit writes one of the ai.camera.*, ai.siren.* and ai.light.*
// entries.
func (a *API) guardAudit(d guardActionDetail, sourceIP, action, cameraID string, outcome defs.AuditOutcome, attrs map[string]string) {
	if attrs == nil {
		attrs = map[string]string{}
	}
	attrs["on_behalf_of"] = d.OnBehalfOf
	a.emitAudit(defs.AuditLogEntryInput{
		ActorKind:     defs.AuditActorKindAI,
		ActorID:       d.ActorID,
		Action:        action,
		Outcome:       outcome,
		ResourceKind:  "camera",
		ResourceID:    cameraID,
		CorrelationID: d.CorrelationID,
		SourceIP:      sourceIP,
		Attributes:    attrs,
	})
}

// guardCameraRow finds the camera a tool was given.
func (t *aiToolbox) guardCameraRow(ctx context.Context, id string) (*store.Camera, string, error) {
	if id == "" {
		return nil, "", errors.New("give the camera's id, from list_cameras")
	}
	if t.api.Store == nil {
		return nil, "", errors.New("the camera list is not available")
	}
	row, err := t.api.Store.Cameras.GetByID(ctx, id)
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, store.ErrCameraNotFound) || (err == nil && row == nil) {
		return nil, "", errors.New("there is no camera with that id; call list_cameras for the ids")
	}
	if err != nil {
		return nil, "", err
	}
	name := row.DisplayName
	if name == "" {
		name = row.Name
	}
	if name == "" {
		name = id
	}
	return row, name, nil
}

// guardUnsupported is the result for a camera that lacks the ability:
// not an error, a plain statement, and nothing was done.
func guardUnsupported(attrs map[string]string, text, summary string) (ai.ToolResult, map[string]string, error) {
	attrs["result"] = "unsupported"
	return ai.ToolResult{Text: text, Summary: summary}, attrs, nil
}

func guardFailed(attrs map[string]string, err error) (ai.ToolResult, map[string]string, error) {
	attrs["result"] = "failed"
	return ai.ToolResult{}, attrs, err
}

func fmtNumber(f float64) string { return strconv.FormatFloat(f, 'g', -1, 64) }

// ---- look_live ----

func toolLookLive(ctx context.Context, t *aiToolbox, in json.RawMessage) (ai.ToolResult, map[string]string, error) {
	var args struct{ Camera string }
	if err := decodeToolInput(in, &args); err != nil {
		return ai.ToolResult{}, nil, err
	}
	attrs := map[string]string{"camera": args.Camera}
	_, name, err := t.guardCameraRow(ctx, args.Camera)
	if err != nil {
		return guardFailed(attrs, err)
	}
	noPicture := fmt.Errorf("The recorder could not get a picture from %s just now.", name) //nolint:revive,staticcheck
	t.api.mutex.RLock()
	capture := t.api.snapshotCapture
	t.api.mutex.RUnlock()
	if capture == nil {
		return guardFailed(attrs, noPicture)
	}
	cctx, cancel := context.WithTimeout(ctx, guardCameraTimeout)
	raw, err := capture(cctx, args.Camera)
	cancel()
	if err != nil || len(raw) == 0 {
		return guardFailed(attrs, noPicture)
	}
	jpg, err := scaleDownJPEG(raw, aiFrameWidth)
	if err != nil {
		return guardFailed(attrs, noPicture)
	}
	now := t.api.guard().clock()
	t.observeFrames("ai_live", args.Camera, now, now, 1)
	attrs["result"] = "ok"
	return ai.ToolResult{
		Text:    toJSONText(map[string]any{"camera": args.Camera, "at": now.Local().Format(time.RFC3339)}),
		Images:  [][]byte{jpg},
		Frames:  1,
		Summary: "Looked at " + name + " live",
	}, attrs, nil
}

// ---- move_camera ----

// guardPresetNames lists a camera's presets for the model, without the
// one the recorder keeps for itself.
func guardPresetNames(presets []onvif.PTZPreset) []string {
	names := []string{}
	for _, p := range presets {
		if strings.EqualFold(p.Name, guardReturnPreset) {
			continue
		}
		if p.Name != "" {
			names = append(names, p.Name)
		} else {
			names = append(names, p.Token)
		}
	}
	return names
}

// guardFindPreset picks the preset a model asked for. A name is
// looked for first, as written and then whatever its case, over all
// presets; only then is the word taken as a token. So a preset named
// "2" is not mistaken for another preset whose token is "2".
func guardFindPreset(presets []onvif.PTZPreset, asked string) (onvif.PTZPreset, bool) {
	for _, match := range []func(onvif.PTZPreset) bool{
		func(p onvif.PTZPreset) bool { return p.Name != "" && p.Name == asked },
		func(p onvif.PTZPreset) bool { return p.Name != "" && strings.EqualFold(p.Name, asked) },
		func(p onvif.PTZPreset) bool { return p.Token == asked },
	} {
		for _, p := range presets {
			if match(p) {
				return p, true
			}
		}
	}
	return onvif.PTZPreset{}, false
}

// guardPTZRefused reports whether a PTZ error is the camera's own
// answer that it will not do it (a fault, a rejected sign-in, a bad
// request), so it did not move. No answer, a late one or a cancelled
// request is not that: the camera may have moved.
func guardPTZRefused(err error) bool {
	if err == nil {
		return false
	}
	var fault *onvif.SOAPFault
	return errors.As(err, &fault) || strings.HasPrefix(err.Error(), "authentication required") || strings.HasPrefix(err.Error(), "HTTP 4")
}

// guardMoveArgs is the input of move_camera.
type guardMoveArgs struct {
	Camera, Preset           string
	Pan, Tilt, Zoom, Seconds *float64
}

// guardMove is what a move_camera call asks for, checked.
type guardMove struct {
	// preset is the saved position to go to; empty for a timed turn or
	// a call that only lists the presets.
	preset string
	// speeds says pan, tilt or zoom was given: a timed turn.
	speeds          bool
	pan, tilt, zoom float64
	// seconds is how long a timed turn runs, cut to the longest allowed.
	seconds float64
}

// asked checks what a move_camera call asks for before a camera is
// touched. A call it refuses did nothing.
func (args guardMoveArgs) asked() (guardMove, error) {
	m := guardMove{
		preset:  strings.TrimSpace(args.Preset),
		speeds:  args.Pan != nil || args.Tilt != nil || args.Zoom != nil,
		seconds: 1,
	}
	switch {
	case m.preset != "" && m.speeds:
		return m, errors.New("give a preset, or pan, tilt and zoom, not both")
	case m.speeds:
		for _, v := range []struct {
			name string
			in   *float64
			out  *float64
		}{{"pan", args.Pan, &m.pan}, {"tilt", args.Tilt, &m.tilt}, {"zoom", args.Zoom, &m.zoom}} {
			if v.in == nil {
				continue
			}
			if math.IsNaN(*v.in) || *v.in < -1 || *v.in > 1 {
				return m, fmt.Errorf("%s must be from -1 to 1", v.name)
			}
			*v.out = *v.in
		}
		if m.pan == 0 && m.tilt == 0 && m.zoom == 0 {
			return m, errors.New("give at least one of pan, tilt and zoom that is not 0")
		}
		if args.Seconds != nil {
			m.seconds = *args.Seconds
		}
		if math.IsNaN(m.seconds) || m.seconds < guardPTZMinMoveSeconds {
			return m, fmt.Errorf("seconds must be from %s to %d", fmtNumber(guardPTZMinMoveSeconds), guardPTZMaxMoveSeconds)
		}
		if m.seconds > guardPTZMaxMoveSeconds {
			// Cut to the longest a move may run; the result says so.
			m.seconds = guardPTZMaxMoveSeconds
		}
	}
	return m, nil
}

func toolMoveCamera(ctx context.Context, t *aiToolbox, in json.RawMessage) (ai.ToolResult, map[string]string, error) {
	var args guardMoveArgs
	if err := decodeToolInput(in, &args); err != nil {
		return ai.ToolResult{}, nil, err
	}
	attrs := map[string]string{"camera": args.Camera}
	_, name, err := t.guardCameraRow(ctx, args.Camera)
	if err != nil {
		return guardFailed(attrs, err)
	}
	a := t.api

	// What was asked, checked before the camera is touched.
	move, err := args.asked()
	if err != nil {
		return guardFailed(attrs, err)
	}
	speeds, preset := move.speeds, move.preset
	pan, tilt, zoom, seconds := move.pan, move.tilt, move.zoom, move.seconds
	switch {
	case preset != "":
		attrs["preset"] = preset
	case speeds:
		attrs["pan"], attrs["tilt"], attrs["zoom"], attrs["seconds"] = fmtNumber(pan), fmtNumber(tilt), fmtNumber(zoom), fmtNumber(seconds)
	}

	pc, profile, err := a.ptzFor(ctx, args.Camera)
	switch {
	case errors.Is(err, errPTZNotCapable), errors.Is(err, errPTZNoXAddr):
		return guardUnsupported(attrs, name+" cannot be moved: it is not a camera that pans, tilts or zooms. Nothing was done.", name+" cannot be moved")
	case errors.Is(err, errPTZNoCamera):
		return guardFailed(attrs, errors.New("there is no camera with that id; call list_cameras for the ids"))
	case err != nil:
		return guardFailed(attrs, fmt.Errorf("the recorder cannot move %s: %s", name, err.Error()))
	}

	unlock := a.guard().lock(args.Camera)
	defer unlock()

	// Each call to the camera gets its own time, so a slow answer to
	// one does not use up the time of the next.
	presetsNow := func() ([]onvif.PTZPreset, error) {
		cctx, cancel := context.WithTimeout(ctx, guardCameraTimeout)
		defer cancel()
		return pc.GetPresets(cctx, profile)
	}

	// Only the camera: say where it can go, and move nothing.
	if preset == "" && !speeds {
		presets, perr := presetsNow()
		if perr != nil {
			return guardFailed(attrs, fmt.Errorf("%s did not answer: %s", name, perr.Error()))
		}
		names := guardPresetNames(presets)
		// "listed" tells an instruction's turn that nothing was moved.
		attrs["result"], attrs["listed"] = "ok", "presets"
		return ai.ToolResult{
			Text:    toJSONText(map[string]any{"camera": args.Camera, "presets": names}),
			Summary: fmt.Sprintf("Listed %d presets of %s", len(names), name),
		}, attrs, nil
	}

	// Which preset, before anything is saved or moved. "home" is the
	// camera's home position unless the camera has a preset of that name.
	home := false
	var target onvif.PTZPreset
	if preset != "" {
		askedHome := strings.EqualFold(preset, "home")
		presets, perr := presetsNow()
		found := false
		if perr == nil {
			target, found = guardFindPreset(presets, preset)
		}
		switch {
		case found:
		case askedHome:
			home = true
		case perr != nil:
			return guardFailed(attrs, fmt.Errorf("%s did not answer: %s", name, perr.Error()))
		default:
			return guardFailed(attrs, fmt.Errorf("%s has no preset %q; it has: %s", name, preset, strings.Join(append(guardPresetNames(presets), "home"), ", ")))
		}
	}

	now := a.guard().clock()
	var returnsAt time.Time
	newReturn := false
	if t.onItsOwn() {
		// Nobody asked for this move, so the camera goes back afterwards.
		returnsAt = now.Add(guardPTZReturnAfter)
		row, gerr := a.Store.CameraCapabilities.GetGuardAction(ctx, args.Camera, store.GuardActionPTZReturn)
		if gerr != nil {
			return guardFailed(attrs, gerr)
		}
		if row == nil {
			// The first such move: remember where the camera points now.
			detail := t.guardDetail()
			detail.PresetToken = a.guardSavePosition(ctx, pc, profile)
			detail.Home = detail.PresetToken == ""
			row = &store.CameraGuardAction{CameraID: args.Camera, Kind: store.GuardActionPTZReturn, DetailJSON: detail.json(), CreatedAt: now}
			newReturn = true
		}
		// A later move only pushes the time; where to go back to stays.
		row.UndoAt = returnsAt
		if perr := a.Store.CameraCapabilities.PutGuardAction(ctx, row); perr != nil {
			return guardFailed(attrs, perr)
		}
	}

	// turned is true when a timed turn was started for certain.
	var moved, to, summary string
	turned := false
	switch {
	case home:
		cctx, cancel := context.WithTimeout(ctx, guardCameraTimeout)
		err = pc.GotoHome(cctx, profile)
		cancel()
		moved, to, summary = "to its home position", "home", "Moved "+name+" to its home position"
	case preset != "":
		cctx, cancel := context.WithTimeout(ctx, guardCameraTimeout)
		err = pc.GotoPreset(cctx, profile, target.Token)
		cancel()
		label := target.Name
		if label == "" {
			label = target.Token
		}
		moved, to, summary = "to preset "+label, "preset "+label, "Moved "+name+" to preset "+label
	default:
		turned, err = a.guardTimedMove(ctx, pc, profile, pan, tilt, zoom, seconds)
		to = fmt.Sprintf("pan %s, tilt %s, zoom %s for %s s", fmtNumber(pan), fmtNumber(tilt), fmtNumber(zoom), fmtNumber(seconds))
		moved, summary = to, "Moved "+name
	}
	if !t.onItsOwn() && (err == nil || turned) {
		// A person decided where the camera points: no going back.
		a.personMovedCamera(context.WithoutCancel(ctx), args.Camera)
	}
	if err != nil {
		audit := map[string]string{"to": to, "error": err.Error()}
		var fail error
		switch {
		case !turned && guardPTZRefused(err):
			// The camera said no, so it did not move.
			if newReturn {
				// There is nowhere to go back from.
				_, _ = a.Store.CameraCapabilities.DeleteGuardAction(context.WithoutCancel(ctx), args.Camera, store.GuardActionPTZReturn)
			}
			audit["moved"] = "no"
			fail = fmt.Errorf("%s did not move: %s", name, err.Error())
		case turned:
			audit["moved"] = "yes"
			fail = fmt.Errorf("%s started turning, then something went wrong: %s", name, err.Error())
		default:
			// No answer is not a no. A way back that was planned stays
			// planned: going back to where it already is does no harm.
			audit["moved"] = "unknown"
			fail = fmt.Errorf("%s did not confirm the move, so it may or may not have moved: %s", name, err.Error())
		}
		if audit["moved"] != "no" && !returnsAt.IsZero() {
			audit["returns_at"] = returnsAt.UTC().Format(time.RFC3339)
			fail = fmt.Errorf("%s; it is sent back at %s all the same", fail.Error(), returnsAt.Local().Format("15:04"))
		}
		a.guardAudit(t.guardDetail(), t.sourceIP, auditActionAICameraMoved, args.Camera, defs.AuditOutcomeFailure, audit)
		return guardFailed(attrs, fail)
	}

	out := map[string]any{"camera": args.Camera, "moved": moved}
	audit := map[string]string{"to": to}
	if !returnsAt.IsZero() {
		out["returns_at"] = returnsAt.Local().Format(time.RFC3339)
		audit["returns_at"] = returnsAt.UTC().Format(time.RFC3339)
		summary += "; it goes back at " + returnsAt.Local().Format("15:04")
	}
	a.guardAudit(t.guardDetail(), t.sourceIP, auditActionAICameraMoved, args.Camera, defs.AuditOutcomeSuccess, audit)
	attrs["result"] = "ok"
	return ai.ToolResult{Text: toJSONText(out), Summary: summary}, attrs, nil
}

// guardSavePosition saves where the camera points now as the preset
// the recorder keeps for this, over the one of that name if the camera
// already has it. It returns the preset's token, or "" when the
// position could not be saved (the way back is then the home position).
func (a *API) guardSavePosition(ctx context.Context, pc PTZController, profile string) string {
	existing := ""
	pctx, pcancel := context.WithTimeout(ctx, guardCameraTimeout)
	presets, err := pc.GetPresets(pctx, profile)
	pcancel()
	if err == nil {
		for _, p := range presets {
			if strings.EqualFold(p.Name, guardReturnPreset) && p.Token != "" {
				existing = p.Token
				break
			}
		}
	}
	var token string
	sctx, scancel := context.WithTimeout(ctx, guardCameraTimeout)
	defer scancel()
	if existing != "" {
		token, err = pc.SetPresetAt(sctx, profile, existing, guardReturnPreset)
	} else {
		token, err = pc.SetPreset(sctx, profile, guardReturnPreset)
	}
	if err != nil {
		return ""
	}
	return token
}

// guardTimedMove turns the camera for a moment and then stops it. The
// camera is given the time as its own limit, so it stops by itself if
// the recorder's Stop never reaches it or the recorder goes down while
// it turns. The Stop is always sent, on a context of its own, so a
// turn that is cancelled or times out part way does not leave the
// camera turning; after a turn that started it is sent again when the
// camera does not confirm it. turned reports whether the camera
// confirmed that it started.
func (a *API) guardTimedMove(ctx context.Context, pc PTZController, profile string, pan, tilt, zoom, seconds float64) (turned bool, err error) {
	g := a.guard()
	g.mu.Lock()
	after := g.after
	g.mu.Unlock()
	limit := time.Duration(seconds * float64(time.Second))
	mctx, cancel := context.WithTimeout(ctx, guardCameraTimeout)
	err = pc.ContinuousMoveFor(mctx, profile, pan, tilt, zoom, limit)
	cancel()
	turned = err == nil
	tries := 1
	if turned {
		tries = guardStopTries
		select {
		case <-after(limit):
		case <-ctx.Done():
			err = ctx.Err()
		}
	}
	var serr error
	for i := 0; i < tries; i++ {
		sctx, scancel := context.WithTimeout(context.Background(), guardStopTimeout)
		serr = pc.Stop(sctx, profile)
		scancel()
		if serr == nil {
			break
		}
	}
	if serr != nil && err == nil {
		err = fmt.Errorf("it was told to stop and did not confirm: %w", serr)
	}
	return turned, err
}

// ---- outputs: what a camera has ----

// guardCameraHost is the address a camera row is reached at, without
// a port, in lower case.
func guardCameraHost(row *store.Camera) string {
	for _, raw := range []string{row.SourceURL, row.OnvifXAddr} {
		if u, err := url.Parse(raw); err == nil && u.Hostname() != "" {
			return strings.ToLower(u.Hostname())
		}
	}
	return ""
}

// guardVendorCamera describes a camera to its drivers. It has the
// fields a talk gives them, the ONVIF address, and which channel of
// its device the camera is: the channel in its stream URL, or, when
// the URL names none, whether another camera is at the same address.
func (a *API) guardVendorCamera(ctx context.Context, row *store.Camera) camvendor.Camera {
	id := row.ID
	cam := camvendor.Camera{ID: id, Manufacturer: row.Manufacturer, Model: row.Model}
	if row.SourceType != "rtsp" && row.SourceType != "rtsps" && row.SourceType != "onvif" {
		// Not a camera the recorder connects to: no driver can reach it.
		return cam
	}
	cam.OnvifXAddr = row.OnvifXAddr
	if u, err := url.Parse(row.SourceURL); err == nil {
		cam.Host = u.Hostname()
	}
	if cam.Host == "" && row.OnvifXAddr != "" {
		if u, err := url.Parse(row.OnvifXAddr); err == nil {
			cam.Host = u.Hostname()
		}
	}
	if u, err := url.Parse(row.SourceURL); err == nil {
		if n, cerr := strconv.Atoi(u.Query().Get("channel")); cerr == nil && n > 0 {
			cam.Channel = n
		}
	}
	if cam.Channel == 0 && cam.Host != "" && a.Store != nil {
		if others, err := a.Store.Cameras.List(ctx, store.ListCamerasFilter{Limit: 500}); err == nil {
			for _, o := range others {
				if o.ID != id && guardCameraHost(o) == strings.ToLower(cam.Host) {
					cam.HostShared = true
					break
				}
			}
		}
	}
	if a.CamerasService == nil {
		return cam
	}
	// The URL carries the camera's password and must never be logged.
	stream := func(c context.Context) (string, error) {
		u, err := a.CamerasService.MaterializeRTSPURL(c, id)
		if err != nil {
			return "", err
		}
		if !strings.HasPrefix(u, "rtsp://") && !strings.HasPrefix(u, "rtsps://") {
			return "", nil
		}
		return u, nil
	}
	cam.StreamURL = stream
	cam.Credentials = func(c context.Context) (string, string, error) {
		if username, password, err := a.CamerasService.PlaintextCredentials(c, id); err == nil && username != "" {
			return username, password, nil
		}
		raw, err := stream(c)
		if err != nil {
			return "", "", err
		}
		u, err := url.Parse(raw)
		if err != nil || u.User == nil {
			return "", "", errors.New("camera has no credentials")
		}
		password, _ := u.User.Password()
		return u.User.Username(), password, nil
	}
	return cam
}

func parseGuardOutputs(raw string) []camvendor.Output {
	var out []camvendor.Output
	if raw == "" || json.Unmarshal([]byte(raw), &out) != nil {
		return nil
	}
	return out
}

// guardProbe asks a camera's drivers what it has that can be switched,
// its maker's driver first; the first driver offering a kind wins that
// kind. asked is false when a driver could not reach the camera, so
// the answer may be incomplete; cause then says why, for people.
func (a *API) guardProbe(ctx context.Context, row *store.Camera) (outs []camvendor.Output, asked bool, cause string) {
	cam := a.guardVendorCamera(ctx, row)
	if cam.Host == "" && cam.OnvifXAddr == "" {
		return nil, true, ""
	}
	pctx, cancel := context.WithTimeout(ctx, guardProbeTimeout)
	defer cancel()
	// A camera added by its stream URL has no make on record: find out.
	cam = a.vendors().Identified(pctx, cam)
	asked = true
	have := map[camvendor.OutputKind]bool{}
	var notes []string
	for _, d := range a.vendors().For(cam) {
		sw, can := d.(camvendor.Switcher)
		if !can {
			continue
		}
		found, err := sw.ProbeOutputs(pctx, cam)
		switch {
		case err == nil:
			for _, o := range found {
				if (o.Kind != camvendor.OutputSiren && o.Kind != camvendor.OutputLight) || have[o.Kind] {
					continue
				}
				if o.Via == "" {
					o.Via = d.ID()
				}
				have[o.Kind] = true
				outs = append(outs, o)
			}
		case errors.Is(err, camvendor.ErrUnsupported):
		default:
			asked = false
			// Switcher errors are safe to show by contract.
			notes = append(notes, d.Name()+": "+err.Error())
		}
	}
	return outs, asked, strings.Join(notes, "; ")
}

// guardOutputs returns what a camera has that can be switched: the
// stored answer while it is fresh, otherwise the camera is asked and
// the answer stored (an empty one too). A camera that could not be
// asked is not stored; its last known answer is used if there is one.
func (a *API) guardOutputs(ctx context.Context, row *store.Camera) ([]camvendor.Output, error) {
	now := a.guard().clock()
	stored, at, err := a.Store.CameraCapabilities.GetGuardOutputs(ctx, row.ID)
	if err != nil {
		return nil, err
	}
	if !at.IsZero() && now.Sub(at) < guardProbeMaxAge {
		return parseGuardOutputs(stored), nil
	}
	outs, asked, cause := a.guardProbe(ctx, row)
	switch {
	case asked:
		b, merr := json.Marshal(outs)
		if merr != nil || outs == nil {
			b = []byte("[]")
		}
		if serr := a.Store.CameraCapabilities.SetGuardOutputs(ctx, row.ID, string(b), now); serr != nil {
			return nil, serr
		}
		return outs, nil
	case !at.IsZero():
		return parseGuardOutputs(stored), nil
	case len(outs) > 0:
		return outs, nil
	}
	return nil, errors.New(cause)
}

// guardCan lists what the guard tools can do with a camera, from what
// is stored and, for the loudspeaker, from what the camera last said
// when asked whether it can be talked to. It never asks the camera.
func (a *API) guardCan(ctx context.Context, cameraID string) []string {
	can := []string{"look"}
	if a.Store == nil {
		return can
	}
	if caps, err := a.Store.CameraCapabilities.Get(ctx, cameraID); err == nil && caps.HasPTZ {
		can = append(can, "move")
	}
	if stored, _, err := a.Store.CameraCapabilities.GetGuardOutputs(ctx, cameraID); err == nil {
		outs := parseGuardOutputs(stored)
		for _, kind := range []camvendor.OutputKind{camvendor.OutputSiren, camvendor.OutputLight} {
			for _, o := range outs {
				if o.Kind == kind {
					can = append(can, string(kind))
					break
				}
			}
		}
	}
	if speaks, _ := a.talk.known(cameraID); speaks {
		can = append(can, "speak")
	}
	return can
}

// guardSetOutput switches one output through the driver that found it.
func (a *API) guardSetOutput(ctx context.Context, row *store.Camera, out camvendor.Output, on bool) error {
	sw, can := a.vendors().ByID(out.Via).(camvendor.Switcher)
	if !can {
		// Nothing was sent to the camera.
		return &camvendor.RefusedError{Msg: "the recorder no longer has the driver that switches it"}
	}
	cctx, cancel := context.WithTimeout(ctx, guardCameraTimeout)
	defer cancel()
	return sw.SetOutput(cctx, a.guardVendorCamera(cctx, row), out, on)
}

// guardOutput is one use of sound_siren or set_light.
type guardOutput struct {
	kind camvendor.OutputKind
	// action is the row kind in camera_guard_actions.
	action string
	// noun is what the output is called: "siren", "light".
	noun string
	on   bool
	// seconds is how long it stays on; used when on.
	seconds int
}

// switchedOn is the audit entry of switching this output on.
func (g guardOutput) switchedOn(via string) (string, map[string]string) {
	attrs := map[string]string{"seconds": strconv.Itoa(g.seconds), "via": via}
	if g.kind == camvendor.OutputSiren {
		return auditActionAISirenSounded, attrs
	}
	attrs["on"], attrs["why"] = "true", "asked"
	return auditActionAILightSwitched, attrs
}

// switchOutput switches a camera's siren or light. Switched on, it
// first stores when to switch it off again, so a crash in between
// cannot leave it on. A switch-on the camera refused leaves nothing
// to switch off; one it did not answer may have worked, so the
// recorder then switches the output off at once (RunGuard, with its
// retries). It reports whether the camera has the output.
func (t *aiToolbox) switchOutput(ctx context.Context, row *store.Camera, name string, g guardOutput) (out camvendor.Output, until time.Time, supported bool, err error) {
	a := t.api
	unlock := a.guard().lock(row.ID)
	defer unlock()

	outs, err := a.guardOutputs(ctx, row)
	if err != nil {
		return out, until, true, fmt.Errorf("the recorder could not ask %s what it has (%s)", name, err.Error())
	}
	found := false
	for _, o := range outs {
		if o.Kind == g.kind {
			out, found = o, true
			break
		}
	}
	if !found {
		return out, until, false, nil
	}

	repo := a.Store.CameraCapabilities
	before, err := repo.GetGuardAction(ctx, row.ID, g.action)
	if err != nil {
		return out, until, true, err
	}
	if !g.on {
		if err = a.guardSetOutput(ctx, row, out, false); err != nil {
			return out, until, true, fmt.Errorf("the %s at %s could not be switched off: %s", g.noun, name, err.Error())
		}
		_, _ = repo.DeleteGuardAction(ctx, row.ID, g.action)
		return out, until, true, nil
	}

	until = a.guard().clock().Add(time.Duration(g.seconds) * time.Second)
	detail := t.guardDetail()
	detail.Output = &out
	if err = repo.PutGuardAction(ctx, &store.CameraGuardAction{
		CameraID: row.ID, Kind: g.action, DetailJSON: detail.json(), UndoAt: until,
	}); err != nil {
		return out, until, true, err
	}
	if err = a.guardSetOutput(ctx, row, out, true); err != nil {
		bg := context.WithoutCancel(ctx)
		action, attrs := g.switchedOn(out.Via)
		attrs["error"] = err.Error()
		fail := fmt.Errorf("the %s at %s could not be switched on: %s", g.noun, name, err.Error())
		switch {
		case before != nil:
			// It may be on all the same when it was on before; that
			// earlier switch-off stays planned.
			_ = repo.PutGuardAction(bg, before)
		case camvendor.NotDone(err):
			// The camera said no: there is nothing to switch off.
			_, _ = repo.DeleteGuardAction(bg, row.ID, g.action)
		default:
			// No answer is not a no: it may be on. The switch-off stays
			// planned and is brought forward to now.
			detail.Unconfirmed = true
			_ = repo.PutGuardAction(bg, &store.CameraGuardAction{
				CameraID: row.ID, Kind: g.action, DetailJSON: detail.json(), UndoAt: a.guard().clock(),
			})
			attrs["switch_off"] = "planned"
			fail = fmt.Errorf("the %s at %s did not confirm that it switched on (%s); the recorder is switching it off in case it did",
				g.noun, name, err.Error())
		}
		a.guardAudit(t.guardDetail(), t.sourceIP, action, row.ID, defs.AuditOutcomeFailure, attrs)
		return out, until, true, fail
	}
	return out, until, true, nil
}

// toolSeconds reads a whole number of seconds a model gave, which may
// arrive as 10 or 10.0.
func toolSeconds(in *float64, def int) (int, error) {
	if in == nil {
		return def, nil
	}
	if math.IsNaN(*in) || math.IsInf(*in, 0) || *in < 0 {
		return 0, errors.New("seconds cannot be negative")
	}
	return int(math.Round(math.Min(*in, 1e6))), nil
}

// ---- sound_siren ----

func toolSoundSiren(ctx context.Context, t *aiToolbox, in json.RawMessage) (ai.ToolResult, map[string]string, error) {
	var args struct {
		Camera  string
		Seconds *float64
	}
	if err := decodeToolInput(in, &args); err != nil {
		return ai.ToolResult{}, nil, err
	}
	attrs := map[string]string{"camera": args.Camera}
	row, name, err := t.guardCameraRow(ctx, args.Camera)
	if err != nil {
		return guardFailed(attrs, err)
	}
	seconds, err := toolSeconds(args.Seconds, guardSirenDefaultSeconds)
	if err != nil {
		return guardFailed(attrs, err)
	}
	if seconds > guardSirenMaxSeconds {
		// Cut to the longest it may sound; the result says so.
		seconds = guardSirenMaxSeconds
	}
	attrs["seconds"] = strconv.Itoa(seconds)

	out, until, supported, err := t.switchOutput(ctx, row, name, guardOutput{
		kind: camvendor.OutputSiren, action: store.GuardActionSiren, noun: "siren", on: seconds > 0, seconds: seconds,
	})
	switch {
	case err != nil:
		return guardFailed(attrs, err)
	case !supported:
		return guardUnsupported(attrs, name+" has no siren the recorder can sound. Nothing was done.", name+" has no siren")
	}
	attrs["result"] = "ok"
	if seconds == 0 {
		t.api.guardAudit(t.guardDetail(), t.sourceIP, auditActionAISirenStopped, args.Camera, defs.AuditOutcomeSuccess,
			map[string]string{"why": "asked", "via": out.Via})
		return ai.ToolResult{
			Text:    toJSONText(map[string]any{"camera": args.Camera, "siren": "off"}),
			Summary: "Stopped the siren at " + name,
		}, attrs, nil
	}
	t.api.guardAudit(t.guardDetail(), t.sourceIP, auditActionAISirenSounded, args.Camera, defs.AuditOutcomeSuccess,
		map[string]string{"seconds": strconv.Itoa(seconds), "via": out.Via})
	return ai.ToolResult{
		Text: toJSONText(map[string]any{
			"camera": args.Camera, "siren": "on", "seconds": seconds, "until": until.Local().Format(time.RFC3339),
		}),
		Summary: fmt.Sprintf("Sounded the siren at %s for %d s", name, seconds),
	}, attrs, nil
}

// ---- set_light ----

func toolSetLight(ctx context.Context, t *aiToolbox, in json.RawMessage) (ai.ToolResult, map[string]string, error) {
	var args struct {
		Camera  string
		On      *bool
		Seconds *float64
	}
	if err := decodeToolInput(in, &args); err != nil {
		return ai.ToolResult{}, nil, err
	}
	attrs := map[string]string{"camera": args.Camera}
	row, name, err := t.guardCameraRow(ctx, args.Camera)
	if err != nil {
		return guardFailed(attrs, err)
	}
	if args.On == nil {
		return guardFailed(attrs, errors.New("give on: true to switch the light on, false to switch it off"))
	}
	on := *args.On
	attrs["on"] = strconv.FormatBool(on)
	seconds := 0
	if on {
		if seconds, err = toolSeconds(args.Seconds, guardLightDefaultSeconds); err != nil {
			return guardFailed(attrs, err)
		}
		if seconds < 1 {
			return guardFailed(attrs, fmt.Errorf("seconds must be from 1 to %d; to switch the light off give on: false", guardLightMaxSeconds))
		}
		if seconds > guardLightMaxSeconds {
			// Cut to the longest it may stay on; the result says so.
			seconds = guardLightMaxSeconds
		}
		attrs["seconds"] = strconv.Itoa(seconds)
	}

	out, until, supported, err := t.switchOutput(ctx, row, name, guardOutput{
		kind: camvendor.OutputLight, action: store.GuardActionLight, noun: "light", on: on, seconds: seconds,
	})
	switch {
	case err != nil:
		return guardFailed(attrs, err)
	case !supported:
		return guardUnsupported(attrs, name+" has no light the recorder can switch. Nothing was done.", name+" has no light")
	}
	attrs["result"] = "ok"
	audit := map[string]string{"on": strconv.FormatBool(on), "via": out.Via, "why": "asked"}
	if !on {
		t.api.guardAudit(t.guardDetail(), t.sourceIP, auditActionAILightSwitched, args.Camera, defs.AuditOutcomeSuccess, audit)
		return ai.ToolResult{
			Text:    toJSONText(map[string]any{"camera": args.Camera, "light": "off"}),
			Summary: "Switched the light off at " + name,
		}, attrs, nil
	}
	audit["seconds"] = strconv.Itoa(seconds)
	t.api.guardAudit(t.guardDetail(), t.sourceIP, auditActionAILightSwitched, args.Camera, defs.AuditOutcomeSuccess, audit)
	return ai.ToolResult{
		Text: toJSONText(map[string]any{
			"camera": args.Camera, "light": "on", "seconds": seconds, "until": until.Local().Format(time.RFC3339),
		}),
		Summary: fmt.Sprintf("Switched the light on at %s for %d s", name, seconds),
	}, attrs, nil
}

// ---- a call that was cut off ----
//
// When a turn is cut off while a guard tool runs (the recorder stopped,
// or the result could not be recorded), nobody knows how far the call
// got. The functions below say what such a call is taken to be. They
// read the database and the clock and never send anything to a camera:
// a siren, a light and a timed turn are not repeated because of a cut.

// guardCutAgain is the result of a cut call that changed nothing, or
// whose repeat is the same as doing it once.
var guardCutAgain = aiSettled{Text: aiCutAgain, Outcome: store.AICallFailed}

// guardCutCamera names the camera of a cut call for a sentence: its
// name and true, or "a camera" and false when it cannot be found.
func (t *aiToolbox) guardCutCamera(ctx context.Context, id string) (string, bool) {
	if _, name, err := t.guardCameraRow(ctx, id); err == nil {
		return name, true
	}
	return "a camera", false
}

// guardCutClock is a moment as a cut call's result gives it: the time
// of day in the recorder's zone.
func (t *aiToolbox) guardCutClock(ctx context.Context, at time.Time) string {
	return at.In((&autoPipeline{api: t.api}).location(ctx)).Format("15:04:05")
}

// moveAfterRestart is the rule for a move_camera call that had started
// and has no result. Listing the presets changed nothing. Going to a
// preset may be asked again: twice ends where once does. A timed turn
// is never repeated; the camera was given its own limit and stops.
func moveAfterRestart(ctx context.Context, t *aiToolbox, c *store.AIToolCall) aiSettled {
	var args guardMoveArgs
	if decodeToolInput(json.RawMessage(c.InputJSON), &args) != nil {
		return guardCutAgain
	}
	move, err := args.asked()
	if err != nil || (move.preset == "" && !move.speeds) {
		// Refused before the camera was touched, or only a list.
		return guardCutAgain
	}
	name, found := t.guardCutCamera(ctx, args.Camera)
	if !found {
		// The tool stops at a camera it cannot find.
		return guardCutAgain
	}
	if move.preset != "" {
		where := "preset " + move.preset
		if strings.EqualFold(move.preset, "home") {
			where = "its home position"
		}
		return aiSettled{
			Text:    aiCutAgain + " The camera may or may not have turned to " + where + "; calling again sends it to the same place.",
			Outcome: store.AICallFailed,
		}
	}
	text := fmt.Sprintf("%s was being turned when the assistant's turn was cut off. It may have turned part of the way, all of it, or not at all. "+
		"It stops by itself: it was given %s seconds as its own limit. Look with look_live before you move it again.",
		name, fmtNumber(move.seconds))
	if t.api.Store != nil {
		if row, gerr := t.api.Store.CameraCapabilities.GetGuardAction(ctx, args.Camera, store.GuardActionPTZReturn); gerr == nil && row != nil {
			text += " It goes back by itself at " + t.guardCutClock(ctx, row.UndoAt) + "."
		}
	}
	return aiSettled{Text: text, Outcome: store.AICallUnknown}
}

// outputAfterRestart says what a cut call that was switching a siren or
// a light on is taken to be. The switch-off is planned in the database
// before the camera is asked, so the stored plan and the clock say
// what is true now: it may be on until a known time, it is being
// switched off, or nothing is left to switch off.
func (t *aiToolbox) outputAfterRestart(ctx context.Context, cameraID, action, thing, last string) aiSettled {
	name, found := t.guardCutCamera(ctx, cameraID)
	text := fmt.Sprintf("The %s of %s was being switched on when the assistant's turn was cut off.", thing, name)
	if found && t.api.Store != nil {
		row, err := t.api.Store.CameraCapabilities.GetGuardAction(ctx, cameraID, action)
		switch {
		case err != nil:
			// What is planned cannot be read; nothing is claimed about it.
		case row == nil:
			text += " It may have come on for a short time; nothing is left to switch off as far as the recorder knows."
		case row.UndoAt.After(t.api.guard().clock()):
			text += " It may be on now; the recorder switches it off at " + t.guardCutClock(ctx, row.UndoAt) + " whatever happens."
		default:
			text += " It may have come on; the recorder is switching it off now."
		}
	}
	return aiSettled{Text: text + " " + last, Outcome: store.AICallUnknown}
}

// sirenAfterRestart is the rule for a sound_siren call that had started
// and has no result. Stopping the siren may simply be asked again.
// Sounding it is never repeated because of a cut.
func sirenAfterRestart(ctx context.Context, t *aiToolbox, c *store.AIToolCall) aiSettled {
	var args struct {
		Camera  string
		Seconds *float64
	}
	if decodeToolInput(json.RawMessage(c.InputJSON), &args) != nil {
		return guardCutAgain
	}
	if seconds, err := toolSeconds(args.Seconds, guardSirenDefaultSeconds); err != nil || seconds == 0 {
		// Refused before the camera was touched, or the safe direction:
		// stopping it twice is the same as once.
		return guardCutAgain
	}
	return t.outputAfterRestart(ctx, args.Camera, store.GuardActionSiren, "siren",
		"Do not sound it again because of the cut: look first, and sound it only if what you see now calls for it.")
}

// lightAfterRestart is the same rule for set_light.
func lightAfterRestart(ctx context.Context, t *aiToolbox, c *store.AIToolCall) aiSettled {
	var args struct {
		Camera  string
		On      *bool
		Seconds *float64
	}
	if decodeToolInput(json.RawMessage(c.InputJSON), &args) != nil || args.On == nil || !*args.On {
		return guardCutAgain
	}
	if seconds, err := toolSeconds(args.Seconds, guardLightDefaultSeconds); err != nil || seconds < 1 {
		return guardCutAgain
	}
	return t.outputAfterRestart(ctx, args.Camera, store.GuardActionLight, "light",
		"Do not switch it on again because of the cut: look first, and switch it on only if it is still needed.")
}

// ---- RunGuard: always switched off again ----

// RunGuard puts back what the guard tools changed: it switches a siren
// or a light off when its time is up, and sends a camera the assistant
// turned on its own back to where it was. It also asks each camera,
// once, what it has that can be switched, and every hour whether it
// can be talked to, so list_cameras can say. It blocks until ctx ends.
//
// What is due is read from the database every second, so anything that
// was on, or turned, when the recorder stopped is put right as soon as
// it starts again.
func (a *API) RunGuard(ctx context.Context) {
	if a.Store == nil {
		<-ctx.Done()
		return
	}
	started := a.guard().clock()
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		probe := time.NewTicker(guardProbeEvery)
		defer probe.Stop()
		for {
			a.guardProbeAll(ctx)
			select {
			case <-ctx.Done():
				return
			case <-probe.C:
			}
		}
	}()
	tick := time.NewTicker(guardTick)
	defer tick.Stop()
	for {
		a.guardStartUndos(ctx, started)
		select {
		case <-ctx.Done():
			a.guard().undos.Wait()
			wg.Wait()
			return
		case <-tick.C:
		}
	}
}

// guardProbeAll asks, one at a time, every camera that has no stored
// answer or whose answer is older than guardProbeMaxAge. A camera that
// cannot be reached stays without one and is asked again next time.
// It also asks every camera whether it has a loudspeaker the recorder
// can reach. That answer is kept in memory only, and is logged only
// when it is not the one the camera gave last time.
func (a *API) guardProbeAll(ctx context.Context) {
	cams, err := a.Store.Cameras.List(ctx, store.ListCamerasFilter{Limit: 500})
	if err != nil {
		return
	}
	for _, c := range cams {
		if ctx.Err() != nil {
			return
		}
		if !c.Enabled {
			continue
		}
		// guardOutputs asks only when the stored answer is missing or old.
		_, _ = a.guardOutputs(ctx, c)
		if ctx.Err() != nil {
			return
		}
		a.talkAsk(ctx, a.guardVendorCamera(ctx, c), true)
	}
}

// guardUndoDue undoes every action whose time has come and waits for
// the undos to end. started is when this run of the recorder began: an
// action already overdue then is recorded as put right after a restart.
func (a *API) guardUndoDue(ctx context.Context, started time.Time) {
	a.guardStartUndos(ctx, started)
	a.guard().undos.Wait()
}

// guardStartUndos starts an undo for every action whose time has come
// and does not wait for them. Each runs by itself, so a camera that
// does not answer holds up only its own switch-off, not another
// camera's siren. A row whose undo is still running is left to it.
func (a *API) guardStartUndos(ctx context.Context, started time.Time) {
	g := a.guard()
	now := g.clock()
	due, err := a.Store.CameraCapabilities.ListGuardActionsDue(ctx, now)
	if err != nil {
		return
	}
	for _, row := range due {
		if ctx.Err() != nil {
			return
		}
		key := row.CameraID + "/" + row.Kind
		g.mu.Lock()
		retry := g.retryOf(key, row.UndoAt)
		wait := g.undoing[key] || (retry != nil && now.Before(retry.next))
		if !wait {
			g.undoing[key] = true
			g.undos.Add(1)
		}
		g.mu.Unlock()
		if wait {
			continue
		}
		why := "timer"
		if row.UndoAt.Before(started) {
			why = "restart"
		}
		go func(cameraID, kind string) {
			defer func() {
				g.mu.Lock()
				delete(g.undoing, key)
				g.mu.Unlock()
				g.undos.Done()
			}()
			a.guardUndo(ctx, cameraID, kind, why)
		}(row.CameraID, row.Kind)
	}
}

// guardUndo undoes one action if it is still due.
func (a *API) guardUndo(ctx context.Context, cameraID, kind, why string) {
	g := a.guard()
	unlock := g.lock(cameraID)
	defer unlock()
	key := cameraID + "/" + kind
	repo := a.Store.CameraCapabilities

	// Read again under the camera's lock: a tool may have pushed the
	// time, or a person may have cancelled it, since the list was read.
	row, err := repo.GetGuardAction(ctx, cameraID, kind)
	now := g.clock()
	if err != nil || row == nil || row.UndoAt.After(now) {
		if err == nil {
			g.mu.Lock()
			delete(g.retries, key)
			g.mu.Unlock()
		}
		return
	}
	switch kind {
	case store.GuardActionSiren, store.GuardActionLight, store.GuardActionPTZReturn:
	default:
		// Not something this version knows how to undo.
		_, _ = repo.DeleteGuardAction(ctx, cameraID, kind)
		return
	}
	var detail guardActionDetail
	_ = json.Unmarshal([]byte(row.DetailJSON), &detail)

	action, attrs, err := a.guardUndoOnce(ctx, row, detail, why)
	if err != nil && ctx.Err() != nil {
		// The recorder is stopping; the row stays for the next start.
		return
	}
	if err == nil {
		_, _ = repo.DeleteGuardAction(ctx, cameraID, kind)
		g.mu.Lock()
		delete(g.retries, key)
		g.mu.Unlock()
		a.guardAudit(detail, "", action, cameraID, defs.AuditOutcomeSuccess, attrs)
		return
	}

	g.mu.Lock()
	retry := g.retryOf(key, row.UndoAt)
	if retry == nil {
		retry = &guardRetry{first: now}
		g.retries[key] = retry
	}
	retry.next = now.Add(guardUndoRetry)
	giveUp := now.Sub(retry.first) >= guardUndoGiveUp
	if giveUp {
		delete(g.retries, key)
	}
	g.mu.Unlock()
	if !giveUp {
		return
	}
	_, _ = repo.DeleteGuardAction(ctx, cameraID, kind)
	attrs["error"] = err.Error()
	a.guardAudit(detail, "", action, cameraID, defs.AuditOutcomeFailure, attrs)
	a.Log(logger.Warn, "guard: camera %s did not answer for %s; gave up undoing %s: %v",
		cameraID, guardUndoGiveUp, kind, err)
}

// guardUndoOnce makes one attempt and says which audit entry records it.
func (a *API) guardUndoOnce(ctx context.Context, row *store.CameraGuardAction, detail guardActionDetail, why string) (string, map[string]string, error) {
	if detail.Unconfirmed {
		// Switched off because a switch-on got no answer.
		why = "unconfirmed"
	}
	attrs := map[string]string{"why": why}
	if row.Kind == store.GuardActionPTZReturn {
		to := "preset"
		if detail.Home || detail.PresetToken == "" {
			to = "home"
		}
		attrs["to"] = to
		pc, profile, err := a.ptzFor(ctx, row.CameraID)
		if err != nil {
			return auditActionAICameraReturned, attrs, err
		}
		cctx, cancel := context.WithTimeout(ctx, guardCameraTimeout)
		defer cancel()
		if to == "home" {
			return auditActionAICameraReturned, attrs, pc.GotoHome(cctx, profile)
		}
		return auditActionAICameraReturned, attrs, pc.GotoPreset(cctx, profile, detail.PresetToken)
	}
	// A siren or a light.
	action := auditActionAISirenStopped
	if row.Kind == store.GuardActionLight {
		action = auditActionAILightSwitched
		attrs["on"] = "false"
	}
	if detail.Output == nil {
		return action, attrs, errors.New("the stored action does not say which output to switch off")
	}
	attrs["via"] = detail.Output.Via
	cam, err := a.Store.Cameras.GetByID(ctx, row.CameraID)
	if err != nil {
		return action, attrs, err
	}
	if cam == nil {
		return action, attrs, errors.New("the camera is gone")
	}
	return action, attrs, a.guardSetOutput(ctx, cam, *detail.Output, false)
}
