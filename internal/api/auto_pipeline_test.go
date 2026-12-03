package api //nolint:revive

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/ai"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/events"
	"github.com/bluenviron/mediamtx/internal/store"
)

// The kinds of event that count are fixed, and so is what never does.
func TestAutoKeepsOnlyTheEventKindsThatCount(t *testing.T) {
	ev := func(cam, typ string) *events.Event {
		return &events.Event{ID: "e", CameraID: cam, TypeID: typ, Source: "onvif"}
	}
	require.Len(t, autoEventKinds, 5, "the list is the owner's and is not added to")
	for _, kind := range []string{"person", "vehicle", "doorbell", "line_cross", "tamper"} {
		require.True(t, autoEventKinds[kind], kind)
	}
	for kind := range autoEventKinds {
		require.True(t, autoKeeps(ev("cam-a", kind)), kind)
		require.True(t, autoKeeps(&events.Event{ID: "e", CameraID: "cam-a", TypeID: kind, Source: "detect"}), kind)
		// What the assistant made itself never starts an incident.
		require.False(t, autoKeeps(&events.Event{ID: "e", CameraID: "cam-a", TypeID: kind, Source: store.EventSourceAI}), kind)
	}
	// Plain motion and a camera going offline are not more than motion,
	// and events a person makes in the client must never start an
	// investigation. Kinds the shared rule allows but the list does not
	// (an animal, a package) do not either.
	for _, kind := range []string{"motion", "camera_offline", "camera_online", "bookmark", "talk", "animal", "package", ""} {
		require.False(t, autoKeeps(ev("cam-a", kind)), kind)
	}
	require.False(t, autoKeeps(ev("", "person")), "an event with no camera")
	require.False(t, autoKeeps(&events.Event{CameraID: "cam-a", TypeID: "person"}), "an event with no id")

	// The window runs from when the recorder received the event: a
	// camera's own clock can be anything.
	received := time.Date(2026, 12, 2, 14, 30, 0, 0, time.UTC)
	skewed := &events.Event{OccurredAt: received.Add(-9 * time.Hour), ReceivedAt: received}
	require.Equal(t, received, autoEventAt(skewed))
}

// Events of the kinds that count, close together on any camera, become
// one incident, and the next event after the window starts another.
// Each is scored and, below the threshold, only logged.
func TestAutoGroupsEventsIntoIncidentsAndScoresThem(t *testing.T) {
	env := newAutoEnv(t)
	ctx := context.Background()
	// The recorder is in Tokyo: the model is told times in that zone.
	tokyo, err := time.LoadLocation("Asia/Tokyo")
	require.NoError(t, err)
	require.NoError(t, env.api.Store.SystemSettings.Upsert(ctx, "timezone", "Asia/Tokyo", ""))
	env.enable(t, nil)
	env.model.triage = func(n int, _ string) ai.Turn {
		return triageReply(30+n, "person", "A resident walking to the door  \n in daylight.")
	}

	first := env.event(t, env.cam1, "person")
	env.event(t, env.cam1, "motion")   // not a kind that counts
	env.event(t, env.cam1, "bookmark") // made by a person in the client
	env.clock.Advance(60 * time.Second)
	second := env.event(t, env.cam2, "vehicle")
	// Half way through the window nothing is stored yet.
	env.tick(t)
	require.Empty(t, env.incidents(t))

	env.clock.Advance(61 * time.Second)
	env.tick(t)
	list := env.settled(t, 1)
	in := list[0]
	require.Equal(t, store.AIIncidentKindEvents, in.Kind)
	require.Equal(t, []string{first, second}, in.EventIDs)
	require.Equal(t, []string{env.cam1, env.cam2}, in.CameraIDs)
	require.Equal(t, []string{"person", "vehicle"}, in.EventKinds)
	require.Equal(t, 60*time.Second, in.EndedAt.Sub(in.StartedAt))
	require.True(t, in.CreatedAt.Equal(env.clock.Now()), "stored at the clock's time")

	// Scored, stored and logged; below the threshold nothing follows.
	require.Equal(t, store.AIIncidentTriaged, in.State)
	require.NotNil(t, in.Score)
	require.Equal(t, 30, *in.Score)
	require.Equal(t, "person", in.Category)
	require.Equal(t, "A resident walking to the door in daylight.", in.Reason)
	require.Equal(t, "claude-opus-5-5", in.TriageModel)
	require.Equal(t, "Scored 30, below the threshold of 70.", in.Outcome)
	require.Empty(t, in.CaseID)
	scored := incidentAudit(t, in.ID)[auditActionAITriageScored]
	require.Len(t, scored, 1)
	require.Equal(t, defs.AuditActorKindAI, scored[0].ActorKind)
	require.Equal(t, "triage:claude-opus-5-5", scored[0].ActorID)
	require.Equal(t, auditResourceAIIncident, scored[0].ResourceKind)
	require.Equal(t, in.ID, scored[0].ResourceID)
	require.Equal(t, map[string]string{
		"incident": in.ID, "score": "30", "category": "person",
		"reason": "A resident walking to the door in daylight.", "on_behalf_of": "auto",
	}, scored[0].Attributes)
	// The session of the call is in the log too, under the same id.
	require.Len(t, incidentAudit(t, in.ID)[auditActionAISessionStarted], 1)
	require.Equal(t, "triage", incidentAudit(t, in.ID)[auditActionAISessionStarted][0].Attributes["task"])

	// What the model was told: the fixed prompt, and the events by
	// name and local time. No picture exists, and it says so.
	env.model.mu.Lock()
	text, system := env.model.triageTexts[0], env.model.triageSystems[0]
	env.model.mu.Unlock()
	require.Equal(t, autoTriageSystemPrompt, system)
	require.Contains(t, text, "Time zone: Asia/Tokyo.")
	require.Contains(t, text, "2 event(s) on 2 camera(s)")
	require.Contains(t, text, `"Driveway"`)
	require.Contains(t, text, `"Back door"`)
	require.Contains(t, text, in.StartedAt.In(tokyo).Format("15:04:05"))
	require.Contains(t, text, "Pictures: none are attached.")
	require.NotContains(t, text, "Garage")
	require.NotContains(t, text, "Earlier incidents")

	// An event after the window is a second incident. It is on a
	// camera that has reported nothing yet: a person at the driveway
	// again this soon would be a repeat (see auto_elevate_test.go).
	third := env.incidentWith(t, env.cam3, "person")
	list = env.settled(t, 2)
	require.Equal(t, []string{third}, list[1].EventIDs)
	require.Equal(t, 31, *list[1].Score)
	require.Empty(t, env.autoCases(t))
	require.Empty(t, env.outbox(t))

	// The card counts them.
	status := env.ext.Status(ctx)
	require.Equal(t, defs.ExtensionStateRunning, status.State, status.Detail)
	require.Equal(t, "2", statusMetric(status, "Incidents today"))
	require.Equal(t, "0", statusMetric(status, "Cases opened today"))
	require.Len(t, status.Metrics, 2)
}

// Changing the setting while an incident is being collected does not
// lose it or restart the worker, and what follows uses the new
// setting: with notifications off a case is opened and nobody is told.
func TestAutoSettingsChangeKeepsTheIncidentBeingGrouped(t *testing.T) {
	env := newAutoEnv(t)
	env.enable(t, nil)
	env.model.triage = func(int, string) ai.Turn { return triageReply(80, "person", "Someone at the door.") }

	first := env.event(t, env.cam1, "person")
	run := env.run(t)
	_, _, err := env.api.Extensions.Update(context.Background(), autoExtensionID,
		defs.ExtensionUpdate{Settings: map[string]any{"notify": false}})
	require.NoError(t, err)
	require.Same(t, run, env.run(t), "the worker was restarted")
	env.clock.Advance(60 * time.Second)
	second := env.event(t, env.cam2, "person")
	env.closeWindow(t)
	list := env.settled(t, 1)
	require.Equal(t, []string{first, second}, list[0].EventIDs)
	require.Equal(t, store.AIIncidentCaseOpened, list[0].State, list[0].Outcome)
	require.Len(t, env.autoCases(t), 1)
	require.Empty(t, env.outbox(t), "a notification was sent with notifications off")
}

// With the triage queue full, the oldest waiting incident makes room
// for the newest, and says so.
func TestAutoTriageQueueDropsTheOldest(t *testing.T) {
	q := newAutoTriageQueue(2)
	a, b, c := &store.AIIncident{ID: "a"}, &store.AIIncident{ID: "b"}, &store.AIIncident{ID: "c"}
	require.Nil(t, q.push(a))
	require.Nil(t, q.push(b))
	require.Same(t, a, q.push(c))
	require.Same(t, b, q.pop())
	require.Same(t, c, q.pop())
	require.Nil(t, q.pop())

	env := newAutoEnv(t)
	ctx := context.Background()
	env.model.triageHold = make(chan struct{})
	env.enable(t, nil)
	run := env.run(t)
	add := func() *store.AIIncident {
		in := &store.AIIncident{ID: uuid.NewString(), CreatedAt: env.clock.Now()}
		require.NoError(t, env.api.Store.AIIncidents.Insert(ctx, in))
		run.queueForTriage(in)
		return in
	}
	// The first is taken by the triager, whose model does not answer.
	busy := add()
	require.True(t, waitFor(func() bool { n, _, _, _ := env.model.counts(); return n == 1 }))
	var waiting []*store.AIIncident
	for i := 0; i < autoTriageQueueMax; i++ {
		waiting = append(waiting, add())
	}
	newest := add()

	dropped, err := env.api.Store.AIIncidents.Get(ctx, waiting[0].ID)
	require.NoError(t, err)
	require.Equal(t, store.AIIncidentFailed, dropped.State)
	require.Equal(t, fmt.Sprintf("Dropped before triage: more than %d incidents were waiting, and newer ones go first.", autoTriageQueueMax), dropped.Outcome)
	for _, in := range append([]*store.AIIncident{busy, newest}, waiting[1:]...) {
		got, err := env.api.Store.AIIncidents.Get(ctx, in.ID)
		require.NoError(t, err)
		require.Equal(t, store.AIIncidentPending, got.State)
	}

	// Let them through: every other one is scored.
	close(env.model.triageHold)
	list := env.settled(t, autoTriageQueueMax+2)
	triaged := 0
	for _, in := range list {
		if in.State == store.AIIncidentTriaged {
			triaged++
		}
	}
	require.Equal(t, autoTriageQueueMax+1, triaged)
}

// Every 15 minutes the audit check runs; each anomaly becomes one
// incident however often the check meets it, and what the AI itself
// did is never one.
func TestAutoAuditAnomaliesBecomeIncidentsOnce(t *testing.T) {
	env := newAutoEnv(t)
	ctx := context.Background()
	env.enable(t, nil)
	env.model.triage = func(_ int, text string) ai.Turn {
		if strings.Contains(text, "203.0.113.77") {
			return triageReply(90, "access", "A sign-in from an address never seen before.")
		}
		return triageReply(20, "access", "A few mistyped passwords.")
	}
	// Let the start-up check pass, so what follows is found by the
	// timed one.
	env.tick(t)

	login := func(kind defs.AuditActorKind, actor, ip string, outcome defs.AuditOutcome, at time.Time) {
		env.api.emitAudit(defs.AuditLogEntryInput{
			OccurredAt: at, ActorKind: kind, ActorID: actor, Action: "auth.login", Outcome: outcome, SourceIP: ip,
		})
	}
	now := env.clock.Now()
	// A sign-in two days ago is the baseline: one known address.
	login(defs.AuditActorKindLocalUser, "ethan", "192.168.1.10", defs.AuditOutcomeSuccess, now.Add(-48*time.Hour))
	// A burst of failures, and a sign-in from a new address by the AI
	// actor, which must not feed the AI.
	for i := 0; i < 5; i++ {
		login(defs.AuditActorKindLocalUser, "ethan", "198.51.100.7", defs.AuditOutcomeFailure, now.Add(time.Duration(i+1)*time.Second))
	}
	login(defs.AuditActorKindAI, "investigation:claude-opus-5-5", "203.0.113.5", defs.AuditOutcomeSuccess, now.Add(10*time.Second))

	// Not yet 15 minutes: nothing is checked.
	env.clock.Advance(14 * time.Minute)
	env.tick(t)
	env.tick(t)
	require.Empty(t, env.incidents(t))

	env.clock.Advance(time.Minute)
	env.tick(t)
	list := env.settled(t, 1)
	burst := list[0]
	require.Equal(t, store.AIIncidentKindAudit, burst.Kind)
	require.NotEmpty(t, burst.DedupeKey)
	require.Contains(t, burst.AnomalyJSON, `"failure_burst"`)
	require.Empty(t, burst.EventIDs)
	require.Equal(t, store.AIIncidentTriaged, burst.State)
	require.Equal(t, 20, *burst.Score)
	env.model.mu.Lock()
	text := env.model.triageTexts[0]
	env.model.mu.Unlock()
	require.Contains(t, text, "flagged this in its audit log")
	require.Contains(t, text, "198.51.100.7")
	require.Contains(t, text, "Pictures: none are attached.")

	// The next check reaches back over the burst (its stretch overlaps
	// the last one's) and also finds something new. Only the new thing
	// becomes an incident.
	env.clock.Advance(time.Second)
	login(defs.AuditActorKindLocalUser, "ethan", "203.0.113.77", defs.AuditOutcomeSuccess, env.clock.Now().Add(-30*time.Second))
	again, err := env.api.auditAnomalies(ctx, now.Add(-time.Minute), env.clock.Now().Add(15*time.Minute))
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(again.Items), 3, "the check itself still sees the burst and the AI's sign-in")
	// Checked by hand over the whole stretch as well, as an overlapping
	// check would: the burst is known by its key.
	env.run(t).checkAnomalies(now.Add(-time.Minute), env.clock.Now())
	list = env.settled(t, 2)
	env.clock.Advance(15 * time.Minute)
	env.tick(t)
	list = env.settled(t, 2)
	require.Equal(t, burst.ID, list[0].ID)
	signIn := list[1]
	require.Contains(t, signIn.AnomalyJSON, `"new_ip"`)
	require.NotContains(t, signIn.AnomalyJSON, "203.0.113.5")

	// It scored 90: a case with no camera, named for what it is, that
	// shows why it exists.
	require.Equal(t, store.AIIncidentCaseOpened, signIn.State, signIn.Outcome)
	cases := env.autoCases(t)
	require.Len(t, cases, 1)
	require.Equal(t, signIn.CaseID, cases[0].ID)
	require.True(t, strings.HasPrefix(cases[0].Title, "Sign-in from a new address, "), cases[0].Title)
	require.Equal(t, "access", cases[0].Category)
	d := env.detail(t, cases[0].ID)
	require.Len(t, d.Items, 1)
	require.Equal(t, defs.CaseItemNote, d.Items[0].Kind)
	env.model.mu.Lock()
	brief := env.model.briefs[0]
	env.model.mu.Unlock()
	require.Contains(t, brief, "Read the audit log around that time")
	require.Contains(t, brief, "new_ip")
}

// A case nobody reviewed is closed after fourteen days, on the hourly
// pass, and the triage log is pruned on the daily one. Both happen
// with auto investigations switched off: a case it opened earlier must
// not keep its footage for ever.
func TestAutoUpkeepClosesAnUnreviewedCaseAndPrunesTheLogWhileOff(t *testing.T) {
	env := newAutoEnv(t)
	ctx := context.Background()
	c := env.newAutoCase(t, "Person at Driveway", 80)
	require.True(t, env.holdsClip())
	old := &store.AIIncident{ID: "inc-old", State: store.AIIncidentTriaged, CreatedAt: env.clock.Now().Add(-80 * 24 * time.Hour)}
	require.NoError(t, env.api.Store.AIIncidents.Insert(ctx, old))
	got, err := env.api.Extensions.Get(ctx, autoExtensionID)
	require.NoError(t, err)
	require.Equal(t, defs.ExtensionStateOff, got.Status.State)
	env.p.mu.Lock()
	require.Nil(t, env.p.run, "the worker is not running")
	env.p.mu.Unlock()

	var st autoUpkeep
	pass := func() { env.api.autoUpkeepPass(ctx, env.clock.Now(), &st) }
	// The first pass finds nothing old enough.
	pass()
	env.clock.Advance(59 * time.Minute)
	pass()
	require.Equal(t, defs.CaseReviewNeeded, env.detail(t, c.ID).Review)
	require.Len(t, env.incidents(t), 1)

	// Thirteen days on it is still waiting; the incident is 93 days
	// old and goes.
	env.clock.Advance(13 * 24 * time.Hour)
	pass()
	require.Empty(t, env.incidents(t), "the old incident was not pruned")
	require.Equal(t, defs.CaseReviewNeeded, env.detail(t, c.ID).Review)

	env.clock.Advance(25 * time.Hour)
	pass()
	d := env.detail(t, c.ID)
	require.Equal(t, defs.CaseReviewExpired, d.Review, "the case was not closed")
	require.Equal(t, defs.CaseStateClosed, d.State)
	require.False(t, env.holdsClip(), "the footage is still held")
	closed := caseAudit(t, c.ID)[auditActionCaseClosed]
	require.Len(t, closed, 1)
	require.Equal(t, "review_expired", closed[0].Attributes["reason"])

	// Within the hour nothing is looked at again.
	late := env.newAutoCase(t, "Vehicle at Driveway", 80)
	_, err = env.api.Store.DB.ExecContext(ctx, `UPDATE cases SET created_at = ? WHERE id = ?`,
		store.FormatTime(env.clock.Now().Add(-15*24*time.Hour)), late.ID)
	require.NoError(t, err)
	env.clock.Advance(30 * time.Minute)
	pass()
	require.Equal(t, defs.CaseReviewNeeded, env.detail(t, late.ID).Review)
	env.clock.Advance(31 * time.Minute)
	pass()
	require.Equal(t, defs.CaseReviewExpired, env.detail(t, late.ID).Review)

	// The loop the recorder runs does the same pass at once and ends
	// with its context.
	third := env.newAutoCase(t, "Person at Back door", 80)
	_, err = env.api.Store.DB.ExecContext(ctx, `UPDATE cases SET created_at = ? WHERE id = ?`,
		store.FormatTime(time.Now().Add(-15*24*time.Hour)), third.ID)
	require.NoError(t, err)
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		env.api.RunAutoUpkeep(runCtx)
	}()
	require.True(t, waitFor(func() bool { return env.detail(t, third.ID).Review == defs.CaseReviewExpired }))
	cancel()
	select {
	case <-done:
	case <-time.After(autoWait):
		require.FailNow(t, "the upkeep loop did not end")
	}
}

// Switching off stops the worker promptly: model calls in flight are
// cancelled and every incident is left saying how it ended.
func TestAutoSwitchingOffStopsEverything(t *testing.T) {
	env := newAutoEnv(t)
	ctx := context.Background()
	env.model.hold = make(chan struct{}) // investigations never answer
	env.model.triage = func(int, string) ai.Turn { return triageReply(90, "person", "Someone forcing the gate.") }
	env.enable(t, nil)

	// Two investigations in flight, a third incident waiting for one
	// of them, and a fourth still being collected.
	env.incidentWith(t, env.cam1, "person")
	env.incidentWith(t, env.cam2, "person")
	require.True(t, waitFor(func() bool { _, _, running, _ := env.model.counts(); return running == 2 }))
	env.incidentWith(t, env.cam3, "person")
	require.True(t, waitFor(func() bool {
		list := env.incidents(t)
		return len(list) == 3 && list[2].Score != nil
	}))
	env.clock.Advance(time.Second)
	collecting := env.event(t, env.cam1, "vehicle")
	env.tick(t)

	started := time.Now()
	off := false
	_, _, err := env.api.Extensions.Update(ctx, autoExtensionID, defs.ExtensionUpdate{Enabled: &off})
	require.NoError(t, err)
	env.waitStopped(t)
	require.Less(t, time.Since(started), 2*time.Second)
	_, _, running, _ := env.model.counts()
	require.Zero(t, running, "a model call was left running")
	env.p.mu.Lock()
	require.Nil(t, env.p.run)
	env.p.mu.Unlock()

	list := env.incidents(t)
	require.Len(t, list, 4)
	for _, in := range list[:2] {
		// The case was already open with its events; it stays, and
		// says the investigation did not finish.
		require.Equal(t, store.AIIncidentCaseOpened, in.State)
		require.Equal(t, "Opened an investigation. The investigation stopped early. It was stopped.", in.Outcome)
		d := env.detail(t, in.CaseID)
		require.Len(t, d.Items, 2)
		require.Equal(t, defs.CaseItemEvent, d.Items[0].Kind)
		require.Equal(t, defs.CaseItemNote, d.Items[1].Kind)
		msgs := env.messages(t, in.CaseID)
		require.Len(t, msgs, 2)
		require.NotEmpty(t, msgs[1].Error)
	}
	require.Equal(t, store.AIIncidentFailed, list[2].State)
	require.Equal(t, autoStoppedOutcome, list[2].Outcome)
	require.Equal(t, 90, *list[2].Score, "the score it got is kept")
	require.Equal(t, store.AIIncidentFailed, list[3].State)
	require.Equal(t, autoStoppedOutcome, list[3].Outcome)
	require.Equal(t, []string{collecting}, list[3].EventIDs)
	require.Len(t, env.autoCases(t), 2)

	// Off means off: the card says so, and nothing listens for events.
	got, err := env.api.Extensions.Get(ctx, autoExtensionID)
	require.NoError(t, err)
	require.Equal(t, defs.ExtensionStateOff, got.Status.State)
	require.NoError(t, env.svc.Insert(ctx, &events.Event{CameraID: env.cam1, TypeID: "person", Source: "onvif"}))
	time.Sleep(20 * time.Millisecond)
	require.Len(t, env.incidents(t), 4)

	// Switched on again a moment later, what the stop cut short is
	// taken up: the incident that had its score gets its investigation
	// and the owner hears of it, and the one that was being collected
	// is triaged. The two that were finished are not run again.
	sent := len(env.outbox(t))
	close(env.model.hold)
	env.enable(t, nil)
	env.tick(t)
	byID := func(id string) *store.AIIncident {
		in, gerr := env.api.Store.AIIncidents.Get(ctx, id)
		require.NoError(t, gerr)
		return in
	}
	require.True(t, waitFor(func() bool {
		return byID(list[2].ID).State == store.AIIncidentCaseOpened && byID(list[3].ID).State == store.AIIncidentCaseOpened
	}), "%s / %s", byID(list[2].ID).Outcome, byID(list[3].ID).Outcome)
	waited := byID(list[2].ID)
	require.Equal(t, "Opened an investigation.", waited.Outcome)
	require.NotEmpty(t, waited.CaseID)
	out := env.outbox(t)
	require.Len(t, out, sent+1)
	require.Equal(t, waited.CaseID, out[len(out)-1].Case.ID)
	// The one that was being collected is on the first camera, so it
	// joins that camera's investigation.
	require.Equal(t, list[0].CaseID, byID(list[3].ID).CaseID)
	require.NotNil(t, byID(list[3].ID).Score)
	for _, in := range list[:2] {
		require.Equal(t, in.Outcome, byID(in.ID).Outcome)
	}
	require.Len(t, env.messages(t, list[1].CaseID), 2, "a finished investigation was run again")
}

// What a stopped recorder left unfinished is taken up again at the
// next start when it is recent, and failed when it is old. The events
// of the last ten minutes that are in no incident are caught up on.
func TestAutoRestartTakesUpRecentLeftoversAndCatchesUp(t *testing.T) {
	env := newAutoEnv(t)
	ctx := context.Background()
	now := env.clock.Now()
	stored := func(id string, ago time.Duration) {
		at := now.Add(-ago).UTC()
		require.NoError(t, env.api.Store.Events.Insert(ctx, &store.Event{
			ID: id, CameraID: env.cam1, TypeID: "person", Source: "onvif", OccurredAt: at, ReceivedAt: at,
			PayloadJSON: `{}`, ExpiresAt: time.Now().Add(time.Hour),
		}))
	}
	stored("ev-old", 20*time.Minute)   // before the catch-up window
	stored("ev-known", 6*time.Minute)  // already in an incident
	stored("ev-scored", 7*time.Minute) // in an incident that had its score
	// Arrived while the recorder was down, more than the quiet period
	// after the last event that is in an incident: a new visit.
	stored("ev-missed", 2*time.Minute)
	ninety := 90
	for _, in := range []*store.AIIncident{
		// A crash left these two as they were.
		{ID: "inc-pending", State: store.AIIncidentPending, EventIDs: []string{"ev-known"}, CameraIDs: []string{env.cam1}},
		{ID: "inc-investigating", State: store.AIIncidentInvestigating},
		// A clean stop marked this one, which was waiting for an
		// investigator with a score of 90 on another camera.
		{
			ID: "inc-scored", State: store.AIIncidentFailed, Outcome: autoStoppedOutcome, Score: &ninety, Category: "person",
			Reason: "Someone forcing the back door.", TriageModel: "claude-opus-5-5",
			EventIDs: []string{"ev-scored"}, CameraIDs: []string{env.cam2},
			StartedAt: now.Add(-7 * time.Minute), EndedAt: now.Add(-7 * time.Minute),
		},
		{ID: "inc-done", State: store.AIIncidentTriaged},
		{ID: "inc-other", State: store.AIIncidentFailed, Outcome: "Triage failed: no answer."},
		// Too old to take up again.
		{ID: "inc-stale", State: store.AIIncidentPending, CreatedAt: now.Add(-30 * time.Minute)},
	} {
		if in.CreatedAt.IsZero() {
			in.CreatedAt = now.Add(-6 * time.Minute)
		}
		require.NoError(t, env.api.Store.AIIncidents.Insert(ctx, in))
	}

	env.enable(t, nil)
	env.tick(t)
	list := env.settled(t, 7)
	byID := map[string]*store.AIIncident{}
	var caught *store.AIIncident
	for _, in := range list {
		byID[in.ID] = in
		if !strings.HasPrefix(in.ID, "inc-") {
			caught = in
		}
	}
	// Taken up again: triaged like any other incident.
	for _, id := range []string{"inc-pending", "inc-investigating"} {
		require.Equal(t, store.AIIncidentTriaged, byID[id].State, byID[id].Outcome)
		require.Equal(t, "Scored 10, below the threshold of 70.", byID[id].Outcome)
	}
	// The one that had its score goes straight to an investigator and
	// the owner is told.
	scored := byID["inc-scored"]
	require.Equal(t, store.AIIncidentCaseOpened, scored.State, scored.Outcome)
	require.Equal(t, "Opened an investigation.", scored.Outcome)
	require.Equal(t, 90, *scored.Score)
	out := env.outbox(t)
	require.Len(t, out, 1)
	require.Equal(t, scored.CaseID, out[0].Case.ID)
	// Left alone: finished, failed for another reason, or too old.
	require.Equal(t, store.AIIncidentTriaged, byID["inc-done"].State)
	require.Equal(t, "Triage failed: no answer.", byID["inc-other"].Outcome)
	require.Equal(t, store.AIIncidentFailed, byID["inc-stale"].State)
	require.Equal(t, autoRestartOutcome, byID["inc-stale"].Outcome)
	require.NotNil(t, caught)
	require.Equal(t, []string{"ev-missed"}, caught.EventIDs, "events of an incident taken up again are not grouped a second time")
	require.Equal(t, store.AIIncidentTriaged, caught.State)
	n, investigated, _, _ := env.model.counts()
	require.Equal(t, 3, n, "the two left by the crash and the missed event are triaged")
	require.Equal(t, 1, investigated)

	// Off and on again: nothing was left unfinished, so nothing is run
	// or caught up twice.
	env.p.stop()
	env.waitStopped(t)
	env.enable(t, map[string]any{"notify": false})
	env.tick(t)
	env.closeWindow(t)
	require.Len(t, env.incidents(t), 7)
	n, investigated, _, _ = env.model.counts()
	require.Equal(t, 3, n)
	require.Equal(t, 1, investigated)
}

// A name put on an event is not a report: the pump hands on nothing
// for a "recognised" message, so nothing is triaged or investigated
// because of it.
func TestAutoPumpDropsRecognitions(t *testing.T) {
	env := newAutoEnv(t)
	bus := make(chan events.Event, 8)
	env.p.subscribe = func() (<-chan events.Event, func()) { return bus, func() {} }
	env.enable(t, nil)
	run := env.run(t)
	send := func(id string, change events.Change) {
		at := env.clock.Now()
		bus <- events.Event{
			ID: id, CameraID: env.cam1, TypeID: "person", Source: "onvif", OccurredAt: at, ReceivedAt: at,
			UpdatedAt: at, LastAt: at, Change: change,
			Recognised: &defs.EventRecognition{Faces: []defs.EventFace{{Match: defs.FaceMatchSure, ProfileID: "p", Name: "Makayla"}}},
		}
	}

	send("ev-recognised", events.Recognised)
	send("ev-recognised-again", events.Recognised)
	// A line of a spoken conversation on an event is news of the same
	// kind: not a report, so not triaged and not counted.
	send("ev-talked", events.Talked)
	send("ev-talked-again", events.Talked)
	send("ev-created", events.Created)
	require.True(t, waitFor(func() bool { return run.receivedEvents.Load() == 1 }), "the new event was not counted")
	env.closeWindow(t)
	list := env.settled(t, 1)
	require.Equal(t, []string{"ev-created"}, list[0].EventIDs, "only the new event became an incident")
	require.EqualValues(t, 1, run.receivedEvents.Load(), "a recognition or a conversation is not counted as a report")
	require.Zero(t, run.droppedEvents.Load())
}
