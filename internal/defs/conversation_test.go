package defs

import (
	"encoding/json"
	"testing"
	"time"
)

// The wire shape of a conversation, as the client reads it.
func TestEventConversation_WireShape(t *testing.T) {
	start := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	end := start.Add(42 * time.Second)
	c := EventConversation{
		State: ConversationEnded, StartedBy: ConversationByDoorbell, StartedAt: start,
		EndedAt: &end, Ended: ConversationEndedGoodbye, Model: "claude-haiku-5-5",
		Lines: []EventConversationLine{
			{At: start.Add(time.Second), By: ConversationLineAssistant, Text: "Hello, who is it?"},
			{At: start.Add(5 * time.Second), By: ConversationLineVisitor, Text: "A parcel."},
			{At: start.Add(9 * time.Second), By: ConversationLineToldOwner, Text: "A courier has a parcel."},
		},
	}
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"state":"ended","started_by":"doorbell","started_at":"2026-12-03T10:00:00Z",` +
		`"ended_at":"2026-12-03T10:00:42Z","ended":"goodbye","model":"claude-haiku-5-5","lines":[` +
		`{"at":"2026-12-03T10:00:01Z","by":"assistant","text":"Hello, who is it?"},` +
		`{"at":"2026-12-03T10:00:05Z","by":"visitor","text":"A parcel."},` +
		`{"at":"2026-12-03T10:00:09Z","by":"told_owner","text":"A courier has a parcel."}]}`
	if string(raw) != want {
		t.Fatalf("wire shape\n got %s\nwant %s", raw, want)
	}
	var back EventConversation
	if err := json.Unmarshal(raw, &back); err != nil || back.Lines[2].By != ConversationLineToldOwner || !back.EndedAt.Equal(end) {
		t.Fatalf("read back: %+v err %v", back, err)
	}

	// Going on: no end, no reason, no model when none is known.
	raw, _ = json.Marshal(EventConversation{
		State: ConversationActive, StartedBy: ConversationByOperator, StartedAt: start, Lines: []EventConversationLine{},
	})
	if want := `{"state":"active","started_by":"operator","started_at":"2026-12-03T10:00:00Z","lines":[]}`; string(raw) != want {
		t.Fatalf("active\n got %s\nwant %s", raw, want)
	}
}

func TestCameraConversation_WireShape(t *testing.T) {
	// Not available: a reason, and the conversation is null, not absent.
	raw, _ := json.Marshal(CameraConversation{Reason: "The speech model is not installed."})
	if want := `{"available":false,"reason":"The speech model is not installed.","active":false,"conversation":null}`; string(raw) != want {
		t.Fatalf("not available\n got %s\nwant %s", raw, want)
	}
	start := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	raw, _ = json.Marshal(CameraConversation{
		Available: true, Active: true, EventID: "ev-1",
		Conversation: &EventConversation{State: ConversationActive, StartedBy: ConversationByAssistant, StartedAt: start, Lines: []EventConversationLine{}},
	})
	want := `{"available":true,"active":true,"event_id":"ev-1","conversation":` +
		`{"state":"active","started_by":"assistant","started_at":"2026-12-03T10:00:00Z","lines":[]}}`
	if string(raw) != want {
		t.Fatalf("active\n got %s\nwant %s", raw, want)
	}

	raw, _ = json.Marshal(CameraConversationStart{})
	if string(raw) != `{}` {
		t.Fatalf("empty start body: %s", raw)
	}
	var body CameraConversationStart
	if err := json.Unmarshal([]byte(`{"opening":"Hello there."}`), &body); err != nil || body.Opening != "Hello there." {
		t.Fatalf("start body: %+v err %v", body, err)
	}
}

func TestConversationConstants(t *testing.T) {
	if EventSaidConversation != "conversation" {
		t.Fatalf("EventSaidConversation = %q", EventSaidConversation)
	}
	if EventConversationMaxLines != 60 || EventConversationMaxLineText != 500 {
		t.Fatalf("limits: %d lines, %d characters", EventConversationMaxLines, EventConversationMaxLineText)
	}
	ended := []string{
		ConversationEndedGoodbye, ConversationEndedSilence, ConversationEndedTime, ConversationEndedStopped,
		ConversationEndedOperator, ConversationEndedRestart, ConversationEndedFailed,
	}
	seen := map[string]bool{}
	for _, v := range ended {
		if v == "" || seen[v] {
			t.Fatalf("reason %q is empty or repeats", v)
		}
		seen[v] = true
	}
}
