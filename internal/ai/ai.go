// Package ai is the recorder's side of the AI assistant: provider
// adapters and the conversation loop. The recorder holds the provider
// keys and makes every call; the client never talks to a provider.
//
// Tools and the system prompt are defined once (by the API layer,
// which owns the data they read) and translated by each adapter.
package ai

import (
	"context"
	"encoding/json"
	"errors"
)

// ProviderKind names a provider adapter.
type ProviderKind string

// The adapters built in.
const (
	ProviderAnthropic        ProviderKind = "anthropic"
	ProviderOpenAICompatible ProviderKind = "openai_compatible"
)

// Why an OpenAI-compatible call could not be made although the server
// answered.
var (
	// ErrNoTools: the model or server cannot call tools and the
	// conversation has tools.
	ErrNoTools = errors.New("this model cannot use tools, which the assistant needs; choose another model on the Extensions page")
	// ErrNoModel: the conversation was given no model.
	ErrNoModel = errors.New("no model is chosen for the assistant; choose one on the Extensions page")
	// ErrContextTooLong: the conversation holds more than the model can
	// read at once.
	ErrContextTooLong = errors.New("this conversation is too long for the model; start a new one, or choose a model that can read more at once")
	// ErrRequestTooLarge: the provider refused the request for its size in
	// bytes (HTTP 413). That is about pictures, not about how much the
	// model can read; ErrContextTooLong is the other one.
	ErrRequestTooLarge = errors.New("the request is too large for the provider")
)

// ErrTemporary marks a failure that may pass by itself: rate limiting,
// a provider fault, a broken connection. An error is never temporary
// once the context it was made under has ended.
var ErrTemporary = errors.New("temporary failure")

// temporaryError carries ErrTemporary without changing the text.
type temporaryError struct{ err error }

func (e *temporaryError) Error() string { return e.err.Error() }

func (e *temporaryError) Unwrap() []error { return []error{e.err, ErrTemporary} }

// Temporary wraps err so errors.Is(err, ErrTemporary) holds; its text is unchanged.
func Temporary(err error) error {
	if err == nil || errors.Is(err, ErrTemporary) {
		return err
	}
	return &temporaryError{err: err}
}

// markedError carries a second error to be found with errors.Is while
// keeping the text of the first.
type markedError struct{ err, mark error }

func (e *markedError) Error() string { return e.err.Error() }

func (e *markedError) Unwrap() []error { return []error{e.err, e.mark} }

// marked returns err with mark added for errors.Is; its text is unchanged.
func marked(err, mark error) error { return &markedError{err: err, mark: mark} }

// ToolDef describes one tool to the model.
type ToolDef struct {
	Name        string
	Description string
	// Properties is the JSON Schema "properties" object of the input.
	Properties map[string]any
	Required   []string
}

// ToolCall is the model asking for a tool.
type ToolCall struct {
	ID    string
	Name  string
	Input json.RawMessage
}

// ToolResult is what a tool returned.
type ToolResult struct {
	// Text is what the model reads.
	Text string
	// Images are JPEG pictures the model looks at, in order.
	Images [][]byte
	// IsError marks a failed call; Text then says why.
	IsError bool
	// Summary is the short line the client shows for the call
	// ("Looked at 16 frames from Driveway, 14:00–14:10").
	Summary string
	// Frames is how many recorded pictures the call returned.
	Frames int
}

// Usage is what one or more model calls consumed.
type Usage struct {
	InputTokens      int64 `json:"input_tokens"`
	OutputTokens     int64 `json:"output_tokens"`
	CacheReadTokens  int64 `json:"cache_read_tokens"`
	CacheWriteTokens int64 `json:"cache_write_tokens"`
}

// Add accumulates usage.
func (u *Usage) Add(o Usage) {
	u.InputTokens += o.InputTokens
	u.OutputTokens += o.OutputTokens
	u.CacheReadTokens += o.CacheReadTokens
	u.CacheWriteTokens += o.CacheWriteTokens
}

// StopReason is why a model turn ended.
type StopReason string

// Stop reasons the loop tells apart.
const (
	StopEnd       StopReason = "end"
	StopToolUse   StopReason = "tool_use"
	StopMaxTokens StopReason = "max_tokens"
	StopRefusal   StopReason = "refusal"
	StopPause     StopReason = "pause"
)

// Turn is one finished reply of the model.
type Turn struct {
	Text      string
	ToolCalls []ToolCall
	Stop      StopReason
	Usage     Usage
	// Model is the model that answered; it differs from the one asked
	// for when the provider fell back to another.
	Model string
	// Replay is whatever the adapter must be given back to send this
	// reply again in a rebuilt conversation, in its own form. Empty
	// when it needs nothing. It never holds reasoning the provider
	// binds to the conversation it came from.
	Replay json.RawMessage
}

// ModelInfo is one model a connection can use.
type ModelInfo struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name"`
}

// ConversationConfig sets up a conversation.
type ConversationConfig struct {
	Model  string
	System string
	Tools  []ToolDef
	// Effort is the provider's reasoning effort; empty leaves the
	// provider default.
	Effort string
	// Output, when set, makes every reply one JSON object of this
	// shape instead of prose. It is for a job that reads the reply
	// with code; such a conversation is given no tools.
	Output *OutputSchema
	// History is what the conversation already holds. It has passed
	// CheckHistory. When it ends with an assistant message that has tool
	// calls, the next call must be SendToolResults for exactly those
	// calls; otherwise it is SendUser, SendUserImages or Continue.
	History []Message
}

// OutputSchema describes the JSON object a structured reply must be.
type OutputSchema struct {
	// Properties is the JSON Schema "properties" object.
	Properties map[string]any
	Required   []string
}

// Conversation is one running exchange with a model. The adapter
// keeps the history in the provider's own form, so anything the
// provider needs replayed unchanged (reasoning blocks) is.
//
// A send that fails has still added its message to the history;
// Continue sends the history again as it is.
type Conversation interface {
	// SendUser adds a user message and streams the model's reply.
	SendUser(ctx context.Context, text string, onText func(delta string)) (*Turn, error)
	// SendUserImages is SendUser with JPEG pictures the model looks
	// at, in order, after the text.
	SendUserImages(ctx context.Context, text string, images [][]byte, onText func(delta string)) (*Turn, error)
	// SendToolResults answers the tool calls of the last turn, in the
	// same order, and streams the model's next reply.
	SendToolResults(ctx context.Context, calls []ToolCall, results []ToolResult, onText func(delta string)) (*Turn, error)
	// Continue resumes a turn the provider paused.
	Continue(ctx context.Context, onText func(delta string)) (*Turn, error)
}

// Provider is one connection to a model provider.
type Provider interface {
	// ListModels lists the models the key can use. It is the cheap
	// call that checks a key.
	ListModels(ctx context.Context) ([]ModelInfo, error)
	NewConversation(cfg ConversationConfig) Conversation
}

// ErrUnknownProvider is returned for a provider with no adapter.
var ErrUnknownProvider = errors.New("unknown AI provider")

// NewProvider returns the adapter for a provider. For Anthropic,
// baseURL may be empty for the provider's own endpoint. An
// OpenAI-compatible server needs baseURL (models are at baseURL +
// "/models", chat at baseURL + "/chat/completions") and may need no key.
func NewProvider(kind ProviderKind, apiKey, baseURL string) (Provider, error) {
	switch kind {
	case ProviderAnthropic:
		return newClaude(apiKey, baseURL), nil
	case ProviderOpenAICompatible:
		p, err := newOpenAI(apiKey, baseURL)
		if err != nil {
			return nil, err
		}
		return p, nil
	}
	return nil, ErrUnknownProvider
}
