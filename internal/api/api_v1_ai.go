package api //nolint:revive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	// aiSessionIdle is how long a conversation is kept with no new
	// message. Conversations live in memory until cases store them.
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
var errAINoModel = errors.New("No model is chosen for the assistant. Choose one on the Extensions page.") //nolint:revive,staticcheck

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
	// Chat is open to every signed-in user; each tool checks what
	// that user may see.
	r.POST("/ai/chat", a.onV1AIChat)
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
		return nil, errors.New("the stored API key could not be read; replace it on the Extensions page")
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
		// Conversations opened with the old key are closed.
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
      "description": "The model that answers. It must be able to look at images and call tools. Until you choose one, the provider's usual model is used.",
      "format": "ai-model",
      "maxLength": ` + strconv.Itoa(ai.MaxModelID) + `
    },
    "effort": {
      "type": "string",
      "title": "Effort",
      "description": "How hard the model thinks before answering. Higher is more thorough and slower.",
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
		Summary: "Ask about what your cameras recorded and what happened on the recorder. The assistant searches events, " +
			"looks at frames from recordings and, for administrators, reads the audit log. It can also look at a camera live, move it, switch " +
			"its light and sound its siren when you ask, and each such act is logged. It cannot delete anything or change a " +
			"setting. Frames it looks at are sent to the provider you connect, under your own key. " +
			"While it is on, the recorder also has it write a short description of recorded footage in which a person, a vehicle " +
			"or an animal, or a bag, a knife or a bat was seen, or a camera reported more than motion (a doorbell press, a line crossing, tampering), so " +
			"footage can be searched by words; the frames it looks at for that are sent to the provider you connect. Footage " +
			"in which something only moved, or nothing happened, is never sent.",
		Schema: json.RawMessage(aiAssistantSchema),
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
	effort  string
	conv    ai.Conversation
	toolbox *aiToolbox

	mu sync.Mutex // one question at a time
	// usage is what the conversation consumed, for the audit entry
	// written when it ends.
	usage    ai.Usage
	closed   bool
	lastUsed time.Time
	// primed is set once the first question has been sent. A case
	// chat describes the case to the model in that first question.
	primed bool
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
// chat and in investigations alike.
func (a *API) dropAIConversations(connectionID string) {
	for _, s := range []*aiSessionStore{a.aiSessions(), a.caseChatSessions()} {
		if connectionID == "" {
			s.dropAll()
		} else {
			s.dropConnection(connectionID)
		}
	}
}

func (s *aiSessionStore) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sessions)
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

func (s *aiSessionStore) dropConnection(connectionID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, sess := range s.sessions {
		if sess.connectionID == connectionID {
			delete(s.sessions, key)
		}
	}
}

func (s *aiSessionStore) dropAll() {
	s.mu.Lock()
	s.sessions = map[string]*aiSession{}
	s.mu.Unlock()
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
func (a *API) endAISessionLocked(sess *aiSession, why string) {
	usage := sess.usage
	sess.closed = true
	a.auditAISession(auditActionAISessionEnded, sess, map[string]string{
		"reason":        why,
		"input_tokens":  fmt.Sprint(usage.InputTokens + usage.CacheReadTokens + usage.CacheWriteTokens),
		"output_tokens": fmt.Sprint(usage.OutputTokens),
	})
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
		return nil, errors.New("the assistant has no connection to an AI provider; connect one on the Extensions page")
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
	sess.conv = provider.NewConversation(ai.ConversationConfig{
		Model:  settings.Model,
		System: spec.system,
		Tools:  aiToolDefsOf(spec.tools, role),
		Effort: settings.Effort,
	})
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
	userID   string
	role     rbac.Role
	req      defs.AIChatRequest
	settings aiSettings
	// connectionID is the connection a conversation opened now would
	// use; empty when there is none.
	connectionID string
}

// aiChatCaller reads who is asking and what. It answers the request
// itself and returns false when the chat cannot go on.
func (a *API) aiChatCaller(ctx *gin.Context) (*aiChatCall, bool) {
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
	body, err := readLimitedBody(ctx)
	if err != nil {
		a.writeError(ctx, http.StatusBadRequest, err)
		return nil, false
	}
	if err := json.Unmarshal(body, &call.req); err != nil {
		a.writeError(ctx, http.StatusBadRequest, err)
		return nil, false
	}
	call.req.Message = strings.TrimSpace(call.req.Message)
	if call.req.Message == "" || len(call.req.Message) > aiMaxMessageLen {
		a.writeError(ctx, http.StatusBadRequest, fmt.Errorf("the message must be 1 to %d characters", aiMaxMessageLen))
		return nil, false
	}
	return call, true
}

// aiChatAllowed checks that the assistant is switched on and fills in
// the settings. It answers the
// request itself and returns false when the chat cannot go on.
func (a *API) aiChatAllowed(ctx *gin.Context, call *aiChatCall) bool {
	rctx := ctx.Request.Context()
	enabled, settings, err := a.aiAssistantSettings(rctx)
	if err != nil {
		a.writeError(ctx, http.StatusInternalServerError, err)
		return false
	}
	if !enabled {
		a.writeError(ctx, http.StatusConflict, errors.New("the AI assistant is switched off; an administrator can switch it on from the Extensions page"))
		return false
	}
	call.settings = settings
	if conn, err := a.aiConnectionFor(rctx, settings.ConnectionID); err == nil {
		call.connectionID = conn.ID
	}
	return true
}

var errAIConversationEnded = errors.New("that conversation has ended; start a new one")

// What a person is told when an answer hit one of the two fixed limits.
const (
	aiStoppedTooLong      = "The assistant stopped because it took too long."
	aiStoppedTooManySteps = "The assistant stopped because it took too many steps."
)

// aiSessionStale says why a conversation must not be continued by
// this request, or "" when it may be: it is continued only while it
// is the one that would be opened now. The caller holds sess.mu.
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

// onV1AIChat serves POST /v1/ai/chat: one question, answered as a
// stream of server-sent events.
func (a *API) onV1AIChat(ctx *gin.Context) {
	call, ok := a.aiChatCaller(ctx)
	if !ok || !a.aiChatAllowed(ctx, call) {
		return
	}
	var sess *aiSession
	if call.req.SessionID != "" {
		sess = a.aiSessions().get(call.req.SessionID, call.userID)
		if sess == nil {
			a.writeError(ctx, http.StatusNotFound, errAIConversationEnded)
			return
		}
	} else {
		var err error
		sess, err = a.openAISession(ctx.Request.Context(), aiSettingsFor(aiPurposeChat, call.settings), call.userID, call.role, aiSessionSpec{
			sessions: a.aiSessions(), system: aiSystemPrompt, tools: aiTools, sourceIP: clientIP(ctx),
		})
		if err != nil {
			a.writeError(ctx, http.StatusConflict, err)
			return
		}
	}
	if !sess.mu.TryLock() {
		a.writeError(ctx, http.StatusConflict, errors.New("the assistant is still answering the last message in this conversation"))
		return
	}
	if sess.closed {
		sess.mu.Unlock()
		a.writeError(ctx, http.StatusConflict, errAIConversationEnded)
		return
	}
	// The tools a conversation has were fixed, by role, when it was
	// opened. It is not continued for someone whose role has changed
	// since, nor after it has sat idle: it ends here, and the client
	// starts a new one, which gets today's permissions. It is not
	// replaced silently, because the new conversation would answer
	// without knowing what was said in this one.
	if why := aiSessionStale(sess, call); why != "" {
		sess.mu.Unlock()
		a.aiSessions().remove(sess)
		a.endAISession(sess, why)
		a.writeError(ctx, http.StatusNotFound, errAIConversationEnded)
		return
	}
	defer sess.mu.Unlock()
	a.runAITurn(ctx, aiTurn{sess: sess, sessions: a.aiSessions(), call: call, question: call.req.Message})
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
	// sessionEnded says the conversation was ended here (failure, too
	// many steps or refusal) and cannot be continued.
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
	a.runAITurnCore(ctx.Request.Context(), t, func(e defs.AIChatEvent) {
		data, merr := json.Marshal(e)
		if merr != nil {
			return
		}
		_, _ = fmt.Fprintf(ctx.Writer, "data: %s\n\n", data)
		ctx.Writer.Flush()
	})
}

// runAITurnCore answers one question: it runs the model and its tools
// until it answers, the time limit passes or it has taken too many
// steps, and writes the audit entries. Every chat and every background job goes through here.
// Each event goes to t.onEvent and then to send; either may be nil.
// The caller holds sess.mu, or is the only one with the session.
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
	emit(defs.AIChatEvent{Type: defs.AIChatEventSession, SessionID: sess.id})

	timeout := t.timeout
	if timeout <= 0 {
		timeout = aiChatTimeout
	}
	runCtx, cancel := context.WithTimeout(rctx, timeout)
	defer cancel()
	// The time goes here, not in the system prompt, so the prompt
	// stays byte-identical and cached.
	now := time.Now()
	zone, _ := now.Zone()
	question := fmt.Sprintf("[Current time: %s. Recorder time zone: %s (%s).]\n\n%s",
		now.Format(time.RFC3339), now.Location().String(), zone, t.question)

	sess.primed = true
	// In use from now, so it is not taken for idle while it answers.
	sess.lastUsed = now
	res, runErr := ai.Run(runCtx, sess.conv, sess.toolbox, question, ai.RunConfig{
		Images: t.images,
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
			}
		},
	})

	// What was consumed goes on the audit entry that ends the session.
	if res != nil {
		sess.usage.Add(res.Usage)
		sess.lastUsed = time.Now()
		model := res.Model
		if model == "" {
			model = sess.model
		}
		out.text, out.usage, out.model, out.toolCalls = res.Text, res.Usage, model, res.ToolCalls
		out.toolLimit = res.ToolLimit
	}
	if runErr != nil {
		// A conversation that failed mid-turn may hold a tool call
		// with no answer; it cannot be continued safely.
		end("error")
		msg := runErr.Error()
		if errors.Is(runErr, context.DeadlineExceeded) {
			msg = aiStoppedTooLong
		} else if errors.Is(runErr, context.Canceled) {
			msg = "Stopped."
		}
		out.err, out.message = runErr, msg
		emit(defs.AIChatEvent{Type: defs.AIChatEventError, SessionID: sess.id, Message: msg})
		return out
	}

	out.ended = res.Ended
	done := defs.AIChatEvent{Type: defs.AIChatEventDone, SessionID: sess.id, Ended: string(res.Ended)}
	if res.ToolLimit {
		done.Message = aiStoppedTooManySteps
	}
	switch res.Ended {
	case ai.EndedSteps:
		// It was left holding a tool call with no answer.
		end("steps")
	case ai.EndedRefused:
		done.Message = "The provider declined to answer this."
		// A declined turn cannot be built on.
		end("refused")
	case ai.EndedTruncated:
		done.Message = "The answer was cut off at the length limit. Ask it to continue."
	}
	out.message = done.Message
	emit(done)
	return out
}
