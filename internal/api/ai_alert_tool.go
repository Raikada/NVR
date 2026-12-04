// Package api: the assistant raises an event to an alert.
//
// While the assistant reviews events, the Alerts page lists only what
// is critical and what the assistant flagged (ADR 0001 decision 27).
// Triage and notification decisions flag by their own rules. This tool
// is the assistant's own hand: any event it is looking at, in any of
// its work, it can put in front of the owner with one line on why, for
// example because a standing instruction asked to be told of a
// delivery. It only marks the event; it sends nothing and changes no
// setting.
package api //nolint:revive

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/bluenviron/mediamtx/internal/ai"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/events"
	"github.com/bluenviron/mediamtx/internal/rbac"
	"github.com/bluenviron/mediamtx/internal/store"
)

// alertReasonMax bounds the line that says why.
const alertReasonMax = 200

// alertTool is raise_alert.
var alertTool = aiTool{
	def: ai.ToolDef{
		Name: "raise_alert",
		Description: "Put an event in the owner's Alerts, with one line on why it deserves their attention. " +
			"Use it when the owner asked to be told about this kind of thing, or when you judge they would want to see it. " +
			"An event already in Alerts stays there; raising it again only updates the line.",
		Properties: map[string]any{
			"event":  prop("string", "The event's id."),
			"reason": prop("string", "One plain sentence for the owner: what happened and why they should see it. At most 200 characters."),
		},
		Required: []string{"event", "reason"},
	},
	perm: rbac.PermEventList,
	acts: true,
	run:  toolRaiseAlert,
	// Raising twice is the same as raising once.
	afterRestart: func(context.Context, *aiToolbox, *store.AIToolCall) aiSettled {
		return aiSettled{Text: aiCutAgain, Outcome: store.AICallFailed}
	},
}

func toolRaiseAlert(ctx context.Context, t *aiToolbox, in json.RawMessage) (ai.ToolResult, map[string]string, error) {
	var args struct {
		Event  string `json:"event"`
		Reason string `json:"reason"`
	}
	if err := decodeToolInput(in, &args); err != nil {
		return ai.ToolResult{}, nil, err
	}
	id := strings.TrimSpace(args.Event)
	attrs := map[string]string{"event_id": id}
	reason := oneLine(args.Reason)
	if id == "" || reason == "" {
		return ai.ToolResult{}, attrs, errors.New("give the event's id and one sentence on why the owner should see it")
	}
	if len([]rune(reason)) > alertReasonMax {
		reason = string([]rune(reason)[:alertReasonMax])
	}
	if t.api.EventsService == nil {
		return ai.ToolResult{}, attrs, errors.New("this recorder keeps no events")
	}
	model := t.actorID
	if i := strings.Index(model, ":"); i >= 0 {
		model = model[i+1:]
	}
	if _, err := t.api.EventsService.Judge(ctx, id, events.Judgement{Task: defs.EventTaskAlert, Model: model, Summary: reason}); err != nil {
		if errors.Is(err, store.ErrEventNotFound) {
			return ai.ToolResult{}, attrs, errAINoSuchEvent
		}
		return ai.ToolResult{}, attrs, err
	}
	attrs["result"] = "ok"
	return ai.ToolResult{
		Text:    toJSONText(map[string]any{"event": id, "alert": true}),
		Summary: "Raised an event to an alert",
	}, attrs, nil
}
