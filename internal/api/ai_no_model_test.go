package api

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/ai"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/store"
)

// useConnectionWithoutModel points the assistant at a connection whose
// server listed no model for it, as a local server with no model list
// leaves it, and clears the model chosen before.
func useConnectionWithoutModel(t *testing.T, a *API) {
	t.Helper()
	ctx := context.Background()
	ct, nonce, err := a.Vault.Encrypt([]byte("local-test-key"))
	require.NoError(t, err)
	require.NoError(t, a.Store.AIConnections.Insert(ctx, &store.AIConnection{
		ID: "no-model", Name: "Local", Provider: string(ai.ProviderOpenAICompatible),
		BaseURL: "http://127.0.0.1:11434/v1", KeyCiphertext: ct, KeyNonce: nonce,
	}))
	_, _, err = a.Extensions.Update(ctx, aiExtensionID,
		defs.ExtensionUpdate{Settings: map[string]any{"connection_id": "no-model", "model": nil}})
	require.NoError(t, err)
	enabled, settings, err := a.aiAssistantSettings(ctx)
	require.NoError(t, err)
	require.True(t, enabled)
	require.Empty(t, settings.Model)
}

// With no model at all, an incident is not triaged: no snapshot is
// looked at, nothing is sent, and the outcome and the cards say what
// to do.
func TestAutoTriageWithoutAModel(t *testing.T) {
	env := newAutoEnv(t)
	ctx := context.Background()
	useConnectionWithoutModel(t, env.api)
	env.enable(t, nil)

	id := env.event(t, env.cam1, "person")
	env.snapshot(t, id)
	env.closeWindow(t)
	in := env.settled(t, 1)[0]
	require.Equal(t, store.AIIncidentFailed, in.State)
	require.Equal(t, "Not triaged: no model is chosen for the AI assistant. Choose one in Assistant, Settings.", in.Outcome)
	triaged, investigated, _, _ := env.model.counts()
	require.Zero(t, triaged)
	require.Zero(t, investigated)
	for _, e := range auditActions(t)[auditActionFramesAccessed] {
		require.NotEqual(t, in.ID, e.CorrelationID, "a snapshot was logged as viewed for a call that was never made")
	}

	st := env.ext.Status(ctx)
	require.Equal(t, defs.ExtensionStateNeedsSetup, st.State)
	require.Equal(t, aiNoModelDetail, st.Detail)
	st = NewSmartNotificationsExtension(env.api).Status(ctx)
	require.Equal(t, defs.ExtensionStateNeedsSetup, st.State)
	require.Contains(t, st.Detail, "No model is chosen for the AI assistant")

	// A headless call that gets this far says the same thing.
	_, err := env.api.runAIStructured(ctx, aiStructuredSpec{Task: aiTaskTriage, Schema: autoTriageSchema, Text: "x"})
	require.ErrorIs(t, err, errAINoModel)
}

// When the assistant loses its model between the score and the
// investigation (the owner moved it to a connection that has none), a
// scored incident is not investigated: no case is opened and nobody
// is notified. No other model is used in its place.
func TestAutoInvestigationWithoutAModel(t *testing.T) {
	env := newAutoEnv(t)
	env.model.triage = func(int, string) ai.Turn {
		useConnectionWithoutModel(t, env.api)
		return triageReply(90, "person", "Someone at the window.")
	}
	env.enable(t, nil)

	env.incidentWith(t, env.cam1, "person")
	in := env.settled(t, 1)[0]
	require.Equal(t, store.AIIncidentFailed, in.State, in.Outcome)
	require.Equal(t, "Scored 90, but no model is chosen for the AI assistant. Choose one in Assistant, Settings.", in.Outcome)
	require.Equal(t, "claude-opus-5-5", in.TriageModel)
	require.Empty(t, in.CaseID)
	triaged, investigated, _, _ := env.model.counts()
	require.Equal(t, 1, triaged)
	require.Zero(t, investigated)
	require.Empty(t, env.autoCases(t))
	require.Empty(t, env.outbox(t))
}
