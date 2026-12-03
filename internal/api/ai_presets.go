package api //nolint:revive

import (
	"errors"
	"net"
	"net/url"
	"strings"

	"github.com/bluenviron/mediamtx/internal/ai"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/store"
)

// aiPreset is one provider the AI assistant card offers. Setting the
// assistant up is "pick one of these, paste a key, Connect", so
// everything else about a provider is fixed here.
type aiPreset struct {
	// ID is the connection's `provider` on the wire and in the database.
	ID string
	// Name is the label in the client's list.
	Name string
	// ConnName is what a connection is called when it is added with no
	// name; empty means the host (and port) of its address.
	ConnName string
	Kind     ai.ProviderKind
	// BaseURL is the fixed address; empty when NeedsAddress, and for
	// Claude, whose adapter knows its own.
	BaseURL string
	// NeedsAddress is true when the person says where the server is.
	NeedsAddress   bool
	AddressExample string
	// KeyOptional is true when a connection may have no key.
	KeyOptional bool
	// Models are candidates for the assistant's model, best first.
	Models []string
	// TriageModels are candidates for the small model that scores
	// incidents, best first.
	TriageModels []string
	// Hint is the sentence under the form.
	Hint string
}

// aiCloudHint is the sentence under the form for a provider reached
// over the internet.
func aiCloudHint(article, keyOf, company string) string {
	return article + " " + keyOf + " API key. It is kept encrypted on this recorder. " +
		"What the assistant looks at is sent to " + company + "."
}

// aiLocalHint is the sentence under the form for a model server the
// person runs themselves.
func aiLocalHint(product, example string) string {
	return "The address of the computer running " + product + ", such as " + example + ". " +
		"It must accept connections from other computers. A key is only needed if you set one there. " +
		"If the address is on your network, what the assistant looks at stays on it."
}

// aiPresets are the providers the recorder supports, in the order the
// client lists them.
//
// The model ids were read from the providers' public model pages on
// 2026-12-02, and some were inferred from page addresses, so none of
// them is trusted: a candidate is used only if the provider's own
// list, fetched with the key when the connection is added, contains
// it. Nothing else in the recorder names a provider's model.
var aiPresets = []aiPreset{
	{
		ID: "anthropic", Name: "Claude", ConnName: "Claude", Kind: ai.ProviderAnthropic,
		Models:       []string{aiDefaultModel},
		TriageModels: []string{autoTriageAnthropicModel},
		Hint:         aiCloudHint("An", "Anthropic", "Anthropic"),
	},
	{
		ID: "openai", Name: "OpenAI", ConnName: "OpenAI", Kind: ai.ProviderOpenAICompatible,
		BaseURL: "https://api.openai.com/v1",
		Models: []string{
			"gpt-6.2-astra", "gpt-6-astra", "gpt-6.2-sol", "gpt-6.1-sol", "gpt-6-sol", "gpt-5.6-sol", "gpt-5.5",
		},
		TriageModels: []string{"gpt-6-luna", "gpt-5.6-luna", "gpt-5.4-mini"},
		Hint:         aiCloudHint("An", "OpenAI", "OpenAI"),
	},
	{
		ID: "gemini", Name: "Google Gemini", ConnName: "Gemini", Kind: ai.ProviderOpenAICompatible,
		BaseURL:      "https://generativelanguage.googleapis.com/v1beta/openai",
		Models:       []string{"gemini-3.1-pro-preview", "gemini-3.8-flash", "gemini-3.6-flash"},
		TriageModels: []string{"gemini-3.5-flash-lite", "gemini-3.1-flash-lite"},
		Hint:         aiCloudHint("A", "Gemini", "Google"),
	},
	{
		ID: "deepseek", Name: "DeepSeek", ConnName: "DeepSeek", Kind: ai.ProviderOpenAICompatible,
		BaseURL: "https://api.deepseek.com",
		Models:  []string{"deepseek-flash", "deepseek-chat"},
		Hint:    aiCloudHint("A", "DeepSeek", "DeepSeek"),
	},
	{
		ID: "openrouter", Name: "OpenRouter", ConnName: "OpenRouter", Kind: ai.ProviderOpenAICompatible,
		BaseURL:      "https://openrouter.ai/api/v1",
		Models:       []string{"anthropic/claude-opus-5.5", "openai/gpt-6.2-astra", "google/gemini-3.1-pro-preview"},
		TriageModels: []string{"anthropic/claude-haiku-5.5"},
		Hint: "An OpenRouter API key. It is kept encrypted on this recorder. " +
			"What the assistant looks at is sent to OpenRouter and on to the company whose model you choose.",
	},
	{
		ID: "ollama", Name: "Ollama on this network", ConnName: "Ollama", Kind: ai.ProviderOpenAICompatible,
		NeedsAddress: true, AddressExample: "http://192.168.1.50:11434", KeyOptional: true,
		Hint: aiLocalHint("Ollama", "http://192.168.1.50:11434"),
	},
	{
		ID: "lmstudio", Name: "LM Studio", ConnName: "LM Studio", Kind: ai.ProviderOpenAICompatible,
		NeedsAddress: true, AddressExample: "http://192.168.1.50:1234", KeyOptional: true,
		Hint: aiLocalHint("LM Studio", "http://192.168.1.50:1234"),
	},
	{
		ID: "other", Name: "Other", Kind: ai.ProviderOpenAICompatible,
		NeedsAddress: true, AddressExample: "https://example.com/v1", KeyOptional: true,
		Hint: "The address of a server that speaks the OpenAI chat completions API, usually ending in /v1. " +
			"Leave the key empty if it needs none. What the assistant looks at is sent to that server.",
	},
}

// aiPresetByID returns the preset a connection's provider names.
func aiPresetByID(id string) (aiPreset, bool) {
	for _, p := range aiPresets {
		if p.ID == id {
			return p, true
		}
	}
	return aiPreset{}, false
}

// aiPresetIDs lists the provider ids, for the sentence that refuses
// an unknown one.
func aiPresetIDs() string {
	ids := make([]string, 0, len(aiPresets))
	for _, p := range aiPresets {
		ids = append(ids, p.ID)
	}
	return strings.Join(ids, ", ")
}

// aiProviderKind is the adapter a connection's provider is spoken to
// with. A value that is no preset is passed through, so the adapter
// layer is the one to refuse it.
func aiProviderKind(provider string) ai.ProviderKind {
	if p, ok := aiPresetByID(provider); ok {
		return p.Kind
	}
	return ai.ProviderKind(provider)
}

// aiFirstListed returns the first candidate the provider lists, or "".
func aiFirstListed(candidates []string, listed []ai.ModelInfo) string {
	for _, want := range candidates {
		for _, m := range listed {
			if m.ID == want {
				return want
			}
		}
	}
	return ""
}

// aiPickModel chooses the assistant's model for a new connection: the
// first candidate the provider lists. A provider with no candidates (a
// server the person runs) gets the first model it lists. It is ""
// when nothing fits, and the person then chooses on the card.
func aiPickModel(candidates []string, listed []ai.ModelInfo) string {
	if len(candidates) == 0 {
		if len(listed) > 0 {
			return listed[0].ID
		}
		return ""
	}
	return aiFirstListed(candidates, listed)
}

// aiDefaultModelFor is the model a connection uses until one is chosen.
// A Claude connection stored before connections remembered a model
// uses the model they all used then.
func aiDefaultModelFor(c *store.AIConnection) string {
	if c.DefaultModel != "" {
		return c.DefaultModel
	}
	if c.Provider == string(ai.ProviderAnthropic) {
		return aiDefaultModel
	}
	return ""
}

// aiHostIsLocal reports whether a host is on a private network.
func aiHostIsLocal(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if host == "" {
		return false
	}
	// An address first: an IPv6 address has no dot either.
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast()
	}
	if strings.Contains(host, ":") {
		// An IPv6 address with a zone, or not a host name at all.
		return false
	}
	if !strings.Contains(host, ".") {
		// A bare name ("ollama", "gpu-box") only resolves on this network.
		return true
	}
	for _, suffix := range []string{".local", ".lan", ".home.arpa", ".internal"} {
		if strings.HasSuffix(host, suffix) {
			return true
		}
	}
	return false
}

// aiEndpointIsLocal reports whether a connection's endpoint is on a
// private network, so nothing sent to it leaves.
func aiEndpointIsLocal(baseURL string) bool {
	if baseURL == "" {
		return false
	}
	u, err := url.Parse(baseURL)
	if err != nil {
		return false
	}
	return aiHostIsLocal(u.Hostname())
}

var errAIAddress = errors.New("the address must be an http or https address of a server, " +
	"without a user name, a password, a ? or a #")

// aiNormalizeAddress turns what a person typed for a server's address
// into the address the adapter uses: a scheme is put in front when
// there is none (http on this network, https elsewhere), and an
// address with no path gets /v1, where these servers answer.
func aiNormalizeAddress(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("enter the address of the server")
	}
	if len(raw) > 300 {
		return "", errors.New("the address is too long; it can be up to 300 characters")
	}
	if strings.ContainsAny(raw, "?# \t\r\n") {
		return "", errAIAddress
	}
	if !strings.Contains(raw, "://") {
		probe, err := url.Parse("http://" + raw)
		if err != nil || probe.Hostname() == "" {
			return "", errAIAddress
		}
		if aiHostIsLocal(probe.Hostname()) {
			raw = "http://" + raw
		} else {
			raw = "https://" + raw
		}
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" ||
		u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", errAIAddress
	}
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawPath = ""
	if u.Path == "" {
		u.Path = "/v1"
	}
	return u.Scheme + "://" + u.Host + u.EscapedPath(), nil
}

// aiPresetOut is a preset as the client is given it.
func aiPresetOut(p aiPreset) defs.AIProviderPreset {
	return defs.AIProviderPreset{
		ID: p.ID, Name: p.Name, NeedsAddress: p.NeedsAddress, AddressExample: p.AddressExample,
		KeyOptional: p.KeyOptional, Hint: p.Hint,
	}
}
