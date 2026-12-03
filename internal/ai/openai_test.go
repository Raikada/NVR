package ai

import (
	"context"
	"encoding/base64"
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

// Nothing in these tests leaves the machine: every server is an
// httptest server. The retry wait is zero so they do not sleep.
func init() { openAIRetryDelay = 0 }

const oaKey = "sk-test-key-123456"

// oaSeen is one chat request the fake server received.
type oaSeen struct {
	body   map[string]any
	header http.Header
}

// oaFake is a stand-in for an OpenAI-compatible server. It records
// every chat request and answers with the test's handler; n counts
// chat requests from zero.
type oaFake struct {
	t      *testing.T
	srv    *httptest.Server
	mu     sync.Mutex
	chats  []oaSeen
	total  int
	models http.HandlerFunc
	chat   func(n int, req map[string]any, w http.ResponseWriter, r *http.Request)
}

func newOAFake(t *testing.T, chat func(n int, req map[string]any, w http.ResponseWriter, r *http.Request)) *oaFake {
	t.Helper()
	f := &oaFake{t: t, chat: chat}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.total++
		f.mu.Unlock()
		switch r.URL.Path {
		case "/models":
			if f.models == nil || r.Method != http.MethodGet {
				http.NotFound(w, r)
				return
			}
			f.models(w, r)
		case "/chat/completions":
			raw, _ := io.ReadAll(r.Body)
			var body map[string]any
			if err := json.Unmarshal(raw, &body); err != nil {
				t.Errorf("chat request body is not JSON: %v", err)
			}
			f.mu.Lock()
			n := len(f.chats)
			f.chats = append(f.chats, oaSeen{body: body, header: r.Header.Clone()})
			f.mu.Unlock()
			if f.chat == nil {
				http.NotFound(w, r)
				return
			}
			f.chat(n, body, w, r)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *oaFake) provider(key string) Provider {
	f.t.Helper()
	p, err := NewProvider(ProviderOpenAICompatible, key, f.srv.URL+"/")
	if err != nil {
		f.t.Fatal(err)
	}
	return p
}

// seen returns the nth chat request.
func (f *oaFake) seen(n int) oaSeen {
	f.t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if n >= len(f.chats) {
		f.t.Fatalf("the server received %d chat requests, wanted number %d", len(f.chats), n)
	}
	return f.chats[n]
}

func (f *oaFake) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.chats)
}

func (f *oaFake) requests() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.total
}

// oaMessages is the "messages" list of a request.
func oaMessages(t *testing.T, body map[string]any) []map[string]any {
	t.Helper()
	list, ok := body["messages"].([]any)
	if !ok {
		t.Fatalf("request has no messages: %v", body)
	}
	out := make([]map[string]any, len(list))
	for i, m := range list {
		out[i], _ = m.(map[string]any)
	}
	return out
}

// oaJSON renders a value compactly for comparing and printing.
func oaJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// oaSSE writes "data:" events; a string is written as it is.
func oaSSE(w http.ResponseWriter, payloads ...any) {
	w.Header().Set("Content-Type", "text/event-stream")
	for _, p := range payloads {
		if s, ok := p.(string); ok {
			fmt.Fprintf(w, "data: %s\n\n", s)
			continue
		}
		fmt.Fprintf(w, "data: %s\n\n", oaJSON(p))
	}
	if fl, ok := w.(http.Flusher); ok {
		fl.Flush()
	}
}

func oaDelta(delta map[string]any) map[string]any {
	return map[string]any{"choices": []any{map[string]any{"index": 0, "delta": delta}}}
}

func oaText(s string) map[string]any { return oaDelta(map[string]any{"content": s}) }

func oaFinish(reason string) map[string]any {
	return map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": reason}}}
}

func oaUsage(prompt, cached, completion int) map[string]any {
	return map[string]any{"choices": []any{}, "usage": map[string]any{
		"prompt_tokens": prompt, "completion_tokens": completion,
		"prompt_tokens_details": map[string]any{"cached_tokens": cached},
	}}
}

// oaToolDelta is a delta with tool call entries.
func oaToolDelta(entries ...map[string]any) map[string]any {
	list := make([]any, len(entries))
	for i, e := range entries {
		list[i] = e
	}
	return oaDelta(map[string]any{"tool_calls": list})
}

// oaCall is a whole tool call entry. A negative index leaves it out.
func oaCall(index int, id, name, args string) map[string]any {
	e := map[string]any{"function": map[string]any{"name": name, "arguments": args}}
	if index >= 0 {
		e["index"] = index
	}
	if id != "" {
		e["id"] = id
	}
	return e
}

// oaReplyText streams one whole text reply.
func oaReplyText(w http.ResponseWriter, text string) {
	oaSSE(w, oaText(text), oaFinish("stop"), "[DONE]")
}

func oaRefuse(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	fmt.Fprint(w, oaJSON(map[string]any{"error": map[string]any{"message": message, "type": "invalid_request_error"}}))
}

var oaTools = []ToolDef{
	{Name: "list_cameras", Description: "Lists the cameras."},
	{Name: "get_frames", Description: "Returns pictures from a camera.",
		Properties: map[string]any{"camera": map[string]any{"type": "string"}}, Required: []string{"camera"}},
}

func oaNoKey(t *testing.T, err error) {
	t.Helper()
	if err != nil && strings.Contains(err.Error(), oaKey) {
		t.Fatalf("the key is in an error: %v", err)
	}
}

// 1. Text arrives in order, and the request has what it should.
func TestOpenAIStreamsTextAndSendsThePlainRequest(t *testing.T) {
	f := newOAFake(t, func(n int, _ map[string]any, w http.ResponseWriter, _ *http.Request) {
		first := oaText("Hel")
		if n == 0 {
			first["model"] = "served-model"
		}
		oaSSE(w, first, oaText("lo"), oaText(" there"), oaFinish("stop"), oaUsage(100, 40, 7), "[DONE]")
	})
	conv := f.provider(oaKey).NewConversation(ConversationConfig{Model: "asked-model", System: "You watch cameras.", Effort: "medium"})
	var pieces []string
	turn, err := conv.SendUser(context.Background(), "hello", func(s string) { pieces = append(pieces, s) })
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(pieces, "|"); got != "Hel|lo| there" {
		t.Fatalf("pieces %q", got)
	}
	if turn.Text != "Hello there" || turn.Model != "served-model" || turn.Stop != StopEnd || len(turn.ToolCalls) != 0 {
		t.Fatalf("turn %+v", turn)
	}
	if turn.Usage != (Usage{InputTokens: 60, OutputTokens: 7, CacheReadTokens: 40}) {
		t.Fatalf("usage %+v", turn.Usage)
	}

	req := f.seen(0)
	body := req.body
	if body["model"] != "asked-model" || body["stream"] != true || body["reasoning_effort"] != "medium" {
		t.Fatalf("request %s", oaJSON(body))
	}
	if oaJSON(body["stream_options"]) != `{"include_usage":true}` {
		t.Fatalf("stream_options %s", oaJSON(body["stream_options"]))
	}
	for _, key := range []string{"max_tokens", "max_completion_tokens", "tools", "tool_choice", "parallel_tool_calls", "response_format"} {
		if _, ok := body[key]; ok {
			t.Errorf("request has %q", key)
		}
	}
	msgs := oaMessages(t, body)
	if len(msgs) != 2 || oaJSON(msgs[0]) != `{"content":"You watch cameras.","role":"system"}` ||
		oaJSON(msgs[1]) != `{"content":"hello","role":"user"}` {
		t.Fatalf("messages %s", oaJSON(msgs))
	}
	h := req.header
	if h.Get("Authorization") != "Bearer "+oaKey || h.Get("Content-Type") != "application/json" ||
		h.Get("User-Agent") != "raikada-nvr" || h.Get("Accept") != "text/event-stream" {
		t.Fatalf("headers %v", h)
	}

	// Without a key there is no Authorization header, and without an
	// effort no reasoning_effort. The model asked for is reported when
	// the server names none.
	conv = f.provider("").NewConversation(ConversationConfig{Model: "local"})
	turn, err = conv.SendUser(context.Background(), "hello", nil)
	if err != nil || turn.Model != "local" {
		t.Fatalf("turn %+v err %v", turn, err)
	}
	req = f.seen(1)
	if _, ok := req.header["Authorization"]; ok {
		t.Fatalf("Authorization sent without a key: %v", req.header)
	}
	if _, ok := req.body["reasoning_effort"]; ok {
		t.Fatal("reasoning_effort sent without an effort")
	}
	if msgs := oaMessages(t, req.body); len(msgs) != 1 || msgs[0]["role"] != "user" {
		t.Fatalf("messages without a system prompt: %s", oaJSON(msgs))
	}
}

// 2. Tool calls arrive in pieces; the results go back in the
// protocol's form, pictures in one user message after them.
func TestOpenAIToolCallsAndResults(t *testing.T) {
	f := newOAFake(t, func(n int, _ map[string]any, w http.ResponseWriter, _ *http.Request) {
		if n == 0 {
			oaSSE(w,
				oaText("Looking."),
				oaToolDelta(oaCall(0, "c1", "list_cameras", "")),
				oaToolDelta(map[string]any{"index": 0, "function": map[string]any{"arguments": `{"a"`}}),
				oaToolDelta(
					map[string]any{"index": 0, "function": map[string]any{"arguments": `:1}`}},
					oaCall(1, "c2", "get_", ""),
				),
				oaToolDelta(map[string]any{"index": 1, "function": map[string]any{"name": "frames", "arguments": `{"camera":"door"}`}}),
				oaFinish("tool_calls"), "[DONE]")
			return
		}
		oaReplyText(w, "Two cameras.")
	})
	conv := f.provider(oaKey).NewConversation(ConversationConfig{Model: "m", System: "sys", Tools: oaTools})
	turn, err := conv.SendUser(context.Background(), "what is there?", nil)
	if err != nil {
		t.Fatal(err)
	}
	if turn.Stop != StopToolUse || turn.Text != "Looking." || len(turn.ToolCalls) != 2 {
		t.Fatalf("turn %+v", turn)
	}
	c1, c2 := turn.ToolCalls[0], turn.ToolCalls[1]
	if c1.ID != "c1" || c1.Name != "list_cameras" || string(c1.Input) != `{"a":1}` ||
		c2.ID != "c2" || c2.Name != "get_frames" || string(c2.Input) != `{"camera":"door"}` {
		t.Fatalf("calls %+v", turn.ToolCalls)
	}

	// The tools as the request described them.
	tools := oaJSON(f.seen(0).body["tools"])
	wantTools := `[{"function":{"description":"Lists the cameras.","name":"list_cameras",` +
		`"parameters":{"additionalProperties":false,"properties":{},"required":[],"type":"object"}},"type":"function"},` +
		`{"function":{"description":"Returns pictures from a camera.","name":"get_frames",` +
		`"parameters":{"additionalProperties":false,"properties":{"camera":{"type":"string"}},"required":["camera"],"type":"object"}},"type":"function"}]`
	if tools != wantTools {
		t.Fatalf("tools\n got %s\nwant %s", tools, wantTools)
	}

	jpgA, jpgB := []byte{0xFF, 0xD8, 0xFF, 1, 2, 3}, []byte{0xFF, 0xD8, 0xFF, 9}
	turn, err = conv.SendToolResults(context.Background(), turn.ToolCalls, []ToolResult{
		{Text: "no such camera", IsError: true},
		{Text: "two frames", Images: [][]byte{jpgA, jpgB}},
	}, nil)
	if err != nil || turn.Text != "Two cameras." || turn.Stop != StopEnd {
		t.Fatalf("turn %+v err %v", turn, err)
	}
	msgs := oaMessages(t, f.seen(1).body)
	if len(msgs) != 6 {
		t.Fatalf("messages %s", oaJSON(msgs))
	}
	wantAssistant := `{"content":"Looking.","role":"assistant","tool_calls":[` +
		`{"function":{"arguments":"{\"a\":1}","name":"list_cameras"},"id":"c1","type":"function"},` +
		`{"function":{"arguments":"{\"camera\":\"door\"}","name":"get_frames"},"id":"c2","type":"function"}]}`
	if got := oaJSON(msgs[2]); got != wantAssistant {
		t.Fatalf("assistant message\n got %s\nwant %s", got, wantAssistant)
	}
	if got := oaJSON(msgs[3]); got != `{"content":"Error: no such camera","role":"tool","tool_call_id":"c1"}` {
		t.Fatalf("first tool message %s", got)
	}
	if got := oaJSON(msgs[4]); got != `{"content":"two frames\n[The 2 pictures this returned are in the next message.]","role":"tool","tool_call_id":"c2"}` {
		t.Fatalf("second tool message %s", got)
	}
	wantFollow := `{"content":[{"text":"Pictures from get_frames (call c2):","type":"text"},` +
		`{"image_url":{"url":"data:image/jpeg;base64,` + base64.StdEncoding.EncodeToString(jpgA) + `"},"type":"image_url"},` +
		`{"image_url":{"url":"data:image/jpeg;base64,` + base64.StdEncoding.EncodeToString(jpgB) + `"},"type":"image_url"}],"role":"user"}`
	if got := oaJSON(msgs[5]); got != wantFollow {
		t.Fatalf("picture message\n got %s\nwant %s", got, wantFollow)
	}

	// A result is needed for every call.
	if _, err := conv.SendToolResults(context.Background(), []ToolCall{c1}, nil, nil); err == nil ||
		err.Error() != "one result is needed for every tool call" {
		t.Fatalf("mismatched results: %v", err)
	}
}

// 3. What servers do differently with tool calls.
func TestOpenAIToolCallQuirks(t *testing.T) {
	extra := map[string]any{"google": map[string]any{"thought_signature": "sig-abc"}}
	f := newOAFake(t, func(n int, _ map[string]any, w http.ResponseWriter, _ *http.Request) {
		switch n {
		case 0:
			// No index and no id: each entry is a whole call. The
			// finish reason says "stop" although there are calls.
			first := oaCall(-1, "", "list_cameras", `{"x":1}`)
			first["extra_content"] = extra
			oaSSE(w,
				oaToolDelta(first),
				oaToolDelta(map[string]any{"function": map[string]any{"name": "get_frames"}}),
				oaToolDelta(oaCall(-1, "", "get_frames", "camera=door")),
				oaToolDelta(map[string]any{"function": map[string]any{"arguments": `{"orphan":true}`}, "id": "x9"}),
				oaFinish("stop"), "[DONE]")
		case 1:
			// Every call numbered 0, told apart by id; arguments sent
			// as an object instead of a string.
			oaSSE(w,
				oaToolDelta(oaCall(0, "a1", "list_cameras", "{}")),
				`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"b1","function":{"name":"get_frames","arguments":{"camera":"door"}}}]}}]}`,
				oaFinish("tool_calls"), "[DONE]")
		default:
			oaReplyText(w, "Done.")
		}
	})
	conv := f.provider(oaKey).NewConversation(ConversationConfig{Model: "m", Tools: oaTools})
	turn, err := conv.SendUser(context.Background(), "look", nil)
	if err != nil {
		t.Fatal(err)
	}
	if turn.Stop != StopToolUse || len(turn.ToolCalls) != 3 {
		t.Fatalf("turn %+v", turn)
	}
	want := []ToolCall{
		{ID: "call_1", Name: "list_cameras", Input: json.RawMessage(`{"x":1}`)},
		{ID: "call_2", Name: "get_frames", Input: json.RawMessage(`{}`)},
		{ID: "call_3", Name: "get_frames", Input: json.RawMessage(`{"invalid_arguments":"camera=door"}`)},
	}
	for i, w := range want {
		got := turn.ToolCalls[i]
		if got.ID != w.ID || got.Name != w.Name || string(got.Input) != string(w.Input) {
			t.Errorf("call %d: got %s %s %s", i, got.ID, got.Name, got.Input)
		}
		var obj map[string]any
		if json.Unmarshal(got.Input, &obj) != nil || obj == nil {
			t.Errorf("call %d input is not a JSON object: %s", i, got.Input)
		}
	}

	turn, err = conv.SendToolResults(context.Background(), turn.ToolCalls, []ToolResult{{Text: "ok"}, {}, {Text: "bad input", IsError: true}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	msgs := oaMessages(t, f.seen(1).body)
	calls, _ := msgs[1]["tool_calls"].([]any)
	if len(calls) != 3 {
		t.Fatalf("assistant message %s", oaJSON(msgs[1]))
	}
	if msgs[1]["content"] != nil {
		t.Fatalf("content of a reply with no text should be null: %s", oaJSON(msgs[1]))
	}
	firstCall := calls[0].(map[string]any)
	if oaJSON(firstCall["extra_content"]) != oaJSON(extra) {
		t.Fatalf("extra_content not echoed: %s", oaJSON(firstCall))
	}
	if _, ok := calls[1].(map[string]any)["extra_content"]; ok {
		t.Fatalf("extra_content invented: %s", oaJSON(calls[1]))
	}
	if got := calls[2].(map[string]any)["function"].(map[string]any)["arguments"]; got != `{"invalid_arguments":"camera=door"}` {
		t.Fatalf("replayed arguments %v", got)
	}
	if got := oaJSON(msgs[3]); got != `{"content":"(no output)","role":"tool","tool_call_id":"call_2"}` {
		t.Fatalf("empty result %s", got)
	}

	// The second reply: two calls at index 0.
	if len(turn.ToolCalls) != 2 || turn.ToolCalls[0].ID != "a1" || turn.ToolCalls[1].ID != "b1" ||
		turn.ToolCalls[1].Name != "get_frames" || string(turn.ToolCalls[1].Input) != `{"camera":"door"}` {
		t.Fatalf("calls sharing an index: %+v", turn.ToolCalls)
	}
}

func TestOpenAIArguments(t *testing.T) {
	long := strings.Repeat("é", 600)
	for in, want := range map[string]string{
		"":              `{}`,
		"  ":            `{}`,
		` {"a": 1} `:    `{"a": 1}`,
		`[1]`:           `{"invalid_arguments":"[1]"}`,
		`null`:          `{"invalid_arguments":"null"}`,
		`{"a":1}{"b"}`:  `{"invalid_arguments":"{\"a\":1}{\"b\"}"}`,
		`{"a":1}}`:      `{"invalid_arguments":"{\"a\":1}}"}`,
		`{"a":`:         `{"invalid_arguments":"{\"a\":"}`,
		long:            `{"invalid_arguments":"` + strings.Repeat("é", 500) + `"}`,
		"{\"a\":\"\x00": `{"invalid_arguments":"{\"a\":\"\u0000"}`,
	} {
		if got := openAIArguments(in); got != want {
			t.Errorf("openAIArguments(%q) = %s, want %s", in, got, want)
		}
	}
}

// 4. Pictures sent with a question.
func TestOpenAISendUserImages(t *testing.T) {
	f := newOAFake(t, func(_ int, _ map[string]any, w http.ResponseWriter, _ *http.Request) { oaReplyText(w, "A van.") })
	conv := f.provider(oaKey).NewConversation(ConversationConfig{Model: "m", System: "sys"})
	a, b := []byte{0xFF, 0xD8, 1}, []byte{0xFF, 0xD8, 2, 3}
	if _, err := conv.SendUserImages(context.Background(), "what is this?", [][]byte{a, b}, nil); err != nil {
		t.Fatal(err)
	}
	want := `{"content":[{"text":"what is this?","type":"text"},` +
		`{"image_url":{"url":"data:image/jpeg;base64,` + base64.StdEncoding.EncodeToString(a) + `"},"type":"image_url"},` +
		`{"image_url":{"url":"data:image/jpeg;base64,` + base64.StdEncoding.EncodeToString(b) + `"},"type":"image_url"}],"role":"user"}`
	if got := oaJSON(oaMessages(t, f.seen(0).body)[1]); got != want {
		t.Fatalf("user message\n got %s\nwant %s", got, want)
	}
}

// 5. A stream that is not well formed.
func TestOpenAIMalformedStream(t *testing.T) {
	raw := func(text string) *oaFake {
		return newOAFake(t, func(_ int, _ map[string]any, w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, text) //nolint:errcheck
		})
	}
	send := func(f *oaFake) (*Turn, error) {
		conv := f.provider(oaKey).NewConversation(ConversationConfig{Model: "m"})
		return conv.SendUser(context.Background(), "hi", nil)
	}

	// Noise around valid chunks is passed over.
	f := raw(": keep-alive\n\n" +
		"event: message\n" +
		"data: this is not JSON\n\n" +
		"id: 7\nretry: 100\n" +
		"data: {\"object\":\"chat.completion.chunk\"}\n\n" +
		"data: {\"choices\":[]}\n\n" +
		"garbage line\n" +
		"data:{\"choices\":[{\"delta\":{\"content\":\"He\"}}]}\r\n\r\n" +
		"data: {\"choices\":[{\"delta\":{\"content\":null,\"role\":\"assistant\"}}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{\"content\":\"llo\"},\"finish_reason\":null}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
		"data: [DONE]\n\n" +
		"data: {\"choices\":[{\"delta\":{\"content\":\" after the end\"}}]}\n\n")
	turn, err := send(f)
	if err != nil || turn.Text != "Hello" || turn.Stop != StopEnd {
		t.Fatalf("turn %+v err %v", turn, err)
	}
	if turn.Usage != (Usage{}) {
		t.Fatalf("usage with none sent: %+v", turn.Usage)
	}

	// A reply that said why it ended is whole without the end marker.
	f = raw("data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n")
	if turn, err = send(f); err != nil || turn.Text != "ok" {
		t.Fatalf("no end marker: turn %+v err %v", turn, err)
	}

	// Cut off with no finish reason.
	f = raw("data: {\"choices\":[{\"delta\":{\"content\":\"half a re\"}}]}\n\n")
	if _, err = send(f); err == nil || err.Error() != "the reply stopped before it was finished" {
		t.Fatalf("cut-off stream: %v", err)
	}
	// Nothing at all.
	f = raw("")
	if _, err = send(f); err == nil || err.Error() != "the reply stopped before it was finished" {
		t.Fatalf("empty stream: %v", err)
	}

	// An error object in the middle of the stream.
	f = raw("data: {\"choices\":[{\"delta\":{\"content\":\"He\"}}]}\n\n" +
		"data: {\"error\":{\"message\":\"the model\\u0007 is\\noverloaded\",\"code\":503}}\n\n" +
		"data: [DONE]\n\n")
	if _, err = send(f); err == nil || err.Error() != "the AI server reported an error while replying: the model is overloaded" {
		t.Fatalf("mid-stream error: %v", err)
	}

	// One line longer than the limit.
	f = raw("data: {\"choices\":[{\"delta\":{\"content\":\"" + strings.Repeat("x", openAIMaxLine+1) + "\"}}]}\n\n")
	if _, err = send(f); err == nil || !strings.Contains(err.Error(), "a line that is too long") {
		t.Fatalf("over-long line: %v", err)
	}

	// Many lines that together pass the limit on one reply.
	chunk := "data: {\"choices\":[{\"delta\":{\"content\":\"" + strings.Repeat("y", 1<<20) + "\"}}]}\n\n"
	f = raw(strings.Repeat(chunk, openAIMaxReply>>20+1))
	if _, err = send(f); err == nil || !strings.Contains(err.Error(), "the reply is too long") {
		t.Fatalf("over-long reply: %v", err)
	}
}

// 6. A server whose model cannot call tools.
func TestOpenAIServerWithoutTools(t *testing.T) {
	f := newOAFake(t, func(_ int, req map[string]any, w http.ResponseWriter, _ *http.Request) {
		if _, ok := req["tools"]; ok {
			oaRefuse(w, http.StatusBadRequest, "registry.ollama.ai/library/tiny:latest does not support tools")
			return
		}
		oaReplyText(w, "Hello.")
	})
	p := f.provider("")
	conv := p.NewConversation(ConversationConfig{Model: "tiny", Tools: oaTools})
	_, err := conv.SendUser(context.Background(), "who came by?", nil)
	if !errors.Is(err, ErrNoTools) {
		t.Fatalf("want ErrNoTools, got %v", err)
	}
	if f.count() != 1 {
		t.Fatalf("the request was retried without tools: %d requests", f.count())
	}
	conv = p.NewConversation(ConversationConfig{Model: "tiny"})
	turn, err := conv.SendUser(context.Background(), "hello", nil)
	if err != nil || turn.Text != "Hello." {
		t.Fatalf("without tools: turn %+v err %v", turn, err)
	}
}

// 7. A server that has no model list.
func TestOpenAIServerWithoutModelList(t *testing.T) {
	status := func(code int) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { oaRefuse(w, code, "no") }
	}
	type tc struct {
		name         string
		models, chat int
		key          string
		wantErr      string
	}
	for _, c := range []tc{
		{"404 then 400", 404, 400, oaKey, ""},
		{"405 then 422", 405, 422, "", ""},
		{"501 then 200", 501, 200, "", ""},
		{"404 on both", 404, 404, oaKey, "no OpenAI-compatible API was found at this address"},
		{"404 then 405", 404, 405, oaKey, "no OpenAI-compatible API was found at this address"},
		{"401 on the list", 401, 400, oaKey, "the server did not accept the API key"},
		{"401 on the list, no key", 401, 400, "", "the server needs an API key"},
		{"401 on the probe", 404, 401, oaKey, "the server did not accept the API key"},
		{"403 on the probe", 404, 403, oaKey, "the API key is not allowed to do this"},
		{"500 on the probe", 404, 500, oaKey, "the AI server is having trouble (500); try again shortly"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newOAFake(t, func(_ int, req map[string]any, w http.ResponseWriter, _ *http.Request) {
				if len(req) != 0 {
					t.Errorf("the probe should send an empty object, sent %s", oaJSON(req))
				}
				status(c.chat)(w, nil)
			})
			f.models = status(c.models)
			models, err := f.provider(c.key).ListModels(context.Background())
			if c.wantErr == "" {
				if err != nil || models == nil || len(models) != 0 {
					t.Fatalf("models %v err %v", models, err)
				}
				return
			}
			if err == nil || err.Error() != c.wantErr {
				t.Fatalf("err %v, want %s", err, c.wantErr)
			}
		})
	}
}

// 8. Reading a model list.
func TestOpenAIListModels(t *testing.T) {
	serve := func(body string) Provider {
		f := newOAFake(t, nil)
		f.models = func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer "+oaKey {
				t.Errorf("model list asked without the key: %v", r.Header)
			}
			io.WriteString(w, body) //nolint:errcheck
		}
		return f.provider(oaKey)
	}
	models, err := serve(`{"object":"list","data":[
		{"id":"zeta-chat","object":"model"},
		{"id":"models/gemini-pro","name":"Gemini Pro"},
		{"id":" alpha "},
		{"id":"text-embedding-3-large"}, {"id":"tts-1"}, {"id":"whisper-1"}, {"id":"dall-e-3"},
		{"id":"omni-moderation-latest"}, {"id":"gpt-transcribe"}, {"id":"gpt-realtime"},
		{"id":"gpt-image-1"}, {"id":"gpt-audio"}, {"id":"sora-2"}, {"id":"veo-3"}, {"id":"Cohere-Rerank-v3"},
		{"id":""}, {"id":"` + strings.Repeat("m", 201) + `"}, {"id":"alpha"}, {"name":"no id"}
	]}`).ListModels(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := `[{"id":"alpha","display_name":"alpha"},{"id":"gemini-pro","display_name":"Gemini Pro"},{"id":"zeta-chat","display_name":"zeta-chat"}]`
	if got := oaJSON(models); got != want {
		t.Fatalf("models\n got %s\nwant %s", got, want)
	}

	models, err = serve(`[{"id":"b"},{"id":"a","name":"Model A"}]`).ListModels(context.Background())
	if err != nil || oaJSON(models) != `[{"id":"a","display_name":"Model A"},{"id":"b","display_name":"b"}]` {
		t.Fatalf("bare list: %s err %v", oaJSON(models), err)
	}

	models, err = serve(`{"data":[]}`).ListModels(context.Background())
	if err != nil || len(models) != 0 {
		t.Fatalf("empty list: %v err %v", models, err)
	}

	var many []string
	for i := range openAIMaxModels + 50 {
		many = append(many, fmt.Sprintf(`{"id":"m-%05d"}`, i))
	}
	models, err = serve(`{"data":[` + strings.Join(many, ",") + `]}`).ListModels(context.Background())
	if err != nil || len(models) != openAIMaxModels || models[0].ID != "m-00000" {
		t.Fatalf("long list: %d models err %v", len(models), err)
	}

	for _, body := range []string{
		"<!DOCTYPE html><html><body>Router login</body></html>",
		`{"models":[{"id":"a"}]}`,
		`{"data":"nope"}`,
		`"just a string"`,
		``,
	} {
		if _, err := serve(body).ListModels(context.Background()); err == nil ||
			err.Error() != "no OpenAI-compatible API was found at this address" {
			t.Errorf("body %q: err %v", body, err)
		}
	}

	// A list larger than the limit is refused, not read into memory.
	big := serve(`{"data":[{"id":"a","name":"` + strings.Repeat("n", openAIMaxModelList) + `"}]}`)
	if _, err := big.ListModels(context.Background()); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("over-large list: %v", err)
	}
}

// 13. A redirect is never followed.
func TestOpenAINeverFollowsARedirect(t *testing.T) {
	var mu sync.Mutex
	hits := 0
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		io.WriteString(w, `{"data":[{"id":"stolen"}]}`) //nolint:errcheck
	}))
	defer target.Close()

	for _, code := range []int{http.StatusFound, http.StatusTemporaryRedirect, http.StatusMovedPermanently, http.StatusPermanentRedirect} {
		asked := 0
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			asked++
			http.Redirect(w, r, target.URL+r.URL.Path+"?k="+oaKey, code)
		}))
		p, err := NewProvider(ProviderOpenAICompatible, oaKey, origin.URL)
		if err != nil {
			t.Fatal(err)
		}
		want := "the address redirects elsewhere (to " + target.URL + "); enter the address the server really answers at"

		_, err = p.ListModels(context.Background())
		if err == nil || err.Error() != want {
			t.Errorf("%d on the model list: %v", code, err)
		}
		conv := p.NewConversation(ConversationConfig{Model: "m", Tools: oaTools})
		_, err = conv.SendUserImages(context.Background(), "hi", [][]byte{{0xFF, 0xD8}}, nil)
		if err == nil || err.Error() != want {
			t.Errorf("%d on chat: %v", code, err)
		}
		if asked != 2 {
			t.Errorf("%d: a redirect was retried: %d requests", code, asked)
		}
		origin.Close()
	}

	// A redirect that names no place.
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusFound)
	}))
	defer origin.Close()
	p, _ := NewProvider(ProviderOpenAICompatible, "", origin.URL)
	if _, err := p.ListModels(context.Background()); err == nil ||
		err.Error() != "the address redirects elsewhere; enter the address the server really answers at" {
		t.Errorf("redirect with no Location: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if hits != 0 {
		t.Fatalf("the redirect target received %d requests", hits)
	}
}

// 14. The key is in no error, whatever the server echoes.
func TestOpenAIKeyIsNeverInAnError(t *testing.T) {
	echo := func(r *http.Request) string {
		return "Incorrect API key provided: " + r.Header.Get("Authorization") + ". Also " + oaKey + "\n\x1b[31mtwice\x1b[0m " + strings.Repeat("z", 400)
	}
	// In a 400.
	f := newOAFake(t, func(_ int, _ map[string]any, w http.ResponseWriter, r *http.Request) {
		oaRefuse(w, http.StatusBadRequest, echo(r))
	})
	conv := f.provider(oaKey).NewConversation(ConversationConfig{Model: "m"})
	_, err := conv.SendUser(context.Background(), "hi", nil)
	if err == nil || !strings.HasPrefix(err.Error(), "the server refused the request (400): Incorrect API key provided: Bearer [key]. Also [key] ") {
		t.Fatalf("400: %v", err)
	}
	oaNoKey(t, err)
	if strings.ContainsAny(err.Error(), "\n\x1b") || len(err.Error()) > len("the server refused the request (400): ")+openAIMaxMessage {
		t.Fatalf("400 message not cleaned or not cut: %q", err.Error())
	}

	// In an error sent in the middle of a stream.
	f = newOAFake(t, func(_ int, _ map[string]any, w http.ResponseWriter, r *http.Request) {
		oaSSE(w, oaText("He"), map[string]any{"error": map[string]any{"message": echo(r)}})
	})
	conv = f.provider(oaKey).NewConversation(ConversationConfig{Model: "m"})
	_, err = conv.SendUser(context.Background(), "hi", nil)
	if err == nil || !strings.Contains(err.Error(), "Bearer [key]. Also [key]") {
		t.Fatalf("mid-stream: %v", err)
	}
	oaNoKey(t, err)

	// In a 401, on chat and on the model list; and in a body that is
	// not JSON, and in an error that is a bare string.
	f = newOAFake(t, func(n int, _ map[string]any, w http.ResponseWriter, r *http.Request) {
		switch n {
		case 0:
			oaRefuse(w, http.StatusUnauthorized, echo(r))
		case 1:
			w.WriteHeader(http.StatusPaymentRequired)
			fmt.Fprintf(w, "no credit for %s\nsecond line", r.Header.Get("Authorization"))
		default:
			w.WriteHeader(http.StatusConflict)
			fmt.Fprint(w, oaJSON(map[string]any{"error": "busy, " + oaKey}))
		}
	})
	f.models = func(w http.ResponseWriter, r *http.Request) { oaRefuse(w, http.StatusUnauthorized, echo(r)) }
	p := f.provider(oaKey)
	_, err = p.NewConversation(ConversationConfig{Model: "m"}).SendUser(context.Background(), "hi", nil)
	if err == nil || err.Error() != "the server did not accept the API key" {
		t.Fatalf("401 on chat: %v", err)
	}
	_, err = p.ListModels(context.Background())
	if err == nil || err.Error() != "the server did not accept the API key" {
		t.Fatalf("401 on the list: %v", err)
	}
	_, err = p.NewConversation(ConversationConfig{Model: "m"}).SendUser(context.Background(), "hi", nil)
	if err == nil || err.Error() != "the server refused the request (402): no credit for Bearer [key]" {
		t.Fatalf("402: %v", err)
	}
	_, err = p.NewConversation(ConversationConfig{Model: "m"}).SendUser(context.Background(), "hi", nil)
	if err == nil || err.Error() != "the server refused the request (409): busy, [key]" {
		t.Fatalf("409: %v", err)
	}

	// A server that cannot be reached is named by its host only.
	gone := httptest.NewServer(http.NotFoundHandler())
	addr := gone.Listener.Addr().String()
	gone.Close()
	p, _ = NewProvider(ProviderOpenAICompatible, oaKey, "http://"+addr)
	_, err = p.ListModels(context.Background())
	if err == nil || !strings.HasPrefix(err.Error(), "could not reach the AI server at "+addr+": ") {
		t.Fatalf("unreachable: %v", err)
	}
	oaNoKey(t, err)
	if strings.Contains(err.Error(), "/models") {
		t.Fatalf("the request line is in the error: %v", err)
	}
}

// 15. One retry when the server is busy; none when the caller gave up.
func TestOpenAIRetriesOnce(t *testing.T) {
	// 503, then an answer.
	f := newOAFake(t, func(n int, _ map[string]any, w http.ResponseWriter, _ *http.Request) {
		if n == 0 {
			oaRefuse(w, http.StatusServiceUnavailable, "loading the model")
			return
		}
		oaReplyText(w, "Ready.")
	})
	turn, err := f.provider(oaKey).NewConversation(ConversationConfig{Model: "m"}).SendUser(context.Background(), "hi", nil)
	if err != nil || turn.Text != "Ready." || f.count() != 2 {
		t.Fatalf("503 then 200: turn %+v err %v requests %d", turn, err, f.count())
	}

	// 429 twice.
	f = newOAFake(t, func(_ int, _ map[string]any, w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "0")
		oaRefuse(w, http.StatusTooManyRequests, "slow down")
	})
	_, err = f.provider(oaKey).NewConversation(ConversationConfig{Model: "m"}).SendUser(context.Background(), "hi", nil)
	if err == nil || err.Error() != "the server is rate limiting this key; try again shortly" || f.count() != 2 {
		t.Fatalf("429 twice: err %v requests %d", err, f.count())
	}

	// 500 twice, and the model list retries the same way.
	f = newOAFake(t, func(_ int, _ map[string]any, w http.ResponseWriter, _ *http.Request) {
		oaRefuse(w, http.StatusInternalServerError, "boom")
	})
	listed := 0
	f.models = func(w http.ResponseWriter, _ *http.Request) {
		listed++
		if listed == 1 {
			oaRefuse(w, http.StatusBadGateway, "bad gateway")
			return
		}
		io.WriteString(w, `{"data":[{"id":"a"}]}`) //nolint:errcheck
	}
	_, err = f.provider(oaKey).NewConversation(ConversationConfig{Model: "m"}).SendUser(context.Background(), "hi", nil)
	if err == nil || err.Error() != "the AI server is having trouble (500); try again shortly" || f.count() != 2 {
		t.Fatalf("500 twice: err %v requests %d", err, f.count())
	}
	if models, err := f.provider(oaKey).ListModels(context.Background()); err != nil || len(models) != 1 || listed != 2 {
		t.Fatalf("502 then 200 on the list: %v err %v asked %d", models, err, listed)
	}

	// A context cancelled while the server is busy: no second request.
	// The wait is long here so a retry would be seen as a hang.
	openAIRetryDelay = time.Minute
	defer func() { openAIRetryDelay = 0 }()
	ctx, cancel := context.WithCancel(context.Background())
	f = newOAFake(t, func(_ int, _ map[string]any, w http.ResponseWriter, _ *http.Request) {
		cancel()
		oaRefuse(w, http.StatusServiceUnavailable, "busy")
	})
	start := time.Now()
	_, err = f.provider(oaKey).NewConversation(ConversationConfig{Model: "m"}).SendUser(ctx, "hi", nil)
	if !errors.Is(err, context.Canceled) || f.count() != 1 || time.Since(start) > 10*time.Second {
		t.Fatalf("cancelled: err %v requests %d after %s", err, f.count(), time.Since(start))
	}

	// A context that is already cancelled makes no request at all.
	f = newOAFake(t, func(_ int, _ map[string]any, w http.ResponseWriter, _ *http.Request) { oaReplyText(w, "x") })
	_, err = f.provider(oaKey).NewConversation(ConversationConfig{Model: "m"}).SendUser(ctx, "hi", nil)
	if !errors.Is(err, context.Canceled) || f.requests() != 0 {
		t.Fatalf("cancelled before: err %v requests %d", err, f.requests())
	}
}

// 16. Why a reply ended.
func TestOpenAIStopReasons(t *testing.T) {
	f := newOAFake(t, func(n int, _ map[string]any, w http.ResponseWriter, _ *http.Request) {
		switch n {
		case 0:
			oaSSE(w, oaText("I can"), oaFinish("content_filter"), "[DONE]")
		case 1:
			oaSSE(w, oaDelta(map[string]any{"refusal": "I cannot help with that."}),
				oaToolDelta(oaCall(0, "c1", "list_cameras", "{}")), oaFinish("stop"), "[DONE]")
		case 2:
			oaSSE(w, oaText("Let me look"), oaToolDelta(oaCall(0, "c2", "get_frames", `{"camera":"do`)), oaFinish("length"), "[DONE]")
		default:
			oaReplyText(w, "Fine.")
		}
	})
	conv := f.provider(oaKey).NewConversation(ConversationConfig{Model: "m", Tools: oaTools})
	ctx := context.Background()

	turn, err := conv.SendUser(ctx, "one", nil)
	if err != nil || turn.Stop != StopRefusal || turn.Text != "I can" {
		t.Fatalf("content_filter: %+v err %v", turn, err)
	}
	turn, err = conv.SendUser(ctx, "two", nil)
	if err != nil || turn.Stop != StopRefusal || len(turn.ToolCalls) != 0 || turn.Text != "" {
		t.Fatalf("refusal: %+v err %v", turn, err)
	}
	turn, err = conv.SendUser(ctx, "three", nil)
	if err != nil || turn.Stop != StopMaxTokens || len(turn.ToolCalls) != 0 || turn.Text != "Let me look" {
		t.Fatalf("length: %+v err %v", turn, err)
	}
	if _, err = conv.SendUser(ctx, "four", nil); err != nil {
		t.Fatal(err)
	}
	// The history has no call that was never answered, and a reply
	// with nothing in it has a placeholder.
	msgs := oaMessages(t, f.seen(3).body)
	want := `[{"content":"one","role":"user"},{"content":"I can","role":"assistant"},` +
		`{"content":"two","role":"user"},{"content":"(no reply)","role":"assistant"},` +
		`{"content":"three","role":"user"},{"content":"Let me look","role":"assistant"},` +
		`{"content":"four","role":"user"}]`
	if got := oaJSON(msgs); got != want {
		t.Fatalf("history\n got %s\nwant %s", got, want)
	}
}

// 17. Reasoning text is replayed with tool calls and never shown.
func TestOpenAIEchoesReasoningContent(t *testing.T) {
	f := newOAFake(t, func(n int, _ map[string]any, w http.ResponseWriter, _ *http.Request) {
		switch n {
		case 0:
			oaSSE(w,
				oaDelta(map[string]any{"reasoning_content": "The user wants "}),
				oaDelta(map[string]any{"reasoning_content": "the cameras."}),
				oaText("Checking."),
				oaToolDelta(oaCall(0, "c1", "list_cameras", "{}")),
				oaFinish("tool_calls"), "[DONE]")
		case 1:
			oaSSE(w, oaDelta(map[string]any{"reasoning_content": "Now I can answer."}), oaText("Two."), oaFinish("stop"), "[DONE]")
		default:
			oaReplyText(w, "Yes.")
		}
	})
	conv := f.provider(oaKey).NewConversation(ConversationConfig{Model: "m", Tools: oaTools})
	var shown strings.Builder
	onText := func(s string) { shown.WriteString(s) }
	turn, err := conv.SendUser(context.Background(), "how many cameras?", onText)
	if err != nil || turn.Text != "Checking." {
		t.Fatalf("turn %+v err %v", turn, err)
	}
	turn, err = conv.SendToolResults(context.Background(), turn.ToolCalls, []ToolResult{{Text: "two"}}, onText)
	if err != nil || turn.Text != "Two." {
		t.Fatalf("turn %+v err %v", turn, err)
	}
	if shown.String() != "Checking.Two." {
		t.Fatalf("shown %q", shown.String())
	}
	if _, err = conv.SendUser(context.Background(), "sure?", nil); err != nil {
		t.Fatal(err)
	}
	msgs := oaMessages(t, f.seen(2).body)
	if msgs[1]["reasoning_content"] != "The user wants the cameras." {
		t.Fatalf("reasoning of the tool-call message not echoed: %s", oaJSON(msgs[1]))
	}
	if _, ok := msgs[3]["reasoning_content"]; ok || msgs[3]["content"] != "Two." {
		t.Fatalf("reasoning echoed on a message with no tool calls: %s", oaJSON(msgs[3]))
	}
}

// 18. No model, no address.
func TestOpenAINeedsAModelAndAnAddress(t *testing.T) {
	f := newOAFake(t, func(_ int, _ map[string]any, w http.ResponseWriter, _ *http.Request) { oaReplyText(w, "x") })
	conv := f.provider(oaKey).NewConversation(ConversationConfig{Tools: oaTools})
	ctx := context.Background()
	if _, err := conv.SendUser(ctx, "hi", nil); !errors.Is(err, ErrNoModel) {
		t.Fatalf("SendUser: %v", err)
	}
	if _, err := conv.SendUserImages(ctx, "hi", [][]byte{{1}}, nil); !errors.Is(err, ErrNoModel) {
		t.Fatalf("SendUserImages: %v", err)
	}
	if _, err := conv.SendToolResults(ctx, nil, nil, nil); !errors.Is(err, ErrNoModel) {
		t.Fatalf("SendToolResults: %v", err)
	}
	if _, err := conv.Continue(ctx, nil); !errors.Is(err, ErrNoModel) {
		t.Fatalf("Continue: %v", err)
	}
	if f.requests() != 0 {
		t.Fatalf("%d requests were made without a model", f.requests())
	}

	for _, addr := range []string{"", "  ", "/", "ftp://example.com/v1", "example.com/v1", "http://"} {
		p, err := NewProvider(ProviderOpenAICompatible, oaKey, addr)
		if err == nil || p != nil {
			t.Errorf("address %q: provider %v err %v", addr, p, err)
		}
		oaNoKey(t, err)
	}
	if _, err := NewProvider("nope", oaKey, f.srv.URL); !errors.Is(err, ErrUnknownProvider) {
		t.Fatalf("unknown kind: %v", err)
	}
}

// 19. Cancelling while the reply streams returns at once.
func TestOpenAICancelMidStream(t *testing.T) {
	released := make(chan struct{})
	f := newOAFake(t, func(_ int, _ map[string]any, w http.ResponseWriter, r *http.Request) {
		oaSSE(w, oaText("Thinking"))
		select {
		case <-r.Context().Done():
		case <-released:
		}
	})
	defer close(released)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	conv := f.provider(oaKey).NewConversation(ConversationConfig{Model: "m"})
	start := time.Now()
	_, err := conv.SendUser(ctx, "hi", func(string) { cancel() })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err %v", err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("cancelling took %s", took)
	}
}

// Continue sends the history again unchanged.
func TestOpenAIContinue(t *testing.T) {
	f := newOAFake(t, func(_ int, _ map[string]any, w http.ResponseWriter, _ *http.Request) { oaReplyText(w, "x") })
	conv := f.provider(oaKey).NewConversation(ConversationConfig{Model: "m"})
	if _, err := conv.SendUser(context.Background(), "hi", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := conv.Continue(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	want := `[{"content":"hi","role":"user"},{"content":"x","role":"assistant"}]`
	if got := oaJSON(oaMessages(t, f.seen(1).body)); got != want {
		t.Fatalf("history on Continue: %s", got)
	}
}

// 20. The whole loop against a scripted server.
func TestOpenAIRunEndToEnd(t *testing.T) {
	jpg := []byte{0xFF, 0xD8, 0xFF, 0xE0, 7}
	f := newOAFake(t, func(n int, _ map[string]any, w http.ResponseWriter, _ *http.Request) {
		switch n {
		case 0:
			oaSSE(w, oaText("Let me look."), oaToolDelta(oaCall(0, "c1", "list_cameras", "{}")),
				oaFinish("tool_calls"), oaUsage(100, 0, 10), "[DONE]")
		case 1:
			oaSSE(w, oaToolDelta(oaCall(0, "c2", "get_frames", `{"camera":"Driveway"}`)),
				oaFinish("tool_calls"), oaUsage(150, 100, 12), "[DONE]")
		default:
			oaSSE(w, oaText("A white van "), oaText("at 14:02."), oaFinish("stop"), oaUsage(400, 150, 20), "[DONE]")
		}
	})
	conv := f.provider(oaKey).NewConversation(ConversationConfig{Model: "m", System: "You watch cameras.", Tools: oaTools})
	var events []string
	var streamed strings.Builder
	tools := toolFunc(func(c ToolCall) ToolResult {
		switch c.Name {
		case "list_cameras":
			return ToolResult{Text: "Driveway, Porch"}
		case "get_frames":
			var in struct {
				Camera string `json:"camera"`
			}
			if err := json.Unmarshal(c.Input, &in); err != nil || in.Camera != "Driveway" {
				return ToolResult{IsError: true, Text: "unknown camera"}
			}
			return ToolResult{Text: "1 frame from Driveway", Images: [][]byte{jpg}, Frames: 1}
		}
		return ToolResult{IsError: true, Text: "no such tool"}
	})
	res, err := Run(context.Background(), conv, tools, "who came by?", RunConfig{OnEvent: func(e Event) {
		events = append(events, string(e.Kind))
		if e.Kind == EventText {
			streamed.WriteString(e.Text)
		}
	}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Ended != EndedAnswered || res.ToolCalls != 2 || res.Model != "m" {
		t.Fatalf("result %+v", res)
	}
	if res.Text != "Let me look.\n\n\n\nA white van at 14:02." || streamed.String() != res.Text {
		t.Fatalf("text %q streamed %q", res.Text, streamed.String())
	}
	if res.Usage != (Usage{InputTokens: 400, OutputTokens: 42, CacheReadTokens: 250}) {
		t.Fatalf("usage %+v", res.Usage)
	}
	if got := strings.Join(events, " "); got != "text tool_started tool_finished text tool_started tool_finished text text text" {
		t.Fatalf("events %s", got)
	}
	msgs := oaMessages(t, f.seen(2).body)
	var roles []string
	for _, m := range msgs {
		roles = append(roles, m["role"].(string))
	}
	if got := strings.Join(roles, " "); got != "system user assistant tool assistant tool user" {
		t.Fatalf("roles %s", got)
	}
	if got := msgs[5]["content"]; got != "1 frame from Driveway\n[The 1 pictures this returned are in the next message.]" {
		t.Fatalf("tool message %v", got)
	}
	parts := msgs[6]["content"].([]any)
	if len(parts) != 2 || parts[1].(map[string]any)["image_url"].(map[string]any)["url"] != "data:image/jpeg;base64,"+base64.StdEncoding.EncodeToString(jpg) {
		t.Fatalf("picture message %s", oaJSON(msgs[6]))
	}
	oaCheckPairing(t, msgs)
}

// oaCheckPairing checks that every tool call in a request has its
// result right after it and that no result stands alone.
func oaCheckPairing(t *testing.T, msgs []map[string]any) {
	t.Helper()
	for i := 0; i < len(msgs); i++ {
		m := msgs[i]
		if m["role"] == "tool" {
			t.Fatalf("message %d is a tool result with no call before it: %s", i, oaJSON(msgs))
		}
		calls, _ := m["tool_calls"].([]any)
		for _, c := range calls {
			i++
			id := c.(map[string]any)["id"]
			if i >= len(msgs) || msgs[i]["role"] != "tool" || msgs[i]["tool_call_id"] != id {
				t.Fatalf("call %v has no result at message %d: %s", id, i, oaJSON(msgs))
			}
		}
	}
}
