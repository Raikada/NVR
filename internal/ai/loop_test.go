package ai

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// scripted is a Conversation that replies from a list and records
// what it was sent.
type scripted struct {
	turns   []Turn
	sent    []string
	results [][]ToolResult
	// images are the pictures of each SendUserImages call.
	images [][][]byte
	cfg    ConversationConfig
}

// NewConversation lets a script stand in for a whole provider.
func (s *scripted) NewConversation(cfg ConversationConfig) Conversation {
	s.cfg = cfg
	return s
}

func (s *scripted) ListModels(context.Context) ([]ModelInfo, error) { return nil, nil }

func (s *scripted) SendUserImages(_ context.Context, text string, images [][]byte, onText func(string)) (*Turn, error) {
	s.sent = append(s.sent, text)
	s.images = append(s.images, images)
	return s.next(onText)
}

func (s *scripted) next(onText func(string)) (*Turn, error) {
	if len(s.turns) == 0 {
		return nil, fmt.Errorf("script exhausted")
	}
	t := s.turns[0]
	s.turns = s.turns[1:]
	if t.Text != "" && onText != nil {
		onText(t.Text)
	}
	return &t, nil
}

func (s *scripted) SendUser(_ context.Context, text string, onText func(string)) (*Turn, error) {
	s.sent = append(s.sent, text)
	return s.next(onText)
}

func (s *scripted) SendToolResults(_ context.Context, calls []ToolCall, results []ToolResult, onText func(string)) (*Turn, error) {
	if len(calls) != len(results) {
		return nil, fmt.Errorf("%d calls, %d results", len(calls), len(results))
	}
	s.results = append(s.results, results)
	return s.next(onText)
}

func (s *scripted) Continue(_ context.Context, onText func(string)) (*Turn, error) {
	s.sent = append(s.sent, "<continue>")
	return s.next(onText)
}

type toolFunc func(ToolCall) ToolResult

func (f toolFunc) Call(_ context.Context, c ToolCall) ToolResult { return f(c) }

func call(id, name string) ToolCall {
	return ToolCall{ID: id, Name: name, Input: json.RawMessage(`{}`)}
}

func TestRunWorksToolsUntilAnswered(t *testing.T) {
	conv := &scripted{turns: []Turn{
		{Text: "Looking.", Stop: StopToolUse, ToolCalls: []ToolCall{call("a", "list_cameras"), call("b", "get_frames")}, Usage: Usage{InputTokens: 100, OutputTokens: 10}},
		{Stop: StopPause, Usage: Usage{InputTokens: 5}},
		{Text: "A van at 14:02.", Stop: StopEnd, Usage: Usage{InputTokens: 200, OutputTokens: 20}, Model: "m"},
	}}
	var events []string
	var streamed strings.Builder
	res, err := Run(context.Background(), conv, toolFunc(func(c ToolCall) ToolResult {
		return ToolResult{Text: "ok " + c.Name, Frames: 2}
	}), "who came by?", RunConfig{OnEvent: func(e Event) {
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
	if res.Usage.InputTokens != 305 || res.Usage.OutputTokens != 30 {
		t.Fatalf("usage %+v", res.Usage)
	}
	if res.Text != "Looking.\n\nA van at 14:02." || streamed.String() != res.Text {
		t.Fatalf("text %q streamed %q", res.Text, streamed.String())
	}
	if len(conv.results) != 1 || len(conv.results[0]) != 2 || conv.results[0][1].Text != "ok get_frames" {
		t.Fatalf("tool results sent: %+v", conv.results)
	}
	if conv.sent[len(conv.sent)-1] != "<continue>" {
		t.Fatalf("a paused turn was not continued: %v", conv.sent)
	}
	want := "text tool_started tool_finished tool_started tool_finished text text"
	if got := strings.Join(events, " "); got != want {
		t.Fatalf("events\n got %s\nwant %s", got, want)
	}
}

func TestRunStopsOnRefusalAndToolLimit(t *testing.T) {
	ran := 0
	tools := toolFunc(func(ToolCall) ToolResult { ran++; return ToolResult{Text: "ok"} })
	conv := &scripted{turns: []Turn{{Stop: StopRefusal}}}
	if res, err := Run(context.Background(), conv, tools, "q", RunConfig{}); err != nil || res.Ended != EndedRefused {
		t.Fatalf("refusal: res %+v err %v", res, err)
	}

	// Tool limit: after the allowed rounds, calls are answered with
	// the notice instead of being run, and the model gets to finish.
	conv = &scripted{}
	for i := 0; i <= MaxToolRounds; i++ {
		conv.turns = append(conv.turns, Turn{Stop: StopToolUse, ToolCalls: []ToolCall{call(fmt.Sprint(i), "x")}})
	}
	conv.turns = append(conv.turns, Turn{Text: "Best I can say.", Stop: StopEnd})
	res, err := Run(context.Background(), conv, tools, "q", RunConfig{})
	if err != nil || res.Ended != EndedAnswered || !res.ToolLimit || ran != MaxToolRounds {
		t.Fatalf("limit: res %+v err %v ran %d", res, err, ran)
	}
	if r := conv.results[MaxToolRounds][0]; !r.IsError || r.Text != ToolLimitNotice {
		t.Fatalf("result after the limit: %+v", r)
	}
	if r := conv.results[MaxToolRounds-1][0]; r.IsError {
		t.Fatalf("last allowed round: %+v", r)
	}

	// A model that asks for tools again after the notice is stopped.
	conv = &scripted{}
	for i := 0; i <= MaxToolRounds+1; i++ {
		conv.turns = append(conv.turns, Turn{Stop: StopToolUse, ToolCalls: []ToolCall{call(fmt.Sprint(i), "x")}})
	}
	ran = 0
	res, err = Run(context.Background(), conv, tools, "q", RunConfig{})
	if err != nil || res.Ended != EndedSteps || ran != MaxToolRounds {
		t.Fatalf("stuck: res %+v err %v ran %d", res, err, ran)
	}
}
