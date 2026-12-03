package ai

import (
	"context"
	"errors"
	"strings"
	"testing"
)

var triageLike = OutputSchema{
	Properties: map[string]any{
		"score":    map[string]any{"type": "integer"},
		"category": map[string]any{"type": "string", "enum": []string{"person", "other"}},
		"reason":   map[string]any{"type": "string"},
	},
	Required: []string{"score", "category", "reason"},
}

func TestRunSendsImagesWithTheUserMessage(t *testing.T) {
	conv := &scripted{turns: []Turn{{Text: "A van.", Stop: StopEnd}}}
	pics := [][]byte{{0xFF, 0xD8, 1}, {0xFF, 0xD8, 2}}
	res, err := Run(context.Background(), conv, toolFunc(func(ToolCall) ToolResult { return ToolResult{} }), "what is this?",
		RunConfig{Images: pics})
	if err != nil || res.Text != "A van." {
		t.Fatalf("res %+v err %v", res, err)
	}
	if len(conv.images) != 1 || len(conv.images[0]) != 2 || conv.images[0][1][2] != 2 {
		t.Fatalf("images sent: %v", conv.images)
	}
}

func TestStructuredReturnsACheckedObject(t *testing.T) {
	conv := &scripted{turns: []Turn{
		{Stop: StopPause, Usage: Usage{InputTokens: 10}},
		{Text: ` {"score": 82, "category": "person", "reason": "Someone at the door."} `, Stop: StopEnd, Usage: Usage{InputTokens: 100, OutputTokens: 20}, Model: "m"},
	}}
	res, err := Structured(context.Background(), conv, StructuredRequest{
		Model: "m", System: "sys", Text: "score this", Images: [][]byte{{1}}, Schema: triageLike,
	})
	if err != nil {
		t.Fatal(err)
	}
	if string(res.JSON) != `{"score": 82, "category": "person", "reason": "Someone at the door."}` {
		t.Fatalf("json %s", res.JSON)
	}
	if res.Usage.InputTokens != 110 || res.Usage.OutputTokens != 20 || res.Model != "m" {
		t.Fatalf("result %+v", res)
	}
	if conv.cfg.Output == nil || len(conv.cfg.Tools) != 0 || conv.cfg.System != "sys" {
		t.Fatalf("conversation config %+v", conv.cfg)
	}
	if len(conv.images) != 1 || len(conv.images[0]) != 1 {
		t.Fatalf("the picture was not sent: %v", conv.images)
	}
}

func TestStructuredNeverPassesOffABadReply(t *testing.T) {
	for name, tc := range map[string]struct {
		turn Turn
		want string
		is   error
	}{
		"prose":        {Turn{Text: "I think it is a person.", Stop: StopEnd}, "not a JSON object", nil},
		"array":        {Turn{Text: `[1]`, Stop: StopEnd}, "not a JSON object", nil},
		"null":         {Turn{Text: `null`, Stop: StopEnd}, "not a JSON object", nil},
		"trailing":     {Turn{Text: `{"score":1,"category":"other","reason":"x"} and more`, Stop: StopEnd}, "after its JSON object", nil},
		"missing key":  {Turn{Text: `{"score":1,"category":"other"}`, Stop: StopEnd}, `no "reason"`, nil},
		"wrong type":   {Turn{Text: `{"score":"high","category":"other","reason":"x"}`, Stop: StopEnd}, "not of type integer", nil},
		"fraction":     {Turn{Text: `{"score":1.5,"category":"other","reason":"x"}`, Stop: StopEnd}, "not of type integer", nil},
		"outside enum": {Turn{Text: `{"score":1,"category":"ghost","reason":"x"}`, Stop: StopEnd}, "allowed values", nil},
		"extra key":    {Turn{Text: `{"score":1,"category":"other","reason":"x","also":1}`, Stop: StopEnd}, `unexpected "also"`, nil},
		"refused":      {Turn{Stop: StopRefusal}, "declined", ErrRefused},
		"cut off":      {Turn{Text: `{"score":1,`, Stop: StopMaxTokens}, "cut off", ErrTruncated},
	} {
		tc.turn.Usage = Usage{InputTokens: 7}
		res, err := Structured(context.Background(), &scripted{turns: []Turn{tc.turn}}, StructuredRequest{Text: "q", Schema: triageLike})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: err %v, want it to mention %q", name, err, tc.want)
		}
		if tc.is != nil && !errors.Is(err, tc.is) {
			t.Fatalf("%s: err %v is not %v", name, err, tc.is)
		}
		// What a failed call used is still reported, so it is counted.
		if res == nil || len(res.JSON) != 0 || res.Usage.InputTokens != 7 {
			t.Fatalf("%s: result %+v", name, res)
		}
	}

	// A provider failure comes back as it is, with what was used so far.
	res, err := Structured(context.Background(), &scripted{}, StructuredRequest{Text: "q", Schema: triageLike})
	if err == nil || res == nil || len(res.JSON) != 0 {
		t.Fatalf("res %+v err %v", res, err)
	}
}
