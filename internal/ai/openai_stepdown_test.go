package ai

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
)

// oaFormat is the response_format type of a request, "" when absent.
func oaFormat(body map[string]any) string {
	rf, _ := body["response_format"].(map[string]any)
	typ, _ := rf["type"].(string)
	return typ
}

const oaGoodScore = `{"score":82,"category":"person","reason":"Someone at the door."}`

// 9. Structured replies: the strict form.
func TestOpenAIStructuredWithJSONSchema(t *testing.T) {
	f := newOAFake(t, func(_ int, _ map[string]any, w http.ResponseWriter, _ *http.Request) {
		oaSSE(w, oaText(oaGoodScore), oaFinish("stop"), oaUsage(120, 0, 30), "[DONE]")
	})
	p := f.provider(oaKey)
	res, err := Structured(context.Background(), p, StructuredRequest{
		Model: "m", System: "You score incidents.", Text: "Score this.", Images: [][]byte{{0xFF, 0xD8, 1}}, Schema: triageLike,
	})
	if err != nil {
		t.Fatal(err)
	}
	if string(res.JSON) != oaGoodScore || res.Usage.InputTokens != 120 || res.Usage.OutputTokens != 30 || res.Model != "m" {
		t.Fatalf("result %s %+v", res.JSON, res)
	}
	body := f.seen(0).body
	schema := `{"additionalProperties":false,"properties":{"category":{"enum":["person","other"],"type":"string"},` +
		`"reason":{"type":"string"},"score":{"type":"integer"}},"required":["score","category","reason"],"type":"object"}`
	wantFormat := `{"json_schema":{"name":"reply","schema":` + schema + `,"strict":true},"type":"json_schema"}`
	if got := oaJSON(body["response_format"]); got != wantFormat {
		t.Fatalf("response_format\n got %s\nwant %s", got, wantFormat)
	}
	msgs := oaMessages(t, body)
	wantSystem := "You score incidents.\n\nReply with one JSON object and nothing else: no explanation, no code fence. " +
		"It must match this JSON Schema:\n" + schema
	if msgs[0]["role"] != "system" || msgs[0]["content"] != wantSystem {
		t.Fatalf("system message\n got %v\nwant %s", msgs[0]["content"], wantSystem)
	}
	if _, ok := body["tools"]; ok {
		t.Fatal("a structured request has tools")
	}
	if parts, ok := msgs[1]["content"].([]any); !ok || len(parts) != 2 {
		t.Fatalf("user message %s", oaJSON(msgs[1]))
	}

	// Not strict when a property is optional, or is a list or an object.
	for name, schema := range map[string]OutputSchema{
		"optional": {Properties: map[string]any{"a": map[string]any{"type": "string"}, "b": map[string]any{"type": "string"}}, Required: []string{"a"}},
		"list":     {Properties: map[string]any{"a": map[string]any{"type": "array", "items": map[string]any{"type": "string"}}}, Required: []string{"a"}},
		"object":   {Properties: map[string]any{"a": map[string]any{"type": "object"}}, Required: []string{"a"}},
	} {
		conv := p.NewConversation(ConversationConfig{Model: "m", Output: &schema})
		if _, err := conv.SendUser(context.Background(), "go", nil); err != nil {
			t.Fatal(err)
		}
		body := f.seen(f.count() - 1).body
		rf := body["response_format"].(map[string]any)["json_schema"].(map[string]any)
		if rf["strict"] != false {
			t.Errorf("%s: strict is %v", name, rf["strict"])
		}
		// With no system prompt of its own the instruction stands alone.
		if sys, _ := oaMessages(t, body)[0]["content"].(string); !strings.HasPrefix(sys, "Reply with one JSON object") {
			t.Errorf("%s: system message %q", name, sys)
		}
	}
}

// 9. A server that refuses json_schema but takes json_object, and one
// that takes neither and wraps its reply.
func TestOpenAIStructuredStepsDown(t *testing.T) {
	// takes says which forms the server accepts.
	server := func(reply string, takes ...string) *oaFake {
		return newOAFake(t, func(_ int, req map[string]any, w http.ResponseWriter, _ *http.Request) {
			form := oaFormat(req)
			ok := form == ""
			for _, f := range takes {
				ok = ok || f == form
			}
			if !ok {
				oaRefuse(w, http.StatusBadRequest, "Invalid parameter: 'response_format' of type '"+form+"' is not supported with this model.")
				return
			}
			oaReplyText(w, reply)
		})
	}

	f := server(oaGoodScore, "json_object")
	conv := f.provider(oaKey).NewConversation(ConversationConfig{Model: "m", System: "sys", Output: &triageLike})
	turn, err := conv.SendUser(context.Background(), "score", nil)
	if err != nil || turn.Text != oaGoodScore {
		t.Fatalf("turn %+v err %v", turn, err)
	}
	// The form that worked is remembered for the next turn.
	if _, err = conv.SendUser(context.Background(), "again", nil); err != nil {
		t.Fatal(err)
	}
	var forms []string
	for i := range f.count() {
		forms = append(forms, oaFormat(f.seen(i).body))
	}
	if got := strings.Join(forms, ","); got != "json_schema,json_object,json_object" {
		t.Fatalf("forms tried: %s", got)
	}
	if got := oaJSON(f.seen(1).body["response_format"]); got != `{"type":"json_object"}` {
		t.Fatalf("json_object form: %s", got)
	}
	// The schema is in the system message in every form.
	for i := range f.count() {
		if sys, _ := oaMessages(t, f.seen(i).body)[0]["content"].(string); !strings.Contains(sys, `"required":["score","category","reason"]`) {
			t.Fatalf("request %d has no schema in its system message: %q", i, sys)
		}
	}

	// Neither form; the reply is inside a code fence with prose around.
	wrapped := "Sure! Here is the score:\n\n```json\n" + oaGoodScore + "\n```\n\nLet me know if you need {anything} else."
	f = server(wrapped)
	res, err := Structured(context.Background(), f.provider(oaKey), StructuredRequest{Model: "m", System: "sys", Text: "score", Schema: triageLike})
	if err != nil || string(res.JSON) != oaGoodScore {
		t.Fatalf("wrapped reply: %s err %v", res.JSON, err)
	}
	forms = nil
	for i := range f.count() {
		forms = append(forms, oaFormat(f.seen(i).body))
	}
	if got := strings.Join(forms, ","); got != "json_schema,json_object," {
		t.Fatalf("forms tried: %q", got)
	}
}

func TestOpenAICleanJSON(t *testing.T) {
	obj := `{"a":"x } \" {","b":{"c":[1,2]}}`
	for in, want := range map[string]string{
		obj:                                obj,
		"  \n" + obj + "\n ":               obj,
		"```json\n" + obj + "\n```":        obj,
		"```\n" + obj + "\n```\n":          obj,
		"Here you go: " + obj + " Thanks.": obj,
		obj + "\nHope that helps":          obj,
		"<think>hm</think>\n```json\n" + obj + "\n```\nDone {x}": obj,
		"no object here":      "no object here",
		`{"a": "never closed`: `{"a": "never closed`,
		"":                    "",
		"```json":             "```json",
	} {
		if got := openAICleanJSON(in); got != want {
			t.Errorf("openAICleanJSON(%q) = %q, want %q", in, got, want)
		}
	}
}

// 9. A reply that is not the object asked for is asked for once more.
func TestOpenAIStructuredAsksAgainOnce(t *testing.T) {
	missing := `{"score":82,"category":"person"}`
	f := newOAFake(t, func(n int, _ map[string]any, w http.ResponseWriter, _ *http.Request) {
		if n == 0 {
			oaSSE(w, oaText(missing), oaFinish("stop"), oaUsage(100, 20, 10), "[DONE]")
			return
		}
		oaSSE(w, oaText("```\n"+oaGoodScore+"\n```"), oaFinish("stop"), oaUsage(130, 100, 12), "[DONE]")
	})
	res, err := Structured(context.Background(), f.provider(oaKey), StructuredRequest{Model: "m", System: "sys", Text: "score", Schema: triageLike})
	if err != nil || string(res.JSON) != oaGoodScore {
		t.Fatalf("result %s err %v", res.JSON, err)
	}
	if res.Usage != (Usage{InputTokens: 110, OutputTokens: 22, CacheReadTokens: 120}) {
		t.Fatalf("usage of both requests: %+v", res.Usage)
	}
	if f.count() != 2 {
		t.Fatalf("%d requests", f.count())
	}
	msgs := oaMessages(t, f.seen(1).body)
	want := `[{"content":"score","role":"user"},{"content":"{\"score\":82,\"category\":\"person\"}","role":"assistant"},` +
		`{"content":"That reply could not be used: the reply has no \"reason\". Reply again with only the JSON object.","role":"user"}]`
	if got := oaJSON(msgs[1:]); got != want {
		t.Fatalf("second request\n got %s\nwant %s", got, want)
	}

	// Two bad replies: asked twice, never a third time, and the value
	// is not repaired.
	f = newOAFake(t, func(_ int, _ map[string]any, w http.ResponseWriter, _ *http.Request) {
		oaSSE(w, oaText(`{"score":"high","category":"person","reason":"r"}`), oaFinish("stop"), oaUsage(10, 0, 5), "[DONE]")
	})
	res, err = Structured(context.Background(), f.provider(oaKey), StructuredRequest{Model: "m", Text: "score", Schema: triageLike})
	if err == nil || !strings.Contains(err.Error(), `"score" in the reply is not of type integer`) {
		t.Fatalf("two bad replies: err %v", err)
	}
	if res.JSON != nil || f.count() != 2 || res.Usage.InputTokens != 20 {
		t.Fatalf("two bad replies: json %s requests %d usage %+v", res.JSON, f.count(), res.Usage)
	}
}

// 10. Optional fields a server refuses are dropped and stay dropped.
func TestOpenAIDropsWhatTheServerRefuses(t *testing.T) {
	ctx := context.Background()

	// Effort: xhigh, then high, then none.
	f := newOAFake(t, func(_ int, req map[string]any, w http.ResponseWriter, _ *http.Request) {
		switch req["reasoning_effort"] {
		case "xhigh":
			oaRefuse(w, http.StatusBadRequest,
				"Unsupported value: 'reasoning_effort' does not support 'xhigh' with this model. Supported values are: 'low', 'medium', and 'high'.")
		case "high":
			oaRefuse(w, http.StatusUnprocessableEntity, "Thinking is not available for this model.")
		default:
			oaReplyText(w, "ok")
		}
	})
	conv := f.provider(oaKey).NewConversation(ConversationConfig{Model: "m", Effort: "xhigh", Tools: oaTools})
	if turn, err := conv.SendUser(ctx, "one", nil); err != nil || turn.Text != "ok" {
		t.Fatalf("turn %+v err %v", turn, err)
	}
	if _, err := conv.SendUser(ctx, "two", nil); err != nil {
		t.Fatal(err)
	}
	var efforts []string
	for i := range f.count() {
		e, _ := f.seen(i).body["reasoning_effort"].(string)
		efforts = append(efforts, e)
	}
	if got := strings.Join(efforts, ","); got != "xhigh,high,," {
		t.Fatalf("efforts sent: %q", got)
	}
	if _, ok := f.seen(3).body["stream_options"]; !ok {
		t.Fatal("stream_options was dropped along with the effort")
	}

	// An effort other than xhigh is dropped at once.
	f = newOAFake(t, func(_ int, req map[string]any, w http.ResponseWriter, _ *http.Request) {
		if _, ok := req["reasoning_effort"]; ok {
			oaRefuse(w, http.StatusBadRequest, "Unrecognized request argument supplied: reasoning_effort")
			return
		}
		oaReplyText(w, "ok")
	})
	conv = f.provider(oaKey).NewConversation(ConversationConfig{Model: "m", Effort: "medium"})
	if _, err := conv.SendUser(ctx, "one", nil); err != nil || f.count() != 2 {
		t.Fatalf("err %v requests %d", err, f.count())
	}

	// stream_options.
	f = newOAFake(t, func(_ int, req map[string]any, w http.ResponseWriter, _ *http.Request) {
		if _, ok := req["stream_options"]; ok {
			oaRefuse(w, http.StatusBadRequest, "Unrecognized request argument supplied: stream_options")
			return
		}
		oaReplyText(w, "ok")
	})
	conv = f.provider(oaKey).NewConversation(ConversationConfig{Model: "m", Effort: "low"})
	if _, err := conv.SendUser(ctx, "one", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := conv.SendUser(ctx, "two", nil); err != nil {
		t.Fatal(err)
	}
	if f.count() != 3 {
		t.Fatalf("stream_options: %d requests, want 3", f.count())
	}
	for i := 1; i < 3; i++ {
		body := f.seen(i).body
		if _, ok := body["stream_options"]; ok {
			t.Fatalf("request %d still has stream_options", i)
		}
		if body["reasoning_effort"] != "low" {
			t.Fatalf("request %d lost its effort", i)
		}
	}

	// A refusal that says nothing: one retry without the optional
	// fields, once in the conversation.
	plainOK := true
	f = newOAFake(t, func(_ int, req map[string]any, w http.ResponseWriter, _ *http.Request) {
		_, so := req["stream_options"]
		_, ef := req["reasoning_effort"]
		_, rf := req["response_format"]
		if so || ef || rf || !plainOK {
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte("Bad Request")) //nolint:errcheck
			return
		}
		oaReplyText(w, oaGoodScore)
	})
	conv = f.provider(oaKey).NewConversation(ConversationConfig{Model: "m", Effort: "low", Output: &triageLike})
	if turn, err := conv.SendUser(ctx, "one", nil); err != nil || turn.Text != oaGoodScore {
		t.Fatalf("bare refusal: turn %+v err %v", turn, err)
	}
	if f.count() != 2 {
		t.Fatalf("bare refusal: %d requests, want 2", f.count())
	}
	if msgs := oaMessages(t, f.seen(1).body); !strings.Contains(msgs[0]["content"].(string), "JSON Schema") {
		t.Fatalf("the plain retry lost the schema instruction: %s", oaJSON(msgs[0]))
	}
	plainOK = false
	_, err := conv.SendUser(ctx, "two", nil)
	if err == nil || err.Error() != "the server refused the request (400): Bad Request" || f.count() != 3 {
		t.Fatalf("second bare refusal: err %v requests %d", err, f.count())
	}

	// A server that refuses everything is asked a bounded number of times.
	f = newOAFake(t, func(_ int, _ map[string]any, w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
	})
	conv = f.provider(oaKey).NewConversation(ConversationConfig{Model: "m", Effort: "xhigh", Output: &triageLike})
	_, err = conv.SendUser(ctx, "one", nil)
	if err == nil || err.Error() != "the server refused the request (400)" || f.count() != 2 {
		t.Fatalf("refuses everything: err %v requests %d", err, f.count())
	}

	// A refusal naming tools and the effort: the effort goes, the
	// tools stay, and it is not taken for a model without tools.
	f = newOAFake(t, func(_ int, req map[string]any, w http.ResponseWriter, _ *http.Request) {
		if _, ok := req["reasoning_effort"]; ok {
			oaRefuse(w, http.StatusBadRequest, "Function tools with reasoning_effort are not supported for this model.")
			return
		}
		if _, ok := req["tools"]; !ok {
			t.Error("the tools were dropped")
		}
		oaReplyText(w, "ok")
	})
	conv = f.provider(oaKey).NewConversation(ConversationConfig{Model: "m", Effort: "high", Tools: oaTools})
	if turn, err := conv.SendUser(ctx, "one", nil); err != nil || turn.Text != "ok" || f.count() != 2 {
		t.Fatalf("tools and effort: turn %+v err %v requests %d", turn, err, f.count())
	}
}

// oaHasPictures reports whether a request carries any picture.
func oaHasPictures(body map[string]any) bool {
	return strings.Contains(oaJSON(body["messages"]), `"image_url"`)
}

// 11. A model that cannot look at pictures.
func TestOpenAIModelWithoutVision(t *testing.T) {
	f := newOAFake(t, func(n int, req map[string]any, w http.ResponseWriter, _ *http.Request) {
		if oaHasPictures(req) {
			oaRefuse(w, http.StatusBadRequest, "This model does not support image input.")
			return
		}
		if n == 1 {
			oaSSE(w, oaToolDelta(oaCall(0, "c1", "get_frames", `{"camera":"door"}`)), oaFinish("tool_calls"), "[DONE]")
			return
		}
		oaReplyText(w, "I cannot see pictures.")
	})
	ctx := context.Background()
	conv := f.provider(oaKey).NewConversation(ConversationConfig{Model: "text-only", Tools: oaTools})
	jpg := []byte{0xFF, 0xD8, 5}
	turn, err := conv.SendUserImages(ctx, "what is this?", [][]byte{jpg, jpg}, nil)
	if err != nil || turn.Stop != StopToolUse {
		t.Fatalf("turn %+v err %v", turn, err)
	}
	if f.count() != 2 {
		t.Fatalf("%d requests, want 2", f.count())
	}
	want := `{"content":"what is this?\n[2 pictures were here, but this model cannot look at pictures.]","role":"user"}`
	if got := oaJSON(oaMessages(t, f.seen(1).body)[0]); got != want {
		t.Fatalf("retried user message\n got %s\nwant %s", got, want)
	}

	// Pictures a tool returns later are not sent.
	if _, err = conv.SendToolResults(ctx, turn.ToolCalls, []ToolResult{{Text: "2 frames", Images: [][]byte{jpg, jpg}}}, nil); err != nil {
		t.Fatal(err)
	}
	if f.count() != 3 {
		t.Fatalf("%d requests, want 3", f.count())
	}
	msgs := oaMessages(t, f.seen(2).body)
	if len(msgs) != 3 || oaJSON(msgs[2]) !=
		`{"content":"2 frames\n[This returned 2 pictures, but this model cannot look at pictures.]","role":"tool","tool_call_id":"c1"}` {
		t.Fatalf("tool result without pictures: %s", oaJSON(msgs))
	}

	// Nor are pictures sent with a later question.
	if _, err = conv.SendUserImages(ctx, "and this?", [][]byte{jpg}, nil); err != nil {
		t.Fatal(err)
	}
	if f.count() != 4 {
		t.Fatalf("%d requests, want 4", f.count())
	}
	msgs = oaMessages(t, f.seen(3).body)
	if got := msgs[len(msgs)-1]["content"]; got != "and this?\n[A picture was here, but this model cannot look at pictures.]" {
		t.Fatalf("later question: %v", got)
	}

	// Pictures already in the history, from a tool, are replaced too.
	f = newOAFake(t, func(n int, req map[string]any, w http.ResponseWriter, _ *http.Request) {
		switch {
		case n == 0:
			oaSSE(w, oaToolDelta(oaCall(0, "c1", "get_frames", `{"camera":"door"}`)), oaFinish("tool_calls"), "[DONE]")
		case oaHasPictures(req):
			oaRefuse(w, http.StatusBadRequest, "multimodal input is not enabled")
		default:
			oaReplyText(w, "ok")
		}
	})
	conv = f.provider(oaKey).NewConversation(ConversationConfig{Model: "text-only", Tools: oaTools})
	turn, err = conv.SendUser(ctx, "look", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = conv.SendToolResults(ctx, turn.ToolCalls, []ToolResult{{Text: "1 frame", Images: [][]byte{jpg}}}, nil); err != nil {
		t.Fatal(err)
	}
	msgs = oaMessages(t, f.seen(2).body)
	if got := msgs[len(msgs)-1]["content"]; got != "Pictures from get_frames (call c1):\n[A picture was here, but this model cannot look at pictures.]" {
		t.Fatalf("picture message after the refusal: %v", got)
	}
	oaCheckPairing(t, msgs)
}

// 12. A conversation with no output schema (every conversation with
// tools, and the summariser) is never trimmed by the adapter: the
// first refusal for size is returned, saying which limit was hit.
func TestOpenAIConversationTooLong(t *testing.T) {
	var mu sync.Mutex
	status, refuse := http.StatusBadRequest, false
	f := newOAFake(t, func(n int, _ map[string]any, w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		code, refused := status, refuse
		mu.Unlock()
		switch {
		case refused:
			oaRefuse(w, code, "This model's maximum context length is 8192 tokens. However, your messages resulted in 9100 tokens.")
		case n == 0:
			oaSSE(w, oaToolDelta(oaCall(0, "c1", "get_frames", `{"camera":"door"}`)), oaFinish("tool_calls"), "[DONE]")
		default:
			oaReplyText(w, "ok")
		}
	})
	ctx := context.Background()
	conv := f.provider(oaKey).NewConversation(ConversationConfig{Model: "m", System: "sys", Tools: oaTools})
	jpg := []byte{0xFF, 0xD8, 5}
	turn, err := conv.SendUser(ctx, "first", nil)
	if err != nil || len(turn.ToolCalls) != 1 {
		t.Fatalf("turn %+v err %v", turn, err)
	}
	mu.Lock()
	refuse = true
	mu.Unlock()
	before := f.count()
	_, err = conv.SendToolResults(ctx, turn.ToolCalls, []ToolResult{{Text: strings.Repeat("a", 300), Images: [][]byte{jpg}}}, nil)
	if !errors.Is(err, ErrContextTooLong) || errors.Is(err, ErrRequestTooLarge) || errors.Is(err, ErrTemporary) {
		t.Fatalf("want ErrContextTooLong, got %v", err)
	}
	if got := f.count() - before; got != 1 {
		t.Fatalf("a refusal for length: %d requests, want 1", got)
	}

	// 413 is about bytes, not about what the model can read.
	mu.Lock()
	status = http.StatusRequestEntityTooLarge
	mu.Unlock()
	before = f.count()
	_, err = conv.Continue(ctx, nil)
	if !errors.Is(err, ErrRequestTooLarge) || errors.Is(err, ErrContextTooLong) {
		t.Fatalf("want ErrRequestTooLarge, got %v", err)
	}
	if got := f.count() - before; got != 1 {
		t.Fatalf("a refusal for size: %d requests, want 1", got)
	}

	// Nothing was trimmed: the next request holds the long result and
	// the pictures as they were sent.
	mu.Lock()
	refuse = false
	mu.Unlock()
	if _, err = conv.Continue(ctx, nil); err != nil {
		t.Fatal(err)
	}
	last := f.seen(f.count() - 1).body
	msgs := oaMessages(t, last)[1:]
	oaCheckPairing(t, msgs)
	if got, _ := msgs[2]["content"].(string); len(msgs) != 4 || !strings.HasPrefix(got, strings.Repeat("a", 300)) || !oaHasPictures(last) {
		t.Fatalf("the conversation was trimmed: %s", oaJSON(msgs))
	}

	// A conversation without tools and without a schema is the same.
	mu.Lock()
	refuse, status = true, http.StatusBadRequest
	mu.Unlock()
	before = f.count()
	fresh := f.provider(oaKey).NewConversation(ConversationConfig{Model: "m"})
	if _, err = fresh.SendUser(ctx, "only", nil); !errors.Is(err, ErrContextTooLong) || f.count()-before != 1 {
		t.Fatalf("no tools: err %v requests %d", err, f.count()-before)
	}
}

// 12b. A structured call has no one above it to shorten what it
// sends, so there the adapter still trims in two steps.
func TestOpenAIStructuredTooLongStillStepsDown(t *testing.T) {
	var mu sync.Mutex
	refuse, status := 0, http.StatusBadRequest
	f := newOAFake(t, func(_ int, _ map[string]any, w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		refused, code := refuse > 0, status
		if refused {
			refuse--
		}
		mu.Unlock()
		if refused {
			oaRefuse(w, code, "This model's maximum context length is 8192 tokens.")
			return
		}
		oaReplyText(w, `{"score":1,"category":"other","reason":"nothing"}`)
	})
	ctx := context.Background()
	schema := triageLike
	conv := f.provider(oaKey).NewConversation(ConversationConfig{Model: "m", System: "sys", Output: &schema})
	jpg := []byte{0xFF, 0xD8, 5}
	set := func(n, code int) {
		mu.Lock()
		refuse, status = n, code
		mu.Unlock()
	}
	if _, err := conv.SendUserImages(ctx, "first", [][]byte{jpg}, nil); err != nil {
		t.Fatal(err)
	}

	// Refused once: pictures stay only in the newest message that has them.
	set(1, http.StatusBadRequest)
	before := f.count()
	if _, err := conv.SendUserImages(ctx, "second", [][]byte{jpg, jpg}, nil); err != nil {
		t.Fatal(err)
	}
	if got := f.count() - before; got != 2 {
		t.Fatalf("first trim: %d requests, want 2", got)
	}
	msgs := oaMessages(t, f.seen(f.count()-1).body)[1:]
	if len(msgs) != 3 || msgs[0]["content"] != "first\n[1 pictures removed to save space; ask for them again if you need them.]" {
		t.Fatalf("after the first trim: %s", oaJSON(msgs))
	}
	if parts, ok := msgs[2]["content"].([]any); !ok || len(parts) != 3 {
		t.Fatalf("newest pictures removed: %s", oaJSON(msgs[2]))
	}

	// Refused twice, the second time with 413: everything before the question goes.
	set(2, http.StatusRequestEntityTooLarge)
	before = f.count()
	if _, err := conv.SendUserImages(ctx, "third", [][]byte{jpg}, nil); err != nil {
		t.Fatal(err)
	}
	if got := f.count() - before; got != 3 {
		t.Fatalf("second trim: %d requests, want 3", got)
	}
	if msgs = oaMessages(t, f.seen(f.count()-1).body)[1:]; len(msgs) != 1 {
		t.Fatalf("after dropping what came before the question: %s", oaJSON(msgs))
	}

	// Refused every time: the error says so, and the server is not
	// asked more often than there are steps.
	set(100, http.StatusRequestEntityTooLarge)
	before = f.count()
	_, err := conv.SendUser(ctx, "fourth", nil)
	if !errors.Is(err, ErrContextTooLong) {
		t.Fatalf("want ErrContextTooLong, got %v", err)
	}
	if got := f.count() - before; got != 2 {
		t.Fatalf("after the last step: %d requests, want 2", got)
	}
}

// 12. Only the newest three messages with pictures keep them.
func TestOpenAIKeepsPicturesInTheNewestMessages(t *testing.T) {
	f := newOAFake(t, func(_ int, _ map[string]any, w http.ResponseWriter, _ *http.Request) { oaReplyText(w, "ok") })
	conv := f.provider(oaKey).NewConversation(ConversationConfig{Model: "m"})
	jpg := []byte{0xFF, 0xD8, 5}
	for _, q := range []string{"one", "two", "three", "four"} {
		if _, err := conv.SendUserImages(context.Background(), q, [][]byte{jpg, jpg}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if openAIKeepPictureMessages != 3 {
		t.Fatalf("openAIKeepPictureMessages is %d", openAIKeepPictureMessages)
	}
	// The third request still has every picture.
	if got := strings.Count(oaJSON(f.seen(2).body), `"image_url":`); got != 6 {
		t.Fatalf("third request has %d pictures, want 6", got)
	}
	msgs := oaMessages(t, f.seen(3).body)
	if got := msgs[0]["content"]; got != "one\n[2 pictures removed to save space; ask for them again if you need them.]" {
		t.Fatalf("oldest picture message: %s", oaJSON(msgs[0]))
	}
	for _, i := range []int{2, 4, 6} {
		if parts, ok := msgs[i]["content"].([]any); !ok || len(parts) != 3 {
			t.Fatalf("message %d lost its pictures: %s", i, oaJSON(msgs[i]))
		}
	}
	var decoded struct {
		Messages []json.RawMessage `json:"messages"`
	}
	if err := json.Unmarshal([]byte(oaJSON(f.seen(3).body)), &decoded); err != nil || len(decoded.Messages) != 7 {
		t.Fatalf("fourth request: %d messages err %v", len(decoded.Messages), err)
	}
}
