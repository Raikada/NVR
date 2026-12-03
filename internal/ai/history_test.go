package ai

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestCheckHistory(t *testing.T) {
	calls := func(ids ...string) []ToolCall {
		out := make([]ToolCall, len(ids))
		for i, id := range ids {
			out[i] = ToolCall{ID: id, Name: "x", Input: json.RawMessage(`{}`)}
		}
		return out
	}
	user := Message{Role: RoleUser, Text: "q"}
	answer := Message{Role: RoleAssistant, Text: "a"}
	asks := Message{Role: RoleAssistant, ToolCalls: calls("a", "b")}
	two := Message{Role: RoleTool, Results: []ToolResult{{Text: "1"}, {Text: "2"}}}

	cases := []struct {
		name string
		h    []Message
		// bad is part of the reason, or "" for a history that can be sent.
		bad string
	}{
		{"empty", nil, ""},
		{"one question", []Message{user}, ""},
		{"question with pictures", []Message{{Role: RoleUser, Text: "q", Images: [][]byte{{1}}}}, ""},
		{"question and answer", []Message{user, answer, user}, ""},
		{"a whole tool round", []Message{user, asks, two, answer}, ""},
		{"a tool round then a question", []Message{user, asks, two, user}, ""},
		{"calls as the last message", []Message{user, asks}, ""},
		{"two answers in a row", []Message{user, answer, answer}, ""},
		{"text and calls", []Message{user, {Role: RoleAssistant, Text: "Looking.", ToolCalls: calls("a")}, {Role: RoleTool, Results: []ToolResult{{}}}}, ""},

		{"starts with an answer", []Message{answer}, "must start with a user message"},
		{"starts with results", []Message{two}, "must start with a user message"},
		{"two questions in a row", []Message{user, user}, "two user messages"},
		{"calls with no results before a question", []Message{user, asks, user}, "have no results"},
		{"calls with no results before an answer", []Message{user, asks, answer}, "have no results"},
		{"too few results", []Message{user, asks, {Role: RoleTool, Results: []ToolResult{{}}}}, "1 results for 2 tool calls"},
		{"too many results", []Message{user, {Role: RoleAssistant, ToolCalls: calls("a")}, two}, "2 results for 1 tool calls"},
		{"results after an answer", []Message{user, answer, two}, "no tool calls before"},
		{"results after a question", []Message{user, two}, "no tool calls before"},
		{"results twice", []Message{user, asks, two, two}, "no tool calls before"},
		{"a call with no id", []Message{user, {Role: RoleAssistant, ToolCalls: calls("")}}, "has no id"},
		{"the same id twice", []Message{user, {Role: RoleAssistant, ToolCalls: calls("a", "a")}}, `have the id "a"`},
		{"an answer with nothing in it", []Message{user, {Role: RoleAssistant}}, "needs text or tool calls"},
		{"pictures on an answer", []Message{user, {Role: RoleAssistant, Text: "a", Images: [][]byte{{1}}}}, "only a user message has pictures"},
		{"pictures on a tool message", []Message{user, asks, {Role: RoleTool, Results: two.Results, Images: [][]byte{{1}}}}, "only a user message has pictures"},
		{"calls on a question", []Message{{Role: RoleUser, Text: "q", ToolCalls: calls("a")}}, "only an assistant message has tool calls"},
		{"results on a question", []Message{{Role: RoleUser, Text: "q", Results: two.Results}}, "only a tool message has results"},
		{"an unknown role", []Message{user, {Role: "system", Text: "x"}}, "unknown role"},
	}
	for _, tc := range cases {
		err := CheckHistory(tc.h)
		switch {
		case tc.bad == "" && err != nil:
			t.Errorf("%s: refused: %v", tc.name, err)
		case tc.bad != "" && err == nil:
			t.Errorf("%s: accepted", tc.name)
		case tc.bad != "" && !strings.Contains(err.Error(), tc.bad):
			t.Errorf("%s: reason %q, want it to say %q", tc.name, err, tc.bad)
		}
	}

	// The same call id in two different messages is fine: some servers
	// number the calls of every reply from zero.
	again := []Message{user, {Role: RoleAssistant, ToolCalls: calls("call_0")}, {Role: RoleTool, Results: []ToolResult{{}}},
		{Role: RoleAssistant, ToolCalls: calls("call_0")}, {Role: RoleTool, Results: []ToolResult{{}}}, answer}
	if err := CheckHistory(again); err != nil {
		t.Errorf("the same id in two messages: %v", err)
	}
}

func TestTemporaryKeepsTheText(t *testing.T) {
	if Temporary(nil) != nil {
		t.Fatal("nil became an error")
	}
	base := &testError{"the server is busy"}
	err := Temporary(base)
	if err.Error() != "the server is busy" {
		t.Fatalf("text %q", err.Error())
	}
	var same *testError
	if !errorsIsAs(err, base, &same) || same != base {
		t.Fatalf("the cause was lost: %v", err)
	}
	if Temporary(err) != err {
		t.Fatal("wrapped twice")
	}
}
