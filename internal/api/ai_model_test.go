// Tests that the recorder uses one model for everything: the one
// chosen on the AI assistant card. No real provider is called; a
// recording stand-in is put in through the newAIProvider seam.
package api //nolint:revive

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/ai"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/notifications"
	"github.com/bluenviron/mediamtx/internal/store"
)

func TestAIModelFor(t *testing.T) {
	// Whatever the connection's provider is, every purpose but a spoken
	// turn uses the model chosen on the card.
	for _, provider := range []string{"anthropic", "openai", "ollama", ""} {
		card := aiSettings{ConnectionID: "conn-1", Model: "chosen-model", Effort: "medium", Provider: provider}
		for _, c := range []struct {
			purpose aiPurpose
			effort  string
		}{
			{aiPurposeChat, "medium"},
			{aiPurposeTriage, "medium"},
			{aiPurposeInvestigation, "medium"},
			{aiPurposeNotification, "medium"},
			// The one fixed effort: a description of footage is quick.
			{aiPurposeFootage, "low"},
			// The notes of a long conversation and a helper are given the
			// conversation's own model and effort, never a fixed one.
			{aiPurposeSummary, "medium"},
			{aiPurposeHelper, "medium"},
			// Merging learned notes, looking at a vehicle and carrying out
			// a standing instruction use the card's model and effort.
			{aiPurposeMemory, "medium"},
			{aiPurposeRecognition, "medium"},
			{aiPurposeInstruction, "medium"},
			// A purpose nobody listed still gets the card's model.
			{aiPurpose("something new"), "medium"},
		} {
			model, effort := aiModelFor(c.purpose, card)
			require.Equal(t, "chosen-model", model, "%s on %q", c.purpose, provider)
			require.Equal(t, c.effort, effort, "%s on %q", c.purpose, provider)
			require.Equal(t, aiSettings{ConnectionID: "conn-1", Model: "chosen-model", Effort: c.effort}, aiSettingsFor(c.purpose, card))
		}
	}

	// The one exception: a spoken turn at a camera, on an Anthropic
	// connection, uses Anthropic's quickest model at low effort. On any
	// other connection it uses the chosen model and the chosen effort.
	card := aiSettings{ConnectionID: "conn-1", Model: "chosen-model", Effort: "medium", Provider: "anthropic"}
	model, effort := aiModelFor(aiPurposeVoice, card)
	require.Equal(t, "claude-haiku-5-5", model)
	require.Equal(t, "low", effort)
	require.Equal(t, aiSettings{ConnectionID: "conn-1", Model: "claude-haiku-5-5", Effort: "low"}, aiSettingsFor(aiPurposeVoice, card))
	for _, provider := range []string{"openai", "ollama", ""} {
		card.Provider = provider
		model, effort = aiModelFor(aiPurposeVoice, card)
		require.Equal(t, "chosen-model", model, provider)
		require.Equal(t, "medium", effort, provider)
		require.Equal(t, aiSettings{ConnectionID: "conn-1", Model: "chosen-model", Effort: "medium"}, aiSettingsFor(aiPurposeVoice, card))
	}
	// The provider is the recorder's own knowledge: it is never written
	// into settings that are stored or sent.
	raw, err := json.Marshal(card)
	require.NoError(t, err)
	require.NotContains(t, strings.ToLower(string(raw)), "provider")
	var read aiSettings
	require.NoError(t, json.Unmarshal([]byte(`{"model":"m","Provider":"anthropic","provider":"anthropic"}`), &read))
	require.Empty(t, read.Provider, "and it cannot be set from outside")

	require.Equal(t, "low", footageDescribeEffort)

	// No model on the card means no model: nothing is put in its place.
	model, effort = aiModelFor(aiPurposeTriage, aiSettings{Effort: "high"})
	require.Empty(t, model)
	require.Equal(t, "high", effort)
	// An empty effort stays empty: the provider's own default.
	for _, purpose := range []aiPurpose{aiPurposeSummary, aiPurposeHelper} {
		model, effort = aiModelFor(purpose, aiSettings{Model: "chosen-model"})
		require.Equal(t, "chosen-model", model)
		require.Empty(t, effort)
	}
}

// oneModel records the model and effort of every conversation that is
// opened, and answers each kind of call with something usable.
type oneModel struct {
	mu   sync.Mutex
	seen []ai.ConversationConfig
}

func (m *oneModel) ListModels(context.Context) ([]ai.ModelInfo, error) {
	return []ai.ModelInfo{{ID: "claude-opus-5-5"}}, nil
}

func (m *oneModel) NewConversation(cfg ai.ConversationConfig) ai.Conversation {
	m.mu.Lock()
	m.seen = append(m.seen, cfg)
	m.mu.Unlock()
	return &oneModelConv{cfg: cfg}
}

// calls returns the conversations opened with the given fixed prompt.
func (m *oneModel) calls(system string) []ai.ConversationConfig {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []ai.ConversationConfig
	for _, cfg := range m.seen {
		if cfg.System == system {
			out = append(out, cfg)
		}
	}
	return out
}

func (m *oneModel) all() []ai.ConversationConfig {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]ai.ConversationConfig(nil), m.seen...)
}

type oneModelConv struct{ cfg ai.ConversationConfig }

func (c *oneModelConv) reply(onText func(string)) (*ai.Turn, error) {
	t := &ai.Turn{Model: c.cfg.Model, Stop: ai.StopEnd, Text: "Done."}
	if out := c.cfg.Output; out != nil {
		var obj map[string]any
		switch {
		case out.Properties["score"] != nil: // triage: high enough to be investigated
			obj = map[string]any{"score": 90, "category": "person", "reason": "Someone at the window."}
		case out.Properties["action"] != nil: // a notification decision: urgent, so the guard turn follows
			obj = map[string]any{
				"action": "send_now", "urgency": "high", "title": "Someone at the window",
				"summary": "A person is at the window.", "reason": "Nobody should be there.", "group_id": "",
			}
		default: // a footage description
			obj = map[string]any{"description": "A person walks to the door at 14:00.", "nothing_seen": false}
		}
		b, _ := json.Marshal(obj)
		t.Text = string(b)
	}
	if onText != nil {
		onText(t.Text)
	}
	return t, nil
}

func (c *oneModelConv) SendUser(_ context.Context, _ string, onText func(string)) (*ai.Turn, error) {
	return c.reply(onText)
}

func (c *oneModelConv) SendUserImages(_ context.Context, _ string, _ [][]byte, onText func(string)) (*ai.Turn, error) {
	return c.reply(onText)
}

func (c *oneModelConv) SendToolResults(_ context.Context, _ []ai.ToolCall, _ []ai.ToolResult, onText func(string)) (*ai.Turn, error) {
	return c.reply(onText)
}

func (c *oneModelConv) Continue(_ context.Context, onText func(string)) (*ai.Turn, error) {
	return c.reply(onText)
}

// chooseModel puts the recording provider in and sets the card to a
// model that is not the connection's own, at medium effort.
func chooseModel(t *testing.T, a *API) *oneModel {
	t.Helper()
	ctx := context.Background()
	m := &oneModel{}
	useProvider(t, m)
	conns, err := a.Store.AIConnections.List(ctx)
	require.NoError(t, err)
	require.Len(t, conns, 1)
	require.Equal(t, "anthropic", conns[0].Provider)
	require.Equal(t, "claude-opus-5-5", conns[0].DefaultModel, "the connection's own model is another one")
	_, _, err = a.Extensions.Update(ctx, aiExtensionID,
		defs.ExtensionUpdate{Settings: map[string]any{"model": "chosen-model", "effort": "medium"}})
	require.NoError(t, err)
	return m
}

// Every call the recorder makes to a provider uses the model chosen on
// the card and its effort; describing footage alone uses a fixed low
// effort. Nothing uses the connection's own model or any other.
func TestOneModelForEveryCall(t *testing.T) {
	// requireOnly checks every conversation the provider saw, and that
	// each expected kind of call was made exactly once.
	requireOnly := func(t *testing.T, m *oneModel, efforts map[string]string) {
		t.Helper()
		all := m.all()
		require.Len(t, all, len(efforts), "calls to the provider")
		for _, cfg := range all {
			require.Equal(t, "chosen-model", cfg.Model, "a call used another model")
			want, ok := efforts[cfg.System]
			require.True(t, ok, "a call nobody expected: %.60s", cfg.System)
			require.Equal(t, want, cfg.Effort, "%.60s", cfg.System)
		}
		for system := range efforts {
			require.Len(t, m.calls(system), 1, "%.60s", system)
		}
	}

	t.Run("a chat turn and a case chat turn", func(t *testing.T) {
		env := newCaseChatEnv(t)
		m := chooseModel(t, env.api)
		code, _, msg := env.chat(t, defs.AIChatRequest{Message: "hello"})
		require.Equal(t, http.StatusOK, code, msg)
		c := env.newCase(t, "Gate")
		code, _, msg = env.caseChat(t, c.ID, "what happened?")
		require.Equal(t, http.StatusOK, code, msg)
		requireOnly(t, m, map[string]string{aiSystemPrompt: "medium", aiCaseSystemPrompt: "medium"})
		for _, started := range auditActions(t)[auditActionAISessionStarted] {
			require.Equal(t, "chosen-model", started.Attributes["model"])
		}
	})

	t.Run("triage and the investigation", func(t *testing.T) {
		env := newAutoEnv(t)
		m := chooseModel(t, env.api)
		env.enable(t, nil)
		env.incidentWith(t, env.cam1, "person")
		in := env.settled(t, 1)[0]
		require.Equal(t, store.AIIncidentCaseOpened, in.State, in.Outcome)
		require.Equal(t, "chosen-model", in.TriageModel)
		requireOnly(t, m, map[string]string{autoTriageSystemPrompt: "medium", autoInvestigatorPrompt: "medium"})
		require.Equal(t, "triage:chosen-model", incidentAudit(t, in.ID)[auditActionAITriageScored][0].ActorID)
	})

	t.Run("a notification decision and the guard turn", func(t *testing.T) {
		env := newSmartEnv(t)
		m := chooseModel(t, env.api)
		env.enable(t)
		d := env.offer(t, env.heldEvent(t, env.cam1, "person", notifications.SmartMaxWait))
		require.Equal(t, store.SmartActionSendNow, d.Action)
		require.Equal(t, "chosen-model", d.Model)
		require.True(t, waitFor(func() bool { return len(m.calls(smartGuardPrompt)) == 1 && !env.w.guardBusy.Load() }),
			"the guard turn did not run")
		requireOnly(t, m, map[string]string{smartDecisionPrompt: "medium", smartGuardPrompt: "medium"})
	})

	// A spoken turn at a camera is the one call that may reach the
	// provider with another model, and only on an Anthropic connection.
	t.Run("a spoken turn on an Anthropic connection", func(t *testing.T) {
		env := newVoiceEnv(t)
		m := chooseModel(t, env.api)
		ev := env.ring(t)
		require.True(t, waitFor(func() bool { return len(m.calls(aiVoicePrompt)) == 1 }), "the spoken turn did not run")
		env.listening(t, env.door)
		require.True(t, env.api.voiceEnd(env.door, defs.ConversationEndedStopped))
		env.over(t, env.door, ev.ID)
		// And beside it, in the same recorder, a chat turn.
		code, _, msg := env.chat(t, defs.AIChatRequest{Message: "hello"})
		require.Equal(t, http.StatusOK, code, msg)
		all := m.all()
		require.Len(t, all, 2)
		for _, cfg := range all {
			if cfg.System == aiVoicePrompt {
				require.Equal(t, "claude-haiku-5-5", cfg.Model)
				require.Equal(t, "low", cfg.Effort)
				continue
			}
			require.Equal(t, aiSystemPrompt, cfg.System)
			require.Equal(t, "chosen-model", cfg.Model, "a call that is not a spoken turn used another model")
			require.Equal(t, "medium", cfg.Effort)
		}
	})

	t.Run("a spoken turn on another provider", func(t *testing.T) {
		env := newVoiceEnv(t)
		a := env.api
		ctx := context.Background()
		m := chooseModel(t, a)
		ct, nonce, err := a.Vault.Encrypt([]byte("sk-other-provider-key-9876"))
		require.NoError(t, err)
		require.NoError(t, a.Store.AIConnections.Insert(ctx, &store.AIConnection{
			ID: "conn-other", Name: "Other", Provider: "openai", KeyCiphertext: ct, KeyNonce: nonce, KeyLast4: "9876",
		}))
		_, _, err = a.Extensions.Update(ctx, aiExtensionID, defs.ExtensionUpdate{Settings: map[string]any{
			"connection_id": "conn-other", "model": "chosen-model", "effort": "medium",
		}})
		require.NoError(t, err)
		ev := env.ring(t)
		require.True(t, waitFor(func() bool { return len(m.calls(aiVoicePrompt)) == 1 }), "the spoken turn did not run")
		env.listening(t, env.door)
		require.True(t, a.voiceEnd(env.door, defs.ConversationEndedStopped))
		env.over(t, env.door, ev.ID)
		requireOnly(t, m, map[string]string{aiVoicePrompt: "medium"})
	})

	t.Run("a footage description", func(t *testing.T) {
		env := newFootageDescribeEnv(t)
		env.assistantOn(t)
		m := chooseModel(t, env.api)
		env.waiting(t)
		require.Equal(t, footageTestPause, env.d.step(context.Background()))
		got := env.record(t)
		require.Equal(t, store.FootageDescDone, got.DescState)
		require.Equal(t, "chosen-model", got.DescModel)
		requireOnly(t, m, map[string]string{footageDescribeSystemPrompt: "low"})
		for _, viewed := range auditActions(t)[auditActionFramesAccessed] {
			if viewed.ActorKind == defs.AuditActorKindAI {
				require.Equal(t, "footage:chosen-model", viewed.ActorID)
			}
		}
	})
}

// The recorder's own code names no second model and keeps no place
// for one. The three files that may still say triage_model hold the
// incident's record of which model scored it.
func TestNoSecondModelInTheSource(t *testing.T) {
	allowed := map[string]bool{
		"internal/store/ai_incidents.go":       true,
		"internal/defs/auto_investigations.go": true,
		"internal/api/api_v1_incidents.go":     true,
	}
	// The one file that may name Anthropic's quick model: the place
	// where a spoken turn is given it.
	const quickModelFile = "internal/api/ai_model.go"
	root := filepath.Join("..", "..")
	checked, quick := 0, 0
	for _, dir := range []string{
		"internal/api", "internal/ai", "internal/store", "internal/notifications",
		"internal/voice", "internal/listen", "internal/events",
	} {
		err := filepath.WalkDir(filepath.Join(root, filepath.FromSlash(dir)), func(path string, e os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			name := e.Name()
			if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				return nil
			}
			inside, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			rel := filepath.ToSlash(inside)
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			checked++
			if allowed[rel] {
				return nil
			}
			text := strings.ToLower(string(raw))
			for _, word := range []string{"haiku", "triagemodels", "triage_model"} {
				if word == "haiku" && rel == quickModelFile {
					// Once, where the constant is, and nowhere else in the file.
					require.Equal(t, 1, strings.Count(text, "haiku"), "%s names the quick model more than once", rel)
					require.Equal(t, 1, strings.Count(string(raw), `aiVoiceModelAnthropic = "claude-haiku-5-5"`),
						"%s must name the quick model in its one constant", rel)
					quick++
					continue
				}
				require.NotContains(t, text, word, "%s names a second model", rel)
			}
			return nil
		})
		require.NoError(t, err)
	}
	require.Equal(t, 1, quick, "%s was not found", quickModelFile)
	require.Greater(t, checked, 100, "the source files were not found")
	// The record itself is still there.
	raw, err := os.ReadFile(filepath.Join(root, "internal", "defs", "auto_investigations.go"))
	require.NoError(t, err)
	require.Contains(t, string(raw), `json:"triage_model,omitempty"`)
}
