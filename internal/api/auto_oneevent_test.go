// Tests of auto investigations with one event per occurrence: which
// messages about an event reach the worker, and the score being
// written on the incident's events.
package api //nolint:revive

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/ai"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/detect"
	"github.com/bluenviron/mediamtx/internal/events"
	"github.com/bluenviron/mediamtx/internal/store"
)

func (e *autoEnv) storedEvent(t *testing.T, id string) *events.Event {
	t.Helper()
	ev, err := e.svc.Get(context.Background(), id)
	require.NoError(t, err)
	return ev
}

// A camera reports motion, and a second later local detection says it
// is a person: that is one event, and one incident. The motion started
// nothing; the event is taken when it becomes a person. Further
// reports of it, and the assistant's own score being written on it,
// start nothing more.
func TestAutoUpgradedEventStartsOneIncident(t *testing.T) {
	env := newAutoEnv(t)
	env.enable(t, nil)

	motion := env.event(t, env.cam1, "motion")
	env.tick(t)
	require.Nil(t, env.run(t).group, "plain motion started an incident")

	person := env.eventFrom(t, env.cam1, "person", detect.EventSource)
	require.Equal(t, motion, person, "the person report is the motion event, upgraded")
	env.tick(t)
	require.NotNil(t, env.run(t).group, "the upgraded event started no incident")

	// More reports of the same event: the camera's own person report
	// and more motion.
	require.Equal(t, motion, env.event(t, env.cam1, "person"))
	require.Equal(t, motion, env.event(t, env.cam1, "motion"))
	env.closeWindow(t)
	list := env.settled(t, 1)
	require.Equal(t, []string{motion}, list[0].EventIDs)
	require.Equal(t, []string{"person"}, list[0].EventKinds)
	require.Equal(t, store.AIIncidentTriaged, list[0].State)
	require.Equal(t, 1, env.triaged())

	// The score was written on the event, which put a "judged" message
	// on the bus; and one more report joins. Neither is an incident.
	require.True(t, waitFor(func() bool { return env.storedEvent(t, motion).Assistant != nil }))
	require.Equal(t, motion, env.event(t, env.cam1, "person"))
	env.closeWindow(t)
	env.closeWindow(t)
	require.Len(t, env.settled(t, 1), 1)
	require.Equal(t, 1, env.triaged())

	ev := env.storedEvent(t, motion)
	require.Equal(t, "person", ev.TypeID)
	require.Equal(t, 5, ev.Reports)
}

// The pump hands on a new event and an upgraded one, and nothing else.
func TestAutoPumpDropsRepeatsAndJudgements(t *testing.T) {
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
		}
	}

	send("ev-repeated", events.Repeated)
	send("ev-judged", events.Judged)
	send("ev-upgraded", events.Upgraded)
	require.True(t, waitFor(func() bool { return run.receivedEvents.Load() == 2 }), "a report was not counted")
	env.closeWindow(t)
	list := env.settled(t, 1)
	require.Equal(t, []string{"ev-upgraded"}, list[0].EventIDs)

	env.clock.Advance(15 * time.Minute)
	send("ev-created", events.Created)
	require.True(t, waitFor(func() bool { return run.receivedEvents.Load() == 3 }))
	env.closeWindow(t)
	list = env.settled(t, 2)
	require.Equal(t, []string{"ev-created"}, list[1].EventIDs)
	require.Zero(t, run.droppedEvents.Load())
}

// An event counts from when the recorder received it; an upgraded one
// from when it became what it is, and one that a report just joined
// from that report.
func TestAutoEventAt(t *testing.T) {
	occurred := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	received := occurred.Add(2 * time.Second)
	updated := occurred.Add(20 * time.Second)
	last := occurred.Add(90 * time.Second)
	ev := events.Event{OccurredAt: occurred, ReceivedAt: received, UpdatedAt: updated, LastAt: last}

	require.Equal(t, received, autoEventAt(&ev))
	ev.Change = events.Upgraded
	require.Equal(t, updated, autoEventAt(&ev))
	ev.Change = events.Repeated
	require.Equal(t, last, autoEventAt(&ev))
	ev.Change = events.Judged
	require.Equal(t, received, autoEventAt(&ev))

	// Without the newer time, the older rule.
	require.Equal(t, received, autoEventAt(&events.Event{OccurredAt: occurred, ReceivedAt: received, Change: events.Upgraded}))
	require.Equal(t, occurred, autoEventAt(&events.Event{OccurredAt: occurred}))
}

// Triage writes its score on every event of the incident. An event the
// assistant already judged for a notification keeps that judgement,
// which is about that one event, and gains the score as a step.
func TestAutoTriageScoreIsWrittenOnTheIncidentsEvents(t *testing.T) {
	env := newAutoEnv(t)
	ctx := context.Background()
	env.model.triage = func(int, string) ai.Turn { return triageReply(30, "person", "A resident and their car.") }
	env.enable(t, nil)

	first := env.event(t, env.cam1, "person")
	_, err := env.svc.Judge(ctx, first, events.Judgement{
		Task: defs.EventTaskNotification, Model: "claude-opus-5-5", Title: "Person in the drive",
		Summary: "A person walks up the drive.", Urgency: "normal",
	})
	require.NoError(t, err)
	second := env.event(t, env.cam2, "vehicle")
	bus, unsub := env.svc.Subscribe()
	defer unsub()
	env.closeWindow(t)
	in := env.settled(t, 1)[0]
	require.Equal(t, store.AIIncidentTriaged, in.State, in.Outcome)
	require.ElementsMatch(t, []string{first, second}, in.EventIDs)

	var a, b *events.Event
	require.True(t, waitFor(func() bool {
		a, b = env.storedEvent(t, first), env.storedEvent(t, second)
		return len(assistantSteps(a.Steps)) == 2 && b.Assistant != nil
	}), "the score was not written on the events")

	// The first keeps what was said about it, and has both steps.
	require.Equal(t, defs.EventTaskNotification, a.Assistant.Task)
	require.Equal(t, "Person in the drive", a.Assistant.Title)
	require.Equal(t, "A person walks up the drive.", a.Assistant.Summary)
	require.Nil(t, a.Assistant.Score)
	steps := assistantSteps(a.Steps)
	require.Equal(t, defs.EventTaskNotification, steps[0].Said)
	require.Equal(t, defs.EventTaskTriage, steps[1].Said)
	require.Equal(t, "Scored 30 of 100. A resident and their car.", steps[1].Text)
	require.Equal(t, "claude-opus-5-5", steps[1].Model)

	// The second had none: the score is its judgement.
	require.Equal(t, defs.EventTaskTriage, b.Assistant.Task)
	require.Equal(t, "A resident and their car.", b.Assistant.Summary)
	require.NotNil(t, b.Assistant.Score)
	require.Equal(t, 30, *b.Assistant.Score)
	require.Equal(t, "person", b.Assistant.Category)
	require.Equal(t, "claude-opus-5-5", b.Assistant.Model)
	require.Empty(t, b.Assistant.Title)
	steps = assistantSteps(b.Steps)
	require.Len(t, steps, 1)
	require.Equal(t, defs.EventTaskTriage, steps[0].Said)

	judged := judgedOn(bus)
	require.Len(t, judged, 2)
	// Writing the score started nothing.
	env.closeWindow(t)
	require.Len(t, env.settled(t, 1), 1)
	require.Equal(t, 1, env.triaged())
}

// When the score cannot be written on an event, triage is unaffected:
// the incident has its score and what follows from it happens.
func TestAutoFailingJudgeDoesNotStopTriage(t *testing.T) {
	env := newAutoEnv(t)
	var asked []string
	env.p.judge = func(_ context.Context, id string, j events.Judgement) (*events.Event, error) {
		asked = append(asked, id+" "+j.Task)
		return nil, errors.New("the database is locked")
	}
	env.model.triage = func(int, string) ai.Turn { return triageReply(90, "person", "Someone at the window.") }
	env.enable(t, nil)

	id := env.incidentWith(t, env.cam1, "person")
	in := env.settled(t, 1)[0]
	require.Equal(t, store.AIIncidentCaseOpened, in.State, in.Outcome)
	require.NotNil(t, in.Score)
	require.Equal(t, 90, *in.Score)
	require.Equal(t, []string{id + " triage"}, asked)
	require.Nil(t, env.storedEvent(t, id).Assistant)
	require.Len(t, env.autoCases(t), 1)
}
