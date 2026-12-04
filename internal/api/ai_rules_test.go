// What a tool call that was cut off is taken to be: the rule of each
// tool that changes something. A cut is made by writing the rows a
// stop of the recorder leaves (a call that had started and has no
// result) and then letting recovery settle them. Recovery never runs a
// tool, so the fake camera, driver and loudspeaker must stay unused.
package api //nolint:revive

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/rbac"
	"github.com/bluenviron/mediamtx/internal/store"
)

// cutConv is a stored conversation whose one tool call had started
// when the recorder stopped.
type cutConv struct {
	id  string
	ref aiCallRef
	// correlationID is on every audit entry written for it.
	correlationID string
}

// leaveCutCall stores a conversation of the kind given, in the middle
// of a turn, with one call of the tool that had started and has no
// result. caseID binds it to an investigation; onBehalfOf is who it
// works for.
func leaveCutCall(t *testing.T, env *caseTestEnv, kind, caseID, onBehalfOf, tool string, input map[string]any) cutConv {
	t.Helper()
	ctx := context.Background()
	_, settings, err := env.api.aiAssistantSettings(ctx)
	require.NoError(t, err)
	conn, err := env.api.aiConnectionFor(ctx, settings.ConnectionID)
	require.NoError(t, err)
	model, effort := aiModelFor(aiPurposeChat, settings)
	c := cutConv{id: uuid.NewString(), correlationID: uuid.NewString()}
	repo := env.api.Store.AIConversations
	require.NoError(t, repo.Insert(ctx, &store.AIConversation{
		ID: c.id, Kind: kind, State: store.AIConvIdle, Task: aiTaskCopilot, UserID: onBehalfOf, Role: string(rbac.RoleAdmin),
		ConnectionID: conn.ID, Model: model, Effort: effort, CaseID: caseID, CorrelationID: c.correlationID,
	}))
	_, _, err = repo.AppendUser(ctx, c.id, "[Current time: now.]\n\n", "do it", 0)
	require.NoError(t, err)
	seq, err := repo.AppendReply(ctx, c.id, "", "", []store.AIToolCall{
		{CallID: "t1", Name: tool, InputJSON: string(toolInput(input)), Acts: true},
	}, 10, 5, "")
	require.NoError(t, err)
	require.NoError(t, repo.StartCall(ctx, c.id, seq, 0, time.Now()))
	c.ref = aiCallRef{ConvID: c.id, Seq: seq, Position: 0}
	return c
}

// run runs the cut call's tool itself, as the turn did before the
// stop, and returns what it answered.
func (c cutConv) run(t *testing.T, env *caseTestEnv, tool string, input map[string]any) string {
	t.Helper()
	ctx := context.Background()
	row, err := env.api.Store.AIConversations.Get(ctx, c.id)
	require.NoError(t, err)
	def := aiToolNamed(tool)
	require.NotNil(t, def)
	res, _, err := def.run(context.WithValue(ctx, aiCallKey{}, c.ref), env.api.aiToolboxOf(row), toolInput(input))
	require.NoError(t, err)
	return res.Text
}

// settle lets recovery settle the cut call, as a recorder that has
// just started would, and returns the call as the journal now has it.
func (c cutConv) settle(t *testing.T, env *caseTestEnv) *store.AIToolCall {
	t.Helper()
	restartRecorder(env)
	require.NoError(t, env.api.aiRecoverOnce(context.Background()))
	calls := journalCalls(t, env, c.id)
	require.Len(t, calls, 1)
	require.Equal(t, store.AICallFinished, calls[0].State)
	require.Equal(t, store.AIConvInterrupted, journalRow(t, env, c.id).State)
	return calls[0]
}

// toolAudit is the ai.tool.called entry recovery wrote for the call.
func (c cutConv) toolAudit(t *testing.T) defs.AuditLogEntry {
	t.Helper()
	list := taskAudit(t, c.correlationID)[auditActionAIToolCalled]
	require.Len(t, list, 1, "one ai.tool.called entry for the cut call")
	require.Len(t, taskAudit(t, c.correlationID)[auditActionAISessionInterrupted], 1)
	return list[0]
}

// Every add_* tool is checked, not repeated: the item's id comes from
// the call, so the folder says whether the call got as far as adding
// it.
func TestAICutAddCallIsCheckedAgainstTheFolder(t *testing.T) {
	env, _ := newJournalEnv(t)
	freshAuditLog(t)
	insertCameras(t, env)
	ctx := context.Background()
	rfc := func(sec float64) string { return env.at(sec).Local().Format(time.RFC3339Nano) }
	at := time.Now().Add(-time.Hour).UTC()
	require.NoError(t, env.api.Store.Events.Insert(ctx, &store.Event{
		ID: "ev-cut", CameraID: env.cam1, TypeID: "person", Source: "onvif", OccurredAt: at, ReceivedAt: at,
		PayloadJSON: `{}`, ExpiresAt: time.Now().Add(time.Hour),
	}))

	tools := []struct {
		name    string
		input   map[string]any
		kind    defs.CaseItemKind
		footage bool
	}{
		{"add_clip", map[string]any{"camera": env.cam1, "from": rfc(0), "to": rfc(30), "caption": "Van at the gate"}, defs.CaseItemClip, true},
		{"add_snapshot", map[string]any{"camera": env.cam1, "at": rfc(5), "caption": "The driver"}, defs.CaseItemSnapshot, true},
		{"add_frame_sequence", map[string]any{"camera": env.cam1, "from": rfc(0), "to": rfc(20), "every_seconds": 5, "caption": "Getting out"}, defs.CaseItemFrameSequence, true},
		{"add_event", map[string]any{"event_id": "ev-cut"}, defs.CaseItemEvent, false},
		{"add_audit_excerpt", map[string]any{"from": rfc(-3600), "to": rfc(3600), "caption": "Sign-ins"}, defs.CaseItemAuditExcerpt, false},
		{"add_note", map[string]any{"text": "The van left at once."}, defs.CaseItemNote, false},
	}
	for _, tool := range tools {
		t.Run(tool.name+" that had added its item", func(t *testing.T) {
			c := env.newCase(t, "Gate "+tool.name)
			cut := leaveCutCall(t, env, store.AIConvCaseChat, c.ID, "user-1", tool.name, tool.input)
			said := cut.run(t, env, tool.name, tool.input)
			items := env.detail(t, c.ID).Items
			require.Len(t, items, 1)
			require.Equal(t, aiCallUUID(cut.ref), items[0].ID, "the item's id comes from the call")
			require.Equal(t, tool.kind, items[0].Kind)
			require.Contains(t, said, items[0].ID)
			require.Len(t, caseAudit(t, c.ID)[auditActionAICaseUpdated], 1)
			if tool.footage {
				// As if the hold had been lost with the stop.
				require.True(t, IsRecordingSegmentHeld(env.segs[0]))
				loadEmptyCaseHolds()
				require.False(t, IsRecordingSegmentHeld(env.segs[0]))
			}

			call := cut.settle(t, env)
			require.Equal(t, "Done: added to the investigation as item "+items[0].ID+".", call.ResultText)
			require.Equal(t, store.AICallOK, call.Outcome)
			require.Len(t, env.detail(t, c.ID).Items, 1, "recovery adds nothing")
			if tool.footage {
				require.True(t, IsRecordingSegmentHeld(env.segs[0]), "the footage is held again")
			}
			updated := caseAudit(t, c.ID)[auditActionAICaseUpdated]
			require.Len(t, updated, 2, "the entry is written again, labelled")
			require.Empty(t, updated[0].Attributes["after_restart"])
			require.Equal(t, "done", updated[1].Attributes["after_restart"])
			require.Equal(t, items[0].ID, updated[1].Attributes["item_id"])
			require.Equal(t, "user-1", updated[1].Attributes["on_behalf_of"])
			entry := cut.toolAudit(t)
			require.Equal(t, defs.AuditOutcomeSuccess, entry.Outcome)
			require.Equal(t, "done", entry.Attributes["after_restart"])
			require.Equal(t, tool.name, entry.Attributes["tool"])
		})

		t.Run(tool.name+" that had not", func(t *testing.T) {
			c := env.newCase(t, "Gate "+tool.name)
			cut := leaveCutCall(t, env, store.AIConvCaseChat, c.ID, "user-1", tool.name, tool.input)
			call := cut.settle(t, env)
			require.Equal(t, aiCutNotDone, call.ResultText)
			require.Equal(t, store.AICallFailed, call.Outcome)
			require.Empty(t, env.detail(t, c.ID).Items)
			require.Empty(t, caseAudit(t, c.ID)[auditActionAICaseUpdated])
			entry := cut.toolAudit(t)
			require.Equal(t, defs.AuditOutcomeFailure, entry.Outcome)
			require.Equal(t, "not_done", entry.Attributes["after_restart"])
		})

		t.Run(tool.name+" run twice", func(t *testing.T) {
			c := env.newCase(t, "Gate "+tool.name)
			cut := leaveCutCall(t, env, store.AIConvCaseChat, c.ID, "user-1", tool.name, tool.input)
			first := cut.run(t, env, tool.name, tool.input)
			if tool.footage {
				loadEmptyCaseHolds()
			}
			second := cut.run(t, env, tool.name, tool.input)
			require.Equal(t, first, second, "the same call gives the same item")
			require.Len(t, env.detail(t, c.ID).Items, 1)
			require.Len(t, caseAudit(t, c.ID)[auditActionAICaseUpdated], 1, "no second audit entry")
			if tool.footage {
				require.True(t, IsRecordingSegmentHeld(env.segs[0]), "the footage is held again")
			}
		})
	}

	// A call outside a journaled turn, and a person, get a new id each
	// time.
	c := env.newCase(t, "Gate")
	box := &aiToolbox{api: env.api, role: rbac.RoleAdmin, actorID: "copilot:claude-opus-5-5", onBehalfOf: "user-1", caseID: c.ID}
	require.Empty(t, box.caseCaller(ctx).ItemID)
	for i := 0; i < 2; i++ {
		_, _, err := aiToolNamed("add_note").run(ctx, box, toolInput(map[string]any{"text": "Twice."}))
		require.NoError(t, err)
	}
	require.Len(t, env.detail(t, c.ID).Items, 2)
}

// A person's own additions are unchanged: the same request twice adds
// two items, each with an id of its own and its own audit entry.
func TestCaseItemsAddedByAPersonGetAnIDEach(t *testing.T) {
	env := newCaseTestEnv(t)
	c := env.newCase(t, "Back gate")
	in := defs.CaseItemCreate{Kind: defs.CaseItemClip, CameraID: env.cam1, From: env.at(0), To: env.at(30), Caption: "Van arrives"}
	one := env.addItem(t, c.ID, in)
	two := env.addItem(t, c.ID, in)
	require.NotEqual(t, one.ID, two.ID)
	_, err := uuid.Parse(one.ID)
	require.NoError(t, err)
	require.Len(t, env.detail(t, c.ID).Items, 2)
	require.Len(t, caseAudit(t, c.ID)[auditActionCaseItemAdded], 2)
	code, body := env.call(t, http.MethodPost, "/v1/cases/"+c.ID+"/items", defs.CaseItemCreate{Kind: defs.CaseItemNote}, nil)
	require.Equal(t, http.StatusBadRequest, code, body)
}

// set_summary is checked against the summary itself.
func TestAICutSetSummaryIsCheckedAgainstTheSummary(t *testing.T) {
	env, _ := newJournalEnv(t)
	freshAuditLog(t)
	ctx := context.Background()
	input := map[string]any{"text": "  A van stopped at the gate.  "}

	c := env.newCase(t, "Gate")
	cut := leaveCutCall(t, env, store.AIConvCaseChat, c.ID, "user-1", "set_summary", input)
	cut.run(t, env, "set_summary", input)
	call := cut.settle(t, env)
	require.Equal(t, "Done: the summary is as you wrote it.", call.ResultText)
	require.Equal(t, store.AICallOK, call.Outcome)
	require.Equal(t, "done", cut.toolAudit(t).Attributes["after_restart"])
	require.Equal(t, "A van stopped at the gate.", env.detail(t, c.ID).Summary)

	// Never written, or written and then replaced by someone: not done.
	for _, before := range []string{"", "Something else."} {
		c = env.newCase(t, "Gate")
		if before != "" {
			require.NoError(t, env.api.setCaseSummary(ctx, c.ID, before, autoCaller()))
		}
		cut = leaveCutCall(t, env, store.AIConvCaseChat, c.ID, "user-1", "set_summary", input)
		call = cut.settle(t, env)
		require.Equal(t, aiCutNotDone, call.ResultText)
		require.Equal(t, store.AICallFailed, call.Outcome)
		require.Equal(t, "not_done", cut.toolAudit(t).Attributes["after_restart"])
		require.Equal(t, before, env.detail(t, c.ID).Summary, "recovery writes nothing")
	}
}

// The tools that only read, get_case and look_live have no rule of
// their own: a cut call changed nothing and may be called again. Every
// tool that changes something is marked, and has a rule.
func TestAIToolsThatActAreMarked(t *testing.T) {
	acts := map[string]bool{}
	all := append(append(append([]aiTool{}, autoInvestigationTools...), modelTools...), settingsTools...)
	for _, tool := range all {
		if tool.acts {
			acts[tool.def.Name] = true
			require.NotNil(t, tool.afterRestart, "tool %s", tool.def.Name)
		} else {
			require.Nil(t, tool.afterRestart, "tool %s", tool.def.Name)
		}
	}
	require.Equal(t, map[string]bool{
		"add_clip": true, "add_snapshot": true, "add_frame_sequence": true, "add_event": true,
		"add_audit_excerpt": true, "add_note": true, "set_summary": true,
		"move_camera": true, "sound_siren": true, "set_light": true, "speak": true, "talk_with": true, "raise_alert": true,
		"remember": true, "update_memory": true, "forget": true, "instruction_done": true,
		"merge_profiles": true, "ask_owner": true, "install_model": true, "remove_model": true,
		"set_camera_settings": true, "set_retention": true,
	}, acts)
	for _, tool := range aiReadTools {
		require.False(t, tool.acts, "tool %s", tool.def.Name)
	}
}

// move_camera: listing the presets and going to a preset may be asked
// again; a timed turn is never repeated, and the result says when the
// camera goes back if that is planned.
func TestAICutMoveCamera(t *testing.T) {
	env := newGuardEnv(t)
	ctx := context.Background()
	settle := func(input map[string]any) (*store.AIToolCall, defs.AuditLogEntry) {
		cut := leaveCutCall(t, env.caseTestEnv, store.AIConvChat, "", "user-1", "move_camera", input)
		call := cut.settle(t, env.caseTestEnv)
		return call, cut.toolAudit(t)
	}

	call, entry := settle(map[string]any{"camera": env.ptzCam})
	require.Equal(t, aiCutAgain, call.ResultText)
	require.Equal(t, store.AICallFailed, call.Outcome)
	require.Equal(t, "cut_off", entry.Attributes["after_restart"])

	call, entry = settle(map[string]any{"camera": env.ptzCam, "preset": "Driveway"})
	require.Equal(t, aiCutAgain+" The camera may or may not have turned to preset Driveway; calling again sends it to the same place.", call.ResultText)
	require.Equal(t, store.AICallFailed, call.Outcome)
	require.Equal(t, "cut_off", entry.Attributes["after_restart"])
	call, _ = settle(map[string]any{"camera": env.ptzCam, "preset": "home"})
	require.Contains(t, call.ResultText, "may or may not have turned to its home position;")

	// A timed turn, with no way back planned (a person asked for it).
	turned := "Gate was being turned when the assistant's turn was cut off. It may have turned part of the way, all of it, or not at all. " +
		"It stops by itself: it was given 3 seconds as its own limit. Look with look_live before you move it again."
	call, entry = settle(map[string]any{"camera": env.ptzCam, "pan": 0.5, "seconds": 3})
	require.Equal(t, turned, call.ResultText)
	require.Equal(t, store.AICallUnknown, call.Outcome)
	require.Equal(t, "unknown", entry.Attributes["after_restart"])
	require.Equal(t, defs.AuditOutcomeFailure, entry.Outcome)
	// The longest a turn runs is what the camera was told.
	call, _ = settle(map[string]any{"camera": env.ptzCam, "tilt": -1, "seconds": 60})
	require.Contains(t, call.ResultText, "it was given 5 seconds as its own limit")

	// With a way back planned, the result says when.
	back := env.clock.Now().Add(90 * time.Second)
	require.NoError(t, env.api.Store.CameraCapabilities.PutGuardAction(ctx, &store.CameraGuardAction{
		CameraID: env.ptzCam, Kind: store.GuardActionPTZReturn, DetailJSON: "{}", UndoAt: back,
	}))
	call, _ = settle(map[string]any{"camera": env.ptzCam, "pan": 0.5, "seconds": 3})
	require.Equal(t, turned+" It goes back by itself at "+back.Local().Format("15:04:05")+".", call.ResultText)
	require.Equal(t, store.AICallUnknown, call.Outcome)

	// A call the tool would have refused before touching the camera
	// changed nothing.
	for _, input := range []map[string]any{
		{"camera": env.ptzCam, "preset": "Gate", "pan": 1},
		{"camera": env.ptzCam, "pan": 0},
		{"camera": env.ptzCam, "pan": 7},
		{"camera": "no-such-camera", "pan": 1},
	} {
		call, _ = settle(input)
		require.Equal(t, aiCutAgain, call.ResultText, "%v", input)
	}

	require.Empty(t, env.ptz.seen(), "recovery sends nothing to a camera")
	require.NotNil(t, env.action(t, env.ptzCam, store.GuardActionPTZReturn), "what is planned stays planned")
}

// sound_siren and set_light switched on are never repeated, and the
// result says only what is true: the stored switch-off and the clock
// decide between "may be on until", "is being switched off" and
// "nothing left to switch off". Switching off may be asked again.
func TestAICutSirenAndLight(t *testing.T) {
	env := newGuardEnv(t)
	ctx := context.Background()
	repo := env.api.Store.CameraCapabilities
	settle := func(tool string, input map[string]any) (*store.AIToolCall, defs.AuditLogEntry) {
		cut := leaveCutCall(t, env.caseTestEnv, store.AIConvChat, "", "user-1", tool, input)
		call := cut.settle(t, env.caseTestEnv)
		return call, cut.toolAudit(t)
	}
	for _, c := range []struct {
		tool, action, thing, last string
		on, off                   map[string]any
	}{
		{
			"sound_siren", store.GuardActionSiren, "siren",
			"Do not sound it again because of the cut: look first, and sound it only if what you see now calls for it.",
			map[string]any{"camera": env.ptzCam, "seconds": 20}, map[string]any{"camera": env.ptzCam, "seconds": 0},
		},
		{
			"set_light", store.GuardActionLight, "light",
			"Do not switch it on again because of the cut: look first, and switch it on only if it is still needed.",
			map[string]any{"camera": env.ptzCam, "on": true, "seconds": 120}, map[string]any{"camera": env.ptzCam, "on": false},
		},
	} {
		first := "The " + c.thing + " of Gate was being switched on when the assistant's turn was cut off. "

		// No switch-off is stored: the camera refused, or it was done.
		call, entry := settle(c.tool, c.on)
		require.Equal(t, first+"It may have come on for a short time; nothing is left to switch off as far as the recorder knows. "+c.last, call.ResultText)
		require.Equal(t, store.AICallUnknown, call.Outcome)
		require.Equal(t, "unknown", entry.Attributes["after_restart"])
		require.Equal(t, defs.AuditOutcomeFailure, entry.Outcome)

		// The switch-off is still ahead.
		until := env.clock.Now().Add(20 * time.Second)
		require.NoError(t, repo.PutGuardAction(ctx, &store.CameraGuardAction{CameraID: env.ptzCam, Kind: c.action, DetailJSON: "{}", UndoAt: until}))
		call, _ = settle(c.tool, c.on)
		require.Equal(t, first+"It may be on now; the recorder switches it off at "+until.Local().Format("15:04:05")+" whatever happens. "+c.last, call.ResultText)
		require.Equal(t, store.AICallUnknown, call.Outcome)

		// Its time has come and it is not off yet.
		env.clock.Advance(time.Minute)
		call, _ = settle(c.tool, c.on)
		require.Equal(t, first+"It may have come on; the recorder is switching it off now. "+c.last, call.ResultText)
		require.Equal(t, store.AICallUnknown, call.Outcome)
		require.NotNil(t, env.action(t, env.ptzCam, c.action), "recovery leaves the switch-off to the guard loop")

		// Switching off is the safe direction: the same twice as once.
		call, entry = settle(c.tool, c.off)
		require.Equal(t, aiCutAgain, call.ResultText)
		require.Equal(t, store.AICallFailed, call.Outcome)
		require.Equal(t, "cut_off", entry.Attributes["after_restart"])

		// A camera that is gone: nothing is claimed about it.
		gone := map[string]any{}
		for k, v := range c.on {
			gone[k] = v
		}
		gone["camera"] = "no-such-camera"
		call, _ = settle(c.tool, gone)
		require.Equal(t, "The "+c.thing+" of a camera was being switched on when the assistant's turn was cut off. "+c.last, call.ResultText)
		require.Equal(t, store.AICallUnknown, call.Outcome)
	}
	require.Empty(t, env.driver.seen(), "recovery switches nothing")
	require.Empty(t, env.driver.probed(), "and asks no camera anything")
}

// speak is never repeated: nobody knows how much was heard. Recovery
// does not use the loudspeaker, and the audit log has the call.
func TestAICutSpeak(t *testing.T) {
	env := newSpeakEnv(t)
	input := map[string]any{"camera": env.ptzCam, "text": "You are on camera."}
	cut := leaveCutCall(t, env.caseTestEnv, store.AIConvChat, "", "user-1", "speak", input)
	call := cut.settle(t, env.caseTestEnv)
	require.Equal(t, "This was being said through Gate when the assistant's turn was cut off. "+
		"It may have been heard in full, in part, or not at all. Do not say it again because of the cut. "+
		"If something still needs saying, look first.", call.ResultText)
	require.Equal(t, store.AICallUnknown, call.Outcome)
	entry := cut.toolAudit(t)
	require.Equal(t, defs.AuditOutcomeFailure, entry.Outcome)
	require.Equal(t, "unknown", entry.Attributes["after_restart"])
	require.Equal(t, "speak", entry.Attributes["tool"])
	require.Equal(t, "user-1", entry.Attributes["on_behalf_of"])
	for _, v := range entry.Attributes {
		require.NotContains(t, v, "on camera", "what was to be said is not an audit attribute")
	}

	_, opens := env.talker.counts()
	require.Zero(t, opens, "recovery does not open the loudspeaker")
	require.Empty(t, env.voice.heard(), "and makes no speech")
	audio, _, _ := env.session.heard()
	require.Empty(t, audio)
	require.Empty(t, env.talkEvents(t))
	require.Empty(t, taskAudit(t, cut.correlationID)[auditActionAICameraSpoke])

	// The model reads the result as one that is not a success, and is
	// told once more not to repeat it when it goes on.
	h, err := env.api.aiHistory(context.Background(), journalRow(t, env.caseTestEnv, cut.id), false)
	require.NoError(t, err)
	last := h[len(h)-1]
	require.Len(t, last.Results, 1)
	require.True(t, last.Results[0].IsError)
	require.Equal(t, call.ResultText, last.Results[0].Text)
}
