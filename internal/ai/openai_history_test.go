package ai

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

var oaTestHistory = []Message{
	{Role: RoleUser, Text: "Who came by?", Images: [][]byte{{0xFF, 0xD8, 1}}},
	{Role: RoleAssistant, Text: "Looking.",
		Replay: json.RawMessage(`{"reasoning":"The user wants the cameras.","extra":{"c2":{"google":{"thought_signature":"sig"}}}}`),
		ToolCalls: []ToolCall{
			{ID: "c1", Name: "list_cameras"},
			{ID: "c2", Name: "get_frames", Input: json.RawMessage(`{"camera":"door"}`)},
		}},
	{Role: RoleTool, Results: []ToolResult{{Text: "door, drive"}, {Text: "no such camera", IsError: true}}},
	{Role: RoleAssistant, Text: "A van at 14:02."},
	{Role: RoleUser, Text: "And then?"},
	{Role: RoleAssistant, ToolCalls: []ToolCall{{ID: "c3", Name: "get_frames", Input: json.RawMessage(`{"camera":"drive"}`)}}},
	{Role: RoleTool, Results: []ToolResult{{}}},
	{Role: RoleUser, Text: "Never mind, what time is it?"},
}

// A conversation built with a history sends exactly that history,
// with the reasoning and the extra content the reply came with.
func TestOpenAISendsTheHistoryItWasBuiltWith(t *testing.T) {
	if err := CheckHistory(oaTestHistory); err != nil {
		t.Fatal(err)
	}
	f := newOAFake(t, func(_ int, _ map[string]any, w http.ResponseWriter, _ *http.Request) { oaReplyText(w, "14:10.") })
	conv := f.provider(oaKey).NewConversation(ConversationConfig{Model: "m", System: "sys", Tools: oaTools, History: oaTestHistory})
	turn, err := conv.Continue(context.Background(), nil)
	if err != nil || turn.Text != "14:10." {
		t.Fatalf("turn %+v err %v", turn, err)
	}
	msgs := oaMessages(t, f.seen(0).body)
	if msgs[0]["role"] != "system" {
		t.Fatalf("no system message: %s", oaJSON(msgs))
	}
	msgs = msgs[1:]
	oaCheckPairing(t, msgs)
	roles := make([]string, len(msgs))
	for i, m := range msgs {
		roles[i], _ = m["role"].(string)
	}
	if got := strings.Join(roles, " "); got != "user assistant tool tool assistant user assistant tool user" {
		t.Fatalf("roles: %s", got)
	}
	if parts, ok := msgs[0]["content"].([]any); !ok || len(parts) != 2 || parts[0].(map[string]any)["text"] != "Who came by?" ||
		parts[1].(map[string]any)["type"] != "image_url" {
		t.Fatalf("first user message: %s", oaJSON(msgs[0]))
	}
	asked := msgs[1]
	calls, _ := asked["tool_calls"].([]any)
	if asked["content"] != "Looking." || asked["reasoning_content"] != "The user wants the cameras." || len(calls) != 2 {
		t.Fatalf("assistant message with calls: %s", oaJSON(asked))
	}
	one, two := calls[0].(map[string]any), calls[1].(map[string]any)
	if one["id"] != "c1" || one["function"].(map[string]any)["arguments"] != "{}" || one["extra_content"] != nil {
		t.Fatalf("first call: %s", oaJSON(one))
	}
	if two["id"] != "c2" || two["function"].(map[string]any)["arguments"] != `{"camera":"door"}` ||
		oaJSON(two["extra_content"]) != `{"google":{"thought_signature":"sig"}}` {
		t.Fatalf("second call: %s", oaJSON(two))
	}
	if msgs[2]["tool_call_id"] != "c1" || msgs[2]["content"] != "door, drive" ||
		msgs[3]["tool_call_id"] != "c2" || msgs[3]["content"] != "Error: no such camera" {
		t.Fatalf("results: %s %s", oaJSON(msgs[2]), oaJSON(msgs[3]))
	}
	if msgs[4]["content"] != "A van at 14:02." || msgs[4]["reasoning_content"] != nil {
		t.Fatalf("answer: %s", oaJSON(msgs[4]))
	}
	if msgs[6]["content"] != nil || msgs[7]["content"] != "(no output)" || msgs[8]["content"] != "Never mind, what time is it?" {
		t.Fatalf("second round: %s", oaJSON(msgs[6:]))
	}
}

// A history that ends in a tool round is answered with SendToolResults.
func TestOpenAIHistoryEndingInAToolRound(t *testing.T) {
	f := newOAFake(t, func(_ int, _ map[string]any, w http.ResponseWriter, _ *http.Request) { oaReplyText(w, "Two cameras.") })
	history := oaTestHistory[:2]
	if err := CheckHistory(history); err != nil {
		t.Fatal(err)
	}
	conv := f.provider(oaKey).NewConversation(ConversationConfig{Model: "m", Tools: oaTools, History: history})
	jpg := []byte{0xFF, 0xD8, 9}
	turn, err := conv.SendToolResults(context.Background(), history[1].ToolCalls,
		[]ToolResult{{Text: "door, drive"}, {Text: "one frame", Images: [][]byte{jpg}}}, nil)
	if err != nil || turn.Text != "Two cameras." {
		t.Fatalf("turn %+v err %v", turn, err)
	}
	msgs := oaMessages(t, f.seen(0).body)
	oaCheckPairing(t, msgs)
	if len(msgs) != 5 || msgs[2]["tool_call_id"] != "c1" || msgs[3]["tool_call_id"] != "c2" || msgs[4]["role"] != "user" {
		t.Fatalf("messages: %s", oaJSON(msgs))
	}
	if got, _ := msgs[3]["content"].(string); got != "one frame\n[The 1 pictures this returned are in the next message.]" {
		t.Fatalf("result with a picture: %q", got)
	}
}

// What a reply needs to be sent again is in Turn.Replay, and a
// conversation rebuilt from it sends the same assistant message.
func TestOpenAIReplayRoundTrip(t *testing.T) {
	reply := func(w http.ResponseWriter) {
		call := oaCall(0, "c1", "list_cameras", "{}")
		call["extra_content"] = map[string]any{"google": map[string]any{"thought_signature": "sig"}}
		oaSSE(w, oaDelta(map[string]any{"reasoning_content": "Think."}), oaText("Checking."),
			oaToolDelta(call), oaFinish("tool_calls"), "[DONE]")
	}
	f := newOAFake(t, func(n int, _ map[string]any, w http.ResponseWriter, _ *http.Request) {
		if n == 0 {
			reply(w)
			return
		}
		oaReplyText(w, "Two.")
	})
	ctx := context.Background()
	conv := f.provider(oaKey).NewConversation(ConversationConfig{Model: "m", Tools: oaTools})
	turn, err := conv.SendUser(ctx, "how many cameras?", nil)
	if err != nil || len(turn.ToolCalls) != 1 {
		t.Fatalf("turn %+v err %v", turn, err)
	}
	if string(turn.Replay) != `{"reasoning":"Think.","extra":{"c1":{"google":{"thought_signature":"sig"}}}}` {
		t.Fatalf("replay: %s", turn.Replay)
	}
	results := []ToolResult{{Text: "two"}}
	final, err := conv.SendToolResults(ctx, turn.ToolCalls, results, nil)
	if err != nil || len(final.Replay) != 0 {
		t.Fatalf("a reply without calls needs no replay: %+v err %v", final, err)
	}
	live := oaMessages(t, f.seen(1).body)

	rebuilt := f.provider(oaKey).NewConversation(ConversationConfig{Model: "m", Tools: oaTools, History: []Message{
		{Role: RoleUser, Text: "how many cameras?"},
		{Role: RoleAssistant, Text: turn.Text, ToolCalls: turn.ToolCalls, Replay: turn.Replay},
	}})
	if _, err = rebuilt.SendToolResults(ctx, turn.ToolCalls, results, nil); err != nil {
		t.Fatal(err)
	}
	if again := oaMessages(t, f.seen(2).body); oaJSON(again) != oaJSON(live) {
		t.Fatalf("the rebuilt conversation sent something else\n live %s\nagain %s", oaJSON(live), oaJSON(again))
	}
}

// Faults that survive the adapter's own retry may still pass.
func TestOpenAITemporaryFailures(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		f := newOAFake(t, func(_ int, _ map[string]any, w http.ResponseWriter, _ *http.Request) {
			oaRefuse(w, status, "busy")
		})
		_, err := f.provider(oaKey).NewConversation(ConversationConfig{Model: "m", Tools: oaTools}).SendUser(context.Background(), "hi", nil)
		if !errors.Is(err, ErrTemporary) || f.count() != 2 {
			t.Fatalf("status %d: err %v after %d requests", status, err, f.count())
		}
		want := f.provider(oaKey).(*openAI).statusError(status, "busy", true).Error()
		if err.Error() != want {
			t.Fatalf("status %d: text %q, want %q", status, err.Error(), want)
		}
	}

	// A plain refusal is not temporary.
	f := newOAFake(t, func(_ int, _ map[string]any, w http.ResponseWriter, _ *http.Request) {
		oaRefuse(w, http.StatusBadRequest, "no such field")
	})
	_, err := f.provider("").NewConversation(ConversationConfig{Model: "m"}).SendUser(context.Background(), "hi", nil)
	if err == nil || errors.Is(err, ErrTemporary) || errors.Is(err, ErrContextTooLong) || errors.Is(err, ErrRequestTooLarge) {
		t.Fatalf("plain 400: %v", err)
	}

	// A server that is not there.
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	url := srv.URL
	srv.Close()
	p, _ := NewProvider(ProviderOpenAICompatible, oaKey, url)
	_, err = p.NewConversation(ConversationConfig{Model: "m"}).SendUser(context.Background(), "hi", nil)
	if !errors.Is(err, ErrTemporary) || !strings.HasPrefix(err.Error(), "could not reach the AI server at ") {
		t.Fatalf("unreachable: %v", err)
	}

	// A reply that broke off.
	f = newOAFake(t, func(_ int, _ map[string]any, w http.ResponseWriter, _ *http.Request) { oaSSE(w, oaText("Half a")) })
	_, err = f.provider(oaKey).NewConversation(ConversationConfig{Model: "m"}).SendUser(context.Background(), "hi", nil)
	if !errors.Is(err, ErrTemporary) || !errors.Is(err, errOpenAIUnfinished) {
		t.Fatalf("broken reply: %v", err)
	}
}

// A request that was cancelled or ran out of time is never temporary.
func TestOpenAIEndedContextIsNotTemporary(t *testing.T) {
	release := make(chan struct{})
	f := newOAFake(t, func(_ int, _ map[string]any, _ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	})
	defer close(release)
	conv := f.provider(oaKey).NewConversation(ConversationConfig{Model: "m", Tools: oaTools})

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := conv.SendUser(ctx, "hi", nil)
	if err == nil || errors.Is(err, ErrTemporary) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timed out: %v", err)
	}

	ctx, stop := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		stop()
	}()
	_, err = conv.Continue(ctx, nil)
	if err == nil || errors.Is(err, ErrTemporary) || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled: %v", err)
	}

	// A fault status that arrives under an ended context is not either.
	busy := newOAFake(t, func(_ int, _ map[string]any, w http.ResponseWriter, _ *http.Request) {
		oaRefuse(w, http.StatusServiceUnavailable, "busy")
	})
	ended, end := context.WithCancel(context.Background())
	end()
	_, err = busy.provider(oaKey).NewConversation(ConversationConfig{Model: "m"}).SendUser(ended, "hi", nil)
	if err == nil || errors.Is(err, ErrTemporary) || !errors.Is(err, context.Canceled) {
		t.Fatalf("ended before the request: %v", err)
	}
}

// A server that sends no call ids gets ids made here. A conversation
// rebuilt from a history goes on after the ids the history holds, so
// a new call is never taken for an earlier one.
func TestOpenAIMadeCallIDsGoOnAfterALoadedHistory(t *testing.T) {
	f := newOAFake(t, func(_ int, _ map[string]any, w http.ResponseWriter, _ *http.Request) {
		oaSSE(w, oaToolDelta(oaCall(0, "", "list_cameras", "{}"), oaCall(1, "", "list_cameras", "{}")), oaFinish("tool_calls"), "[DONE]")
	})
	ctx := context.Background()
	first := f.provider(oaKey).NewConversation(ConversationConfig{Model: "m", Tools: oaTools})
	turn, err := first.SendUser(ctx, "look", nil)
	if err != nil || len(turn.ToolCalls) != 2 || turn.ToolCalls[0].ID != "call_1" || turn.ToolCalls[1].ID != "call_2" {
		t.Fatalf("first round: %+v err %v", turn, err)
	}
	history := []Message{
		{Role: RoleUser, Text: "look"},
		{Role: RoleAssistant, ToolCalls: turn.ToolCalls},
		{Role: RoleTool, Results: []ToolResult{{Text: "door"}, {Text: "door"}}},
		{Role: RoleAssistant, ToolCalls: []ToolCall{{ID: "toolu_x", Name: "list_cameras"}, {ID: "call_7", Name: "list_cameras"}}},
	}
	if err := CheckHistory(history); err != nil {
		t.Fatal(err)
	}
	rebuilt := f.provider(oaKey).NewConversation(ConversationConfig{Model: "m", Tools: oaTools, History: history})
	turn, err = rebuilt.SendToolResults(ctx, history[3].ToolCalls, []ToolResult{{Text: "door"}, {Text: "door"}}, nil)
	if err != nil || len(turn.ToolCalls) != 2 || turn.ToolCalls[0].ID != "call_8" || turn.ToolCalls[1].ID != "call_9" {
		t.Fatalf("round after the rebuild: %+v err %v", turn, err)
	}
}

// Two calls of one reply never share an id, whatever the server sent:
// the second gets one made here, and each result goes to its own call.
func TestOpenAIRepeatedCallIDInOneReply(t *testing.T) {
	f := newOAFake(t, func(n int, _ map[string]any, w http.ResponseWriter, _ *http.Request) {
		if n == 0 {
			oaSSE(w, oaToolDelta(
				oaCall(0, "call_1", "list_cameras", "{}"),
				oaCall(1, "", "list_cameras", "{}"),
				oaCall(2, "same", "list_cameras", "{}"),
				oaCall(3, "same", "get_frames", `{"camera":"door"}`),
			), oaFinish("tool_calls"), "[DONE]")
			return
		}
		oaReplyText(w, "Done.")
	})
	ctx := context.Background()
	conv := f.provider(oaKey).NewConversation(ConversationConfig{Model: "m", Tools: oaTools})
	turn, err := conv.SendUser(ctx, "look", nil)
	if err != nil || len(turn.ToolCalls) != 4 {
		t.Fatalf("turn %+v err %v", turn, err)
	}
	seen := map[string]bool{}
	for _, call := range turn.ToolCalls {
		if call.ID == "" || seen[call.ID] {
			t.Fatalf("ids: %+v", turn.ToolCalls)
		}
		seen[call.ID] = true
	}
	if turn.ToolCalls[0].ID != "call_1" || turn.ToolCalls[2].ID != "same" {
		t.Fatalf("an id the server sent first was changed: %+v", turn.ToolCalls)
	}
	if err := CheckHistory([]Message{{Role: RoleUser, Text: "look"}, {Role: RoleAssistant, ToolCalls: turn.ToolCalls}}); err != nil {
		t.Fatal(err)
	}
	if _, err = conv.SendToolResults(ctx, turn.ToolCalls, []ToolResult{{Text: "a"}, {Text: "b"}, {Text: "c"}, {Text: "d"}}, nil); err != nil {
		t.Fatal(err)
	}
	oaCheckPairing(t, oaMessages(t, f.seen(1).body))
}
