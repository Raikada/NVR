package api //nolint:revive

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/extensions"
	"github.com/bluenviron/mediamtx/internal/store"
)

// The card: its place on the page, its settings and their defaults,
// and what it needs before it can be switched on.
func TestAutoExtensionCardSettingsAndRequirements(t *testing.T) {
	freshAuditLog(t)
	env := newAITestEnv(t)
	ctx := context.Background()
	ext := NewAutoInvestigationsExtension(env.api)
	require.NoError(t, env.api.Extensions.Register(ext))
	t.Cleanup(func() {
		ext.pipeline.stop()
		require.NoError(t, ext.pipeline.wait(ctx))
	})

	list, err := env.api.Extensions.List(ctx)
	require.NoError(t, err)
	require.Len(t, list, 2)
	require.Equal(t, aiExtensionID, list[0].ID)
	card := list[1]
	require.Equal(t, autoExtensionID, card.ID)
	require.Equal(t, defs.ExtensionSectionAIAssistant, card.Section)
	require.Equal(t, "Auto investigations", card.Name)
	require.False(t, card.Enabled)
	require.Equal(t, defs.ExtensionStateOff, card.Status.State)

	// The one setting and its default, as the pipeline reads it.
	s, err := autoSettingsFrom(card.Settings)
	require.NoError(t, err)
	require.Equal(t, autoSettings{Notify: true}, s)
	schema, err := extensions.ParseSchema(card.SettingsSchema)
	require.NoError(t, err)
	require.Equal(t, []string{"notify"}, schema.Order)
	require.Len(t, schema.Properties, 1)
	require.Equal(t, "boolean", schema.Properties["notify"].Type)
	require.Equal(t, "Send a notification when a case is opened", schema.Properties["notify"].Title)

	// It cannot be switched on before the assistant is on and has a
	// connection.
	reqs := card.Requirements
	require.Len(t, reqs, 2)
	require.Equal(t, "The AI assistant is on", reqs[0].Label)
	require.Equal(t, "A connection to an AI provider", reqs[1].Label)
	require.False(t, reqs[0].Met)
	require.False(t, reqs[1].Met)
	on := true
	_, _, err = env.api.Extensions.Update(ctx, autoExtensionID, defs.ExtensionUpdate{Enabled: &on})
	require.True(t, errors.Is(err, extensions.ErrRequirements), "%v", err)

	res, body := env.do(t, "POST", "/v1/ai/connections", defs.AIConnectionCreate{Name: "Claude", Provider: "anthropic", APIKey: env.provider.goodKey})
	require.Equal(t, 201, res.StatusCode, string(body))
	_, _, err = env.api.Extensions.Update(ctx, autoExtensionID, defs.ExtensionUpdate{Enabled: &on})
	require.True(t, errors.Is(err, extensions.ErrRequirements), "a connection alone is not enough: %v", err)
	_, _, err = env.api.Extensions.Update(ctx, aiExtensionID, defs.ExtensionUpdate{Enabled: &on})
	require.NoError(t, err)

	// Settings the card no longer has, and values the form could not
	// have sent, are refused.
	for name, bad := range map[string]map[string]any{
		"threshold":  {"threshold": 50},
		"cameras":    {"cameras": []any{"cam-a"}},
		"cap":        {"daily_cap_usd": 1},
		"not a bool": {"notify": "yes"},
	} {
		_, _, err = env.api.Extensions.Update(ctx, autoExtensionID, defs.ExtensionUpdate{Settings: bad})
		require.True(t, errors.Is(err, extensions.ErrInvalid), "%s: %v", name, err)
	}

	got, _, err := env.api.Extensions.Update(ctx, autoExtensionID, defs.ExtensionUpdate{
		Enabled: &on, Settings: map[string]any{"notify": false},
	})
	require.NoError(t, err)
	require.True(t, got.Enabled)
	require.True(t, got.Requirements[0].Met)
	require.True(t, got.Requirements[1].Met)
	require.Contains(t, got.Requirements[1].Detail, "Claude (cloud)")
	// No events service on this recorder: the card says what that
	// means rather than looking healthy.
	require.Eventually(t, func() bool {
		st := ext.Status(ctx)
		return st.State == defs.ExtensionStateError && st.Detail != ""
	}, autoWait, 5*time.Millisecond)
	require.Len(t, ext.Status(ctx).Metrics, 2)
	require.Equal(t, map[string]any{"notify": false}, got.Settings)

	// When the assistant is switched off under it, it waits and says so.
	off := false
	_, _, err = env.api.Extensions.Update(ctx, aiExtensionID, defs.ExtensionUpdate{Enabled: &off})
	require.NoError(t, err)
	st := ext.Status(ctx)
	require.Equal(t, defs.ExtensionStateNeedsSetup, st.State)
	require.Contains(t, st.Detail, "the AI assistant is switched off")
}

// Triage uses the small model picked when the connection was added.
// Without one it uses the small Claude model on a Claude connection
// and the assistant's own model on any other.
func TestAutoTriageModel(t *testing.T) {
	require.Equal(t, "gpt-6-luna",
		autoTriageModel(&store.AIConnection{Provider: "openai", TriageModel: "gpt-6-luna"}, "gpt-6.2-astra"))
	require.Equal(t, "claude-haiku-5-5", autoTriageModel(&store.AIConnection{Provider: "anthropic"}, "claude-opus-5-5"))
	require.Equal(t, "local-vision", autoTriageModel(&store.AIConnection{Provider: "ollama"}, "local-vision"))
}
