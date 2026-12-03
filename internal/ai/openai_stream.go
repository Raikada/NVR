package ai

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
)

var errOpenAIUnfinished = errors.New("the reply stopped before it was finished")

// openAIReply is one streamed reply as the server sent it, before it
// is turned into a Turn.
type openAIReply struct {
	text      strings.Builder
	reasoning strings.Builder
	refusal   strings.Builder
	calls     []*openAICallParts
	finish    string
	model     string
	usage     Usage
}

// openAICallParts is one tool call being put together from pieces.
type openAICallParts struct {
	id    string
	name  strings.Builder
	args  strings.Builder
	extra json.RawMessage
}

// looseString is a JSON string, or a number read as its digits (some
// servers number their tool calls). Anything else is "". Reading it
// never fails, so one odd field does not cost the whole chunk.
type looseString string

func (s *looseString) UnmarshalJSON(raw []byte) error {
	raw = bytes.TrimSpace(raw)
	switch {
	case len(raw) == 0:
		*s = ""
	case raw[0] == '"':
		*s = looseString(rawString(raw))
	case raw[0] == '-' || (raw[0] >= '0' && raw[0] <= '9'):
		*s = looseString(raw)
	default:
		*s = ""
	}
	return nil
}

// looseInt is a JSON whole number, also when it is written as 12.0 or
// "12". Anything else is not ok. Reading it never fails.
type looseInt struct {
	n  int64
	ok bool
}

func (i *looseInt) UnmarshalJSON(raw []byte) error {
	*i = looseInt{}
	text := string(bytes.TrimSpace(raw))
	if strings.HasPrefix(text, `"`) {
		text = strings.TrimSpace(rawString(json.RawMessage(text)))
	}
	if n, err := strconv.ParseInt(text, 10, 64); err == nil {
		*i = looseInt{n: n, ok: true}
		return nil
	}
	if f, err := strconv.ParseFloat(text, 64); err == nil && f == math.Trunc(f) && math.Abs(f) < 1<<53 {
		*i = looseInt{n: int64(f), ok: true}
	}
	return nil
}

// openAIChunk is one "data:" payload of the stream. Fields whose type
// differs between servers are kept raw or loose and read leniently.
type openAIChunk struct {
	Model   looseString     `json:"model"`
	Error   json.RawMessage `json:"error"`
	Choices []struct {
		Delta struct {
			Content          json.RawMessage `json:"content"`
			ReasoningContent json.RawMessage `json:"reasoning_content"`
			Refusal          json.RawMessage `json:"refusal"`
			ToolCalls        []struct {
				Index    *looseInt   `json:"index"`
				ID       looseString `json:"id"`
				Function struct {
					Name      looseString     `json:"name"`
					Arguments json.RawMessage `json:"arguments"`
				} `json:"function"`
				ExtraContent json.RawMessage `json:"extra_content"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason looseString `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens     looseInt `json:"prompt_tokens"`
		CompletionTokens looseInt `json:"completion_tokens"`
		Details          *struct {
			CachedTokens looseInt `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
	} `json:"usage"`
}

// rawString is the text of a JSON string, or "" for anything else.
func rawString(raw json.RawMessage) string {
	if len(raw) == 0 || raw[0] != '"' {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return ""
	}
	return s
}

func rawPresent(raw json.RawMessage) bool {
	return len(raw) > 0 && !bytes.Equal(raw, []byte("null"))
}

// readStream reads a chat completions stream to its end. Text is
// passed to onText as it arrives.
func (p *openAI) readStream(ctx context.Context, body io.Reader, onText func(string)) (*openAIReply, error) {
	reply := &openAIReply{}
	// byIndex maps a tool call's "index" to its place in reply.calls.
	byIndex := map[int64]int{}
	size := 0
	grow := func(n int) error {
		size += n
		if size > openAIMaxReply {
			return errors.New("the reply is too long to read")
		}
		return nil
	}

	lines := bufio.NewScanner(body)
	lines.Buffer(make([]byte, 0, 64<<10), openAIMaxLine)
	done := false
	for !done && lines.Scan() {
		payload, ok := bytes.CutPrefix(lines.Bytes(), []byte("data:"))
		if !ok {
			// A comment, an "event:" line or a blank line.
			continue
		}
		payload = bytes.TrimSpace(payload)
		if bytes.Equal(payload, []byte("[DONE]")) {
			done = true
			break
		}
		var chunk openAIChunk
		if err := json.Unmarshal(payload, &chunk); err != nil {
			// A value of a type that was not expected is left out and
			// the rest of the chunk is kept. Anything else is not JSON.
			var wrongType *json.UnmarshalTypeError
			if !errors.As(err, &wrongType) {
				continue
			}
		}
		if rawPresent(chunk.Error) {
			msg := p.showMessage(openAIMessageIn(payload))
			if msg == "" {
				return nil, errors.New("the AI server reported an error while replying")
			}
			return nil, fmt.Errorf("the AI server reported an error while replying: %s", msg)
		}
		if chunk.Model != "" {
			reply.model = string(chunk.Model)
		}
		if u := chunk.Usage; u != nil {
			cached := int64(0)
			if u.Details != nil {
				cached = min(max(u.Details.CachedTokens.n, 0), max(u.PromptTokens.n, 0))
			}
			reply.usage = Usage{
				InputTokens:     max(u.PromptTokens.n, 0) - cached,
				OutputTokens:    max(u.CompletionTokens.n, 0),
				CacheReadTokens: cached,
			}
		}
		if len(chunk.Choices) == 0 {
			continue
		}
		choice := chunk.Choices[0]
		if choice.FinishReason != "" {
			reply.finish = string(choice.FinishReason)
		}
		delta := choice.Delta
		if text := rawString(delta.Content); text != "" {
			if err := grow(len(text)); err != nil {
				return nil, err
			}
			reply.text.WriteString(text)
			if onText != nil {
				onText(text)
			}
		}
		if text := rawString(delta.ReasoningContent); text != "" {
			if err := grow(len(text)); err != nil {
				return nil, err
			}
			reply.reasoning.WriteString(text)
		}
		if text := rawString(delta.Refusal); text != "" {
			if err := grow(len(text)); err != nil {
				return nil, err
			}
			reply.refusal.WriteString(text)
		}
		for _, tc := range delta.ToolCalls {
			id, name := string(tc.ID), string(tc.Function.Name)
			var call *openAICallParts
			created := false
			switch {
			case tc.Index != nil && tc.Index.ok:
				index := tc.Index.n
				if at, ok := byIndex[index]; ok {
					call = reply.calls[at]
					// A different id at the same index is another call:
					// some servers number every call 0.
					if id != "" && call.id != "" && id != call.id {
						call = nil
					}
				}
				if call == nil {
					call, created = &openAICallParts{}, true
					byIndex[index] = len(reply.calls)
					reply.calls = append(reply.calls, call)
				}
			case id != "" || name != "" || len(reply.calls) == 0:
				// No index: each entry that names a call is a whole call.
				call, created = &openAICallParts{}, true
				reply.calls = append(reply.calls, call)
			default:
				call = reply.calls[len(reply.calls)-1]
			}
			if created {
				// Every call counts, also one with no text in it.
				if err := grow(openAICallCost); err != nil {
					return nil, err
				}
			}
			if id != "" {
				call.id = id
			}
			// Arguments are a string of JSON; a server that sends the
			// object itself is read as well.
			args := ""
			if rawPresent(tc.Function.Arguments) {
				if tc.Function.Arguments[0] == '"' {
					args = rawString(tc.Function.Arguments)
				} else {
					args = string(tc.Function.Arguments)
				}
			}
			if err := grow(len(name) + len(args) + len(tc.ExtraContent)); err != nil {
				return nil, err
			}
			call.name.WriteString(name)
			call.args.WriteString(args)
			if rawPresent(tc.ExtraContent) {
				call.extra = append(json.RawMessage(nil), tc.ExtraContent...)
			}
		}
	}
	if !done {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(lines.Err(), bufio.ErrTooLong) {
			return nil, errors.New("the AI server sent a line that is too long to read")
		}
		// The connection ended without the closing marker. A reply
		// that had already said why it ended is whole.
		if reply.finish == "" {
			return nil, errOpenAIUnfinished
		}
	}
	return reply, nil
}

// openAIArguments makes a tool call's arguments one JSON object:
// nothing becomes {}, and text that is not an object is wrapped so the
// tool refuses it and the model is told. The arguments are never
// repaired: a tool only runs on what the model really sent.
func openAIArguments(args string) string {
	args = strings.TrimSpace(args)
	if args == "" {
		return "{}"
	}
	dec := json.NewDecoder(strings.NewReader(args))
	var obj map[string]json.RawMessage
	if err := dec.Decode(&obj); err == nil && obj != nil {
		if _, err := dec.Token(); err == io.EOF {
			return args
		}
	}
	if runes := []rune(args); len(runes) > 500 {
		args = string(runes[:500])
	}
	wrapped, err := json.Marshal(map[string]string{"invalid_arguments": args})
	if err != nil {
		return `{"invalid_arguments":""}`
	}
	return string(wrapped)
}
