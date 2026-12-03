// Tests of what reaches triage at all: only events that report more
// than motion, and one incident for a camera that keeps reporting the
// same kind of thing. Such reports are one event (the events service
// joins them), so the worker hears of the event once.
package api //nolint:revive

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/ai"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/elevate"
	"github.com/bluenviron/mediamtx/internal/store"
)

// triaged is how many triage calls the model has had.
func (e *autoEnv) triaged() int {
	n, _, _, _ := e.model.counts()
	return n
}

// Plain motion, a camera going offline and anything the assistant made
// itself make no incident and no call to a model.
func TestAutoNothingButMoreThanMotionStartsAnIncident(t *testing.T) {
	env := newAutoEnv(t)
	env.enable(t, nil)

	for i := 0; i < 50; i++ {
		env.event(t, env.cam1, "motion")
	}
	env.eventFrom(t, env.cam1, "motion", "detect")
	env.eventFrom(t, env.cam2, "camera_offline", "recorder")
	env.eventFrom(t, env.cam2, "camera_online", "recorder")
	env.eventFrom(t, env.cam1, "talk", store.EventSourceAI)
	env.eventFrom(t, env.cam1, "person", store.EventSourceAI)
	env.event(t, env.cam1, "animal")
	env.tick(t)
	require.Nil(t, env.run(t).group, "an incident is being collected")
	env.closeWindow(t)
	env.closeWindow(t)
	require.Empty(t, env.incidents(t))
	require.Zero(t, env.triaged())

	// The same camera reporting a person is an incident as before: the
	// motion did not start an occurrence that swallows it.
	person := env.incidentWith(t, env.cam1, "person")
	list := env.settled(t, 1)
	require.Equal(t, []string{person}, list[0].EventIDs)
	require.Equal(t, 1, env.triaged())
}

// A person who stays at one camera and sets it off at 0, 60, 150 and
// 240 seconds is one incident and one triage call. A new visit after
// the quiet period is a second.
func TestAutoRepeatsOfOneOccurrenceAreTriagedOnce(t *testing.T) {
	env := newAutoEnv(t)
	env.enable(t, nil)

	first := env.event(t, env.cam1, "person") // 0 s: leads
	env.clock.Advance(60 * time.Second)
	second := env.event(t, env.cam1, "person") // 60 s: another report of the same event
	require.Equal(t, first, second)
	env.clock.Advance(61 * time.Second)
	env.tick(t) // 121 s: the window is over
	list := env.settled(t, 1)
	require.Equal(t, []string{first}, list[0].EventIDs)

	env.clock.Advance(29 * time.Second)
	env.event(t, env.cam1, "person") // 150 s: a repeat with no incident open
	env.tick(t)
	require.Nil(t, env.run(t).group, "a repeat started an incident")
	env.clock.Advance(90 * time.Second)
	env.event(t, env.cam1, "person") // 240 s: still within the quiet period of the last
	env.closeWindow(t)               // 361 s
	require.Len(t, env.settled(t, 1), 1)
	require.Equal(t, 1, env.triaged())
	// The four reports are one event in the events table.
	rows, _, err := env.api.Store.Events.List(context.Background(), store.ListEventsFilter{CameraIDs: []string{env.cam1}, Limit: 10})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, 4, rows[0].Reports)

	// One second short of the quiet period after the last event (240 s)
	// it is still the same occurrence; that event moves the end on.
	env.clock.Advance(elevate.Quiet - 121*time.Second - time.Second) // 419 s
	env.incidentWith(t, env.cam1, "person")                          // closes at 540 s
	require.Len(t, env.settled(t, 1), 1)

	// A new visit: the quiet period after the last event (419 s) is over.
	env.clock.Advance(elevate.Quiet - 121*time.Second) // 599 s
	visit := env.incidentWith(t, env.cam1, "person")
	list = env.settled(t, 2)
	require.Equal(t, []string{visit}, list[1].EventIDs)
	require.Equal(t, 2, env.triaged())
}

// A camera that never stops is looked at again once the longest an
// occurrence may last has passed since its first event.
func TestAutoOccurrenceEndsAtTheCap(t *testing.T) {
	env := newAutoEnv(t)
	env.enable(t, nil)

	var ids []string
	minutes := int(elevate.Longest / time.Minute)
	for i := 0; i <= minutes; i++ {
		ids = append(ids, env.event(t, env.cam1, "vehicle"))
		env.tick(t)
		if i < minutes {
			require.Len(t, env.incidents(t), min(i/2, 1), "after minute %d", i)
			env.clock.Advance(time.Minute)
		}
	}
	// The report at the cap is a new event, a new occurrence and a new
	// incident; every report before it was the first event.
	require.NotNil(t, env.run(t).group)
	env.closeWindow(t)
	list := env.settled(t, 2)
	for _, id := range ids[:minutes] {
		require.Equal(t, ids[0], id)
	}
	require.NotEqual(t, ids[0], ids[minutes])
	require.Equal(t, []string{ids[0]}, list[0].EventIDs)
	require.Equal(t, []string{ids[minutes]}, list[1].EventIDs)
	require.Equal(t, 2, env.triaged())
}

// A doorbell press is never a repeat: someone pressed it and is
// waiting. It starts an incident of its own when none is being
// collected and joins one that is, during a person occurrence on the
// same camera and after an earlier press alike.
func TestAutoDoorbellPressIsNeverARepeat(t *testing.T) {
	env := newAutoEnv(t)
	env.enable(t, nil)

	person := env.incidentWith(t, env.cam1, "person") // 0 s, closed at 121 s
	require.Len(t, env.settled(t, 1), 1)

	// No incident is open and the person occurrence is still going on.
	bell := env.event(t, env.cam1, "doorbell")
	env.tick(t)
	require.NotNil(t, env.run(t).group, "the press started no incident")
	env.clock.Advance(10 * time.Second)
	repeat := env.event(t, env.cam1, "person") // another report of the person event: nothing new
	require.Equal(t, person, repeat)
	bell2 := env.event(t, env.cam1, "doorbell")
	env.closeWindow(t)
	list := env.settled(t, 2)
	require.Equal(t, []string{person}, list[0].EventIDs)
	require.ElementsMatch(t, []string{bell, bell2}, list[1].EventIDs)

	// A press right after two others starts the next incident.
	bell3 := env.incidentWith(t, env.cam1, "doorbell")
	list = env.settled(t, 3)
	require.Equal(t, []string{bell3}, list[2].EventIDs)

	// And a press joins an incident a person opened.
	opened := env.event(t, env.cam2, "person")
	bell4 := env.event(t, env.cam2, "doorbell")
	env.closeWindow(t)
	list = env.settled(t, 4)
	require.ElementsMatch(t, []string{opened, bell4}, list[3].EventIDs)
	require.Equal(t, 4, env.triaged())
}

// An occurrence belongs to one camera: the same kind of event on
// another camera leads there. A further report on the first camera is
// still its first event, and starts nothing.
func TestAutoOccurrenceIsPerCamera(t *testing.T) {
	env := newAutoEnv(t)
	env.enable(t, nil)

	first := env.incidentWith(t, env.cam1, "person") // 0 s, closed at 121 s
	require.Len(t, env.settled(t, 1), 1)

	other := env.event(t, env.cam2, "person") // 121 s: not a repeat
	env.clock.Advance(10 * time.Second)
	repeat := env.event(t, env.cam1, "person") // 131 s: the first camera's event again
	require.Equal(t, first, repeat)
	env.closeWindow(t) // 252 s
	list := env.settled(t, 2)
	require.Equal(t, []string{other}, list[1].EventIDs)
	require.Equal(t, []string{env.cam2}, list[1].CameraIDs)

	// Both cameras again, each within the quiet period of its last
	// event: nothing new. Another kind on the first camera leads.
	env.event(t, env.cam1, "person")
	env.event(t, env.cam2, "person")
	env.tick(t)
	require.Nil(t, env.run(t).group)
	vehicle := env.incidentWith(t, env.cam1, "vehicle")
	list = env.settled(t, 3)
	require.Equal(t, []string{vehicle}, list[2].EventIDs)
	require.Equal(t, 3, env.triaged())
}

// After a restart an event that is already in a stored incident still
// counts toward its occurrence, so the repeats that followed it, while
// the recorder was down or after, are not triaged as something new.
func TestAutoStoredEventPrimesItsOccurrenceAfterARestart(t *testing.T) {
	env := newAutoEnv(t)
	ctx := context.Background()
	now := env.clock.Now()
	stored := func(id, camera string, ago time.Duration) {
		at := now.Add(-ago).UTC()
		require.NoError(t, env.api.Store.Events.Insert(ctx, &store.Event{
			ID: id, CameraID: camera, TypeID: "person", Source: "onvif", OccurredAt: at, ReceivedAt: at,
			PayloadJSON: `{}`, ExpiresAt: time.Now().Add(time.Hour),
		}))
	}
	stored("ev-known", env.cam1, 60*time.Second)  // in an incident that was triaged
	stored("ev-repeat", env.cam1, 40*time.Second) // arrived while the recorder was down
	stored("ev-other", env.cam2, 30*time.Second)  // another camera: a visit nobody looked at
	require.NoError(t, env.api.Store.AIIncidents.Insert(ctx, &store.AIIncident{
		ID: "inc-known", State: store.AIIncidentTriaged, EventIDs: []string{"ev-known"}, CameraIDs: []string{env.cam1},
		CreatedAt: now.Add(-50 * time.Second),
	}))

	env.enable(t, nil)
	env.tick(t)
	// Live, half a minute on: still the occurrence of the stored event.
	env.clock.Advance(30 * time.Second)
	env.event(t, env.cam1, "person")
	env.closeWindow(t)
	list := env.settled(t, 2)
	var caught *store.AIIncident
	for _, in := range list {
		if in.ID != "inc-known" {
			caught = in
		}
	}
	require.NotNil(t, caught)
	// The live report joined an event that was already there, so it is
	// nothing new; the one that arrived while the recorder was down,
	// with no incident open, is in no incident either.
	require.Equal(t, []string{"ev-other"}, caught.EventIDs)
	require.Equal(t, 1, env.triaged())

	// With that incident closed, one more on the first camera starts
	// nothing either.
	env.event(t, env.cam1, "person")
	env.closeWindow(t)
	require.Len(t, env.settled(t, 2), 2)
	require.Equal(t, 1, env.triaged())
}

// "A camera went offline" in the audit analysis comes from nothing but
// camera-offline events, which are never put to the assistant unasked:
// it makes no incident. The other anomalies still do.
func TestAutoCameraOfflineAnomalyIsNotTriaged(t *testing.T) {
	env := newAutoEnv(t)
	ctx := context.Background()
	env.enable(t, nil)
	env.tick(t) // the start-up check

	now := env.clock.Now()
	for i := 0; i < 3; i++ {
		env.eventFrom(t, env.cam1, "camera_offline", "recorder")
	}
	for i := 0; i < 5; i++ {
		env.api.emitAudit(defs.AuditLogEntryInput{
			OccurredAt: now.Add(time.Duration(i+1) * time.Second), ActorKind: defs.AuditActorKindLocalUser, ActorID: "ethan",
			Action: "auth.login", Outcome: defs.AuditOutcomeFailure, SourceIP: "198.51.100.7",
		})
	}
	env.clock.Advance(autoAnomalyEvery)
	// The analysis a person reads still has both.
	found, err := env.api.auditAnomalies(ctx, now.Add(-time.Minute), env.clock.Now())
	require.NoError(t, err)
	kinds := map[defs.AuditAnomalyKind]int{}
	for _, item := range found.Items {
		kinds[item.Kind]++
	}
	require.Equal(t, 1, kinds[defs.AuditAnomalyCameraOffline], "%v", kinds)
	require.Len(t, found.Items, 2, "%v", kinds)

	env.tick(t)
	list := env.settled(t, 1)
	require.Equal(t, store.AIIncidentKindAudit, list[0].Kind)
	require.Contains(t, list[0].AnomalyJSON, `"failure_burst"`)
	require.NotContains(t, list[0].AnomalyJSON, "camera_offline")
	require.Equal(t, 1, env.triaged())

	// Checked again by hand over the same stretch: still only the one.
	env.run(t).checkAnomalies(now.Add(-time.Minute), env.clock.Now())
	env.tick(t)
	require.Len(t, env.settled(t, 1), 1)
	require.Equal(t, 1, env.triaged())
}

// storedPerson puts a person event that arrived `ago` before now in the
// events table without publishing it.
func (e *autoEnv) storedPerson(t *testing.T, id, camera string, ago time.Duration) {
	t.Helper()
	at := e.clock.Now().Add(-ago).UTC()
	require.NoError(t, e.api.Store.Events.Insert(context.Background(), &store.Event{
		ID: id, CameraID: camera, TypeID: "person", Source: "onvif", OccurredAt: at, ReceivedAt: at,
		PayloadJSON: `{}`, ExpiresAt: time.Now().Add(time.Hour),
	}))
}

// A camera reports a person every minute. The leader of twelve minutes
// ago is in an incident, the repeats after it were debounced, and the
// event at the cap two minutes ago is in a second incident. After a
// restart the debounced repeats are still repeats, although their
// leader is older than the catch-up window: no incident is made of
// them, and the next live event is a repeat of the second incident.
func TestAutoCatchUpKnowsOccurrencesOlderThanItsWindow(t *testing.T) {
	env := newAutoEnv(t)
	ctx := context.Background()
	now := env.clock.Now()
	for m := 12; m >= 1; m-- {
		env.storedPerson(t, fmt.Sprintf("ev-%02d", m), env.cam1, time.Duration(m)*time.Minute)
	}
	score := 2
	require.NoError(t, env.api.Store.AIIncidents.Insert(ctx, &store.AIIncident{
		ID: "inc-old", State: store.AIIncidentTriaged, Score: &score, EventIDs: []string{"ev-12", "ev-11"},
		CameraIDs: []string{env.cam1}, CreatedAt: now.Add(-10 * time.Minute),
	}))
	require.NoError(t, env.api.Store.AIIncidents.Insert(ctx, &store.AIIncident{
		ID: "inc-new", State: store.AIIncidentTriaged, Score: &score, EventIDs: []string{"ev-02", "ev-01"},
		CameraIDs: []string{env.cam1}, CreatedAt: now,
	}))

	env.enable(t, nil)
	env.tick(t)
	require.Nil(t, env.run(t).group, "debounced repeats from before the restart started an incident")
	env.event(t, env.cam1, "person") // live: a repeat of the occurrence that began two minutes ago
	env.tick(t)
	require.Nil(t, env.run(t).group, "the live repeat started an incident")
	env.closeWindow(t)
	require.Len(t, env.settled(t, 2), 2)
	require.Zero(t, env.triaged())
}

// A stored incident that ended without a score primes no occurrence:
// the assistant gave no answer about it, so the camera's next event
// after a restart is looked at.
func TestAutoUnscoredIncidentPrimesNoOccurrence(t *testing.T) {
	env := newAutoEnv(t)
	env.storedPerson(t, "ev-failed", env.cam1, time.Minute)
	require.NoError(t, env.api.Store.AIIncidents.Insert(context.Background(), &store.AIIncident{
		ID: "inc-failed", State: store.AIIncidentFailed, Outcome: "Triage failed: the provider did not answer.",
		EventIDs: []string{"ev-failed"}, CameraIDs: []string{env.cam1}, CreatedAt: env.clock.Now().Add(-30 * time.Second),
	}))

	env.enable(t, nil)
	env.tick(t)
	require.Nil(t, env.run(t).group, "the event of the failed incident was taken up again")
	// The camera's next report joins that same event (it is one
	// occurrence), and this time it is asked about.
	next := env.incidentWith(t, env.cam1, "person")
	require.Equal(t, "ev-failed", next)
	list := env.settled(t, 2)
	require.Equal(t, []string{next}, list[1].EventIDs)
	require.Equal(t, 1, env.triaged())
}

// When the triage call for an occurrence's first incident fails, the
// occurrence is forgotten: the camera's next report, which joins the
// same event, starts a new incident and a new call instead of passing
// as a repeat.
func TestAutoFailedTriageDoesNotSilenceTheCamera(t *testing.T) {
	env := newAutoEnv(t)
	env.model.triage = func(n int, _ string) ai.Turn {
		if n == 0 {
			return ai.Turn{Text: "I cannot say."}
		}
		return triageReply(2, "person", "Someone at the door.")
	}
	env.enable(t, nil)

	first := env.incidentWith(t, env.cam1, "person")
	list := env.settled(t, 1)
	require.Equal(t, store.AIIncidentFailed, list[0].State)
	require.Nil(t, list[0].Score)
	require.Equal(t, []string{first}, list[0].EventIDs)

	// Ten seconds after the window: well inside the quiet period.
	env.clock.Advance(10 * time.Second)
	second := env.incidentWith(t, env.cam1, "person")
	require.Equal(t, first, second, "the second report is the same event")
	list = env.settled(t, 2)
	require.Equal(t, []string{second}, list[1].EventIDs)
	require.Equal(t, store.AIIncidentTriaged, list[1].State)
	require.Equal(t, 2, env.triaged())

	// That one was scored, so what follows it is a repeat again.
	env.clock.Advance(10 * time.Second)
	env.event(t, env.cam1, "person")
	env.closeWindow(t)
	require.Len(t, env.settled(t, 2), 2)
	require.Equal(t, 2, env.triaged())
}

// When an incident cannot be stored nobody looks at it, so the
// occurrence its event started is forgotten and the next event leads.
func TestAutoUnstoredIncidentDoesNotSilenceTheCamera(t *testing.T) {
	env := newAutoEnv(t)
	ctx := context.Background()
	env.enable(t, nil)

	_, err := env.api.Store.DB.ExecContext(ctx, `CREATE TRIGGER refuse_incidents BEFORE INSERT ON ai_incidents
		BEGIN SELECT RAISE(ABORT, 'refused for the test'); END`)
	require.NoError(t, err)
	env.incidentWith(t, env.cam1, "person")
	require.Nil(t, env.run(t).group)
	require.Empty(t, env.incidents(t))
	_, err = env.api.Store.DB.ExecContext(ctx, `DROP TRIGGER refuse_incidents`)
	require.NoError(t, err)

	env.clock.Advance(10 * time.Second)
	next := env.incidentWith(t, env.cam1, "person")
	list := env.settled(t, 1)
	require.Equal(t, []string{next}, list[0].EventIDs)
	require.Equal(t, 1, env.triaged())
}

// An incident dropped from a full triage queue was never put to the
// assistant: the occurrence its event leads is forgotten.
func TestAutoDroppedIncidentForgetsItsOccurrence(t *testing.T) {
	env := newAutoEnv(t)
	ctx := context.Background()
	env.model.triageHold = make(chan struct{})
	defer close(env.model.triageHold)
	env.enable(t, nil)
	run := env.run(t)
	at := env.clock.Now()
	add := func(eventID string) {
		in := &store.AIIncident{ID: uuid.NewString(), EventIDs: []string{eventID}, CreatedAt: at}
		require.NoError(t, env.api.Store.AIIncidents.Insert(ctx, in))
		run.debounce.Start(env.cam1, "ev-kind-"+eventID, eventID, at)
		run.queueForTriage(in)
	}
	// The first is taken by the triager, whose model does not answer.
	add("busy")
	require.True(t, waitFor(func() bool { return env.triaged() == 1 }))
	add("oldest")
	for i := 1; i < autoTriageQueueMax; i++ {
		add(fmt.Sprintf("waiting-%d", i))
	}
	_, ok := run.debounce.Repeat(env.cam1, "ev-kind-oldest", at.Add(time.Second))
	require.True(t, ok, "an incident still waiting lost its occurrence")
	add("newest") // pushes "oldest" out

	_, ok = run.debounce.Repeat(env.cam1, "ev-kind-oldest", at.Add(2*time.Second))
	require.False(t, ok, "the dropped incident's occurrence is still remembered")
	_, ok = run.debounce.Repeat(env.cam1, "ev-kind-waiting-1", at.Add(2*time.Second))
	require.True(t, ok)
	_, ok = run.debounce.Repeat(env.cam1, "ev-kind-newest", at.Add(2*time.Second))
	require.True(t, ok)
}
