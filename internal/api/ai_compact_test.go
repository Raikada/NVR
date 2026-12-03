// Tests of shortening a long conversation: when it happens, what is
// kept word for word, what the block holds, and what is done when the
// provider refuses again. No real provider is called: a scripted one is
// put in through the newAIProvider seam. It tells the conversations
// apart by their fixed prompt, so the call that writes the notes and a
// helper have scripts of their own.
package api //nolint:revive

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/ai"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/rbac"
	"github.com/bluenviron/mediamtx/internal/store"
)

// ctxRequest is one request a scripted conversation was asked to make.
type ctxRequest struct {
	Ctx    context.Context
	System string
	// Conv numbers the conversations with this system prompt, in the
	// order they were opened, from 0.
	Conv int
	// Kind is user, images, results or continue.
	Kind    string
	User    string
	Images  [][]byte
	Calls   []ai.ToolCall
	Results []ai.ToolResult
	// Step counts the requests made so far by conversations with this
	// system prompt.
	Step int
}

// ctxProvider replies from a script and records every conversation it
// opens and every request made.
type ctxProvider struct {
	mu     sync.Mutex
	cfgs   []ai.ConversationConfig
	reqs   []ctxRequest
	steps  map[string]int
	script func(r ctxRequest) (ai.Turn, error)
}

func (p *ctxProvider) ListModels(context.Context) ([]ai.ModelInfo, error) {
	return []ai.ModelInfo{{ID: "claude-opus-5-5"}}, nil
}

func (p *ctxProvider) NewConversation(cfg ai.ConversationConfig) ai.Conversation {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, old := range p.cfgs {
		if old.System == cfg.System {
			n++
		}
	}
	p.cfgs = append(p.cfgs, cfg)
	return &ctxConv{p: p, cfg: cfg, n: n}
}

// convs are the conversations opened with a system prompt, oldest first.
func (p *ctxProvider) convs(system string) []ai.ConversationConfig {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []ai.ConversationConfig
	for _, cfg := range p.cfgs {
		if cfg.System == system {
			out = append(out, cfg)
		}
	}
	return out
}

// requests are the requests made by conversations with a system prompt.
func (p *ctxProvider) requests(system string) []ctxRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []ctxRequest
	for _, r := range p.reqs {
		if r.System == system {
			out = append(out, r)
		}
	}
	return out
}

type ctxConv struct {
	p   *ctxProvider
	cfg ai.ConversationConfig
	n   int
}

func (c *ctxConv) do(r ctxRequest, onText func(string)) (*ai.Turn, error) {
	r.System, r.Conv = c.cfg.System, c.n
	c.p.mu.Lock()
	if c.p.steps == nil {
		c.p.steps = map[string]int{}
	}
	r.Step = c.p.steps[r.System]
	c.p.steps[r.System]++
	c.p.reqs = append(c.p.reqs, r)
	script := c.p.script
	c.p.mu.Unlock()
	// The script runs outside the lock: it may wait for another request.
	t, err := script(r)
	if err != nil {
		return nil, err
	}
	if t.Text != "" && onText != nil {
		onText(t.Text)
	}
	if t.Model == "" {
		t.Model = c.cfg.Model
	}
	return &t, nil
}

func (c *ctxConv) SendUser(ctx context.Context, text string, onText func(string)) (*ai.Turn, error) {
	return c.do(ctxRequest{Ctx: ctx, Kind: "user", User: text}, onText)
}

func (c *ctxConv) SendUserImages(ctx context.Context, text string, images [][]byte, onText func(string)) (*ai.Turn, error) {
	return c.do(ctxRequest{Ctx: ctx, Kind: "images", User: text, Images: images}, onText)
}

func (c *ctxConv) SendToolResults(ctx context.Context, calls []ai.ToolCall, results []ai.ToolResult, onText func(string)) (*ai.Turn, error) {
	// The results are copied: the run may change its own afterwards.
	return c.do(ctxRequest{Ctx: ctx, Kind: "results", Calls: calls, Results: append([]ai.ToolResult{}, results...)}, onText)
}

func (c *ctxConv) Continue(ctx context.Context, onText func(string)) (*ai.Turn, error) {
	return c.do(ctxRequest{Ctx: ctx, Kind: "continue"}, onText)
}

// testNotes is a summary the recorder accepts, with a word to find it by.
func testNotes(mark string) string {
	return "1. What was asked\nThe person asked about the gate. " + mark + "\n" +
		"2. What was found\nNothing beyond what the record lists.\n" +
		"3. Where nothing was found\nnot stated\n" +
		"4. What was done\nnot stated\n" +
		"5. Names and ids\nnot stated\n" +
		"6. What is not known\nnot stated\n" +
		"7. Where the work stands\nThe work goes on with the next message of the person."
}

// ctxLong is a reply too long to be kept word for word in a tail.
var ctxLong = strings.Repeat("The gate stayed shut. ", 3000)

// newCtxEnv is the case chat environment with a ctxProvider whose
// notes are good until a test says otherwise. parent answers every
// request that is not for notes.
func newCtxEnv(t *testing.T, parent func(r ctxRequest) (ai.Turn, error)) (*caseTestEnv, *ctxProvider) {
	t.Helper()
	env := newCaseChatEnv(t)
	a := env.api
	t.Cleanup(func() {
		aiHarnessesMu.Lock()
		delete(aiHarnesses, a)
		aiHarnessesMu.Unlock()
	})
	p := &ctxProvider{}
	p.script = func(r ctxRequest) (ai.Turn, error) {
		if r.System == ai.SummarySystemPrompt {
			return ai.Turn{Text: testNotes(fmt.Sprintf("NOTES-%d", r.Step)), Stop: ai.StopEnd, Usage: ai.Usage{InputTokens: 500, OutputTokens: 50}}, nil
		}
		return parent(r)
	}
	useProvider(t, p)
	return env, p
}

// ctxOpen opens a plain chat conversation with the given tools.
func ctxOpen(t *testing.T, env *caseTestEnv, tools []aiTool, effort string) *aiSession {
	t.Helper()
	sess, err := env.api.openAISession(context.Background(), aiSettings{Model: "claude-opus-5-5", Effort: effort},
		"user-1", rbac.RoleAdmin, aiSessionSpec{system: aiSystemPrompt, tools: tools, kind: store.AIConvChat})
	require.NoError(t, err)
	return sess
}

// ctxTurn puts one question to a conversation, as the chat does.
func ctxTurn(env *caseTestEnv, sess *aiSession, question string, images [][]byte) ([]defs.AIChatEvent, *aiTurnOutcome) {
	var events []defs.AIChatEvent
	out := env.api.runAITurnCore(context.Background(), aiTurn{sess: sess, question: question, images: images},
		func(e defs.AIChatEvent) { events = append(events, e) })
	return events, out
}

// ctxTool is a tool made for a test: it returns a text and pictures.
func ctxTool(name, summary string, acts bool, images [][]byte) aiTool {
	return aiTool{
		def:  ai.ToolDef{Name: name, Description: "A tool of the test.", Properties: map[string]any{}},
		perm: rbac.PermCameraList,
		acts: acts,
		run: func(context.Context, *aiToolbox, json.RawMessage) (ai.ToolResult, map[string]string, error) {
			return ai.ToolResult{Text: `{"seen":"a closed gate"}`, Images: images, Summary: summary, Frames: len(images)}, nil, nil
		},
	}
}

func eventsOf(events []defs.AIChatEvent, typ defs.AIChatEventType) []defs.AIChatEvent {
	var out []defs.AIChatEvent
	for _, e := range events {
		if e.Type == typ {
			out = append(out, e)
		}
	}
	return out
}

func historyImages(h []ai.Message) int {
	n := 0
	for _, m := range h {
		n += len(m.Images)
		for _, r := range m.Results {
			n += len(r.Images)
		}
	}
	return n
}

// How full the context is, and from where it is shortened.
func TestAIContextSizeAndLimit(t *testing.T) {
	env, _ := newCtxEnv(t, func(ctxRequest) (ai.Turn, error) {
		return ai.Turn{Text: strings.Repeat("word ", 400), Stop: ai.StopEnd}, nil
	})
	a := env.api
	sess := ctxOpen(t, env, aiReadTools, "high")
	pending := []ai.ToolResult{{Text: strings.Repeat("x", 400), Images: [][]byte{{1}, {2}}}}

	// What the provider reported, plus what is about to be sent.
	last := ai.Usage{InputTokens: 1000, CacheReadTokens: 200, CacheWriteTokens: 30, OutputTokens: 4}
	require.Equal(t, int64(1234), a.aiContextSize(sess, last, nil))
	require.Equal(t, int64(1234+100+2*ai.PictureTokens), a.aiContextSize(sess, last, pending))

	// A provider that reports nothing: an estimate of what is stored.
	_, out := ctxTurn(env, sess, "what happened at the gate?", nil)
	require.NoError(t, out.err)
	require.Zero(t, sess.lastUsage)
	got := a.aiContextSize(sess, ai.Usage{}, nil)
	require.Greater(t, got, int64(500), "the stored reply alone is 500 tokens")
	require.Less(t, got, int64(700))

	require.Equal(t, int64(ai.CompactAtTokens), a.aiContextLimit(sess))
	a.aiHarness().learn(sess.connectionID, sess.model, 50_000)
	require.Equal(t, int64(40_000), a.aiContextLimit(sess))
	// A limit learned above the usual one changes nothing.
	other := ctxOpen(t, env, aiReadTools, "high")
	other.model = "another-model"
	a.aiHarness().learn(other.connectionID, other.model, 1_000_000)
	require.Equal(t, int64(ai.CompactAtTokens), a.aiContextLimit(other))
}

// A conversation past ai.CompactAtTokens is shortened at the start of
// its next turn, and only there: the same size in the middle of a turn
// changes nothing. The newest exchanges stay word for word, the notes
// are written by the same model at the same effort with no tools, and
// after a restart the conversation is rebuilt from the block.
func TestAICompactsAtTheStartOfATurn(t *testing.T) {
	env, p := newCtxEnv(t, func(r ctxRequest) (ai.Turn, error) {
		switch r.Step {
		case 0:
			return ai.Turn{
				Text: "Looking.", Stop: ai.StopToolUse, Usage: ai.Usage{InputTokens: 100, OutputTokens: 10},
				ToolCalls: []ai.ToolCall{toolCallOf("t1", "list_cameras", nil)},
			}, nil
		case 1:
			return ai.Turn{Text: ctxLong, Stop: ai.StopEnd, Usage: ai.Usage{InputTokens: 200, OutputTokens: 20}}, nil
		case 2:
			return ai.Turn{Text: "Short answer two.", Stop: ai.StopEnd, Usage: ai.Usage{InputTokens: 160_000, OutputTokens: 100}}, nil
		case 3:
			// Far past the size in the middle of a turn, with no refusal.
			return ai.Turn{
				Stop: ai.StopToolUse, Usage: ai.Usage{InputTokens: 400_000},
				ToolCalls: []ai.ToolCall{toolCallOf("t2", "list_cameras", nil)},
			}, nil
		case 4:
			return ai.Turn{Text: "Nothing at the back door.", Stop: ai.StopEnd, Usage: ai.Usage{InputTokens: 300, OutputTokens: 5}}, nil
		}
		return ai.Turn{Text: "Still nothing.", Stop: ai.StopEnd}, nil
	})
	insertCameras(t, env)

	code, events, msg := env.chat(t, defs.AIChatRequest{Message: "what happened at the gate?"})
	require.Equal(t, http.StatusOK, code, msg)
	id := events[0].SessionID
	code, events, msg = env.chat(t, defs.AIChatRequest{SessionID: id, Message: "and yesterday?"})
	require.Equal(t, http.StatusOK, code, msg)
	require.Empty(t, eventsOf(events, defs.AIChatEventCompacted))
	require.Len(t, p.convs(aiSystemPrompt), 1)
	require.Empty(t, p.convs(ai.SummarySystemPrompt))

	// The third message finds the conversation too long.
	code, events, msg = env.chat(t, defs.AIChatRequest{SessionID: id, Message: "and the back door?"})
	require.Equal(t, http.StatusOK, code, msg)
	require.Equal(t, defs.AIChatEventSession, events[0].Type)
	compacted := eventsOf(events, defs.AIChatEventCompacted)
	require.Len(t, compacted, 1)
	require.Equal(t, aiCompactedMessage, compacted[0].Message)
	require.Equal(t, defs.AIChatEventCompacted, events[1].Type, "it is said before the answer")
	require.Empty(t, eventsOf(events, defs.AIChatEventError))

	// The notes: one call, the conversation's own model and effort, no
	// tools, no pictures, and only the part that is replaced.
	row := journalRow(t, env, id)
	notes := p.convs(ai.SummarySystemPrompt)
	require.Len(t, notes, 1)
	require.Equal(t, row.Model, notes[0].Model)
	require.NotEmpty(t, row.Effort)
	require.Equal(t, row.Effort, notes[0].Effort)
	require.Empty(t, notes[0].Tools)
	require.Nil(t, notes[0].Output)
	require.Empty(t, notes[0].History)
	asked := p.requests(ai.SummarySystemPrompt)
	require.Len(t, asked, 1)
	require.Equal(t, "user", asked[0].Kind)
	require.Contains(t, asked[0].User, "[person] [Current time: ")
	require.Contains(t, asked[0].User, "what happened at the gate?")
	require.Contains(t, asked[0].User, "[assistant -> list_cameras] ")
	require.True(t, strings.HasSuffix(asked[0].User, ai.SummaryTail))
	require.NotContains(t, asked[0].User, "Short answer two.", "the tail is not summarised")
	require.NotContains(t, asked[0].User, "and the back door?")

	// The model conversation was built again: the block with, after it,
	// the tail word for word, and the question last.
	convs := p.convs(aiSystemPrompt)
	require.Len(t, convs, 2, "one rebuild, and none in the middle of the turn")
	require.Equal(t, convs[0].Tools, convs[1].Tools)
	h := convs[1].History
	require.NoError(t, ai.CheckHistory(h))
	require.Len(t, h, 3)
	require.Equal(t, ai.RoleUser, h[0].Role)
	require.True(t, strings.HasPrefix(h[0].Text, "<earlier-work>\n"), h[0].Text[:80])
	require.Contains(t, h[0].Text, "<first-message>")
	require.Contains(t, h[0].Text, "what happened at the gate?")
	require.Contains(t, h[0].Text, "NOTES-0")
	require.NotContains(t, h[0].Text, "It is also the message you are answering now.")
	require.Contains(t, h[0].Text, "</earlier-work>\n\n[Current time: ")
	require.True(t, strings.HasSuffix(h[0].Text, "and yesterday?"), "the tail starts with the second question, word for word")
	require.Equal(t, ai.RoleAssistant, h[1].Role)
	require.Equal(t, "Short answer two.", h[1].Text)
	require.Equal(t, "and the back door?", afterTimeLine(t, h[2].Text))
	require.Zero(t, historyImages(h))
	reqs := p.requests(aiSystemPrompt)
	require.Equal(t, "continue", reqs[3].Kind, "the journal already holds the question")
	require.Equal(t, 1, reqs[3].Conv)
	require.Equal(t, "results", reqs[4].Kind)
	require.Equal(t, 1, reqs[4].Conv, "400,000 tokens in the middle of a turn compact nothing")

	// What is stored, and what is audited.
	require.Equal(t, 3, row.CompactedSeq)
	require.True(t, strings.HasPrefix(h[0].Text, row.Compacted))
	var kept ai.Kept
	require.NoError(t, json.Unmarshal([]byte(row.KeptJSON), &kept))
	require.Contains(t, kept.Notes, "NOTES-0")
	require.False(t, kept.Trimmed)
	require.Contains(t, kept.First, "what happened at the gate?")
	audit := auditOf(t, auditActionAISessionCompacted, id)
	require.Len(t, audit, 1)
	require.Equal(t, "size", audit[0].Attributes["reason"])
	require.Equal(t, "3", audit[0].Attributes["messages"])
	require.Equal(t, "3", audit[0].Attributes["kept_messages"])
	require.Equal(t, "false", audit[0].Attributes["trimmed"])
	// The tokens of the notes are part of the conversation's total.
	require.Equal(t, int64(100+200+160_000+400_000+300+500), row.InputTokens)
	require.Equal(t, int64(10+20+100+5+50), row.OutputTokens)
	sess := env.api.aiSessions().byID(id)
	require.NotNil(t, sess)
	require.Equal(t, int64(100+200+160_000+400_000+300+500), sess.usage.InputTokens)

	// After a restart the conversation is rebuilt from the block.
	restartRecorder(env)
	code, events, msg = env.chat(t, defs.AIChatRequest{SessionID: id, Message: "anything else?"})
	require.Equal(t, http.StatusOK, code, msg)
	require.Empty(t, eventsOf(events, defs.AIChatEventCompacted))
	convs = p.convs(aiSystemPrompt)
	require.Len(t, convs, 3)
	h = convs[2].History
	require.NoError(t, ai.CheckHistory(h))
	require.True(t, strings.HasPrefix(h[0].Text, row.Compacted))
	require.Equal(t, "anything else?", afterTimeLine(t, lastUser(t, h).Text))
	require.Len(t, p.convs(ai.SummarySystemPrompt), 1)
}

// A request refused in the middle of a turn: the conversation is
// shortened and the request is made again with the calls that were
// open and their fresh results, pictures included. A refusal for
// length teaches the model's limit, and a later round compacts before
// it is refused. A refusal for the size of the request teaches nothing.
func TestAICompactsWhenARequestIsRefused(t *testing.T) {
	picture := []byte("\xff\xd8\xff a picture")
	for _, c := range []struct {
		name    string
		refusal error
		reason  string
		learns  bool
	}{
		{"too long", fmt.Errorf("the model said no: %w", ai.ErrContextTooLong), "too_long", true},
		{"too large", fmt.Errorf("413: %w", ai.ErrRequestTooLarge), "pictures", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			look := toolCallOf("l1", "test_look", nil)
			env, p := newCtxEnv(t, func(r ctxRequest) (ai.Turn, error) {
				switch r.Step {
				case 0:
					return ai.Turn{Text: ctxLong, Stop: ai.StopEnd, Usage: ai.Usage{InputTokens: 30_000}}, nil
				case 1:
					return ai.Turn{Stop: ai.StopToolUse, Usage: ai.Usage{InputTokens: 50_000}, ToolCalls: []ai.ToolCall{look}}, nil
				case 2:
					return ai.Turn{}, c.refusal
				case 3:
					return ai.Turn{Text: ctxLong, Stop: ai.StopEnd, Usage: ai.Usage{InputTokens: 1000}}, nil
				case 4:
					return ai.Turn{Stop: ai.StopToolUse, Usage: ai.Usage{InputTokens: 60_000}, ToolCalls: []ai.ToolCall{toolCallOf("l2", "test_look", nil)}}, nil
				}
				return ai.Turn{Text: "Done.", Stop: ai.StopEnd, Usage: ai.Usage{InputTokens: 500}}, nil
			})
			sess := ctxOpen(t, env, []aiTool{ctxTool("test_look", "Looked at the gate", false, [][]byte{picture, picture})}, "high")
			_, out := ctxTurn(env, sess, "first question", nil)
			require.NoError(t, out.err)

			events, out := ctxTurn(env, sess, "second question", nil)
			require.NoError(t, out.err)
			require.Len(t, eventsOf(events, defs.AIChatEventCompacted), 1)
			require.Equal(t, ai.EndedAnswered, out.ended)
			reqs := p.requests(aiSystemPrompt)
			require.Equal(t, "results", reqs[2].Kind)
			require.Equal(t, 0, reqs[2].Conv)
			// The same round again, on the shorter conversation.
			require.Equal(t, "results", reqs[3].Kind)
			require.Equal(t, 1, reqs[3].Conv)
			require.Len(t, reqs[3].Calls, 1)
			require.Equal(t, "l1", reqs[3].Calls[0].ID)
			require.Len(t, reqs[3].Results, 1)
			require.Len(t, reqs[3].Results[0].Images, 2, "the fresh results keep their pictures")
			h := p.convs(aiSystemPrompt)[1].History
			require.NoError(t, ai.CheckHistory(h))
			require.Len(t, h, 2)
			require.True(t, strings.HasPrefix(h[0].Text, "<earlier-work>\n"))
			require.True(t, strings.HasSuffix(h[0].Text, "second question"))
			require.Equal(t, ai.RoleAssistant, h[1].Role)
			require.Len(t, h[1].ToolCalls, 1, "the round that was open is still open")
			require.Zero(t, historyImages(h))
			audit := auditOf(t, auditActionAISessionCompacted, sess.id)
			require.Len(t, audit, 1)
			require.Equal(t, c.reason, audit[0].Attributes["reason"])
			require.Equal(t, "2", audit[0].Attributes["messages"])
			require.Len(t, p.convs(ai.SummarySystemPrompt), 1)

			learned := env.api.aiHarness().learnedLimit(sess.connectionID, sess.model)
			if !c.learns {
				require.Zero(t, learned, "a request too large in bytes says nothing about tokens")
				return
			}
			refusedAt := 50_000 + ai.EstimateResults(reqs[2].Results)
			require.Equal(t, int64(float64(refusedAt)*ai.LearnedShare), learned)

			// The next round that reaches the learned size is shortened
			// before the provider sees it.
			events, out = ctxTurn(env, sess, "third question", nil)
			require.NoError(t, out.err)
			require.Len(t, eventsOf(events, defs.AIChatEventCompacted), 1)
			reqs = p.requests(aiSystemPrompt)
			require.Len(t, reqs, 6)
			require.Equal(t, "user", reqs[4].Kind)
			require.Equal(t, 1, reqs[4].Conv)
			require.Equal(t, "results", reqs[5].Kind)
			require.Equal(t, 2, reqs[5].Conv, "the round went to a conversation built for it")
			require.Len(t, reqs[5].Results[0].Images, 2)
			audit = auditOf(t, auditActionAISessionCompacted, sess.id)
			require.Len(t, audit, 2)
			require.Equal(t, "size", audit[1].Attributes["reason"])
			require.Equal(t, learned, env.api.aiHarness().learnedLimit(sess.connectionID, sess.model))
		})
	}
}

// The first request of a turn is refused, and the turn came with a
// picture: the conversation built again still has it on its last
// message.
func TestAIRefusedFirstRequestKeepsTheTurnsPictures(t *testing.T) {
	picture := []byte("\xff\xd8\xff the picture of the turn")
	env, p := newCtxEnv(t, func(r ctxRequest) (ai.Turn, error) {
		switch r.Step {
		case 0:
			return ai.Turn{Text: ctxLong, Stop: ai.StopEnd, Usage: ai.Usage{InputTokens: 30_000}}, nil
		case 1:
			return ai.Turn{}, ai.ErrContextTooLong
		}
		return ai.Turn{Text: "I see it.", Stop: ai.StopEnd}, nil
	})
	sess := ctxOpen(t, env, aiReadTools, "high")
	_, out := ctxTurn(env, sess, "first question", nil)
	require.NoError(t, out.err)

	events, out := ctxTurn(env, sess, "what is in this picture?", [][]byte{picture})
	require.NoError(t, out.err)
	require.Equal(t, "I see it.", out.text)
	require.Len(t, eventsOf(events, defs.AIChatEventCompacted), 1)
	reqs := p.requests(aiSystemPrompt)
	require.Len(t, reqs, 3)
	require.Equal(t, "images", reqs[1].Kind)
	require.Equal(t, "continue", reqs[2].Kind)
	require.Equal(t, 1, reqs[2].Conv)
	h := p.convs(aiSystemPrompt)[1].History
	require.NoError(t, ai.CheckHistory(h))
	last := lastUser(t, h)
	require.Equal(t, [][]byte{picture}, last.Images)
	require.True(t, strings.HasSuffix(last.Text, "what is in this picture?"))
	require.NotContains(t, last.Text, "are not kept")
	// The size that was refused is what the last turn had reported.
	require.Equal(t, int64(24_000), env.api.aiHarness().learnedLimit(sess.connectionID, sess.model))
	require.Equal(t, int64(len(picture)), sess.picBytes)
}

// Pictures held by the model's own memory are counted. At 16 MiB the
// conversation is shortened although it holds few tokens; when nothing
// is old enough to be replaced by notes it is only built again, which
// drops the pictures of earlier rounds.
func TestAISixteenMiBOfPicturesCompacts(t *testing.T) {
	big := make([]byte, 9<<20)
	copy(big, "\xff\xd8\xff")
	call := func(id string) ai.Turn {
		return ai.Turn{Stop: ai.StopToolUse, Usage: ai.Usage{InputTokens: 100}, ToolCalls: []ai.ToolCall{toolCallOf(id, "test_look", nil)}}
	}
	env, p := newCtxEnv(t, func(r ctxRequest) (ai.Turn, error) {
		switch r.Step {
		case 0:
			return ai.Turn{Text: ctxLong, Stop: ai.StopEnd, Usage: ai.Usage{InputTokens: 100}}, nil
		case 1:
			return call("a"), nil
		case 2:
			return call("b"), nil
		case 3:
			return call("c"), nil
		}
		return ai.Turn{Text: "Done.", Stop: ai.StopEnd, Usage: ai.Usage{InputTokens: 100}}, nil
	})
	sess := ctxOpen(t, env, []aiTool{ctxTool("test_look", "Looked at the gate", false, [][]byte{big})}, "high")
	_, out := ctxTurn(env, sess, "first question", nil)
	require.NoError(t, out.err)

	events, out := ctxTurn(env, sess, "look three times", nil)
	require.NoError(t, out.err)
	require.Equal(t, "Done.", out.text)
	reqs := p.requests(aiSystemPrompt)
	require.Len(t, reqs, 5)
	// One picture is under the limit; with the second it is reached.
	require.Equal(t, 0, reqs[2].Conv)
	require.Equal(t, 1, reqs[3].Conv, "shortened before the second round was answered")
	require.Len(t, reqs[3].Results[0].Images, 1)
	// The third round: nothing is old enough for notes, but the second
	// round's picture is dropped by building the conversation again.
	require.Equal(t, 2, reqs[4].Conv)
	require.Len(t, reqs[4].Results[0].Images, 1)
	convs := p.convs(aiSystemPrompt)
	require.Len(t, convs, 3)
	for _, cfg := range convs[1:] {
		require.NoError(t, ai.CheckHistory(cfg.History))
		require.Zero(t, historyImages(cfg.History), "a rebuilt conversation holds no earlier picture")
	}
	h := convs[2].History
	var results []ai.ToolResult
	for _, m := range h {
		results = append(results, m.Results...)
	}
	require.Len(t, results, 2)
	for _, res := range results {
		require.True(t, strings.HasSuffix(res.Text, aiResultPicturesNotKept(1)), res.Text)
	}
	audit := auditOf(t, auditActionAISessionCompacted, sess.id)
	require.Len(t, audit, 1)
	require.Equal(t, "pictures", audit[0].Attributes["reason"])
	require.Len(t, eventsOf(events, defs.AIChatEventCompacted), 1)
	require.Equal(t, int64(len(big)), sess.picBytes, "only the newest round's picture is held")
	require.Zero(t, env.api.aiHarness().learnedLimit(sess.connectionID, sess.model))
}

// Refused again and again: first the conversation is shortened with a
// tail, then with none, then the pictures are left out, and then the
// turn fails and the conversation is kept.
func TestAIRefusedAgainAndAgain(t *testing.T) {
	picture := []byte("\xff\xd8\xff a picture")
	refusing := true
	env, p := newCtxEnv(t, func(r ctxRequest) (ai.Turn, error) {
		switch {
		case r.Step == 0:
			return ai.Turn{Text: ctxLong, Stop: ai.StopEnd, Usage: ai.Usage{InputTokens: 100}}, nil
		case r.Step == 1:
			return ai.Turn{Stop: ai.StopToolUse, Usage: ai.Usage{InputTokens: 50_000}, ToolCalls: []ai.ToolCall{toolCallOf("l1", "test_look", nil)}}, nil
		case refusing:
			return ai.Turn{}, ai.ErrContextTooLong
		}
		return ai.Turn{Text: "Here again.", Stop: ai.StopEnd}, nil
	})
	sess := ctxOpen(t, env, []aiTool{ctxTool("test_look", "Looked at the gate", false, [][]byte{picture})}, "high")
	_, out := ctxTurn(env, sess, "first question", nil)
	require.NoError(t, out.err)

	events, out := ctxTurn(env, sess, "second question", nil)
	require.ErrorIs(t, out.err, ai.ErrContextTooLong)
	reqs := p.requests(aiSystemPrompt)
	require.Len(t, reqs, 6)
	for i, conv := range []int{0, 1, 2, 3} {
		require.Equal(t, "results", reqs[2+i].Kind)
		require.Equal(t, conv, reqs[2+i].Conv)
	}
	// With a tail, then without one.
	audit := auditOf(t, auditActionAISessionCompacted, sess.id)
	require.Len(t, audit, 2)
	require.Equal(t, "too_long", audit[0].Attributes["reason"])
	require.Equal(t, "2", audit[0].Attributes["kept_messages"], "the second question and the open round")
	require.Equal(t, "1", audit[1].Attributes["kept_messages"], "only the open round")
	convs := p.convs(aiSystemPrompt)
	require.Len(t, convs, 4)
	h := convs[2].History
	require.Len(t, h, 2)
	require.Contains(t, h[0].Text, "The newest is the one you are answering now.")
	require.Contains(t, h[0].Text, "second question")
	require.True(t, strings.HasSuffix(h[0].Text, "</earlier-work>"), "nothing is left outside the block")
	// Then the pictures are left out, and the result says so.
	require.Len(t, reqs[4].Results[0].Images, 1)
	require.Empty(t, reqs[5].Results[0].Images)
	require.True(t, strings.HasSuffix(reqs[5].Results[0].Text, aiPicturesLeftOut(1)), reqs[5].Results[0].Text)
	require.Len(t, eventsOf(events, defs.AIChatEventCompacted), 2)
	require.Equal(t, 4, sess.refusals)
	// A limit is learned from the first refusal only: after that the
	// size is a guess about a conversation the provider never measured.
	refusedAt := 50_000 + ai.EstimateResults(reqs[2].Results)
	require.Equal(t, int64(float64(refusedAt)*ai.LearnedShare), env.api.aiHarness().learnedLimit(sess.connectionID, sess.model))

	// The turn failed; the conversation is kept and can be continued.
	failed := eventsOf(events, defs.AIChatEventError)
	require.Len(t, failed, 1)
	require.True(t, failed[0].Resumable)
	require.Equal(t, ai.ErrContextTooLong.Error()+aiContinueHint, failed[0].Message)
	require.False(t, sess.closed)
	require.False(t, out.sessionEnded)
	require.Equal(t, store.AIConvInterrupted, journalRow(t, env, sess.id).State)

	refusing = false
	_, out = ctxTurn(env, sess, "third question", nil)
	require.NoError(t, out.err)
	require.Equal(t, "Here again.", out.text)
	h = p.convs(aiSystemPrompt)[len(p.convs(aiSystemPrompt))-1].History
	require.NoError(t, ai.CheckHistory(h))
	require.True(t, strings.HasPrefix(h[0].Text, "<earlier-work>\n"))
}

// Notes that are rejected twice: the block is made without them. It
// says so, and still carries the first message, what was done and
// where the assistant looked. The call for the notes uses the
// conversation's effort also when that is empty.
func TestAITrimmedBlockWhenNotesAreRejected(t *testing.T) {
	picture := []byte("\xff\xd8\xff a picture")
	env, p := newCtxEnv(t, func(r ctxRequest) (ai.Turn, error) {
		switch r.Step {
		case 0:
			return ai.Turn{
				Stop: ai.StopToolUse, Usage: ai.Usage{InputTokens: 100},
				ToolCalls: []ai.ToolCall{toolCallOf("a1", "test_act", nil), toolCallOf("l1", "test_look", nil)},
			}, nil
		case 1:
			return ai.Turn{Text: ctxLong, Stop: ai.StopEnd, Usage: ai.Usage{InputTokens: 160_000}}, nil
		}
		return ai.Turn{Text: "Carrying on.", Stop: ai.StopEnd}, nil
	})
	parent := p.script
	p.script = func(r ctxRequest) (ai.Turn, error) {
		if r.System == ai.SummarySystemPrompt {
			return ai.Turn{Text: "I cannot do that.", Stop: ai.StopEnd, Usage: ai.Usage{InputTokens: 10, OutputTokens: 1}}, nil
		}
		return parent(r)
	}
	sess := ctxOpen(t, env, []aiTool{
		ctxTool("test_act", "Switched the gate light on", true, nil),
		ctxTool("test_look", "Looked at the gate", false, [][]byte{picture}),
	}, "")
	_, out := ctxTurn(env, sess, "first question", nil)
	require.NoError(t, out.err)

	events, out := ctxTurn(env, sess, "second question", nil)
	require.NoError(t, out.err)
	require.Equal(t, "Carrying on.", out.text)
	require.Len(t, eventsOf(events, defs.AIChatEventCompacted), 1)

	notes := p.convs(ai.SummarySystemPrompt)
	require.Len(t, notes, 2, "one more attempt, then none")
	for _, cfg := range notes {
		require.Equal(t, "claude-opus-5-5", cfg.Model)
		require.Empty(t, cfg.Effort, "the conversation's own effort, which is the provider's default here")
		require.Empty(t, cfg.Tools)
	}
	for _, r := range p.requests(ai.SummarySystemPrompt) {
		require.Equal(t, "user", r.Kind, "no picture goes to the call for the notes")
		require.Contains(t, r.User, "[1 picture]")
	}

	row := journalRow(t, env, sess.id)
	block := row.Compacted
	require.Contains(t, block, ai.TrimNote)
	require.NotContains(t, block, "I cannot do that.")
	require.NotContains(t, block, "1. What was asked")
	require.Contains(t, block, "<first-message>")
	require.Contains(t, block, "first question")
	require.Contains(t, block, "What you did (from the recorder's own record of your tool calls):\n")
	require.Contains(t, block, " Switched the gate light on - done\n")
	require.Contains(t, block, "Where you have looked:\n- Looked at the gate\n")
	var kept ai.Kept
	require.NoError(t, json.Unmarshal([]byte(row.KeptJSON), &kept))
	require.True(t, kept.Trimmed)
	require.Empty(t, kept.Notes)
	audit := auditOf(t, auditActionAISessionCompacted, sess.id)
	require.Len(t, audit, 1)
	require.Equal(t, "true", audit[0].Attributes["trimmed"])
	require.Equal(t, "3", audit[0].Attributes["messages"])
	// The rejected attempts were paid for all the same.
	require.Equal(t, int64(100+160_000+10+10), row.InputTokens)
	require.Equal(t, int64(2), row.OutputTokens)
	h := p.convs(aiSystemPrompt)[1].History
	require.Len(t, h, 1, "the block and the question are one message")
	require.True(t, strings.HasSuffix(h[0].Text, "second question"))
}

// The second compaction of a case chat folds the first notes into the
// new ones, and the first message is still there with what the
// recorder put in front of it: the description of the case. The case
// saves the event as a note between the parts of the answer.
func TestAISecondCompactionKeepsTheFirstMessage(t *testing.T) {
	env, p := newCtxEnv(t, func(r ctxRequest) (ai.Turn, error) {
		if r.Step < 2 {
			return ai.Turn{Text: ctxLong, Stop: ai.StopEnd, Usage: ai.Usage{InputTokens: 160_000}}, nil
		}
		return ai.Turn{Text: "Third answer.", Stop: ai.StopEnd, Usage: ai.Usage{InputTokens: 100}}, nil
	})
	c := env.newCase(t, "Gate at night")
	code, events, msg := env.caseChat(t, c.ID, "first question")
	require.Equal(t, http.StatusOK, code, msg)
	id := events[0].SessionID
	lead := journalMessages(t, env, id)[0].Lead
	require.Contains(t, lead, "Gate at night", "the description of the case is in front of the first message")

	code, events, msg = env.caseChat(t, c.ID, "second question")
	require.Equal(t, http.StatusOK, code, msg)
	require.Len(t, eventsOf(events, defs.AIChatEventCompacted), 1)
	code, events, msg = env.caseChat(t, c.ID, "third question")
	require.Equal(t, http.StatusOK, code, msg)
	require.Len(t, eventsOf(events, defs.AIChatEventCompacted), 1)

	asked := p.requests(ai.SummarySystemPrompt)
	require.Len(t, asked, 2)
	require.NotContains(t, asked[0].User, "Earlier notes.")
	require.True(t, strings.HasPrefix(asked[1].User, "Earlier notes. Fold what still matters into the new notes:\n"))
	require.Contains(t, asked[1].User, "NOTES-0")
	require.Contains(t, asked[1].User, "[person] second question")

	convs := p.convs(aiCaseSystemPrompt)
	require.Len(t, convs, 3)
	h := convs[2].History
	require.NoError(t, ai.CheckHistory(h))
	require.Len(t, h, 1)
	block := h[0].Text
	require.Contains(t, block, "[Call get_case for the investigation as it is now.]")
	require.Contains(t, block, "<first-message>\n[The first message of this conversation, as it was sent to you.]\n"+lead+"first question\n</first-message>")
	require.Contains(t, block, "<later-messages>")
	require.Contains(t, block, "]\nsecond question\n</later-messages>")
	require.Contains(t, block, "NOTES-1")
	require.NotContains(t, block, "NOTES-0", "the new notes stand for the old ones")
	require.True(t, strings.HasSuffix(block, "third question"))
	row := journalRow(t, env, id)
	require.Equal(t, 4, row.CompactedSeq)
	require.Len(t, auditOf(t, auditActionAISessionCompacted, id), 2)

	// The saved conversation says where it was shortened.
	noted := 0
	for _, m := range env.messages(t, c.ID) {
		for _, part := range m.Parts {
			if part.Note != "" {
				require.Equal(t, aiCompactedMessage, part.Note)
				require.Equal(t, "assistant", m.Role)
				noted++
			}
		}
	}
	require.Equal(t, 2, noted)
}

// The very first request of a conversation is refused as too long. No
// reply has said how full the context is, so the size is an estimate
// of the stored messages; the limit learned from it counts the prompt
// and the tool list as well, which the provider counted.
func TestAILimitLearnedFromAnEstimateCountsPromptAndTools(t *testing.T) {
	env, _ := newCtxEnv(t, func(ctxRequest) (ai.Turn, error) {
		return ai.Turn{}, ai.ErrContextTooLong
	})
	sess := ctxOpen(t, env, aiTools, "high")
	fixed := aiFixedSize(sess)
	require.Greater(t, fixed, int64(1000), "the prompt and the tool list are counted")
	question := strings.Repeat("word ", 4000) // 5,000 tokens by the estimate

	_, out := ctxTurn(env, sess, question, nil)
	require.ErrorIs(t, out.err, ai.ErrContextTooLong)
	learned := env.api.aiHarness().learnedLimit(sess.connectionID, sess.model)
	require.GreaterOrEqual(t, learned, int64(float64(5000+fixed)*ai.LearnedShare))
	require.Less(t, learned, int64(float64(5000+fixed+500)*ai.LearnedShare))
}

// A turn starts over the limit and the conversation is shortened
// before the model is asked. The first request is refused all the
// same: its size is a guess about a conversation the provider never
// measured, and the limit already known is not lowered by it.
func TestAIRefusalAfterShorteningAtTheStartTeachesNothing(t *testing.T) {
	env, _ := newCtxEnv(t, func(r ctxRequest) (ai.Turn, error) {
		switch r.Step {
		case 0:
			return ai.Turn{Text: ctxLong, Stop: ai.StopEnd, Usage: ai.Usage{InputTokens: 30_000}}, nil
		case 1:
			return ai.Turn{}, ai.ErrContextTooLong
		}
		return ai.Turn{Text: "Here again.", Stop: ai.StopEnd, Usage: ai.Usage{InputTokens: 900}}, nil
	})
	sess := ctxOpen(t, env, aiReadTools, "high")
	_, out := ctxTurn(env, sess, "first question", nil)
	require.NoError(t, out.err)
	harness := env.api.aiHarness()
	harness.learn(sess.connectionID, sess.model, 30_000)
	require.Equal(t, int64(24_000), harness.learnedLimit(sess.connectionID, sess.model))

	events, _ := ctxTurn(env, sess, "second question", nil)
	require.NotEmpty(t, eventsOf(events, defs.AIChatEventCompacted))
	audit := auditOf(t, auditActionAISessionCompacted, sess.id)
	require.NotEmpty(t, audit)
	require.Equal(t, "size", audit[0].Attributes["reason"], "shortened at the start of the turn")
	require.Equal(t, 1, sess.refusals)
	require.Equal(t, int64(24_000), harness.learnedLimit(sess.connectionID, sess.model))
}
