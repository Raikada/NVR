package ai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// claudeFake is a stand-in for the Messages endpoint. It records every
// request body and answers with the test's handler; n counts requests
// from zero. Nothing here leaves the machine.
type claudeFake struct {
	t      *testing.T
	srv    *httptest.Server
	mu     sync.Mutex
	bodies []map[string]any
}

func newClaudeFake(t *testing.T, handle func(n int, w http.ResponseWriter, r *http.Request)) *claudeFake {
	t.Helper()
	f := &claudeFake{t: t}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("request body: %v", err)
		}
		f.mu.Lock()
		n := len(f.bodies)
		f.bodies = append(f.bodies, body)
		f.mu.Unlock()
		handle(n, w, r)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *claudeFake) conversation(cfg ConversationConfig) Conversation {
	f.t.Helper()
	p, err := NewProvider(ProviderAnthropic, "sk-test", f.srv.URL)
	if err != nil {
		f.t.Fatal(err)
	}
	if cfg.Model == "" {
		cfg.Model = "claude-opus-5-5"
	}
	return p.NewConversation(cfg)
}

// messages returns the "messages" list of the nth request.
func (f *claudeFake) messages(n int) []map[string]any {
	f.t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if n >= len(f.bodies) {
		f.t.Fatalf("the server received %d requests, wanted number %d", len(f.bodies), n)
	}
	list, _ := f.bodies[n]["messages"].([]any)
	out := make([]map[string]any, len(list))
	for i, m := range list {
		out[i], _ = m.(map[string]any)
	}
	return out
}

func (f *claudeFake) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.bodies)
}

// claudeBlock is one content block of a streamed reply: text, or a
// tool call when name is set.
type claudeBlock struct {
	text           string
	id, name, args string
}

// claudeReply streams one reply.
func claudeReply(w http.ResponseWriter, stop string, blocks ...claudeBlock) {
	w.Header().Set("Content-Type", "text/event-stream")
	event := func(name string, data any) {
		b, _ := json.Marshal(data)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, b)
	}
	event("message_start", map[string]any{"type": "message_start", "message": map[string]any{
		"id": "msg_1", "type": "message", "role": "assistant", "model": "claude-opus-5-5", "content": []any{},
		"usage": map[string]any{"input_tokens": 120, "output_tokens": 1},
	}})
	for i, b := range blocks {
		if b.name != "" {
			event("content_block_start", map[string]any{"type": "content_block_start", "index": i,
				"content_block": map[string]any{"type": "tool_use", "id": b.id, "name": b.name, "input": map[string]any{}}})
			event("content_block_delta", map[string]any{"type": "content_block_delta", "index": i,
				"delta": map[string]any{"type": "input_json_delta", "partial_json": b.args}})
		} else {
			event("content_block_start", map[string]any{"type": "content_block_start", "index": i,
				"content_block": map[string]any{"type": "text", "text": ""}})
			event("content_block_delta", map[string]any{"type": "content_block_delta", "index": i,
				"delta": map[string]any{"type": "text_delta", "text": b.text}})
		}
		event("content_block_stop", map[string]any{"type": "content_block_stop", "index": i})
	}
	event("message_delta", map[string]any{"type": "message_delta",
		"delta": map[string]any{"stop_reason": stop}, "usage": map[string]any{"output_tokens": 30}})
	event("message_stop", map[string]any{"type": "message_stop"})
}

// claudeRefuse answers with an API error. The header keeps the SDK
// from trying again by itself, so a test sees one request.
func claudeRefuse(w http.ResponseWriter, status int, kind, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("x-should-retry", "false")
	w.WriteHeader(status)
	fmt.Fprint(w, oaJSON(map[string]any{"type": "error", "error": map[string]any{"type": kind, "message": message}}))
}

func claudeContent(t *testing.T, m map[string]any) []map[string]any {
	t.Helper()
	list, ok := m["content"].([]any)
	if !ok {
		t.Fatalf("message has no content list: %v", m)
	}
	out := make([]map[string]any, len(list))
	for i, b := range list {
		out[i], _ = b.(map[string]any)
	}
	return out
}

var claudeTestHistory = []Message{
	{Role: RoleUser, Text: "Who came by?", Images: [][]byte{{0xFF, 0xD8, 1}}},
	{Role: RoleAssistant, Text: "Looking.", Replay: json.RawMessage(`{"reasoning":"not for this provider"}`), ToolCalls: []ToolCall{
		{ID: "t1", Name: "list_cameras"},
		{ID: "t2", Name: "get_frames", Input: json.RawMessage(`{"camera":"door"}`)},
	}},
	{Role: RoleTool, Results: []ToolResult{{Text: "door, drive"}, {Text: "no such camera", IsError: true}}},
	{Role: RoleAssistant, Text: "A van at 14:02."},
	{Role: RoleUser, Text: "And then?"},
	{Role: RoleAssistant, ToolCalls: []ToolCall{{ID: "t3", Name: "get_frames", Input: json.RawMessage(`{"camera":"drive"}`)}}},
	{Role: RoleTool, Results: []ToolResult{{}}},
	{Role: RoleUser, Text: "Never mind, what time is it?"},
}

// A conversation built with a history sends exactly that history.
func TestClaudeSendsTheHistoryItWasBuiltWith(t *testing.T) {
	if err := CheckHistory(claudeTestHistory); err != nil {
		t.Fatal(err)
	}
	f := newClaudeFake(t, func(_ int, w http.ResponseWriter, _ *http.Request) {
		claudeReply(w, "end_turn", claudeBlock{text: "14:10."})
	})
	conv := f.conversation(ConversationConfig{System: "s", Tools: oaTools, History: claudeTestHistory})
	turn, err := conv.Continue(context.Background(), nil)
	if err != nil || turn.Text != "14:10." || len(turn.Replay) != 0 {
		t.Fatalf("turn %+v err %v", turn, err)
	}
	msgs := f.messages(0)
	roles := make([]string, len(msgs))
	for i, m := range msgs {
		roles[i], _ = m["role"].(string)
	}
	// The last result message and the user message after it are one message.
	if got := strings.Join(roles, " "); got != "user assistant user assistant user assistant user" {
		t.Fatalf("roles: %s", got)
	}
	if raw := oaJSON(msgs); strings.Contains(raw, "thinking") || strings.Contains(raw, "not for this provider") {
		t.Fatalf("the history holds reasoning: %s", raw)
	}

	first := claudeContent(t, msgs[0])
	if len(first) != 2 || first[0]["type"] != "text" || first[0]["text"] != "Who came by?" || first[1]["type"] != "image" {
		t.Fatalf("first user message: %v", first)
	}
	asked := claudeContent(t, msgs[1])
	if len(asked) != 3 || asked[0]["text"] != "Looking." || asked[1]["type"] != "tool_use" || asked[1]["id"] != "t1" ||
		asked[1]["name"] != "list_cameras" || oaJSON(asked[1]["input"]) != "{}" ||
		asked[2]["id"] != "t2" || oaJSON(asked[2]["input"]) != `{"camera":"door"}` {
		t.Fatalf("assistant message with calls: %s", oaJSON(asked))
	}
	results := claudeContent(t, msgs[2])
	if len(results) != 2 || results[0]["type"] != "tool_result" || results[0]["tool_use_id"] != "t1" ||
		oaJSON(results[0]["content"]) != `[{"text":"door, drive","type":"text"}]` || results[0]["is_error"] != nil ||
		results[1]["tool_use_id"] != "t2" || results[1]["is_error"] != true {
		t.Fatalf("results: %s", oaJSON(results))
	}
	if answer := claudeContent(t, msgs[3]); len(answer) != 1 || answer[0]["text"] != "A van at 14:02." {
		t.Fatalf("answer: %v", answer)
	}
	if only := claudeContent(t, msgs[5]); len(only) != 1 || only[0]["type"] != "tool_use" || only[0]["id"] != "t3" {
		t.Fatalf("assistant message with only a call: %s", oaJSON(only))
	}
	merged := claudeContent(t, msgs[6])
	if len(merged) != 2 || merged[0]["type"] != "tool_result" || merged[0]["tool_use_id"] != "t3" ||
		oaJSON(merged[0]["content"]) != `[{"text":"(no output)","type":"text"}]` ||
		merged[1]["type"] != "text" || merged[1]["text"] != "Never mind, what time is it?" {
		t.Fatalf("result and user message in one: %s", oaJSON(merged))
	}
}

// A history that ends in a tool round is answered with SendToolResults.
func TestClaudeHistoryEndingInAToolRound(t *testing.T) {
	f := newClaudeFake(t, func(_ int, w http.ResponseWriter, _ *http.Request) {
		claudeReply(w, "end_turn", claudeBlock{text: "Two cameras."})
	})
	history := claudeTestHistory[:2]
	if err := CheckHistory(history); err != nil {
		t.Fatal(err)
	}
	conv := f.conversation(ConversationConfig{System: "s", Tools: oaTools, History: history})
	jpg := []byte{0xFF, 0xD8, 9}
	turn, err := conv.SendToolResults(context.Background(), history[1].ToolCalls,
		[]ToolResult{{Text: "door, drive"}, {Text: "one frame", Images: [][]byte{jpg}}}, nil)
	if err != nil || turn.Text != "Two cameras." {
		t.Fatalf("turn %+v err %v", turn, err)
	}
	msgs := f.messages(0)
	if len(msgs) != 3 || msgs[1]["role"] != "assistant" || msgs[2]["role"] != "user" {
		t.Fatalf("messages: %s", oaJSON(msgs))
	}
	var asked, answered []string
	for _, b := range claudeContent(t, msgs[1]) {
		if b["type"] == "tool_use" {
			asked = append(asked, b["id"].(string))
		}
	}
	results := claudeContent(t, msgs[2])
	for _, b := range results {
		if b["type"] != "tool_result" {
			t.Fatalf("the result message holds something else: %v", b)
		}
		answered = append(answered, b["tool_use_id"].(string))
	}
	if strings.Join(asked, ",") != "t1,t2" || strings.Join(answered, ",") != "t1,t2" {
		t.Fatalf("asked %v answered %v", asked, answered)
	}
	if inner, _ := results[1]["content"].([]any); len(inner) != 2 || inner[1].(map[string]any)["type"] != "image" {
		t.Fatalf("picture of the second result: %s", oaJSON(results[1]))
	}
}

// A reply cut at the length limit may hold a tool call that is not
// finished. It is not run, and it must not be in the history: a call
// with no result makes the next request invalid.
func TestClaudeCutReplyKeepsNoToolCalls(t *testing.T) {
	f := newClaudeFake(t, func(n int, w http.ResponseWriter, _ *http.Request) {
		switch n {
		case 0:
			claudeReply(w, "max_tokens", claudeBlock{text: "Let me look"}, claudeBlock{id: "t9", name: "get_frames", args: `{"camera":"do`})
		case 1:
			claudeReply(w, "max_tokens", claudeBlock{id: "t10", name: "get_frames", args: `{"camera":"do`})
		default:
			claudeReply(w, "end_turn", claudeBlock{text: "Done."})
		}
	})
	conv := f.conversation(ConversationConfig{System: "s", Tools: oaTools})
	ctx := context.Background()
	turn, err := conv.SendUser(ctx, "look", nil)
	if err != nil || turn.Stop != StopMaxTokens || len(turn.ToolCalls) != 0 || turn.Text != "Let me look" {
		t.Fatalf("cut reply: %+v err %v", turn, err)
	}
	if turn, err = conv.SendUser(ctx, "go on", nil); err != nil || len(turn.ToolCalls) != 0 || turn.Stop != StopMaxTokens {
		t.Fatalf("second cut reply: %+v err %v", turn, err)
	}
	if _, err = conv.SendUser(ctx, "and now?", nil); err != nil {
		t.Fatal(err)
	}
	msgs := f.messages(2)
	if len(msgs) != 5 {
		t.Fatalf("messages: %s", oaJSON(msgs))
	}
	if raw := oaJSON(msgs); strings.Contains(raw, "tool_use") {
		t.Fatalf("a call that was never answered is in the history: %s", raw)
	}
	if kept := claudeContent(t, msgs[1]); len(kept) != 1 || kept[0]["type"] != "text" || kept[0]["text"] != "Let me look" {
		t.Fatalf("the cut reply in the history: %s", oaJSON(kept))
	}
	if kept := claudeContent(t, msgs[3]); len(kept) != 1 || kept[0]["text"] != "(no reply)" {
		t.Fatalf("a cut reply with no text in the history: %s", oaJSON(kept))
	}
}

// A normal reply with tool calls is kept whole and returns its calls.
func TestClaudeToolUseReplyIsKeptWhole(t *testing.T) {
	f := newClaudeFake(t, func(n int, w http.ResponseWriter, _ *http.Request) {
		if n == 0 {
			claudeReply(w, "tool_use", claudeBlock{text: "Looking."}, claudeBlock{id: "t1", name: "get_frames", args: `{"camera":"door"}`})
			return
		}
		claudeReply(w, "end_turn", claudeBlock{text: "Nobody."})
	})
	conv := f.conversation(ConversationConfig{System: "s", Tools: oaTools})
	turn, err := conv.SendUser(context.Background(), "look", nil)
	if err != nil || turn.Stop != StopToolUse || len(turn.ToolCalls) != 1 || string(turn.ToolCalls[0].Input) != `{"camera":"door"}` {
		t.Fatalf("turn %+v err %v", turn, err)
	}
	if _, err = conv.SendToolResults(context.Background(), turn.ToolCalls, []ToolResult{{Text: "empty"}}, nil); err != nil {
		t.Fatal(err)
	}
	msgs := f.messages(1)
	if kept := claudeContent(t, msgs[1]); len(kept) != 2 || kept[1]["type"] != "tool_use" || kept[1]["id"] != "t1" {
		t.Fatalf("reply in the history: %s", oaJSON(kept))
	}
}

func TestClaudeErrorsSayWhatTheyMean(t *testing.T) {
	cases := []struct {
		name          string
		status        int
		kind, message string
		tooLong       bool
		tooLarge      bool
		temporary     bool
		text          string
	}{
		{name: "413", status: 413, kind: "request_too_large", message: "Request exceeds the maximum allowed number of bytes.",
			tooLarge: true, text: "Anthropic returned an error (413)"},
		{name: "too long", status: 400, kind: "invalid_request_error", message: "Prompt is too long: 210000 tokens > 200000 maximum",
			tooLong: true, text: "Anthropic refused the request (400): "},
		{name: "context window", status: 400, kind: "invalid_request_error", message: "input exceeds the context window of this model",
			tooLong: true, text: "Anthropic refused the request (400): "},
		{name: "plain 400", status: 400, kind: "invalid_request_error", message: "messages.0: unexpected field",
			text: "Anthropic refused the request (400): "},
		{name: "429", status: 429, kind: "rate_limit_error", message: "slow down",
			temporary: true, text: "Anthropic is rate limiting this key; try again shortly"},
		{name: "529", status: 529, kind: "overloaded_error", message: "Overloaded",
			temporary: true, text: "Anthropic is having trouble (529); try again shortly"},
		{name: "401", status: 401, kind: "authentication_error", message: "invalid x-api-key",
			text: "Anthropic did not accept the API key"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newClaudeFake(t, func(_ int, w http.ResponseWriter, _ *http.Request) {
				claudeRefuse(w, tc.status, tc.kind, tc.message)
			})
			_, err := f.conversation(ConversationConfig{System: "s"}).SendUser(context.Background(), "hi", nil)
			if err == nil {
				t.Fatal("no error")
			}
			if got := errors.Is(err, ErrContextTooLong); got != tc.tooLong {
				t.Errorf("too long: %v, want %v (%v)", got, tc.tooLong, err)
			}
			if got := errors.Is(err, ErrRequestTooLarge); got != tc.tooLarge {
				t.Errorf("too large: %v, want %v (%v)", got, tc.tooLarge, err)
			}
			if got := errors.Is(err, ErrTemporary); got != tc.temporary {
				t.Errorf("temporary: %v, want %v (%v)", got, tc.temporary, err)
			}
			if !strings.HasPrefix(err.Error(), tc.text) || strings.Contains(err.Error(), "sk-test") {
				t.Errorf("text %q, want it to start %q", err.Error(), tc.text)
			}
			if tc.temporary && err.Error() != tc.text {
				t.Errorf("the text of a temporary error changed: %q", err.Error())
			}
			if f.count() != 1 {
				t.Errorf("%d requests", f.count())
			}
		})
	}
}

// A server that cannot be reached may be back in a moment.
func TestClaudeTransportErrorIsTemporary(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	url := srv.URL
	srv.Close()
	p, _ := NewProvider(ProviderAnthropic, "sk-test", url)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err := p.NewConversation(ConversationConfig{Model: "m", System: "s"}).SendUser(ctx, "hi", nil)
	if err == nil || !errors.Is(err, ErrTemporary) || !strings.HasPrefix(err.Error(), "could not reach Anthropic: ") {
		t.Fatalf("err %v", err)
	}
}

// A request that was cancelled or ran out of time is never temporary:
// trying again would only spend the caller's time a second time.
func TestClaudeEndedContextIsNotTemporary(t *testing.T) {
	release := make(chan struct{})
	f := newClaudeFake(t, func(_ int, _ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	})
	defer close(release)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := f.conversation(ConversationConfig{System: "s"}).SendUser(ctx, "hi", nil)
	if err == nil || errors.Is(err, ErrTemporary) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timed out: %v (temporary %v)", err, errors.Is(err, ErrTemporary))
	}

	ctx, cancel = context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	_, err = f.conversation(ConversationConfig{System: "s"}).SendUser(ctx, "hi", nil)
	if err == nil || errors.Is(err, ErrTemporary) || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled: %v (temporary %v)", err, errors.Is(err, ErrTemporary))
	}

	// The same holds when the provider answered with a fault just as
	// the context ended.
	ended, stop := context.WithCancel(context.Background())
	stop()
	got := describeClaudeError(ended, fmt.Errorf("read: connection reset"))
	if errors.Is(got, ErrTemporary) || !errors.Is(got, context.Canceled) {
		t.Fatalf("a broken connection under an ended context: %v", got)
	}
	if got := claudeFailure(ended, errors.New("Anthropic is having trouble (529); try again shortly"), true); errors.Is(got, ErrTemporary) ||
		!errors.Is(got, context.Canceled) || got.Error() != "Anthropic is having trouble (529); try again shortly" {
		t.Fatalf("a fault under an ended context: %v", got)
	}
}

// A reply that says nothing, or only white space, cannot stay in the
// history as it came: the provider refuses the next request. It is
// kept as "(no reply)", live and when a history is loaded.
func TestClaudeEmptyReplyIsKeptAsNoReply(t *testing.T) {
	f := newClaudeFake(t, func(n int, w http.ResponseWriter, _ *http.Request) {
		switch n {
		case 0:
			claudeReply(w, "end_turn")
		case 1:
			claudeReply(w, "end_turn", claudeBlock{text: " \n\t"})
		case 2:
			claudeReply(w, "tool_use", claudeBlock{text: "\n\n"}, claudeBlock{id: "t1", name: "list_cameras", args: `{}`})
		default:
			claudeReply(w, "end_turn", claudeBlock{text: "Done."})
		}
	})
	conv := f.conversation(ConversationConfig{System: "s", Tools: oaTools})
	ctx := context.Background()
	turn, err := conv.SendUser(ctx, "one", nil)
	if err != nil || turn.Stop != StopEnd || turn.Text != "" {
		t.Fatalf("empty reply: %+v err %v", turn, err)
	}
	if turn, err = conv.SendUser(ctx, "two", nil); err != nil || turn.Stop != StopEnd {
		t.Fatalf("white space reply: %+v err %v", turn, err)
	}
	if turn, err = conv.SendUser(ctx, "three", nil); err != nil || turn.Stop != StopToolUse || len(turn.ToolCalls) != 1 {
		t.Fatalf("reply with a call: %+v err %v", turn, err)
	}
	if _, err = conv.SendToolResults(ctx, turn.ToolCalls, []ToolResult{{Text: "door"}}, nil); err != nil {
		t.Fatal(err)
	}
	msgs := f.messages(3)
	if len(msgs) != 7 {
		t.Fatalf("messages: %s", oaJSON(msgs))
	}
	for _, i := range []int{1, 3} {
		if kept := claudeContent(t, msgs[i]); len(kept) != 1 || kept[0]["type"] != "text" || kept[0]["text"] != "(no reply)" {
			t.Fatalf("message %d in the history: %s", i, oaJSON(kept))
		}
	}
	if kept := claudeContent(t, msgs[5]); len(kept) != 1 || kept[0]["type"] != "tool_use" {
		t.Fatalf("a white space text block was kept beside the call: %s", oaJSON(kept))
	}

	// The same when the history is loaded.
	history := []Message{
		{Role: RoleUser, Text: "one"},
		{Role: RoleAssistant, Text: " \n"},
		{Role: RoleUser, Text: "two"},
		{Role: RoleAssistant, Text: "\n", ToolCalls: []ToolCall{{ID: "t1", Name: "list_cameras"}}},
		{Role: RoleTool, Results: []ToolResult{{Text: "door"}}},
	}
	if err := CheckHistory(history); err != nil {
		t.Fatal(err)
	}
	g := newClaudeFake(t, func(_ int, w http.ResponseWriter, _ *http.Request) {
		claudeReply(w, "end_turn", claudeBlock{text: "Done."})
	})
	if _, err := g.conversation(ConversationConfig{System: "s", Tools: oaTools, History: history}).Continue(ctx, nil); err != nil {
		t.Fatal(err)
	}
	msgs = g.messages(0)
	if kept := claudeContent(t, msgs[1]); len(kept) != 1 || kept[0]["text"] != "(no reply)" {
		t.Fatalf("loaded white space reply: %s", oaJSON(kept))
	}
	if kept := claudeContent(t, msgs[3]); len(kept) != 1 || kept[0]["type"] != "tool_use" {
		t.Fatalf("loaded reply with a call: %s", oaJSON(kept))
	}
}

// A reply cut because the context window ran out is a cut reply, not
// a finished answer, and its unfinished call is not kept.
func TestClaudeContextWindowCutIsACutReply(t *testing.T) {
	f := newClaudeFake(t, func(n int, w http.ResponseWriter, _ *http.Request) {
		if n == 0 {
			claudeReply(w, "model_context_window_exceeded",
				claudeBlock{text: "The van arrived at"}, claudeBlock{id: "t9", name: "get_frames", args: `{"camera":"do`})
			return
		}
		claudeReply(w, "end_turn", claudeBlock{text: "Done."})
	})
	conv := f.conversation(ConversationConfig{System: "s", Tools: oaTools})
	ctx := context.Background()
	turn, err := conv.SendUser(ctx, "look", nil)
	if err != nil || turn.Stop != StopMaxTokens || len(turn.ToolCalls) != 0 || turn.Text != "The van arrived at" {
		t.Fatalf("cut reply: %+v err %v", turn, err)
	}
	if _, err = conv.SendUser(ctx, "go on", nil); err != nil {
		t.Fatal(err)
	}
	if raw := oaJSON(f.messages(1)); strings.Contains(raw, "tool_use") {
		t.Fatalf("a call that was never answered is in the history: %s", raw)
	}
}
