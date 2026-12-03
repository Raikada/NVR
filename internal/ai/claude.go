package ai

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

// claudeMaxTokens is the output cap of one streamed reply.
const claudeMaxTokens = 32000

// claude is the Anthropic adapter. It uses the Messages API with
// prompt caching, server-side refusal fallback and clearing of old
// tool results, so a long investigation does not carry every frame
// it ever looked at.
type claude struct {
	client anthropic.Client
}

func newClaude(apiKey, baseURL string) *claude {
	opts := []option.RequestOption{option.WithAPIKey(apiKey)}
	if baseURL != "" {
		opts = append(opts, option.WithBaseURL(baseURL))
	}
	return &claude{client: anthropic.NewClient(opts...)}
}

// ListModels implements Provider.
func (c *claude) ListModels(ctx context.Context) ([]ModelInfo, error) {
	var out []ModelInfo
	pager := c.client.Models.ListAutoPaging(ctx, anthropic.ModelListParams{})
	for pager.Next() {
		m := pager.Current()
		out = append(out, ModelInfo{ID: m.ID, DisplayName: m.DisplayName})
	}
	if err := pager.Err(); err != nil {
		return nil, describeClaudeError(ctx, err)
	}
	return out, nil
}

// NewConversation implements Provider.
func (c *claude) NewConversation(cfg ConversationConfig) Conversation {
	conv := &claudeConversation{client: c.client, cfg: cfg}
	for i, t := range cfg.Tools {
		tool := anthropic.BetaToolParam{
			Name:        t.Name,
			Description: anthropic.String(t.Description),
			InputSchema: anthropic.BetaToolInputSchemaParam{
				Properties:  t.Properties,
				Required:    t.Required,
				ExtraFields: map[string]any{"additionalProperties": false},
			},
		}
		// Tools render before the system prompt; a breakpoint on the
		// last one caches the whole list.
		if i == len(cfg.Tools)-1 {
			tool.CacheControl = anthropic.NewBetaCacheControlEphemeralParam()
		}
		conv.tools = append(conv.tools, anthropic.BetaToolUnionParam{OfTool: &tool})
	}
	conv.messages = claudeHistory(cfg.History)
	return conv
}

// claudeNoReply stands for a reply that had no text.
const claudeNoReply = "(no reply)"

// claudeHistory builds the messages of a history. Reasoning is never
// part of it: the provider binds reasoning to the conversation it was
// written in, and accepts a history from which all of it is removed.
func claudeHistory(history []Message) []anthropic.BetaMessageParam {
	var out []anthropic.BetaMessageParam
	// results are the blocks of a tool message waiting to see whether
	// a user message follows: the two go out as one message.
	var results []anthropic.BetaContentBlockParamUnion
	flush := func() {
		if len(results) > 0 {
			out = append(out, anthropic.NewBetaUserMessage(results...))
			results = nil
		}
	}
	for i := range history {
		m := &history[i]
		switch m.Role {
		case RoleUser:
			blocks := claudeUserBlocks(m.Text, m.Images)
			if m.Text == "" && len(results)+len(m.Images) > 0 {
				// The provider takes no empty text block.
				blocks = blocks[1:]
			}
			blocks = append(results, blocks...)
			results = nil
			out = append(out, anthropic.NewBetaUserMessage(blocks...))
		case RoleAssistant:
			flush()
			var blocks []anthropic.BetaContentBlockParamUnion
			if strings.TrimSpace(m.Text) != "" {
				// The provider takes no text block that is empty or only
				// white space.
				blocks = append(blocks, anthropic.NewBetaTextBlock(m.Text))
			}
			for _, call := range m.ToolCalls {
				input := call.Input
				if len(input) == 0 || !json.Valid(input) {
					input = json.RawMessage(`{}`)
				}
				blocks = append(blocks, anthropic.NewBetaToolUseBlock(call.ID, input, call.Name))
			}
			if len(blocks) == 0 {
				blocks = append(blocks, anthropic.NewBetaTextBlock(claudeNoReply))
			}
			out = append(out, anthropic.BetaMessageParam{OfAssistant: &anthropic.BetaAssistantMessageParam{Content: blocks}})
		case RoleTool:
			flush()
			if i > 0 {
				results = claudeResultBlocks(history[i-1].ToolCalls, m.Results)
			}
		}
	}
	flush()
	return out
}

// claudeUserBlocks is a user message: the text, then its pictures.
func claudeUserBlocks(text string, images [][]byte) []anthropic.BetaContentBlockParamUnion {
	blocks := make([]anthropic.BetaContentBlockParamUnion, 0, len(images)+1)
	blocks = append(blocks, anthropic.NewBetaTextBlock(text))
	for _, jpg := range images {
		blocks = append(blocks, anthropic.NewBetaImageBlock(anthropic.BetaBase64ImageSourceParam{
			Data:      base64.StdEncoding.EncodeToString(jpg),
			MediaType: anthropic.BetaBase64ImageSourceMediaTypeImageJPEG,
		}))
	}
	return blocks
}

// claudeResultBlocks answers tool calls, one block each, in order.
// calls and results have the same length.
func claudeResultBlocks(calls []ToolCall, results []ToolResult) []anthropic.BetaContentBlockParamUnion {
	blocks := make([]anthropic.BetaContentBlockParamUnion, 0, len(calls))
	for i, call := range calls {
		if i >= len(results) {
			break
		}
		res := results[i]
		block := anthropic.BetaToolResultBlockParam{ToolUseID: call.ID}
		if res.IsError {
			block.IsError = anthropic.Bool(true)
		}
		if res.Text != "" {
			block.Content = append(block.Content, anthropic.BetaToolResultBlockParamContentUnion{
				OfText: &anthropic.BetaTextBlockParam{Text: res.Text},
			})
		}
		for _, jpg := range res.Images {
			img := anthropic.BetaImageBlockParam{}
			img.Source.OfBase64 = &anthropic.BetaBase64ImageSourceParam{
				Data:      base64.StdEncoding.EncodeToString(jpg),
				MediaType: anthropic.BetaBase64ImageSourceMediaTypeImageJPEG,
			}
			block.Content = append(block.Content, anthropic.BetaToolResultBlockParamContentUnion{OfImage: &img})
		}
		if len(block.Content) == 0 {
			block.Content = append(block.Content, anthropic.BetaToolResultBlockParamContentUnion{
				OfText: &anthropic.BetaTextBlockParam{Text: "(no output)"},
			})
		}
		blocks = append(blocks, anthropic.BetaContentBlockParamUnion{OfToolResult: &block})
	}
	return blocks
}

type claudeConversation struct {
	client   anthropic.Client
	cfg      ConversationConfig
	tools    []anthropic.BetaToolUnionParam
	messages []anthropic.BetaMessageParam
}

func (c *claudeConversation) SendUser(ctx context.Context, text string, onText func(string)) (*Turn, error) {
	c.messages = append(c.messages, anthropic.NewBetaUserMessage(anthropic.NewBetaTextBlock(text)))
	return c.run(ctx, onText)
}

func (c *claudeConversation) SendUserImages(
	ctx context.Context, text string, images [][]byte, onText func(string),
) (*Turn, error) {
	c.messages = append(c.messages, anthropic.NewBetaUserMessage(claudeUserBlocks(text, images)...))
	return c.run(ctx, onText)
}

func (c *claudeConversation) SendToolResults(
	ctx context.Context, calls []ToolCall, results []ToolResult, onText func(string),
) (*Turn, error) {
	if len(calls) != len(results) {
		return nil, errors.New("one result is needed for every tool call")
	}
	// Every result goes back in one user message.
	c.messages = append(c.messages, anthropic.NewBetaUserMessage(claudeResultBlocks(calls, results)...))
	return c.run(ctx, onText)
}

func (c *claudeConversation) Continue(ctx context.Context, onText func(string)) (*Turn, error) {
	return c.run(ctx, onText)
}

func (c *claudeConversation) run(ctx context.Context, onText func(string)) (*Turn, error) {
	params := anthropic.BetaMessageNewParams{
		Model:     c.cfg.Model,
		MaxTokens: claudeMaxTokens,
		Messages:  c.messages,
		Tools:     c.tools,
		System: []anthropic.BetaTextBlockParam{{
			Text:         c.cfg.System,
			CacheControl: anthropic.NewBetaCacheControlEphemeralParam(),
		}},
		// The conversation so far is cached up to its last block.
		CacheControl: anthropic.NewBetaCacheControlEphemeralParam(),
		// A request the safety classifiers decline is re-served by the
		// provider's fallback model inside the same call.
		Fallbacks: anthropic.BetaFallbacksParamOfDefault(),
		// Old tool results (frames above all) are cleared from what
		// the model is sent once the conversation grows long.
		ContextManagement: anthropic.BetaContextManagementConfigParam{
			Edits: []anthropic.BetaContextManagementConfigEditUnionParam{
				{OfClearToolUses20250919: &anthropic.BetaClearToolUses20250919EditParam{}},
			},
		},
		Betas: []anthropic.AnthropicBeta{
			anthropic.AnthropicBetaServerSideFallback2026_07_01,
			anthropic.AnthropicBetaContextManagement2025_06_27,
		},
	}
	if c.cfg.Effort != "" {
		params.OutputConfig.Effort = anthropic.BetaOutputConfigEffort(c.cfg.Effort)
	}
	if out := c.cfg.Output; out != nil {
		// The API holds the reply to this schema. It does not enforce
		// ranges or lengths, so whoever reads the reply still checks it.
		required := out.Required
		if required == nil {
			required = []string{}
		}
		params.OutputConfig.Format = anthropic.BetaJSONSchemaOutputFormat(map[string]any{
			"type":                 "object",
			"properties":           out.Properties,
			"required":             required,
			"additionalProperties": false,
		})
	}

	stream := c.client.Beta.Messages.NewStreaming(ctx, params)
	defer stream.Close() //nolint:errcheck
	var msg anthropic.BetaMessage
	for stream.Next() {
		event := stream.Current()
		if err := msg.Accumulate(event); err != nil {
			return nil, claudeFailure(ctx, fmt.Errorf("reading the model's reply: %w", err), true)
		}
		if delta, ok := event.AsAny().(anthropic.BetaRawContentBlockDeltaEvent); ok {
			if text, ok := delta.Delta.AsAny().(anthropic.BetaTextDelta); ok && onText != nil && text.Text != "" {
				onText(text.Text)
			}
		}
	}
	if err := stream.Err(); err != nil {
		return nil, describeClaudeError(ctx, err)
	}

	turn := &Turn{
		Model: string(msg.Model),
		Usage: Usage{
			InputTokens:      msg.Usage.InputTokens,
			OutputTokens:     msg.Usage.OutputTokens,
			CacheReadTokens:  msg.Usage.CacheReadInputTokens,
			CacheWriteTokens: msg.Usage.CacheCreationInputTokens,
		},
	}
	var text strings.Builder
	for _, block := range msg.Content {
		switch b := block.AsAny().(type) {
		case anthropic.BetaTextBlock:
			text.WriteString(b.Text)
		case anthropic.BetaToolUseBlock:
			turn.ToolCalls = append(turn.ToolCalls, ToolCall{ID: b.ID, Name: b.Name, Input: []byte(b.JSON.Input.Raw())})
		}
	}
	turn.Text = text.String()
	hadCalls := len(turn.ToolCalls) > 0
	switch msg.StopReason {
	case anthropic.BetaStopReasonToolUse:
		turn.Stop = StopToolUse
	case anthropic.BetaStopReasonMaxTokens, anthropic.BetaStopReasonModelContextWindowExceeded:
		// Cut at the length limit, or because the question and the
		// reply together reached what the model can read: either way
		// the reply is not finished.
		turn.Stop = StopMaxTokens
	case anthropic.BetaStopReasonRefusal:
		turn.Stop = StopRefusal
	case anthropic.BetaStopReasonPauseTurn:
		turn.Stop = StopPause
	default:
		turn.Stop = StopEnd
	}
	if turn.Stop != StopToolUse {
		// Calls of a reply that was cut off, declined or ended are not run.
		turn.ToolCalls = nil
	}
	if hadCalls && turn.Stop != StopToolUse && turn.Stop != StopPause {
		// They must not be in the history either: a call with no result
		// makes the next request invalid. Only the text is kept; reasoning
		// goes with the calls, since it may not stand without them.
		var blocks []anthropic.BetaContentBlockParamUnion
		for _, block := range msg.Content {
			if b, ok := block.AsAny().(anthropic.BetaTextBlock); ok && strings.TrimSpace(b.Text) != "" {
				blocks = append(blocks, anthropic.NewBetaTextBlock(b.Text))
			}
		}
		if len(blocks) == 0 {
			blocks = append(blocks, anthropic.NewBetaTextBlock(claudeNoReply))
		}
		c.messages = append(c.messages,
			anthropic.BetaMessageParam{OfAssistant: &anthropic.BetaAssistantMessageParam{Content: blocks}})
		return turn, nil
	}
	if !hadCalls && turn.Stop != StopPause && strings.TrimSpace(turn.Text) == "" {
		// A reply that says nothing cannot stay as it is: the provider
		// refuses a later request whose history holds an assistant
		// message with no content, or with only white space.
		c.messages = append(c.messages, anthropic.BetaMessageParam{OfAssistant: &anthropic.BetaAssistantMessageParam{
			Content: []anthropic.BetaContentBlockParamUnion{anthropic.NewBetaTextBlock(claudeNoReply)},
		}})
		return turn, nil
	}
	// The reply goes into the history whole: the model needs its own
	// reasoning blocks back exactly as it wrote them. Only a text block
	// of nothing but white space is left out, since the provider
	// refuses one.
	param := msg.ToParam()
	if own := param.OfAssistant; own != nil {
		kept := own.Content[:0]
		for _, block := range own.Content {
			if block.OfText != nil && strings.TrimSpace(block.OfText.Text) == "" {
				continue
			}
			kept = append(kept, block)
		}
		if len(kept) > 0 {
			own.Content = kept
		}
	}
	c.messages = append(c.messages, param)
	return turn, nil
}

// claudeTooLong are the words the provider uses for a conversation
// that holds more than the model can read.
var claudeTooLong = []string{"prompt is too long", "context window", "context length"}

// claudeFailure finishes an error of a request. Once the context has
// ended the error is the context's and is never temporary: nothing is
// gained by trying again. Otherwise temporary says whether the failure
// may pass by itself.
func claudeFailure(ctx context.Context, err error, temporary bool) error {
	if cause := ctx.Err(); cause != nil {
		if errors.Is(err, cause) {
			return err
		}
		return marked(err, cause)
	}
	if temporary {
		return Temporary(err)
	}
	return err
}

// describeClaudeError turns an API failure into a sentence a person
// can act on, and marks it with what it means for the conversation:
// too long, too large, or likely to pass. It never includes the key.
func describeClaudeError(ctx context.Context, err error) error {
	var apiErr *anthropic.Error
	if !errors.As(err, &apiErr) {
		// The request never got an answer, or the reply broke off.
		return claudeFailure(ctx, fmt.Errorf("could not reach Anthropic: %w", err), true)
	}
	switch apiErr.StatusCode {
	case http.StatusUnauthorized:
		return claudeFailure(ctx, errors.New("Anthropic did not accept the API key"), false)
	case http.StatusForbidden:
		return claudeFailure(ctx, errors.New("the API key is not allowed to do this"), false)
	case http.StatusNotFound:
		return claudeFailure(ctx, errors.New("Anthropic does not know that model"), false)
	case http.StatusTooManyRequests:
		return claudeFailure(ctx, errors.New("Anthropic is rate limiting this key; try again shortly"), true)
	case http.StatusRequestEntityTooLarge:
		return claudeFailure(ctx,
			marked(fmt.Errorf("Anthropic returned an error (%d)", apiErr.StatusCode), ErrRequestTooLarge), false)
	case http.StatusBadRequest:
		described := fmt.Errorf("Anthropic refused the request (400): %s", apiErr.Error())
		if containsAny(strings.ToLower(apiErr.Error()), claudeTooLong...) {
			described = marked(described, ErrContextTooLong)
		}
		return claudeFailure(ctx, described, false)
	}
	if apiErr.StatusCode >= 500 {
		return claudeFailure(ctx,
			fmt.Errorf("Anthropic is having trouble (%d); try again shortly", apiErr.StatusCode), true)
	}
	// An error the provider reports inside a reply that had begun
	// arrives with the status of the reply, which was a success.
	return claudeFailure(ctx,
		fmt.Errorf("Anthropic returned an error (%d)", apiErr.StatusCode), apiErr.StatusCode < 400)
}
