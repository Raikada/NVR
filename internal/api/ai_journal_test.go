// Tests of the assistant's journal: what a turn writes down, and how a
// conversation goes on after a turn that failed, was stopped or took
// too many steps. No real provider is called: a scripted one is put in
// through the newAIProvider seam, and it records the history every
// model conversation is built with.
//
// Calls that are cut off here use tools that only read, or tools made
// in the test itself.
package api //nolint:revive

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/ai"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/rbac"
	"github.com/bluenviron/mediamtx/internal/store"
)

// journalProvider replies from a script and records every
// conversation it is asked to open, with its history.
type journalProvider struct {
	mu sync.Mutex
	// cfgs are the configurations of the conversations opened, oldest first.
	cfgs []ai.ConversationConfig
	// sent says what each request was: user, images, results, continue.
	sent   []string
	users  []string
	images [][][]byte
	// results are the tool results of each results request.
	results [][]ai.ToolResult
	steps   int
	script  func(step int, results []ai.ToolResult) (ai.Turn, error)
}

func (p *journalProvider) ListModels(context.Context) ([]ai.ModelInfo, error) {
	return []ai.ModelInfo{{ID: "claude-opus-5-5"}, {ID: "mystery-1"}}, nil
}

func (p *journalProvider) NewConversation(cfg ai.ConversationConfig) ai.Conversation {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cfgs = append(p.cfgs, cfg)
	return &journalConv{p: p, model: cfg.Model}
}

// last is the configuration of the newest conversation.
func (p *journalProvider) last() ai.ConversationConfig {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cfgs[len(p.cfgs)-1]
}

func (p *journalProvider) opened() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.cfgs)
}

func (p *journalProvider) requests() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string{}, p.sent...)
}

type journalConv struct {
	p     *journalProvider
	model string
}

func (c *journalConv) reply(kind string, results []ai.ToolResult, onText func(string)) (*ai.Turn, error) {
	c.p.mu.Lock()
	step := c.p.steps
	c.p.steps++
	c.p.sent = append(c.p.sent, kind)
	script := c.p.script
	c.p.mu.Unlock()
	t, err := script(step, results)
	if err != nil {
		return nil, err
	}
	if t.Text != "" && onText != nil {
		onText(t.Text)
	}
	if t.Model == "" {
		t.Model = c.model
	}
	return &t, nil
}

func (c *journalConv) SendUser(_ context.Context, text string, onText func(string)) (*ai.Turn, error) {
	c.p.mu.Lock()
	c.p.users = append(c.p.users, text)
	c.p.mu.Unlock()
	return c.reply("user", nil, onText)
}

func (c *journalConv) SendUserImages(_ context.Context, text string, images [][]byte, onText func(string)) (*ai.Turn, error) {
	c.p.mu.Lock()
	c.p.users = append(c.p.users, text)
	c.p.images = append(c.p.images, images)
	c.p.mu.Unlock()
	return c.reply("images", nil, onText)
}

func (c *journalConv) SendToolResults(_ context.Context, _ []ai.ToolCall, results []ai.ToolResult, onText func(string)) (*ai.Turn, error) {
	c.p.mu.Lock()
	c.p.results = append(c.p.results, results)
	c.p.mu.Unlock()
	return c.reply("results", results, onText)
}

func (c *journalConv) Continue(_ context.Context, onText func(string)) (*ai.Turn, error) {
	return c.reply("continue", nil, onText)
}

// newJournalEnv is the case chat environment (the plain chat, the case
// chat, a stored connection, the assistant switched on) with a
// journalProvider as its provider.
func newJournalEnv(t *testing.T) (*caseTestEnv, *journalProvider) {
	t.Helper()
	env := newCaseChatEnv(t)
	a := env.api
	t.Cleanup(func() {
		aiHarnessesMu.Lock()
		delete(aiHarnesses, a)
		aiHarnessesMu.Unlock()
	})
	p := &journalProvider{script: func(int, []ai.ToolResult) (ai.Turn, error) {
		return ai.Turn{Text: "Hello.", Stop: ai.StopEnd}, nil
	}}
	useProvider(t, p)
	return env, p
}

// restartRecorder leaves the API as a recorder that has just started
// on the same database: nothing is held in memory, and recovery has
// not run. The harness and the session stores are kept per API, so
// this is what a second API on the same store would be.
func restartRecorder(env *caseTestEnv) {
	aiHarnessesMu.Lock()
	delete(aiHarnesses, env.api)
	aiHarnessesMu.Unlock()
	env.api.aiSessions().dropAll()
	env.api.caseChatSessions().dropAll()
}

func journalRow(t *testing.T, env *caseTestEnv, id string) *store.AIConversation {
	t.Helper()
	c, err := env.api.Store.AIConversations.Get(context.Background(), id)
	require.NoError(t, err)
	return c
}

func journalGone(t *testing.T, env *caseTestEnv, id string) {
	t.Helper()
	// A chat's session is ended once its handler has let go of it.
	require.Eventually(t, func() bool {
		_, err := env.api.Store.AIConversations.Get(context.Background(), id)
		return errors.Is(err, store.ErrAIConversationNotFound)
	}, 2*time.Second, 5*time.Millisecond, "the conversation's row is still stored")
}

func journalCalls(t *testing.T, env *caseTestEnv, id string) []*store.AIToolCall {
	t.Helper()
	calls, err := env.api.Store.AIConversations.Calls(context.Background(), id, 0)
	require.NoError(t, err)
	return calls
}

func journalMessages(t *testing.T, env *caseTestEnv, id string) []*store.AIMessage {
	t.Helper()
	msgs, err := env.api.Store.AIConversations.Messages(context.Background(), id, 0)
	require.NoError(t, err)
	return msgs
}

// endedReason is the reason on the ai.session.ended entry of a session.
func endedReason(t *testing.T, sessionID string) string {
	t.Helper()
	for _, e := range auditActions(t)[auditActionAISessionEnded] {
		if e.ResourceID == sessionID {
			return e.Attributes["reason"]
		}
	}
	return ""
}

func auditOf(t *testing.T, action, sessionOrCorrelation string) []defs.AuditLogEntry {
	t.Helper()
	var out []defs.AuditLogEntry
	for _, e := range auditActions(t)[action] {
		if e.CorrelationID == sessionOrCorrelation || e.ResourceID == sessionOrCorrelation {
			out = append(out, e)
		}
	}
	return out
}

func toolCallOf(id, name string, input map[string]any) ai.ToolCall {
	return ai.ToolCall{ID: id, Name: name, Input: toolInput(input)}
}

// afterTimeLine is a user message without the line the recorder puts
// first.
func afterTimeLine(t *testing.T, text string) string {
	t.Helper()
	require.True(t, strings.HasPrefix(text, "[Current time: "), text)
	_, rest, ok := strings.Cut(text, ".]\n\n")
	require.True(t, ok, text)
	return rest
}

// lastUser is the newest user message of a history.
func lastUser(t *testing.T, h []ai.Message) ai.Message {
	t.Helper()
	for i := len(h) - 1; i >= 0; i-- {
		if h[i].Role == ai.RoleUser {
			return h[i]
		}
	}
	t.Fatal("the history has no user message")
	return ai.Message{}
}

// A chat turn is written down step by step: the message with what the
// recorder put in front of it kept apart, each reply, each call with
// its result. No picture is in the journal's own rows; a kept chat has
// small copies of them apart (TestAIConversationsListReadRenameDelete).
func TestAIJournalWritesATurnWithoutItsPictures(t *testing.T) {
	env, p := newJournalEnv(t)
	insertCameras(t, env)
	from, to := env.at(1).Format(time.RFC3339Nano), env.at(2).Format(time.RFC3339Nano)
	p.script = func(step int, _ []ai.ToolResult) (ai.Turn, error) {
		if step == 0 {
			return ai.Turn{
				Text: "Looking.", Stop: ai.StopToolUse, Usage: ai.Usage{InputTokens: 100, CacheReadTokens: 20, OutputTokens: 7},
				ToolCalls: []ai.ToolCall{
					toolCallOf("t1", "get_frames", map[string]any{"camera": env.cam1, "from": from, "to": to, "every": 0.5}),
					toolCallOf("t2", "list_cameras", nil),
				},
			}, nil
		}
		return ai.Turn{Text: "Nothing moved.", Stop: ai.StopEnd, Usage: ai.Usage{InputTokens: 200, OutputTokens: 9}}, nil
	}
	code, events, msg := env.chat(t, defs.AIChatRequest{Message: "what happened at the gate?"})
	require.Equal(t, http.StatusOK, code, msg)
	require.Equal(t, defs.AIChatEventSession, events[0].Type)
	require.True(t, events[0].Resumable, "the session event says the conversation is kept")
	id := events[0].SessionID
	// The frames were really returned to the model and the person.
	require.NotEmpty(t, p.results[0][0].Images)
	require.NotEmpty(t, finishedTools(events)["t1"].Thumbnails)

	row := journalRow(t, env, id)
	require.Equal(t, store.AIConvChat, row.Kind)
	require.Equal(t, store.AIConvIdle, row.State)
	require.Equal(t, store.AITurnAnswered, row.TurnEnded)
	require.Equal(t, 1, row.Turn)
	require.Equal(t, "user-1", row.UserID)
	require.Equal(t, string(rbac.RoleAdmin), row.Role)
	require.Equal(t, "claude-opus-5-5", row.Model)
	require.Equal(t, int64(320), row.InputTokens)
	require.Equal(t, int64(16), row.OutputTokens)

	msgs := journalMessages(t, env, id)
	require.Len(t, msgs, 3)
	require.Equal(t, "user", msgs[0].Role)
	require.Equal(t, "what happened at the gate?", msgs[0].Text, "the person's words are stored apart")
	require.True(t, strings.HasPrefix(msgs[0].Lead, "[Current time: "))
	require.True(t, strings.HasSuffix(msgs[0].Lead, ".]\n\n"))
	require.Equal(t, msgs[0].Lead+msgs[0].Text, p.users[0], "lead and text together are what was sent")
	require.Equal(t, "Looking.", msgs[1].Text)
	require.Equal(t, "Nothing moved.", msgs[2].Text)

	calls := journalCalls(t, env, id)
	require.Len(t, calls, 2)
	require.Equal(t, "get_frames", calls[0].Name)
	require.Equal(t, store.AICallFinished, calls[0].State)
	require.Equal(t, store.AICallOK, calls[0].Outcome)
	require.Equal(t, len(p.results[0][0].Images), calls[0].Pictures, "only the number of pictures is kept")
	require.Positive(t, calls[0].Pictures)
	require.False(t, calls[0].StartedAt.IsZero())
	require.False(t, calls[0].FinishedAt.IsZero())
	require.Equal(t, 1, calls[1].Position)
	require.False(t, calls[1].Acts)

	// No picture is in any column of the journal, as bytes or as base64.
	for _, q := range []string{
		`SELECT COALESCE(lead,'') || COALESCE(text,'') || COALESCE(replay,'') FROM ai_messages`,
		`SELECT COALESCE(input_json,'') || COALESCE(result_text,'') || COALESCE(summary,'') FROM ai_tool_calls`,
		`SELECT COALESCE(compacted,'') || COALESCE(kept_json,'') FROM ai_conversations`,
	} {
		rows, err := env.api.Store.DB.Query(q)
		require.NoError(t, err)
		for rows.Next() {
			var text string
			require.NoError(t, rows.Scan(&text))
			require.NotContains(t, text, "\xff\xd8\xff", "a picture is in the journal")
			require.NotContains(t, text, "/9j/", "a picture is in the journal as base64")
			require.Less(t, len(text), 20_000, "a row of the journal is as large as a picture")
		}
		require.NoError(t, rows.Err())
		rows.Close()
	}

	// The next message goes to the same model conversation.
	code, events, msg = env.chat(t, defs.AIChatRequest{SessionID: id, Message: "thanks"})
	require.Equal(t, http.StatusOK, code, msg)
	require.Equal(t, id, events[0].SessionID)
	require.Equal(t, 1, p.opened(), "an answered turn keeps the model's own memory")
	require.Equal(t, 2, journalRow(t, env, id).Turn)
}

// The audit entry of a call is written once the call's result is in
// the journal, not before.
func TestAIToolAuditIsWrittenAfterTheJournal(t *testing.T) {
	env, _ := newJournalEnv(t)
	ctx := context.Background()
	sess, err := env.api.openAISession(ctx, aiSettings{Model: "claude-opus-5-5"}, "user-1", rbac.RoleAdmin, aiSessionSpec{
		system: aiSystemPrompt, tools: aiTools, kind: store.AIConvChat,
	})
	require.NoError(t, err)
	_, _, err = env.api.Store.AIConversations.AppendUser(ctx, sess.id, "", "which cameras?", 0)
	require.NoError(t, err)
	call := toolCallOf("c1", "list_cameras", nil)
	require.NoError(t, sess.journal.Replied(ctx, &ai.Turn{Stop: ai.StopToolUse, ToolCalls: []ai.ToolCall{call}}, false))
	require.NoError(t, sess.journal.ToolStarted(ctx, call))

	res := sess.toolbox.Call(ctx, call)
	require.False(t, res.IsError, res.Text)
	require.Empty(t, auditOf(t, auditActionAIToolCalled, sess.id), "the entry must wait for the journal")
	require.Equal(t, store.AICallStarted, journalCalls(t, env, sess.id)[0].State)

	require.NoError(t, sess.journal.ToolFinished(ctx, call, &res, true))
	require.Equal(t, store.AICallFinished, journalCalls(t, env, sess.id)[0].State)
	entries := auditOf(t, auditActionAIToolCalled, sess.id)
	require.Len(t, entries, 1)
	require.Equal(t, "list_cameras", entries[0].Attributes["tool"])

	// A toolbox with no journal writes its entry at once, as before.
	bare := &aiToolbox{api: env.api, role: rbac.RoleAdmin, actorID: "copilot:m", correlationID: "bare-1"}
	bare.Call(ctx, call)
	require.Len(t, auditOf(t, auditActionAIToolCalled, "bare-1"), 1)
}

// A provider that fails in the middle of a turn does not end the
// conversation: the round is closed in the journal, the person is told
// they can go on, and the next message reaches a model conversation
// rebuilt from the journal.
func TestAIChatGoesOnAfterAProviderError(t *testing.T) {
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
	last := events[len(events)-1]
	require.Equal(t, defs.AIChatEventError, last.Type)
	require.True(t, last.Resumable)
	require.Equal(t, "the provider could not be reached"+aiContinueHint, last.Message)

	require.NotNil(t, env.api.aiSessions().get(id, "user-1"), "the session is kept")
	row := journalRow(t, env, id)
	require.Equal(t, store.AIConvInterrupted, row.State)
	require.Empty(t, row.TurnEnded)
	require.Empty(t, endedReason(t, id))
	cut := auditOf(t, auditActionAISessionInterrupted, id)
	require.Len(t, cut, 1)
	require.Equal(t, "failed", cut[0].Attributes["reason"])
	require.Equal(t, "0", cut[0].Attributes["calls_not_run"])

	code, events, msg = env.chat(t, defs.AIChatRequest{SessionID: id, Message: "and now?"})
	require.Equal(t, http.StatusOK, code, msg)
	require.Equal(t, id, events[0].SessionID)
	require.Equal(t, defs.AIChatEventDone, events[len(events)-1].Type)
	require.Equal(t, 2, p.opened(), "the model conversation is built again")
	require.Equal(t, []string{"user", "results", "continue"}, p.requests())

	h := p.last().History
	require.NoError(t, ai.CheckHistory(h))
	require.Len(t, h, 4)
	require.Equal(t, "which cameras?", afterTimeLine(t, h[0].Text))
	require.Equal(t, "Checking.", h[1].Text)
	require.Len(t, h[1].ToolCalls, 1)
	require.Equal(t, ai.RoleTool, h[2].Role)
	require.Len(t, h[2].Results, 1, "every call is paired with a result")
	require.False(t, h[2].Results[0].IsError)
	require.NotEmpty(t, h[2].Results[0].Text)
	require.Equal(t, aiInterruptedNote+"and now?", afterTimeLine(t, h[3].Text))
	// The rebuilt conversation has the same prompt, tools, model and effort.
	require.Equal(t, p.cfgs[0].System, p.last().System)
	require.Equal(t, toolNames(p.cfgs[0].Tools), toolNames(p.last().Tools))
	require.Equal(t, p.cfgs[0].Model, p.last().Model)
	require.Equal(t, p.cfgs[0].Effort, p.last().Effort)

	// The note is said once: the next message has none.
	row = journalRow(t, env, id)
	require.Equal(t, store.AIConvIdle, row.State)
	code, _, msg = env.chat(t, defs.AIChatRequest{SessionID: id, Message: "thanks"})
	require.Equal(t, http.StatusOK, code, msg)
	require.NotContains(t, p.users[len(p.users)-1], "cut off")
}

// A call the model asked for and that never started is answered "not
// run" when the turn fails before it; a stopped turn says "stopped".
func TestAIChatClosesCallsThatNeverStarted(t *testing.T) {
	env, p := newJournalEnv(t)
	ctx := context.Background()
	stop := make(chan struct{})
	slow := aiTool{
		def:  ai.ToolDef{Name: "test_wait", Description: "Waits.", Properties: map[string]any{}},
		perm: rbac.PermCameraList,
		run: func(ctx context.Context, _ *aiToolbox, _ json.RawMessage) (ai.ToolResult, map[string]string, error) {
			close(stop)
			<-ctx.Done()
			return ai.ToolResult{Text: "It waited until it was stopped.", Summary: "Waited"}, nil, nil
		},
	}
	never := aiTool{
		def:  ai.ToolDef{Name: "test_never", Description: "Is never reached.", Properties: map[string]any{}},
		perm: rbac.PermCameraList,
		run: func(context.Context, *aiToolbox, json.RawMessage) (ai.ToolResult, map[string]string, error) {
			t.Error("a call after the stop was run")
			return ai.ToolResult{}, nil, nil
		},
	}
	p.script = func(int, []ai.ToolResult) (ai.Turn, error) {
		return ai.Turn{Stop: ai.StopToolUse, ToolCalls: []ai.ToolCall{
			toolCallOf("w", "test_wait", nil), toolCallOf("n", "test_never", nil),
		}}, nil
	}
	cctx, cancel := context.WithCancel(ctx)
	go func() {
		<-stop
		cancel()
	}()
	res, err := env.api.runAITask(cctx, aiTaskSpec{
		Task: "investigation", Model: "claude-opus-5-5", Brief: "Wait.", OnBehalfOf: "auto",
		CorrelationID: "corr-stop", Tools: []aiTool{slow, never}, Keep: true, Kind: store.AIConvInvestigation, JobKey: "case-x",
	})
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, res.Resumable, "a stopped turn is not continued by itself")
	// Without a temporary failure the conversation is ended at once.
	journalGone(t, env, res.SessionID)
	cut := auditOf(t, auditActionAISessionInterrupted, res.SessionID)
	require.Len(t, cut, 1)
	require.Equal(t, "stopped", cut[0].Attributes["reason"])
	require.Equal(t, "1", cut[0].Attributes["calls_not_run"])
	// The tool that ran has its own audit entry, with its real outcome.
	called := auditOf(t, auditActionAIToolCalled, "corr-stop")
	require.Len(t, called, 1)
	require.Equal(t, "test_wait", called[0].Attributes["tool"])
	require.Empty(t, called[0].Attributes["after_restart"])
}

// Too many steps no longer ends a chat. The last round, which was
// never run, is answered with the notice, so the next message can be
// sent to a rebuilt conversation.
func TestAIChatGoesOnAfterTooManySteps(t *testing.T) {
	env, p := newJournalEnv(t)
	p.script = func(int, []ai.ToolResult) (ai.Turn, error) {
		return ai.Turn{Stop: ai.StopToolUse, ToolCalls: []ai.ToolCall{toolCallOf("x", "list_cameras", nil)}}, nil
	}
	code, events, msg := env.chat(t, defs.AIChatRequest{Message: "keep going"})
	require.Equal(t, http.StatusOK, code, msg)
	id := events[0].SessionID
	last := events[len(events)-1]
	require.Equal(t, defs.AIChatEventDone, last.Type)
	require.Equal(t, "steps", last.Ended)
	require.True(t, last.Resumable)
	require.Equal(t, aiStoppedTooManySteps+aiContinueHint, last.Message)
	require.NotNil(t, env.api.aiSessions().get(id, "user-1"))
	row := journalRow(t, env, id)
	require.Equal(t, store.AIConvIdle, row.State)
	require.Equal(t, store.AITurnSteps, row.TurnEnded)
	require.Empty(t, auditOf(t, auditActionAISessionInterrupted, id), "too many steps is not an interruption")

	p.script = func(int, []ai.ToolResult) (ai.Turn, error) {
		return ai.Turn{Text: "Here is what I have.", Stop: ai.StopEnd}, nil
	}
	code, events, msg = env.chat(t, defs.AIChatRequest{SessionID: id, Message: "so?"})
	require.Equal(t, http.StatusOK, code, msg)
	require.Equal(t, "answered", events[len(events)-1].Ended)
	require.Equal(t, 2, p.opened())
	h := p.last().History
	require.NoError(t, ai.CheckHistory(h))
	// ... the last reply, its round answered with the notice, the question.
	n := len(h)
	require.Equal(t, ai.RoleAssistant, h[n-3].Role)
	require.Len(t, h[n-3].ToolCalls, 1)
	require.Equal(t, ai.RoleTool, h[n-2].Role)
	require.Equal(t, ai.ToolLimitNotice, h[n-2].Results[0].Text)
	require.True(t, h[n-2].Results[0].IsError)
	require.Equal(t, "so?", afterTimeLine(t, h[n-1].Text), "nothing was cut off, so nothing says so")
	// Every round before it has its real result.
	for i, m := range h {
		if m.Role == ai.RoleAssistant && len(m.ToolCalls) > 0 {
			require.Equal(t, ai.RoleTool, h[i+1].Role)
			require.Len(t, h[i+1].Results, len(m.ToolCalls))
		}
	}
}

// A reply cut at the length limit keeps the conversation, and the next
// message rebuilds it. A refusal closes it for the provider and keeps
// it: the next message goes on without the earlier ones.
func TestAIChatAfterATruncatedReplyAndARefusal(t *testing.T) {
	env, p := newJournalEnv(t)
	p.script = func(int, []ai.ToolResult) (ai.Turn, error) {
		return ai.Turn{Text: "A long answer that was", Stop: ai.StopMaxTokens}, nil
	}
	code, events, msg := env.chat(t, defs.AIChatRequest{Message: "tell me everything"})
	require.Equal(t, http.StatusOK, code, msg)
	id := events[0].SessionID
	require.Equal(t, "truncated", events[len(events)-1].Ended)
	require.Equal(t, store.AITurnTruncated, journalRow(t, env, id).TurnEnded)
	require.Equal(t, store.AIConvIdle, journalRow(t, env, id).State)

	p.script = func(int, []ai.ToolResult) (ai.Turn, error) {
		return ai.Turn{Stop: ai.StopRefusal}, nil
	}
	code, events, msg = env.chat(t, defs.AIChatRequest{SessionID: id, Message: "continue"})
	require.Equal(t, http.StatusOK, code, msg)
	require.Equal(t, 2, p.opened(), "the model conversation is built again after a cut reply")
	h := p.last().History
	require.Len(t, h, 3)
	require.Equal(t, "A long answer that was", h[1].Text)
	require.Equal(t, "continue", afterTimeLine(t, h[2].Text))

	// The second turn was declined: the conversation is closed for the
	// provider and stays.
	last := events[len(events)-1]
	require.Equal(t, "refused", last.Ended)
	require.True(t, last.Resumable)
	require.Equal(t, "refused", endedReason(t, id))
	row := journalRow(t, env, id)
	require.False(t, row.Live)
	require.Equal(t, aiDeclinedBlock, row.Compacted)
	p.script = func(int, []ai.ToolResult) (ai.Turn, error) {
		return ai.Turn{Text: "Hello.", Stop: ai.StopEnd}, nil
	}
	code, events, msg = env.chat(t, defs.AIChatRequest{SessionID: id, Message: "hello?"})
	require.Equal(t, http.StatusOK, code, msg)
	require.Equal(t, id, events[0].SessionID)
	h = p.last().History
	require.Len(t, h, 1, "the earlier messages are not sent again")
	require.Contains(t, h[0].Text, aiDeclinedBlock)
	require.NotContains(t, h[0].Text, "tell me everything")
	require.True(t, journalRow(t, env, id).Live)
}

// The history a conversation is rebuilt from: the compacted block
// first, merged with a user message that follows it; pictures said to
// be gone; a reply with nothing in it given a text.
func TestAIHistoryFromTheJournal(t *testing.T) {
	env, p := newJournalEnv(t)
	ctx := context.Background()
	convs := env.api.Store.AIConversations
	sess, err := env.api.openAISession(ctx, aiSettings{Model: "claude-opus-5-5", Effort: "low"}, "user-1", rbac.RoleViewer, aiSessionSpec{
		system: aiSystemPrompt, tools: aiTools, kind: store.AIConvChat,
	})
	require.NoError(t, err)
	_, _, err = convs.AppendUser(ctx, sess.id, "[lead] ", "first", 0)
	require.NoError(t, err)
	seq1, err := convs.AppendReply(ctx, sess.id, "", `{"reasoning":"kept by the adapter"}`, []store.AIToolCall{
		{CallID: "c1", Name: "get_frames", InputJSON: `{"camera":"x"}`},
		{CallID: "c2", Name: "list_cameras"},
	}, 0, 0, "")
	require.NoError(t, err)
	require.NoError(t, convs.FinishCall(ctx, sess.id, seq1, 0, store.AICallOK, "3 frames", "Looked", 3, time.Now()))
	require.NoError(t, convs.FinishCall(ctx, sess.id, seq1, 1, store.AICallFailed, "No.", "list_cameras", 0, time.Now()))
	// A reply of only white space counts as a reply with no text.
	_, err = convs.AppendReply(ctx, sess.id, " \n", "", nil, 0, 0, store.AITurnAnswered)
	require.NoError(t, err)
	seq2, _, err := convs.AppendUser(ctx, sess.id, "[lead2] ", "second", 2)
	require.NoError(t, err)

	row := journalRow(t, env, sess.id)
	h, err := env.api.aiHistory(ctx, row, false)
	require.NoError(t, err)
	require.Len(t, h, 5)
	require.Equal(t, "[lead] first", h[0].Text)
	require.Equal(t, json.RawMessage(`{"reasoning":"kept by the adapter"}`), h[1].Replay)
	require.Equal(t, json.RawMessage(`{}`), h[1].ToolCalls[1].Input)
	require.Equal(t, "3 frames\n[3 pictures were returned and are not kept. Ask for them again if you need them.]", h[2].Results[0].Text)
	require.False(t, h[2].Results[0].IsError)
	require.True(t, h[2].Results[1].IsError)
	require.Equal(t, "(no reply)", h[3].Text)
	require.Equal(t, "[lead2] second\n[2 pictures came with this message and are not kept.]", h[4].Text)

	// A rebuild inside the turn gives the turn's own pictures back to
	// its message, which then does not say they are gone.
	jpg := []byte{0xFF, 0xD8, 0xFF, 0xE0, 1, 2, 3}
	sess.turnSeq, sess.turnImages = seq2, [][]byte{jpg, jpg}
	_, err = env.api.aiRebuild(ctx, sess, false)
	require.NoError(t, err)
	got := lastUser(t, p.last().History)
	require.Equal(t, "[lead2] second", got.Text)
	require.Len(t, got.Images, 2)
	require.Equal(t, int64(2*len(jpg)), sess.picBytes)
	require.Equal(t, "low", p.last().Effort)
	require.NotContains(t, toolNames(p.last().Tools), "search_audit", "the rebuilt conversation has the role's tools")

	// With a block, everything up to compacted_seq is replaced by it.
	// A user message that follows is merged with it.
	require.NoError(t, convs.SetCompacted(ctx, sess.id, "<earlier-work>BLOCK</earlier-work>", seq2-1, "{}"))
	h, err = env.api.aiHistory(ctx, journalRow(t, env, sess.id), false)
	require.NoError(t, err)
	require.Len(t, h, 1)
	require.True(t, strings.HasPrefix(h[0].Text, "<earlier-work>BLOCK</earlier-work>\n\n[lead2] second"))
	// A block that ends before a reply stands alone as the first message.
	require.NoError(t, convs.SetCompacted(ctx, sess.id, "BLOCK", seq1-1, "{}"))
	h, err = env.api.aiHistory(ctx, journalRow(t, env, sess.id), false)
	require.NoError(t, err)
	require.Len(t, h, 5)
	require.Equal(t, "BLOCK", h[0].Text)
	require.Equal(t, ai.RoleAssistant, h[1].Role)

	// The open round is left out for a caller that is about to send it.
	seq3, err := convs.AppendReply(ctx, sess.id, "\n\n", "", []store.AIToolCall{{CallID: "c3", Name: "list_cameras"}}, 0, 0, "")
	require.NoError(t, err)
	h, err = env.api.aiHistory(ctx, journalRow(t, env, sess.id), true)
	require.NoError(t, err)
	require.Equal(t, ai.RoleAssistant, h[len(h)-1].Role)
	require.Len(t, h[len(h)-1].ToolCalls, 1)
	require.Empty(t, h[len(h)-1].Text, "white space beside a call is not sent as text")
	// Without that, a call that has no result cannot be sent.
	_, err = env.api.aiHistory(ctx, journalRow(t, env, sess.id), false)
	require.ErrorIs(t, err, errAIBadHistory)
	require.NoError(t, convs.FinishCall(ctx, sess.id, seq3, 0, store.AICallOK, "ok", "", 0, time.Now()))
	_, err = env.api.aiHistory(ctx, journalRow(t, env, sess.id), false)
	require.NoError(t, err)
}

// journalBlockWrites makes every write to ai_tool_calls fail until the
// returned function is called: a database that cannot be written for a
// while.
func journalBlockWrites(t *testing.T, env *caseTestEnv) (unblock func()) {
	t.Helper()
	_, err := env.api.Store.DB.Exec(`
		CREATE TRIGGER test_block_calls BEFORE UPDATE ON ai_tool_calls
		BEGIN SELECT RAISE(ABORT, 'the test made this write fail'); END`)
	require.NoError(t, err)
	return func() {
		_, err := env.api.Store.DB.Exec(`DROP TRIGGER IF EXISTS test_block_calls`)
		require.NoError(t, err)
	}
}

// When the journal cannot be written the turn stops: the step that
// could not be written down is not followed by another.
func TestAIJournalWriteFailureStopsTheTurn(t *testing.T) {
	env, p := newJournalEnv(t)
	var unblock func()
	ran := 0
	first := aiTool{
		def:  ai.ToolDef{Name: "test_first", Description: "Runs, and the database fails under it.", Properties: map[string]any{}},
		perm: rbac.PermCameraList,
		run: func(context.Context, *aiToolbox, json.RawMessage) (ai.ToolResult, map[string]string, error) {
			unblock = journalBlockWrites(t, env)
			return ai.ToolResult{Text: "First ran."}, nil, nil
		},
	}
	second := aiTool{
		def:  ai.ToolDef{Name: "test_second", Description: "Must not run.", Properties: map[string]any{}},
		perm: rbac.PermCameraList,
		run: func(context.Context, *aiToolbox, json.RawMessage) (ai.ToolResult, map[string]string, error) {
			ran++
			return ai.ToolResult{Text: "Second ran."}, nil, nil
		},
	}
	p.script = func(int, []ai.ToolResult) (ai.Turn, error) {
		return ai.Turn{Stop: ai.StopToolUse, ToolCalls: []ai.ToolCall{
			toolCallOf("1", "test_first", nil), toolCallOf("2", "test_second", nil),
		}}, nil
	}
	res, err := env.api.runAITask(context.Background(), aiTaskSpec{
		Task: "investigation", Model: "claude-opus-5-5", Brief: "Go.", OnBehalfOf: "auto",
		CorrelationID: "corr-write", Tools: []aiTool{first, second},
	})
	require.NotNil(t, unblock)
	defer unblock()
	require.Error(t, err)
	require.Contains(t, err.Error(), "could not be recorded")
	require.Zero(t, ran, "a tool ran after a step could not be written down")
	require.Equal(t, []string{"user"}, p.requests(), "the model was not asked again")
	require.Equal(t, 1, res.ToolCalls)
	// The call that ran still has its audit entry.
	require.Len(t, auditOf(t, auditActionAIToolCalled, "corr-write"), 1)
	// A background turn that failed is ended.
	journalGone(t, env, res.SessionID)
	require.Equal(t, "error", endedReason(t, res.SessionID))
}

// A tool that acts ran, and its result could not be written. The
// process still knows the result, so the round is closed with it once
// the database can be written again: the tool's rule for a cut call,
// which would say "may or may not have happened", is not used.
func TestAIUnsavedResultClosesTheRound(t *testing.T) {
	env, p := newJournalEnv(t)
	ctx := context.Background()
	var unblock func()
	ruled := 0
	acting := aiTool{
		def:  ai.ToolDef{Name: "test_act", Description: "Does something once.", Properties: map[string]any{}},
		perm: rbac.PermCameraList,
		acts: true,
		run: func(context.Context, *aiToolbox, json.RawMessage) (ai.ToolResult, map[string]string, error) {
			unblock = journalBlockWrites(t, env)
			return ai.ToolResult{Text: "It was done.", Summary: "Did the thing"}, nil, nil
		},
		afterRestart: func(context.Context, *aiToolbox, *store.AIToolCall) aiSettled {
			ruled++
			return aiSettled{Text: "It may or may not have been done.", Outcome: store.AICallUnknown}
		},
	}
	p.script = func(step int, _ []ai.ToolResult) (ai.Turn, error) {
		if step == 0 {
			return ai.Turn{Stop: ai.StopToolUse, ToolCalls: []ai.ToolCall{toolCallOf("a", "test_act", nil)}}, nil
		}
		return ai.Turn{Text: "Done.", Stop: ai.StopEnd}, nil
	}
	call := &aiChatCall{userID: "user-1", role: rbac.RoleAdmin}
	sess, err := env.api.openAISession(ctx, aiSettings{Model: "claude-opus-5-5"}, "user-1", rbac.RoleAdmin, aiSessionSpec{
		sessions: env.api.aiSessions(), system: aiSystemPrompt, tools: []aiTool{acting}, kind: store.AIConvChat,
	})
	require.NoError(t, err)
	var events []defs.AIChatEvent
	collect := func(e defs.AIChatEvent) { events = append(events, e) }

	out := env.api.runAITurnCore(ctx, aiTurn{sess: sess, sessions: env.api.aiSessions(), call: call, question: "do it"}, collect)
	require.Error(t, out.err)
	require.NotNil(t, unblock)
	require.False(t, out.sessionEnded)
	require.NotNil(t, sess.unsettled, "the end of the turn waits to be written")
	require.Len(t, sess.unsettled.Unsaved, 1)
	last := events[len(events)-1]
	require.Equal(t, defs.AIChatEventError, last.Type)
	require.True(t, last.Resumable)
	// The audit entry of the call was written although its result was not.
	require.Len(t, auditOf(t, auditActionAIToolCalled, sess.id), 1)
	// On disk the call is still "started", and the row still running.
	require.Equal(t, store.AICallStarted, journalCalls(t, env, sess.id)[0].State)
	require.Equal(t, store.AIConvRunning, journalRow(t, env, sess.id).State)

	// While the database still fails, the next message does not start.
	events = nil
	out = env.api.runAITurnCore(ctx, aiTurn{sess: sess, sessions: env.api.aiSessions(), call: call, question: "and?"}, collect)
	require.Error(t, out.err)
	require.Len(t, events, 1)
	require.Equal(t, aiJournalUnwritable, events[0].Message)
	require.Equal(t, 1, journalRow(t, env, sess.id).Turn, "nothing of the turn was written")

	// The database is back: the round is closed first, with the real result.
	unblock()
	out = env.api.runAITurnCore(ctx, aiTurn{sess: sess, sessions: env.api.aiSessions(), call: call, question: "and?"}, collect)
	require.NoError(t, out.err)
	require.Nil(t, sess.unsettled)
	got := journalCalls(t, env, sess.id)[0]
	require.Equal(t, store.AICallFinished, got.State)
	require.Equal(t, store.AICallOK, got.Outcome)
	require.Equal(t, "It was done.", got.ResultText)
	require.Equal(t, "Did the thing", got.Summary)
	require.True(t, got.Acts)
	require.Zero(t, ruled, "the rule for a cut call was used although the result was known")
	h := p.last().History
	require.NoError(t, ai.CheckHistory(h))
	require.Equal(t, "It was done.", h[2].Results[0].Text)
	require.Equal(t, aiInterruptedNote+"and?", afterTimeLine(t, lastUser(t, h).Text))
	// No second entry for the call: it was audited when it ran.
	require.Len(t, auditOf(t, auditActionAIToolCalled, sess.id), 1)
}

// A background turn that ends removes its row, and a structured call
// has no journal at all. A chat is kept: sitting idle in memory does
// not end it, and replacing the connection's key closes it for the
// provider and leaves it to be continued.
func TestAISessionEndAndItsRow(t *testing.T) {
	env, p := newJournalEnv(t)
	ctx := context.Background()
	count := func() int {
		list, err := env.api.Store.AIConversations.List(ctx)
		require.NoError(t, err)
		return len(list)
	}
	open := func() string {
		t.Helper()
		code, events, msg := env.chat(t, defs.AIChatRequest{Message: "hello"})
		require.Equal(t, http.StatusOK, code, msg)
		return events[0].SessionID
	}

	// A background turn that is done.
	res, err := env.api.runAITask(ctx, aiTaskSpec{Task: "investigation", Model: "claude-opus-5-5", Brief: "Go.", OnBehalfOf: "auto"})
	require.NoError(t, err)
	require.Equal(t, store.AITurnAnswered, res.TurnEnded)
	require.Zero(t, count())
	require.Equal(t, "done", endedReason(t, res.SessionID))

	// A structured call writes no row and still works.
	p.script = func(int, []ai.ToolResult) (ai.Turn, error) {
		return ai.Turn{Text: `{"ok":true}`, Stop: ai.StopEnd}, nil
	}
	got, err := env.api.runAIStructured(ctx, aiStructuredSpec{
		Task: "triage", Model: "claude-opus-5-5", Text: "x", OnBehalfOf: "auto",
		Schema: ai.OutputSchema{Properties: map[string]any{"ok": map[string]any{"type": "boolean"}}, Required: []string{"ok"}},
	})
	require.NoError(t, err)
	require.JSONEq(t, `{"ok":true}`, string(got.JSON))
	require.Zero(t, count())

	// A chat that sat idle in memory is simply continued.
	id := open()
	require.Equal(t, 1, count())
	sess := env.api.aiSessions().get(id, "user-1")
	sess.mu.Lock()
	sess.lastUsed = time.Now().Add(-aiSessionIdle - time.Minute)
	sess.mu.Unlock()
	code, events, msg := env.chat(t, defs.AIChatRequest{SessionID: id, Message: "still there?"})
	require.Equal(t, http.StatusOK, code, msg)
	require.Equal(t, id, events[0].SessionID)
	require.Equal(t, 1, count())
	require.Empty(t, endedReason(t, id))

	// Replacing the key: one conversation in memory, one only stored.
	// Both are closed for the provider and kept.
	stored := open()
	restartRecorder(env)
	held := open()
	require.Equal(t, "restart", endedReason(t, stored))
	require.False(t, journalRow(t, env, stored).Live)
	require.Equal(t, 3, count())
	list, err := env.api.Store.AIConnections.List(ctx)
	require.NoError(t, err)
	key := "sk-test-another-key-5678"
	resp, body := env.do(t, http.MethodPatch, "/v1/ai/connections/"+list[0].ID, defs.AIConnectionUpdate{APIKey: &key})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	require.Equal(t, 3, count())
	require.Equal(t, "connection_changed", endedReason(t, held))
	require.False(t, journalRow(t, env, held).Live)
	require.Len(t, auditOf(t, auditActionAISessionEnded, stored), 1, "one that was closed already is not closed again")
	for _, conv := range []string{held, stored} {
		code, events, msg = env.chat(t, defs.AIChatRequest{SessionID: conv, Message: "hello?"})
		require.Equal(t, http.StatusOK, code, msg)
		require.Equal(t, conv, events[0].SessionID)
		require.True(t, journalRow(t, env, conv).Live)
	}
}

// A background turn can be left stored for its caller, continued after
// a temporary failure, and is never continued after a timeout or a
// stop.
func TestAITaskKeepAndResume(t *testing.T) {
	env, p := newJournalEnv(t)
	ctx := context.Background()
	oldWaits := ai.RetryWaits
	ai.RetryWaits = []time.Duration{0, 0, 0}
	t.Cleanup(func() { ai.RetryWaits = oldWaits })
	spec := func(corr string) aiTaskSpec {
		return aiTaskSpec{
			Task: "investigation", Model: "claude-opus-5-5", Effort: "high", Brief: "Look into it.", Lead: "[Lead.] ",
			OnBehalfOf: "auto", CorrelationID: corr, Kind: store.AIConvInvestigation, JobKey: "case-1", Keep: true,
			Tools: aiReadTools,
		}
	}

	// Keep leaves a finished turn stored until the caller is done.
	res, err := env.api.runAITask(ctx, spec("corr-keep"))
	require.NoError(t, err)
	require.Equal(t, store.AITurnAnswered, res.TurnEnded)
	require.False(t, res.Resumable)
	row := journalRow(t, env, res.SessionID)
	require.Equal(t, store.AIConvRunning, row.State, "the caller's own work is not done yet")
	require.Equal(t, store.AITurnAnswered, row.TurnEnded)
	require.Equal(t, store.AIConvInvestigation, row.Kind)
	require.Equal(t, "case-1", row.JobKey)
	require.Equal(t, string(aiServiceRole), row.Role)
	msgs := journalMessages(t, env, res.SessionID)
	require.True(t, strings.HasSuffix(msgs[0].Lead, ".]\n\n[Lead.] "), msgs[0].Lead)
	require.Equal(t, "Look into it.", msgs[0].Text)
	require.Empty(t, endedReason(t, res.SessionID))
	found, err := env.api.Store.AIConversations.FindByJob(ctx, store.AIConvInvestigation, "case-1")
	require.NoError(t, err)
	require.Equal(t, res.SessionID, found.ID)
	env.api.aiFinishTask(res, "done")
	journalGone(t, env, res.SessionID)
	require.Equal(t, "done", endedReason(t, res.SessionID))
	env.api.aiFinishTask(res, "done") // a second call does nothing
	require.Len(t, auditOf(t, auditActionAISessionEnded, res.SessionID), 1)

	// A temporary failure after a tool round: left stored, resumable.
	failing := true
	p.steps, p.sent = 0, nil
	p.script = func(step int, _ []ai.ToolResult) (ai.Turn, error) {
		switch {
		case step == 0:
			return ai.Turn{Text: "Looking.", Stop: ai.StopToolUse, ToolCalls: []ai.ToolCall{toolCallOf("a", "list_cameras", nil)}}, nil
		case failing:
			return ai.Turn{}, ai.Temporary(errors.New("the provider is overloaded"))
		}
		return ai.Turn{Text: "All quiet.", Stop: ai.StopEnd}, nil
	}
	res, err = env.api.runAITask(ctx, spec("corr-temp"))
	require.ErrorIs(t, err, ai.ErrTemporary)
	require.True(t, res.Resumable)
	require.Empty(t, res.TurnEnded)
	require.Equal(t, "It failed: the provider is overloaded.", res.Stopped)
	row = journalRow(t, env, res.SessionID)
	require.Equal(t, store.AIConvInterrupted, row.State)
	require.Empty(t, endedReason(t, res.SessionID))
	// 1 reply, then the request that failed and its three retries.
	require.Equal(t, []string{"user", "results", "continue", "continue", "continue"}, p.requests())

	// Without Keep the same failure ends the conversation.
	p.steps, p.sent = 0, nil
	noKeep := spec("corr-temp-nokeep")
	noKeep.Keep = false
	gone, err := env.api.runAITask(ctx, noKeep)
	require.ErrorIs(t, err, ai.ErrTemporary)
	require.False(t, gone.Resumable)
	journalGone(t, env, gone.SessionID)
	require.Equal(t, "error", endedReason(t, gone.SessionID))

	// It is continued from the journal: no message is sent, the model
	// conversation is rebuilt with the round that was done.
	failing = false
	opened := p.opened()
	p.sent = nil
	again := spec("corr-temp")
	again.ResumeID = res.SessionID
	again.ExtraAudit = map[string]string{"reason": "retry"}
	var events []defs.AIChatEvent
	again.OnEvent = func(e defs.AIChatEvent) { events = append(events, e) }
	res2, err := env.api.runAITask(ctx, again)
	require.NoError(t, err)
	require.Equal(t, res.SessionID, res2.SessionID)
	require.Equal(t, "All quiet.", res2.Text)
	require.Equal(t, store.AITurnAnswered, res2.TurnEnded)
	require.Equal(t, opened+1, p.opened())
	require.Equal(t, []string{"continue"}, p.requests())
	h := p.last().History
	require.NoError(t, ai.CheckHistory(h))
	require.Len(t, h, 3)
	require.Equal(t, "[Lead.] Look into it.", afterTimeLine(t, h[0].Text))
	require.Len(t, h[2].Results, 1)
	require.Equal(t, 1, journalRow(t, env, res.SessionID).Turn, "no second message was stored")
	started := auditOf(t, auditActionAISessionStarted, res.SessionID)
	require.Len(t, started, 1)
	resumed := auditOf(t, auditActionAISessionResumed, res.SessionID)
	require.Len(t, resumed, 1)
	require.Equal(t, "retry", resumed[0].Attributes["reason"])
	require.Equal(t, "corr-temp", resumed[0].CorrelationID)
	// The answer of the whole turn can be read from the journal: the
	// part before the failure and the part after it.
	parts, err := env.api.aiTranscriptOfTurn(ctx, res.SessionID, 1)
	require.NoError(t, err)
	require.Len(t, parts, 3)
	require.Equal(t, "Looking.", parts[0].Text)
	require.Equal(t, "list_cameras", parts[1].Tool.Name)
	require.Equal(t, "finished", parts[1].Tool.State)
	require.False(t, parts[1].Tool.Failed)
	require.Equal(t, "All quiet.", parts[2].Text)
	// A recorder with no session of its own takes the turn's id from
	// the session event.
	rec := &caseTurnRecorder{}
	for _, e := range events {
		rec.onEvent(e)
	}
	require.Equal(t, aiTurnMessageID(res.SessionID, 1), rec.message("case-1", "x").ID)
	env.api.aiFinishTask(res2, "done")
	journalGone(t, env, res.SessionID)

	// What cannot be continued is refused before anything runs.
	requests := len(p.requests())
	resume := func(id string, change func(*aiTaskSpec)) error {
		s := spec("corr-gone")
		s.ResumeID = id
		if change != nil {
			change(&s)
		}
		res, err := env.api.runAITask(ctx, s)
		require.Nil(t, res)
		return err
	}
	require.ErrorIs(t, resume("no-such-conversation", nil), errAIResumeGone)
	insert := func(id, state, turnEnded string) {
		t.Helper()
		conn, err := env.api.aiConnectionFor(ctx, "")
		require.NoError(t, err)
		require.NoError(t, env.api.Store.AIConversations.Insert(ctx, &store.AIConversation{
			ID: id, Kind: store.AIConvInvestigation, State: store.AIConvIdle, Task: "investigation", UserID: "auto",
			Role: string(aiServiceRole), ConnectionID: conn.ID, Model: "claude-opus-5-5", Effort: "high", JobKey: "case-1",
		}))
		_, _, err = env.api.Store.AIConversations.AppendUser(ctx, id, "", "Look.", 0)
		require.NoError(t, err)
		if turnEnded != "" {
			_, err = env.api.Store.AIConversations.AppendReply(ctx, id, "Done.", "", nil, 0, 0, turnEnded)
			require.NoError(t, err)
		}
		require.NoError(t, env.api.Store.AIConversations.SetState(ctx, id, state))
	}
	insert("conv-idle", store.AIConvIdle, "")
	require.ErrorIs(t, resume("conv-idle", nil), errAIResumeGone)
	insert("conv-finished", store.AIConvInterrupted, store.AITurnAnswered)
	require.ErrorIs(t, resume("conv-finished", nil), errAIResumeGone)
	insert("conv-ok", store.AIConvInterrupted, "")
	require.ErrorIs(t, resume("conv-ok", func(s *aiTaskSpec) { s.Model = "another-model" }), errAIResumeGone)
	require.ErrorIs(t, resume("conv-ok", func(s *aiTaskSpec) { s.Effort = "low" }), errAIResumeGone)
	require.ErrorIs(t, resume("conv-ok", func(s *aiTaskSpec) { s.Kind = store.AIConvGuard }), errAIResumeGone)
	require.Equal(t, requests, len(p.requests()), "nothing ran for a conversation that cannot be continued")
	require.Empty(t, auditOf(t, auditActionAISessionResumed, "conv-ok"))
	// The same row is continued when the task matches it.
	require.NoError(t, resume2(t, env, spec("corr-ok"), "conv-ok"))
	journalGone(t, env, "conv-ok")
}

// resume2 continues a stored conversation and ends it.
func resume2(t *testing.T, env *caseTestEnv, spec aiTaskSpec, id string) error {
	t.Helper()
	spec.ResumeID, spec.Keep = id, false
	res, err := env.api.runAITask(context.Background(), spec)
	if err == nil {
		require.Equal(t, id, res.SessionID)
	}
	return err
}

// tempStuckProvider fails with an error marked temporary, but only
// after the turn's own time is over or its caller has stopped it.
type tempStuckProvider struct {
	*journalProvider
	before func()
}

func (p tempStuckProvider) NewConversation(cfg ai.ConversationConfig) ai.Conversation {
	p.journalProvider.NewConversation(cfg)
	return tempStuckConv(p)
}

type tempStuckConv tempStuckProvider

func (c tempStuckConv) fail(ctx context.Context) (*ai.Turn, error) {
	if c.before != nil {
		c.before()
	}
	<-ctx.Done()
	return nil, ai.Temporary(ctx.Err())
}

func (c tempStuckConv) SendUser(ctx context.Context, _ string, _ func(string)) (*ai.Turn, error) {
	return c.fail(ctx)
}

func (c tempStuckConv) SendUserImages(ctx context.Context, _ string, _ [][]byte, _ func(string)) (*ai.Turn, error) {
	return c.fail(ctx)
}

func (c tempStuckConv) SendToolResults(ctx context.Context, _ []ai.ToolCall, _ []ai.ToolResult, _ func(string)) (*ai.Turn, error) {
	return c.fail(ctx)
}

func (c tempStuckConv) Continue(ctx context.Context, _ func(string)) (*ai.Turn, error) {
	return c.fail(ctx)
}

// A turn that ran out of time, or whose caller stopped it, is never
// resumable, even when the provider's error looks temporary.
func TestAITaskIsNotResumableAfterATimeoutOrAStop(t *testing.T) {
	env, p := newJournalEnv(t)
	oldWaits := ai.RetryWaits
	ai.RetryWaits = []time.Duration{0, 0, 0}
	t.Cleanup(func() { ai.RetryWaits = oldWaits })
	spec := aiTaskSpec{
		Task: "investigation", Model: "claude-opus-5-5", Brief: "Look.", OnBehalfOf: "auto",
		Kind: store.AIConvInvestigation, JobKey: "case-2", Keep: true, Timeout: 40 * time.Millisecond,
	}

	t.Run("timeout", func(t *testing.T) {
		useProvider(t, tempStuckProvider{journalProvider: p})
		res, err := env.api.runAITask(context.Background(), spec)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.False(t, res.Resumable)
		require.Equal(t, aiStoppedTooLong, res.Stopped)
		journalGone(t, env, res.SessionID)
		require.Equal(t, "error", endedReason(t, res.SessionID))
	})

	t.Run("stopped", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		useProvider(t, tempStuckProvider{journalProvider: p, before: cancel})
		spec.Timeout = time.Minute
		res, err := env.api.runAITask(ctx, spec)
		require.ErrorIs(t, err, context.Canceled)
		require.False(t, res.Resumable)
		journalGone(t, env, res.SessionID)
	})
}

// The harness state of one API: which conversations a turn is running,
// and the limit a model taught by refusing a conversation.
func TestAIHarnessState(t *testing.T) {
	env, _ := newJournalEnv(t)
	h := env.api.aiHarness()
	require.Same(t, h, env.api.aiHarness())
	require.False(t, h.isLive("a"))
	h.setLive("a", true)
	require.True(t, h.isLive("a"))
	h.setLive("a", false)
	require.False(t, h.isLive("a"))

	require.Zero(t, h.learnedLimit("conn", "model"))
	h.learn("conn", "model", 100_000)
	require.Equal(t, int64(80_000), h.learnedLimit("conn", "model"))
	h.learn("conn", "model", 200_000)
	require.Equal(t, int64(80_000), h.learnedLimit("conn", "model"), "the smaller limit is kept")
	h.learn("conn", "model", 1000)
	require.Equal(t, int64(ai.LearnedFloor), h.learnedLimit("conn", "model"))
	require.Zero(t, h.learnedLimit("conn", "other"))
	require.Equal(t, aiHelpersAtOnce, cap(h.helpers))

	// The id of what a call may create is fixed by the call.
	ref := aiCallRef{ConvID: "c", Seq: 3, Position: 1}
	require.Equal(t, aiCallUUID(ref), aiCallUUID(ref))
	require.NotEqual(t, aiCallUUID(ref), aiCallUUID(aiCallRef{ConvID: "c", Seq: 3, Position: 2}))
	require.Equal(t, "conv:4", aiTurnMessageID("conv", 4))
}
