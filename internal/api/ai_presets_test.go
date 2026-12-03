package api //nolint:revive

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/ai"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/rbac"
	"github.com/bluenviron/mediamtx/internal/store"
)

func TestAIPresetTable(t *testing.T) {
	ids := make([]string, 0, len(aiPresets))
	for _, p := range aiPresets {
		ids = append(ids, p.ID)
		got, ok := aiPresetByID(p.ID)
		require.True(t, ok)
		require.Equal(t, p.Name, got.Name)
		require.NotEmpty(t, p.Name)
		require.NotEmpty(t, p.Hint)
		if p.NeedsAddress {
			require.Empty(t, p.BaseURL, p.ID)
			require.NotEmpty(t, p.AddressExample, p.ID)
		} else {
			require.False(t, p.KeyOptional, "%s: a fixed service needs a key", p.ID)
			if p.Kind == ai.ProviderOpenAICompatible {
				require.True(t, strings.HasPrefix(p.BaseURL, "https://"), p.ID)
				require.False(t, strings.HasSuffix(p.BaseURL, "/"), p.ID)
			}
		}
	}
	require.Equal(t, []string{"anthropic", "openai", "gemini", "deepseek", "openrouter", "ollama", "lmstudio", "other"}, ids)
	_, ok := aiPresetByID("azure")
	require.False(t, ok)

	require.Equal(t, ai.ProviderAnthropic, aiProviderKind("anthropic"))
	require.Equal(t, ai.ProviderOpenAICompatible, aiProviderKind("openai"))
	require.Equal(t, ai.ProviderOpenAICompatible, aiProviderKind("ollama"))
	require.Equal(t, ai.ProviderKind("something-else"), aiProviderKind("something-else"))
}

func TestAIPickModel(t *testing.T) {
	list := func(ids ...string) []ai.ModelInfo {
		out := make([]ai.ModelInfo, 0, len(ids))
		for _, id := range ids {
			out = append(out, ai.ModelInfo{ID: id, DisplayName: id})
		}
		return out
	}
	for _, c := range []struct {
		name       string
		candidates []string
		listed     []ai.ModelInfo
		want       string
	}{
		{"the best candidate the provider has", []string{"a", "b", "c"}, list("c", "b", "x"), "b"},
		{"the first candidate when listed", []string{"a", "b"}, list("b", "a"), "a"},
		{"candidates but none listed", []string{"a", "b"}, list("x", "y"), ""},
		{"candidates and an empty list", []string{"a"}, nil, ""},
		{"an id is matched whole", []string{"gpt-6"}, list("gpt-6-mini", "gpt-60"), ""},
		{"no candidates: the first listed", nil, list("llava:13b", "qwen"), "llava:13b"},
		{"no candidates and nothing listed", nil, nil, ""},
	} {
		require.Equal(t, c.want, aiPickModel(c.candidates, c.listed), c.name)
	}
	// The triage model is never simply the first model a server lists.
	require.Equal(t, "", aiFirstListed(nil, list("llava:13b")))
	require.Equal(t, "small", aiFirstListed([]string{"tiny", "small"}, list("big", "small")))

	require.Equal(t, "chosen", aiDefaultModelFor(&store.AIConnection{Provider: "anthropic", DefaultModel: "chosen"}))
	require.Equal(t, "claude-opus-5-5", aiDefaultModelFor(&store.AIConnection{Provider: "anthropic"}))
	require.Equal(t, "", aiDefaultModelFor(&store.AIConnection{Provider: "ollama"}))
}

func TestAINormalizeAddress(t *testing.T) {
	for in, want := range map[string]string{
		"192.168.1.50:11434":             "http://192.168.1.50:11434/v1",
		"  http://192.168.1.50:11434/  ": "http://192.168.1.50:11434/v1",
		"http://192.168.1.50:1234/v1/":   "http://192.168.1.50:1234/v1",
		"localhost:1234":                 "http://localhost:1234/v1",
		"ollama:11434":                   "http://ollama:11434/v1",
		"gpu-box.home.arpa":              "http://gpu-box.home.arpa/v1",
		"[::1]:11434":                    "http://[::1]:11434/v1",
		"example.com":                    "https://example.com/v1",
		"example.com/api/v2":             "https://example.com/api/v2",
		"https://example.com/openai/v1/": "https://example.com/openai/v1",
		"HTTPS://Example.com":            "https://Example.com/v1",
		"http://example.com":             "http://example.com/v1",
		"8.8.8.8:8080":                   "https://8.8.8.8:8080/v1",
	} {
		got, err := aiNormalizeAddress(in)
		require.NoError(t, err, in)
		require.Equal(t, want, got, in)
	}
	_, err := aiNormalizeAddress("   ")
	require.EqualError(t, err, "enter the address of the server")
	for _, bad := range []string{
		"http://example.com/v1?key=abc",
		"example.com/v1?x",
		"https://example.com/v1#frag",
		"https://user@example.com/v1",
		"https://user:secret@example.com/v1",
		"user:secret@example.com",
		"ftp://example.com/v1",
		"file:///etc/passwd",
		"http://",
		"http:///v1",
		"two words.example.com",
		"https://" + strings.Repeat("a", 300) + ".com",
	} {
		got, err := aiNormalizeAddress(bad)
		require.Error(t, err, "%q became %q", bad, got)
		require.NotContains(t, err.Error(), "secret")
	}
}

func TestAIEndpointIsLocal(t *testing.T) {
	for addr, want := range map[string]bool{
		"":                              false,
		"http://localhost:11434/v1":     true,
		"http://127.0.0.1:1234/v1":      true,
		"http://192.168.1.50:11434/v1":  true,
		"http://10.0.0.7/v1":            true,
		"http://172.16.4.4/v1":          true,
		"http://169.254.10.10/v1":       true,
		"http://[::1]:11434/v1":         true,
		"http://[fd00::12]/v1":          true,
		"http://nas.local/v1":           true,
		"http://nas.lan:8080/v1":        true,
		"http://gpu-box.home.arpa/v1":   true,
		"http://models.internal/v1":     true,
		"http://ollama:11434/v1":        true,
		"http://GPU-Box/v1":             true,
		"https://api.openai.com/v1":     false,
		"http://8.8.8.8/v1":             false,
		"http://172.32.0.1/v1":          false,
		"http://[2001:db8::1]/v1":       false,
		"https://internal.example.com":  false,
		"https://notlocal.example":      false,
		"https://example.com/.local/v1": false,
		"://nonsense":                   false,
	} {
		require.Equal(t, want, aiEndpointIsLocal(addr), addr)
	}
}

func TestAIProvidersList(t *testing.T) {
	env := newAITestEnv(t)
	res, body := env.do(t, http.MethodGet, "/v1/ai/providers", nil)
	require.Equal(t, http.StatusOK, res.StatusCode, string(body))
	var list defs.AIProviderPresetList
	require.NoError(t, json.Unmarshal(body, &list))
	require.Len(t, list.Items, 8)
	ids := make([]string, 0, 8)
	for _, p := range list.Items {
		ids = append(ids, p.ID)
		require.NotEmpty(t, p.Name)
		require.NotEmpty(t, p.Hint)
		// An address is asked for exactly where a key may be left out.
		require.Equal(t, p.NeedsAddress, p.KeyOptional, p.ID)
		require.Equal(t, p.NeedsAddress, p.AddressExample != "", p.ID)
	}
	require.Equal(t, []string{"anthropic", "openai", "gemini", "deepseek", "openrouter", "ollama", "lmstudio", "other"}, ids)
	require.Equal(t, defs.AIProviderPreset{
		ID: "ollama", Name: "Ollama on this network", NeedsAddress: true,
		AddressExample: "http://192.168.1.50:11434", KeyOptional: true, Hint: list.Items[5].Hint,
	}, list.Items[5])
	require.Equal(t, "Claude", list.Items[0].Name)
	require.False(t, list.Items[1].NeedsAddress)
	// The list says nothing about models or prices.
	require.NotContains(t, string(body), "gpt-")
	require.NotContains(t, string(body), "price")

	// It is for people who may see the recorder's settings, which an
	// operator's extra permissions do not include on their own.
	require.True(t, rbac.HasPermission(rbac.RoleViewer, rbac.PermSystemSettingsRead))
	env.role = rbac.Role("nobody")
	require.False(t, rbac.HasPermission(env.role, rbac.PermSystemSettingsRead))
	res, _ = env.do(t, http.MethodGet, "/v1/ai/providers", nil)
	require.Equal(t, http.StatusForbidden, res.StatusCode)
	// Adding a connection needs more than reading the list does.
	env.role = rbac.RoleViewer
	res, _ = env.do(t, http.MethodGet, "/v1/ai/providers", nil)
	require.Equal(t, http.StatusOK, res.StatusCode)
	res, _ = env.do(t, http.MethodPost, "/v1/ai/connections", defs.AIConnectionCreate{Provider: "ollama", BaseURL: "192.168.1.50:11434"})
	require.Equal(t, http.StatusForbidden, res.StatusCode)
}

func (e *aiTestEnv) connect(t *testing.T, req defs.AIConnectionCreate) (int, defs.AIConnection, string) {
	t.Helper()
	res, body := e.do(t, http.MethodPost, "/v1/ai/connections", req)
	var conn defs.AIConnection
	if res.StatusCode == http.StatusCreated {
		require.NoError(t, json.Unmarshal(body, &conn))
	}
	return res.StatusCode, conn, string(body)
}

func (e *aiTestEnv) connectionCount(t *testing.T) int {
	t.Helper()
	list, err := e.api.Store.AIConnections.List(context.Background())
	require.NoError(t, err)
	return len(list)
}

func TestAIConnectOpenAI(t *testing.T) {
	env := newAITestEnv(t)
	env.provider.models = []ai.ModelInfo{
		{ID: "gpt-5.4-mini"}, {ID: "gpt-5.5"}, {ID: "gpt-6-sol"}, {ID: "something-new"},
	}

	// The address of a named service is fixed.
	code, _, msg := env.connect(t, defs.AIConnectionCreate{
		Provider: "openai", APIKey: env.provider.goodKey, BaseURL: "https://elsewhere.example/v1",
	})
	require.Equal(t, http.StatusBadRequest, code)
	require.Contains(t, msg, "this provider has a fixed address; choose Other to enter one")
	// It needs its key.
	code, _, msg = env.connect(t, defs.AIConnectionCreate{Provider: "openai"})
	require.Equal(t, http.StatusBadRequest, code)
	require.Contains(t, msg, "enter the API key")
	code, _, msg = env.connect(t, defs.AIConnectionCreate{Provider: "gemini", APIKey: "short"})
	require.Equal(t, http.StatusBadRequest, code)
	require.Contains(t, msg, "that does not look like an API key")
	code, _, msg = env.connect(t, defs.AIConnectionCreate{Provider: "deepseek", APIKey: strings.Repeat("k", 513)})
	require.Equal(t, http.StatusBadRequest, code)
	require.Contains(t, msg, "that does not look like an API key")
	// A provider this recorder does not know is refused with the list.
	code, _, msg = env.connect(t, defs.AIConnectionCreate{Provider: "azure", APIKey: env.provider.goodKey})
	require.Equal(t, http.StatusBadRequest, code)
	require.Contains(t, msg, "unknown provider; this recorder supports: anthropic, openai, gemini, deepseek, openrouter, ollama, lmstudio, other")
	// The adapter's own name is not a provider a person can pick.
	code, _, _ = env.connect(t, defs.AIConnectionCreate{Provider: "openai_compatible", APIKey: env.provider.goodKey})
	require.Equal(t, http.StatusBadRequest, code)
	// A key the provider refuses is not stored, and is not repeated.
	code, _, msg = env.connect(t, defs.AIConnectionCreate{Provider: "openai", APIKey: "sk-test-wrong-key-0000"})
	require.Equal(t, http.StatusBadRequest, code)
	require.Contains(t, msg, "the key was not saved: ")
	require.NotContains(t, msg, "sk-test")
	require.Zero(t, env.connectionCount(t))
	require.Zero(t, env.provider.listed, "nothing was asked of the provider until a request was in order")

	code, conn, msg := env.connect(t, defs.AIConnectionCreate{Provider: "openai", APIKey: "  " + env.provider.goodKey + "\n"})
	require.Equal(t, http.StatusCreated, code, msg)
	require.Equal(t, ai.ProviderOpenAICompatible, env.provider.kind)
	require.Equal(t, env.provider.goodKey, env.provider.key)
	require.Equal(t, "https://api.openai.com/v1", env.provider.baseURL)
	require.Equal(t, "openai", conn.Provider)
	require.Equal(t, "OpenAI", conn.Name)
	require.Equal(t, "https://api.openai.com/v1", conn.BaseURL)
	require.Equal(t, "1234", conn.KeyLast4)
	require.False(t, conn.Local)
	// The best candidate the provider lists, not the first it lists.
	require.Equal(t, "gpt-6-sol", conn.DefaultModel)
	require.NotContains(t, msg, env.provider.goodKey)
	require.NotContains(t, msg, "triage")

	row, err := env.api.Store.AIConnections.Get(context.Background(), conn.ID)
	require.NoError(t, err)
	require.Equal(t, "openai", row.Provider)
	require.Equal(t, "gpt-6-sol", row.DefaultModel)
	require.NotContains(t, string(row.KeyCiphertext), "sk-test")
	key, err := env.api.Vault.Decrypt(row.KeyCiphertext, row.KeyNonce)
	require.NoError(t, err)
	require.Equal(t, env.provider.goodKey, string(key))

	// Replacing the key checks it against the same address, and does
	// not pick the models again.
	env.provider.models = []ai.ModelInfo{{ID: "gpt-6.2-astra"}}
	env.provider.goodKey = "sk-test-newer-key-5678"
	res, body := env.do(t, http.MethodPatch, "/v1/ai/connections/"+conn.ID, defs.AIConnectionUpdate{APIKey: &env.provider.goodKey})
	require.Equal(t, http.StatusOK, res.StatusCode, string(body))
	require.Equal(t, ai.ProviderOpenAICompatible, env.provider.kind)
	require.Equal(t, "https://api.openai.com/v1", env.provider.baseURL)
	require.NoError(t, json.Unmarshal(body, &conn))
	require.Equal(t, "5678", conn.KeyLast4)
	require.Equal(t, "gpt-6-sol", conn.DefaultModel)
	require.NotContains(t, string(body), "sk-test")
	short := "abc"
	res, _ = env.do(t, http.MethodPatch, "/v1/ai/connections/"+conn.ID, defs.AIConnectionUpdate{APIKey: &short})
	require.Equal(t, http.StatusBadRequest, res.StatusCode)

	// The models are asked of the same provider.
	res, body = env.do(t, http.MethodGet, "/v1/ai/connections/"+conn.ID+"/models", nil)
	require.Equal(t, http.StatusOK, res.StatusCode, string(body))
	require.Equal(t, ai.ProviderOpenAICompatible, env.provider.kind)
	require.Equal(t, "sk-test-newer-key-5678", env.provider.key)

	res, body = env.do(t, http.MethodGet, "/v1/ai/connections", nil)
	require.Equal(t, http.StatusOK, res.StatusCode)
	require.NotContains(t, string(body), "sk-test")

	// The key is in no audit entry.
	acts := auditActions(t)
	require.Len(t, acts[auditActionAIConnectionAdded], 1)
	require.Equal(t, "openai", acts[auditActionAIConnectionAdded][0].Attributes["provider"])
	require.Equal(t, "1234", acts[auditActionAIConnectionAdded][0].Attributes["key_last4"])
	require.Len(t, acts[auditActionAIConnectionReplaced], 1)
	for _, list := range acts {
		for _, e := range list {
			require.NotContains(t, fmt.Sprintf("%+v", e), "sk-test")
		}
	}

	// A provider none of whose candidates is listed gets no model, and
	// the person chooses one.
	env.provider.models = []ai.ModelInfo{{ID: "brand-new-model"}}
	code, conn, msg = env.connect(t, defs.AIConnectionCreate{Provider: "deepseek", APIKey: env.provider.goodKey})
	require.Equal(t, http.StatusCreated, code, msg)
	require.Equal(t, "https://api.deepseek.com", env.provider.baseURL)
	require.Equal(t, "DeepSeek", conn.Name)
	require.Empty(t, conn.DefaultModel)
}

func TestAIConnectOllama(t *testing.T) {
	env := newAITestEnv(t)
	env.provider.goodKey = ""
	env.provider.models = []ai.ModelInfo{{ID: "llava:13b"}, {ID: "qwen3-vl"}}

	code, _, msg := env.connect(t, defs.AIConnectionCreate{Provider: "ollama"})
	require.Equal(t, http.StatusBadRequest, code)
	require.Contains(t, msg, "enter the address of the server")
	require.Zero(t, env.provider.listed)

	code, conn, msg := env.connect(t, defs.AIConnectionCreate{Provider: "ollama", BaseURL: "192.168.1.50:11434"})
	require.Equal(t, http.StatusCreated, code, msg)
	require.Equal(t, ai.ProviderOpenAICompatible, env.provider.kind)
	require.Equal(t, "", env.provider.key)
	require.Equal(t, "http://192.168.1.50:11434/v1", env.provider.baseURL)
	require.Equal(t, "ollama", conn.Provider)
	require.Equal(t, "Ollama", conn.Name)
	require.Equal(t, "http://192.168.1.50:11434/v1", conn.BaseURL)
	require.True(t, conn.Local)
	require.Equal(t, "llava:13b", conn.DefaultModel)
	require.Empty(t, conn.KeyLast4)
	require.Contains(t, msg, `"key_last4":""`)

	row, err := env.api.Store.AIConnections.Get(context.Background(), conn.ID)
	require.NoError(t, err)
	// The connection opens with no key.
	p, err := env.api.aiProviderFor(row)
	require.NoError(t, err)
	require.NotNil(t, p)
	require.Equal(t, "", env.provider.key)

	// A server that cannot be reached is not stored, and with no key
	// the sentence does not speak of one.
	env.provider.goodKey = "the-server-wants-a-key"
	code, _, msg = env.connect(t, defs.AIConnectionCreate{Provider: "lmstudio", BaseURL: "http://192.168.1.50:1234"})
	require.Equal(t, http.StatusBadRequest, code)
	require.Contains(t, msg, "not connected: ")
	require.NotContains(t, msg, "was not saved")
	require.Equal(t, 1, env.connectionCount(t))

	// A server the person runs may have a short key of their own.
	env.provider.goodKey = "abc"
	code, lm, msg := env.connect(t, defs.AIConnectionCreate{Provider: "lmstudio", BaseURL: "http://192.168.1.50:1234", APIKey: "abc"})
	require.Equal(t, http.StatusCreated, code, msg)
	require.Equal(t, "LM Studio", lm.Name)
	require.Equal(t, "http://192.168.1.50:1234/v1", lm.BaseURL)
	require.Empty(t, lm.KeyLast4)
	env.provider.goodKey = "xy"
	res, body := env.do(t, http.MethodPatch, "/v1/ai/connections/"+lm.ID, defs.AIConnectionUpdate{APIKey: &env.provider.goodKey})
	require.Equal(t, http.StatusOK, res.StatusCode, string(body))
	empty := "  "
	res, _ = env.do(t, http.MethodPatch, "/v1/ai/connections/"+lm.ID, defs.AIConnectionUpdate{APIKey: &empty})
	require.Equal(t, http.StatusBadRequest, res.StatusCode, "a key is replaced by a key, not by nothing")
}

func TestAIConnectOther(t *testing.T) {
	env := newAITestEnv(t)
	env.provider.models = []ai.ModelInfo{}

	// A key is never sent in the clear to a server off this network.
	code, _, msg := env.connect(t, defs.AIConnectionCreate{
		Provider: "other", BaseURL: "http://models.example.com/v1", APIKey: env.provider.goodKey,
	})
	require.Equal(t, http.StatusBadRequest, code)
	require.Contains(t, msg, "an address outside this network must start with https, so the key is not sent in the clear")
	require.NotContains(t, msg, "sk-test")
	// The same holds for a Claude connection sent somewhere else.
	code, _, msg = env.connect(t, defs.AIConnectionCreate{
		Provider: "anthropic", BaseURL: "http://proxy.example.com", APIKey: env.provider.goodKey,
	})
	require.Equal(t, http.StatusBadRequest, code)
	require.Contains(t, msg, "must start with https")
	for _, bad := range []string{
		"https://models.example.com/v1?api-version=1",
		"https://models.example.com/v1#x",
		"https://someone@models.example.com/v1",
		"https://someone:secret@models.example.com/v1",
	} {
		code, _, msg = env.connect(t, defs.AIConnectionCreate{Provider: "other", BaseURL: bad, APIKey: env.provider.goodKey})
		require.Equal(t, http.StatusBadRequest, code, bad)
		require.Contains(t, msg, "without a user name", bad)
		require.NotContains(t, msg, "secret")
	}
	require.Zero(t, env.provider.listed)
	require.Zero(t, env.connectionCount(t))

	// With no key there is nothing to protect, so plain http is allowed.
	env.provider.goodKey = ""
	code, open, msg := env.connect(t, defs.AIConnectionCreate{Provider: "other", BaseURL: "http://models.example.com:8000"})
	require.Equal(t, http.StatusCreated, code, msg)
	require.Equal(t, "models.example.com:8000", open.Name, "it is named for where it is")
	require.Equal(t, "http://models.example.com:8000/v1", open.BaseURL)
	require.Equal(t, "other", open.Provider)
	require.False(t, open.Local)
	require.Empty(t, open.DefaultModel, "the server listed nothing")
	// A key cannot be added to it afterwards either.
	env.provider.goodKey = "sk-test-good-key-1234"
	res, body := env.do(t, http.MethodPatch, "/v1/ai/connections/"+open.ID, defs.AIConnectionUpdate{APIKey: &env.provider.goodKey})
	require.Equal(t, http.StatusBadRequest, res.StatusCode)
	require.Contains(t, string(body), "must start with https")

	// Over https, or on this network, a key is fine.
	code, conn, msg := env.connect(t, defs.AIConnectionCreate{
		Provider: "other", BaseURL: "models.example.com/api/v1/", APIKey: env.provider.goodKey,
	})
	require.Equal(t, http.StatusCreated, code, msg)
	require.Equal(t, "https://models.example.com/api/v1", env.provider.baseURL)
	require.Equal(t, "models.example.com", conn.Name)
	require.Equal(t, "1234", conn.KeyLast4)
	code, conn, msg = env.connect(t, defs.AIConnectionCreate{
		Name: "Garage box", Provider: "other", BaseURL: "http://gpu-box:8080", APIKey: env.provider.goodKey,
	})
	require.Equal(t, http.StatusCreated, code, msg)
	require.Equal(t, "Garage box", conn.Name)
	require.True(t, conn.Local)
	require.Equal(t, "http://gpu-box:8080/v1", conn.BaseURL)
}

// The model the assistant uses is the one chosen on the card, and
// until one is chosen the one its connection was given.
func TestAIModelFollowsTheConnection(t *testing.T) {
	env := newAITestEnv(t)
	ctx := context.Background()
	on := true
	enable := func() defs.Extension {
		res, body := env.do(t, http.MethodPatch, "/v1/extensions/"+aiExtensionID, defs.ExtensionUpdate{Enabled: &on})
		require.Equal(t, http.StatusOK, res.StatusCode, string(body))
		var ext defs.Extension
		require.NoError(t, json.Unmarshal(body, &ext))
		return ext
	}
	get := func() defs.Extension {
		res, body := env.do(t, http.MethodGet, "/v1/extensions/"+aiExtensionID, nil)
		require.Equal(t, http.StatusOK, res.StatusCode, string(body))
		var ext defs.Extension
		require.NoError(t, json.Unmarshal(body, &ext))
		return ext
	}
	setModel := func(model any) {
		res, body := env.do(t, http.MethodPatch, "/v1/extensions/"+aiExtensionID, defs.ExtensionUpdate{
			Settings: map[string]any{"model": model},
		})
		require.Equal(t, http.StatusOK, res.StatusCode, string(body))
	}
	env.provider.script = func(int, []ai.ToolResult) ai.Turn { return ai.Turn{Text: "Hello.", Stop: ai.StopEnd} }

	// With no connection there is no model, and that is not an error.
	_, settings, err := env.api.aiAssistantSettings(ctx)
	require.NoError(t, err)
	require.Empty(t, settings.Model)

	// A server that lists no models: connected, but a model has to be
	// chosen before anyone can chat.
	env.provider.goodKey = ""
	env.provider.models = []ai.ModelInfo{}
	code, local, msg := env.connect(t, defs.AIConnectionCreate{Provider: "other", BaseURL: "http://192.168.1.60:8080"})
	require.Equal(t, http.StatusCreated, code, msg)
	require.Empty(t, local.DefaultModel)
	ext := enable()
	require.True(t, ext.Requirements[0].Met)
	require.Equal(t, defs.ExtensionStateNeedsSetup, ext.Status.State)
	require.Equal(t, "Choose a model below. This server did not say which models it has.", ext.Status.Detail)
	code, _, msg = env.chat(t, defs.AIChatRequest{Message: "hello"})
	require.Equal(t, http.StatusConflict, code)
	require.Contains(t, msg, "No model is chosen for the assistant. Choose one in Assistant, Settings.")
	require.Empty(t, auditActions(t)[auditActionAISessionStarted], "no conversation was opened")

	setModel("local-1")
	require.Equal(t, defs.ExtensionStateRunning, get().Status.State)
	code, events, msg := env.chat(t, defs.AIChatRequest{Message: "hello"})
	require.Equal(t, http.StatusOK, code, msg)
	require.Equal(t, "local-1", env.provider.cfg.Model)
	localSession := events[0].SessionID

	// Removing a connection the assistant does not use changes nothing.
	env.provider.models = nil
	code, spare, msg := env.connect(t, defs.AIConnectionCreate{Provider: "ollama", BaseURL: "192.168.1.61:11434"})
	require.Equal(t, http.StatusCreated, code, msg)
	res, _ := env.do(t, http.MethodDelete, "/v1/ai/connections/"+spare.ID, nil)
	require.Equal(t, http.StatusNoContent, res.StatusCode)
	_, settings, err = env.api.aiAssistantSettings(ctx)
	require.NoError(t, err)
	require.Equal(t, "local-1", settings.Model)
	require.Len(t, auditActions(t)[auditActionExtensionConfigured], 1, "only the person's own choice of a model")
	code, _, msg = env.chat(t, defs.AIChatRequest{SessionID: localSession, Message: "still there?"})
	require.Equal(t, http.StatusOK, code, msg)

	// Removing the one it uses forgets the model chosen for it: it
	// must not be sent to the next provider.
	res, _ = env.do(t, http.MethodDelete, "/v1/ai/connections/"+local.ID, nil)
	require.Equal(t, http.StatusNoContent, res.StatusCode)
	ext = get()
	require.NotContains(t, ext.Settings, "model")
	require.NotContains(t, ext.Settings, "connection_id")
	require.True(t, ext.Enabled, "the assistant stays switched on")
	configured := auditActions(t)[auditActionExtensionConfigured]
	require.Len(t, configured, 2)
	require.Equal(t, "model", configured[1].Attributes["settings"])
	require.Equal(t, aiExtensionID, configured[1].Attributes["extension"])
	require.Equal(t, "user-1", configured[1].ActorID)
	// The chat is kept; with no connection left it cannot go on yet.
	code, _, _ = env.chat(t, defs.AIChatRequest{SessionID: localSession, Message: "and now?"})
	require.Equal(t, http.StatusConflict, code)
	_, err = env.api.Store.AIConversations.Get(ctx, localSession)
	require.NoError(t, err)

	// The next connection brings its own model.
	env.provider.goodKey = "sk-test-good-key-1234"
	env.provider.models = []ai.ModelInfo{{ID: "gemini-3.6-flash"}, {ID: "gemini-3.1-flash-lite"}}
	code, gem, msg := env.connect(t, defs.AIConnectionCreate{Provider: "gemini", APIKey: env.provider.goodKey})
	require.Equal(t, http.StatusCreated, code, msg)
	require.Equal(t, "gemini-3.6-flash", gem.DefaultModel)
	_, settings, err = env.api.aiAssistantSettings(ctx)
	require.NoError(t, err)
	require.Equal(t, aiSettings{Model: "gemini-3.6-flash", Effort: "high", Provider: "gemini"}, settings)
	require.Equal(t, defs.ExtensionStateRunning, get().Status.State)
	code, _, msg = env.chat(t, defs.AIChatRequest{Message: "hello"})
	require.Equal(t, http.StatusOK, code, msg)
	require.Equal(t, "gemini-3.6-flash", env.provider.cfg.Model)
	require.Equal(t, ai.ProviderOpenAICompatible, env.provider.kind)
	started := auditActions(t)[auditActionAISessionStarted]
	require.Equal(t, "gemini", started[len(started)-1].Attributes["provider"])
	require.Equal(t, "gemini-3.6-flash", started[len(started)-1].Attributes["model"])
	// One model for every job on this connection: the provider's
	// smaller model is never picked for anything.
	for _, purpose := range []aiPurpose{aiPurposeChat, aiPurposeTriage, aiPurposeInvestigation, aiPurposeNotification, aiPurposeFootage} {
		model, _ := aiModelFor(purpose, settings)
		require.Equal(t, "gemini-3.6-flash", model, purpose)
	}

	// A chosen model wins over the connection's, and choosing none
	// goes back to it.
	setModel("gemini-3.1-pro-preview")
	_, settings, err = env.api.aiAssistantSettings(ctx)
	require.NoError(t, err)
	require.Equal(t, "gemini-3.1-pro-preview", settings.Model)
	setModel(nil)
	_, settings, err = env.api.aiAssistantSettings(ctx)
	require.NoError(t, err)
	require.Equal(t, "gemini-3.6-flash", settings.Model)

	// A setting that names the connection is cleared with it too.
	res, body := env.do(t, http.MethodPatch, "/v1/extensions/"+aiExtensionID, defs.ExtensionUpdate{
		Settings: map[string]any{"connection_id": gem.ID, "model": "gemini-3.1-pro-preview"},
	})
	require.Equal(t, http.StatusOK, res.StatusCode, string(body))
	res, _ = env.do(t, http.MethodDelete, "/v1/ai/connections/"+gem.ID, nil)
	require.Equal(t, http.StatusNoContent, res.StatusCode)
	ext = get()
	require.NotContains(t, ext.Settings, "model")
	require.NotContains(t, ext.Settings, "connection_id")
	configured = auditActions(t)[auditActionExtensionConfigured]
	require.Equal(t, "connection_id,model", configured[len(configured)-1].Attributes["settings"])

	// A Claude connection stored before connections remembered a model
	// still uses the model they all used.
	ct, nonce, err := env.api.Vault.Encrypt([]byte(env.provider.goodKey))
	require.NoError(t, err)
	require.NoError(t, env.api.Store.AIConnections.Insert(ctx, &store.AIConnection{
		ID: "old-claude", Name: "Claude", Provider: "anthropic", KeyCiphertext: ct, KeyNonce: nonce, KeyLast4: "1234",
	}))
	_, settings, err = env.api.aiAssistantSettings(ctx)
	require.NoError(t, err)
	require.Equal(t, "claude-opus-5-5", settings.Model)
	res, body = env.do(t, http.MethodGet, "/v1/ai/connections", nil)
	require.Equal(t, http.StatusOK, res.StatusCode)
	require.Contains(t, string(body), `"default_model":"claude-opus-5-5"`)
	code, _, msg = env.chat(t, defs.AIChatRequest{Message: "hello"})
	require.Equal(t, http.StatusOK, code, msg)
	require.Equal(t, "claude-opus-5-5", env.provider.cfg.Model)
	require.Equal(t, ai.ProviderAnthropic, env.provider.kind)
}
