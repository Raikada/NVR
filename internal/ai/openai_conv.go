package ai

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
)

const (
	// openAIMaxRequests is how many requests one call may make while
	// it finds out what the server accepts.
	openAIMaxRequests = 8
	// openAIKeepPictureMessages is how many messages keep their
	// pictures; older ones lose them, so a long investigation stays
	// small on servers that never say a conversation is too long.
	openAIKeepPictureMessages = 3
	// openAILongToolResult is the length over which an old tool result
	// is removed when the conversation is too long.
	openAILongToolResult = 200

	openAIRemovedResult = "[Removed to save space.]"
	openAIBlindPicture  = "[A picture was here, but this model cannot look at pictures.]"
	openAINoReply       = "(no reply)"
	openAISchemaPrompt  = "Reply with one JSON object and nothing else: no explanation, no code fence. It must match this JSON Schema:"
)

// The ways a structured reply is asked for, from strictest to none.
const (
	openAIFormSchema = iota
	openAIFormObject
	openAIFormNone
)

// openAITooLong are the words servers use for a conversation that
// does not fit the model.
var openAITooLong = []string{
	"context length", "context_length", "context window", "maximum context", "too many tokens",
	"token limit", "prompt is too long", "input is too long", "reduce the length",
}

// openAIPart is one piece of a user message: text, or a JPEG picture.
type openAIPart struct {
	text  string
	image []byte
}

// openAIToolCall is a tool call as the history replays it.
type openAIToolCall struct {
	id, name, args string
	// extra is the call's extra_content, sent back unchanged.
	extra json.RawMessage
}

// openAIMessage is one message of the history. A user message is made
// of parts; an assistant or tool message has text.
type openAIMessage struct {
	role       string
	parts      []openAIPart
	text       string
	calls      []openAIToolCall
	toolCallID string
	// reasoning is the reasoning_content of a reply with tool calls,
	// sent back unchanged.
	reasoning string
}

func (m *openAIMessage) pictures() int {
	n := 0
	for _, part := range m.parts {
		if part.image != nil {
			n++
		}
	}
	return n
}

// replacePictures puts one text part in place of each run of
// pictures. It reports whether the message had any.
func (m *openAIMessage) replacePictures(note func(n int) string) bool {
	if m.pictures() == 0 {
		return false
	}
	out := make([]openAIPart, 0, len(m.parts))
	run := 0
	flush := func() {
		if run > 0 {
			out = append(out, openAIPart{text: note(run)})
			run = 0
		}
	}
	for _, part := range m.parts {
		if part.image != nil {
			run++
			continue
		}
		flush()
		out = append(out, part)
	}
	flush()
	m.parts = out
	return true
}

func openAIRemovedPictures(n int) string {
	return fmt.Sprintf("[%d pictures removed to save space; ask for them again if you need them.]", n)
}

func openAIBlindPictures(n int) string {
	if n == 1 {
		return openAIBlindPicture
	}
	return fmt.Sprintf("[%d pictures were here, but this model cannot look at pictures.]", n)
}

// openAIConversation keeps the history in its own form and remembers
// what the server has turned out not to accept.
type openAIConversation struct {
	p        *openAI
	cfg      ConversationConfig
	messages []openAIMessage
	// question is the index of the user message being answered.
	question int
	// callSeq numbers tool calls the server gave no id.
	callSeq int

	// What the server refused, for the rest of the conversation.
	noPictures      bool
	noStreamOptions bool
	// effort is the reasoning effort still being sent.
	effort string
	// form is the way a structured reply is asked for.
	form int
	// plainRetried: the one retry without optional fields was used.
	plainRetried bool
}

// openAISent is what one request carried, for reading a refusal.
type openAISent struct {
	pictures       bool
	tools          bool
	streamOptions  bool
	responseFormat bool
	effort         string
}

// openAIReplay is Turn.Replay of this adapter: what a reply with tool
// calls must carry when it is sent again.
type openAIReplay struct {
	Reasoning string                     `json:"reasoning,omitempty"`
	Extra     map[string]json.RawMessage `json:"extra,omitempty"`
}

// openAIMadeCallID reads the number of an id of the form finish makes
// for a call the server gave no id ("call_7").
func openAIMadeCallID(id string) (int, bool) {
	digits, ok := strings.CutPrefix(id, "call_")
	if !ok || len(digits) > 9 {
		return 0, false
	}
	n, err := strconv.Atoi(digits)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

// load puts a history into the conversation in its own form.
func (c *openAIConversation) load(history []Message) {
	for i := range history {
		m := &history[i]
		switch m.Role {
		case RoleUser:
			c.question = len(c.messages)
			c.messages = append(c.messages, c.userMessage(m.Text, m.Images))
		case RoleAssistant:
			msg := openAIMessage{role: "assistant", text: m.Text}
			var replay openAIReplay
			if len(m.Replay) > 0 {
				// A replay this adapter did not write is left out.
				if json.Unmarshal(m.Replay, &replay) != nil {
					replay = openAIReplay{}
				}
			}
			for _, call := range m.ToolCalls {
				args := string(call.Input)
				if strings.TrimSpace(args) == "" {
					args = "{}"
				}
				entry := openAIToolCall{id: call.ID, name: call.Name, args: args}
				// Ids made here later must be new: one that repeats an
				// id of the history would be taken for that earlier call.
				if n, ok := openAIMadeCallID(call.ID); ok && n > c.callSeq {
					c.callSeq = n
				}
				if extra := replay.Extra[call.ID]; rawPresent(extra) {
					entry.extra = extra
				}
				msg.calls = append(msg.calls, entry)
			}
			if len(msg.calls) > 0 {
				msg.reasoning = replay.Reasoning
			} else if msg.text == "" {
				msg.text = openAINoReply
			}
			c.messages = append(c.messages, msg)
		case RoleTool:
			if i > 0 && len(history[i-1].ToolCalls) == len(m.Results) {
				c.addToolResults(history[i-1].ToolCalls, m.Results)
			}
		}
	}
	c.keepPictures(openAIKeepPictureMessages)
}

// userMessage is a user message: the text, then its pictures.
func (c *openAIConversation) userMessage(text string, images [][]byte) openAIMessage {
	msg := openAIMessage{role: "user", parts: []openAIPart{{text: text}}}
	for _, jpg := range images {
		if c.noPictures {
			msg.parts = append(msg.parts, openAIPart{text: openAIBlindPicture})
			continue
		}
		msg.parts = append(msg.parts, openAIPart{image: jpg})
	}
	return msg
}

// addToolResults answers tool calls, one tool message each, in order.
// calls and results have the same length.
func (c *openAIConversation) addToolResults(calls []ToolCall, results []ToolResult) {
	// This protocol takes no pictures in a tool result, so they follow
	// in one user message that says which call each set belongs to.
	follow := openAIMessage{role: "user"}
	for i, call := range calls {
		res := results[i]
		text := res.Text
		if text == "" {
			text = "(no output)"
		}
		if res.IsError {
			text = "Error: " + text
		}
		if n := len(res.Images); n > 0 {
			if c.noPictures {
				text += fmt.Sprintf("\n[This returned %d pictures, but this model cannot look at pictures.]", n)
			} else {
				text += fmt.Sprintf("\n[The %d pictures this returned are in the next message.]", n)
				follow.parts = append(follow.parts,
					openAIPart{text: fmt.Sprintf("Pictures from %s (call %s):", call.Name, call.ID)})
				for _, jpg := range res.Images {
					follow.parts = append(follow.parts, openAIPart{image: jpg})
				}
			}
		}
		c.messages = append(c.messages, openAIMessage{role: "tool", toolCallID: call.ID, text: text})
	}
	if len(follow.parts) > 0 {
		c.messages = append(c.messages, follow)
	}
}

func (c *openAIConversation) SendUser(ctx context.Context, text string, onText func(string)) (*Turn, error) {
	return c.SendUserImages(ctx, text, nil, onText)
}

func (c *openAIConversation) SendUserImages(
	ctx context.Context, text string, images [][]byte, onText func(string),
) (*Turn, error) {
	if c.cfg.Model == "" {
		return nil, ErrNoModel
	}
	c.question = len(c.messages)
	c.messages = append(c.messages, c.userMessage(text, images))
	c.keepPictures(openAIKeepPictureMessages)
	return c.run(ctx, onText)
}

func (c *openAIConversation) SendToolResults(
	ctx context.Context, calls []ToolCall, results []ToolResult, onText func(string),
) (*Turn, error) {
	if len(calls) != len(results) {
		return nil, errors.New("one result is needed for every tool call")
	}
	if c.cfg.Model == "" {
		return nil, ErrNoModel
	}
	c.addToolResults(calls, results)
	c.keepPictures(openAIKeepPictureMessages)
	return c.run(ctx, onText)
}

// Continue sends the history again as it is: this protocol has no
// paused turn.
func (c *openAIConversation) Continue(ctx context.Context, onText func(string)) (*Turn, error) {
	if c.cfg.Model == "" {
		return nil, ErrNoModel
	}
	return c.run(ctx, onText)
}

// run gets the model's next reply. For a structured conversation it
// also cleans the reply and, when the reply is not the object asked
// for, asks once more.
func (c *openAIConversation) run(ctx context.Context, onText func(string)) (*Turn, error) {
	tooLong := 0
	turn, err := c.exchange(ctx, onText, &tooLong)
	if err != nil || c.cfg.Output == nil || turn.Stop != StopEnd {
		return turn, err
	}
	cleaned := openAICleanJSON(turn.Text)
	_, checkErr := CheckObject(*c.cfg.Output, cleaned)
	if checkErr == nil {
		turn.Text = cleaned
		return turn, nil
	}
	c.messages = append(c.messages, openAIMessage{role: "user", parts: []openAIPart{{
		text: fmt.Sprintf("That reply could not be used: %s. Reply again with only the JSON object.", checkErr),
	}}})
	second, err := c.exchange(ctx, onText, &tooLong)
	if err != nil {
		// The first request was still used: say so with the error.
		return nil, &spentError{err: err, usage: turn.Usage, model: turn.Model}
	}
	second.Usage.Add(turn.Usage)
	if second.Stop == StopEnd {
		second.Text = openAICleanJSON(second.Text)
	}
	return second, nil
}

// exchange sends the history and reads the reply, stepping down each
// time the server refuses something it turns out not to accept.
func (c *openAIConversation) exchange(ctx context.Context, onText func(string), tooLong *int) (*Turn, error) {
	var refused error
	for range openAIMaxRequests {
		body, sent, err := c.request()
		if err != nil {
			return nil, err
		}
		resp, err := c.p.do(ctx, http.MethodPost, "/chat/completions", body, true)
		if err != nil {
			return nil, err
		}
		switch resp.StatusCode {
		case http.StatusOK:
			reply, err := c.p.readStream(ctx, resp.Body, onText)
			resp.Body.Close() //nolint:errcheck
			if err != nil {
				if errors.Is(err, errOpenAIUnfinished) && ctx.Err() == nil {
					// The connection broke while the reply was coming.
					err = Temporary(err)
				}
				return nil, err
			}
			return c.finish(reply), nil
		case http.StatusBadRequest, http.StatusUnprocessableEntity, http.StatusRequestEntityTooLarge:
			msg := openAIErrorMessage(resp)
			if c.cfg.Output == nil {
				// A conversation is never trimmed here: whoever runs it
				// decides what to leave out, and has to know which of the
				// two limits was hit.
				if resp.StatusCode == http.StatusRequestEntityTooLarge {
					return nil, ErrRequestTooLarge
				}
				if containsAny(strings.ToLower(msg), openAITooLong...) {
					return nil, ErrContextTooLong
				}
			}
			refused = c.p.statusError(resp.StatusCode, msg, true)
			retry, err := c.stepDown(resp.StatusCode, strings.ToLower(msg), sent, tooLong)
			if err == ErrNoTools { //nolint:errorlint // stepDown returns the bare value
				// Keep what the server said: it may have refused the
				// tools for a reason other than not knowing them.
				if shown := c.p.showMessage(msg); shown != "" {
					err = fmt.Errorf("%w (the server said: %s)", ErrNoTools, shown)
				}
			}
			if err != nil {
				return nil, err
			}
			if !retry {
				return nil, refused
			}
		default:
			err := c.p.statusError(resp.StatusCode, openAIErrorMessage(resp), true)
			if openAIRetryable(resp.StatusCode) && ctx.Err() == nil {
				// It was tried once more already; it may still pass.
				err = Temporary(err)
			}
			return nil, err
		}
	}
	return nil, refused
}

func containsAny(s string, words ...string) bool {
	for _, word := range words {
		if strings.Contains(s, word) {
			return true
		}
	}
	return false
}

// stepDown reads a refusal and changes what the next request sends.
// The first rule that applies is used. It reports whether to try
// again; an error ends the call with that error.
func (c *openAIConversation) stepDown(status int, m string, sent openAISent, tooLong *int) (bool, error) {
	switch {
	case status == http.StatusRequestEntityTooLarge || containsAny(m, openAITooLong...):
		// Only a structured call comes here: it has no one above it to
		// shorten what it sends. Each time, the next step that still
		// changes something.
		if *tooLong < 1 {
			*tooLong = 1
			if c.trimOld() {
				return true, nil
			}
		}
		if *tooLong < 2 {
			*tooLong = 2
			if c.dropBeforeQuestion() {
				return true, nil
			}
		}
		return false, ErrContextTooLong

	case sent.pictures && containsAny(m, "image", "vision", "multimodal", "multi-modal"):
		c.noPictures = true
		for i := range c.messages {
			c.messages[i].replacePictures(openAIBlindPictures)
		}
		return true, nil

	case sent.responseFormat && containsAny(m, "response_format", "json_schema", "json_object", "structured", "schema"):
		c.form++
		return true, nil

	case sent.streamOptions && containsAny(m, "stream_options", "include_usage"):
		c.noStreamOptions = true
		return true, nil

	case sent.effort != "" && containsAny(m, "reasoning", "effort", "thinking"):
		if sent.effort == "xhigh" && containsAny(m, "xhigh", "supported values") {
			c.effort = "high"
		} else {
			c.effort = ""
		}
		return true, nil

	case sent.tools && containsAny(m, "tool", "function"):
		// No retry without tools: an assistant that cannot look at
		// anything must not answer as if it had.
		return false, ErrNoTools

	case !c.plainRetried && (sent.streamOptions || sent.effort != "" || sent.responseFormat):
		// The server did not say what it disliked. Once, try without
		// the fields a server may not know.
		c.plainRetried = true
		c.noStreamOptions = true
		c.effort = ""
		c.form = openAIFormNone
		return true, nil
	}
	return false, nil
}

// keepPictures leaves pictures only in the newest n messages that
// have any. It reports whether anything changed.
func (c *openAIConversation) keepPictures(n int) bool {
	changed := false
	for i := len(c.messages) - 1; i >= 0; i-- {
		if c.messages[i].pictures() == 0 {
			continue
		}
		if n > 0 {
			n--
			continue
		}
		c.messages[i].replacePictures(openAIRemovedPictures)
		changed = true
	}
	return changed
}

// trimOld is the first answer to a conversation that is too long:
// pictures stay only in the newest message that has them, and long
// tool results from before the newest round of tool calls are removed.
// Messages are never removed, so calls and results stay paired.
func (c *openAIConversation) trimOld() bool {
	changed := c.keepPictures(1)
	newest := len(c.messages)
	for i := len(c.messages) - 1; i >= 0; i-- {
		if c.messages[i].role == "assistant" && len(c.messages[i].calls) > 0 {
			newest = i
			break
		}
	}
	for i := 0; i < newest && i < len(c.messages); i++ {
		m := &c.messages[i]
		if m.role == "tool" && len(m.text) > openAILongToolResult {
			m.text = openAIRemovedResult
			changed = true
		}
	}
	return changed
}

// dropBeforeQuestion is the second answer: everything before the
// question being answered goes. What follows the question is whole
// rounds, so calls and results stay paired.
func (c *openAIConversation) dropBeforeQuestion() bool {
	if c.question <= 0 || c.question >= len(c.messages) {
		return false
	}
	c.messages = append([]openAIMessage(nil), c.messages[c.question:]...)
	c.question = 0
	return true
}

// openAISchema is a JSON Schema for an object with these properties.
func openAISchema(properties map[string]any, required []string) map[string]any {
	if properties == nil {
		properties = map[string]any{}
	}
	if required == nil {
		required = []string{}
	}
	return map[string]any{
		"type":                 "object",
		"properties":           properties,
		"required":             required,
		"additionalProperties": false,
	}
}

// openAIStrict reports whether a schema can be sent as strict: every
// property is required and none is an object or a list.
func openAIStrict(out *OutputSchema) bool {
	required := make(map[string]bool, len(out.Required))
	for _, key := range out.Required {
		required[key] = true
	}
	for key, prop := range out.Properties {
		if !required[key] {
			return false
		}
		if p, ok := prop.(map[string]any); ok {
			if typ, _ := p["type"].(string); typ == "object" || typ == "array" {
				return false
			}
		}
	}
	return true
}

// request builds the body of the next request from the history and
// from what the server has accepted so far.
func (c *openAIConversation) request() ([]byte, openAISent, error) {
	var sent openAISent
	messages := make([]any, 0, len(c.messages)+1)

	system := c.cfg.System
	var schema map[string]any
	if out := c.cfg.Output; out != nil {
		schema = openAISchema(out.Properties, out.Required)
		compact, err := json.Marshal(schema)
		if err != nil {
			return nil, sent, fmt.Errorf("the reply's schema cannot be sent: %w", err)
		}
		if system != "" {
			system += "\n\n"
		}
		system += openAISchemaPrompt + "\n" + string(compact)
	}
	if system != "" {
		messages = append(messages, map[string]any{"role": "system", "content": system})
	}

	for i := range c.messages {
		m := &c.messages[i]
		switch m.role {
		case "user":
			if m.pictures() == 0 {
				texts := make([]string, len(m.parts))
				for j, part := range m.parts {
					texts[j] = part.text
				}
				messages = append(messages, map[string]any{"role": "user", "content": strings.Join(texts, "\n")})
				continue
			}
			sent.pictures = true
			parts := make([]any, len(m.parts))
			for j, part := range m.parts {
				if part.image == nil {
					parts[j] = map[string]any{"type": "text", "text": part.text}
					continue
				}
				parts[j] = map[string]any{"type": "image_url", "image_url": map[string]any{
					"url": "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(part.image),
				}}
			}
			messages = append(messages, map[string]any{"role": "user", "content": parts})
		case "assistant":
			msg := map[string]any{"role": "assistant", "content": nil}
			if m.text != "" {
				msg["content"] = m.text
			}
			if len(m.calls) > 0 {
				calls := make([]any, len(m.calls))
				for j, call := range m.calls {
					entry := map[string]any{
						"id": call.id, "type": "function",
						"function": map[string]any{"name": call.name, "arguments": call.args},
					}
					if call.extra != nil {
						entry["extra_content"] = call.extra
					}
					calls[j] = entry
				}
				msg["tool_calls"] = calls
				if m.reasoning != "" {
					msg["reasoning_content"] = m.reasoning
				}
			}
			messages = append(messages, msg)
		case "tool":
			messages = append(messages, map[string]any{"role": "tool", "tool_call_id": m.toolCallID, "content": m.text})
		}
	}

	body := map[string]any{"model": c.cfg.Model, "messages": messages, "stream": true}
	if !c.noStreamOptions {
		body["stream_options"] = map[string]any{"include_usage": true}
		sent.streamOptions = true
	}
	if len(c.cfg.Tools) > 0 {
		tools := make([]any, len(c.cfg.Tools))
		for i, t := range c.cfg.Tools {
			tools[i] = map[string]any{"type": "function", "function": map[string]any{
				"name": t.Name, "description": t.Description,
				"parameters": openAISchema(t.Properties, t.Required),
			}}
		}
		body["tools"] = tools
		sent.tools = true
	}
	if c.effort != "" {
		body["reasoning_effort"] = c.effort
		sent.effort = c.effort
	}
	if schema != nil {
		switch c.form {
		case openAIFormSchema:
			body["response_format"] = map[string]any{"type": "json_schema", "json_schema": map[string]any{
				"name": "reply", "strict": openAIStrict(c.cfg.Output), "schema": schema,
			}}
			sent.responseFormat = true
		case openAIFormObject:
			body["response_format"] = map[string]any{"type": "json_object"}
			sent.responseFormat = true
		}
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, sent, fmt.Errorf("the request cannot be written: %w", err)
	}
	return raw, sent, nil
}

// finish turns a reply into a Turn and puts it in the history in the
// form the next request replays.
func (c *openAIConversation) finish(reply *openAIReply) *Turn {
	turn := &Turn{Text: reply.text.String(), Model: reply.model, Usage: reply.usage}
	if turn.Model == "" {
		turn.Model = c.cfg.Model
	}
	var calls []openAIToolCall
	// Every call of one reply gets its own id: a server may send none,
	// or the same one twice, and a result is matched to its call by id.
	used := map[string]bool{}
	for _, parts := range reply.calls {
		name := strings.TrimSpace(parts.name.String())
		if name == "" {
			continue
		}
		id := parts.id
		for id == "" || used[id] {
			c.callSeq++
			id = fmt.Sprintf("call_%d", c.callSeq)
		}
		used[id] = true
		calls = append(calls, openAIToolCall{
			id: id, name: name, args: openAIArguments(parts.args.String()), extra: parts.extra,
		})
	}
	switch {
	case reply.finish == "length":
		turn.Stop = StopMaxTokens
	case reply.finish == "content_filter" || reply.refusal.Len() > 0:
		turn.Stop = StopRefusal
	case len(calls) > 0:
		turn.Stop = StopToolUse
	default:
		turn.Stop = StopEnd
	}
	if turn.Stop != StopToolUse {
		// Calls of a reply that was cut off or declined are not run,
		// so they must not be in the history either: a call with no
		// result would make the next request invalid.
		calls = nil
	}
	msg := openAIMessage{role: "assistant", text: turn.Text, calls: calls}
	for _, call := range calls {
		turn.ToolCalls = append(turn.ToolCalls, ToolCall{ID: call.id, Name: call.name, Input: json.RawMessage(call.args)})
	}
	if len(calls) > 0 {
		msg.reasoning = reply.reasoning.String()
		replay := openAIReplay{Reasoning: msg.reasoning}
		for _, call := range calls {
			if call.extra != nil {
				if replay.Extra == nil {
					replay.Extra = map[string]json.RawMessage{}
				}
				replay.Extra[call.id] = call.extra
			}
		}
		if replay.Reasoning != "" || replay.Extra != nil {
			if raw, err := json.Marshal(replay); err == nil {
				turn.Replay = raw
			}
		}
	} else if msg.text == "" {
		msg.text = openAINoReply
	}
	c.messages = append(c.messages, msg)
	return turn
}

// openAICleanJSON takes the JSON object out of a reply that wraps it
// in a code fence or in prose. No value is changed.
func openAICleanJSON(text string) string {
	text = strings.TrimSpace(text)
	if strings.HasPrefix(text, "```") {
		// The fence's first line may name a language.
		if _, rest, ok := strings.Cut(text, "\n"); ok {
			text = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(rest), "```"))
		}
	}
	if strings.HasPrefix(text, "{") && strings.HasSuffix(text, "}") {
		return text
	}
	start := strings.IndexByte(text, '{')
	if start < 0 {
		return text
	}
	depth, inString, escaped := 0, false, false
	for i := start; i < len(text); i++ {
		ch := text[i]
		switch {
		case escaped:
			escaped = false
		case inString:
			if ch == '\\' {
				escaped = true
			} else if ch == '"' {
				inString = false
			}
		case ch == '"':
			inString = true
		case ch == '{':
			depth++
		case ch == '}':
			depth--
			if depth == 0 {
				return text[start : i+1]
			}
		}
	}
	return text
}
