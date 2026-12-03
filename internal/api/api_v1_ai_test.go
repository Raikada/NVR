package api //nolint:revive

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/ai"
	"github.com/bluenviron/mediamtx/internal/cameracred"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/extensions"
	"github.com/bluenviron/mediamtx/internal/frames/framestest"
	"github.com/bluenviron/mediamtx/internal/rbac"
	"github.com/bluenviron/mediamtx/internal/store"
)

// fakeProvider stands in for a model provider: it accepts one key and
// replies from a script, recording what it was asked.
type fakeProvider struct {
	goodKey string
	key     string
	// kind and baseURL are what the provider was last opened with.
	kind    ai.ProviderKind
	baseURL string
	// models is what the provider lists; nil lists the two below.
	models []ai.ModelInfo
	// listed counts the calls of ListModels.
	listed int
	script func(step int, results []ai.ToolResult) ai.Turn

	cfg     ai.ConversationConfig
	steps   int
	results [][]ai.ToolResult
	users   []string
	// images are the pictures of each message sent with pictures.
	images [][][]byte
}

func (p *fakeProvider) ListModels(context.Context) ([]ai.ModelInfo, error) {
	if p.key != p.goodKey {
		return nil, errors.New("the provider did not accept the API key")
	}
	p.listed++
	if p.models != nil {
		return p.models, nil
	}
	return []ai.ModelInfo{{ID: "claude-opus-5-5", DisplayName: "Claude Opus 5.5"}, {ID: "mystery-1", DisplayName: "Mystery"}}, nil
}

func (p *fakeProvider) NewConversation(cfg ai.ConversationConfig) ai.Conversation {
	p.cfg = cfg
	return p
}

func (p *fakeProvider) reply(results []ai.ToolResult, onText func(string)) (*ai.Turn, error) {
	t := p.script(p.steps, results)
	p.steps++
	if t.Text != "" && onText != nil {
		onText(t.Text)
	}
	if t.Model == "" {
		t.Model = p.cfg.Model
	}
	return &t, nil
}

func (p *fakeProvider) SendUser(_ context.Context, text string, onText func(string)) (*ai.Turn, error) {
	p.users = append(p.users, text)
	return p.reply(nil, onText)
}

func (p *fakeProvider) SendUserImages(_ context.Context, text string, images [][]byte, onText func(string)) (*ai.Turn, error) {
	p.users = append(p.users, text)
	p.images = append(p.images, images)
	return p.reply(nil, onText)
}

func (p *fakeProvider) SendToolResults(_ context.Context, _ []ai.ToolCall, results []ai.ToolResult, onText func(string)) (*ai.Turn, error) {
	p.results = append(p.results, results)
	return p.reply(results, onText)
}

func (p *fakeProvider) Continue(_ context.Context, onText func(string)) (*ai.Turn, error) {
	return p.reply(nil, onText)
}

type aiTestEnv struct {
	api      *API
	srv      *httptest.Server
	provider *fakeProvider
	role     rbac.Role
	dir      string
}

func newAITestEnv(t *testing.T) *aiTestEnv {
	t.Helper()
	gin.SetMode(gin.TestMode)
	// The audit log is shared by the whole package: start each test
	// with an empty one, so it counts only its own entries.
	defaultAuditBuffer().Clear()
	defaultAuditChain().resetForTests()
	t.Cleanup(func() { defaultAuditChain().resetForTests() })

	dir := t.TempDir()
	a := newTestAPI(t, dir)
	st, err := store.Open(":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { st.Close() })
	vault, err := cameracred.Open(t.TempDir())
	require.NoError(t, err)
	a.Store, a.Vault = st, vault
	a.Extensions = extensions.NewRegistry(ExtensionStore{Repo: st.Extensions})
	require.NoError(t, a.Extensions.Register(NewAIAssistantExtension(a)))
	t.Cleanup(func() {
		aiSessionStoresMu.Lock()
		delete(aiSessionStores, a)
		aiSessionStoresMu.Unlock()
	})

	env := &aiTestEnv{api: a, role: rbac.RoleAdmin, dir: dir, provider: &fakeProvider{goodKey: "sk-test-good-key-1234"}}
	old := newAIProvider
	newAIProvider = func(kind ai.ProviderKind, key, baseURL string) (ai.Provider, error) {
		if kind != ai.ProviderAnthropic && kind != ai.ProviderOpenAICompatible {
			return nil, ai.ErrUnknownProvider
		}
		env.provider.key, env.provider.kind, env.provider.baseURL = key, kind, baseURL
		return env.provider, nil
	}
	t.Cleanup(func() { newAIProvider = old })

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set(rbac.ClaimsContextKey, rbac.Claims{UserID: "user-1", Username: "ethan", Role: env.role})
		setPrincipalOnContext(c, &Principal{Sub: "user-1", PrincipalKind: defs.AuditActorKindLocalUser})
	})
	g := r.Group("/v1")
	a.registerV1AI(g)
	a.registerV1Extensions(g)
	env.srv = httptest.NewServer(r)
	t.Cleanup(env.srv.Close)
	return env
}

func (e *aiTestEnv) do(t *testing.T, method, path string, body any) (*http.Response, []byte) {
	t.Helper()
	var rd *bytes.Reader
	if body != nil {
		b, err := json.Marshal(body)
		require.NoError(t, err)
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	req, err := http.NewRequest(method, e.srv.URL+path, rd)
	require.NoError(t, err)
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer res.Body.Close()
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(res.Body)
	return res, buf.Bytes()
}

func (e *aiTestEnv) chat(t *testing.T, req defs.AIChatRequest) (int, []defs.AIChatEvent, string) {
	t.Helper()
	res, body := e.do(t, http.MethodPost, "/v1/ai/chat", req)
	if res.StatusCode != http.StatusOK {
		return res.StatusCode, nil, string(body)
	}
	var events []defs.AIChatEvent
	sc := bufio.NewScanner(bytes.NewReader(body))
	sc.Buffer(make([]byte, 0, 1<<20), 8<<20)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var ev defs.AIChatEvent
		require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev))
		events = append(events, ev)
	}
	return res.StatusCode, events, ""
}

func auditActions(t *testing.T) map[string][]defs.AuditLogEntry {
	t.Helper()
	FlushViewAudit()
	entries, err := auditEntriesBetween(time.Time{}, time.Time{})
	require.NoError(t, err)
	out := map[string][]defs.AuditLogEntry{}
	for _, e := range entries {
		out[e.Action] = append(out[e.Action], e)
	}
	return out
}

func TestAIConnectionsKeepKeysWriteOnly(t *testing.T) {
	env := newAITestEnv(t)

	// A key the provider rejects is not stored.
	res, body := env.do(t, http.MethodPost, "/v1/ai/connections", defs.AIConnectionCreate{
		Name: "Claude", Provider: "anthropic", APIKey: "sk-test-wrong-key-0000",
	})
	require.Equal(t, http.StatusBadRequest, res.StatusCode)
	require.Contains(t, string(body), "was not saved")
	require.NotContains(t, string(body), "sk-test")

	res, body = env.do(t, http.MethodPost, "/v1/ai/connections", defs.AIConnectionCreate{
		Name: "Claude", Provider: "anthropic", APIKey: env.provider.goodKey,
	})
	require.Equal(t, http.StatusCreated, res.StatusCode, string(body))
	var conn defs.AIConnection
	require.NoError(t, json.Unmarshal(body, &conn))
	require.Equal(t, "1234", conn.KeyLast4)
	require.False(t, conn.Local)
	require.NotContains(t, string(body), env.provider.goodKey)

	// At rest the key is encrypted.
	row, err := env.api.Store.AIConnections.Get(context.Background(), conn.ID)
	require.NoError(t, err)
	require.NotContains(t, string(row.KeyCiphertext), "sk-test")

	res, body = env.do(t, http.MethodGet, "/v1/ai/connections", nil)
	require.Equal(t, http.StatusOK, res.StatusCode)
	require.NotContains(t, string(body), env.provider.goodKey)

	res, body = env.do(t, http.MethodGet, "/v1/ai/connections/"+conn.ID+"/models", nil)
	require.Equal(t, http.StatusOK, res.StatusCode, string(body))
	var models defs.AIModelList
	require.NoError(t, json.Unmarshal(body, &models))
	require.Len(t, models.Items, 2)
	require.NotContains(t, string(body), "priced")

	// Replace with a bad key: refused, the old one stays.
	bad := "sk-test-other-bad-9999"
	res, _ = env.do(t, http.MethodPatch, "/v1/ai/connections/"+conn.ID, defs.AIConnectionUpdate{APIKey: &bad})
	require.Equal(t, http.StatusBadRequest, res.StatusCode)
	row, _ = env.api.Store.AIConnections.Get(context.Background(), conn.ID)
	require.Equal(t, "1234", row.KeyLast4)

	name := "Main"
	res, body = env.do(t, http.MethodPatch, "/v1/ai/connections/"+conn.ID, defs.AIConnectionUpdate{Name: &name, APIKey: &env.provider.goodKey})
	require.Equal(t, http.StatusOK, res.StatusCode, string(body))

	res, _ = env.do(t, http.MethodDelete, "/v1/ai/connections/"+conn.ID, nil)
	require.Equal(t, http.StatusNoContent, res.StatusCode)
	res, _ = env.do(t, http.MethodDelete, "/v1/ai/connections/"+conn.ID, nil)
	require.Equal(t, http.StatusNotFound, res.StatusCode)

	acts := auditActions(t)
	require.Len(t, acts[auditActionAIConnectionAdded], 1)
	require.Len(t, acts[auditActionAIConnectionReplaced], 1)
	require.Len(t, acts[auditActionAIConnectionRemoved], 1)
	added := acts[auditActionAIConnectionAdded][0]
	require.Equal(t, "1234", added.Attributes["key_last4"])
	for _, list := range acts {
		for _, e := range list {
			require.NotContains(t, fmt.Sprint(e.Attributes), "sk-test")
		}
	}
}

func TestAIChatLooksAtFramesAndIsAudited(t *testing.T) {
	env := newAITestEnv(t)
	start := time.Date(2026, 12, 1, 14, 0, 0, 0, time.Local)
	require.NoError(t, os.MkdirAll(filepath.Join(env.dir, "cam1"), 0o755))
	framestest.WriteSegment(t, filepath.Join(env.dir, "cam1", "2026-12-01_14-00-00-000000.mp4"), 50, true)
	cam := cameraIDFromPathName("cam1")
	rfc := func(sec float64) string {
		return start.Add(time.Duration(sec * float64(time.Second))).Format(time.RFC3339Nano)
	}

	// Off: refused, and it cannot be switched on with no connection.
	code, _, msg := env.chat(t, defs.AIChatRequest{Message: "hello"})
	require.Equal(t, http.StatusConflict, code)
	require.Contains(t, msg, "switched off")
	on := true
	res, _ := env.do(t, http.MethodPatch, "/v1/extensions/"+aiExtensionID, defs.ExtensionUpdate{Enabled: &on})
	require.Equal(t, http.StatusConflict, res.StatusCode)

	// Setting up takes an API key and nothing else: the connection is
	// named for its provider, and the assistant is switched on with
	// its defaults.
	res, body := env.do(t, http.MethodPost, "/v1/ai/connections", defs.AIConnectionCreate{
		Provider: "anthropic", APIKey: env.provider.goodKey,
	})
	require.Equal(t, http.StatusCreated, res.StatusCode, string(body))
	var conn defs.AIConnection
	require.NoError(t, json.Unmarshal(body, &conn))
	require.Equal(t, "Claude", conn.Name)
	res, body = env.do(t, http.MethodPatch, "/v1/extensions/"+aiExtensionID, defs.ExtensionUpdate{Enabled: &on})
	require.Equal(t, http.StatusOK, res.StatusCode, string(body))
	var ext defs.Extension
	require.NoError(t, json.Unmarshal(body, &ext))
	require.Equal(t, defs.ExtensionStateRunning, ext.Status.State)
	require.True(t, ext.Requirements[0].Met)
	// Connection, model and effort are all there is to set.
	var schema struct {
		Order      []string                  `json:"x-order"`
		Properties map[string]map[string]any `json:"properties"`
	}
	require.NoError(t, json.Unmarshal(ext.SettingsSchema, &schema))
	require.Equal(t, []string{"connection_id", "model", "effort"}, schema.Order)
	require.Len(t, schema.Properties, 3)
	// The model has no default of its own: it follows the connection.
	require.NotContains(t, schema.Properties["model"], "default")
	require.NotContains(t, schema.Properties["model"], "minLength")
	require.NotContains(t, ext.Settings, "model")
	require.Equal(t, "claude-opus-5-5", conn.DefaultModel)
	require.Equal(t, "high", schema.Properties["effort"]["default"])
	_, settings, err := env.api.aiAssistantSettings(context.Background())
	require.NoError(t, err)
	require.Equal(t, aiSettings{Model: "claude-opus-5-5", Effort: "high", Provider: "anthropic"}, settings)
	res, body = env.do(t, http.MethodPatch, "/v1/extensions/"+aiExtensionID, defs.ExtensionUpdate{
		Settings: map[string]any{"effort": "medium"},
	})
	require.Equal(t, http.StatusOK, res.StatusCode, string(body))

	in := func(v map[string]any) json.RawMessage { b, _ := json.Marshal(v); return b }
	env.provider.script = func(step int, results []ai.ToolResult) ai.Turn {
		u := ai.Usage{InputTokens: 1000, OutputTokens: 100}
		switch step {
		case 0:
			return ai.Turn{Text: "Let me look.", Stop: ai.StopToolUse, Usage: u, ToolCalls: []ai.ToolCall{
				{ID: "t1", Name: "get_contact_sheet", Input: in(map[string]any{"camera": cam, "from": rfc(0), "to": rfc(5), "count": 4})},
				{ID: "t2", Name: "get_frames", Input: in(map[string]any{"camera": cam, "from": rfc(1), "to": rfc(2), "every": 0.5})},
				{ID: "t3", Name: "get_frames", Input: in(map[string]any{"camera": cam, "from": rfc(0), "to": rfc(5), "every": 0.1})},
				{ID: "t4", Name: "delete_footage", Input: in(map[string]any{})},
				{ID: "t5", Name: "link_to", Input: in(map[string]any{"camera": cam, "at": rfc(1.5)})},
			}}
		default:
			return ai.Turn{Text: "Nothing moved.", Stop: ai.StopEnd, Usage: u}
		}
	}

	code, events, msg := env.chat(t, defs.AIChatRequest{Message: "anything at 2pm?"})
	require.Equal(t, http.StatusOK, code, msg)
	require.Equal(t, defs.AIChatEventSession, events[0].Type)
	sessionID := events[0].SessionID
	require.NotEmpty(t, sessionID)
	last := events[len(events)-1]
	require.Equal(t, defs.AIChatEventDone, last.Type)
	require.Equal(t, "answered", last.Ended)
	for _, e := range events {
		require.NotEqual(t, defs.AIChatEventType("usage"), e.Type, "the stream carries no usage")
	}

	var text strings.Builder
	tools := map[string]*defs.AIChatTool{}
	for _, e := range events {
		if e.Type == defs.AIChatEventText {
			text.WriteString(e.Text)
		}
		if e.Type == defs.AIChatEventTool && e.Tool.State == "finished" {
			tools[e.Tool.ID] = e.Tool
		}
	}
	require.Equal(t, "Let me look.\n\nNothing moved.", text.String())
	require.Contains(t, tools["t1"].Summary, "Looked at 4 frames")
	require.Len(t, tools["t1"].Thumbnails, 1)
	require.Contains(t, tools["t2"].Summary, "Looked at 2 frames")
	require.True(t, tools["t3"].Failed, "50 frames is over the cap and must be refused, not cut short")
	require.True(t, tools["t4"].Failed)
	require.False(t, tools["t5"].Failed)

	// What the model was sent.
	require.Equal(t, "claude-opus-5-5", env.provider.cfg.Model)
	require.Equal(t, "medium", env.provider.cfg.Effort)
	require.Equal(t, aiSystemPrompt, env.provider.cfg.System)
	require.True(t, strings.HasPrefix(env.provider.users[0], "[Current time: "))
	require.True(t, strings.HasSuffix(env.provider.users[0], "anything at 2pm?"))
	sent := env.provider.results[0]
	require.Len(t, sent, 5)
	require.Len(t, sent[0].Images, 1)
	require.Len(t, sent[1].Images, 2)
	require.Contains(t, sent[2].Text, "cap")
	require.Contains(t, sent[3].Text, "no tool named")
	require.Contains(t, sent[4].Text, "#playback?")
	img := decodeJPEGToRGBA(t, sent[1].Images[0])
	require.Equal(t, framestest.Width, img.Bounds().Dx(), "a frame is never scaled above its source")

	acts := auditActions(t)
	require.Len(t, acts[auditActionAISessionStarted], 1)
	require.Len(t, acts[auditActionAIToolCalled], 5)
	for _, e := range acts[auditActionAIToolCalled] {
		require.Equal(t, defs.AuditActorKindAI, e.ActorKind)
		require.Equal(t, "copilot:claude-opus-5-5", e.ActorID)
		require.Equal(t, "user-1", e.Attributes["on_behalf_of"])
		require.Equal(t, sessionID, e.CorrelationID)
	}
	require.Equal(t, "2", acts[auditActionAIToolCalled][1].Attributes["frame_count"])
	require.Equal(t, defs.AuditOutcomeFailure, acts[auditActionAIToolCalled][3].Outcome)
	var aiViews int
	for _, e := range acts[auditActionFramesAccessed] {
		if e.ActorKind == defs.AuditActorKindAI {
			aiViews++
			require.Equal(t, "user-1", e.Attributes["on_behalf_of"])
		}
	}
	require.Positive(t, aiViews, "frames the assistant looked at are in the viewing log")

	// The same conversation continues; another user cannot use it.
	code, events, msg = env.chat(t, defs.AIChatRequest{SessionID: sessionID, Message: "thanks"})
	require.Equal(t, http.StatusOK, code, msg)
	require.Equal(t, sessionID, events[0].SessionID)

	// A viewer is not shown the audit tools.
	require.Contains(t, toolNames(aiToolDefs(rbac.RoleAdmin)), "search_audit")
	require.NotContains(t, toolNames(aiToolDefs(rbac.RoleViewer)), "search_audit")
	require.Contains(t, toolNames(aiToolDefs(rbac.RoleViewer)), "get_frames")

	// A model that never stops asking for tools is stopped after a
	// fixed number of steps, and the person is told why.
	env.provider.steps = 0
	env.provider.script = func(int, []ai.ToolResult) ai.Turn {
		return ai.Turn{Stop: ai.StopToolUse, Usage: ai.Usage{InputTokens: 10, OutputTokens: 5},
			ToolCalls: []ai.ToolCall{{ID: "x", Name: "list_cameras", Input: in(map[string]any{})}}}
	}
	code, events, msg = env.chat(t, defs.AIChatRequest{Message: "keep going"})
	require.Equal(t, http.StatusOK, code, msg)
	last = events[len(events)-1]
	require.Equal(t, "steps", last.Ended)
	require.Equal(t, "The assistant stopped because it took too many steps. Send a message to continue.", last.Message)
	require.True(t, last.Resumable, "the conversation is kept after too many steps")
	require.Equal(t, ai.MaxToolRounds+2, env.provider.steps)
	// It is kept, with what it used so far, until it ends some other
	// way: here by sitting idle.
	stuckID := events[0].SessionID
	kept := env.api.aiSessions().get(stuckID, "user-1")
	require.NotNil(t, kept)
	kept.mu.Lock()
	kept.lastUsed = time.Now().Add(-aiSessionIdle - time.Minute)
	kept.mu.Unlock()
	code, _, _ = env.chat(t, defs.AIChatRequest{SessionID: stuckID, Message: "more"})
	require.Equal(t, http.StatusNotFound, code)
	var stuck *defs.AuditLogEntry
	require.Eventually(t, func() bool {
		for _, e := range auditActions(t)[auditActionAISessionEnded] {
			if e.CorrelationID == stuckID && e.Attributes["reason"] == "idle" {
				stuck = &e
			}
		}
		return stuck != nil
	}, 2*time.Second, 10*time.Millisecond)
	// Token counts stay on the audit entry; nothing is priced.
	require.Equal(t, fmt.Sprint(10*(ai.MaxToolRounds+2)), stuck.Attributes["input_tokens"])
	require.NotContains(t, stuck.Attributes, "cost_usd")

	// One that answers once it is told to stop looking keeps its
	// conversation, and the person is still told.
	env.provider.steps = 0
	env.provider.script = func(step int, _ []ai.ToolResult) ai.Turn {
		if step > ai.MaxToolRounds {
			return ai.Turn{Text: "Best I can say.", Stop: ai.StopEnd}
		}
		return ai.Turn{Stop: ai.StopToolUse,
			ToolCalls: []ai.ToolCall{{ID: "x", Name: "list_cameras", Input: in(map[string]any{})}}}
	}
	code, events, msg = env.chat(t, defs.AIChatRequest{Message: "look everywhere"})
	require.Equal(t, http.StatusOK, code, msg)
	last = events[len(events)-1]
	require.Equal(t, "answered", last.Ended)
	require.Equal(t, "The assistant stopped because it took too many steps.", last.Message)

	// The assistant keeps working when the connection it was set to has
	// been removed and another key connected.
	res, _ = env.do(t, http.MethodDelete, "/v1/ai/connections/"+conn.ID, nil)
	require.Equal(t, http.StatusNoContent, res.StatusCode)
	_, _, msg = env.chat(t, defs.AIChatRequest{Message: "hello"})
	require.Contains(t, msg, "connect one on the Extensions page")
	res, body = env.do(t, http.MethodPost, "/v1/ai/connections", defs.AIConnectionCreate{
		Provider: "anthropic", APIKey: env.provider.goodKey,
	})
	require.Equal(t, http.StatusCreated, res.StatusCode, string(body))
	require.NoError(t, env.api.Store.Extensions.Put(context.Background(), aiExtensionID, true, `{"connection_id":"`+conn.ID+`"}`))
	env.provider.script = func(int, []ai.ToolResult) ai.Turn { return ai.Turn{Text: "Hello.", Stop: ai.StopEnd} }
	code, _, msg = env.chat(t, defs.AIChatRequest{Message: "hello"})
	require.Equal(t, http.StatusOK, code, msg)
}

func toolNames(list []ai.ToolDef) []string {
	out := make([]string, 0, len(list))
	for _, d := range list {
		out = append(out, d.Name)
	}
	return out
}

// A spacing that rounds to no time at all used to divide by zero and
// cut the stream; it is refused like any other bad argument.
func TestAIGetFramesRefusesAnAbsurdSpacing(t *testing.T) {
	for _, every := range []float64{1e-10, 0.0005, 86401} {
		in, err := json.Marshal(map[string]any{
			"camera": "cam", "from": "2026-12-01T14:00:00Z", "to": "2026-12-01T14:00:05Z", "every": every,
		})
		require.NoError(t, err)
		_, _, err = toolGetFrames(context.Background(), &aiToolbox{}, in)
		require.Error(t, err, "every=%v", every)
		require.Contains(t, err.Error(), "every must be between 0.001 and 86400 seconds", "every=%v", every)
	}
}
