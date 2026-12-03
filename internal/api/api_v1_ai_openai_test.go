package api //nolint:revive

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/ai"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/frames/framestest"
)

// These tests run the real OpenAI-compatible adapter against servers
// made here with httptest, through the recorder's own endpoints.
// Nothing leaves the test process.

// chatServerKey is the key the made-up servers accept.
const chatServerKey = "sk-e2e-other-key-7788"

// chatMsg is one message of a chat completions request.
type chatMsg struct {
	Role      string          `json:"role"`
	Content   json.RawMessage `json:"content"`
	ToolCalls []struct {
		ID       string `json:"id"`
		Type     string `json:"type"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	} `json:"tool_calls"`
	ToolCallID string `json:"tool_call_id"`
}

// chatPart is one part of a message whose content is a list.
type chatPart struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	ImageURL struct {
		URL string `json:"url"`
	} `json:"image_url"`
}

// text is the message's text: the string, or the text parts joined.
func (m chatMsg) text() string {
	var s string
	if json.Unmarshal(m.Content, &s) == nil {
		return s
	}
	var out []string
	for _, p := range m.parts() {
		if p.Type == "text" {
			out = append(out, p.Text)
		}
	}
	return strings.Join(out, "\n")
}

func (m chatMsg) parts() []chatPart {
	var parts []chatPart
	_ = json.Unmarshal(m.Content, &parts)
	return parts
}

// pictures are the message's pictures, decoded.
func (m chatMsg) pictures(t *testing.T) [][]byte {
	t.Helper()
	var out [][]byte
	for _, p := range m.parts() {
		if p.Type != "image_url" {
			continue
		}
		const prefix = "data:image/jpeg;base64,"
		require.True(t, strings.HasPrefix(p.ImageURL.URL, prefix), "a picture is sent as a JPEG data address")
		b, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(p.ImageURL.URL, prefix))
		require.NoError(t, err)
		out = append(out, b)
	}
	return out
}

// chatBody is a chat completions request as the servers read it.
type chatBody struct {
	Model    string    `json:"model"`
	Messages []chatMsg `json:"messages"`
	Stream   bool      `json:"stream"`
	Tools    []struct {
		Type     string `json:"type"`
		Function struct {
			Name       string         `json:"name"`
			Parameters map[string]any `json:"parameters"`
		} `json:"function"`
	} `json:"tools"`
	ReasoningEffort string `json:"reasoning_effort"`
	ResponseFormat  *struct {
		Type string `json:"type"`
	} `json:"response_format"`
}

// toolMessages are the request's tool results, in order.
func (b chatBody) toolMessages() []chatMsg {
	var out []chatMsg
	for _, m := range b.Messages {
		if m.Role == "tool" {
			out = append(out, m)
		}
	}
	return out
}

// chatCall is a tool call the made-up model asks for.
type chatCall struct{ id, name, args string }

// chatReply is what the made-up model answers to one request.
type chatReply struct {
	// refuse, when set, is the message of a 400 sent instead of a reply.
	refuse string
	text   string
	calls  []chatCall
}

// chatHit is one request a server received.
type chatHit struct {
	method, path, auth string
}

// chatServer is a server that speaks chat completions under /v1.
type chatServer struct {
	srv *httptest.Server
	// key is the key it accepts; empty accepts anything.
	key string
	// models is its model list; nil means it has no /v1/models.
	models []string
	// refuseSchema makes it refuse response_format json_schema, as
	// servers that only know json_object do.
	refuseSchema bool
	// reply decides the answer from the request.
	reply func(chatBody) chatReply

	mu    sync.Mutex
	hits  []chatHit
	chats []chatBody
}

func newChatServer(t *testing.T, s *chatServer) *chatServer {
	t.Helper()
	s.srv = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *chatServer) refuseWith(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": msg, "type": "invalid_request_error"}})
}

func (s *chatServer) serve(w http.ResponseWriter, r *http.Request) {
	auth := r.Header.Get("Authorization")
	s.mu.Lock()
	s.hits = append(s.hits, chatHit{method: r.Method, path: r.URL.Path, auth: auth})
	s.mu.Unlock()
	if s.key != "" && auth != "Bearer "+s.key {
		s.refuseWith(w, http.StatusUnauthorized, "Incorrect API key provided.")
		return
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/v1/models" && s.models != nil:
		list := []map[string]any{}
		for _, id := range s.models {
			list = append(list, map[string]any{"id": id, "object": "model"})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": list})
	case r.Method == http.MethodPost && r.URL.Path == "/v1/chat/completions":
		s.chat(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (s *chatServer) chat(w http.ResponseWriter, r *http.Request) {
	var body chatBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Model == "" || len(body.Messages) == 0 {
		s.refuseWith(w, http.StatusBadRequest, "you must provide a model parameter")
		return
	}
	s.mu.Lock()
	s.chats = append(s.chats, body)
	s.mu.Unlock()
	if s.refuseSchema && body.ResponseFormat != nil && body.ResponseFormat.Type == "json_schema" {
		s.refuseWith(w, http.StatusBadRequest, "Invalid parameter: 'response_format' of type 'json_schema' is not supported with this model.")
		return
	}
	rep := s.reply(body)
	if rep.refuse != "" {
		s.refuseWith(w, http.StatusBadRequest, rep.refuse)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	flusher, _ := w.(http.Flusher)
	send := func(v any) {
		b, _ := json.Marshal(v)
		fmt.Fprintf(w, "data: %s\n\n", b)
		if flusher != nil {
			flusher.Flush()
		}
	}
	delta := func(d map[string]any, finish any) map[string]any {
		return map[string]any{
			"id": "chatcmpl-1", "object": "chat.completion.chunk", "model": body.Model,
			"choices": []map[string]any{{"index": 0, "delta": d, "finish_reason": finish}},
		}
	}
	fmt.Fprint(w, ": keep-alive\n\n")
	send(delta(map[string]any{"role": "assistant", "content": ""}, nil))
	// The text and the arguments arrive in pieces, as they do from a
	// real server.
	if rep.text != "" {
		half := len(rep.text) / 2
		send(delta(map[string]any{"content": rep.text[:half]}, nil))
		send(delta(map[string]any{"content": rep.text[half:]}, nil))
	}
	for i, c := range rep.calls {
		half := len(c.args) / 2
		send(delta(map[string]any{"tool_calls": []map[string]any{{
			"index": i, "id": c.id, "type": "function",
			"function": map[string]any{"name": c.name, "arguments": c.args[:half]},
		}}}, nil))
		send(delta(map[string]any{"tool_calls": []map[string]any{{
			"index": i, "function": map[string]any{"arguments": c.args[half:]},
		}}}, nil))
	}
	finish := "stop"
	if len(rep.calls) > 0 {
		finish = "tool_calls"
	}
	send(delta(map[string]any{}, finish))
	send(map[string]any{
		"id": "chatcmpl-1", "object": "chat.completion.chunk", "model": body.Model, "choices": []any{},
		"usage": map[string]any{
			"prompt_tokens": 100, "completion_tokens": 10, "total_tokens": 110,
			"prompt_tokens_details": map[string]any{"cached_tokens": 20},
		},
	})
	fmt.Fprint(w, "data: [DONE]\n\n")
}

func (s *chatServer) seenHits() []chatHit {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]chatHit(nil), s.hits...)
}

func (s *chatServer) seenChats() []chatBody {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]chatBody(nil), s.chats...)
}

// openAIEnv is the AI test environment with the real adapter behind
// the seam for OpenAI-compatible connections. A Claude connection
// still gets the fake provider, so no test here can reach Anthropic.
// It keeps every response body it was given, to look for keys in.
type openAIEnv struct {
	*aiTestEnv
	bodies []string
}

func newOpenAIEnv(t *testing.T) *openAIEnv {
	t.Helper()
	env := &openAIEnv{aiTestEnv: newAITestEnv(t)}
	old := newAIProvider
	newAIProvider = func(kind ai.ProviderKind, key, baseURL string) (ai.Provider, error) {
		if kind == ai.ProviderOpenAICompatible {
			return ai.NewProvider(kind, key, baseURL)
		}
		return old(kind, key, baseURL)
	}
	t.Cleanup(func() { newAIProvider = old })
	return env
}

func (e *openAIEnv) call(t *testing.T, method, path string, body any) (*http.Response, []byte) {
	t.Helper()
	res, b := e.do(t, method, path, body)
	e.bodies = append(e.bodies, string(b))
	return res, b
}

// ask posts a chat message and reads the stream's events.
func (e *openAIEnv) ask(t *testing.T, req defs.AIChatRequest) (int, []defs.AIChatEvent, string) {
	t.Helper()
	res, body := e.call(t, http.MethodPost, "/v1/ai/chat", req)
	if res.StatusCode != http.StatusOK {
		return res.StatusCode, nil, string(body)
	}
	var events []defs.AIChatEvent
	sc := bufio.NewScanner(bytes.NewReader(body))
	sc.Buffer(make([]byte, 0, 1<<20), 8<<20)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var ev defs.AIChatEvent
		require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev))
		events = append(events, ev)
	}
	return res.StatusCode, events, string(body)
}

// connect adds a connection and returns it.
func (e *openAIEnv) connect(t *testing.T, req defs.AIConnectionCreate) defs.AIConnection {
	t.Helper()
	res, body := e.call(t, http.MethodPost, "/v1/ai/connections", req)
	require.Equal(t, http.StatusCreated, res.StatusCode, string(body))
	var conn defs.AIConnection
	require.NoError(t, json.Unmarshal(body, &conn))
	return conn
}

func (e *openAIEnv) patchAssistant(t *testing.T, upd defs.ExtensionUpdate) defs.Extension {
	t.Helper()
	res, body := e.call(t, http.MethodPatch, "/v1/extensions/"+aiExtensionID, upd)
	require.Equal(t, http.StatusOK, res.StatusCode, string(body))
	var ext defs.Extension
	require.NoError(t, json.Unmarshal(body, &ext))
	return ext
}

// requireNoKey checks that no key is in anything the recorder gave
// back or wrote to the audit log.
func (e *openAIEnv) requireNoKey(t *testing.T, keys ...string) {
	t.Helper()
	FlushViewAudit()
	entries, err := auditEntriesBetween(time.Time{}, time.Time{})
	require.NoError(t, err)
	require.NotEmpty(t, entries)
	require.NotEmpty(t, e.bodies)
	for _, key := range keys {
		for _, b := range e.bodies {
			require.NotContains(t, b, key, "a key was sent back in a response")
		}
		for _, entry := range entries {
			b, err := json.Marshal(entry)
			require.NoError(t, err)
			require.NotContains(t, string(b), key, "a key is in audit entry %s", entry.Action)
		}
	}
}

func TestAIOpenAIChatWithToolsAndPictures(t *testing.T) {
	env := newOpenAIEnv(t)
	start := time.Date(2026, 12, 1, 14, 0, 0, 0, time.Local)
	require.NoError(t, os.MkdirAll(filepath.Join(env.dir, "cam1"), 0o755))
	framestest.WriteSegment(t, filepath.Join(env.dir, "cam1", "2026-12-01_14-00-00-000000.mp4"), 50, true)
	cam := cameraIDFromPathName("cam1")
	rfc := func(sec float64) string {
		return start.Add(time.Duration(sec * float64(time.Second))).Format(time.RFC3339Nano)
	}
	framesArgs, err := json.Marshal(map[string]any{"camera": cam, "from": rfc(1), "to": rfc(2), "every": 0.5})
	require.NoError(t, err)

	const structuredReply = `{"score":82,"category":"person","reason":"Someone at the door."}`
	server := newChatServer(t, &chatServer{
		key:          chatServerKey,
		models:       []string{"zeta-2", "text-embedding-9", "vision-1"},
		refuseSchema: true,
	})
	server.reply = func(b chatBody) chatReply {
		switch {
		case b.ResponseFormat != nil:
			// A structured call: the object, wrapped the way small
			// models like to wrap it.
			return chatReply{text: "```json\n" + structuredReply + "\n```"}
		case b.Model == "zeta-2":
			// A server that repeats the key it was sent in its error.
			return chatReply{refuse: "Bad request made with key " + chatServerKey}
		}
		switch len(b.toolMessages()) {
		case 0:
			return chatReply{text: "Let me check the cameras.", calls: []chatCall{{"call_list", "list_cameras", "{}"}}}
		case 1:
			return chatReply{calls: []chatCall{{"call_frames", "get_frames", string(framesArgs)}}}
		default:
			return chatReply{text: "Nobody was there."}
		}
	}

	// A wrong key is refused by the server, and nothing is stored.
	res, body := env.call(t, http.MethodPost, "/v1/ai/connections", defs.AIConnectionCreate{
		Provider: "other", APIKey: "sk-e2e-wrong-key-0000", BaseURL: server.srv.URL,
	})
	require.Equal(t, http.StatusBadRequest, res.StatusCode, string(body))
	require.Contains(t, string(body), "the key was not saved: the server did not accept the API key")
	require.NotContains(t, string(body), "sk-e2e-wrong-key-0000")

	// The address is the bare server: the recorder adds /v1.
	conn := env.connect(t, defs.AIConnectionCreate{Provider: "other", APIKey: chatServerKey, BaseURL: server.srv.URL})
	require.Equal(t, "other", conn.Provider)
	require.Equal(t, server.srv.URL+"/v1", conn.BaseURL)
	require.Equal(t, strings.TrimPrefix(server.srv.URL, "http://"), conn.Name)
	require.True(t, conn.Local)
	require.Equal(t, "7788", conn.KeyLast4)
	// The first model the server lists that can chat.
	require.Equal(t, "vision-1", conn.DefaultModel)
	row, err := env.api.Store.AIConnections.Get(context.Background(), conn.ID)
	require.NoError(t, err)
	require.NotContains(t, string(row.KeyCiphertext), chatServerKey)

	res, body = env.call(t, http.MethodGet, "/v1/ai/connections/"+conn.ID+"/models", nil)
	require.Equal(t, http.StatusOK, res.StatusCode, string(body))
	var models defs.AIModelList
	require.NoError(t, json.Unmarshal(body, &models))
	require.Len(t, models.Items, 2, "the embedding model is not offered")

	on := true
	ext := env.patchAssistant(t, defs.ExtensionUpdate{Enabled: &on})
	require.Equal(t, defs.ExtensionStateRunning, ext.Status.State)

	code, events, raw := env.ask(t, defs.AIChatRequest{Message: "anyone at 2pm?"})
	require.Equal(t, http.StatusOK, code, raw)
	require.Equal(t, defs.AIChatEventSession, events[0].Type)
	sessionID := events[0].SessionID
	require.NotEmpty(t, sessionID)
	last := events[len(events)-1]
	require.Equal(t, defs.AIChatEventDone, last.Type)
	require.Equal(t, "answered", last.Ended)
	var text strings.Builder
	started := map[string]string{}
	finished := map[string]*defs.AIChatTool{}
	for _, e := range events {
		require.NotEqual(t, defs.AIChatEventError, e.Type, e.Message)
		switch {
		case e.Type == defs.AIChatEventText:
			text.WriteString(e.Text)
		case e.Type == defs.AIChatEventTool && e.Tool.State == "started":
			started[e.Tool.ID] = e.Tool.Name
		case e.Type == defs.AIChatEventTool && e.Tool.State == "finished":
			finished[e.Tool.ID] = e.Tool
		}
	}
	// The loop puts a paragraph break after each round of tools, so the
	// silent second round leaves one too.
	require.Equal(t, "Let me check the cameras.\n\n\n\nNobody was there.", text.String())
	require.Equal(t, map[string]string{"call_list": "list_cameras", "call_frames": "get_frames"}, started)
	require.Len(t, finished, 2)
	require.False(t, finished["call_list"].Failed, finished["call_list"].Summary)
	require.Contains(t, finished["call_list"].Summary, "Listed 0 cameras")
	require.False(t, finished["call_frames"].Failed, finished["call_frames"].Summary)
	require.Contains(t, finished["call_frames"].Summary, "Looked at 2 frames")

	// What the server was sent: only /v1 paths, always with the key.
	for _, h := range server.seenHits() {
		require.True(t, strings.HasPrefix(h.path, "/v1/"), h.path)
	}
	chats := server.seenChats()
	require.Len(t, chats, 3)
	for _, h := range server.seenHits()[1:] {
		require.Equal(t, "Bearer "+chatServerKey, h.auth)
	}
	first := chats[0]
	require.Equal(t, "vision-1", first.Model)
	require.True(t, first.Stream)
	require.Equal(t, "high", first.ReasoningEffort)
	require.Nil(t, first.ResponseFormat)
	names := map[string]bool{}
	for _, tool := range first.Tools {
		require.Equal(t, "function", tool.Type)
		require.Equal(t, "object", tool.Function.Parameters["type"])
		require.IsType(t, map[string]any{}, tool.Function.Parameters["properties"])
		require.IsType(t, []any{}, tool.Function.Parameters["required"])
		names[tool.Function.Name] = true
	}
	require.Len(t, first.Tools, len(aiToolDefs(env.role)))
	require.True(t, names["list_cameras"] && names["get_frames"] && names["search_audit"])
	require.Len(t, first.Messages, 2)
	require.Equal(t, "system", first.Messages[0].Role)
	require.Equal(t, aiSystemPrompt, first.Messages[0].text())
	require.Equal(t, "user", first.Messages[1].Role)
	require.True(t, strings.HasPrefix(first.Messages[1].text(), "[Current time: "))
	require.True(t, strings.HasSuffix(first.Messages[1].text(), "anyone at 2pm?"))

	// The last request carries the whole exchange: each call, its
	// result as a tool message, and the pictures in a message after.
	msgs := chats[2].Messages
	var roles []string
	for _, m := range msgs {
		roles = append(roles, m.Role)
	}
	require.Equal(t, []string{"system", "user", "assistant", "tool", "assistant", "tool", "user"}, roles)
	require.Len(t, msgs[2].ToolCalls, 1)
	require.Equal(t, "call_list", msgs[2].ToolCalls[0].ID)
	require.Equal(t, "list_cameras", msgs[2].ToolCalls[0].Function.Name)
	require.Equal(t, "Let me check the cameras.", msgs[2].text())
	require.Equal(t, "call_list", msgs[3].ToolCallID)
	require.Contains(t, msgs[3].text(), `"cameras"`)
	require.Len(t, msgs[4].ToolCalls, 1)
	require.Equal(t, "get_frames", msgs[4].ToolCalls[0].Function.Name)
	require.JSONEq(t, string(framesArgs), msgs[4].ToolCalls[0].Function.Arguments)
	require.Equal(t, "call_frames", msgs[5].ToolCallID)
	require.Contains(t, msgs[5].text(), "[The 2 pictures this returned are in the next message.]")
	require.NotContains(t, string(msgs[5].Content), "base64")
	require.Equal(t, "Pictures from get_frames (call call_frames):", msgs[6].text())
	pictures := msgs[6].pictures(t)
	require.Len(t, pictures, 2)
	for _, p := range pictures {
		img := decodeJPEGToRGBA(t, p)
		require.Equal(t, framestest.Width, img.Bounds().Dx())
	}

	acts := auditActions(t)
	require.Len(t, acts[auditActionAIConnectionAdded], 1)
	require.Equal(t, "other", acts[auditActionAIConnectionAdded][0].Attributes["provider"])
	require.Len(t, acts[auditActionAISessionStarted], 1)
	require.Equal(t, "other", acts[auditActionAISessionStarted][0].Attributes["provider"])
	require.Len(t, acts[auditActionAIToolCalled], 2)
	for _, e := range acts[auditActionAIToolCalled] {
		require.Equal(t, defs.AuditActorKindAI, e.ActorKind)
		require.Equal(t, "copilot:vision-1", e.ActorID)
		require.Equal(t, "user-1", e.Attributes["on_behalf_of"])
		require.Equal(t, sessionID, e.CorrelationID)
		require.Equal(t, defs.AuditOutcomeSuccess, e.Outcome)
	}
	require.Equal(t, "2", acts[auditActionAIToolCalled][1].Attributes["frame_count"])

	// Choosing another model closes the conversation's session with
	// the provider, and the entry that ends it has the tokens the
	// server's stream reported: three requests of 100 in (20 of them
	// cached) and 10 out. The conversation itself goes on with the new
	// model.
	env.patchAssistant(t, defs.ExtensionUpdate{Settings: map[string]any{"model": "zeta-2"}})
	code, _, _ = env.ask(t, defs.AIChatRequest{SessionID: sessionID, Message: "thanks"})
	require.Equal(t, http.StatusOK, code)
	ended := auditActions(t)[auditActionAISessionEnded]
	require.Len(t, ended, 1)
	require.Equal(t, sessionID, ended[0].ResourceID)
	require.Equal(t, "model_changed", ended[0].Attributes["reason"])
	require.Equal(t, "300", ended[0].Attributes["input_tokens"])
	require.Equal(t, "30", ended[0].Attributes["output_tokens"])
	require.NotContains(t, ended[0].Attributes, "cost_usd")

	// A structured call, as triage and smart notifications make it,
	// through the same connection. The server refuses json_schema, so
	// the adapter steps down to json_object and still returns a checked
	// object.
	jpg := pictures[0]
	schema := ai.OutputSchema{
		Properties: map[string]any{
			"score":    map[string]any{"type": "integer"},
			"category": map[string]any{"type": "string", "enum": []string{"person", "other"}},
			"reason":   map[string]any{"type": "string"},
		},
		Required: []string{"score", "category", "reason"},
	}
	before := len(server.seenChats())
	got, err := env.api.runAIStructured(context.Background(), aiStructuredSpec{
		Task: "triage", Model: "vision-1", System: "You score incidents.", Text: "Score this.",
		Images: [][]byte{jpg}, Schema: schema, OnBehalfOf: "auto", CorrelationID: "corr-e2e-triage",
		ExtraAudit: map[string]string{"incident": "inc-1"},
	})
	require.NoError(t, err)
	require.JSONEq(t, structuredReply, string(got.JSON))
	require.Equal(t, "triage:vision-1", got.ActorID)
	require.Equal(t, "vision-1", got.Model)
	require.Equal(t, ai.Usage{InputTokens: 80, CacheReadTokens: 20, OutputTokens: 10}, got.Usage)
	structured := server.seenChats()[before:]
	require.Len(t, structured, 2)
	require.Equal(t, "json_schema", structured[0].ResponseFormat.Type)
	require.Equal(t, "json_object", structured[1].ResponseFormat.Type)
	for _, b := range structured {
		require.Equal(t, "vision-1", b.Model)
		require.Empty(t, b.Tools)
		require.Len(t, b.Messages, 2)
		system := b.Messages[0].text()
		require.True(t, strings.HasPrefix(system, "You score incidents.\n\n"), system)
		require.Contains(t, system, "JSON Schema")
		require.Contains(t, system, `"category"`)
		require.Equal(t, "Score this.", b.Messages[1].text())
		require.Equal(t, [][]byte{jpg}, b.Messages[1].pictures(t))
	}
	var triageStarted, triageEnded []defs.AuditLogEntry
	for action, list := range auditActions(t) {
		for _, e := range list {
			if e.CorrelationID != "corr-e2e-triage" {
				continue
			}
			switch action {
			case auditActionAISessionStarted:
				triageStarted = append(triageStarted, e)
			case auditActionAISessionEnded:
				triageEnded = append(triageEnded, e)
			}
		}
	}
	require.Len(t, triageStarted, 1)
	require.Equal(t, "triage:vision-1", triageStarted[0].ActorID)
	require.Equal(t, got.SessionID, triageStarted[0].ResourceID)
	require.Equal(t, "other", triageStarted[0].Attributes["provider"])
	require.Equal(t, "triage", triageStarted[0].Attributes["task"])
	require.Equal(t, "inc-1", triageStarted[0].Attributes["incident"])
	require.Len(t, triageEnded, 1)
	require.Equal(t, "done", triageEnded[0].Attributes["reason"])
	require.Equal(t, "100", triageEnded[0].Attributes["input_tokens"])
	require.Equal(t, "10", triageEnded[0].Attributes["output_tokens"])

	// A server that repeats the key in its error: the person is told
	// what the server said, without the key.
	code, events, raw = env.ask(t, defs.AIChatRequest{Message: "and now?"})
	require.Equal(t, http.StatusOK, code, raw)
	last = events[len(events)-1]
	require.Equal(t, defs.AIChatEventError, last.Type)
	require.Contains(t, last.Message, "the server refused the request (400): Bad request made with key [key]")

	env.requireNoKey(t, chatServerKey, "sk-e2e-wrong-key-0000")
}

func TestAIOpenAIServerWithNoModelList(t *testing.T) {
	env := newOpenAIEnv(t)
	server := newChatServer(t, &chatServer{key: chatServerKey})
	server.reply = func(chatBody) chatReply { return chatReply{text: "Hello from here."} }

	// The server has no /models, but answers at chat completions: it
	// is connected, with no model known.
	conn := env.connect(t, defs.AIConnectionCreate{Provider: "other", APIKey: chatServerKey, BaseURL: server.srv.URL + "/v1/"})
	require.Equal(t, server.srv.URL+"/v1", conn.BaseURL)
	require.Empty(t, conn.DefaultModel)
	require.Equal(t, []chatHit{
		{http.MethodGet, "/v1/models", "Bearer " + chatServerKey},
		{http.MethodPost, "/v1/chat/completions", "Bearer " + chatServerKey},
	}, server.seenHits())
	require.Empty(t, server.seenChats(), "the check asks no model anything")

	res, body := env.call(t, http.MethodGet, "/v1/ai/connections/"+conn.ID+"/models", nil)
	require.Equal(t, http.StatusOK, res.StatusCode, string(body))
	var models defs.AIModelList
	require.NoError(t, json.Unmarshal(body, &models))
	require.Empty(t, models.Items)

	on := true
	ext := env.patchAssistant(t, defs.ExtensionUpdate{Enabled: &on})
	require.Equal(t, defs.ExtensionStateNeedsSetup, ext.Status.State)
	require.Equal(t, "Choose a model below. This server did not say which models it has.", ext.Status.Detail)

	code, _, msg := env.ask(t, defs.AIChatRequest{Message: "hello"})
	require.Equal(t, http.StatusConflict, code)
	require.Contains(t, msg, "No model is chosen for the assistant. Choose one in Assistant, Settings.")
	require.Empty(t, server.seenChats())

	ext = env.patchAssistant(t, defs.ExtensionUpdate{Settings: map[string]any{"model": "local-1"}})
	require.Equal(t, defs.ExtensionStateRunning, ext.Status.State)
	code, events, raw := env.ask(t, defs.AIChatRequest{Message: "hello"})
	require.Equal(t, http.StatusOK, code, raw)
	last := events[len(events)-1]
	require.Equal(t, defs.AIChatEventDone, last.Type, last.Message)
	require.Equal(t, "answered", last.Ended)
	var text strings.Builder
	for _, e := range events {
		if e.Type == defs.AIChatEventText {
			text.WriteString(e.Text)
		}
	}
	require.Equal(t, "Hello from here.", text.String())
	chats := server.seenChats()
	require.Len(t, chats, 1)
	require.Equal(t, "local-1", chats[0].Model)
	acts := auditActions(t)
	require.Len(t, acts[auditActionAISessionStarted], 1)
	require.Equal(t, "copilot:local-1", acts[auditActionAISessionStarted][0].ActorID)

	// Back to Claude: the connection is removed, and a model chosen
	// for this server is not sent to the next provider.
	res, body = env.call(t, http.MethodDelete, "/v1/ai/connections/"+conn.ID, nil)
	require.Equal(t, http.StatusNoContent, res.StatusCode, string(body))
	claude := env.connect(t, defs.AIConnectionCreate{Provider: "anthropic", APIKey: env.provider.goodKey})
	require.Equal(t, ai.ProviderAnthropic, env.provider.kind)
	require.Equal(t, "claude-opus-5-5", claude.DefaultModel)
	_, settings, err := env.api.aiAssistantSettings(context.Background())
	require.NoError(t, err)
	require.Equal(t, "claude-opus-5-5", settings.Model)
	require.Empty(t, settings.ConnectionID)
	res, body = env.call(t, http.MethodGet, "/v1/extensions/"+aiExtensionID, nil)
	require.Equal(t, http.StatusOK, res.StatusCode, string(body))
	var card defs.Extension
	require.NoError(t, json.Unmarshal(body, &card))
	require.NotContains(t, card.Settings, "model")
	require.NotContains(t, card.Settings, "connection_id")
	require.Equal(t, defs.ExtensionStateRunning, card.Status.State)

	env.provider.script = func(int, []ai.ToolResult) ai.Turn { return ai.Turn{Text: "Hello.", Stop: ai.StopEnd} }
	hits := len(server.seenHits())
	code, events, raw = env.ask(t, defs.AIChatRequest{Message: "hello again"})
	require.Equal(t, http.StatusOK, code, raw)
	require.Equal(t, defs.AIChatEventDone, events[len(events)-1].Type)
	require.Equal(t, "claude-opus-5-5", env.provider.cfg.Model)
	require.Len(t, server.seenHits(), hits, "the removed server is not asked again")
	var claudeSessions int
	for _, e := range auditActions(t)[auditActionAISessionStarted] {
		if e.Attributes["provider"] == "anthropic" {
			claudeSessions++
			require.Equal(t, "copilot:claude-opus-5-5", e.ActorID)
		}
	}
	require.Equal(t, 1, claudeSessions)

	env.requireNoKey(t, chatServerKey, env.provider.goodKey)
}

func TestAIOpenAIRedirectIsNotFollowed(t *testing.T) {
	env := newOpenAIEnv(t)
	// Where the redirect points: a working server, which must hear
	// nothing, with or without the key.
	target := newChatServer(t, &chatServer{models: []string{"vision-1"}})
	target.reply = func(chatBody) chatReply { return chatReply{text: "You should not be here."} }
	var redirected int
	var mu sync.Mutex
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		redirected++
		mu.Unlock()
		http.Redirect(w, r, target.srv.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(redirector.Close)

	for _, key := range []string{chatServerKey, ""} {
		res, body := env.call(t, http.MethodPost, "/v1/ai/connections", defs.AIConnectionCreate{
			Provider: "other", APIKey: key, BaseURL: redirector.URL,
		})
		require.Equal(t, http.StatusBadRequest, res.StatusCode, string(body))
		want := "not connected: "
		if key != "" {
			want = "the key was not saved: "
		}
		require.Contains(t, string(body), want+"the address redirects elsewhere (to "+target.srv.URL+")")
	}
	mu.Lock()
	require.Equal(t, 2, redirected, "one request per attempt, and no second try")
	mu.Unlock()
	require.Empty(t, target.seenHits(), "nothing is sent to where a redirect points")

	list, err := env.api.Store.AIConnections.List(context.Background())
	require.NoError(t, err)
	require.Empty(t, list)
	res, body := env.call(t, http.MethodGet, "/v1/ai/connections", nil)
	require.Equal(t, http.StatusOK, res.StatusCode)
	var conns defs.AIConnectionList
	require.NoError(t, json.Unmarshal(body, &conns))
	require.Empty(t, conns.Items)
	require.Empty(t, auditActions(t)[auditActionAIConnectionAdded])

	for _, b := range env.bodies {
		require.NotContains(t, b, chatServerKey)
	}
}
