// Tests of what the assistant's journal is used for after a stop of
// the recorder, and of the sweep that keeps it small. A restart is
// made by writing the rows a stop leaves and then forgetting
// everything the process held in memory (restartRecorder).
//
// Calls that are cut off here use tools that only read, or tools made
// in the test itself.
package api //nolint:revive

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/ai"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/rbac"
	"github.com/bluenviron/mediamtx/internal/store"
)

// storedConv describes a conversation row a test writes by hand.
type storedConv struct {
	id, kind, state string
	caseID, jobKey  string
	parentID        string
	quiet           time.Duration
}

// insertStored writes a conversation as the chat would open it now:
// the caller's user, role, connection, model and effort.
func insertStored(t *testing.T, env *caseTestEnv, c storedConv) {
	t.Helper()
	ctx := context.Background()
	_, settings, err := env.api.aiAssistantSettings(ctx)
	require.NoError(t, err)
	conn, err := env.api.aiConnectionFor(ctx, settings.ConnectionID)
	require.NoError(t, err)
	model, effort := aiModelFor(aiPurposeChat, settings)
	task, user := aiTaskCopilot, "user-1"
	if c.kind != store.AIConvChat && c.kind != store.AIConvCaseChat {
		task, user = "investigation", "auto"
	}
	at := time.Now().Add(-c.quiet).UTC()
	require.NoError(t, env.api.Store.AIConversations.Insert(ctx, &store.AIConversation{
		ID: c.id, Kind: c.kind, State: c.state, Task: task, UserID: user, Role: string(rbac.RoleAdmin),
		ConnectionID: conn.ID, Model: model, Effort: effort, CaseID: c.caseID, JobKey: c.jobKey, ParentID: c.parentID,
		CreatedAt: at, UpdatedAt: at,
	}))
}

// setQuiet makes a stored conversation look untouched for d.
func setQuiet(t *testing.T, env *caseTestEnv, id string, d time.Duration) {
	t.Helper()
	_, err := env.api.Store.DB.Exec(`UPDATE ai_conversations SET updated_at = ? WHERE id = ?`,
		store.FormatTime(time.Now().Add(-d).UTC()), id)
	require.NoError(t, err)
}

func setState(t *testing.T, env *caseTestEnv, id, state string) {
	t.Helper()
	_, err := env.api.Store.DB.Exec(`UPDATE ai_conversations SET state = ? WHERE id = ?`, state, id)
	require.NoError(t, err)
}

func storedIDs(t *testing.T, env *caseTestEnv) map[string]*store.AIConversation {
	t.Helper()
	list, err := env.api.Store.AIConversations.List(context.Background())
	require.NoError(t, err)
	out := map[string]*store.AIConversation{}
	for _, c := range list {
		out[c.ID] = c
	}
	return out
}

// recoverAgain runs a recovery pass although one has succeeded.
func recoverAgain(t *testing.T, env *caseTestEnv) {
	t.Helper()
	h := env.api.aiHarness()
	h.recoverMu.Lock()
	h.recovered = false
	h.recoverMu.Unlock()
	require.NoError(t, env.api.aiRecoverOnce(context.Background()))
}

// A chat's session id goes on working after a restart: the model
// conversation is rebuilt from the journal. A changed role, model,
// effort or connection still ends it.
func TestAIChatSurvivesARestart(t *testing.T) {
	env, p := newJournalEnv(t)
	open := func() string {
		t.Helper()
		code, events, msg := env.chat(t, defs.AIChatRequest{Message: "hello"})
		require.Equal(t, http.StatusOK, code, msg)
		return events[0].SessionID
	}
	id := open()
	restartRecorder(env)
	require.Nil(t, env.api.aiSessions().get(id, "user-1"))

	p.script = func(int, []ai.ToolResult) (ai.Turn, error) {
		return ai.Turn{Text: "Still here.", Stop: ai.StopEnd}, nil
	}
	code, events, msg := env.chat(t, defs.AIChatRequest{SessionID: id, Message: "are you still there?"})
	require.Equal(t, http.StatusOK, code, msg)
	require.Equal(t, id, events[0].SessionID)
	require.Equal(t, "answered", events[len(events)-1].Ended)
	require.Equal(t, 2, p.opened())
	require.Equal(t, []string{"user", "continue"}, p.requests())
	h := p.last().History
	require.NoError(t, ai.CheckHistory(h))
	require.Len(t, h, 3)
	require.Equal(t, "hello", afterTimeLine(t, h[0].Text))
	require.Equal(t, "Hello.", h[1].Text)
	require.Equal(t, "are you still there?", afterTimeLine(t, h[2].Text), "nothing was cut off, so nothing says so")
	require.Equal(t, p.cfgs[0].System, p.last().System)
	require.Equal(t, toolNames(p.cfgs[0].Tools), toolNames(p.last().Tools))
	// The conversation is the same one. Its session with the provider
	// ended with the restart and a new one was opened for this message.
	started := auditOf(t, auditActionAISessionStarted, id)
	require.Len(t, started, 2)
	require.Equal(t, "continued", started[1].Attributes["reason"])
	require.Equal(t, aiCloseRestart, endedReason(t, id))
	require.NotNil(t, env.api.aiSessions().get(id, "user-1"))
	require.Equal(t, 2, journalRow(t, env, id).Turn)
	require.True(t, journalRow(t, env, id).Live)

	// Somebody else's id is not found, restart or not.
	restartRecorder(env)
	_, settings, err := env.api.aiAssistantSettings(context.Background())
	require.NoError(t, err)
	_, no := env.api.aiContinue(context.Background(), &aiChatCall{
		userID: "user-2", role: rbac.RoleAdmin, settings: settings, req: defs.AIChatRequest{SessionID: id},
	}, "")
	require.NotNil(t, no)
	require.Equal(t, http.StatusNotFound, no.status)

	// A chat is its user's with the role it was opened with: under
	// another role it does not exist, and it is not removed.
	id = open()
	restartRecorder(env)
	env.role = rbac.RoleViewer
	requests := len(p.requests())
	code, _, msg = env.chat(t, defs.AIChatRequest{SessionID: id, Message: "still there?"})
	require.Equal(t, http.StatusNotFound, code)
	require.Contains(t, msg, "conversation has ended")
	require.Equal(t, requests, len(p.requests()), "the model must not be asked")
	env.role = rbac.RoleAdmin
	require.Equal(t, 1, journalRow(t, env, id).Turn, "it is kept, and shows again when the role comes back")

	// A change of the assistant's settings does not end a chat: it is
	// moved to what the assistant uses now and continued.
	moved := func(want string, change func()) {
		t.Helper()
		id := open()
		restartRecorder(env)
		change()
		code, events, msg := env.chat(t, defs.AIChatRequest{SessionID: id, Message: "still there?"})
		require.Equal(t, http.StatusOK, code, msg)
		require.Equal(t, id, events[0].SessionID)
		require.Equal(t, "answered", events[len(events)-1].Ended)
		row := journalRow(t, env, id)
		require.Equal(t, 2, row.Turn)
		require.True(t, row.Live)
		_, settings, err := env.api.aiAssistantSettings(context.Background())
		require.NoError(t, err)
		model, effort := aiModelFor(aiPurposeChat, settings)
		require.Equal(t, model, row.Model, want)
		require.Equal(t, effort, row.Effort, want)
		require.Equal(t, model, p.last().Model, want)
		require.Equal(t, effort, p.last().Effort, want)
	}
	patch := func(settings map[string]any) {
		t.Helper()
		res, body := env.do(t, http.MethodPatch, "/v1/extensions/"+aiExtensionID, defs.ExtensionUpdate{Settings: settings})
		require.Equal(t, http.StatusOK, res.StatusCode, string(body))
	}
	moved("effort_changed", func() { patch(map[string]any{"effort": "low"}) })
	moved("model_changed", func() { patch(map[string]any{"model": "mystery-1"}) })
	moved("connection_changed", func() {
		code, second, msg := env.connect(t, defs.AIConnectionCreate{
			Provider: "other", BaseURL: "https://models.example.com/v1", APIKey: "sk-test-other-key-9999",
		})
		require.Equal(t, http.StatusCreated, code, msg)
		patch(map[string]any{"connection_id": second.ID})
	})
}

// A stop after the model had finished and before the caller's own work
// was done: the row is still running, with its turn ended. A chat goes
// idle. A case chat gets the answer that was not saved, once, without
// an error line.
func TestAIRecoveryAfterTheModelHadFinished(t *testing.T) {
	env, p := newJournalEnv(t)
	ctx := context.Background()
	c := env.newCase(t, "Gate")

	code, events, msg := env.chat(t, defs.AIChatRequest{Message: "hello"})
	require.Equal(t, http.StatusOK, code, msg)
	chatID := events[0].SessionID

	p.sent = nil
	p.script = func(int, []ai.ToolResult) (ai.Turn, error) {
		if len(p.requests()) == 1 {
			return ai.Turn{Text: "Checking.", Stop: ai.StopToolUse, ToolCalls: []ai.ToolCall{toolCallOf("g", "list_cameras", nil)}}, nil
		}
		return ai.Turn{Text: "It is the gate.", Stop: ai.StopEnd}, nil
	}
	code, events, msg = env.caseChat(t, c.ID, "what is this?")
	require.Equal(t, http.StatusOK, code, msg)
	caseID := events[0].SessionID
	saved := env.messages(t, c.ID)
	require.Len(t, saved, 2)
	require.Equal(t, aiTurnMessageID(caseID, 1), saved[1].ID, "a saved answer is named after its turn")
	require.Equal(t, store.AIConvCaseChat, journalRow(t, env, caseID).Kind)
	require.Equal(t, store.AIConvIdle, journalRow(t, env, caseID).State)

	// The stop came before the answer was saved and the rows set idle.
	_, err := env.api.Store.DB.Exec(`DELETE FROM case_messages WHERE id = ?`, saved[1].ID)
	require.NoError(t, err)
	setState(t, env, chatID, store.AIConvRunning)
	setState(t, env, caseID, store.AIConvRunning)
	restartRecorder(env)
	require.NoError(t, env.api.aiRecoverOnce(ctx))

	require.Equal(t, store.AIConvIdle, journalRow(t, env, chatID).State)
	require.Equal(t, store.AIConvIdle, journalRow(t, env, caseID).State)
	require.Empty(t, auditOf(t, auditActionAISessionInterrupted, chatID), "nothing was cut off")
	require.Empty(t, auditOf(t, auditActionAISessionInterrupted, caseID))
	after := env.messages(t, c.ID)
	require.Len(t, after, 2)
	require.Equal(t, saved[1].ID, after[1].ID)
	require.Equal(t, "assistant", after[1].Role)
	require.Equal(t, saved[1].Author, after[1].Author)
	require.Equal(t, "answered", after[1].Ended)
	require.Empty(t, after[1].Error)
	require.Len(t, after[1].Parts, 3)
	require.Equal(t, "Checking.", after[1].Parts[0].Text)
	require.Equal(t, "list_cameras", after[1].Parts[1].Tool.Name)
	require.False(t, after[1].Parts[1].Tool.Failed)
	require.Equal(t, "It is the gate.", after[1].Parts[2].Text)

	// A second pass adds nothing.
	recoverAgain(t, env)
	require.Len(t, env.messages(t, c.ID), 2)

	// The case chat goes on in the same conversation, not told about
	// a cut, and its next answer is saved under the next turn's id.
	p.script = func(int, []ai.ToolResult) (ai.Turn, error) {
		return ai.Turn{Text: "Yes.", Stop: ai.StopEnd}, nil
	}
	code, events, msg = env.caseChat(t, c.ID, "sure?")
	require.Equal(t, http.StatusOK, code, msg)
	require.Equal(t, caseID, events[0].SessionID)
	last := lastUser(t, p.last().History)
	require.Equal(t, "sure?", afterTimeLine(t, last.Text))
	require.Equal(t, aiCaseSystemPrompt, p.last().System)
	require.Contains(t, toolNames(p.last().Tools), "add_note")
	saved = env.messages(t, c.ID)
	require.Len(t, saved, 4)
	require.Equal(t, aiTurnMessageID(caseID, 2), saved[3].ID)
}

// A stop in the middle of a case chat turn. Recovery gives the open
// calls a result without running anything, writes the audit entries,
// and saves the answer as far as it got, once. The person's next
// message continues the conversation.
func TestAIRecoveryInTheMiddleOfACaseChatTurn(t *testing.T) {
	env, p := newJournalEnv(t)
	ctx := context.Background()
	convs := env.api.Store.AIConversations
	c := env.newCase(t, "Gate")
	require.NoError(t, env.api.aiRecoverOnce(ctx))

	insertStored(t, env, storedConv{id: "conv-cut", kind: store.AIConvCaseChat, state: store.AIConvIdle, caseID: c.ID})
	_, _, err := convs.AppendUser(ctx, "conv-cut", "[Current time: 2026-12-03T10:00:00Z. Recorder time zone: UTC (UTC).]\n\n[The case.]\n\n", "what is this?", 0)
	require.NoError(t, err)
	seq, err := convs.AppendReply(ctx, "conv-cut", "Let me look.", "", []store.AIToolCall{
		{CallID: "c1", Name: "list_cameras"},
		{CallID: "c2", Name: "get_frames", InputJSON: `{"camera":"x"}`},
		{CallID: "c3", Name: "list_recordings"},
	}, 10, 5, "")
	require.NoError(t, err)
	require.NoError(t, convs.StartCall(ctx, "conv-cut", seq, 0, time.Now()))
	require.NoError(t, convs.FinishCall(ctx, "conv-cut", seq, 0, store.AICallOK, "Two cameras.", "Listed the cameras", 0, time.Now()))
	require.NoError(t, convs.StartCall(ctx, "conv-cut", seq, 1, time.Now()))
	require.Equal(t, store.AIConvRunning, journalRow(t, env, "conv-cut").State)

	restartRecorder(env)
	require.NoError(t, env.api.aiRecoverOnce(ctx))

	row := journalRow(t, env, "conv-cut")
	require.Equal(t, store.AIConvInterrupted, row.State)
	require.Empty(t, row.TurnEnded)
	calls := journalCalls(t, env, "conv-cut")
	require.Len(t, calls, 3)
	require.Equal(t, "Two cameras.", calls[0].ResultText, "a result that was stored is left alone")
	require.Equal(t, store.AICallFinished, calls[1].State)
	require.Equal(t, store.AICallFailed, calls[1].Outcome)
	require.Equal(t, aiCutAgain, calls[1].ResultText, "a read tool that was running is simply called again")
	require.Equal(t, store.AICallNotRun, calls[2].Outcome)
	require.Equal(t, aiCutNotRun, calls[2].ResultText)

	called := auditOf(t, auditActionAIToolCalled, "conv-cut")
	require.Len(t, called, 1, "one entry for the call that had started")
	require.Equal(t, "get_frames", called[0].Attributes["tool"])
	require.Equal(t, "cut_off", called[0].Attributes["after_restart"])
	require.Equal(t, defs.AuditOutcomeFailure, called[0].Outcome)
	require.Equal(t, defs.AuditActorKindAI, called[0].ActorKind)
	require.Equal(t, "user-1", called[0].Attributes["on_behalf_of"])
	cut := auditOf(t, auditActionAISessionInterrupted, "conv-cut")
	require.Len(t, cut, 1)
	require.Equal(t, "restart", cut[0].Attributes["reason"])
	require.Equal(t, "1", cut[0].Attributes["calls_not_run"])
	require.Equal(t, "0", cut[0].Attributes["calls_unknown"])

	saved := env.messages(t, c.ID)
	require.Len(t, saved, 1, "exactly one saved answer")
	require.Equal(t, aiTurnMessageID("conv-cut", 1), saved[0].ID)
	require.Equal(t, aiCutAnswerLine, saved[0].Error)
	require.Empty(t, saved[0].Ended)
	require.Len(t, saved[0].Parts, 4)
	require.Equal(t, "Let me look.", saved[0].Parts[0].Text)
	require.False(t, saved[0].Parts[1].Tool.Failed)
	require.Equal(t, "Listed the cameras", saved[0].Parts[1].Tool.Summary)
	require.True(t, saved[0].Parts[2].Tool.Failed)
	require.Equal(t, "finished", saved[0].Parts[2].Tool.State)
	require.True(t, saved[0].Parts[3].Tool.Failed)

	// Every step is safe to repeat.
	recoverAgain(t, env)
	require.Len(t, env.messages(t, c.ID), 1)
	require.Len(t, auditOf(t, auditActionAISessionInterrupted, "conv-cut"), 1)
	require.Len(t, auditOf(t, auditActionAIToolCalled, "conv-cut"), 1)

	// The person's next message continues it, and the model is told.
	code, events, msg := env.caseChat(t, c.ID, "go on")
	require.Equal(t, http.StatusOK, code, msg)
	require.Equal(t, "conv-cut", events[0].SessionID)
	h := p.last().History
	require.NoError(t, ai.CheckHistory(h))
	require.Len(t, h, 4)
	require.Contains(t, h[0].Text, "[The case.]")
	require.Len(t, h[2].Results, 3)
	require.Equal(t, aiCutAgain, h[2].Results[1].Text)
	require.True(t, h[2].Results[1].IsError)
	require.Equal(t, aiCutNotRun, h[2].Results[2].Text)
	require.Equal(t, aiInterruptedNote+"go on", afterTimeLine(t, h[3].Text), "the case is not described a second time")
	require.Equal(t, []string{"continue"}, p.requests())
	require.Len(t, env.messages(t, c.ID), 3)
}

// A guard turn, a helper and a plain background turn are never
// continued. What a guard turn did is written to its decision.
func TestAIRecoveryEndsGuardHelperAndJob(t *testing.T) {
	env, _ := newJournalEnv(t)
	ctx := context.Background()
	convs := env.api.Store.AIConversations
	require.NoError(t, env.api.Store.SmartNotifications.Pass(ctx, &store.SmartDecision{
		EventID: "ev-1", CameraID: env.cam1, EventKind: "person", OccurredAt: time.Now(), Reason: "test",
	}))

	insertStored(t, env, storedConv{id: "conv-guard", kind: store.AIConvGuard, state: store.AIConvIdle, jobKey: "ev-1"})
	_, _, err := convs.AppendUser(ctx, "conv-guard", "", "Someone is at the door.", 0)
	require.NoError(t, err)
	seq, err := convs.AppendReply(ctx, "conv-guard", "", "", []store.AIToolCall{
		{CallID: "a", Name: "test_light", Acts: true},
		{CallID: "b", Name: "test_horn", Acts: true},
		{CallID: "c", Name: "list_cameras"},
		{CallID: "d", Name: "test_wave", Acts: true},
		{CallID: "e", Name: "test_door", Acts: true},
	}, 0, 0, "")
	require.NoError(t, err)
	now := time.Now()
	require.NoError(t, convs.FinishCall(ctx, "conv-guard", seq, 0, store.AICallOK, "On.", "Switched the light on at Front door", 0, now))
	require.NoError(t, convs.FinishCall(ctx, "conv-guard", seq, 1, store.AICallUnknown, "Maybe.", "Sounded the horn", 0, now))
	require.NoError(t, convs.FinishCall(ctx, "conv-guard", seq, 2, store.AICallOK, "Two.", "Listed the cameras", 0, now))
	require.NoError(t, convs.FinishCall(ctx, "conv-guard", seq, 3, store.AICallFailed, "No.", "Waved", 0, now))
	// The last one never started.

	insertStored(t, env, storedConv{id: "conv-helper", kind: store.AIConvHelper, state: store.AIConvIdle, parentID: "conv-parent"})
	_, _, err = convs.AppendUser(ctx, "conv-helper", "", "Sweep the driveway.", 0)
	require.NoError(t, err)
	seq, err = convs.AppendReply(ctx, "conv-helper", "", "", []store.AIToolCall{{CallID: "h", Name: "get_frames"}}, 0, 0, "")
	require.NoError(t, err)
	require.NoError(t, convs.StartCall(ctx, "conv-helper", seq, 0, now))

	insertStored(t, env, storedConv{id: "conv-job", kind: store.AIConvJob, state: store.AIConvIdle})
	insertStored(t, env, storedConv{id: "conv-inv", kind: store.AIConvInvestigation, state: store.AIConvIdle, jobKey: "case-9"})
	_, _, err = convs.AppendUser(ctx, "conv-inv", "", "Look into it.", 0)
	require.NoError(t, err)
	insertStored(t, env, storedConv{id: "conv-inv-done", kind: store.AIConvInvestigation, state: store.AIConvIdle, jobKey: "case-8"})
	_, _, err = convs.AppendUser(ctx, "conv-inv-done", "", "Look into it.", 0)
	require.NoError(t, err)
	_, err = convs.AppendReply(ctx, "conv-inv-done", "Done.", "", nil, 0, 0, store.AITurnAnswered)
	require.NoError(t, err)

	restartRecorder(env)
	require.NoError(t, env.api.aiRecoverOnce(ctx))

	left := storedIDs(t, env)
	require.NotContains(t, left, "conv-guard")
	require.NotContains(t, left, "conv-helper")
	require.NotContains(t, left, "conv-job")
	for _, id := range []string{"conv-guard", "conv-helper", "conv-job"} {
		require.Equal(t, "restart", endedReason(t, id), id)
	}
	d, err := env.api.Store.SmartNotifications.GetDecision(ctx, "ev-1")
	require.NoError(t, err)
	require.Equal(t, []string{
		"Switched the light on at Front door",
		"Sounded the horn (may or may not have happened)",
	}, d.Actions, "what was done, and what may have been; never what failed or was not run")
	// The helper's cut call was audited before its row went.
	called := auditOf(t, auditActionAIToolCalled, "conv-helper")
	require.Len(t, called, 1)
	require.Equal(t, "cut_off", called[0].Attributes["after_restart"])

	// An investigation is left for auto investigations: interrupted,
	// and when its model had finished, with its turn's end kept.
	require.Equal(t, store.AIConvInterrupted, left["conv-inv"].State)
	require.Empty(t, left["conv-inv"].TurnEnded)
	require.Equal(t, store.AIConvInterrupted, left["conv-inv-done"].State)
	require.Equal(t, store.AITurnAnswered, left["conv-inv-done"].TurnEnded)
	require.Empty(t, endedReason(t, "conv-inv"))
}

// Recovery runs once. A caller that arrives while it runs waits for
// it, and a pass that failed is run again by the next caller.
func TestAIRecoverOnceWaitsAndRetries(t *testing.T) {
	env, p := newJournalEnv(t)
	ctx := context.Background()
	convs := env.api.Store.AIConversations
	require.NoError(t, env.api.aiRecoverOnce(ctx))

	// A leftover whose round cannot be closed: the pass fails.
	insertStored(t, env, storedConv{id: "conv-a", kind: store.AIConvChat, state: store.AIConvIdle})
	_, _, err := convs.AppendUser(ctx, "conv-a", "", "hello", 0)
	require.NoError(t, err)
	_, err = convs.AppendReply(ctx, "conv-a", "", "", []store.AIToolCall{{CallID: "x", Name: "list_cameras"}}, 0, 0, "")
	require.NoError(t, err)
	restartRecorder(env)
	unblock := journalBlockWrites(t, env)
	require.Error(t, env.api.aiRecoverOnce(ctx))
	require.Equal(t, store.AIConvRunning, journalRow(t, env, "conv-a").State)
	// Nothing of this process starts before the leftovers are settled.
	// A new chat is refused as a failure of the recorder, as a
	// continued one is: 409 would be taken for the assistant being off.
	code, _, msg := env.chat(t, defs.AIChatRequest{Message: "hello"})
	require.Equal(t, http.StatusInternalServerError, code)
	require.Contains(t, msg, "database could not be read")
	code, _, msg = env.chat(t, defs.AIChatRequest{SessionID: "conv-a", Message: "hello"})
	require.Equal(t, http.StatusInternalServerError, code, msg)
	require.Empty(t, p.requests())
	require.Len(t, storedIDs(t, env), 1)
	// The next caller runs the pass again, and it succeeds.
	unblock()
	require.NoError(t, env.api.aiRecoverOnce(ctx))
	require.Equal(t, store.AIConvInterrupted, journalRow(t, env, "conv-a").State)
	require.Len(t, auditOf(t, auditActionAISessionInterrupted, "conv-a"), 1)

	// A pass that is running: a second caller waits for it.
	var ruled atomic.Int32
	entered, release := make(chan struct{}), make(chan struct{})
	waiting := aiTool{
		def:  ai.ToolDef{Name: "test_checked", Description: "Its rule takes a while.", Properties: map[string]any{}},
		perm: rbac.PermCameraList,
		afterRestart: func(context.Context, *aiToolbox, *store.AIToolCall) aiSettled {
			ruled.Add(1)
			close(entered)
			<-release
			return aiSettled{Text: "Done: the recorder checked.", Outcome: store.AICallOK}
		},
	}
	old := caseChatTools
	caseChatTools = append(append([]aiTool{}, old...), waiting)
	t.Cleanup(func() { caseChatTools = old })
	insertStored(t, env, storedConv{id: "conv-b", kind: store.AIConvChat, state: store.AIConvIdle})
	_, _, err = convs.AppendUser(ctx, "conv-b", "", "hello", 0)
	require.NoError(t, err)
	seq, err := convs.AppendReply(ctx, "conv-b", "", "", []store.AIToolCall{{CallID: "y", Name: "test_checked", Acts: true}}, 0, 0, "")
	require.NoError(t, err)
	require.NoError(t, convs.StartCall(ctx, "conv-b", seq, 0, time.Now()))
	restartRecorder(env)

	first, second := make(chan error, 1), make(chan error, 1)
	go func() { first <- env.api.aiRecoverOnce(ctx) }()
	<-entered
	go func() { second <- env.api.aiRecoverOnce(ctx) }()
	select {
	case <-second:
		t.Fatal("the second caller did not wait for the pass that was running")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	require.NoError(t, <-first)
	require.NoError(t, <-second)
	require.Equal(t, int32(1), ruled.Load(), "the pass ran once")
	// The tool's own rule decided what the cut call is taken to be.
	call := journalCalls(t, env, "conv-b")[0]
	require.Equal(t, store.AICallOK, call.Outcome)
	require.Equal(t, "Done: the recorder checked.", call.ResultText)
	called := auditOf(t, auditActionAIToolCalled, "conv-b")
	require.Len(t, called, 1)
	require.Equal(t, "done", called[0].Attributes["after_restart"])
	require.Equal(t, defs.AuditOutcomeSuccess, called[0].Outcome)
}

// The sweep ends a chat nobody used for two hours, never touches a
// conversation a turn is running, settles a running row nothing holds
// after half an hour, removes anything after a day, and leaves an
// interrupted investigation alone until then.
func TestAISweep(t *testing.T) {
	env, _ := newJournalEnv(t)
	ctx := context.Background()
	convs := env.api.Store.AIConversations
	require.NoError(t, env.api.aiRecoverOnce(ctx))

	insertStored(t, env, storedConv{id: "chat-quiet", kind: store.AIConvChat, state: store.AIConvIdle, quiet: 3 * time.Hour})
	insertStored(t, env, storedConv{id: "chat-cut-quiet", kind: store.AIConvChat, state: store.AIConvInterrupted, quiet: 3 * time.Hour})
	insertStored(t, env, storedConv{id: "chat-fresh", kind: store.AIConvChat, state: store.AIConvIdle, quiet: time.Hour})
	insertStored(t, env, storedConv{id: "chat-live", kind: store.AIConvChat, state: store.AIConvRunning, quiet: 3 * time.Hour})
	env.api.aiHarness().setLive("chat-live", true)
	insertStored(t, env, storedConv{id: "chat-busy", kind: store.AIConvChat, state: store.AIConvRunning, quiet: 5 * time.Minute})
	insertStored(t, env, storedConv{id: "chat-stuck", kind: store.AIConvChat, state: store.AIConvIdle})
	_, _, err := convs.AppendUser(ctx, "chat-stuck", "", "hello", 0)
	require.NoError(t, err)
	_, err = convs.AppendReply(ctx, "chat-stuck", "", "", []store.AIToolCall{{CallID: "x", Name: "list_cameras"}}, 0, 0, "")
	require.NoError(t, err)
	setQuiet(t, env, "chat-stuck", 31*time.Minute)
	insertStored(t, env, storedConv{id: "chat-done-stuck", kind: store.AIConvChat, state: store.AIConvIdle})
	_, _, err = convs.AppendUser(ctx, "chat-done-stuck", "", "hello", 0)
	require.NoError(t, err)
	_, err = convs.AppendReply(ctx, "chat-done-stuck", "Hello.", "", nil, 0, 0, store.AITurnAnswered)
	require.NoError(t, err)
	setQuiet(t, env, "chat-done-stuck", 31*time.Minute)
	insertStored(t, env, storedConv{id: "guard-stuck", kind: store.AIConvGuard, state: store.AIConvRunning, quiet: 31 * time.Minute})
	insertStored(t, env, storedConv{id: "job-old", kind: store.AIConvJob, state: store.AIConvIdle, quiet: 11 * time.Minute})
	insertStored(t, env, storedConv{id: "job-new", kind: store.AIConvJob, state: store.AIConvIdle, quiet: time.Minute})
	insertStored(t, env, storedConv{id: "helper-old", kind: store.AIConvHelper, state: store.AIConvInterrupted, quiet: 11 * time.Minute})
	insertStored(t, env, storedConv{id: "inv-waiting", kind: store.AIConvInvestigation, state: store.AIConvInterrupted, jobKey: "case-1", quiet: 23 * time.Hour})
	insertStored(t, env, storedConv{id: "inv-old", kind: store.AIConvInvestigation, state: store.AIConvInterrupted, jobKey: "case-2", quiet: 25 * time.Hour})
	insertStored(t, env, storedConv{id: "running-old", kind: store.AIConvInvestigation, state: store.AIConvRunning, jobKey: "case-3", quiet: 25 * time.Hour})

	// A chat a session in memory holds, quiet for too long.
	code, events, msg := env.chat(t, defs.AIChatRequest{Message: "hello"})
	require.Equal(t, http.StatusOK, code, msg)
	heldID := events[0].SessionID
	held := env.api.aiSessions().get(heldID, "user-1")
	require.NotNil(t, held)
	setQuiet(t, env, heldID, 3*time.Hour)

	env.api.aiSweep(ctx, time.Now())

	left := storedIDs(t, env)
	// A quiet chat is closed for the provider and kept.
	for _, id := range []string{"chat-quiet", "chat-cut-quiet", heldID} {
		require.Contains(t, left, id)
		require.False(t, left[id].Live, id)
		require.Equal(t, "idle", endedReason(t, id), id)
	}
	for id, why := range map[string]string{
		"job-old": "abandoned", "helper-old": "abandoned", "inv-old": "abandoned", "running-old": "abandoned",
		"guard-stuck": "stuck",
	} {
		require.NotContains(t, left, id)
		require.Equal(t, why, endedReason(t, id), id)
	}
	require.True(t, held.closed, "the session in memory was ended")
	require.Nil(t, env.api.aiSessions().get(heldID, "user-1"))

	require.Equal(t, store.AIConvIdle, left["chat-fresh"].State)
	require.True(t, left["chat-fresh"].Live)
	require.Equal(t, store.AIConvRunning, left["chat-live"].State, "a conversation a turn is running is never touched")
	require.Equal(t, store.AIConvRunning, left["chat-busy"].State, "a running row is given half an hour")
	require.Contains(t, left, "job-new")
	require.Equal(t, store.AIConvInterrupted, left["inv-waiting"].State, "an interrupted investigation belongs to auto investigations")

	// The row nothing held is settled as after a restart, without one.
	require.Equal(t, store.AIConvInterrupted, left["chat-stuck"].State)
	call := journalCalls(t, env, "chat-stuck")[0]
	require.Equal(t, store.AICallNotRun, call.Outcome)
	require.Equal(t, aiCutNotRun, call.ResultText)
	cut := auditOf(t, auditActionAISessionInterrupted, "chat-stuck")
	require.Len(t, cut, 1)
	require.Equal(t, "stuck", cut[0].Attributes["reason"])
	// One whose model had finished only needed to be set idle.
	require.Equal(t, store.AIConvIdle, left["chat-done-stuck"].State)
	require.Empty(t, auditOf(t, auditActionAISessionInterrupted, "chat-done-stuck"))

	// A second sweep right away changes nothing.
	env.api.aiSweep(ctx, time.Now())
	require.Len(t, storedIDs(t, env), len(left))
	require.Len(t, auditOf(t, auditActionAISessionEnded, "chat-quiet"), 1)
}

// A new chat whose row cannot be stored is a failure of the recorder
// (500), not the assistant being off (409).
func TestAIChatOpenFailsWith500WhenTheRowCannotBeStored(t *testing.T) {
	env, p := newJournalEnv(t)
	require.NoError(t, env.api.aiRecoverOnce(context.Background()))
	_, err := env.api.Store.DB.Exec(`
		CREATE TRIGGER test_block_convs BEFORE INSERT ON ai_conversations
		BEGIN SELECT RAISE(ABORT, 'the test made this write fail'); END`)
	require.NoError(t, err)
	code, _, msg := env.chat(t, defs.AIChatRequest{Message: "hello"})
	require.Equal(t, http.StatusInternalServerError, code, msg)
	require.Contains(t, msg, "database could not be written")
	require.Empty(t, p.requests())
}

// A chat cut by a restart whose next message is the first thing the
// new process sees: recovery runs before the row is read, so the cut
// turn is closed once, as cut by the restart, and not again as stuck.
func TestAIChatCutByARestartIsClosedOnce(t *testing.T) {
	env, p := newJournalEnv(t)
	ctx := context.Background()
	convs := env.api.Store.AIConversations
	insertStored(t, env, storedConv{id: "conv-cut", kind: store.AIConvChat, state: store.AIConvIdle})
	_, _, err := convs.AppendUser(ctx, "conv-cut", "", "hello", 0)
	require.NoError(t, err)
	seq, err := convs.AppendReply(ctx, "conv-cut", "", "", []store.AIToolCall{{CallID: "x", Name: "list_cameras"}}, 0, 0, "")
	require.NoError(t, err)
	require.NoError(t, convs.StartCall(ctx, "conv-cut", seq, 0, time.Now()))
	require.Equal(t, store.AIConvRunning, journalRow(t, env, "conv-cut").State)
	restartRecorder(env)

	code, events, msg := env.chat(t, defs.AIChatRequest{SessionID: "conv-cut", Message: "and now?"})
	require.Equal(t, http.StatusOK, code, msg)
	require.Equal(t, defs.AIChatEventDone, events[len(events)-1].Type)
	cut := auditOf(t, auditActionAISessionInterrupted, "conv-cut")
	require.Len(t, cut, 1)
	require.Equal(t, aiCloseRestart, cut[0].Attributes["reason"])
	require.NotEmpty(t, p.requests())
}

// The next message of an interrupted chat cannot read the journal for
// a moment. The turn fails and the conversation is kept: the message
// after it continues it.
func TestAIChatIsKeptWhenTheRebuildCannotReadTheJournal(t *testing.T) {
	env, p := newJournalEnv(t)
	p.script = func(step int, _ []ai.ToolResult) (ai.Turn, error) {
		switch step {
		case 0:
			return ai.Turn{Text: "Checking.", Stop: ai.StopToolUse, ToolCalls: []ai.ToolCall{toolCallOf("a", "list_cameras", nil)}}, nil
		case 1:
			return ai.Turn{}, errors.New("the provider could not be reached")
		}
		return ai.Turn{Text: "Two cameras.", Stop: ai.StopEnd}, nil
	}
	code, events, msg := env.chat(t, defs.AIChatRequest{Message: "which cameras?"})
	require.Equal(t, http.StatusOK, code, msg)
	id := events[0].SessionID
	require.Equal(t, store.AIConvInterrupted, journalRow(t, env, id).State)
	opened := p.opened()

	// A stored value that cannot be read: the calls of the journal
	// cannot be listed, while its rows can still be written.
	var finishedAt string
	require.NoError(t, env.api.Store.DB.QueryRow(
		`SELECT finished_at FROM ai_tool_calls WHERE conversation_id = ?`, id).Scan(&finishedAt))
	_, err := env.api.Store.DB.Exec(`UPDATE ai_tool_calls SET finished_at = 'unreadable' WHERE conversation_id = ?`, id)
	require.NoError(t, err)
	code, events, msg = env.chat(t, defs.AIChatRequest{SessionID: id, Message: "and now?"})
	require.Equal(t, http.StatusOK, code, msg)
	last := events[len(events)-1]
	require.Equal(t, defs.AIChatEventError, last.Type)
	require.True(t, last.Resumable, "the client keeps the session id")
	require.Contains(t, last.Message, "database could not be read")
	require.NotNil(t, env.api.aiSessions().get(id, "user-1"), "the session is kept")
	require.Empty(t, endedReason(t, id))
	require.Equal(t, opened, p.opened(), "no model conversation was made")
	_, err = env.api.Store.AIConversations.Get(context.Background(), id)
	require.NoError(t, err, "the stored conversation is kept")

	_, err = env.api.Store.DB.Exec(`UPDATE ai_tool_calls SET finished_at = ? WHERE conversation_id = ?`, finishedAt, id)
	require.NoError(t, err)
	code, events, msg = env.chat(t, defs.AIChatRequest{SessionID: id, Message: "again?"})
	require.Equal(t, http.StatusOK, code, msg)
	require.Equal(t, id, events[0].SessionID)
	require.Equal(t, defs.AIChatEventDone, events[len(events)-1].Type)
	require.Equal(t, opened+1, p.opened())
	require.NoError(t, ai.CheckHistory(p.last().History))
}

// A rebuild that fails for good still ends the conversation, and one
// that only could not read does not.
func TestAIRebuildImpossible(t *testing.T) {
	require.True(t, aiRebuildImpossible(fmt.Errorf("%w: a call has no result", errAIBadHistory)))
	require.True(t, aiRebuildImpossible(store.ErrAIConnectionNotFound))
	require.True(t, aiRebuildImpossible(&aiNoProviderError{err: errors.New("the stored API key could not be read")}))
	require.False(t, aiRebuildImpossible(context.Canceled))
	require.False(t, aiRebuildImpossible(context.DeadlineExceeded))
	require.False(t, aiRebuildImpossible(errors.New("database is locked")))
}

// What a guard turn did is written to its decision by a later pass
// when the pass that closed its round stopped before writing it. A
// list the turn itself wrote is left alone.
func TestAIRecoverySavesGuardActionsOnALaterPass(t *testing.T) {
	env, _ := newJournalEnv(t)
	ctx := context.Background()
	convs := env.api.Store.AIConversations
	guard := func(id, event string) {
		t.Helper()
		require.NoError(t, env.api.Store.SmartNotifications.Pass(ctx, &store.SmartDecision{
			EventID: event, CameraID: env.cam1, EventKind: "person", OccurredAt: time.Now(), Reason: "test",
		}))
		insertStored(t, env, storedConv{id: id, kind: store.AIConvGuard, state: store.AIConvIdle, jobKey: event})
		_, _, err := convs.AppendUser(ctx, id, "", "Someone is at the door.", 0)
		require.NoError(t, err)
		seq, err := convs.AppendReply(ctx, id, "", "", []store.AIToolCall{
			{CallID: "a", Name: "test_light", Acts: true},
			{CallID: "b", Name: "test_horn", Acts: true},
		}, 0, 0, "")
		require.NoError(t, err)
		now := time.Now()
		require.NoError(t, convs.FinishCall(ctx, id, seq, 0, store.AICallOK, "On.", "Switched the light on at Front door", 0, now))
		require.NoError(t, convs.FinishCall(ctx, id, seq, 1, store.AICallUnknown, "Maybe.", "Sounded the horn", 0, now))
		// The round was closed by a pass that then stopped.
		setState(t, env, id, store.AIConvInterrupted)
	}
	guard("conv-guard-a", "ev-a")
	guard("conv-guard-b", "ev-b")
	require.NoError(t, env.api.Store.SmartNotifications.SetDecisionActions(ctx, "ev-b", []string{"Looked at Front door live"}))

	restartRecorder(env)
	require.NoError(t, env.api.aiRecoverOnce(ctx))

	left := storedIDs(t, env)
	require.NotContains(t, left, "conv-guard-a")
	require.NotContains(t, left, "conv-guard-b")
	d, err := env.api.Store.SmartNotifications.GetDecision(ctx, "ev-a")
	require.NoError(t, err)
	require.Equal(t, []string{
		"Switched the light on at Front door",
		"Sounded the horn (may or may not have happened)",
	}, d.Actions)
	d, err = env.api.Store.SmartNotifications.GetDecision(ctx, "ev-b")
	require.NoError(t, err)
	require.Equal(t, []string{"Looked at Front door live"}, d.Actions, "what the turn itself wrote is kept")
}

// voiceStored writes a spoken conversation's journal row by hand, as
// the conversation at a camera opens it.
func voiceStored(t *testing.T, env *voiceEnv, id, state, eventID string, quiet time.Duration) {
	t.Helper()
	ctx := context.Background()
	_, assistant, err := env.api.aiAssistantSettings(ctx)
	require.NoError(t, err)
	model, effort := aiModelFor(aiPurposeVoice, assistant)
	at := time.Now().Add(-quiet).UTC()
	require.NoError(t, env.api.Store.AIConversations.Insert(ctx, &store.AIConversation{
		ID: id, Kind: store.AIConvVoice, State: state, Task: aiTaskVoice, UserID: autoOnBehalfOf, Role: string(aiServiceRole),
		ConnectionID: assistant.ConnectionID, Model: model, Effort: effort,
		JobKey: "voice:" + eventID, CorrelationID: eventID, Subjects: eventID,
		CreatedAt: at, UpdatedAt: at,
	}))
}

// A spoken conversation at a camera is never taken up again. Whatever
// state its row was left in, recovery only ends it: the model is not
// asked, a tool call that was cut is not settled or run again, and
// nothing is said through the loudspeaker.
func TestAIRecoveryEndsASpokenConversationWithoutAWord(t *testing.T) {
	env := newVoiceEnv(t)
	a := env.api
	ctx := context.Background()
	convs := a.Store.AIConversations

	voiceStored(t, env, "voice-idle", store.AIConvIdle, "ev-idle", 0)
	_, _, err := convs.AppendUser(ctx, "voice-idle", "", "A visitor rang the doorbell.", 0)
	require.NoError(t, err)
	_, err = convs.AppendReply(ctx, "voice-idle", "Hello. How can I help you?", "", nil, 0, 0, store.AITurnAnswered)
	require.NoError(t, err)

	// Cut in the middle of a turn, with tell_owner started and no result.
	voiceStored(t, env, "voice-running", store.AIConvRunning, "ev-running", 0)
	_, _, err = convs.AppendUser(ctx, "voice-running", "", `The visitor said: "I have a parcel for you"`, 0)
	require.NoError(t, err)
	seq, err := convs.AppendReply(ctx, "voice-running", "", "", []store.AIToolCall{
		{CallID: "t1", Name: "tell_owner", Acts: true, InputJSON: `{"text":"A courier has a parcel."}`},
	}, 0, 0, "")
	require.NoError(t, err)
	require.NoError(t, convs.StartCall(ctx, "voice-running", seq, 0, time.Now()))

	voiceStored(t, env, "voice-interrupted", store.AIConvInterrupted, "ev-interrupted", 0)
	_, _, err = convs.AppendUser(ctx, "voice-interrupted", "", `The visitor said: "is anyone home"`, 0)
	require.NoError(t, err)

	restartRecorder(env.caseTestEnv)
	require.NoError(t, a.aiRecoverOnce(ctx))

	require.Empty(t, env.voiceRows(t), "a spoken conversation was kept to be continued")
	ended := map[string]int{}
	for _, e := range auditActions(t)[auditActionAISessionEnded] {
		ended[e.ResourceID]++
		require.Equal(t, "restart", e.Attributes["reason"], e.ResourceID)
	}
	require.Equal(t, map[string]int{"voice-idle": 1, "voice-running": 1, "voice-interrupted": 1}, ended)

	env.talk.mu.Lock()
	asked := len(env.talk.asks)
	env.talk.mu.Unlock()
	require.Zero(t, asked, "the model was asked something")
	pcm, _, _ := env.session.heard()
	require.Empty(t, pcm, "the loudspeaker was sent something")
	require.Empty(t, env.voice.heard(), "something was made into speech")
	require.Empty(t, env.outbox(t), "the owner was told again")
	require.Empty(t, auditActions(t)[auditActionAIToolCalled], "a cut tool call was settled as if the conversation went on")
	require.Empty(t, auditActions(t)[auditActionAIOwnerTold])
	require.False(t, a.voiceLive(env.door))
	require.True(t, env.free(env.door))

	// The tidying between restarts does the same with a row nothing
	// holds, in any state, once it has been quiet for one sweep's time.
	// A fresh row is the one a conversation has just opened and is left.
	voiceStored(t, env, "voice-left-idle", store.AIConvIdle, "ev-a", aiJournalSweep+time.Minute)
	voiceStored(t, env, "voice-left-running", store.AIConvRunning, "ev-b", aiJournalSweep+time.Minute)
	voiceStored(t, env, "voice-left-interrupted", store.AIConvInterrupted, "ev-c", aiJournalSweep+time.Minute)
	voiceStored(t, env, "voice-fresh", store.AIConvIdle, "ev-d", 0)
	a.aiSweep(ctx, time.Now())
	rows := env.voiceRows(t)
	require.Len(t, rows, 1)
	require.Equal(t, "voice-fresh", rows[0].ID)
	for _, id := range []string{"voice-left-idle", "voice-left-running", "voice-left-interrupted"} {
		require.Equal(t, "abandoned", endedReason(t, id), id)
	}
	env.talk.mu.Lock()
	asked = len(env.talk.asks)
	env.talk.mu.Unlock()
	require.Zero(t, asked)

	// A leftover settled by rule (a running row found stuck) is ended
	// too, never closed as a chat a person could continue.
	setState(t, env.caseTestEnv, "voice-fresh", store.AIConvRunning)
	fresh, err := convs.Get(ctx, "voice-fresh")
	require.NoError(t, err)
	require.NoError(t, a.aiSettleLeftover(ctx, fresh, aiCloseStuck))
	require.Empty(t, env.voiceRows(t))
	require.Equal(t, aiCloseStuck, endedReason(t, "voice-fresh"))

	// Its toolbox has no tools: nothing can be run for it by name.
	require.Empty(t, a.aiToolboxOf(&store.AIConversation{Kind: store.AIConvVoice}).tools)
}
