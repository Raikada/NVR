package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// MaxModelID is the longest model id, in bytes, that a provider's list
// may hold. The assistant's model setting accepts the same length, so
// every listed model can be chosen.
const MaxModelID = 200

// Limits on what is read from an OpenAI-compatible server. Going over
// one is an error, so a broken or hostile server cannot fill memory.
const (
	openAIMaxModelList = 4 << 20
	openAIMaxErrorBody = 64 << 10
	openAIMaxLine      = 4 << 20
	openAIMaxReply     = 8 << 20
	// openAICallCost is what every tool call of a reply counts towards
	// openAIMaxReply before any of its text, so a reply cannot hold an
	// unlimited number of empty calls.
	openAICallCost = 256
	// openAIMaxModels is how many models a list may hold.
	openAIMaxModels = 1000
	// openAIMaxModelID is the longest model id that is listed.
	openAIMaxModelID = MaxModelID
	// openAIMaxMessage is how much of a server's error message is shown.
	openAIMaxMessage = 300
	// openAIMaxRetryAfter caps the wait a server may ask for, in seconds.
	openAIMaxRetryAfter = 5
)

// openAIRetryDelay is the wait before the one retry of a request the
// server could not take just then. Tests set it to zero.
var openAIRetryDelay = time.Second

// openAINotChat marks model ids that are plainly not chat models.
var openAINotChat = []string{
	"embed", "tts", "whisper", "dall-e", "moderation", "transcribe",
	"realtime", "image", "audio", "sora", "veo", "rerank",
}

var errOpenAINotFound = errors.New("no OpenAI-compatible API was found at this address")

// openAI is the adapter for servers that speak the chat completions
// protocol: OpenAI itself, Gemini, DeepSeek, OpenRouter, Ollama,
// LM Studio and others. It uses plain HTTP because each server differs
// a little and the conversation has to adapt to what one accepts.
type openAI struct {
	key    string
	base   string
	host   string
	client *http.Client
}

func newOpenAI(apiKey, baseURL string) (*openAI, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		return nil, errors.New("an OpenAI-compatible connection needs the address of the server")
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, errors.New("the address of the AI server must start with http:// or https://")
	}
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          8,
		IdleConnTimeout:       90 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
	return &openAI{
		key:  apiKey,
		base: base,
		host: u.Host,
		client: &http.Client{
			Transport: transport,
			// A redirect is never followed: the key and the pictures go
			// only to the address the owner entered.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

// NewConversation implements Provider.
func (p *openAI) NewConversation(cfg ConversationConfig) Conversation {
	c := &openAIConversation{p: p, cfg: cfg, effort: cfg.Effort}
	c.load(cfg.History)
	return c
}

// do makes one request and returns the server's response whatever its
// status, except a redirect, which is an error. A request the server
// could not take just then is tried once more.
func (p *openAI) do(ctx context.Context, method, path string, body []byte, stream bool) (*http.Response, error) {
	for attempt := 0; ; attempt++ {
		resp, err := p.once(ctx, method, path, body, stream)
		wait := openAIRetryDelay
		switch {
		case err != nil:
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if attempt > 0 {
				// The context is alive, so this may pass by itself.
				return nil, Temporary(p.transportError(err))
			}
		case resp.StatusCode >= 300 && resp.StatusCode < 400:
			target := ""
			if loc, lerr := resp.Location(); lerr == nil && loc.Host != "" {
				target = " (to " + loc.Scheme + "://" + loc.Host + ")"
			}
			resp.Body.Close() //nolint:errcheck
			return nil, fmt.Errorf(
				"the address redirects elsewhere%s; enter the address the server really answers at", p.redact(target))
		case attempt == 0 && openAIRetryable(resp.StatusCode):
			if s, perr := strconv.Atoi(strings.TrimSpace(resp.Header.Get("Retry-After"))); perr == nil && s >= 0 {
				wait = time.Duration(min(s, openAIMaxRetryAfter)) * time.Second
			}
			resp.Body.Close() //nolint:errcheck
		default:
			return resp, nil
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

func openAIRetryable(status int) bool {
	switch status {
	case http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

func (p *openAI) once(ctx context.Context, method, path string, body []byte, stream bool) (*http.Response, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, p.base+path, reader)
	if err != nil {
		return nil, err
	}
	if p.key != "" {
		req.Header.Set("Authorization", "Bearer "+p.key)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "raikada-nvr")
	if stream {
		req.Header.Set("Accept", "text/event-stream")
	}
	return p.client.Do(req)
}

// transportError says the server could not be reached, without the
// request line the standard library puts in front of the cause.
func (p *openAI) transportError(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) && ue.Err != nil {
		err = ue.Err
	}
	return fmt.Errorf("could not reach the AI server at %s: %s", p.host, p.redact(err.Error()))
}

// redact replaces every occurrence of the key.
func (p *openAI) redact(s string) string {
	if p.key == "" {
		return s
	}
	return strings.ReplaceAll(s, p.key, "[key]")
}

// showMessage makes a server's message safe and short enough to show:
// control characters removed, the key replaced, cut to a length. The
// key is replaced after the control characters are gone, so a key
// echoed with one inside it is still found.
func (p *openAI) showMessage(msg string) string {
	msg = strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\r' || r == '\t':
			return ' '
		case unicode.IsControl(r):
			return -1
		}
		return r
	}, msg)
	msg = strings.TrimSpace(p.redact(msg))
	if runes := []rune(msg); len(runes) > openAIMaxMessage {
		msg = string(runes[:openAIMaxMessage])
	}
	return msg
}

// errorMessage reads the message out of an error response and closes
// it. The result is as the server wrote it: not yet safe to show.
func openAIErrorMessage(resp *http.Response) string {
	defer resp.Body.Close() //nolint:errcheck
	body, _ := io.ReadAll(io.LimitReader(resp.Body, openAIMaxErrorBody))
	return openAIMessageIn(body)
}

// openAIMessageIn finds the message in an error body: error.message,
// or error when it is a string, or the first line.
func openAIMessageIn(body []byte) string {
	body = bytes.TrimSpace(body)
	var doc any
	if json.Unmarshal(body, &doc) == nil {
		// Some servers wrap the object in a list.
		if list, ok := doc.([]any); ok && len(list) > 0 {
			doc = list[0]
		}
		if obj, ok := doc.(map[string]any); ok {
			switch e := obj["error"].(type) {
			case string:
				return e
			case map[string]any:
				if m, ok := e["message"].(string); ok {
					return m
				}
			}
			if m, ok := obj["message"].(string); ok {
				return m
			}
		}
	}
	line, _, _ := strings.Cut(string(body), "\n")
	return strings.TrimSpace(line)
}

// statusError is the sentence for a response that is not a success.
// msg is the server's own message, as openAIErrorMessage returned it.
func (p *openAI) statusError(status int, msg string, chat bool) error {
	switch {
	case status == http.StatusUnauthorized:
		if p.key == "" {
			return errors.New("the server needs an API key")
		}
		return errors.New("the server did not accept the API key")
	case status == http.StatusForbidden:
		return errors.New("the API key is not allowed to do this")
	case status == http.StatusNotFound && chat:
		return errors.New("the server does not know that model, or has no chat completions at this address")
	case status == http.StatusTooManyRequests:
		return errors.New("the server is rate limiting this key; try again shortly")
	case status >= 500:
		return fmt.Errorf("the AI server is having trouble (%d); try again shortly", status)
	case status >= 400:
		if shown := p.showMessage(msg); shown != "" {
			return fmt.Errorf("the server refused the request (%d): %s", status, shown)
		}
		return fmt.Errorf("the server refused the request (%d)", status)
	}
	return fmt.Errorf("the AI server gave an answer that was not expected (%d)", status)
}

// ListModels implements Provider.
func (p *openAI) ListModels(ctx context.Context) ([]ModelInfo, error) {
	resp, err := p.do(ctx, http.MethodGet, "/models", nil, false)
	if err != nil {
		return nil, err
	}
	switch resp.StatusCode {
	case http.StatusOK:
		defer resp.Body.Close() //nolint:errcheck
		body, err := io.ReadAll(io.LimitReader(resp.Body, openAIMaxModelList+1))
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, p.transportError(err)
		}
		if len(body) > openAIMaxModelList {
			return nil, errors.New("the server's list of models is too large to read")
		}
		return openAIParseModels(body)
	case http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusNotImplemented:
		resp.Body.Close() //nolint:errcheck
		return p.probeChat(ctx)
	}
	return nil, p.statusError(resp.StatusCode, openAIErrorMessage(resp), false)
}

// probeChat tells a server that has no model list from an address
// with no such server at all: it posts an empty request to the chat
// endpoint, which a real server refuses as a bad request.
func (p *openAI) probeChat(ctx context.Context) ([]ModelInfo, error) {
	resp, err := p.do(ctx, http.MethodPost, "/chat/completions", []byte("{}"), false)
	if err != nil {
		return nil, err
	}
	switch resp.StatusCode {
	case http.StatusOK, http.StatusBadRequest, http.StatusUnprocessableEntity:
		resp.Body.Close() //nolint:errcheck
		return []ModelInfo{}, nil
	case http.StatusNotFound, http.StatusMethodNotAllowed:
		resp.Body.Close() //nolint:errcheck
		return nil, errOpenAINotFound
	}
	return nil, p.statusError(resp.StatusCode, openAIErrorMessage(resp), false)
}

// openAIParseModels reads a model list: {"data":[...]} or a bare list.
func openAIParseModels(body []byte) ([]ModelInfo, error) {
	type entry struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	var entries []entry
	if json.Unmarshal(body, &entries) != nil {
		var doc map[string]json.RawMessage
		if json.Unmarshal(body, &doc) != nil {
			return nil, errOpenAINotFound
		}
		data, ok := doc["data"]
		if !ok || json.Unmarshal(data, &entries) != nil {
			return nil, errOpenAINotFound
		}
	}
	seen := make(map[string]bool, len(entries))
	out := make([]ModelInfo, 0, len(entries))
	for _, e := range entries {
		id := strings.TrimPrefix(strings.TrimSpace(e.ID), "models/")
		if id == "" || len(id) > openAIMaxModelID || seen[id] || !openAIIsChatModel(id) {
			continue
		}
		seen[id] = true
		name := strings.TrimSpace(e.Name)
		if name == "" {
			name = id
		}
		out = append(out, ModelInfo{ID: id, DisplayName: name})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	if len(out) > openAIMaxModels {
		out = out[:openAIMaxModels]
	}
	return out, nil
}

func openAIIsChatModel(id string) bool {
	lower := strings.ToLower(id)
	for _, word := range openAINotChat {
		if strings.Contains(lower, word) {
			return false
		}
	}
	return true
}
