package ai

import (
	"encoding/json"
	"errors"
	"fmt"
)

// Role says who a Message is from.
type Role string

// The roles of a history.
const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

// Message is one entry of a conversation's history in a form every
// adapter can build its own history from.
type Message struct {
	Role Role
	Text string
	// Images are pictures of a user message. They exist in memory only.
	Images [][]byte
	// ToolCalls are the calls an assistant message asked for.
	ToolCalls []ToolCall
	// Replay is the assistant message's Turn.Replay.
	Replay json.RawMessage
	// Results answer the calls of the assistant message just before a
	// RoleTool message, one each, in the same order.
	Results []ToolResult
}

// CheckHistory reports why a history cannot be sent, or nil.
func CheckHistory(h []Message) error {
	if len(h) == 0 {
		return nil
	}
	if h[0].Role != RoleUser {
		return errors.New("a history must start with a user message")
	}
	for i := range h {
		m := &h[i]
		at := fmt.Sprintf("message %d", i+1)
		// open is how many calls the message before this one left to answer.
		open := 0
		if i > 0 && h[i-1].Role == RoleAssistant {
			open = len(h[i-1].ToolCalls)
		}
		if open > 0 && m.Role != RoleTool {
			return fmt.Errorf("%s: the tool calls before it have no results", at)
		}
		if m.Role != RoleUser && len(m.Images) > 0 {
			return fmt.Errorf("%s: only a user message has pictures", at)
		}
		if m.Role != RoleAssistant && len(m.ToolCalls) > 0 {
			return fmt.Errorf("%s: only an assistant message has tool calls", at)
		}
		if m.Role != RoleTool && len(m.Results) > 0 {
			return fmt.Errorf("%s: only a tool message has results", at)
		}
		switch m.Role {
		case RoleUser:
			if i > 0 && h[i-1].Role == RoleUser {
				return fmt.Errorf("%s: two user messages follow each other", at)
			}
		case RoleAssistant:
			if m.Text == "" && len(m.ToolCalls) == 0 {
				return fmt.Errorf("%s: an assistant message needs text or tool calls", at)
			}
			seen := make(map[string]bool, len(m.ToolCalls))
			for _, call := range m.ToolCalls {
				if call.ID == "" {
					return fmt.Errorf("%s: a tool call has no id", at)
				}
				if seen[call.ID] {
					return fmt.Errorf("%s: two tool calls have the id %q", at, call.ID)
				}
				seen[call.ID] = true
			}
		case RoleTool:
			if open == 0 {
				return fmt.Errorf("%s: results with no tool calls before them", at)
			}
			if len(m.Results) != open {
				return fmt.Errorf("%s: %d results for %d tool calls", at, len(m.Results), open)
			}
		default:
			return fmt.Errorf("%s: unknown role %q", at, m.Role)
		}
	}
	return nil
}
