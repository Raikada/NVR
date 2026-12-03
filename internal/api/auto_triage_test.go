package api //nolint:revive

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/ai"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/store"
)

func TestAutoTriageReplyIsCheckedNotRepaired(t *testing.T) {
	got, err := parseAutoTriage(json.RawMessage(`{"score": 82, "category": "person", "reason": " Someone\n at the\tgate. "}`))
	require.NoError(t, err)
	require.Equal(t, autoTriage{Score: 82, Category: "person", Reason: "Someone at the gate."}, got)
	// A whole number written with a fraction part is still that number.
	got, err = parseAutoTriage(json.RawMessage(`{"score": 70.0, "category": "other", "reason": "x"}`))
	require.NoError(t, err)
	require.Equal(t, 70, got.Score)
	// An over-long reason is cut; the score it explains still stands.
	got, err = parseAutoTriage(json.RawMessage(`{"score": 0, "category": "animal", "reason": "` + strings.Repeat("ü", 300) + `"}`))
	require.NoError(t, err)
	require.Len(t, []rune(got.Reason), autoTriageReasonRunes)

	for name, raw := range map[string]string{
		"prose":            `I would say about 80.`,
		"too high":         `{"score": 150, "category": "person", "reason": "x"}`,
		"negative":         `{"score": -1, "category": "person", "reason": "x"}`,
		"not whole":        `{"score": 82.5, "category": "person", "reason": "x"}`,
		"a string":         `{"score": "82", "category": "person", "reason": "x"}`,
		"unknown category": `{"score": 82, "category": "burglar", "reason": "x"}`,
		"no reason":        `{"score": 82, "category": "person", "reason": "  "}`,
		"no score":         `{"category": "person", "reason": "x"}`,
		"null score":       `{"score": null, "category": "person", "reason": "x"}`,
		"empty":            ``,
	} {
		_, err := parseAutoTriage(json.RawMessage(raw))
		require.Error(t, err, name)
	}

	// The schema a provider is given says the same thing.
	require.ElementsMatch(t, []string{"score", "category", "reason"}, autoTriageSchema.Required)
	_, err = ai.CheckObject(autoTriageSchema, `{"score": 82, "category": "person", "reason": "x"}`)
	require.NoError(t, err)
}

// A reply that is not a usable score fails the incident. It is never
// taken for a score, and nothing follows from it.
func TestAutoTriageReplyThatCannotBeUsedFailsTheIncident(t *testing.T) {
	env := newAutoEnv(t)
	env.enable(t, nil)
	replies := []ai.Turn{
		{Text: "Probably a person; I'd say 85."},
		{Text: `{"score": 150, "category": "person", "reason": "Certain."}`},
		{Text: `{"score": 90, "category": "intruder", "reason": "Certain."}`},
		{Stop: ai.StopRefusal},
	}
	env.model.triage = func(n int, _ string) ai.Turn { return replies[n] }
	// One incident per reply. Each is of another kind: the same kind
	// again on this camera would be a repeat and start no incident.
	for i := range replies {
		env.incidentWith(t, env.cam1, []string{"person", "vehicle", "line_cross", "tamper"}[i])
	}
	list := env.settled(t, len(replies))
	for i, in := range list {
		require.Equal(t, store.AIIncidentFailed, in.State, "reply %d", i)
		require.True(t, strings.HasPrefix(in.Outcome, "Triage failed: "), in.Outcome)
		require.True(t, strings.HasSuffix(in.Outcome, "."), in.Outcome)
		require.Nil(t, in.Score, "reply %d was taken for a score", i)
		require.Empty(t, in.Category)
		require.Empty(t, incidentAudit(t, in.ID)[auditActionAITriageScored])
	}
	require.Contains(t, list[1].Outcome, "the score 150 is not between 0 and 100")
	require.Contains(t, list[3].Outcome, "declined")
	_, investigated, _, _ := env.model.counts()
	require.Zero(t, investigated)
	require.Empty(t, env.autoCases(t))
	require.Empty(t, env.outbox(t))
}

// Triage is shown up to six snapshots, scaled down, and what the owner
// made of earlier cases.
func TestAutoTriageGetsSnapshotsAndReviewedExamples(t *testing.T) {
	env := newAutoEnv(t)
	ctx := context.Background()
	// Two cases the owner has reviewed, one each way.
	for i, decision := range []string{"confirm", "dismiss"} {
		c := env.newAutoCase(t, []string{"Person at Driveway", "Delivery at Driveway"}[i], 80+i)
		score := 80 + i
		require.NoError(t, env.api.Store.AIIncidents.Insert(ctx, &store.AIIncident{
			ID: "ex-" + decision, State: store.AIIncidentCaseOpened, CaseID: c.ID, Score: &score,
			Category: "person", Reason: "Reason for the " + decision + "ed one.", CreatedAt: env.clock.Now().Add(-time.Hour),
		}))
		code, body := env.review(t, c.ID, decision, nil)
		require.Equal(t, http.StatusOK, code, body)
	}
	env.p.snapshotWait = 800 * time.Millisecond
	env.enable(t, nil)

	// Nine events, seven with a snapshot already: six are sent, spread
	// over the incident, without waiting for more. They are line
	// crossings: each of those is its own event, where nine reports of
	// a person at one camera would be one.
	var ids []string
	for i := 0; i < 9; i++ {
		ids = append(ids, env.event(t, env.cam1, "line_cross"))
		env.clock.Advance(time.Second)
	}
	for _, id := range ids[:7] {
		env.snapshot(t, id)
	}
	started := time.Now()
	env.closeWindow(t)
	in := env.settled(t, 3)[2]
	require.Equal(t, store.AIIncidentTriaged, in.State, in.Outcome)
	require.Less(t, time.Since(started), 600*time.Millisecond, "it waited although it had six pictures")

	env.model.mu.Lock()
	text, images := env.model.triageTexts[0], env.model.triageImages[0]
	env.model.mu.Unlock()
	require.Len(t, images, autoTriagePictures)
	require.Contains(t, text, "Pictures: 6 attached, in this order:")
	require.Contains(t, text, "Picture 1: the camera's snapshot at event 1 (")
	require.Contains(t, text, "Picture 6: the camera's snapshot at event 7 (")
	require.Contains(t, text, "Earlier incidents the owner reviewed")
	require.Contains(t, text, `confirmed by the owner: category "person", scored 80, reason "Reason for the confirmed one."`)
	require.Contains(t, text, `dismissed by the owner: category "person", scored 81, reason "Reason for the dismissed one."`)

	// A snapshot the camera attaches a moment after the incident closed
	// is waited for; one that never comes holds triage up only until
	// the wait is over.
	late := env.event(t, env.cam2, "person")
	env.event(t, env.cam2, "vehicle")
	row := env.snapshotRow(t, late)
	inserted := make(chan error, 1)
	go func() {
		time.Sleep(60 * time.Millisecond)
		inserted <- env.api.Store.EventSnapshots.Insert(ctx, row)
	}()
	env.closeWindow(t)
	env.settled(t, 4)
	require.NoError(t, <-inserted)
	env.model.mu.Lock()
	text, images = env.model.triageTexts[1], env.model.triageImages[1]
	env.model.mu.Unlock()
	require.Len(t, images, 1)
	require.Contains(t, text, "Pictures: 1 attached")

	// Looking at a snapshot is in the viewing log, as the triage actor.
	views := 0
	for _, e := range auditActions(t)[auditActionFramesAccessed] {
		if e.CorrelationID == in.ID && e.ActorKind == defs.AuditActorKindAI && e.ActorID == "triage:claude-opus-5-5" {
			views++
		}
	}
	require.Positive(t, views)
}

// Both jobs use the assistant's connection, model and effort: triage
// is scored by the model chosen on the card, never by another one.
func TestAutoUsesTheAssistantsConnectionModelAndEffort(t *testing.T) {
	env := newAutoEnv(t)
	_, _, err := env.api.Extensions.Update(context.Background(), aiExtensionID,
		defs.ExtensionUpdate{Settings: map[string]any{"model": "claude-sonnet-5", "effort": "low"}})
	require.NoError(t, err)
	env.model.triage = func(int, string) ai.Turn { return triageReply(90, "person", "Someone at the window.") }
	env.enable(t, nil)

	env.incidentWith(t, env.cam1, "person")
	in := env.settled(t, 1)[0]
	require.Equal(t, store.AIIncidentCaseOpened, in.State, in.Outcome)
	require.Equal(t, "claude-sonnet-5", in.TriageModel)
	env.model.mu.Lock()
	cfg, scored := env.model.invConfigs[0], env.model.triageConfigs[0]
	env.model.mu.Unlock()
	require.Equal(t, "claude-sonnet-5", scored.Model)
	require.Equal(t, "low", scored.Effort)
	require.Equal(t, "claude-sonnet-5", cfg.Model)
	require.Equal(t, "low", cfg.Effort)
	require.Equal(t, "investigation:claude-sonnet-5", env.detail(t, in.CaseID).OpenedBy.ID)

	// With the assistant switched off nothing is sent to a model.
	off := false
	_, _, err = env.api.Extensions.Update(context.Background(), aiExtensionID, defs.ExtensionUpdate{Enabled: &off})
	require.NoError(t, err)
	run := env.run(t)
	stored := &store.AIIncident{ID: "inc-off", State: store.AIIncidentPending, CreatedAt: env.clock.Now()}
	require.NoError(t, env.api.Store.AIIncidents.Insert(context.Background(), stored))
	run.queueForTriage(stored)
	in = env.settled(t, 2)[1]
	require.Equal(t, store.AIIncidentFailed, in.State)
	require.Equal(t, "Not triaged: the AI assistant is switched off.", in.Outcome)
	triaged, _, _, _ := env.model.counts()
	require.Equal(t, 1, triaged)
}
