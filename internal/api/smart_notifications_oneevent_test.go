// Tests of smart notifications with one event per occurrence: what the
// assistant decided is written on the event, the picture local
// detection kept is the one it is shown, and it is told what the thing
// was and who reported it. The model is a scripted stand-in.
package api //nolint:revive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/ai"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/detect"
	"github.com/bluenviron/mediamtx/internal/events"
	"github.com/bluenviron/mediamtx/internal/frames"
	"github.com/bluenviron/mediamtx/internal/notifications"
	"github.com/bluenviron/mediamtx/internal/store"
)

// storedEvent reads an event as the events service gives it.
func (e *smartEnv) storedEvent(t *testing.T, id string) *events.Event {
	t.Helper()
	ev, err := e.svc.Get(context.Background(), id)
	require.NoError(t, err)
	return ev
}

// assistantSteps are the steps of a trail that the assistant wrote.
func assistantSteps(steps []defs.EventStep) []defs.EventStep {
	var out []defs.EventStep
	for _, s := range steps {
		if s.By == defs.EventByAssistant {
			out = append(out, s)
		}
	}
	return out
}

// judgedOn drains a bus subscription and returns the "judged" messages.
func judgedOn(bus <-chan events.Event) []events.Event {
	var out []events.Event
	for {
		select {
		case ev := <-bus:
			if ev.Change == events.Judged {
				out = append(out, ev)
			}
		default:
			return out
		}
	}
}

// A decision the model made ends with its title, summary and urgency on
// the event, a step in the event's trail, and a "judged" message on
// the bus. The notification goes out as before.
func TestSmartDecisionIsStoredOnTheEvent(t *testing.T) {
	env := newSmartEnv(t)
	env.enable(t)
	bus, unsub := env.svc.Subscribe()
	defer unsub()

	id := env.publish(t, env.cam1, "person")
	d := env.decision(t, id)
	require.Equal(t, store.SmartActionSendNow, d.Action)
	env.waitDeliveries(t, 1)

	var ev *events.Event
	require.True(t, waitFor(func() bool { ev = env.storedEvent(t, id); return ev.Assistant != nil }),
		"the decision was not written on the event")
	require.Equal(t, defs.EventTaskNotification, ev.Assistant.Task)
	require.Equal(t, "Person in the drive", ev.Assistant.Title)
	require.Equal(t, "Summary: Person in the drive", ev.Assistant.Summary)
	require.Equal(t, "normal", ev.Assistant.Urgency)
	require.Equal(t, "claude-opus-5-5", ev.Assistant.Model)
	require.Nil(t, ev.Assistant.Score)
	require.False(t, ev.Assistant.At.IsZero())

	// The trail: the camera's report, then the assistant.
	require.Len(t, ev.Steps, 2)
	require.Equal(t, defs.EventByCamera, ev.Steps[0].By)
	require.Equal(t, "person", ev.Steps[0].Said)
	step := ev.Steps[1]
	require.Equal(t, defs.EventByAssistant, step.By)
	require.Equal(t, defs.EventTaskNotification, step.Said)
	require.Equal(t, "Person in the drive", step.Title)
	require.Equal(t, "Summary: Person in the drive", step.Text)
	require.Equal(t, "normal", step.Urgency)
	require.Equal(t, "claude-opus-5-5", step.Model)
	// The event is otherwise what it was.
	require.Equal(t, "person", ev.TypeID)
	require.Equal(t, "onvif", ev.Source)

	var judged []events.Event
	require.True(t, waitFor(func() bool { judged = append(judged, judgedOn(bus)...); return len(judged) > 0 }))
	require.Len(t, judged, 1)
	require.Equal(t, id, judged[0].ID)
	require.NotNil(t, judged[0].Assistant)
	require.Equal(t, "Person in the drive", judged[0].Assistant.Title)

	// Writing it sent nothing more and asked the model nothing more.
	env.noMoreDeliveries(t, 1)
	require.Equal(t, 1, env.calls())
}

// A decision not to send has no title or summary: the reason is what
// is written on the event.
func TestSmartSuppressedDecisionStoresItsReason(t *testing.T) {
	env := newSmartEnv(t)
	env.model.decide = func(int, string) (ai.Turn, error) {
		b, _ := json.Marshal(map[string]any{
			"action": "suppress", "urgency": "low", "title": "", "summary": "",
			"reason": "The neighbour's cat on the wall.", "group_id": "",
		})
		return ai.Turn{Text: string(b), Stop: ai.StopEnd}, nil
	}
	env.enable(t)
	id := env.publish(t, env.cam1, "animal")
	require.Equal(t, store.SmartActionSuppress, env.decision(t, id).Action)

	var ev *events.Event
	require.True(t, waitFor(func() bool { ev = env.storedEvent(t, id); return ev.Assistant != nil }))
	require.Empty(t, ev.Assistant.Title)
	require.Equal(t, "The neighbour's cat on the wall.", ev.Assistant.Summary)
	require.Equal(t, "low", ev.Assistant.Urgency)
	env.noMoreDeliveries(t, 0)
}

// Nothing is written on an event the model did not decide about: one
// that went out as usual because the assistant is off or failed, and a
// repeat that only followed an earlier decision.
func TestSmartPassAndRepeatWriteNothingOnTheEvent(t *testing.T) {
	env := newSmartEnv(t)
	env.enable(t)
	bus, unsub := env.svc.Subscribe()
	defer unsub()

	// The model fails: the notification goes out as usual.
	env.model.set(func(m *smartModel) {
		m.decide = func(int, string) (ai.Turn, error) { return ai.Turn{}, errors.New("the provider is down") }
	})
	failed := env.heldEvent(t, env.cam1, "vehicle", notifications.SmartMaxWait)
	d := env.offer(t, failed)
	require.Equal(t, store.SmartActionPassed, d.Action)
	env.waitDeliveries(t, 1)

	// The assistant is switched off before the worker notices.
	env.model.set(func(m *smartModel) {
		m.decide = func(int, string) (ai.Turn, error) {
			return decisionReply("send_now", "normal", "Person in the drive", "A person is there.", ""), nil
		}
	})
	env.setEnabled(t, aiExtensionID, false)
	off := env.heldEvent(t, env.cam2, "vehicle", notifications.SmartMaxWait)
	require.Equal(t, store.SmartActionPassed, env.offer(t, off).Action)
	env.waitDeliveries(t, 2)
	env.setEnabled(t, aiExtensionID, true)

	// A decision, then a repeat that follows it without the model.
	lead := env.heldEvent(t, env.cam1, "person", notifications.SmartMaxWait)
	require.Equal(t, store.SmartActionSendNow, env.offer(t, lead).Action)
	env.waitDeliveries(t, 3)
	calls := env.calls()
	repeat := env.heldEvent(t, env.cam1, "person", notifications.SmartMaxWait)
	dr := env.offer(t, repeat)
	require.Equal(t, store.SmartActionGroup, dr.Action)
	require.Empty(t, dr.Model)
	require.Equal(t, calls, env.calls(), "the repeat was put to the model")

	require.True(t, waitFor(func() bool { return env.storedEvent(t, lead.Event.ID).Assistant != nil }))
	for name, id := range map[string]string{"failed": failed.Event.ID, "off": off.Event.ID, "repeat": repeat.Event.ID} {
		ev := env.storedEvent(t, id)
		require.Nil(t, ev.Assistant, name)
		require.Empty(t, assistantSteps(ev.Steps), name)
	}
	time.Sleep(50 * time.Millisecond)
	judged := judgedOn(bus)
	require.Len(t, judged, 1)
	require.Equal(t, lead.Event.ID, judged[0].ID)
}

// When the judgement cannot be written on the event, the notification
// is sent all the same and the decision is in the log.
func TestSmartFailingJudgeDoesNotStopTheNotification(t *testing.T) {
	env := newSmartEnv(t)
	var asked []events.Judgement
	env.w.judge = func(_ context.Context, _ string, j events.Judgement) (*events.Event, error) {
		asked = append(asked, j)
		return nil, errors.New("the database is locked")
	}
	env.enable(t)

	id := env.publish(t, env.cam1, "person")
	d := env.decision(t, id)
	require.Equal(t, store.SmartActionSendNow, d.Action)
	require.Equal(t, "Person in the drive", d.Title)
	got := env.waitDeliveries(t, 1)
	require.Equal(t, "Person in the drive", smartPayloadOf(t, got[0]).Notification.Title)
	require.Equal(t, []string{"merged"}, env.rowStates(t, id))

	require.Len(t, asked, 1)
	require.Equal(t, events.Judgement{
		Task: defs.EventTaskNotification, Model: "claude-opus-5-5", Title: "Person in the drive",
		Summary: "Summary: Person in the drive", Urgency: "normal",
	}, asked[0])
	require.Nil(t, env.storedEvent(t, id).Assistant)
}

// picture writes a JPEG of the given size and stores it as a snapshot
// of the event, of the given kind.
func (e *smartEnv) picture(t *testing.T, eventID, kind string, w, h int) {
	t.Helper()
	require.NoError(t, e.api.Store.EventSnapshots.Insert(context.Background(), e.pictureRow(t, eventID, kind, w, h)))
}

func (e *smartEnv) pictureRow(t *testing.T, eventID, kind string, w, h int) *store.EventSnapshot {
	t.Helper()
	jpg, err := frames.JPEG(image.NewRGBA(image.Rect(0, 0, w, h)), 0)
	require.NoError(t, err)
	pic := filepath.Join(t.TempDir(), eventID+"-"+kind+".jpg")
	require.NoError(t, os.WriteFile(pic, jpg, 0o600))
	return &store.EventSnapshot{EventID: eventID, Kind: kind, Width: w, Height: h, Path: pic, SizeBytes: int64(len(jpg))}
}

func pictureWidth(t *testing.T, jpg []byte) int {
	t.Helper()
	cfg, _, err := image.DecodeConfig(bytes.NewReader(jpg))
	require.NoError(t, err)
	return cfg.Width
}

// withTrail gives a held event the trail of one local detection also
// reported into, in the store and on the message.
func (e *smartEnv) withTrail(t *testing.T, ev *notifications.SmartEvent, label string) {
	t.Helper()
	box := [4]float64{0.1, 0.2, 0.3, 0.4}
	steps := []defs.EventStep{
		{At: ev.Event.ReceivedAt, By: defs.EventByCamera, Source: "onvif", Said: "motion"},
		{At: ev.Event.ReceivedAt, By: defs.EventByLocalDetection, Said: ev.Event.TypeID, Label: label, Score: 0.87, TrackID: "t1", Box: &box, Model: "yolo26n"},
	}
	raw, err := json.Marshal(steps)
	require.NoError(t, err)
	_, err = e.api.Store.DB.ExecContext(context.Background(),
		`UPDATE events SET steps_json = ?, label = ? WHERE id = ?`, string(raw), label, ev.Event.ID)
	require.NoError(t, err)
	ev.Event.Steps, ev.Event.Label = steps, label
}

// The assistant is shown the picture local detection kept, the one with
// the thing in it. That picture is stored a moment after the event is
// published, so for an event local detection reported into the worker
// waits for it; it falls back to the camera's picture only when it has
// not come by the end of the wait, and never waits for an event local
// detection had no part in.
func TestSmartSnapshotWaitsForTheBestPicture(t *testing.T) {
	env := newSmartEnv(t)
	env.w.snapshotWait = 800 * time.Millisecond
	env.enable(t)
	ctx := context.Background()
	shown := func(n int) int {
		t.Helper()
		env.model.mu.Lock()
		defer env.model.mu.Unlock()
		require.Len(t, env.model.images[n], 1)
		return pictureWidth(t, env.model.images[n][0])
	}

	// The camera's picture is there; the best one comes 80 ms later.
	ev := env.heldEvent(t, env.cam1, "animal", notifications.SmartMaxWait)
	env.withTrail(t, &ev, "dog")
	env.picture(t, ev.Event.ID, "full", 64, 36)
	best := env.pictureRow(t, ev.Event.ID, detect.SnapshotKindBest, 48, 48)
	inserted := make(chan error, 1)
	go func() {
		time.Sleep(80 * time.Millisecond)
		inserted <- env.api.Store.EventSnapshots.Insert(ctx, best)
	}()
	started := time.Now()
	env.offer(t, ev)
	require.NoError(t, <-inserted)
	require.Equal(t, 48, shown(0), "the camera's picture was sent although the best one was coming")
	require.Less(t, time.Since(started), 600*time.Millisecond, "it kept waiting after the best picture came")

	// The best picture never comes: the camera's, after the wait.
	ev = env.heldEvent(t, env.cam2, "animal", notifications.SmartMaxWait)
	env.withTrail(t, &ev, "dog")
	env.picture(t, ev.Event.ID, "full", 64, 36)
	started = time.Now()
	env.offer(t, ev)
	require.Equal(t, 64, shown(1))
	require.GreaterOrEqual(t, time.Since(started), 800*time.Millisecond)

	// Local detection had no part in it: the camera's picture at once.
	ev = env.heldEvent(t, env.cam1, "doorbell", notifications.SmartMaxWait)
	env.picture(t, ev.Event.ID, "full", 64, 36)
	started = time.Now()
	env.offer(t, ev)
	require.Equal(t, 64, shown(2))
	require.Less(t, time.Since(started), 600*time.Millisecond, "it waited for a picture nobody will store")

	// Both are there: the best one.
	ev = env.heldEvent(t, env.cam2, "doorbell", notifications.SmartMaxWait)
	env.picture(t, ev.Event.ID, "full", 64, 36)
	env.picture(t, ev.Event.ID, detect.SnapshotKindBest, 48, 48)
	env.offer(t, ev)
	require.Equal(t, 48, shown(3))
}

// The model is told what the thing was, by name with its kind, and who
// reported the event, in order.
func TestSmartDecisionTextNamesTheThingAndWhoReportedIt(t *testing.T) {
	env := newSmartEnv(t)
	env.enable(t)

	ev := env.heldEvent(t, env.cam1, "animal", notifications.SmartMaxWait)
	env.withTrail(t, &ev, "dog")
	// The message that brought the event may be older than the row:
	// the stored trail and label are what the model is told.
	ev.Event.Steps, ev.Event.Label = nil, ""
	env.offer(t, ev)
	text := env.model.text(0)
	require.Contains(t, text, `on camera "Driveway": "Dog (animal)", severity info, event id `+ev.Event.ID+"\n"+
		"Reported by: the camera (motion, over onvif); the recorder's detector (animal: dog, 87% sure)\n\n")

	// A later event lists the first one by the same name.
	second := env.heldEvent(t, env.cam2, "doorbell", notifications.SmartMaxWait)
	env.offer(t, second)
	text = env.model.text(1)
	recent := text[strings.Index(text, "Recent events"):strings.Index(text, "\nNotifications (")]
	require.Contains(t, recent, `"Driveway": "Dog (animal)"`)
	// An event from before events kept a trail has no such line.
	require.NotContains(t, text[:strings.Index(text, "Recent events")], "Reported by:")
	require.Contains(t, text, `"Back door": "Doorbell"`)
}

func TestSmartEventLineAndReportedBy(t *testing.T) {
	for _, c := range []struct{ kind, label, want string }{
		{"Person", "", "Person"},
		{"Person", "person", "Person"},
		{"Animal", "dog", "Dog (animal)"},
		{"Vehicle", "car", "Car (vehicle)"},
		{"Object", "backpack", "Backpack (object)"},
		{"Object", "cell phone", "Phone (object)"},
		{"Doorbell", "", "Doorbell"},
	} {
		line := smartEventLine{Kind: c.kind, Label: c.label}
		require.Equal(t, c.want, line.what(), "%s/%s", c.kind, c.label)
	}

	last := time.Now()
	require.Equal(t,
		"the camera (motion, over amcrest, 3 times); the recorder's detector (person, 91% sure); the camera (person)",
		smartReportedBy([]defs.EventStep{
			{By: defs.EventByCamera, Source: "amcrest", Said: "motion", Count: 3, LastAt: &last},
			{By: defs.EventByLocalDetection, Said: "person", Label: "person", Score: 0.906},
			{By: defs.EventByAssistant, Said: "triage", Text: "Scored 20 of 100. Nothing."},
			{By: defs.EventByCamera, Said: "person"},
			{By: defs.EventByUser, Said: "bookmark"},
		}))
	require.Empty(t, smartReportedBy(nil))
	require.Empty(t, smartReportedBy([]defs.EventStep{{By: defs.EventByAssistant, Said: "notification"}}))

	require.Contains(t, smartDecisionPrompt, "An event is one occurrence: the camera's own report and what the recorder's detector "+
		"found are the same event, and your title and summary are stored on it.")
	require.Contains(t, smartDecisionPrompt, "(a person, a vehicle or an animal, or a bag, a knife or a bat, a doorbell press, a line crossing, tampering)")
	require.Contains(t, smartNotificationsSummary, "Its title and summary are stored on the event, so the event list shows them.")
	for _, text := range []string{smartDecisionPrompt, smartGuardPrompt, smartNotificationsSummary} {
		require.NotContains(t, strings.ToLower(text), "small model")
		require.NotContains(t, strings.ToLower(text), "second model")
	}
}
