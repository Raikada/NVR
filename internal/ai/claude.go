package ai

import (
	"context"
	"encoding/base64"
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
		return nil, describeClaudeError(err)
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
	return conv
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
	blocks := make([]anthropic.BetaContentBlockParamUnion, 0, len(images)+1)
	blocks = append(blocks, anthropic.NewBetaTextBlock(text))
	for _, jpg := range images {
		blocks = append(blocks, anthropic.NewBetaImageBlock(anthropic.BetaBase64ImageSourceParam{
			Data:      base64.StdEncoding.EncodeToString(jpg),
			MediaType: anthropic.BetaBase64ImageSourceMediaTypeImageJPEG,
		}))
	}
	c.messages = append(c.messages, anthropic.NewBetaUserMessage(blocks...))
	return c.run(ctx, onText)
}

func (c *claudeConversation) SendToolResults(
	ctx context.Context, calls []ToolCall, results []ToolResult, onText func(string),
) (*Turn, error) {
	if len(calls) != len(results) {
		return nil, errors.New("one result is needed for every tool call")
	}
	// Every result goes back in one user message.
	blocks := make([]anthropic.BetaContentBlockParamUnion, 0, len(calls))
	for i, call := range calls {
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
	c.messages = append(c.messages, anthropic.NewBetaUserMessage(blocks...))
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
			return nil, fmt.Errorf("reading the model's reply: %w", err)
		}
		if delta, ok := event.AsAny().(anthropic.BetaRawContentBlockDeltaEvent); ok {
			if text, ok := delta.Delta.AsAny().(anthropic.BetaTextDelta); ok && onText != nil && text.Text != "" {
				onText(text.Text)
			}
		}
	}
	if err := stream.Err(); err != nil {
		return nil, describeClaudeError(err)
	}

	// The reply goes into the history whole and unchanged: the model
	// needs its own reasoning blocks back exactly as it wrote them.
	c.messages = append(c.messages, msg.ToParam())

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
	switch msg.StopReason {
	case anthropic.BetaStopReasonToolUse:
		turn.Stop = StopToolUse
	case anthropic.BetaStopReasonMaxTokens:
		turn.Stop = StopMaxTokens
	case anthropic.BetaStopReasonRefusal:
		turn.Stop = StopRefusal
	case anthropic.BetaStopReasonPauseTurn:
		turn.Stop = StopPause
	default:
		turn.Stop = StopEnd
	}
	return turn, nil
}

// describeClaudeError turns an API failure into a sentence a person
// can act on. It never includes the key.
func describeClaudeError(err error) error {
	var apiErr *anthropic.Error
	if !errors.As(err, &apiErr) {
		return fmt.Errorf("could not reach Anthropic: %w", err)
	}
	switch apiErr.StatusCode {
	case http.StatusUnauthorized:
		return errors.New("Anthropic did not accept the API key")
	case http.StatusForbidden:
		return errors.New("the API key is not allowed to do this")
	case http.StatusNotFound:
		return errors.New("Anthropic does not know that model")
	case http.StatusTooManyRequests:
		return errors.New("Anthropic is rate limiting this key; try again shortly")
	case http.StatusBadRequest:
		return fmt.Errorf("Anthropic refused the request (400): %s", apiErr.Error())
	}
	if apiErr.StatusCode >= 500 {
		return fmt.Errorf("Anthropic is having trouble (%d); try again shortly", apiErr.StatusCode)
	}
	return fmt.Errorf("Anthropic returned an error (%d)", apiErr.StatusCode)
}
