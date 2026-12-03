package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/ai"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/rbac"
	"github.com/bluenviron/mediamtx/internal/store"
)

// A chat is named by the model after its first answer. The tests of
// everything else count the requests their provider gets, so naming is
// off unless a test switches it on.
func init() { aiTitleStructured = nil }

// withTitles lets the model name chats for one test.
func withTitles(t *testing.T, structured func(*API, context.Context, aiStructuredSpec) (*aiStructuredResult, error)) {
	t.Helper()
	aiTitleStructured = structured
	t.Cleanup(func() { aiTitleStructured = nil })
}

func testJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{R: uint8(x), G: uint8(y), B: 90, A: 255})
		}
	}
	var buf bytes.Buffer
	require.NoError(t, jpeg.Encode(&buf, img, nil))
	return buf.Bytes()
}

func testPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{R: 200, G: uint8(x), B: uint8(y), A: 255})
		}
	}
	var buf bytes.Buffer
	require.NoError(t, png.Encode(&buf, img))
	return buf.Bytes()
}

func listConversations(t *testing.T, env *caseTestEnv) []defs.AIConversationSummary {
	t.Helper()
	res, body := env.do(t, http.MethodGet, "/v1/ai/conversations", nil)
	require.Equal(t, http.StatusOK, res.StatusCode, string(body))
	require.Contains(t, string(body), `"items":[`, "an empty list is a list")
	var out defs.AIConversationList
	require.NoError(t, json.Unmarshal(body, &out))
	return out.Items
}

func readConversation(t *testing.T, env *caseTestEnv, id string) (int, defs.AIConversationDetail) {
	t.Helper()
	res, body := env.do(t, http.MethodGet, "/v1/ai/conversations/"+id, nil)
	var out defs.AIConversationDetail
	if res.StatusCode == http.StatusOK {
		require.NoError(t, json.Unmarshal(body, &out), string(body))
	}
	return res.StatusCode, out
}

// messagesOf are the messages of a conversation as it is read back.
func messagesOf(d defs.AIConversationDetail) []*defs.AIChatMessage {
	var out []*defs.AIChatMessage
	for _, it := range d.Items {
		if it.Kind == defs.AIChatItemMessage {
			out = append(out, it.Message)
		}
	}
	return out
}

// someoneElsesChat stores a chat of another user.
func someoneElsesChat(t *testing.T, env *caseTestEnv) string {
	t.Helper()
	ctx := context.Background()
	sess, err := env.api.openAISession(ctx, aiSettings{Model: "claude-opus-5-5", Effort: "low"}, "user-2", rbac.RoleAdmin, aiSessionSpec{
		system: aiSystemPrompt, tools: aiTools, kind: store.AIConvChat,
	})
	require.NoError(t, err)
	seq, _, err := env.api.Store.AIConversations.AppendUser(ctx, sess.id, "", "a private question", 0)
	require.NoError(t, err)
	_, err = env.api.Store.AIConversations.AddPictures(ctx, sess.id, seq, -1, [][]byte{testJPEG(t, 32, 32)})
	require.NoError(t, err)
	return sess.id
}

// A chat is kept: it is listed with a title, read back with what was
// said, the tools used and the pictures, renamed, and removed only when
// its owner deletes it. Nobody else finds it.
func TestAIConversationsListReadRenameDelete(t *testing.T) {
	env, p := newJournalEnv(t)
	insertCameras(t, env)
	require.Empty(t, listConversations(t, env))

	from, to := env.at(1).Format(time.RFC3339Nano), env.at(2).Format(time.RFC3339Nano)
	p.script = func(step int, _ []ai.ToolResult) (ai.Turn, error) {
		if step == 0 {
			return ai.Turn{Text: "Looking.", Stop: ai.StopToolUse, ToolCalls: []ai.ToolCall{
				toolCallOf("t1", "get_frames", map[string]any{"camera": env.cam1, "from": from, "to": to, "every": 0.5}),
				toolCallOf("t2", "list_cameras", nil),
			}}, nil
		}
		return ai.Turn{Text: "Nothing moved.", Stop: ai.StopEnd}, nil
	}
	code, events, msg := env.chat(t, defs.AIChatRequest{Message: "what happened at the gate?", Images: [][]byte{testJPEG(t, 1024, 512)}})
	require.Equal(t, http.StatusOK, code, msg)
	id := events[0].SessionID

	list := listConversations(t, env)
	require.Len(t, list, 1)
	require.Equal(t, id, list[0].ID)
	require.Equal(t, defs.AIConversationChat, list[0].Kind)
	require.Equal(t, "what happened at the gate?", list[0].Title, "until the model names it, its first message does")
	require.Equal(t, store.AIConvIdle, list[0].State)
	require.Zero(t, list[0].Waiting)
	require.NotNil(t, list[0].LastMessageAt)
	require.Equal(t, store.AITitleAuto, journalRow(t, env, id).TitleBy)

	// A newer chat is listed first.
	p.script = func(int, []ai.ToolResult) (ai.Turn, error) { return ai.Turn{Text: "Hello.", Stop: ai.StopEnd}, nil }
	code, events, msg = env.chat(t, defs.AIChatRequest{Message: "a second chat"})
	require.Equal(t, http.StatusOK, code, msg)
	second := events[0].SessionID
	list = listConversations(t, env)
	require.Len(t, list, 2)
	require.Equal(t, []string{second, id}, []string{list[0].ID, list[1].ID})

	// Read back: the message with its picture, then the answer with its
	// parts in order.
	status, got := readConversation(t, env, id)
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, id, got.ID)
	require.Equal(t, "what happened at the gate?", got.Title)
	msgs := messagesOf(got)
	require.Len(t, msgs, 2)
	require.Len(t, got.Items, 2)
	require.Equal(t, "user", msgs[0].Role)
	require.Equal(t, 1, msgs[0].Turn)
	require.Equal(t, "what happened at the gate?", msgs[0].Text)
	require.Len(t, msgs[0].Pictures, 1)
	require.Equal(t, "assistant", msgs[1].Role)
	require.Equal(t, "answered", msgs[1].Ended)
	require.False(t, msgs[1].Cut)
	parts := msgs[1].Parts
	require.Len(t, parts, 4)
	require.Equal(t, "Looking.", parts[0].Text)
	require.Equal(t, "get_frames", parts[1].Tool.Name)
	require.Equal(t, "t1", parts[1].Tool.ID)
	require.False(t, parts[1].Tool.Failed)
	require.NotEmpty(t, parts[1].Tool.Pictures, "the frames the assistant looked at are kept as small copies")
	require.Equal(t, "list_cameras", parts[2].Tool.Name)
	require.Empty(t, parts[2].Tool.Pictures)
	require.Equal(t, "Nothing moved.", parts[3].Text)

	// The copies are served, small, to the chat's owner.
	picture := func(conv, pid string) (int, []byte, string) {
		res, body := env.do(t, http.MethodGet, "/v1/ai/conversations/"+conv+"/pictures/"+pid, nil)
		return res.StatusCode, body, res.Header.Get("Content-Type")
	}
	for _, pid := range []string{msgs[0].Pictures[0], parts[1].Tool.Pictures[0]} {
		status, body, kind := picture(id, pid)
		require.Equal(t, http.StatusOK, status)
		require.Equal(t, "image/jpeg", kind)
		cfg, err := jpeg.DecodeConfig(bytes.NewReader(body))
		require.NoError(t, err)
		require.LessOrEqual(t, cfg.Width, aiChatPictureWidth)
	}
	status, _, _ = picture(id, "no-such-picture")
	require.Equal(t, http.StatusNotFound, status)
	status, _, _ = picture(second, msgs[0].Pictures[0])
	require.Equal(t, http.StatusNotFound, status, "a picture is only found in its own conversation")

	// Somebody else's chat does not exist for this user.
	other := someoneElsesChat(t, env)
	theirs, err := env.api.Store.AIConversations.Pictures(context.Background(), other)
	require.NoError(t, err)
	require.Len(t, theirs, 1)
	require.Len(t, listConversations(t, env), 2)
	status, _ = readConversation(t, env, other)
	require.Equal(t, http.StatusNotFound, status)
	status, _, _ = picture(other, theirs[0].ID)
	require.Equal(t, http.StatusNotFound, status)
	res, _ := env.do(t, http.MethodPatch, "/v1/ai/conversations/"+other, defs.AIConversationPatch{Title: "Mine now"})
	require.Equal(t, http.StatusNotFound, res.StatusCode)
	res, _ = env.do(t, http.MethodDelete, "/v1/ai/conversations/"+other, nil)
	require.Equal(t, http.StatusNotFound, res.StatusCode)
	code, _, _ = env.chat(t, defs.AIChatRequest{SessionID: other, Message: "hello?"})
	require.Equal(t, http.StatusNotFound, code)
	require.Equal(t, 1, journalRow(t, env, other).Turn, "it was not touched")

	// Nor does the user's own chat under another role.
	env.role = rbac.RoleViewer
	require.Empty(t, listConversations(t, env))
	status, _ = readConversation(t, env, id)
	require.Equal(t, http.StatusNotFound, status)
	status, _, _ = picture(id, msgs[0].Pictures[0])
	require.Equal(t, http.StatusNotFound, status)
	env.role = rbac.RoleAdmin

	// A new title: one line of 1 to 80 characters.
	res, body := env.do(t, http.MethodPatch, "/v1/ai/conversations/"+id, defs.AIConversationPatch{Title: "  The gate on Monday  "})
	require.Equal(t, http.StatusOK, res.StatusCode, string(body))
	var renamed defs.AIConversationSummary
	require.NoError(t, json.Unmarshal(body, &renamed))
	require.Equal(t, "The gate on Monday", renamed.Title)
	require.Equal(t, store.AITitlePerson, journalRow(t, env, id).TitleBy)
	for _, bad := range []string{"", "   ", strings.Repeat("x", aiTitleRenameMaxRunes+1)} {
		res, _ = env.do(t, http.MethodPatch, "/v1/ai/conversations/"+id, defs.AIConversationPatch{Title: bad})
		require.Equal(t, http.StatusBadRequest, res.StatusCode, bad)
	}
	_, got = readConversation(t, env, id)
	require.Equal(t, "The gate on Monday", got.Title)

	// Deleting removes it and everything in it.
	res, body = env.do(t, http.MethodDelete, "/v1/ai/conversations/"+id, nil)
	require.Equal(t, http.StatusNoContent, res.StatusCode, string(body))
	require.Eventually(t, func() bool {
		return len(auditOf(t, auditActionAIConversationDeleted, id)) == 1
	}, 2*time.Second, 10*time.Millisecond)
	entry := auditOf(t, auditActionAIConversationDeleted, id)[0]
	require.Equal(t, "user-1", entry.ActorID)
	require.Equal(t, map[string]string{"kind": store.AIConvChat}, entry.Attributes, "neither the title nor what was said is written down")
	require.Equal(t, "deleted", endedReason(t, id))
	_, err = env.api.Store.AIConversations.Get(context.Background(), id)
	require.ErrorIs(t, err, store.ErrAIConversationNotFound)
	left, err := env.api.Store.AIConversations.Pictures(context.Background(), id)
	require.NoError(t, err)
	require.Empty(t, left)
	status, _ = readConversation(t, env, id)
	require.Equal(t, http.StatusNotFound, status)
	code, _, _ = env.chat(t, defs.AIChatRequest{SessionID: id, Message: "hello?"})
	require.Equal(t, http.StatusNotFound, code)
	list = listConversations(t, env)
	require.Len(t, list, 1)
	require.Equal(t, second, list[0].ID)
}

// The inbox is one conversation for the administrators and the owner.
// It is listed first, cannot be renamed or deleted, and nobody else
// finds it.
func TestAIInboxConversationIsForAdministrators(t *testing.T) {
	env, _ := newJournalEnv(t)
	ctx := context.Background()
	code, events, msg := env.chat(t, defs.AIChatRequest{Message: "hello"})
	require.Equal(t, http.StatusOK, code, msg)
	chat := events[0].SessionID

	inbox, err := env.api.aiInbox(ctx)
	require.NoError(t, err)
	again, err := env.api.aiInbox(ctx)
	require.NoError(t, err)
	require.Equal(t, inbox.ID, again.ID, "there is one")
	require.Equal(t, store.AIConvInbox, inbox.Kind)
	require.False(t, journalRow(t, env, inbox.ID).Live, "no session with the provider is open for it yet")

	for _, role := range []rbac.Role{rbac.RoleAdmin, rbac.RoleOwner} {
		env.role = role
		list := listConversations(t, env)
		require.NotEmpty(t, list)
		require.Equal(t, inbox.ID, list[0].ID, role)
		require.Equal(t, defs.AIConversationInbox, list[0].Kind)
		require.Equal(t, aiInboxTitle, list[0].Title)
		status, got := readConversation(t, env, inbox.ID)
		require.Equal(t, http.StatusOK, status)
		require.Equal(t, defs.AIConversationInbox, got.Kind)
		require.NotNil(t, got.Items)
	}
	env.role = rbac.RoleAdmin
	require.Len(t, listConversations(t, env), 2)
	res, body := env.do(t, http.MethodPatch, "/v1/ai/conversations/"+inbox.ID, defs.AIConversationPatch{Title: "Mine"})
	require.Equal(t, http.StatusConflict, res.StatusCode, string(body))
	res, _ = env.do(t, http.MethodDelete, "/v1/ai/conversations/"+inbox.ID, nil)
	require.Equal(t, http.StatusConflict, res.StatusCode)
	require.Equal(t, inbox.ID, journalRow(t, env, inbox.ID).ID)

	for _, role := range []rbac.Role{rbac.RoleOperator, rbac.RoleViewer} {
		env.role = role
		for _, c := range listConversations(t, env) {
			require.NotEqual(t, defs.AIConversationInbox, c.Kind, role)
		}
		status, _ := readConversation(t, env, inbox.ID)
		require.Equal(t, http.StatusNotFound, status, role)
		code, _, _ := env.chat(t, defs.AIChatRequest{SessionID: inbox.ID, Message: "hello?"})
		require.Equal(t, http.StatusForbidden, code, role)
	}
	env.role = rbac.RoleAdmin
	require.Zero(t, journalRow(t, env, inbox.ID).Turn)
	require.Equal(t, 1, journalRow(t, env, chat).Turn)
}

// A chat nobody wrote in for a while is closed for the provider once
// and stays; the next message opens a new session for the same chat.
// A restart does the same.
func TestAIChatIsClosedWhenIdleAndContinued(t *testing.T) {
	env, p := newJournalEnv(t)
	ctx := context.Background()
	code, events, msg := env.chat(t, defs.AIChatRequest{Message: "hello"})
	require.Equal(t, http.StatusOK, code, msg)
	id := events[0].SessionID
	ended := func() []defs.AuditLogEntry { return auditOf(t, auditActionAISessionEnded, id) }

	// Not yet.
	env.api.aiSweep(ctx, time.Now().Add(aiSessionIdle-time.Minute))
	require.True(t, journalRow(t, env, id).Live)
	require.Empty(t, ended())

	later := time.Now().Add(aiSessionIdle + time.Minute)
	env.api.aiSweep(ctx, later)
	require.Eventually(t, func() bool { return len(ended()) == 1 }, 2*time.Second, 10*time.Millisecond)
	require.Equal(t, "idle", ended()[0].Attributes["reason"])
	row := journalRow(t, env, id)
	require.False(t, row.Live)
	require.Equal(t, 1, row.Turn)
	require.Nil(t, env.api.aiSessions().get(id, "user-1"))
	// A closed chat is left alone, however long.
	env.api.aiSweep(ctx, later.Add(aiJournalBackstop+time.Hour))
	require.Len(t, ended(), 1)
	require.Equal(t, 1, journalRow(t, env, id).Turn)
	require.Len(t, listConversations(t, env), 1)

	p.script = func(int, []ai.ToolResult) (ai.Turn, error) {
		return ai.Turn{Text: "Still here.", Stop: ai.StopEnd}, nil
	}
	code, events, msg = env.chat(t, defs.AIChatRequest{SessionID: id, Message: "are you there?"})
	require.Equal(t, http.StatusOK, code, msg)
	require.Equal(t, id, events[0].SessionID)
	started := auditOf(t, auditActionAISessionStarted, id)
	require.Len(t, started, 2)
	require.Equal(t, "continued", started[1].Attributes["reason"])
	require.True(t, journalRow(t, env, id).Live)
	h := p.last().History
	require.Len(t, h, 3)
	require.Equal(t, "hello", afterTimeLine(t, h[0].Text))

	// A restart closes it for the provider and keeps it.
	restartRecorder(env)
	recoverAgain(t, env)
	require.Eventually(t, func() bool { return len(ended()) == 2 }, 2*time.Second, 10*time.Millisecond)
	require.Equal(t, aiCloseRestart, ended()[1].Attributes["reason"])
	require.False(t, journalRow(t, env, id).Live)
	recoverAgain(t, env)
	require.Len(t, ended(), 2, "it is closed once")
	status, got := readConversation(t, env, id)
	require.Equal(t, http.StatusOK, status)
	require.Len(t, messagesOf(got), 4)
	code, _, msg = env.chat(t, defs.AIChatRequest{SessionID: id, Message: "and now?"})
	require.Equal(t, http.StatusOK, code, msg)
	require.Len(t, auditOf(t, auditActionAISessionStarted, id), 3)
}

// A chat moves to the model the assistant uses now. What the old model
// left for itself is not given to another model.
func TestAIChatMovesToAnotherModel(t *testing.T) {
	env, p := newJournalEnv(t)
	ctx := context.Background()
	p.script = func(int, []ai.ToolResult) (ai.Turn, error) {
		return ai.Turn{Text: "Hello.", Stop: ai.StopEnd, Replay: json.RawMessage(`[{"type":"thinking","signature":"abc"}]`)}, nil
	}
	code, events, msg := env.chat(t, defs.AIChatRequest{Message: "hello"})
	require.Equal(t, http.StatusOK, code, msg)
	id := events[0].SessionID
	replays := func() (n int) {
		msgs, err := env.api.Store.AIConversations.Messages(ctx, id, 0)
		require.NoError(t, err)
		for _, m := range msgs {
			if m.Replay != "" {
				n++
			}
		}
		return n
	}
	require.Equal(t, 1, replays())

	res, body := env.do(t, http.MethodPatch, "/v1/extensions/"+aiExtensionID, defs.ExtensionUpdate{Settings: map[string]any{"model": "mystery-1"}})
	require.Equal(t, http.StatusOK, res.StatusCode, string(body))
	p.script = func(int, []ai.ToolResult) (ai.Turn, error) {
		return ai.Turn{Text: "Hello again.", Stop: ai.StopEnd}, nil
	}
	code, events, msg = env.chat(t, defs.AIChatRequest{SessionID: id, Message: "and now?"})
	require.Equal(t, http.StatusOK, code, msg)
	require.Equal(t, id, events[0].SessionID)
	require.Equal(t, "mystery-1", p.last().Model)
	require.Equal(t, "mystery-1", journalRow(t, env, id).Model)
	require.Zero(t, replays())
	for _, m := range p.last().History {
		require.Empty(t, m.Replay)
	}
	require.Len(t, p.last().History, 3, "what was said goes along")
	ends := auditOf(t, auditActionAISessionEnded, id)
	require.Len(t, ends, 1)
	require.Equal(t, "model_changed", ends[0].Attributes["reason"])
	require.Equal(t, "claude-opus-5-5", ends[0].Attributes["model"], "the session that ended was the old model's")
	started := auditOf(t, auditActionAISessionStarted, id)
	require.Len(t, started, 2)
	require.Equal(t, "mystery-1", started[1].Attributes["model"])
}

// The model names a chat after its first answer, with the assistant's
// one model at the fixed lower effort. A title the person gave is never
// replaced, and a failure leaves the first message as the title.
func TestAIChatTitleFromTheModel(t *testing.T) {
	env, p := newJournalEnv(t)
	release := make(chan struct{})
	var specs []aiStructuredSpec
	withTitles(t, func(a *API, ctx context.Context, spec aiStructuredSpec) (*aiStructuredResult, error) {
		<-release
		specs = append(specs, spec)
		return a.runAIStructured(ctx, spec)
	})
	titles := &env.api.aiHarness().titles
	titled := func() (n int) {
		p.mu.Lock()
		defer p.mu.Unlock()
		for _, cfg := range p.cfgs {
			if cfg.System == aiTitlePrompt {
				n++
			}
		}
		return n
	}
	p.script = func(int, []ai.ToolResult) (ai.Turn, error) {
		if p.last().System == aiTitlePrompt {
			return ai.Turn{Text: `{"title":"\"Gate at night.\""}`, Stop: ai.StopEnd}, nil
		}
		return ai.Turn{Text: "Nobody came.", Stop: ai.StopEnd}, nil
	}
	chat := func(req defs.AIChatRequest) string {
		t.Helper()
		code, events, msg := env.chat(t, req)
		require.Equal(t, http.StatusOK, code, msg)
		return events[0].SessionID
	}

	id := chat(defs.AIChatRequest{Message: "did anyone come to the gate last night?"})
	require.Equal(t, "did anyone come to the gate last night?", journalRow(t, env, id).Title)
	release <- struct{}{}
	titles.Wait()
	row := journalRow(t, env, id)
	require.Equal(t, "Gate at night", row.Title)
	require.Equal(t, store.AITitleModel, row.TitleBy)
	require.Equal(t, "Gate at night", listConversations(t, env)[0].Title)
	// One model: the assistant's own, with the lower effort.
	require.Len(t, specs, 1)
	_, settings, err := env.api.aiAssistantSettings(context.Background())
	require.NoError(t, err)
	model, effort := aiModelFor(aiPurposeTitle, settings)
	require.Equal(t, model, specs[0].Model)
	require.Equal(t, row.Model, specs[0].Model)
	require.Equal(t, aiTitleEffort, effort)
	require.Equal(t, aiTitleEffort, specs[0].Effort)
	require.Equal(t, "title", specs[0].Task)
	require.Contains(t, specs[0].Text, "did anyone come to the gate last night?")
	require.Contains(t, specs[0].Text, "Nobody came.")
	cfg := p.last()
	require.Equal(t, aiTitlePrompt, cfg.System)
	require.NotNil(t, cfg.Output)
	require.Empty(t, cfg.Tools)
	require.Equal(t, aiTitleEffort, cfg.Effort)

	// Only the first answer names it.
	p.script = func(int, []ai.ToolResult) (ai.Turn, error) { return ai.Turn{Text: "No.", Stop: ai.StopEnd}, nil }
	chat(defs.AIChatRequest{SessionID: id, Message: "and this morning?"})
	titles.Wait()
	require.Equal(t, 1, titled())
	require.Equal(t, "Gate at night", journalRow(t, env, id).Title)

	// The person renames the chat while the model is still thinking of
	// a name: theirs stays.
	p.script = func(int, []ai.ToolResult) (ai.Turn, error) {
		if p.last().System == aiTitlePrompt {
			return ai.Turn{Text: `{"title":"The model's idea"}`, Stop: ai.StopEnd}, nil
		}
		return ai.Turn{Text: "Yes.", Stop: ai.StopEnd}, nil
	}
	mine := chat(defs.AIChatRequest{Message: "is the garage shut?"})
	res, body := env.do(t, http.MethodPatch, "/v1/ai/conversations/"+mine, defs.AIConversationPatch{Title: "Garage"})
	require.Equal(t, http.StatusOK, res.StatusCode, string(body))
	release <- struct{}{}
	titles.Wait()
	require.Equal(t, 2, titled())
	require.Equal(t, "Garage", journalRow(t, env, mine).Title)
	require.Equal(t, store.AITitlePerson, journalRow(t, env, mine).TitleBy)

	// A model that fails, or answers with nothing, leaves the first
	// message as the title.
	for _, reply := range []func() (ai.Turn, error){
		func() (ai.Turn, error) { return ai.Turn{}, errors.New("the provider is down") },
		func() (ai.Turn, error) { return ai.Turn{Text: `{"title":"  "}`, Stop: ai.StopEnd}, nil },
	} {
		p.script = func(int, []ai.ToolResult) (ai.Turn, error) {
			if p.last().System == aiTitlePrompt {
				return reply()
			}
			return ai.Turn{Text: "Yes.", Stop: ai.StopEnd}, nil
		}
		failed := chat(defs.AIChatRequest{Message: "is the shed shut?"})
		release <- struct{}{}
		titles.Wait()
		require.Equal(t, "is the shed shut?", journalRow(t, env, failed).Title)
		require.Equal(t, store.AITitleAuto, journalRow(t, env, failed).TitleBy)
	}

	// A turn that got no answer asks for no title.
	n := titled()
	p.script = func(int, []ai.ToolResult) (ai.Turn, error) { return ai.Turn{}, errors.New("the provider is down") }
	code, _, _ := env.chat(t, defs.AIChatRequest{Message: "anyone?"})
	require.Equal(t, http.StatusOK, code)
	titles.Wait()
	require.Equal(t, n, titled())
}

// Up to four pictures go with a message, as JPEG or PNG. They reach the
// model, and small copies are kept for the chat's owner.
func TestAIChatTakesPictures(t *testing.T) {
	env, p := newJournalEnv(t)
	four := [][]byte{testJPEG(t, 64, 48), testPNG(t, 40, 40), testJPEG(t, 2400, 1200), testJPEG(t, 16, 16)}
	code, events, msg := env.chat(t, defs.AIChatRequest{Message: "who is this?", Images: four})
	require.Equal(t, http.StatusOK, code, msg)
	id := events[0].SessionID
	require.Equal(t, []string{"images"}, p.requests())
	require.Len(t, p.images, 1)
	require.Len(t, p.images[0], 4)
	for i, sent := range p.images[0] {
		cfg, err := jpeg.DecodeConfig(bytes.NewReader(sent))
		require.NoError(t, err, "picture %d is sent as a JPEG", i+1)
		require.LessOrEqual(t, cfg.Width, aiPictureLongSide)
		require.LessOrEqual(t, cfg.Height, aiPictureLongSide)
	}
	_, got := readConversation(t, env, id)
	msgs := messagesOf(got)
	require.Len(t, msgs[0].Pictures, 4)
	res, body := env.do(t, http.MethodGet, "/v1/ai/conversations/"+id+"/pictures/"+msgs[0].Pictures[2], nil)
	require.Equal(t, http.StatusOK, res.StatusCode)
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(body))
	require.NoError(t, err)
	require.Equal(t, aiChatPictureWidth, cfg.Width)

	// A picture alone is a message.
	code, _, msg = env.chat(t, defs.AIChatRequest{SessionID: id, Images: four[:1]})
	require.Equal(t, http.StatusOK, code, msg)
	_, got = readConversation(t, env, id)
	msgs = messagesOf(got)
	require.Len(t, msgs, 4)
	require.Equal(t, aiPictureOnlyText, msgs[2].Text)
	require.Len(t, msgs[2].Pictures, 1)

	// Too many, something that is not a picture, and nothing at all are
	// refused before the model is asked.
	requests := len(p.requests())
	turn := journalRow(t, env, id).Turn
	for name, req := range map[string]defs.AIChatRequest{
		"five":       {SessionID: id, Message: "these", Images: append(append([][]byte{}, four...), four[0])},
		"unreadable": {SessionID: id, Message: "this", Images: [][]byte{[]byte("not a picture")}},
		"cut short":  {SessionID: id, Message: "this", Images: [][]byte{four[0][:40]}},
		"empty":      {SessionID: id},
		"new, five":  {Message: "these", Images: append(append([][]byte{}, four...), four[0])},
	} {
		code, _, msg = env.chat(t, req)
		require.Equal(t, http.StatusBadRequest, code, name)
		require.NotEmpty(t, msg, name)
	}
	require.Len(t, p.requests(), requests)
	require.Equal(t, turn, journalRow(t, env, id).Turn)
	require.Len(t, listConversations(t, env), 1)

	// The case chat still takes words only: pictures sent to it are not
	// read.
	c := env.newCase(t, "Gate")
	res, body = env.do(t, http.MethodPost, "/v1/cases/"+c.ID+"/chat", defs.AIChatRequest{Message: "hello", Images: four[:1]})
	require.Equal(t, http.StatusOK, res.StatusCode, string(body))
	require.Equal(t, "user", p.requests()[len(p.requests())-1])
}

// The last answer of a chat can be asked for again: the turn is taken
// out and its message, with its pictures, is sent once more.
func TestAIChatRetryReplacesTheLastTurn(t *testing.T) {
	env, p := newJournalEnv(t)
	ctx := context.Background()
	say := func(text string) {
		p.script = func(int, []ai.ToolResult) (ai.Turn, error) { return ai.Turn{Text: text, Stop: ai.StopEnd}, nil }
	}
	say("First.")
	code, events, msg := env.chat(t, defs.AIChatRequest{Message: "one"})
	require.Equal(t, http.StatusOK, code, msg)
	id := events[0].SessionID
	say("Second.")
	code, _, msg = env.chat(t, defs.AIChatRequest{SessionID: id, Message: "two", Images: [][]byte{testJPEG(t, 64, 64)}})
	require.Equal(t, http.StatusOK, code, msg)

	say("Second, again.")
	opened := p.opened()
	code, events, msg = env.chat(t, defs.AIChatRequest{SessionID: id, Retry: true})
	require.Equal(t, http.StatusOK, code, msg)
	require.Equal(t, id, events[0].SessionID)
	require.Equal(t, "answered", events[len(events)-1].Ended)
	require.Equal(t, opened+1, p.opened(), "the model conversation is built again without the old answer")
	h := p.last().History
	require.NoError(t, ai.CheckHistory(h))
	require.Len(t, h, 3)
	require.Equal(t, "First.", h[1].Text)
	require.Equal(t, "two", afterTimeLine(t, h[2].Text))
	require.Len(t, h[2].Images, 1, "its picture goes along again")
	require.Equal(t, 2, journalRow(t, env, id).Turn)
	_, got := readConversation(t, env, id)
	msgs := messagesOf(got)
	require.Len(t, msgs, 4)
	require.Equal(t, "two", msgs[2].Text)
	require.Len(t, msgs[2].Pictures, 1)
	require.Equal(t, "Second, again.", msgs[3].Parts[0].Text)
	stored, err := env.api.Store.AIConversations.Messages(ctx, id, 0)
	require.NoError(t, err)
	require.Len(t, stored, 4)
	for _, m := range stored {
		require.NotEqual(t, "Second.", m.Text)
	}

	// Asking again takes the conversation's id and nothing else.
	requests := len(p.requests())
	for name, req := range map[string]defs.AIChatRequest{
		"with a message": {SessionID: id, Retry: true, Message: "three"},
		"with a picture": {SessionID: id, Retry: true, Images: [][]byte{testJPEG(t, 8, 8)}},
		"with an answer": {SessionID: id, Retry: true, QuestionID: "q1"},
		"without an id":  {Retry: true},
	} {
		code, _, _ = env.chat(t, req)
		require.Equal(t, http.StatusBadRequest, code, name)
	}
	code, _, _ = env.chat(t, defs.AIChatRequest{SessionID: "no-such-chat", Retry: true})
	require.Equal(t, http.StatusNotFound, code)
	code, _, _ = env.chat(t, defs.AIChatRequest{SessionID: someoneElsesChat(t, env), Retry: true})
	require.Equal(t, http.StatusNotFound, code)

	// Not in the inbox.
	inbox, err := env.api.aiInbox(ctx)
	require.NoError(t, err)
	code, _, msg = env.chat(t, defs.AIChatRequest{SessionID: inbox.ID, Message: "hello"})
	require.Equal(t, http.StatusOK, code, msg)
	requests++
	code, _, msg = env.chat(t, defs.AIChatRequest{SessionID: inbox.ID, Retry: true})
	require.Equal(t, http.StatusConflict, code)
	require.Contains(t, msg, errAIRetryChatOnly.Error())
	require.Equal(t, 1, journalRow(t, env, inbox.ID).Turn)

	// A chat with nothing in it has nothing to ask again.
	empty, err := env.api.openAISession(ctx, aiSettings{Model: "claude-opus-5-5", Effort: "medium"}, "user-1", rbac.RoleAdmin, aiSessionSpec{
		system: aiSystemPrompt, tools: aiTools, kind: store.AIConvChat,
	})
	require.NoError(t, err)
	restartRecorder(env)
	code, _, msg = env.chat(t, defs.AIChatRequest{SessionID: empty.id, Retry: true})
	require.Equal(t, http.StatusConflict, code)
	require.Contains(t, msg, errAINoRetry.Error())
	require.Len(t, p.requests(), requests)
}

// Chats are the owner's until they delete them: a restart keeps the
// list, the titles, what was said, and a question that still waits.
func TestChatListIsKeptAcrossARestart(t *testing.T) {
	env, p := newJournalEnv(t)
	ctx := context.Background()
	say := func(text string) {
		p.script = func(int, []ai.ToolResult) (ai.Turn, error) { return ai.Turn{Text: text, Stop: ai.StopEnd}, nil }
	}
	open := func(message, answer string) string {
		t.Helper()
		say(answer)
		code, events, msg := env.chat(t, defs.AIChatRequest{Message: message})
		require.Equal(t, http.StatusOK, code, msg)
		return events[0].SessionID
	}
	kept := open("who came to the gate on Monday?", "A courier, at ten.")
	gone := open("is the garage shut?", "Yes.")
	require.Len(t, listConversations(t, env), 2)
	res, body := env.do(t, http.MethodPatch, "/v1/ai/conversations/"+kept, defs.AIConversationPatch{Title: "Monday at the gate"})
	require.Equal(t, http.StatusOK, res.StatusCode, string(body))
	res, body = env.do(t, http.MethodDelete, "/v1/ai/conversations/"+gone, nil)
	require.Equal(t, http.StatusNoContent, res.StatusCode, string(body))
	q, err := env.api.inboxAsk(ctx, inboxQuestion{Text: "Is the courier on Mondays expected?"})
	require.NoError(t, err)

	restartRecorder(env)
	recoverAgain(t, env)

	list := listConversations(t, env)
	require.Len(t, list, 2)
	require.Equal(t, defs.AIConversationInbox, list[0].Kind)
	require.Equal(t, 1, list[0].Waiting)
	require.Equal(t, kept, list[1].ID)
	require.Equal(t, "Monday at the gate", list[1].Title)
	require.Equal(t, store.AIConvIdle, list[1].State)
	code, read := readConversation(t, env, kept)
	require.Equal(t, http.StatusOK, code)
	msgs := messagesOf(read)
	require.Len(t, msgs, 2)
	require.Equal(t, "who came to the gate on Monday?", msgs[0].Text)
	require.Equal(t, "A courier, at ten.", msgs[1].Parts[0].Text)
	code, _ = readConversation(t, env, gone)
	require.Equal(t, http.StatusNotFound, code)
	stored, err := env.api.Store.AIQuestions.Get(ctx, q.ID)
	require.NoError(t, err)
	require.Equal(t, store.AIQuestionOpen, stored.State)

	// It goes on with what was said rebuilt from the journal.
	say("The same courier as the week before.")
	code, events, msg := env.chat(t, defs.AIChatRequest{SessionID: kept, Message: "and the Monday before?"})
	require.Equal(t, http.StatusOK, code, msg)
	require.Equal(t, kept, events[0].SessionID)
	h := p.last().History
	require.NoError(t, ai.CheckHistory(h))
	require.Len(t, h, 3)
	require.Equal(t, "who came to the gate on Monday?", afterTimeLine(t, h[0].Text))
	require.Equal(t, "A courier, at ten.", h[1].Text)
	require.Equal(t, "and the Monday before?", afterTimeLine(t, h[2].Text))
	require.Equal(t, "Monday at the gate", listConversations(t, env)[1].Title)
}

// A turn that failed says why when the conversation is read back, and
// the next message clears it.
func TestConversationReadBackSaysWhyATurnFailed(t *testing.T) {
	env, p := newJournalEnv(t)
	p.script = func(int, []ai.ToolResult) (ai.Turn, error) {
		return ai.Turn{}, errors.New("Anthropic refused the request (400): too many pictures")
	}
	_, events, _ := env.chat(t, defs.AIChatRequest{Message: "what happened at the gate?"})
	require.NotEmpty(t, events)
	id := events[0].SessionID
	_, got := readConversation(t, env, id)
	msgs := messagesOf(got)
	last := msgs[len(msgs)-1]
	require.True(t, last.Cut)
	require.Contains(t, last.Error, "too many pictures")

	p.script = func(int, []ai.ToolResult) (ai.Turn, error) { return ai.Turn{Text: "Hello.", Stop: ai.StopEnd}, nil }
	code, _, msg := env.chat(t, defs.AIChatRequest{SessionID: id, Message: "again"})
	require.Equal(t, http.StatusOK, code, msg)
	_, got = readConversation(t, env, id)
	for _, m := range messagesOf(got) {
		require.Empty(t, m.Error)
	}
}

// While the assistant thinks, the stream is still written to, so the
// server's write timeout does not end it.
func TestChatStreamIsKeptAliveWhileTheModelThinks(t *testing.T) {
	env, p := newJournalEnv(t)
	old := aiStreamKeepAlive
	aiStreamKeepAlive = 20 * time.Millisecond
	t.Cleanup(func() { aiStreamKeepAlive = old })
	p.script = func(int, []ai.ToolResult) (ai.Turn, error) {
		time.Sleep(150 * time.Millisecond)
		return ai.Turn{Text: "Hello.", Stop: ai.StopEnd}, nil
	}
	res, body := env.do(t, http.MethodPost, "/v1/ai/chat", defs.AIChatRequest{Message: "think about it"})
	require.Equal(t, http.StatusOK, res.StatusCode, string(body))
	require.Contains(t, string(body), ": waiting\n\n")
	require.Contains(t, string(body), "Hello.")
}
