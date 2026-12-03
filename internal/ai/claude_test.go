package ai

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// fakeMessages is a stand-in for the Messages endpoint: it records
// the request body and streams back one text reply.
func fakeMessages(t *testing.T, reply string, got *map[string]any) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, got); err != nil {
			t.Errorf("request body: %v", err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		event := func(name string, data any) {
			b, _ := json.Marshal(data)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, b)
		}
		event("message_start", map[string]any{"type": "message_start", "message": map[string]any{
			"id": "msg_1", "type": "message", "role": "assistant", "model": "claude-haiku-5-5", "content": []any{},
			"usage": map[string]any{"input_tokens": 120, "output_tokens": 1},
		}})
		event("content_block_start", map[string]any{"type": "content_block_start", "index": 0,
			"content_block": map[string]any{"type": "text", "text": ""}})
		event("content_block_delta", map[string]any{"type": "content_block_delta", "index": 0,
			"delta": map[string]any{"type": "text_delta", "text": reply}})
		event("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0})
		event("message_delta", map[string]any{"type": "message_delta",
			"delta": map[string]any{"stop_reason": "end_turn"}, "usage": map[string]any{"output_tokens": 30}})
		event("message_stop", map[string]any{"type": "message_stop"})
	}))
	t.Cleanup(srv.Close)
	return srv
}

// The adapter puts pictures in the user message and asks for a JSON
// reply the way the API takes them. Nothing here leaves the machine.
func TestClaudeSendsImagesAndTheOutputSchema(t *testing.T) {
	var got map[string]any
	srv := fakeMessages(t, `{"score":82,"category":"person","reason":"Someone at the door."}`, &got)
	p, err := NewProvider(ProviderAnthropic, "sk-test", srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	jpg := []byte{0xFF, 0xD8, 0xFF, 0xE0, 1, 2, 3}
	res, err := Structured(context.Background(), p, StructuredRequest{
		Model: "claude-haiku-5-5", System: "You score incidents.", Text: "Score this.", Images: [][]byte{jpg}, Schema: triageLike,
	})
	if err != nil {
		t.Fatal(err)
	}
	if string(res.JSON) != `{"score":82,"category":"person","reason":"Someone at the door."}` {
		t.Fatalf("json %s", res.JSON)
	}
	if res.Usage.InputTokens != 120 || res.Usage.OutputTokens != 30 || res.Model != "claude-haiku-5-5" {
		t.Fatalf("result %+v", res)
	}

	format, _ := got["output_config"].(map[string]any)["format"].(map[string]any)
	if format["type"] != "json_schema" {
		t.Fatalf("output_config: %v", got["output_config"])
	}
	schema, _ := format["schema"].(map[string]any)
	props, _ := schema["properties"].(map[string]any)
	if schema["type"] != "object" || schema["additionalProperties"] != false || len(props) != 3 || len(schema["required"].([]any)) != 3 {
		t.Fatalf("schema sent: %v", schema)
	}
	if _, ok := got["tools"]; ok {
		t.Fatalf("a structured call sent tools: %v", got["tools"])
	}
	if _, ok := got["tool_choice"]; ok {
		t.Fatal("a structured call must not force a tool")
	}
	msgs := got["messages"].([]any)
	content := msgs[0].(map[string]any)["content"].([]any)
	if len(msgs) != 1 || len(content) != 2 {
		t.Fatalf("messages sent: %v", msgs)
	}
	if text := content[0].(map[string]any); text["type"] != "text" || text["text"] != "Score this." {
		t.Fatalf("text block: %v", text)
	}
	img := content[1].(map[string]any)
	src, _ := img["source"].(map[string]any)
	if img["type"] != "image" || src["type"] != "base64" || src["media_type"] != "image/jpeg" ||
		src["data"] != base64.StdEncoding.EncodeToString(jpg) {
		t.Fatalf("image block: %v", img)
	}
}

// A conversation with no output schema sends none, as before.
func TestClaudePlainConversationHasNoOutputFormat(t *testing.T) {
	var got map[string]any
	srv := fakeMessages(t, "Hello.", &got)
	p, _ := NewProvider(ProviderAnthropic, "sk-test", srv.URL)
	conv := p.NewConversation(ConversationConfig{Model: "claude-opus-5-5", System: "s", Effort: "high"})
	turn, err := conv.SendUser(context.Background(), "hi", nil)
	if err != nil || turn.Text != "Hello." || turn.Stop != StopEnd {
		t.Fatalf("turn %+v err %v", turn, err)
	}
	oc, _ := got["output_config"].(map[string]any)
	if oc["effort"] != "high" || oc["format"] != nil {
		t.Fatalf("output_config: %v", oc)
	}
}
