package api //nolint:revive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/bluenviron/mediamtx/internal/ai"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/extensions"
	"github.com/bluenviron/mediamtx/internal/frames"
	"github.com/bluenviron/mediamtx/internal/logger"
	"github.com/bluenviron/mediamtx/internal/rbac"
	"github.com/bluenviron/mediamtx/internal/store"
)

// Audit actions of the AI assistant.
const (
	auditActionAISessionStarted     = "ai.session.started"
	auditActionAISessionEnded       = "ai.session.ended"
	auditActionAIToolCalled         = "ai.tool.called"
	auditActionAIConnectionAdded    = "ai.connection.added"
	auditActionAIConnectionRemoved  = "ai.connection.removed"
	auditActionAIConnectionReplaced = "ai.connection.replaced"
)

const (
	aiExtensionID = "ai_assistant"
	aiTaskCopilot = "copilot"
	// aiSessionIdle is how long a conversation stays open with the
	// provider with no new message. A plain chat and the inbox are then
	// closed for the provider and kept; a case chat is ended.
	aiSessionIdle   = 2 * time.Hour
	aiMaxSessions   = 32
	aiMaxMessageLen = 8000
	// aiChatTimeout is the longest one answer may take. With
	// ai.MaxToolRounds it stops an answer that never finishes.
	aiChatTimeout   = 15 * time.Minute
	aiKeyCheckLimit = 20 * time.Second
	// aiDefaultModel is the model a Claude connection uses until
	// another is chosen. The other providers' models are in aiPresets.
	aiDefaultModel = "claude-opus-5-5"
	// aiDefaultEffort is how hard the model thinks until another
	// effort is chosen.
	aiDefaultEffort = "high"
)

// errAINoModel is what a chat is told when its connection has no model
// to use: the server listed none when it was connected and none has
// been chosen since.
var errAINoModel = errors.New("No model is chosen for the assistant. Choose one in Assistant, Settings.") //nolint:revive,staticcheck

// newAIProvider builds a provider adapter; tests replace it.
var newAIProvider = ai.NewProvider

func (a *API) registerV1AI(r gin.IRouter) {
	read := rbac.RequirePerm(rbac.PermSystemSettingsRead, a.auditEmitter())
	write := rbac.RequirePerm(rbac.PermSystemSettingsWrite, a.auditEmitter())
	r.GET("/ai/providers", read, a.onV1AIProvidersList)
	r.GET("/ai/connections", read, a.onV1AIConnectionsList)
	r.POST("/ai/connections", write, a.onV1AIConnectionsPost)
	r.PATCH("/ai/connections/:id", write, a.onV1AIConnectionPatch)
	r.DELETE("/ai/connections/:id", write, a.onV1AIConnectionDelete)
	r.GET("/ai/connections/:id/models", read, a.onV1AIConnectionModels)
	// Which voice the assistant speaks with: voice_service.go.
	a.registerV1AIVoice(r)
	// Chat is open to every signed-in user; each tool checks what
	// that user may see.
	r.POST("/ai/chat", a.onV1AIChat)
	// What the assistant remembers: ai_memory_http.go.
	a.registerV1AIMemory(r)
	// The kept conversations, the inbox and the requests for approval:
	// ai_conversations.go, ai_inbox.go, ai_approvals.go.
	a.registerV1AIConversations(r)
	a.registerV1AIInbox(r)
	a.registerV1AIApprovals(r)
}

func (a *API) aiReady(ctx *gin.Context) bool {
	if a.Store == nil || a.Vault == nil {
		a.writeError(ctx, http.StatusServiceUnavailable,
			errors.New("the AI assistant is not available: the recorder database or key vault is not open"))
		return false
	}
	return true
}

func aiConnectionOut(c *store.AIConnection) defs.AIConnection {
	created, _ := store.ParseTime(c.CreatedAt)
	updated, _ := store.ParseTime(c.UpdatedAt)
	return defs.AIConnection{
		ID: c.ID, Name: c.Name, Provider: c.Provider, BaseURL: c.BaseURL, KeyLast4: c.KeyLast4,
		Local: aiEndpointIsLocal(c.BaseURL), DefaultModel: aiDefaultModelFor(c),
		CreatedAt: created, UpdatedAt: updated,
	}
}

// aiLast4MinKey is the shortest key whose last four characters are
// shown. Four characters of a shorter key are too much of it: a server
// of the person's own may have a key of only a few characters.
const aiLast4MinKey = 16

// aiMaxConnName is the longest name a connection has.
const aiMaxConnName = 60

func last4(key string) string {
	if len(key) < aiLast4MinKey {
		return ""
	}
	return key[len(key)-4:]
}

// aiCutName shortens a name the recorder made up to the longest one
// allowed, without splitting a character.
func aiCutName(name string) string {
	if len(name) <= aiMaxConnName {
		return name
	}
	cut := aiMaxConnName
	for cut > 0 && !utf8.RuneStart(name[cut]) {
		cut--
	}
	return name[:cut]
}

// aiProviderFor opens the provider of a stored connection.
func (a *API) aiProviderFor(c *store.AIConnection) (ai.Provider, error) {
	key, err := a.Vault.Decrypt(c.KeyCiphertext, c.KeyNonce)
	if err != nil {
		return nil, errors.New("the stored API key could not be read; replace it in Assistant, Settings")
	}
	return newAIProvider(aiProviderKind(c.Provider), string(key), c.BaseURL)
}

// aiCheckConnection makes the one cheap call that proves a key and an
// address work, and returns the models the provider lists.
func aiCheckConnection(ctx context.Context, kind ai.ProviderKind, key, baseURL string) ([]ai.ModelInfo, error) {
	p, err := newAIProvider(kind, key, baseURL)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, aiKeyCheckLimit)
	defer cancel()
	return p.ListModels(ctx)
}

// errAIKeyInTheClear refuses to send a key over plain http to a server
// that is not on this network.
var errAIKeyInTheClear = errors.New("an address outside this network must start with https, so the key is not sent in the clear")

func aiKeyWouldTravelInTheClear(key, address string) bool {
	return key != "" && strings.HasPrefix(strings.ToLower(address), "http://") && !aiEndpointIsLocal(address)
}

// onV1AIProvidersList serves GET /v1/ai/providers: the providers a
// connection can be added for.
func (a *API) onV1AIProvidersList(ctx *gin.Context) {
	out := defs.AIProviderPresetList{Items: make([]defs.AIProviderPreset, 0, len(aiPresets))}
	for _, p := range aiPresets {
		out.Items = append(out.Items, aiPresetOut(p))
	}
	ctx.JSON(http.StatusOK, out)
}

func (a *API) auditAIConnection(ctx *gin.Context, action string, c *store.AIConnection) {
	p := principalFromContext(ctx)
	a.emitAudit(defs.AuditLogEntryInput{
		ActorKind:    p.PrincipalKind,
		ActorID:      p.Sub,
		Action:       action,
		Outcome:      defs.AuditOutcomeSuccess,
		ResourceKind: "ai_connection",
		ResourceID:   c.ID,
		SourceIP:     clientIP(ctx),
		// Never the key: its last four characters identify it.
		Attributes: map[string]string{"provider": c.Provider, "key_last4": c.KeyLast4},
	})
}

func (a *API) onV1AIConnectionsList(ctx *gin.Context) {
	if !a.aiReady(ctx) {
		return
	}
	list, err := a.Store.AIConnections.List(ctx.Request.Context())
	if err != nil {
		a.writeError(ctx, http.StatusInternalServerError, err)
		return
	}
	out := defs.AIConnectionList{Items: make([]defs.AIConnection, 0, len(list))}
	for _, c := range list {
		out.Items = append(out.Items, aiConnectionOut(c))
	}
	ctx.JSON(http.StatusOK, out)
}

func validAIBaseURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return "", errors.New("the endpoint must be an http or https address without a user name or password")
	}
	return strings.TrimRight(raw, "/"), nil
}

func (a *API) onV1AIConnectionsPost(ctx *gin.Context) {
	if !a.aiReady(ctx) {
		return
	}
	body, err := readLimitedBody(ctx)
	if err != nil {
		a.writeError(ctx, http.StatusBadRequest, err)
		return
	}
	var req defs.AIConnectionCreate
	if err := json.Unmarshal(body, &req); err != nil {
		a.writeError(ctx, http.StatusBadRequest, err)
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	req.APIKey = strings.TrimSpace(req.APIKey)
	preset, ok := aiPresetByID(req.Provider)
	if !ok {
		a.writeError(ctx, http.StatusBadRequest, errors.New("unknown provider; this recorder supports: "+aiPresetIDs()))
		return
	}
	switch {
	case req.APIKey == "" && !preset.KeyOptional:
		a.writeError(ctx, http.StatusBadRequest, errors.New("enter the API key"))
		return
	case len(req.APIKey) > 512, req.APIKey != "" && len(req.APIKey) < 8 && !preset.KeyOptional:
		a.writeError(ctx, http.StatusBadRequest, errors.New("that does not look like an API key"))
		return
	}
	var baseURL string
	switch {
	case preset.NeedsAddress:
		baseURL, err = aiNormalizeAddress(req.BaseURL)
	case preset.Kind == ai.ProviderAnthropic:
		// Empty is Anthropic's own service.
		baseURL, err = validAIBaseURL(req.BaseURL)
	case strings.TrimSpace(req.BaseURL) != "":
		err = errors.New("this provider has a fixed address; choose Other to enter one")
	default:
		baseURL = preset.BaseURL
	}
	if err != nil {
		a.writeError(ctx, http.StatusBadRequest, err)
		return
	}
	if aiKeyWouldTravelInTheClear(req.APIKey, baseURL) {
		a.writeError(ctx, http.StatusBadRequest, errAIKeyInTheClear)
		return
	}
	if req.Name == "" {
		req.Name = preset.ConnName
	}
	if req.Name == "" {
		// "Other" is named for where it is. A long host is cut short
		// rather than refused: the person was not asked for a name.
		if u, perr := url.Parse(baseURL); perr == nil {
			req.Name = aiCutName(u.Host)
		}
	}
	if req.Name == "" || len(req.Name) > aiMaxConnName {
		a.writeError(ctx, http.StatusBadRequest, errors.New("give the connection a name of up to 60 characters"))
		return
	}
	models, err := aiCheckConnection(ctx.Request.Context(), preset.Kind, req.APIKey, baseURL)
	if err != nil {
		if req.APIKey != "" {
			err = fmt.Errorf("the key was not saved: %w", err)
		} else {
			err = fmt.Errorf("not connected: %w", err)
		}
		a.writeError(ctx, http.StatusBadRequest, err)
		return
	}
	ct, nonce, err := a.Vault.Encrypt([]byte(req.APIKey))
	if err != nil {
		a.writeError(ctx, http.StatusInternalServerError, err)
		return
	}
	c := &store.AIConnection{
		ID: uuid.NewString(), Name: req.Name, Provider: preset.ID, BaseURL: baseURL,
		KeyCiphertext: ct, KeyNonce: nonce, KeyLast4: last4(req.APIKey),
		// The model is picked once, here, from what the provider says
		// it has; the person changes it on the card.
		DefaultModel: aiPickModel(preset.Models, models),
	}
	if err := a.Store.AIConnections.Insert(ctx.Request.Context(), c); err != nil {
		a.writeError(ctx, http.StatusInternalServerError, err)
		return
	}
	saved, err := a.Store.AIConnections.Get(ctx.Request.Context(), c.ID)
	if err != nil {
		a.writeError(ctx, http.StatusInternalServerError, err)
		return
	}
	a.auditAIConnection(ctx, auditActionAIConnectionAdded, saved)
	ctx.JSON(http.StatusCreated, aiConnectionOut(saved))
}

func (a *API) writeAIConnectionError(ctx *gin.Context, err error) {
	if errors.Is(err, store.ErrAIConnectionNotFound) {
		a.writeError(ctx, http.StatusNotFound, err)
		return
	}
	a.writeError(ctx, http.StatusInternalServerError, err)
}

func (a *API) onV1AIConnectionPatch(ctx *gin.Context) {
	if !a.aiReady(ctx) {
		return
	}
	body, err := readLimitedBody(ctx)
	if err != nil {
		a.writeError(ctx, http.StatusBadRequest, err)
		return
	}
	var req defs.AIConnectionUpdate
	if err := json.Unmarshal(body, &req); err != nil {
		a.writeError(ctx, http.StatusBadRequest, err)
		return
	}
	rctx := ctx.Request.Context()
	id := ctx.Param("id")
	c, err := a.Store.AIConnections.Get(rctx, id)
	if err != nil {
		a.writeAIConnectionError(ctx, err)
		return
	}
	if req.Name != nil {
		name := strings.TrimSpace(*req.Name)
		if name == "" || len(name) > aiMaxConnName {
			a.writeError(ctx, http.StatusBadRequest, errors.New("give the connection a name of up to 60 characters"))
			return
		}
		if err := a.Store.AIConnections.Rename(rctx, id, name); err != nil {
			a.writeAIConnectionError(ctx, err)
			return
		}
	}
	replaced := false
	if req.APIKey != nil {
		key := strings.TrimSpace(*req.APIKey)
		// A server the person runs may use a short key of their own.
		shortest := 8
		if preset, ok := aiPresetByID(c.Provider); ok && preset.KeyOptional {
			shortest = 1
		}
		if len(key) < shortest || len(key) > 512 {
			a.writeError(ctx, http.StatusBadRequest, errors.New("that does not look like an API key"))
			return
		}
		// A connection added with no key may point anywhere over http.
		if aiKeyWouldTravelInTheClear(key, c.BaseURL) {
			a.writeError(ctx, http.StatusBadRequest, errAIKeyInTheClear)
			return
		}
		if _, err := aiCheckConnection(rctx, aiProviderKind(c.Provider), key, c.BaseURL); err != nil {
			a.writeError(ctx, http.StatusBadRequest, fmt.Errorf("the key was not replaced: %w", err))
			return
		}
		ct, nonce, err := a.Vault.Encrypt([]byte(key))
		if err != nil {
			a.writeError(ctx, http.StatusInternalServerError, err)
			return
		}
		if err := a.Store.AIConnections.ReplaceKey(rctx, id, ct, nonce, last4(key)); err != nil {
			a.writeAIConnectionError(ctx, err)
			return
		}
		replaced = true
	}
	saved, err := a.Store.AIConnections.Get(rctx, id)
	if err != nil {
		a.writeAIConnectionError(ctx, err)
		return
	}
	if replaced {
		a.auditAIConnection(ctx, auditActionAIConnectionReplaced, saved)
		// Conversations opened with the old key are closed, in memory
		// and stored.
		a.dropAIConversations(id)
	}
	ctx.JSON(http.StatusOK, aiConnectionOut(saved))
}

func (a *API) onV1AIConnectionDelete(ctx *gin.Context) {
	if !a.aiReady(ctx) {
		return
	}
	rctx := ctx.Request.Context()
	c, err := a.Store.AIConnections.Get(rctx, ctx.Param("id"))
	if err != nil {
		a.writeAIConnectionError(ctx, err)
		return
	}
	if err := a.aiForgetModelOf(ctx, c); err != nil {
		a.writeError(ctx, http.StatusInternalServerError, err)
		return
	}
	if err := a.Store.AIConnections.Delete(rctx, c.ID); err != nil {
		a.writeAIConnectionError(ctx, err)
		return
	}
	a.auditAIConnection(ctx, auditActionAIConnectionRemoved, c)
	a.dropAIConversations(c.ID)
	ctx.Status(http.StatusNoContent)
}

// aiForgetModelOf puts the assistant's model and connection settings
// back to "not chosen" when c, which is about to be removed, is the
// connection the assistant uses. A model chosen for one provider must
// not be sent to the next one that is connected.
func (a *API) aiForgetModelOf(ctx *gin.Context, c *store.AIConnection) error {
	rctx := ctx.Request.Context()
	a.mutex.RLock()
	reg := a.Extensions
	a.mutex.RUnlock()
	if reg == nil {
		return nil
	}
	_, settings, err := a.aiAssistantSettings(rctx)
	if err != nil {
		return err
	}
	if used, err := a.aiConnectionFor(rctx, settings.ConnectionID); err != nil || used.ID != c.ID {
		return err
	}
	_, change, err := reg.Update(rctx, aiExtensionID, defs.ExtensionUpdate{
		Settings: map[string]any{"model": nil, "connection_id": nil},
	})
	if err != nil {
		if errors.Is(err, extensions.ErrNotFound) {
			return nil
		}
		return err
	}
	if len(change.Settings) > 0 {
		p := principalFromContext(ctx)
		a.emitAudit(defs.AuditLogEntryInput{
			ActorKind:    p.PrincipalKind,
			ActorID:      p.Sub,
			Action:       auditActionExtensionConfigured,
			Outcome:      defs.AuditOutcomeSuccess,
			ResourceKind: "extension",
			ResourceID:   aiExtensionID,
			SourceIP:     clientIP(ctx),
			// Setting names only, as when a person changes them.
			Attributes: map[string]string{"extension": aiExtensionID, "settings": strings.Join(change.Settings, ",")},
		})
	}
	return nil
}

func (a *API) onV1AIConnectionModels(ctx *gin.Context) {
	if !a.aiReady(ctx) {
		return
	}
	c, err := a.Store.AIConnections.Get(ctx.Request.Context(), ctx.Param("id"))
	if err != nil {
		a.writeAIConnectionError(ctx, err)
		return
	}
	p, err := a.aiProviderFor(c)
	if err != nil {
		a.writeError(ctx, http.StatusBadGateway, err)
		return
	}
	rctx, cancel := context.WithTimeout(ctx.Request.Context(), aiKeyCheckLimit)
	defer cancel()
	models, err := p.ListModels(rctx)
	if err != nil {
		a.writeError(ctx, http.StatusBadGateway, err)
		return
	}
	out := defs.AIModelList{Items: make([]defs.AIModel, 0, len(models))}
	for _, m := range models {
		out.Items = append(out.Items, defs.AIModel{ID: m.ID, DisplayName: m.DisplayName})
	}
	ctx.JSON(http.StatusOK, out)
}

// ---- the extension -------------------------------------------------

// The model setting takes any id a provider's list can hold.
var aiAssistantSchema = `{
  "type": "object",
  "x-order": ["connection_id", "model", "effort"],
  "properties": {
    "connection_id": {
      "type": "string",
      "title": "Connection",
      "description": "Which connection the assistant uses. Empty uses the first one.",
      "format": "ai-connection",
      "maxLength": 64
    },
    "model": {
      "type": "string",
      "title": "Model",
      "description": "Which AI model answers.",
      "format": "ai-model",
      "maxLength": ` + strconv.Itoa(ai.MaxModelID) + `
    },
    "effort": {
      "type": "string",
      "title": "Effort",
      "description": "Higher is more thorough, and slower.",
      "enum": ["low", "medium", "high", "xhigh"],
      "x-enum-labels": ["Low", "Medium", "High", "Extra high"],
      "default": "` + aiDefaultEffort + `"
    }
  }
}`

// aiSettings are the assistant's settings as the chat uses them.
type aiSettings struct {
	// ConnectionID is empty for the first connection.
	ConnectionID string `json:"connection_id"`
	// Model is the chosen model. Where none is chosen,
	// aiAssistantSettings fills in the connection's; it is empty only
	// when the connection has none either.
	Model  string `json:"model"`
	Effort string `json:"effort"`
	// Provider is the provider of the connection the settings use
	// ("anthropic", "openai", ...). The recorder fills it in; it is never
	// stored and never sent.
	Provider string `json:"-"`
}

// AIAssistantExtension is the AI assistant's card on the Extensions
// page. It holds no worker: the assistant runs only while someone is
// chatting with it.
type AIAssistantExtension struct {
	api *API

	mu      sync.Mutex
	enabled bool
}

// NewAIAssistantExtension returns the assistant's extension for
// registering with the extension registry.
func NewAIAssistantExtension(a *API) *AIAssistantExtension {
	return &AIAssistantExtension{api: a}
}

// Info implements extensions.Extension.
func (e *AIAssistantExtension) Info() extensions.Info {
	return extensions.Info{
		ID:      aiExtensionID,
		Section: defs.ExtensionSectionAIAssistant,
		Name:    "AI assistant",
		Summary: "Ask about what your cameras saw. The assistant looks through events and recordings, and can watch a camera live, move it, and switch its light or siren when you ask. It also writes short descriptions of footage with people, vehicles or animals in it, so you can search by words. Pictures it looks at are sent to the AI provider you connect; footage where nothing happened is never sent.",
		Schema:  json.RawMessage(aiAssistantSchema),
	}
}

// Requirements implements extensions.Extension.
func (e *AIAssistantExtension) Requirements(ctx context.Context) []defs.ExtensionRequirement {
	req := defs.ExtensionRequirement{Label: "A connection to an AI provider"}
	switch {
	case e.api.Store == nil || e.api.Vault == nil:
		req.Detail = "The recorder database or key vault is not open."
	default:
		list, err := e.api.Store.AIConnections.List(ctx)
		switch {
		case err != nil:
			req.Detail = "The connections could not be read."
		case len(list) == 0:
			req.Detail = "Choose a provider and connect."
		default:
			req.Met = true
			names := make([]string, 0, len(list))
			for _, c := range list {
				where := "cloud"
				if aiEndpointIsLocal(c.BaseURL) {
					where = "local"
				}
				names = append(names, c.Name+" ("+where+")")
			}
			req.Detail = strings.Join(names, ", ")
		}
	}
	return []defs.ExtensionRequirement{req}
}

// Apply implements extensions.Extension.
func (e *AIAssistantExtension) Apply(_ context.Context, enabled bool, _ map[string]any) error {
	e.mu.Lock()
	was := e.enabled
	e.enabled = enabled
	e.mu.Unlock()
	if was && !enabled {
		e.api.dropAIConversations("")
	}
	return nil
}

// Status implements extensions.Extension.
func (e *AIAssistantExtension) Status(ctx context.Context) defs.ExtensionStatus {
	if e.api.Store == nil {
		return defs.ExtensionStatus{State: defs.ExtensionStateError, Detail: "The recorder database is not open."}
	}
	list, err := e.api.Store.AIConnections.List(ctx)
	if err != nil {
		return defs.ExtensionStatus{State: defs.ExtensionStateError, Detail: "The connections could not be read."}
	}
	if len(list) == 0 {
		return defs.ExtensionStatus{State: defs.ExtensionStateNeedsSetup, Detail: "No connection to an AI provider."}
	}
	// The stored settings are read directly: asking the registry would
	// ask it for this status again.
	var s aiSettings
	if st, err := e.api.Store.Extensions.Get(ctx, aiExtensionID); err != nil {
		return defs.ExtensionStatus{State: defs.ExtensionStateError, Detail: "The assistant's settings could not be read."}
	} else if st != nil && st.SettingsJSON != "" {
		if err := json.Unmarshal([]byte(st.SettingsJSON), &s); err != nil {
			return defs.ExtensionStatus{State: defs.ExtensionStateError, Detail: "The assistant's settings could not be read."}
		}
	}
	e.api.aiResolveModel(ctx, &s)
	if s.Model == "" {
		return defs.ExtensionStatus{
			State:  defs.ExtensionStateNeedsSetup,
			Detail: "Choose a model below. This server did not say which models it has.",
		}
	}
	return defs.ExtensionStatus{
		State: defs.ExtensionStateRunning,
		Metrics: []defs.ExtensionMetric{
			{Label: "Open conversations", Value: fmt.Sprint(e.api.aiSessions().count())},
		},
	}
}

// aiResolveModel fills in the model of settings that name none: it is
// the model of the connection the assistant uses. A connection that
// cannot be found leaves it empty; whoever opens a conversation meets
// that error themselves.
func (a *API) aiResolveModel(ctx context.Context, s *aiSettings) {
	if s.Model != "" || a.Store == nil {
		return
	}
	if conn, err := a.aiConnectionFor(ctx, s.ConnectionID); err == nil {
		s.Model = aiDefaultModelFor(conn)
	}
}

// aiAssistantSettings reads the assistant's switch and settings. The
// model it returns is the one to use: the chosen one, or the
// connection's when none is chosen.
func (a *API) aiAssistantSettings(ctx context.Context) (bool, aiSettings, error) {
	var s aiSettings
	a.mutex.RLock()
	reg := a.Extensions
	a.mutex.RUnlock()
	if reg == nil {
		return false, s, nil
	}
	ext, err := reg.Get(ctx, aiExtensionID)
	if err != nil {
		if errors.Is(err, extensions.ErrNotFound) {
			return false, s, nil
		}
		return false, s, err
	}
	raw, err := json.Marshal(ext.Settings)
	if err != nil {
		return false, s, err
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		return false, s, err
	}
	a.aiResolveModel(ctx, &s)
	// Which provider the connection is, whether or not a model is
	// chosen. A connection that cannot be found leaves it empty.
	if a.Store != nil {
		if conn, cerr := a.aiConnectionFor(ctx, s.ConnectionID); cerr == nil {
			s.Provider = conn.Provider
		}
	}
	return ext.Enabled, s, nil
}

// ---- conversations -------------------------------------------------

type aiSession struct {
	id string
	// key is what the session is stored under: its id for the plain
	// chat, the case and user for a chat inside an investigation.
	key string
	// task names the job the session does ("copilot", "triage",
	// "investigation"): its audit entries carry it.
	task         string
	userID       string
	connectionID string
	model        string
	// effort is how hard the model thinks in this conversation; like
	// the model, it was fixed when the conversation was opened.
	effort string
	// conv is the model's own memory of the conversation. It is nil
	// after a turn that did not end with an answer, and in a session
	// made from the journal: aiRebuild builds it when it is next needed.
	conv    ai.Conversation
	toolbox *aiToolbox

	mu sync.Mutex // one question at a time
	// usage is what the conversation consumed, for the audit entry
	// written when it ends. Helpers add to it from other goroutines,
	// so every write goes through addUsage.
	usageMu  sync.Mutex
	usage    ai.Usage
	closed   bool
	lastUsed time.Time
	// primed is set once the first question has been sent. A case
	// chat describes the case to the model in that first question.
	primed bool

	// What follows is the conversation's journal (ai_journal.go). A
	// session without one (a structured call) is not stored.

	// kind is the kind of conversation in the journal (store.AIConv*).
	kind string
	// system is the fixed prompt the conversation was opened with.
	system string
	// turn counts the user messages so far; turnSeq is the journal's
	// number of the newest one.
	turn    int
	turnSeq int
	// turnEnded is how the newest turn ended, in the journal's words;
	// empty while it runs and after it failed.
	turnEnded string
	// turnImages are the pictures sent with the newest turn's message.
	// They are kept only here, and go back on that message whenever
	// the conversation is rebuilt during the turn.
	turnImages [][]byte
	journal    *aiJournal
	// interrupted: the last turn was cut off, and the next message
	// says so to the model.
	interrupted bool
	// unsettled is the end of a turn that could not be written to the
	// journal; the next turn writes it first.
	unsettled *aiCloseSpec
	// lastUsage is what the newest reply consumed: how full the
	// model's context is.
	lastUsage ai.Usage
	// picBytes is the size of the pictures the model conversation holds.
	picBytes int64
	// compactions and refusals count, within one turn, how often the
	// conversation was shortened and how often the provider refused it
	// for its size.
	compactions int
	refusals    int
	// shortenedAt is one more than the journal's newest number when the
	// conversation was last shortened in this turn; 0 when it was not.
	shortenedAt int
}

// replySeq is the journal's newest number; 0 without a journal.
func (s *aiSession) replySeq() int {
	if s.journal == nil {
		return 0
	}
	s.journal.mu.Lock()
	defer s.journal.mu.Unlock()
	return s.journal.seq
}

// addUsage adds what a call consumed to the conversation's total.
func (s *aiSession) addUsage(u ai.Usage) {
	s.usageMu.Lock()
	s.usage.Add(u)
	s.usageMu.Unlock()
}

type aiSessionStore struct {
	mu       sync.Mutex
	sessions map[string]*aiSession
}

var (
	aiSessionStoresMu sync.Mutex
	aiSessionStores   = map[*API]*aiSessionStore{}
)

func (a *API) aiSessions() *aiSessionStore {
	aiSessionStoresMu.Lock()
	defer aiSessionStoresMu.Unlock()
	s, ok := aiSessionStores[a]
	if !ok {
		s = &aiSessionStore{sessions: map[string]*aiSession{}}
		aiSessionStores[a] = s
	}
	return s
}

// dropAIConversations forgets the conversations opened with one
// connection, or all of them when connectionID is empty, in the plain
// chat and in investigations alike, and ends the stored ones. A
// conversation that is answering this moment finishes its turn; it is
// ended when it is next asked for.
func (a *API) dropAIConversations(connectionID string) {
	for _, s := range []*aiSessionStore{a.aiSessions(), a.caseChatSessions()} {
		var dropped []*aiSession
		if connectionID == "" {
			dropped = s.dropAll()
		} else {
			dropped = s.dropConnection(connectionID)
		}
		for _, sess := range dropped {
			if sess.mu.TryLock() {
				sess.closed = true
				sess.mu.Unlock()
			}
		}
	}
	wctx, cancel := aiJournalCtx(context.Background())
	defer cancel()
	a.aiEndConnectionStored(wctx, connectionID)
}

func (s *aiSessionStore) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sessions)
}

// byID finds a session by the id of its conversation.
func (s *aiSessionStore) byID(id string) *aiSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, sess := range s.sessions {
		if sess.id == id {
			return sess
		}
	}
	return nil
}

func (s *aiSessionStore) get(key, userID string) *aiSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess := s.sessions[key]
	// A conversation belongs to the user who opened it.
	if sess == nil || sess.userID != userID {
		return nil
	}
	return sess
}

// put adds a session, first dropping idle ones and, if the store is
// still full, the one used longest ago. It returns what it dropped.
func (s *aiSessionStore) put(sess *aiSession) []*aiSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	var dropped []*aiSession
	now := time.Now()
	for key, old := range s.sessions {
		if now.Sub(old.lastUsed) > aiSessionIdle {
			dropped = append(dropped, old)
			delete(s.sessions, key)
		}
	}
	for len(s.sessions) >= aiMaxSessions {
		var oldest *aiSession
		for _, old := range s.sessions {
			if oldest == nil || old.lastUsed.Before(oldest.lastUsed) {
				oldest = old
			}
		}
		dropped = append(dropped, oldest)
		delete(s.sessions, oldest.key)
	}
	s.sessions[sess.key] = sess
	return dropped
}

// remove forgets a session. A newer session stored under the same key
// is left alone.
func (s *aiSessionStore) remove(sess *aiSession) {
	if s == nil {
		// A background job's session was never stored.
		return
	}
	s.mu.Lock()
	if s.sessions[sess.key] == sess {
		delete(s.sessions, sess.key)
	}
	s.mu.Unlock()
}

// dropConnection forgets the sessions of one connection and returns them.
func (s *aiSessionStore) dropConnection(connectionID string) []*aiSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	var dropped []*aiSession
	for key, sess := range s.sessions {
		if sess.connectionID == connectionID {
			dropped = append(dropped, sess)
			delete(s.sessions, key)
		}
	}
	return dropped
}

// dropAll forgets every session and returns them.
func (s *aiSessionStore) dropAll() []*aiSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	dropped := make([]*aiSession, 0, len(s.sessions))
	for _, sess := range s.sessions {
		dropped = append(dropped, sess)
	}
	s.sessions = map[string]*aiSession{}
	return dropped
}

func (a *API) auditAISession(action string, sess *aiSession, extra map[string]string) {
	attrs := map[string]string{
		"task": sess.task, "model": sess.model, "on_behalf_of": sess.toolbox.onBehalfOf,
	}
	for k, v := range extra {
		attrs[k] = v
	}
	a.emitAudit(defs.AuditLogEntryInput{
		ActorKind:     defs.AuditActorKindAI,
		ActorID:       sess.toolbox.actorID,
		Action:        action,
		Outcome:       defs.AuditOutcomeSuccess,
		ResourceKind:  "ai_session",
		ResourceID:    sess.id,
		CorrelationID: sess.toolbox.correlationID,
		SourceIP:      sess.toolbox.sourceIP,
		Attributes:    attrs,
	})
}

func (a *API) endAISession(sess *aiSession, why string) {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	a.endAISessionLocked(sess, why)
}

// endAISessionLocked is endAISession for a caller that holds sess.mu.
// A conversation that is working state loses its journal here: every
// way it ends removes what was stored of it. A kept conversation (a
// plain chat, the inbox) is only closed for the provider: its row,
// messages, calls and pictures stay.
func (a *API) endAISessionLocked(sess *aiSession, why string) {
	sess.usageMu.Lock()
	usage := sess.usage
	sess.usage = ai.Usage{}
	sess.usageMu.Unlock()
	sess.closed = true
	if aiKept(sess.kind) && sess.journal != nil {
		wctx, cancel := aiJournalCtx(context.Background())
		defer cancel()
		// The row says whether a session is open: one that was closed
		// already (by the sweep, or when its connection changed) is not
		// closed a second time.
		c, err := a.Store.AIConversations.Get(wctx, sess.id)
		if err != nil || !c.Live {
			return
		}
		a.auditAISession(auditActionAISessionEnded, sess, map[string]string{
			"reason":        why,
			"input_tokens":  fmt.Sprint(usage.InputTokens + usage.CacheReadTokens + usage.CacheWriteTokens),
			"output_tokens": fmt.Sprint(usage.OutputTokens),
		})
		if err := a.Store.AIConversations.SetLive(wctx, sess.id, false); err != nil {
			a.Log(logger.Warn, "assistant: a conversation could not be marked closed (%s): %v", sess.id, err)
		}
		return
	}
	a.auditAISession(auditActionAISessionEnded, sess, map[string]string{
		"reason":        why,
		"input_tokens":  fmt.Sprint(usage.InputTokens + usage.CacheReadTokens + usage.CacheWriteTokens),
		"output_tokens": fmt.Sprint(usage.OutputTokens),
	})
	if sess.journal == nil {
		return
	}
	wctx, cancel := aiJournalCtx(context.Background())
	defer cancel()
	if err := a.Store.AIConversations.Delete(wctx, sess.id); err != nil {
		// The sweep removes it later.
		a.Log(logger.Warn, "assistant: an ended conversation could not be removed (%s): %v", sess.id, err)
	}
}

// aiSessionSpec is what differs between the kinds of conversation:
// where it is kept, what the model is told and which tools it gets.
type aiSessionSpec struct {
	// sessions is where the conversation is kept for its next message;
	// nil for a background job, whose conversation is one turn long.
	sessions *aiSessionStore
	// key is the store key; empty uses the new session's id.
	key    string
	system string
	// tools are every tool of this kind of conversation; the role
	// decides which of them the model is shown and may call.
	tools []aiTool
	// caseID binds the case tools to one investigation.
	caseID string
	// extraAudit is added to the ai.session.started entry.
	extraAudit map[string]string
	// sourceIP is the address of the person asking; empty for a job.
	sourceIP string

	// The rest is for background jobs; a chat leaves it empty.

	// task is the job's name; empty means the chat ("copilot").
	task string
	// correlationID ties the audit entries of several sessions of one
	// job together; empty uses the session's id.
	correlationID string
	// actorName is the name a case shows for what the tools added;
	// empty means the chat's.
	actorName string

	// kind is the kind of conversation in the journal (store.AIConv*);
	// empty means the plain chat.
	kind string
	// jobKey finds a background conversation again after a stop.
	jobKey string
	// subjects is stored with the conversation: what it is about, for
	// the caller to read after a stop.
	subjects string
	// parentID is the conversation that started a helper.
	parentID string
}

// aiConnectionFor returns the connection a setting names. When it
// names none, or one that has since been removed, it is the first
// connection: a recorder set up with one API key has only that one.
func (a *API) aiConnectionFor(rctx context.Context, connectionID string) (*store.AIConnection, error) {
	if connectionID != "" {
		conn, err := a.Store.AIConnections.Get(rctx, connectionID)
		if !errors.Is(err, store.ErrAIConnectionNotFound) {
			return conn, err
		}
	}
	list, err := a.Store.AIConnections.List(rctx)
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, errors.New("the assistant has no connection to an AI provider; connect one in Assistant, Settings")
	}
	return list[0], nil
}

// openAISession starts a conversation for userID: the asking user in
// a chat, or the name a background job works under.
func (a *API) openAISession(
	rctx context.Context, settings aiSettings, userID string, role rbac.Role, spec aiSessionSpec,
) (*aiSession, error) {
	conn, err := a.aiConnectionFor(rctx, settings.ConnectionID)
	if err != nil {
		return nil, err
	}
	if settings.Model == "" {
		return nil, errAINoModel
	}
	provider, err := a.aiProviderFor(conn)
	if err != nil {
		return nil, err
	}
	// Nothing of this process is written to the journal before what
	// the last run left there is settled.
	if err := a.aiRecoverOnce(rctx); err != nil {
		return nil, fmt.Errorf("%w: %v", errAIJournalRead, err)
	}
	kind := spec.kind
	if kind == "" {
		kind = store.AIConvChat
	}
	task := spec.task
	if task == "" {
		task = aiTaskCopilot
	}
	id := uuid.NewString()
	key := spec.key
	if key == "" {
		key = id
	}
	correlationID := spec.correlationID
	if correlationID == "" {
		correlationID = id
	}
	sess := &aiSession{
		id:           id,
		key:          key,
		task:         task,
		userID:       userID,
		connectionID: conn.ID,
		model:        settings.Model,
		effort:       settings.Effort,
		lastUsed:     time.Now(),
		kind:         kind,
		system:       spec.system,
		toolbox: &aiToolbox{
			api:           a,
			role:          role,
			actorID:       task + ":" + settings.Model,
			onBehalfOf:    userID,
			correlationID: correlationID,
			sourceIP:      spec.sourceIP,
			tools:         spec.tools,
			caseID:        spec.caseID,
			actorName:     spec.actorName,
		},
	}
	sess.toolbox.sess = sess
	sess.journal = newAIJournal(a, sess)
	sess.conv = provider.NewConversation(ai.ConversationConfig{
		Model:  settings.Model,
		System: spec.system,
		Tools:  aiToolDefsOf(sess.toolbox.toolList(), role),
		Effort: settings.Effort,
	})
	// The conversation is stored before anything is done in it.
	wctx, cancel := context.WithTimeout(rctx, aiJournalWriteTimeout)
	err = a.Store.AIConversations.Insert(wctx, &store.AIConversation{
		ID: id, Kind: kind, State: store.AIConvIdle, Task: task, UserID: userID, Role: string(role),
		ConnectionID: conn.ID, Model: settings.Model, Effort: settings.Effort,
		CaseID: spec.caseID, JobKey: spec.jobKey, Subjects: spec.subjects, ParentID: spec.parentID,
		CorrelationID: correlationID, ActorName: spec.actorName,
	})
	cancel()
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errAIJournalWrite, err)
	}
	if spec.sessions != nil {
		for _, old := range spec.sessions.put(sess) {
			a.endAISession(old, "idle")
		}
	}
	a.startAISession(sess, conn.Provider, spec.extraAudit)
	return sess, nil
}

// startAISession writes the audit entry for a new session.
func (a *API) startAISession(sess *aiSession, provider string, extraAudit map[string]string) {
	started := map[string]string{"provider": provider}
	for k, v := range extraAudit {
		started[k] = v
	}
	a.auditAISession(auditActionAISessionStarted, sess, started)
}

// aiChatCall is a chat request that passed the checks every chat
// shares: who is asking, what they asked, and that the assistant is
// on.
type aiChatCall struct {
	userID string
	role   rbac.Role
	req    defs.AIChatRequest
	// images are the pictures sent with the message, each fitted to
	// aiPictureLongSide and written as JPEG.
	images   [][]byte
	settings aiSettings
	// connectionID is the connection a conversation opened now would
	// use; empty when there is none.
	connectionID string
}

// Limits on the pictures a person sends with a message.
const (
	aiChatImagesMax     = 4
	aiChatImageMaxBytes = 4 << 20
	// aiChatBodyMax is the largest body of POST /v1/ai/chat: four
	// pictures of 4 MiB each, in base64, and the message.
	aiChatBodyMax = 24 << 20
	// aiChatPictureWidth is the width of the copy a kept conversation
	// stores of each picture, for showing it again.
	aiChatPictureWidth = 512
	// aiPictureOnlyText is what is stored as the text of a message that
	// was only a picture.
	aiPictureOnlyText = "(picture)"
)

// aiChatCaller reads who is asking and what, for a chat that takes
// words only (the chat inside an investigation). It answers the
// request itself and returns false when the chat cannot go on.
func (a *API) aiChatCaller(ctx *gin.Context) (*aiChatCall, bool) {
	return a.aiChatCallerOf(ctx, false)
}

// aiChatCallerOf is aiChatCaller. With plain set it reads a request to
// the plain chat or the inbox, which may also carry pictures, answer a
// question or ask the last message again.
func (a *API) aiChatCallerOf(ctx *gin.Context, plain bool) (*aiChatCall, bool) {
	if !a.aiReady(ctx) {
		return nil, false
	}
	call := &aiChatCall{userID: principalFromContext(ctx).Sub}
	if v, ok := ctx.Get(rbac.ClaimsContextKey); ok {
		if claims, ok := v.(rbac.Claims); ok {
			call.role = claims.Role
			if call.userID == "" {
				call.userID = claims.UserID
			}
		}
	}
	if call.role == "" || call.userID == "" {
		a.writeError(ctx, http.StatusForbidden, errors.New("the assistant is for signed-in users"))
		return nil, false
	}
	var body []byte
	var err error
	if plain {
		buf := bytes.NewBuffer(nil)
		_, err = buf.ReadFrom(&customLimitReader{ctx.Request.Body, aiChatBodyMax})
		body = buf.Bytes()
	} else {
		body, err = readLimitedBody(ctx)
	}
	if err != nil {
		a.writeError(ctx, http.StatusBadRequest, err)
		return nil, false
	}
	if err := json.Unmarshal(body, &call.req); err != nil {
		a.writeError(ctx, http.StatusBadRequest, err)
		return nil, false
	}
	call.req.Message = strings.TrimSpace(call.req.Message)
	if !plain {
		call.req.Images, call.req.QuestionID, call.req.Retry = nil, "", false
	}
	if call.req.Retry {
		// The last message is asked again as it was stored.
		if call.req.SessionID == "" || call.req.Message != "" || len(call.req.Images) > 0 || call.req.QuestionID != "" {
			a.writeError(ctx, http.StatusBadRequest,
				errors.New("asking again takes the conversation's id and nothing else"))
			return nil, false
		}
		return call, true
	}
	if len(call.req.Images) > aiChatImagesMax {
		a.writeError(ctx, http.StatusBadRequest, fmt.Errorf("at most %d pictures can be sent with a message", aiChatImagesMax))
		return nil, false
	}
	for i, raw := range call.req.Images {
		if len(raw) > aiChatImageMaxBytes {
			a.writeError(ctx, http.StatusBadRequest, fmt.Errorf("picture %d is larger than 4 MiB", i+1))
			return nil, false
		}
		var jpg []byte
		img, err := decodePicture(raw)
		if err == nil {
			jpg, err = frames.JPEG(fitPicture(img, aiPictureLongSide), 0)
		}
		if err != nil {
			a.writeError(ctx, http.StatusBadRequest, fmt.Errorf("picture %d could not be read; use a JPEG or PNG picture", i+1))
			return nil, false
		}
		call.images = append(call.images, jpg)
	}
	// A picture with no words is a message, and an answer, too.
	if call.req.Message == "" && len(call.images) > 0 {
		call.req.Message = aiPictureOnlyText
	}
	if call.req.Message == "" || len(call.req.Message) > aiMaxMessageLen {
		a.writeError(ctx, http.StatusBadRequest, fmt.Errorf("the message must be 1 to %d characters", aiMaxMessageLen))
		return nil, false
	}
	return call, true
}

// errAIOff is what a chat is told while the assistant is switched off.
var errAIOff = errors.New("the AI assistant is switched off; an administrator can switch it on in Assistant, Settings")

// aiChatSettings reads whether the assistant is on and fills in the
// call's settings. It returns the HTTP status with an error.
func (a *API) aiChatSettings(rctx context.Context, call *aiChatCall) (int, error) {
	enabled, settings, err := a.aiAssistantSettings(rctx)
	if err != nil {
		return http.StatusInternalServerError, err
	}
	if !enabled {
		return http.StatusConflict, errAIOff
	}
	call.settings = settings
	if conn, err := a.aiConnectionFor(rctx, settings.ConnectionID); err == nil {
		call.connectionID = conn.ID
	}
	return 0, nil
}

// aiChatAllowed checks that the assistant is switched on and fills in
// the settings. It answers the
// request itself and returns false when the chat cannot go on.
func (a *API) aiChatAllowed(ctx *gin.Context, call *aiChatCall) bool {
	if status, err := a.aiChatSettings(ctx.Request.Context(), call); err != nil {
		a.writeError(ctx, status, err)
		return false
	}
	return true
}

var errAIConversationEnded = errors.New("that conversation has ended; start a new one")

// What a person is told when an answer hit one of the two fixed limits.
const (
	aiStoppedTooLong      = "The assistant stopped because it took too long."
	aiStoppedTooManySteps = "The assistant stopped because it took too many steps."
)

// aiSessionStale says why a chat inside an investigation must not be
// continued by this request, or "" when it may be: it is continued
// only while it is the one that would be opened now. The caller holds
// sess.mu. A plain chat and the inbox are never stale: they are closed
// for the provider and continued (aiContinue).
func aiSessionStale(sess *aiSession, call *aiChatCall) string {
	switch {
	case time.Since(sess.lastUsed) > aiSessionIdle:
		// Idle conversations are otherwise dropped only when another
		// one is opened, which on a quiet recorder may be never.
		return "idle"
	case sess.toolbox.role != call.role:
		return "role_changed"
	case sess.connectionID != call.connectionID:
		// The assistant now uses another connection: what is asked and
		// shown must not keep going to the old one.
		return "connection_changed"
	default:
		// The model and the effort of a conversation were fixed when it
		// was opened, so a change to either on the card ends it.
		model, effort := aiModelFor(aiPurposeChat, call.settings)
		if sess.model != model {
			return "model_changed"
		}
		if sess.effort != effort {
			return "effort_changed"
		}
	}
	return ""
}

// onV1AIChat serves POST /v1/ai/chat: one message to a plain chat or
// to the inbox, answered as a stream of server-sent events.
func (a *API) onV1AIChat(ctx *gin.Context) {
	call, ok := a.aiChatCallerOf(ctx, true)
	if !ok {
		return
	}
	rctx := ctx.Request.Context()
	// An answer to one of the assistant's questions is stored before
	// anything else, so it is kept whether or not the assistant can
	// read it now.
	var answering *store.AIQuestion
	if call.req.QuestionID != "" {
		if answering, ok = a.aiInboxAnswer(ctx, call); !ok {
			return
		}
	}
	// refuse answers a request that cannot become a turn. An answer
	// that was stored is not an error to the person who gave it.
	refuse := func(status int, err error, kept string) {
		if answering != nil {
			a.aiAnswerKept(ctx, call.req.SessionID, kept)
			return
		}
		a.writeError(ctx, status, err)
	}
	if status, err := a.aiChatSettings(rctx, call); err != nil {
		refuse(status, err, aiAnswerKeptOff)
		return
	}
	turn := aiTurn{sessions: a.aiSessions(), call: call, question: call.req.Message, images: call.images}
	var sess *aiSession
	var row *store.AIConversation
	if call.req.SessionID != "" {
		cont, no := a.aiContinue(rctx, call, clientIP(ctx))
		if no != nil {
			kept := aiAnswerKeptBusy
			if no.notSetUp {
				kept = aiAnswerKeptOff
			}
			refuse(no.status, no.err, kept)
			return
		}
		sess, row = cont.sess, cont.row
		if call.req.Retry {
			turn.question, turn.images = cont.text, cont.pictures
			turn.unstarted = cont.restore
		}
	} else {
		var err error
		sess, err = a.openAISession(rctx, aiSettingsFor(aiPurposeChat, call.settings), call.userID, call.role, aiSessionSpec{
			sessions: a.aiSessions(), system: aiSystemPrompt, tools: aiTools, sourceIP: clientIP(ctx),
			kind: store.AIConvChat,
		})
		switch {
		case errors.Is(err, errAIJournalRead), errors.Is(err, errAIJournalWrite):
			// The database failed, as it can for a chat that is
			// continued: this is not the assistant being off.
			a.writeError(ctx, http.StatusInternalServerError, err)
			return
		case err != nil:
			a.writeError(ctx, http.StatusConflict, err)
			return
		}
		if !sess.mu.TryLock() {
			a.writeError(ctx, http.StatusConflict, errAIStillAnswering)
			return
		}
	}
	defer sess.mu.Unlock()
	turn.sess = sess
	a.aiTurnLead(rctx, &turn, row, answering)
	a.runAITurn(ctx, turn)
}

// aiTurnLead fills in what the recorder puts in front of a message to
// a kept conversation, and what is stored once the message is: what
// the assistant remembers (once), the answers and outcomes it has not
// been told, and for the inbox its open questions. row is nil for a
// conversation opened by this request.
func (a *API) aiTurnLead(ctx context.Context, t *aiTurn, row *store.AIConversation, answering *store.AIQuestion) {
	sess := t.sess
	lead := a.aiChatMemoryLead(ctx, sess, sess.toolbox.role, nil)
	// The person's own pictures are the ones kept with the message.
	own := t.images
	var questionIDs, approvalIDs []string
	if row != nil {
		var told aiInboxTold
		if row.Kind == store.AIConvInbox {
			told = a.aiInboxLeadParts(ctx, row, answering, sess.toolbox.onItsOwn())
		} else {
			told = a.aiOutcomeLead(ctx, row.ID)
		}
		lead += told.text
		questionIDs, approvalIDs = told.questionIDs, told.approvalIDs
		if len(told.images) > 0 {
			t.images = append(append([][]byte{}, told.images...), own...)
		}
	}
	t.lead = lead
	t.afterAppend = func(seq int) {
		wctx, cancel := aiJournalCtx(ctx)
		defer cancel()
		if len(questionIDs) > 0 {
			if err := a.Store.AIQuestions.SetDelivered(wctx, questionIDs, seq); err != nil {
				a.Log(logger.Warn, "assistant: an answer could not be marked as read (%s): %v", sess.id, err)
			}
		}
		if len(approvalIDs) > 0 {
			if err := a.Store.AIApprovals.SetTold(wctx, approvalIDs, seq); err != nil {
				a.Log(logger.Warn, "assistant: an outcome could not be marked as told (%s): %v", sess.id, err)
			}
		}
		a.aiKeepPictures(wctx, sess.id, seq, -1, own)
	}
	t.untell = func() {
		wctx, cancel := aiJournalCtx(ctx)
		defer cancel()
		if len(questionIDs) > 0 {
			if err := a.Store.AIQuestions.SetDelivered(wctx, questionIDs, 0); err != nil {
				a.Log(logger.Warn, "assistant: an answer could not be kept for the next turn (%s): %v", sess.id, err)
			}
		}
		if len(approvalIDs) > 0 {
			if err := a.Store.AIApprovals.SetUntold(wctx, approvalIDs); err != nil {
				a.Log(logger.Warn, "assistant: an outcome could not be kept for the next turn (%s): %v", sess.id, err)
			}
		}
	}
}

// aiKeepPictures stores small copies of pictures of a kept conversation,
// so the client can show them when the conversation is read back. A
// copy that cannot be made or stored is logged and nothing else.
func (a *API) aiKeepPictures(ctx context.Context, convID string, seq, position int, pictures [][]byte) {
	if len(pictures) == 0 {
		return
	}
	if len(pictures) > aiChatImagesMax {
		pictures = pictures[:aiChatImagesMax]
	}
	copies := make([][]byte, 0, len(pictures))
	for _, p := range pictures {
		small, err := scaleDownJPEG(p, aiChatPictureWidth)
		if err != nil {
			a.Log(logger.Debug, "assistant: a picture of a conversation could not be kept (%s): %v", convID, err)
			continue
		}
		copies = append(copies, small)
	}
	if len(copies) == 0 {
		return
	}
	if _, err := a.Store.AIConversations.AddPictures(ctx, convID, seq, position, copies); err != nil {
		a.Log(logger.Warn, "assistant: the pictures of a conversation could not be kept (%s): %v", convID, err)
	}
}

// aiChatMemoryLead is what the assistant remembers, for the front of a
// conversation's first message: it goes in once, in the part a
// shortened conversation keeps. Only an administrator's or the owner's
// conversation gets it, as only theirs has the memory tools: the
// memory holds people's names and what they look like.
func (a *API) aiChatMemoryLead(ctx context.Context, sess *aiSession, role rbac.Role, cameraIDs []string) string {
	if sess.primed || (role != rbac.RoleAdmin && role != rbac.RoleOwner) {
		return ""
	}
	return a.aiMemoryLead(ctx, aiMemoryBlockOpts{CameraIDs: cameraIDs, Instructions: true})
}

// aiTurn is one question put to a conversation.
type aiTurn struct {
	sess *aiSession
	// sessions is the store the session is in, so a conversation that
	// cannot go on is taken out of it; nil when it is in none.
	sessions *aiSessionStore
	call     *aiChatCall
	// question is what the model is asked; the current time is put in
	// front of it.
	question string
	// onEvent, when set, is given every event of the stream as it is
	// sent, whether or not the client is still there to read it.
	onEvent func(defs.AIChatEvent)

	// The rest is for background jobs; a chat leaves it empty.

	// images are JPEG pictures sent with the question.
	images [][]byte
	// timeout bounds the turn; zero means aiChatTimeout.
	timeout time.Duration
	// endNow ends a session that cannot go on before the turn returns.
	// A chat's handler still holds the session then and ends it once
	// it lets go; a job is the only one that can reach its session and
	// wants the audit entry written before it carries on.
	endNow bool

	// lead is what the recorder puts in front of the question besides
	// the time line: a case chat's description of the case, a helper's
	// task prefix. The journal stores it apart from the question.
	lead string
	// resume continues a conversation that was cut off: no message is
	// sent, and the model goes on from the journal.
	resume bool
	// maxRounds limits the tool rounds; 0 means ai.MaxToolRounds.
	maxRounds int
	// settleLater: the caller saves something after the turn and calls
	// aiSettleTurn itself once that is done.
	settleLater bool
	// afterAppend, when set, is called once the message is stored, with
	// the number the journal gave it.
	afterAppend func(seq int)
	// untell, when set, takes back what afterAppend marked as read by
	// the assistant (the owner's answers, the outcomes of requests):
	// it is called when the message that carried them is hidden from
	// the model, so the next turn carries them again.
	untell func()
	// unstarted, when set, is called when the turn could not begin and
	// its message was not stored. A retry sets it: the message it took
	// out of the conversation is put back.
	unstarted func()
}

// aiTurnOutcome is how a turn went, for a caller that is not a
// browser reading the stream.
type aiTurnOutcome struct {
	// text is everything the model wrote in the turn.
	text string
	// usage is what this turn alone consumed.
	usage ai.Usage
	// model is the model that gave the last reply.
	model     string
	toolCalls int
	// toolLimit is true when the model reached the limit on steps.
	toolLimit bool
	// ended is why the turn stopped; empty when err is set.
	ended ai.Ended
	// message is the sentence the stream gave for a turn that did not
	// simply finish.
	message string
	// err is set when the turn failed or was cancelled part way.
	err error
	// sessionEnded says the conversation was ended here (a refusal,
	// or a journal it cannot be rebuilt from) and cannot be continued.
	// After a failure or too many steps it is kept, and a plain chat
	// and the inbox are never ended by a turn.
	sessionEnded bool
}

// runAITurn answers one question as a stream of server-sent events.
// The caller holds sess.mu and has written nothing to the response
// yet.
func (a *API) runAITurn(ctx *gin.Context, t aiTurn) {
	h := ctx.Writer.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no")
	ctx.Status(http.StatusOK)
	// The server ends a response it has not written to for its write
	// timeout (10 seconds by default; over HTTP/2 the stream is reset
	// when that passes, whether or not a write is waiting). The model
	// can think for longer than that without a word, so a comment line,
	// which a reader of server-sent events ignores, is written while
	// nothing else is.
	var mu sync.Mutex
	done := make(chan struct{})
	var beat sync.WaitGroup
	beat.Add(1)
	go func() {
		defer beat.Done()
		tick := time.NewTicker(aiStreamKeepAlive)
		defer tick.Stop()
		for {
			select {
			case <-done:
				return
			case <-tick.C:
				mu.Lock()
				_, _ = io.WriteString(ctx.Writer, ": waiting\n\n")
				ctx.Writer.Flush()
				mu.Unlock()
			}
		}
	}()
	a.runAITurnCore(ctx.Request.Context(), t, func(e defs.AIChatEvent) {
		data, merr := json.Marshal(e)
		if merr != nil {
			return
		}
		mu.Lock()
		_, _ = fmt.Fprintf(ctx.Writer, "data: %s\n\n", data)
		ctx.Writer.Flush()
		mu.Unlock()
	})
	close(done)
	beat.Wait()
}

// aiStreamKeepAlive is how often a chat's stream is written to while
// the assistant has nothing to say. It is well under the server's
// write timeout. Tests shorten it.
var aiStreamKeepAlive = 3 * time.Second

// runAITurnCore answers one question: it runs the model and its tools
// until it answers, the time limit passes or it has taken too many
// steps, and writes the audit entries. Every chat and every background job goes through here.
// Each event goes to t.onEvent and then to send; either may be nil.
// The caller holds sess.mu, or is the only one with the session.
//
// Every step is written to the conversation's journal before the next
// one is taken. A turn that fails, is stopped or takes too many steps
// leaves the conversation stored and interrupted: the next message
// rebuilds the model's memory from the journal and goes on.
func (a *API) runAITurnCore(rctx context.Context, t aiTurn, send func(defs.AIChatEvent)) *aiTurnOutcome {
	sess := t.sess
	out := &aiTurnOutcome{}
	emit := func(e defs.AIChatEvent) {
		if t.onEvent != nil {
			t.onEvent(e)
		}
		if send != nil {
			send(e)
		}
	}
	end := func(why string) {
		sess.closed = true
		out.sessionEnded = true
		t.sessions.remove(sess)
		if t.endNow {
			a.endAISessionLocked(sess, why)
		} else {
			go a.endAISession(sess, why)
		}
	}
	// notStarted is a turn the journal would not take: nothing ran,
	// and the conversation is kept as it was.
	notStarted := func(msg string, err error) *aiTurnOutcome {
		if t.unstarted != nil {
			// A retry had taken the message out; it is put back, and
			// the session, which no longer matches the journal, is
			// loaded again by the next message.
			t.unstarted()
			sess.closed = true
			if t.sessions != nil {
				t.sessions.remove(sess)
			}
		}
		out.err, out.message = err, msg
		emit(defs.AIChatEvent{Type: defs.AIChatEventError, SessionID: sess.id, Message: msg, Resumable: true})
		return out
	}
	// gone is a conversation whose stored row was removed under it
	// (its connection was replaced): whoever removed it wrote its end.
	gone := func() *aiTurnOutcome {
		sess.closed = true
		out.sessionEnded = true
		t.sessions.remove(sess)
		out.err, out.message = errAIConversationEnded, errAIConversationEnded.Error()
		emit(defs.AIChatEvent{Type: defs.AIChatEventError, SessionID: sess.id, Message: out.message})
		return out
	}
	convs := a.Store.AIConversations
	// A person is told that the next message goes on from here; a
	// background job has nobody to tell.
	hint := ""
	if aiKept(sess.kind) || sess.kind == store.AIConvCaseChat {
		hint = aiContinueHint
	}
	kept := aiKept(sess.kind)
	// declined is how a kept conversation goes on after the provider
	// declined it, or after its record turned out to be one no model
	// can be sent: the earlier messages are no longer shown to the
	// model, and the conversation is closed for the provider. The
	// person keeps everything and writes on.
	declined := func(why string) {
		wctx, cancel := aiJournalCtx(rctx)
		defer cancel()
		// The message being hidden may be the only place the model was
		// given an answer of the owner or the outcome of a request.
		// Those are taken back, so the next turn's lead carries them
		// again. Once only: when the turn before this one was declined
		// too, they may be what the provider declines, and giving them
		// again would end every turn the same way.
		if t.untell != nil && !t.resume {
			c, err := convs.Get(wctx, sess.id)
			if err == nil && (c.Compacted != aiDeclinedBlock || c.CompactedSeq != sess.turnSeq-1) {
				t.untell()
			}
		}
		if msgs, err := convs.Messages(wctx, sess.id, 0); err == nil && len(msgs) > 0 {
			if err := convs.SetCompacted(wctx, sess.id, aiDeclinedBlock, msgs[len(msgs)-1].Seq, ""); err != nil {
				a.Log(logger.Warn, "assistant: a declined conversation could not be shortened (%s): %v", sess.id, err)
			}
		}
		if sess.turnEnded != "" {
			a.aiSettleTurn(sess)
		}
		sess.conv, sess.interrupted = nil, false
		t.sessions.remove(sess)
		a.endAISessionLocked(sess, why)
	}

	// What the last run of the recorder left unfinished is settled
	// before anything of this turn is written.
	if err := a.aiRecoverOnce(rctx); err != nil {
		return notStarted(aiJournalUnreadable, fmt.Errorf("%w: %v", errAIJournalRead, err))
	}
	// The end of the last turn, if it could not be written then.
	if sess.unsettled != nil {
		wctx, cancel := aiJournalCtx(rctx)
		c, err := convs.Get(wctx, sess.id)
		if err == nil {
			_, _, err = a.aiCloseRound(wctx, c, sess.toolbox, *sess.unsettled)
		}
		cancel()
		if errors.Is(err, store.ErrAIConversationNotFound) {
			return gone()
		}
		if err != nil {
			return notStarted(aiJournalUnwritable, fmt.Errorf("%w: %v", errAIJournalWrite, err))
		}
		if sess.unsettled.TurnEnded != "" {
			sess.turnEnded = sess.unsettled.TurnEnded
		}
		sess.unsettled = nil
	}

	// The time goes here, not in the system prompt, so the prompt
	// stays byte-identical and cached.
	now := time.Now()
	zone, _ := now.Zone()
	lead := fmt.Sprintf("[Current time: %s. Recorder time zone: %s (%s).]\n\n",
		now.Format(time.RFC3339), now.Location().String(), zone)
	if sess.interrupted {
		lead += aiInterruptedNote
	}
	lead += t.lead
	question := lead + t.question

	wctx, cancel := context.WithTimeout(rctx, aiJournalWriteTimeout)
	if t.resume {
		// No message is sent: the journal already holds what is to be
		// answered.
		ok, err := convs.Claim(wctx, sess.id, store.AIConvInterrupted, store.AIConvRunning)
		cancel()
		if err != nil || !ok {
			out.err, out.message = errAIResumeGone, errAIResumeGone.Error()
			return out
		}
		// What the failed try said no longer stands.
		cctx, ccancel := aiJournalCtx(context.Background())
		_ = convs.SetTurnError(cctx, sess.id, "")
		ccancel()
	} else {
		// The message is stored before the model sees it: what the
		// recorder put in front, and the question, apart.
		actx, acancel := wctx, context.CancelFunc(func() {})
		if t.unstarted != nil {
			// A retry took this message out of the journal. It goes
			// back in also when the person has already left.
			actx, acancel = aiJournalCtx(rctx)
		}
		seq, turn, err := convs.AppendUser(actx, sess.id, lead, t.question, len(t.images))
		acancel()
		cancel()
		if errors.Is(err, store.ErrAIConversationNotFound) {
			return gone()
		}
		if err != nil {
			return notStarted(aiJournalUnwritable, fmt.Errorf("%w: %v", errAIJournalWrite, err))
		}
		sess.turn, sess.turnSeq = turn, seq
		sess.interrupted = false
		if sess.kind == store.AIConvChat && turn == 1 {
			// Until the model has named it, a chat is called by the
			// first words of its first message.
			tctx, tcancel := aiJournalCtx(rctx)
			if _, err := convs.SetTitle(tctx, sess.id, cutRunes(oneLine(t.question), aiTitleMaxRunes), store.AITitleAuto, ""); err != nil {
				a.Log(logger.Debug, "assistant: a chat could not be given a title (%s): %v", sess.id, err)
			}
			tcancel()
		}
		if t.afterAppend != nil {
			t.afterAppend(seq)
		}
	}
	sess.turnEnded, sess.compactions, sess.refusals, sess.turnImages = "", 0, 0, t.images
	sess.shortenedAt = 0
	harness := a.aiHarness()
	harness.setLive(sess.id, true)
	defer harness.setLive(sess.id, false)
	emit(defs.AIChatEvent{Type: defs.AIChatEventSession, SessionID: sess.id, Resumable: true})

	timeout := t.timeout
	if timeout <= 0 {
		timeout = aiChatTimeout
	}
	runCtx, cancel := context.WithTimeout(rctx, timeout)
	defer cancel()

	sess.primed = true
	// In use from now, so it is not taken for idle while it answers.
	sess.lastUsed = now
	cfg := ai.RunConfig{
		Images:    t.images,
		Steps:     sess.journal,
		MaxRounds: t.maxRounds,
		OnEvent: func(e ai.Event) {
			switch e.Kind {
			case ai.EventText:
				emit(defs.AIChatEvent{Type: defs.AIChatEventText, Text: e.Text})
			case ai.EventToolStarted:
				emit(defs.AIChatEvent{Type: defs.AIChatEventTool, Tool: &defs.AIChatTool{ID: e.Call.ID, Name: e.Call.Name, State: "started"}})
			case ai.EventToolFinished:
				tool := &defs.AIChatTool{
					ID: e.Call.ID, Name: e.Call.Name, State: "finished",
					Summary: e.Result.Summary, Failed: e.Result.IsError,
				}
				// The pictures the model saw are shown to the person
				// too, a few of them, as they were sent.
				for i, img := range e.Result.Images {
					if i >= 4 {
						break
					}
					tool.Thumbnails = append(tool.Thumbnails, img)
				}
				emit(defs.AIChatEvent{Type: defs.AIChatEventTool, Tool: tool})
				// A request for the owner's approval is shown as a card
				// right after the call that made it.
				if ap := a.aiApprovalOfResult(rctx, e.Call.Name, *e.Result); ap != nil {
					emit(defs.AIChatEvent{Type: defs.AIChatEventApproval, Approval: ap})
				}
			}
		},
	}
	// During the turn the conversation is shortened only when a request
	// was refused for its size or the next one would be (ai_compact.go).
	cfg.Refit = a.aiRefit(sess, emit)
	var res *ai.RunResult
	var runErr error
	if sess.conv != nil {
		// The model's own memory will hold this message's pictures too.
		sess.picBytes += aiPictureBytes(t.images)
	}
	// A conversation that has grown long is shortened now, before the
	// model is asked: nothing is in flight, so nothing is lost that the
	// journal does not hold.
	if why := a.aiCompactAtStart(sess, question); why != "" {
		_, err := a.aiCompact(runCtx, sess, why, false, true)
		switch {
		case err == nil:
			// The shorter conversation was built from the journal, which
			// holds the question.
			emit(aiCompactedEvent())
			cfg.Resume = true
		case errors.Is(err, errAINothingToCompact):
			// The turn goes on as it would have. Pictures of earlier
			// turns are held only by the model's own memory: one built
			// again from the journal has none of them.
			if why == aiCompactPictures && sess.picBytes > aiPictureBytes(t.images) {
				sess.conv = nil
			}
		default:
			// As for any step the journal could not take: the turn
			// stops and the conversation is kept.
			runErr = err
		}
	}
	if runErr == nil && sess.conv == nil {
		// The model's memory is gone (a turn that did not end with an
		// answer, or a restart): it is built again from the journal,
		// which now holds the question too.
		_, err := a.aiRebuild(runCtx, sess, false)
		switch {
		case err == nil:
			cfg.Resume = true
		case errors.Is(err, store.ErrAIConversationNotFound):
			return gone()
		case kept && errors.Is(err, errAIBadHistory):
			// What is stored cannot be sent to a model. The conversation
			// is kept for the person; the model starts again from the
			// next message.
			a.aiCloseTurn(rctx, sess, aiCloseSpec{Why: aiCloseFailed, State: store.AIConvIdle})
			declined("error")
			out.err, out.message = err, aiBadHistoryKept
			emit(defs.AIChatEvent{Type: defs.AIChatEventError, SessionID: sess.id, Message: out.message, Resumable: true})
			return out
		case kept && aiRebuildImpossible(err):
			// The key cannot be read or the connection is gone: that may
			// be put right, and the conversation is kept as it is.
			runErr = err
		case aiRebuildImpossible(err):
			// It cannot be continued at all.
			end("error")
			out.err, out.message = err, errAIConversationEnded.Error()
			emit(defs.AIChatEvent{Type: defs.AIChatEventError, SessionID: sess.id, Message: out.message})
			return out
		case runCtx.Err() != nil:
			// Stopped, or out of time, while the journal was read: as
			// for a turn stopped at any other step, the conversation is
			// kept.
			runErr = runCtx.Err()
		default:
			// The journal could not be read just now. The turn stops
			// and the conversation is kept: the failure may pass.
			runErr = ai.Temporary(fmt.Errorf("%w: %v", errAIJournalRead, err))
		}
	}
	if runErr == nil {
		res, runErr = ai.Run(runCtx, sess.conv, sess.toolbox, question, cfg)
	}
	sess.journal.flushAudits()

	// What was consumed goes on the audit entry that ends the session.
	if res != nil {
		sess.addUsage(res.Usage)
		sess.lastUsage = res.LastUsage
		sess.lastUsed = time.Now()
		model := res.Model
		if model == "" {
			model = sess.model
		}
		out.text, out.usage, out.model, out.toolCalls = res.Text, res.Usage, model, res.ToolCalls
		out.toolLimit = res.ToolLimit
	}
	if runErr != nil {
		// The round that was open is closed: every call gets a result,
		// the real one where the tool ran. The model's own memory may
		// hold a call with no answer, so it is dropped and built again
		// from the journal when the next message comes.
		why := aiCloseFailed
		if errors.Is(runErr, context.Canceled) {
			why = aiCloseStopped
		}
		a.aiCloseTurn(rctx, sess, aiCloseSpec{Why: why, State: store.AIConvInterrupted})
		sess.conv, sess.interrupted = nil, true
		msg := runErr.Error()
		if errors.Is(runErr, context.DeadlineExceeded) {
			msg = aiStoppedTooLong
		} else if errors.Is(runErr, context.Canceled) {
			msg = "Stopped."
		}
		out.err, out.message = runErr, msg
		if !errors.Is(runErr, context.Canceled) {
			// Kept, so that the conversation read back later says why,
			// and logged, because nothing else records it.
			a.Log(logger.Warn, "assistant: a turn failed (conversation %s, model %s): %v", sess.id, sess.model, runErr)
			if kept {
				wctx, wcancel := aiJournalCtx(context.Background())
				if err := a.Store.AIConversations.SetTurnError(wctx, sess.id, cutRunes(oneLine(msg), 500)); err != nil {
					a.Log(logger.Warn, "assistant: why a turn failed could not be kept (%s): %v", sess.id, err)
				}
				wcancel()
			}
		}
		emit(defs.AIChatEvent{Type: defs.AIChatEventError, SessionID: sess.id, Message: msg + hint, Resumable: true})
		return out
	}

	out.ended = res.Ended
	done := defs.AIChatEvent{Type: defs.AIChatEventDone, SessionID: sess.id, Ended: string(res.Ended)}
	if res.ToolLimit {
		done.Message = aiStoppedTooManySteps
	}
	out.message = done.Message
	switch res.Ended {
	case ai.EndedSteps:
		// The last reply asked for tools again. Its calls are answered
		// with the notice, so the conversation can go on.
		if a.aiCloseTurn(rctx, sess, aiCloseSpec{
			Why: aiCloseSteps, State: store.AIConvRunning, TurnEnded: store.AITurnSteps,
		}) {
			sess.turnEnded = store.AITurnSteps
		}
		sess.conv = nil
		done.Resumable = true
		done.Message = aiStoppedTooManySteps + hint
	case ai.EndedRefused:
		done.Message = "The provider declined to answer this."
		out.message = done.Message
		if kept {
			// The conversation stays the person's. So that the next
			// message is not declined for the same content, the model is
			// no longer shown what came before it.
			done.Resumable = true
			emit(done)
			declined("refused")
			return out
		}
		// A declined turn cannot be built on.
		end("refused")
	case ai.EndedTruncated:
		done.Message = "The answer was cut off at the length limit. Ask it to continue."
		out.message = done.Message
		// The model's memory may hold calls of the cut reply; the
		// journal holds it as text only.
		sess.conv = nil
	}
	emit(done)
	if !t.settleLater {
		a.aiSettleTurn(sess)
	}
	if sess.kind == store.AIConvChat && sess.turn == 1 && res.Ended == ai.EndedAnswered {
		a.aiTitleLater(sess, t.question, res.Text)
	}
	return out
}
