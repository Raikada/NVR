package api //nolint:revive

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/ai"
	"github.com/bluenviron/mediamtx/internal/defs"
)

// Four characters are most of a short key, so only a long key shows
// its ending.
func TestAILast4IsNotShownForAShortKey(t *testing.T) {
	require.Empty(t, last4(""))
	require.Empty(t, last4("abcde"))
	require.Empty(t, last4(strings.Repeat("k", aiLast4MinKey-3)+"xy"))
	require.Equal(t, "wxyz", last4(strings.Repeat("k", aiLast4MinKey-4)+"wxyz"))

	env := newAITestEnv(t)
	env.provider.models = []ai.ModelInfo{{ID: "llava:13b"}}
	env.provider.goodKey = "abcde"
	code, conn, msg := env.connect(t, defs.AIConnectionCreate{Provider: "ollama", BaseURL: "192.168.1.50:11434", APIKey: "abcde"})
	require.Equal(t, http.StatusCreated, code, msg)
	require.Empty(t, conn.KeyLast4)
	require.NotContains(t, msg, "bcde")

	env.provider.goodKey = "secret78"
	res, body := env.do(t, http.MethodPatch, "/v1/ai/connections/"+conn.ID, defs.AIConnectionUpdate{APIKey: &env.provider.goodKey})
	require.Equal(t, http.StatusOK, res.StatusCode, string(body))
	require.NotContains(t, string(body), "et78")
	res, body = env.do(t, http.MethodGet, "/v1/ai/connections", nil)
	require.Equal(t, http.StatusOK, res.StatusCode)
	require.NotContains(t, string(body), "bcde")
	require.NotContains(t, string(body), "et78")

	acts := auditActions(t)
	require.Len(t, acts[auditActionAIConnectionAdded], 1)
	require.Empty(t, acts[auditActionAIConnectionAdded][0].Attributes["key_last4"])
	require.Len(t, acts[auditActionAIConnectionReplaced], 1)
	require.Empty(t, acts[auditActionAIConnectionReplaced][0].Attributes["key_last4"])
}

// The card has no name field, so a server with a long host is still
// connected: its name is the host cut short. A name the caller sent is
// still refused when it is too long.
func TestAIConnectOtherWithALongHost(t *testing.T) {
	env := newAITestEnv(t)
	env.provider.goodKey = ""
	env.provider.models = []ai.ModelInfo{{ID: "m-1"}}

	host := strings.Repeat("a", 40) + "." + strings.Repeat("b", 40) + ".example.com:8443"
	code, conn, msg := env.connect(t, defs.AIConnectionCreate{Provider: "other", BaseURL: "https://" + host + "/v1"})
	require.Equal(t, http.StatusCreated, code, msg)
	require.Equal(t, host[:aiMaxConnName], conn.Name)
	require.Equal(t, "https://"+host+"/v1", conn.BaseURL)

	code, _, msg = env.connect(t, defs.AIConnectionCreate{
		Provider: "other", BaseURL: "https://models.example.com/v1", Name: strings.Repeat("n", aiMaxConnName+1),
	})
	require.Equal(t, http.StatusBadRequest, code)
	require.Contains(t, msg, "give the connection a name of up to 60 characters")

	require.Equal(t, "short", aiCutName("short"))
	cut := aiCutName(strings.Repeat("a", aiMaxConnName-1) + "é")
	require.Equal(t, strings.Repeat("a", aiMaxConnName-1), cut, "a character is not split")
}

// Every model a provider's list can hold can be chosen: the setting
// takes an id as long as the longest one listed.
func TestAIModelSettingTakesTheLongestListedID(t *testing.T) {
	env := newAITestEnv(t)
	code, _, msg := env.connect(t, defs.AIConnectionCreate{Provider: "anthropic", APIKey: env.provider.goodKey})
	require.Equal(t, http.StatusCreated, code, msg)

	longest := strings.Repeat("m", ai.MaxModelID)
	res, body := env.do(t, http.MethodPatch, "/v1/extensions/"+aiExtensionID,
		defs.ExtensionUpdate{Settings: map[string]any{"model": longest}})
	require.Equal(t, http.StatusOK, res.StatusCode, string(body))
	var ext defs.Extension
	require.NoError(t, json.Unmarshal(body, &ext))
	require.Equal(t, longest, ext.Settings["model"])

	res, body = env.do(t, http.MethodPatch, "/v1/extensions/"+aiExtensionID,
		defs.ExtensionUpdate{Settings: map[string]any{"model": longest + "m"}})
	require.Equal(t, http.StatusBadRequest, res.StatusCode, string(body))
}

// A session with the provider keeps the effort it was opened with, so
// changing the effort on the card closes it; the conversation goes on
// in a new one with the new effort.
func TestAIChatEndsWhenTheEffortChanges(t *testing.T) {
	env := newAITestEnv(t)
	env.provider.models = []ai.ModelInfo{{ID: "same-model"}}
	env.provider.script = func(int, []ai.ToolResult) ai.Turn {
		return ai.Turn{Text: "Hello.", Stop: ai.StopEnd}
	}
	code, conn, msg := env.connect(t, defs.AIConnectionCreate{Provider: "openai", APIKey: env.provider.goodKey})
	require.Equal(t, http.StatusCreated, code, msg)
	on := true
	res, body := env.do(t, http.MethodPatch, "/v1/extensions/"+aiExtensionID, defs.ExtensionUpdate{
		Enabled: &on, Settings: map[string]any{"connection_id": conn.ID, "model": "same-model", "effort": "high"},
	})
	require.Equal(t, http.StatusOK, res.StatusCode, string(body))

	code, events, msg := env.chat(t, defs.AIChatRequest{Message: "hello"})
	require.Equal(t, http.StatusOK, code, msg)
	id := events[0].SessionID
	require.Equal(t, "high", env.provider.cfg.Effort)
	code, _, msg = env.chat(t, defs.AIChatRequest{SessionID: id, Message: "and again"})
	require.Equal(t, http.StatusOK, code, msg)

	res, body = env.do(t, http.MethodPatch, "/v1/extensions/"+aiExtensionID,
		defs.ExtensionUpdate{Settings: map[string]any{"effort": "low"}})
	require.Equal(t, http.StatusOK, res.StatusCode, string(body))
	code, events, msg = env.chat(t, defs.AIChatRequest{SessionID: id, Message: "still there?"})
	require.Equal(t, http.StatusOK, code, msg)
	require.Equal(t, id, events[0].SessionID)
	require.Equal(t, "low", env.provider.cfg.Effort)
	require.Len(t, env.provider.cfg.History, 5, "what was said goes along")
	require.Equal(t, 1, env.api.aiSessions().count())
	ended := auditActions(t)[auditActionAISessionEnded]
	require.Len(t, ended, 1)
	require.Equal(t, "effort_changed", ended[0].Attributes["reason"])
	started := auditActions(t)[auditActionAISessionStarted]
	require.Len(t, started, 2)
	require.Equal(t, "continued", started[1].Attributes["reason"])

	code, _, msg = env.chat(t, defs.AIChatRequest{Message: "hello"})
	require.Equal(t, http.StatusOK, code, msg)
	require.Equal(t, "low", env.provider.cfg.Effort)
}

// A conversation goes on only with the connection the assistant uses
// now. When that changes and the model's name does not, its session
// with the old connection is closed rather than kept, and the
// conversation moves to the new one.
func TestAIChatEndsWhenTheConnectionChanges(t *testing.T) {
	env := newAITestEnv(t)
	env.provider.models = []ai.ModelInfo{{ID: "same-model"}}
	env.provider.script = func(int, []ai.ToolResult) ai.Turn {
		return ai.Turn{Text: "Hello.", Stop: ai.StopEnd}
	}
	code, first, msg := env.connect(t, defs.AIConnectionCreate{Provider: "openai", APIKey: env.provider.goodKey})
	require.Equal(t, http.StatusCreated, code, msg)
	code, second, msg := env.connect(t, defs.AIConnectionCreate{
		Provider: "other", BaseURL: "https://models.example.com/v1", APIKey: env.provider.goodKey,
	})
	require.Equal(t, http.StatusCreated, code, msg)

	on := true
	res, body := env.do(t, http.MethodPatch, "/v1/extensions/"+aiExtensionID, defs.ExtensionUpdate{
		Enabled: &on, Settings: map[string]any{"connection_id": first.ID, "model": "same-model"},
	})
	require.Equal(t, http.StatusOK, res.StatusCode, string(body))

	code, events, msg := env.chat(t, defs.AIChatRequest{Message: "hello"})
	require.Equal(t, http.StatusOK, code, msg)
	id := events[0].SessionID
	code, _, msg = env.chat(t, defs.AIChatRequest{SessionID: id, Message: "and again"})
	require.Equal(t, http.StatusOK, code, msg)

	res, body = env.do(t, http.MethodPatch, "/v1/extensions/"+aiExtensionID,
		defs.ExtensionUpdate{Settings: map[string]any{"connection_id": second.ID}})
	require.Equal(t, http.StatusOK, res.StatusCode, string(body))
	code, events, msg = env.chat(t, defs.AIChatRequest{SessionID: id, Message: "still there?"})
	require.Equal(t, http.StatusOK, code, msg)
	require.Equal(t, id, events[0].SessionID)
	moved := env.api.aiSessions().get(id, "user-1")
	require.NotNil(t, moved)
	require.Equal(t, second.ID, moved.connectionID)
	require.Equal(t, 1, env.api.aiSessions().count())
	ended := auditActions(t)[auditActionAISessionEnded]
	require.Len(t, ended, 1)
	require.Equal(t, "connection_changed", ended[0].Attributes["reason"])

	// The next conversation is opened on the new connection.
	code, events, msg = env.chat(t, defs.AIChatRequest{Message: "hello"})
	require.Equal(t, http.StatusOK, code, msg)
	sess := env.api.aiSessions().get(events[0].SessionID, "user-1")
	require.NotNil(t, sess)
	require.Equal(t, second.ID, sess.connectionID)
}
