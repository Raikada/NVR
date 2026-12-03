package ai

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

// A key echoed with a control character inside it is still replaced.
func TestOpenAIKeySplitByAControlCharacter(t *testing.T) {
	split := oaKey[:6] + "\x00" + oaKey[6:9] + "\x1b" + oaKey[9:]
	f := newOAFake(t, func(_ int, _ map[string]any, w http.ResponseWriter, _ *http.Request) {
		oaRefuse(w, http.StatusBadRequest, "bad key "+split+" given")
	})
	conv := f.provider(oaKey).NewConversation(ConversationConfig{Model: "m"})
	_, err := conv.SendUser(context.Background(), "hi", nil)
	if err == nil || err.Error() != "the server refused the request (400): bad key [key] given" {
		t.Fatalf("400: %v", err)
	}

	f = newOAFake(t, func(_ int, _ map[string]any, w http.ResponseWriter, _ *http.Request) {
		oaSSE(w, oaText("He"), map[string]any{"error": map[string]any{"message": "bad key " + split}})
	})
	conv = f.provider(oaKey).NewConversation(ConversationConfig{Model: "m"})
	_, err = conv.SendUser(context.Background(), "hi", nil)
	if err == nil || !strings.HasSuffix(err.Error(), "bad key [key]") {
		t.Fatalf("mid-stream: %v", err)
	}
	oaNoKey(t, err)
}

// Tool calls with nothing in them still count towards the limit on a
// reply.
func TestOpenAIEmptyToolCallsAreLimited(t *testing.T) {
	send := func(text string) (*Turn, error) {
		f := newOAFake(t, func(_ int, _ map[string]any, w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, text) //nolint:errcheck
		})
		conv := f.provider(oaKey).NewConversation(ConversationConfig{Model: "m", Tools: oaTools})
		return conv.SendUser(context.Background(), "hi", nil)
	}
	over := openAIMaxReply/openAICallCost + 1
	perLine := 1000

	// A new index every time.
	var b strings.Builder
	for n := 0; n < over; {
		b.WriteString(`data: {"choices":[{"delta":{"tool_calls":[`)
		for i := 0; i < perLine && n < over; i, n = i+1, n+1 {
			if i > 0 {
				b.WriteByte(',')
			}
			fmt.Fprintf(&b, `{"index":%d}`, n)
		}
		b.WriteString("]}}]}\n\n")
	}
	if _, err := send(b.String()); err == nil || !strings.Contains(err.Error(), "the reply is too long") {
		t.Fatalf("new index every time: %v", err)
	}

	// Two ids taking turns at one index.
	b.Reset()
	for n := 0; n < over; {
		b.WriteString(`data: {"choices":[{"delta":{"tool_calls":[`)
		for i := 0; i < perLine && n < over; i, n = i+1, n+1 {
			if i > 0 {
				b.WriteByte(',')
			}
			fmt.Fprintf(&b, `{"index":0,"id":"c%d"}`, n%2)
		}
		b.WriteString("]}}]}\n\n")
	}
	if _, err := send(b.String()); err == nil || !strings.Contains(err.Error(), "the reply is too long") {
		t.Fatalf("alternating ids: %v", err)
	}

	// An ordinary number of calls is not affected.
	turn, err := send(`data: {"choices":[{"delta":{"tool_calls":[` +
		`{"index":0,"id":"a","function":{"name":"list_cameras","arguments":"{}"}},` +
		`{"index":1,"id":"b","function":{"name":"list_cameras","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}` + "\n\ndata: [DONE]\n\n")
	if err != nil || len(turn.ToolCalls) != 2 {
		t.Fatalf("two calls: turn %+v err %v", turn, err)
	}
}

// A refusal that mentions tools keeps what the server said.
func TestOpenAINoToolsKeepsTheServersMessage(t *testing.T) {
	f := newOAFake(t, func(_ int, _ map[string]any, w http.ResponseWriter, r *http.Request) {
		oaRefuse(w, http.StatusBadRequest, "Unexpected role 'user' after role 'tool' ("+r.Header.Get("Authorization")+")")
	})
	conv := f.provider(oaKey).NewConversation(ConversationConfig{Model: "m", Tools: oaTools})
	_, err := conv.SendUser(context.Background(), "hi", nil)
	if !errors.Is(err, ErrNoTools) {
		t.Fatalf("want an error that wraps ErrNoTools, got %v", err)
	}
	want := ErrNoTools.Error() + " (the server said: Unexpected role 'user' after role 'tool' (Bearer [key]))"
	if err.Error() != want {
		t.Fatalf("\n got %s\nwant %s", err, want)
	}
	if f.count() != 1 {
		t.Fatalf("%d requests", f.count())
	}
}

// A field of a type that was not expected does not cost the chunk.
func TestOpenAIChunkWithUnexpectedTypes(t *testing.T) {
	send := func(lines ...string) (*Turn, error) {
		f := newOAFake(t, func(_ int, _ map[string]any, w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			for _, line := range lines {
				fmt.Fprintf(w, "data: %s\n\n", line)
			}
		})
		conv := f.provider(oaKey).NewConversation(ConversationConfig{Model: "m", Tools: oaTools})
		return conv.SendUser(context.Background(), "hi", nil)
	}

	// A numeric call id, an index and token counts written as text or
	// with a fraction part.
	turn, err := send(
		`{"model":"m-1","choices":[{"delta":{"tool_calls":[{"index":"0","id":123,"function":{"name":"list_cameras","arguments":""}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0.0,"function":{"arguments":"{}"}}]}}]}`,
		`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
		`{"choices":[],"usage":{"prompt_tokens":12.0,"completion_tokens":"5","prompt_tokens_details":{"cached_tokens":2.0}}}`,
		`[DONE]`)
	if err != nil {
		t.Fatal(err)
	}
	if turn.Stop != StopToolUse || len(turn.ToolCalls) != 1 {
		t.Fatalf("turn %+v", turn)
	}
	if c := turn.ToolCalls[0]; c.ID != "123" || c.Name != "list_cameras" || string(c.Input) != "{}" {
		t.Fatalf("call %+v", c)
	}
	if turn.Usage != (Usage{InputTokens: 10, OutputTokens: 5, CacheReadTokens: 2}) || turn.Model != "m-1" {
		t.Fatalf("usage %+v model %q", turn.Usage, turn.Model)
	}

	// Values that cannot be read at all are left out; the text and the
	// reason the reply ended in the same chunk are kept.
	turn, err = send(
		`{"model":7,"choices":[{"index":"x","delta":{"content":"Hello","role":5,"tool_calls":"none"},"finish_reason":"stop"}],"usage":"none"}`,
		`[DONE]`)
	if err != nil || turn.Text != "Hello" || turn.Stop != StopEnd {
		t.Fatalf("turn %+v err %v", turn, err)
	}

	// A reason that is a number still ends the reply.
	turn, err = send(`{"choices":[{"delta":{"content":"Hi"},"finish_reason":1}]}`)
	if err != nil || turn.Text != "Hi" {
		t.Fatalf("numeric finish_reason: turn %+v err %v", turn, err)
	}
}

// When asking again fails, what the first request used is still
// reported, with the failure itself.
func TestOpenAIStructuredKeepsUsageWhenAskingAgainFails(t *testing.T) {
	f := newOAFake(t, func(n int, _ map[string]any, w http.ResponseWriter, _ *http.Request) {
		if n == 0 {
			oaSSE(w, map[string]any{"model": "m-1", "choices": []any{}},
				oaText(`{"score":82}`), oaFinish("stop"), oaUsage(100, 20, 10), "[DONE]")
			return
		}
		oaRefuse(w, http.StatusForbidden, "no more")
	})
	res, err := Structured(context.Background(), f.provider(oaKey), StructuredRequest{Model: "m", Text: "score", Schema: triageLike})
	if err == nil || err.Error() != "the API key is not allowed to do this" {
		t.Fatalf("err %v", err)
	}
	if res.JSON != nil || f.count() != 2 {
		t.Fatalf("json %s requests %d", res.JSON, f.count())
	}
	if res.Usage != (Usage{InputTokens: 80, OutputTokens: 10, CacheReadTokens: 20}) || res.Model != "m-1" {
		t.Fatalf("usage %+v model %q", res.Usage, res.Model)
	}
}
