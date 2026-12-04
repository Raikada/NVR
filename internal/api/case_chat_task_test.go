// Tests of ai_task.go. They are in a
// file named to sort after api_v1_ai_test.go: two tests there count
// every ai.* entry in the audit log, which outlives a test, so they
// have to run before anything else that makes the assistant work.
package api //nolint:revive

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/ai"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/store"
)

// taskAudit returns the audit entries of one correlation id, by
// action. The audit log outlives a test, so entries are picked by the
// id the test chose.
func taskAudit(t *testing.T, correlationID string) map[string][]defs.AuditLogEntry {
	t.Helper()
	out := map[string][]defs.AuditLogEntry{}
	for action, list := range auditActions(t) {
		for _, e := range list {
			if e.CorrelationID == correlationID {
				out[action] = append(out[action], e)
			}
		}
	}
	return out
}

// insertCameras stores both test cameras, so tools can name them.
func insertCameras(t *testing.T, env *caseTestEnv) {
	t.Helper()
	for id, name := range map[string]string{env.cam1: "Driveway", env.cam2: "Back door"} {
		require.NoError(t, env.api.Store.Cameras.Insert(context.Background(), &store.Camera{
			ID: id, Name: name, DisplayName: name, SourceType: "rtsp", SourceURL: "rtsp://example.invalid/s", Enabled: true,
		}))
	}
}

// The tools a background job gets by default can look, add to its one
// case, and act on a camera the ways a guard can (look live, move,
// light, siren, speak through its loudspeaker, start a spoken
// conversation at it). It can ask the owner to approve installing or
// removing a model, which does nothing by itself. A tool that could
// remove, export, change a setting or notify must not join this list
// unnoticed.
func TestAITaskToolsCannotChangeAnything(t *testing.T) {
	require.Equal(t, []string{
		"list_cameras", "search_events", "search_footage", "get_event", "list_recordings", "get_contact_sheet", "get_frames", "link_to",
		"search_audit", "audit_summary", "audit_anomalies", "verify_audit_chain",
		"remember", "update_memory", "forget", "merge_profiles", "recall", "instruction_done",
		"delegate", "raise_alert",
		"look_live", "move_camera", "sound_siren", "set_light", "speak", "talk_with",
		"list_models", "install_model", "remove_model",
		"get_case", "add_clip", "add_snapshot", "add_frame_sequence", "add_event", "add_audit_excerpt", "add_note", "set_summary",
	}, toolNames(aiToolDefsOf(caseChatTools, aiServiceRole)))
}

func TestAITaskRunsAHeadlessTurn(t *testing.T) {
	env := newCaseChatEnv(t)
	ctx := context.Background()
	insertCameras(t, env)
	c := env.newCase(t, "Person at Driveway")
	jpg := []byte{0xFF, 0xD8, 0xFF, 0xE0, 1, 2, 3}

	env.provider.script = func(step int, _ []ai.ToolResult) ai.Turn {
		u := ai.Usage{InputTokens: 1000, OutputTokens: 100}
		if step == 0 {
			return ai.Turn{Text: "Looking.", Stop: ai.StopToolUse, Usage: u, ToolCalls: []ai.ToolCall{
				{ID: "t1", Name: "list_cameras", Input: toolInput(nil)},
				{ID: "t2", Name: "add_note", Input: toolInput(map[string]any{"text": "A person walked up the drive."})},
				{ID: "t3", Name: "set_summary", Input: toolInput(map[string]any{"text": "One person, 14:02."})},
				{ID: "t4", Name: "get_frames", Input: toolInput(map[string]any{
					"camera": env.cam2, "from": env.at(1).Format(time.RFC3339), "to": env.at(2).Format(time.RFC3339), "every": 0.5,
				})},
			}}
		}
		return ai.Turn{Text: "Done.", Stop: ai.StopEnd, Usage: u}
	}

	rec := &caseTurnRecorder{}
	var events []defs.AIChatEvent
	require.NoError(t, env.api.saveCaseQuestion(ctx, c.ID, "Auto investigations", "Look into this incident."))
	res, err := env.api.runAITask(ctx, aiTaskSpec{
		Task: "investigation", Model: "claude-opus-5-5", Brief: "Look into this incident.", Images: [][]byte{jpg},
		OnBehalfOf: "auto", ActorName: "Auto investigations", CorrelationID: "corr-task-1",
		CaseID:  c.ID,
		Timeout: time.Minute, ExtraAudit: map[string]string{"incident": "inc-1"},
		OnEvent: func(e defs.AIChatEvent) { events = append(events, e); rec.onEvent(e) },
	})
	require.NoError(t, err)
	env.api.saveCaseAnswer(ctx, c.ID, res.ActorID, rec)

	require.Equal(t, "Looking.\n\nDone.", res.Text)
	require.Equal(t, ai.EndedAnswered, res.Ended)
	require.Empty(t, res.Stopped)
	require.Equal(t, "investigation:claude-opus-5-5", res.ActorID)
	require.Equal(t, "claude-opus-5-5", res.Model)
	require.Equal(t, 4, res.ToolCalls)
	require.Equal(t, int64(2000), res.Usage.InputTokens)

	// The model got the brief with the time in front, the picture, and
	// the case tools.
	require.Len(t, env.provider.users, 1)
	require.Contains(t, env.provider.users[0], "[Current time:")
	require.True(t, strings.HasSuffix(env.provider.users[0], "Look into this incident."))
	require.Equal(t, [][][]byte{{jpg}}, env.provider.images)
	require.Equal(t, aiCaseSystemPrompt, env.provider.cfg.System)
	require.Equal(t, toolNames(aiToolDefsOf(caseChatTools, aiServiceRole)), toolNames(env.provider.cfg.Tools))

	// Every camera is there for it.
	sent := env.provider.results[0]
	require.Contains(t, sent[0].Text, env.cam1)
	require.Contains(t, sent[0].Text, env.cam2)
	require.False(t, sent[3].IsError, sent[3].Text)

	// What it added is the job's, not a person's.
	d := env.detail(t, c.ID)
	require.Equal(t, "One person, 14:02.", d.Summary)
	require.Len(t, d.Items, 1)
	by := d.Items[0].AddedBy
	require.Equal(t, defs.CaseActorAI, by.Kind)
	require.Equal(t, "investigation:claude-opus-5-5", by.ID)
	require.Equal(t, "Auto investigations", by.Name)
	require.Equal(t, "auto", by.OnBehalfOf)

	// Every audit entry carries the job's correlation id and identity.
	acts := taskAudit(t, "corr-task-1")
	require.Len(t, acts[auditActionAISessionStarted], 1)
	started := acts[auditActionAISessionStarted][0]
	require.Equal(t, defs.AuditActorKindAI, started.ActorKind)
	require.Equal(t, "investigation:claude-opus-5-5", started.ActorID)
	require.Equal(t, res.SessionID, started.ResourceID)
	require.Equal(t, "investigation", started.Attributes["task"])
	require.Equal(t, "auto", started.Attributes["on_behalf_of"])
	require.Equal(t, c.ID, started.Attributes["case_id"])
	require.Equal(t, "inc-1", started.Attributes["incident"])
	require.Len(t, acts[auditActionAIToolCalled], 4)
	for _, e := range acts[auditActionAIToolCalled] {
		require.Equal(t, "investigation:claude-opus-5-5", e.ActorID)
		require.Equal(t, "auto", e.Attributes["on_behalf_of"])
	}
	require.Len(t, acts[auditActionAISessionEnded], 1)
	require.Equal(t, "done", acts[auditActionAISessionEnded][0].Attributes["reason"])
	// Token counts are on the entry; nothing is priced.
	require.Equal(t, "2000", acts[auditActionAISessionEnded][0].Attributes["input_tokens"])
	require.Equal(t, "200", acts[auditActionAISessionEnded][0].Attributes["output_tokens"])
	require.NotContains(t, acts[auditActionAISessionEnded][0].Attributes, "cost_usd")
	require.NotEmpty(t, acts["ai.case.updated"])

	// The session is kept nowhere: one turn is all of it.
	require.Zero(t, env.api.aiSessions().count())
	require.Zero(t, env.api.caseChatSessions().count())

	// The events are a chat's, and the recorder saves the turn so the
	// case's Assistant pane shows it.
	require.Equal(t, defs.AIChatEventSession, events[0].Type)
	require.Equal(t, defs.AIChatEventDone, events[len(events)-1].Type)
	msgs := env.messages(t, c.ID)
	require.Len(t, msgs, 2)
	require.Equal(t, caseMessageRoleUser, msgs[0].Role)
	require.Equal(t, "Auto investigations", msgs[0].Author)
	require.Equal(t, caseMessageRoleAssistant, msgs[1].Role)
	require.Equal(t, "investigation:claude-opus-5-5", msgs[1].Author)
	require.Equal(t, "answered", msgs[1].Ended)
	require.Equal(t, "Looking.", msgs[1].Parts[0].Text)
	require.Equal(t, "add_note", msgs[1].Parts[2].Tool.Name)
}

func TestAITaskStopsAfterTooManySteps(t *testing.T) {
	env := newCaseChatEnv(t)
	ctx := context.Background()
	c := env.newCase(t, "Steps")
	spec := func(corr string) aiTaskSpec {
		return aiTaskSpec{
			Task: "investigation", Model: "claude-opus-5-5", Brief: "Look.", OnBehalfOf: "auto",
			CorrelationID: corr, CaseID: c.ID,
		}
	}
	another := ai.Turn{Stop: ai.StopToolUse, ToolCalls: []ai.ToolCall{
		{ID: "t", Name: "get_case", Input: toolInput(nil)},
	}}

	// Every reply asks for another tool: the turn is stopped.
	env.provider.script = func(int, []ai.ToolResult) ai.Turn { return another }
	res, err := env.api.runAITask(ctx, spec("corr-steps-1"))
	require.NoError(t, err)
	require.Equal(t, ai.EndedSteps, res.Ended)
	require.Equal(t, "The assistant stopped because it took too many steps.", res.Stopped)
	require.Equal(t, ai.MaxToolRounds, res.ToolCalls, "tools asked for past the limit must not run")
	acts := taskAudit(t, "corr-steps-1")
	require.Len(t, acts[auditActionAISessionEnded], 1)
	require.Equal(t, "steps", acts[auditActionAISessionEnded][0].Attributes["reason"])

	// It answers once told to stop looking: the answer is kept, and
	// the result still says why it stopped looking.
	env.provider.steps = 0
	env.provider.script = func(step int, _ []ai.ToolResult) ai.Turn {
		if step > ai.MaxToolRounds {
			return ai.Turn{Text: "Best I can say.", Stop: ai.StopEnd}
		}
		return another
	}
	res, err = env.api.runAITask(ctx, spec("corr-steps-2"))
	require.NoError(t, err)
	require.Equal(t, ai.EndedAnswered, res.Ended)
	require.Equal(t, "Best I can say.", res.Text)
	require.Equal(t, "The assistant stopped because it took too many steps.", res.Stopped)
	require.Equal(t, "done", taskAudit(t, "corr-steps-2")[auditActionAISessionEnded][0].Attributes["reason"])

	// A job with no name or model is a mistake in the caller.
	_, err = env.api.runAITask(ctx, aiTaskSpec{Model: "claude-opus-5-5"})
	require.Error(t, err)
}

// stuckProvider never answers: its replies wait until they are
// cancelled, as a provider that hangs does.
type stuckProvider struct{ *fakeProvider }

func (p stuckProvider) NewConversation(cfg ai.ConversationConfig) ai.Conversation {
	p.fakeProvider.cfg = cfg
	return stuckConversation(p)
}

type stuckConversation struct{ *fakeProvider }

func (c stuckConversation) SendUser(ctx context.Context, _ string, _ func(string)) (*ai.Turn, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func (c stuckConversation) SendUserImages(ctx context.Context, _ string, _ [][]byte, _ func(string)) (*ai.Turn, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func useProvider(t *testing.T, p ai.Provider) {
	t.Helper()
	old := newAIProvider
	newAIProvider = func(ai.ProviderKind, string, string) (ai.Provider, error) { return p, nil }
	t.Cleanup(func() { newAIProvider = old })
}

func TestAITaskTimesOutAndReportsAFailurePartWay(t *testing.T) {
	env := newCaseChatEnv(t)
	ctx := context.Background()
	c := env.newCase(t, "Trouble")
	spec := aiTaskSpec{
		Task: "investigation", Model: "claude-opus-5-5", Brief: "Look.", OnBehalfOf: "auto",
		CorrelationID: "corr-slow", CaseID: c.ID, Timeout: 50 * time.Millisecond,
	}

	t.Run("timeout", func(t *testing.T) {
		useProvider(t, stuckProvider{env.provider})
		rec := &caseTurnRecorder{}
		spec.OnEvent = rec.onEvent
		res, err := env.api.runAITask(ctx, spec)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.NotNil(t, res)
		require.Empty(t, res.Ended)
		require.Equal(t, "The assistant stopped because it took too long.", res.Stopped)
		acts := taskAudit(t, "corr-slow")
		require.Len(t, acts[auditActionAISessionEnded], 1)
		require.Equal(t, "error", acts[auditActionAISessionEnded][0].Attributes["reason"])
		// The saved turn says it stopped.
		require.NotEmpty(t, rec.message(c.ID, res.ActorID).Error)
	})

	t.Run("provider fails after the first reply", func(t *testing.T) {
		useProvider(t, brokenProvider{env.provider})
		env.provider.script = func(int, []ai.ToolResult) ai.Turn {
			return ai.Turn{Text: "Looking.", Stop: ai.StopToolUse, Usage: ai.Usage{InputTokens: 1000, OutputTokens: 100}, ToolCalls: []ai.ToolCall{
				{ID: "t1", Name: "add_note", Input: toolInput(map[string]any{"text": "Kept."})},
			}}
		}
		spec.CorrelationID, spec.Timeout, spec.OnEvent = "corr-broken", time.Minute, nil
		res, err := env.api.runAITask(ctx, spec)
		require.Error(t, err)
		require.NotNil(t, res)
		require.Equal(t, "It failed: the provider could not be reached.", res.Stopped)
		require.Equal(t, 1, res.ToolCalls)
		// What the part that ran used is known, and what it added stays.
		require.Equal(t, int64(1000), res.Usage.InputTokens)
		require.Len(t, env.detail(t, c.ID).Items, 1)
		require.Equal(t, "error", taskAudit(t, "corr-broken")[auditActionAISessionEnded][0].Attributes["reason"])
	})

	t.Run("cancelled", func(t *testing.T) {
		useProvider(t, stuckProvider{env.provider})
		// Cancelled while the model is being waited for, as when the
		// extension is switched off mid-investigation.
		cctx, cancel := context.WithCancel(ctx)
		defer cancel()
		time.AfterFunc(30*time.Millisecond, cancel)
		spec.CorrelationID = "corr-cancel"
		res, err := env.api.runAITask(cctx, spec)
		require.ErrorIs(t, err, context.Canceled)
		require.Equal(t, "It was stopped.", res.Stopped)
	})
}

func TestAIStructuredCallIsAudited(t *testing.T) {
	env := newCaseChatEnv(t)
	ctx := context.Background()
	jpg := []byte{0xFF, 0xD8, 0xFF, 0xE0, 9}
	schema := ai.OutputSchema{
		Properties: map[string]any{
			"score":    map[string]any{"type": "integer"},
			"category": map[string]any{"type": "string", "enum": []string{"person", "other"}},
			"reason":   map[string]any{"type": "string"},
		},
		Required: []string{"score", "category", "reason"},
	}
	spec := func(corr string) aiStructuredSpec {
		return aiStructuredSpec{
			Task: "triage", Model: "claude-opus-5-5", System: "You score incidents.", Text: "Score this.",
			Images: [][]byte{jpg}, Schema: schema, OnBehalfOf: "auto", CorrelationID: corr,
			ExtraAudit: map[string]string{"incident": "inc-1"},
		}
	}
	reply := `{"score":82,"category":"person","reason":"Someone at the door."}`
	env.provider.script = func(int, []ai.ToolResult) ai.Turn {
		return ai.Turn{Text: reply, Stop: ai.StopEnd, Usage: ai.Usage{InputTokens: 10_000, OutputTokens: 1000}}
	}

	res, err := env.api.runAIStructured(ctx, spec("corr-triage-1"))
	require.NoError(t, err)
	require.JSONEq(t, reply, string(res.JSON))
	require.Equal(t, "triage:claude-opus-5-5", res.ActorID)
	require.Equal(t, "claude-opus-5-5", res.Model)
	require.Equal(t, ai.Usage{InputTokens: 10_000, OutputTokens: 1000}, res.Usage)

	// One message with the picture, the schema, and no tools.
	require.Equal(t, []string{"Score this."}, env.provider.users)
	require.Equal(t, [][][]byte{{jpg}}, env.provider.images)
	require.NotNil(t, env.provider.cfg.Output)
	require.Empty(t, env.provider.cfg.Tools)
	require.Equal(t, "You score incidents.", env.provider.cfg.System)

	acts := taskAudit(t, "corr-triage-1")
	require.Len(t, acts[auditActionAISessionStarted], 1)
	started := acts[auditActionAISessionStarted][0]
	require.Equal(t, defs.AuditActorKindAI, started.ActorKind)
	require.Equal(t, "triage:claude-opus-5-5", started.ActorID)
	require.Equal(t, res.SessionID, started.ResourceID)
	require.Equal(t, "triage", started.Attributes["task"])
	require.Equal(t, "auto", started.Attributes["on_behalf_of"])
	require.Equal(t, "inc-1", started.Attributes["incident"])
	require.Len(t, acts[auditActionAISessionEnded], 1)
	ended := acts[auditActionAISessionEnded][0]
	require.Equal(t, "done", ended.Attributes["reason"])
	require.Equal(t, "10000", ended.Attributes["input_tokens"])
	require.Equal(t, "1000", ended.Attributes["output_tokens"])
	require.NotContains(t, ended.Attributes, "cost_usd")
	require.Empty(t, acts[auditActionAIToolCalled])

	// A reply that is not the object asked for is an error, never a
	// score, and what it used is still on its audit entry.
	for name, bad := range map[string]ai.Turn{
		"prose":      {Text: "Probably a person, I'd say 80.", Stop: ai.StopEnd},
		"wrong type": {Text: `{"score":"high","category":"person","reason":"x"}`, Stop: ai.StopEnd},
		"refused":    {Stop: ai.StopRefusal},
	} {
		bad.Usage = ai.Usage{InputTokens: 10_000}
		env.provider.script = func(int, []ai.ToolResult) ai.Turn { return bad }
		res, err = env.api.runAIStructured(ctx, spec("corr-triage-"+name))
		require.Error(t, err, name)
		require.NotNil(t, res, name)
		require.Empty(t, res.JSON, name)
		require.Equal(t, int64(10_000), res.Usage.InputTokens, name)
		want := "error"
		if name == "refused" {
			want = "refused"
			require.ErrorIs(t, err, ai.ErrRefused)
		}
		ended := taskAudit(t, "corr-triage-"+name)[auditActionAISessionEnded][0]
		require.Equal(t, want, ended.Attributes["reason"], name)
		require.Equal(t, "10000", ended.Attributes["input_tokens"], name)
	}

	// A provider that hangs is cut off.
	useProvider(t, stuckProvider{env.provider})
	s := spec("corr-triage-slow")
	s.Timeout = 50 * time.Millisecond
	res, err = env.api.runAIStructured(ctx, s)
	require.Error(t, err)
	require.Contains(t, err.Error(), "took longer than")
	require.Empty(t, res.JSON)
	require.False(t, errors.Is(err, ai.ErrRefused))
}
