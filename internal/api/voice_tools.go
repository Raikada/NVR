// Package api: the tools of a spoken conversation, and talk_with, the
// tool the assistant starts one with.
//
// A stranger is talking to the model, so its hands are tied by the tool
// list: it can look through the camera it speaks through, tell the
// owner, and mark a standing instruction it was given as done. Only
// when the person at the door was recognised can it also read the
// memory. It can never move, switch, sound or write anything, and it
// cannot start another conversation.
package api //nolint:revive

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"github.com/bluenviron/mediamtx/internal/ai"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/logger"
	"github.com/bluenviron/mediamtx/internal/notifications"
	"github.com/bluenviron/mediamtx/internal/rbac"
	"github.com/bluenviron/mediamtx/internal/store"
	"github.com/bluenviron/mediamtx/internal/tts"
)

// voiceTellOwnerChars is the longest message tell_owner passes on.
const voiceTellOwnerChars = 400

// tools are the conversation's tools: look_live, tell_owner and
// instruction_done for everyone, and recall when the person at the door
// was recognised.
func (c *voiceConv) tools() []aiTool {
	tools := []aiTool{c.lookLiveTool(), c.tellOwnerTool(), c.instructionDoneTool()}
	if c.known {
		tools = append(tools, memoryTool("recall"))
	}
	return tools
}

// lookLiveTool is look_live, looking only through the conversation's
// camera. The model is not given camera ids, so it may leave the camera
// out or name it; any other camera is refused and not asked.
func (c *voiceConv) lookLiveTool() aiTool {
	return aiTool{
		def: ai.ToolDef{
			Name: "look_live",
			Description: "Take one picture from a camera's live stream, as it is right now. " +
				"In a conversation it looks through the camera you are speaking through.",
			Properties: map[string]any{
				"camera": prop("string", "Leave out: it is the camera you are speaking through."),
			},
		},
		perm: rbac.PermCameraLiveView,
		run: func(ctx context.Context, t *aiToolbox, in json.RawMessage) (ai.ToolResult, map[string]string, error) {
			var args struct{ Camera string }
			if err := decodeToolInput(in, &args); err != nil {
				return ai.ToolResult{}, nil, err
			}
			asked := strings.TrimSpace(args.Camera)
			if asked != "" && asked != c.cameraID && !strings.EqualFold(oneLine(asked), oneLine(c.cameraName)) {
				return ai.ToolResult{
					IsError: true,
					Text:    "In a conversation you can look only through the camera you are speaking through.",
				}, map[string]string{"camera": asked, "result": "refused"}, nil
			}
			own, _ := json.Marshal(map[string]string{"camera": c.cameraID})
			return toolLookLive(ctx, t, own)
		},
	}
}

// tellOwnerTool is tell_owner: a notification in the assistant's own
// words. It exists only in a conversation.
func (c *voiceConv) tellOwnerTool() aiTool {
	return aiTool{
		def: ai.ToolDef{
			Name: "tell_owner",
			Description: "Send the owner a notification in your own words: a message the visitor left, or that someone is waiting. " +
				"Use it at most a few times in one conversation. It tells you whether it was sent.",
			Properties: map[string]any{
				"text": prop("string", "What to tell the owner, in one or two plain sentences. At most 400 characters."),
				"urgency": map[string]any{
					"type": "string", "enum": []string{"low", "normal", "high"},
					"description": "How pressing it is. Leave out for normal.",
				},
			},
			Required: []string{"text"},
		},
		perm: rbac.PermCameraTalk,
		acts: true,
		run:  c.tellOwner,
	}
}

func (c *voiceConv) tellOwner(ctx context.Context, t *aiToolbox, in json.RawMessage) (ai.ToolResult, map[string]string, error) {
	var args struct{ Text, Urgency string }
	if err := decodeToolInput(in, &args); err != nil {
		return ai.ToolResult{}, nil, err
	}
	a := c.a
	attrs := map[string]string{"event": c.eventID}
	text := cutRunes(oneLine(args.Text), voiceTellOwnerChars)
	if text == "" {
		return guardFailed(attrs, errors.New("give what to tell the owner"))
	}
	urgency := args.Urgency
	switch urgency {
	case store.SmartUrgencyLow, store.SmartUrgencyNormal, store.SmartUrgencyHigh:
	default:
		urgency = ""
	}
	c.mu.Lock()
	full := c.toldOwner >= voiceTellOwnerMax
	if !full {
		c.toldOwner++
	}
	c.mu.Unlock()
	if full {
		attrs["result"] = "limit"
		return ai.ToolResult{
			Text:    "The owner has already been told three times in this conversation.",
			Summary: "The owner was not told again",
		}, attrs, nil
	}

	targets := 0
	var sendErr error
	if a.NotifDispatcher != nil {
		_, targets, sendErr = a.NotifDispatcher.NotifyMessage(ctx, notifications.MessageNotice{
			Title: "Message from " + c.cameraName, Summary: text, Urgency: urgency, EventID: c.eventID,
		})
	}
	// The message is kept with the event whether or not it went out.
	c.addLine(defs.ConversationLineToldOwner, text)
	outcome := defs.AuditOutcomeSuccess
	audit := map[string]string{"text": text, "event": c.eventID, "targets": strconv.Itoa(targets)}
	if sendErr != nil {
		outcome = defs.AuditOutcomeFailure
		a.Log(logger.Warn, "conversation: a message for the owner from camera %s was not queued for every target: %v", c.cameraID, sendErr)
	}
	a.guardAudit(t.guardDetail(), t.sourceIP, auditActionAIOwnerTold, c.cameraID, outcome, audit)
	attrs["targets"] = strconv.Itoa(targets)

	switch {
	case targets > 0:
		attrs["result"] = "ok"
		return ai.ToolResult{
			Text:    toJSONText(map[string]any{"sent": true, "targets": targets}),
			Summary: "Told the owner",
		}, attrs, nil
	case sendErr != nil:
		attrs["result"] = "failed"
		return ai.ToolResult{
			IsError: true,
			Text: toJSONText(map[string]any{
				"sent": false,
				"note": "The message could not be sent. It is kept with the event, where the owner will see it.",
			}),
			Summary: "The owner could not be told",
		}, attrs, nil
	}
	attrs["result"] = "no_targets"
	return ai.ToolResult{
		Text: toJSONText(map[string]any{
			"sent": false,
			"note": "No way to notify the owner is set up. The message is kept with the event, where the owner will see it.",
		}),
		Summary: "Kept a message for the owner with the event",
	}, attrs, nil
}

// instructionDoneTool is instruction_done as the memory tools define
// it, for the standing instructions the conversation was given: it
// marks one as done for the conversation's event. Any other instruction
// is refused, so nothing a visitor says can mark one off.
func (c *voiceConv) instructionDoneTool() aiTool {
	tool := memoryTool("instruction_done")
	tool.run = func(ctx context.Context, t *aiToolbox, in json.RawMessage) (ai.ToolResult, map[string]string, error) {
		var args struct {
			ID   string `json:"id"`
			Note string `json:"note"`
		}
		if err := decodeToolInput(in, &args); err != nil {
			return ai.ToolResult{}, nil, err
		}
		attrs := map[string]string{"id": args.ID, "kind": defs.AIMemoryInstruction, "event_id": c.eventID}
		id, err := memoryInstructionID(args.ID)
		if err != nil {
			return ai.ToolResult{}, attrs, err
		}
		if !c.instructions[id] {
			return ai.ToolResult{}, attrs, errors.New("that is not a standing instruction the recorder gave you for this visit")
		}
		if err := c.a.markInstructionDone(ctx, id, c.a.watch().clock(), c.eventID, args.Note, t.memoryBy().actor); err != nil {
			return ai.ToolResult{}, attrs, err
		}
		return ai.ToolResult{
			Text:    toJSONText(map[string]any{"id": "instruction:" + id, "done": true}),
			Summary: "Marked a standing instruction as done",
		}, attrs, nil
	}
	return tool
}

// talkWithTool is the talk_with tool: the assistant starts a spoken
// conversation at a camera. It is not one of a conversation's own tools.
var talkWithTool = aiTool{
	def: ai.ToolDef{
		Name: "talk_with",
		Description: "Start a short spoken conversation with whoever is at a camera that has a loudspeaker and a microphone. " +
			"You give the first thing to say; after that the recorder listens and a quick voice assistant answers for you, " +
			"under fixed rules (it never says who is home and can pass a message to the owner). " +
			"Use speak instead to say one thing without listening. " +
			"The conversation runs on its own: this returns as soon as it has started, and its transcript is kept on an event.",
		Properties: map[string]any{
			"camera":  prop("string", "The camera id."),
			"opening": prop("string", "The first thing to say, one or two short sentences. At most 300 characters."),
		},
		Required: []string{"camera", "opening"},
	},
	perm:         rbac.PermCameraTalk,
	run:          toolTalkWith,
	acts:         true,
	afterRestart: talkWithAfterRestart,
}

// talkWithAfterRestart is the rule for a talk_with call that had
// started and has no result: a conversation is never resumed, and never
// started again because of a cut.
func talkWithAfterRestart(ctx context.Context, t *aiToolbox, c *store.AIToolCall) aiSettled {
	var args struct{ Camera, Opening string }
	name := "a camera"
	if decodeToolInput(json.RawMessage(c.InputJSON), &args) == nil {
		name, _ = t.guardCutCamera(ctx, args.Camera)
	}
	return aiSettled{
		Text: "The recorder restarted while a conversation through " + name + " was being started. " +
			"The conversation, if it had started, was ended. Do not start it again because of the cut. " +
			"If something still needs saying, look first.",
		Outcome: store.AICallUnknown,
	}
}

func toolTalkWith(ctx context.Context, t *aiToolbox, in json.RawMessage) (ai.ToolResult, map[string]string, error) {
	var args struct{ Camera, Opening string }
	if err := decodeToolInput(in, &args); err != nil {
		return ai.ToolResult{}, nil, err
	}
	attrs := map[string]string{"camera": args.Camera}
	row, name, err := t.guardCameraRow(ctx, args.Camera)
	if err != nil {
		return guardFailed(attrs, err)
	}
	opening, err := tts.Clean(args.Opening, voiceOpeningMaxChars)
	if err != nil {
		return guardFailed(attrs, errors.New("give the first thing to say"))
	}
	attrs["chars"] = strconv.Itoa(len([]rune(opening)))
	c, no := voiceBeginFn(t.api, ctx, voiceStart{
		camera: row, startedBy: defs.ConversationByAssistant, opening: opening,
		actor: voiceActor{kind: defs.AuditActorKindAI, id: t.actorID, sourceIP: t.sourceIP},
	})
	if no != nil {
		if no.code == "failed" {
			return guardFailed(attrs, errors.New(no.sentence))
		}
		attrs["result"] = no.code
		text := no.sentence + " No conversation was started and nothing was said."
		if no.code == "not_installed" {
			text += " Use speak to say one thing instead."
		}
		return ai.ToolResult{Text: text, Summary: "No conversation was started through " + name}, attrs, nil
	}
	attrs["result"] = "ok"
	attrs["event"] = c.eventID
	return ai.ToolResult{
		Text:    toJSONText(map[string]any{"camera": args.Camera, "started": true, "event": c.eventID}),
		Summary: "Started a conversation through " + name,
	}, attrs, nil
}
