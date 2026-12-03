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

// smartRecognisedLines says who and what was recognised, and never
// more than the recorder knows.
func TestSmartRecognisedLines(t *testing.T) {
	require.Nil(t, smartRecognisedLines(nil))
	require.Nil(t, smartRecognisedLines(&defs.EventRecognition{}))

	require.Equal(t, []string{"Recognised: Makayla, by face."}, smartRecognisedLines(&defs.EventRecognition{
		Faces: []defs.EventFace{{Match: defs.FaceMatchSure, Name: "Makayla"}},
	}))
	require.Equal(t, []string{
		"Recognised: Makayla, by face.",
		"Possibly: Sam, by face (not certain).",
		"Faces that are not on file: 2.",
	}, smartRecognisedLines(&defs.EventRecognition{Faces: []defs.EventFace{
		{Match: defs.FaceMatchUnknown},
		{Match: defs.FaceMatchPossible, Name: "Sam"},
		{Match: defs.FaceMatchSure, Name: "Makayla"},
		{Match: defs.FaceMatchUnknown},
	}}))

	require.Equal(t, []string{
		"Vehicle: Makayla's truck, plate ABC1234.",
		"That vehicle belongs to Makayla; it does not say who is in it or at the door.",
	}, smartRecognisedLines(&defs.EventRecognition{Vehicle: &defs.EventVehicle{
		Match: defs.VehicleMatchSure, Name: "Makayla's truck", OwnerName: "Makayla", Plate: "ABC1234", PlateReadable: true,
	}}))
	require.Equal(t, []string{
		"Vehicle: looks like Makayla's truck (not certain).",
		"Vehicle plate: not readable.",
	}, smartRecognisedLines(&defs.EventRecognition{Vehicle: &defs.EventVehicle{
		Match: defs.VehicleMatchLikely, Name: "Makayla's truck", Description: "white pickup",
	}}))
	require.Equal(t, []string{
		"Vehicle: white pickup, not one on file.",
		"Vehicle plate: 7XYZ123.",
	}, smartRecognisedLines(&defs.EventRecognition{Vehicle: &defs.EventVehicle{
		Match: defs.VehicleMatchNone, Description: "white pickup", Plate: "7XYZ123", PlateReadable: true,
	}}))
	require.Equal(t, []string{"Vehicle plate: not readable."}, smartRecognisedLines(&defs.EventRecognition{
		Vehicle: &defs.EventVehicle{Match: defs.VehicleMatchNone},
	}))

	// A profile the assistant made itself is not a vehicle on file:
	// the line says so, and no owner is given.
	bySure := &defs.EventRecognition{Vehicle: &defs.EventVehicle{
		Match: defs.VehicleMatchSure, Name: "Yellow courier van", Trust: defs.AITrustSuggested,
		OwnerName: "Makayla", Plate: "ABC123", PlateReadable: true, Description: "yellow van",
	}}
	require.Equal(t, []string{
		`Vehicle: yellow van, not one the owner put on file. It is the one you noted yourself as "Yellow courier van", which the owner has not confirmed.`,
		"Vehicle plate: ABC123.",
	}, smartRecognisedLines(bySure))
	byLook := &defs.EventRecognition{Vehicle: &defs.EventVehicle{
		Match: defs.VehicleMatchLikely, Name: "Yellow courier van", Trust: defs.AITrustSuggested,
	}}
	require.Equal(t, []string{
		`Vehicle: not one the owner put on file. It looks like the one you noted yourself as "Yellow courier van", which the owner has not confirmed (not certain).`,
		"Vehicle plate: not readable.",
	}, smartRecognisedLines(byLook))
	// A confirmed profile reads as before.
	require.Equal(t, []string{"Vehicle: Makayla's truck, plate ABC1234."}, smartRecognisedLines(&defs.EventRecognition{Vehicle: &defs.EventVehicle{
		Match: defs.VehicleMatchSure, Name: "Makayla's truck", Trust: defs.AITrustConfirmed, PlateReadable: true, Plate: "ABC1234",
	}}))

	// On a standing instruction's turn the name is left out altogether.
	require.Equal(t, []string{
		"Vehicle: yellow van, not one on file.",
		"Vehicle plate: ABC123.",
	}, smartRecognisedLinesFor(bySure, true))
	require.Equal(t, []string{"Vehicle plate: not readable."}, smartRecognisedLinesFor(byLook, true))
	for _, line := range append(smartRecognisedLinesFor(bySure, true), smartRecognisedLinesFor(byLook, true)...) {
		require.NotContains(t, line, "courier")
	}
}

// The decision text and the guard's brief carry the recognition lines
// and the memory block when there are any, and are unchanged when
// there are none.
func TestSmartTextsCarryRecognitionAndMemory(t *testing.T) {
	at := time.Date(2026, 12, 3, 8, 14, 0, 0, time.UTC)
	in := smartTextInput{
		Now: at, Loc: time.UTC,
		Event: smartEventLine{ID: "ev-1", At: at, Camera: "Doorbell", Kind: "Person", Severity: "info"},
	}
	plain := smartDecisionText(in)
	require.NotContains(t, plain, "Recognised")
	require.NotContains(t, plain, "What you remember")

	in.Recognised = &defs.EventRecognition{Faces: []defs.EventFace{{Match: defs.FaceMatchSure, Name: "Makayla"}}}
	in.Memory = "What you remember (the recorder keeps this).\nPeople:\n- [person:p1] Makayla: Ethan's wife."
	text := smartDecisionText(in)
	require.Contains(t, text, "event id ev-1\nRecognised: Makayla, by face.\n\nWhat you remember (the recorder keeps this).\n"+
		"People:\n- [person:p1] Makayla: Ethan's wife.\n\nNo snapshot.\n")
	// Without what was added it is the text it was before.
	stripped := strings.Replace(text, "Recognised: Makayla, by face.\n", "", 1)
	stripped = strings.Replace(stripped, in.Memory+"\n\n", "", 1)
	require.Equal(t, plain, stripped)

	dec := smartDecision{Title: "Makayla at the door", Summary: "Makayla is at the front door."}
	before := smartGuardBrief(in.Event, "cam-1", time.UTC, dec, nil, "")
	require.NotContains(t, before, "recognised")
	brief := smartGuardBrief(in.Event, "cam-1", time.UTC, dec, in.Recognised, in.Memory)
	require.True(t, strings.HasPrefix(brief, before))
	require.Contains(t, brief, "What the recorder recognised on the event:\nRecognised: Makayla, by face.\n")
	require.Contains(t, brief, "\n"+in.Memory+"\n")

	require.Contains(t, smartDecisionPrompt, "who or what the recorder recognised on the event")
	require.Contains(t, smartDecisionPrompt, "do not name a person because of a vehicle")
}

// A person on file comes to a camera. Her face is recognised on the
// recorder while the notification is held, so the model is told who it
// is and what the recorder remembers; the name ends on the same event.
// The recognition is not a report: one decision, one notification, one
// event.
func TestSmartDecisionNamesTheRecognisedPerson(t *testing.T) {
	env := newSmartEnv(t)
	a := env.api
	ctx := context.Background()

	makayla := &store.AIProfile{Kind: defs.AIMemoryPerson, Name: "Makayla", Description: "Ethan's wife"}
	require.NoError(t, a.Store.AIProfiles.Insert(ctx, makayla))
	require.NoError(t, a.Store.AIProfiles.AddPicture(ctx, &store.AIProfilePicture{
		ProfileID: makayla.ID, Path: makayla.ID + "/face.jpg", Width: 64, Height: 64, SizeBytes: 1, Source: "upload",
		FaceState: defs.AIPictureFaceOK, FaceModel: fakeFaceModel, Embedding: unit(1),
	}))
	note := &store.AINote{CameraID: env.cam1, Text: "The postman comes at about ten.", Source: defs.AINoteByPerson}
	require.NoError(t, a.Store.AINotes.Insert(ctx, note))
	require.NoError(t, a.Store.AIInstructions.Insert(ctx, &store.AIInstruction{
		Text: "Never show this in a decision", Repeat: defs.AIRepeatOnce, ProfileIDs: []string{"p-nobody"},
	}))

	faces := &seqFaces{status: defs.AIFaceStatus{State: defs.AIFaceReady, Model: fakeFaceModel}}
	faces.finds(faceLike(0.9))
	a.Faces = faces
	shot := buildTestJPEG(t, 320, 180)
	a.SetSnapshotCapture(func(context.Context, string) ([]byte, error) { return shot, nil })
	root := filepath.Join(t.TempDir(), "snapshots")
	a.EventMediaRoot = func() string { return root }
	t.Cleanup(func() {
		watchStatesMu.Lock()
		delete(watchStates, a)
		watchStatesMu.Unlock()
	})

	env.model.set(func(m *smartModel) {
		m.decide = func(int, string) (ai.Turn, error) {
			return decisionReply("send_now", "high", "Makayla at the door", "Makayla is home.", ""), nil
		}
	})
	watchCtx, stopWatch := context.WithCancel(ctx)
	bus, unsubscribe := env.svc.Subscribe()
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		a.watchBus(watchCtx, bus)
	}()
	t.Cleanup(func() {
		stopWatch()
		<-watched
		unsubscribe()
	})
	seen, cancelSeen := env.svc.Subscribe()
	defer cancelSeen()

	env.enable(t)
	id := env.publish(t, env.cam1, "person")
	d := env.decision(t, id)
	require.Equal(t, store.SmartActionSendNow, d.Action)

	text := env.model.text(0)
	require.Contains(t, text, "Recognised: Makayla, by face.\n", "the first look was waited for")
	require.Contains(t, text, "What you remember")
	require.Contains(t, text, "- [person:"+makayla.ID+"] Makayla: Ethan's wife.")
	require.Contains(t, text, "- [note:"+note.ID+"] The postman comes at about ten.")
	require.NotContains(t, text, "Never show this in a decision", "standing instructions are not put to the notification filter")
	require.NotContains(t, text, "Standing instructions:")

	// The guard's turn is told the same.
	require.True(t, waitFor(func() bool { _, turns := env.model.counts(); return turns == 1 }), "no guard turn ran")
	env.model.mu.Lock()
	brief := env.model.briefs[0]
	env.model.mu.Unlock()
	require.Contains(t, brief, "What the recorder recognised on the event:\nRecognised: Makayla, by face.\n")
	require.Contains(t, brief, "- [person:"+makayla.ID+"] Makayla:")

	// One event carries the camera's report, the face and the decision.
	require.True(t, waitFor(func() bool { return env.storedEvent(t, id).Assistant != nil }))
	ev := env.storedEvent(t, id)
	require.NotNil(t, ev.Recognised)
	require.Equal(t, makayla.ID, ev.Recognised.Faces[0].ProfileID)
	require.Equal(t, 1, ev.Reports)
	require.Equal(t, "Makayla at the door", ev.Assistant.Title)
	all, _, err := a.Store.Events.List(ctx, store.ListEventsFilter{TypeIDs: []string{"person"}, Limit: 50})
	require.NoError(t, err)
	require.Len(t, all, 1)

	// The "recognised" message went out on the bus and caused nothing:
	// one decision, asked once, and the event's notification sent once.
	recognised := 0
	for done := false; !done; {
		select {
		case msg := <-seen:
			if msg.Change == events.Recognised {
				recognised++
			}
		default:
			done = true
		}
	}
	require.LessOrEqual(t, recognised, 2, "the face, and then who the person is")
	require.GreaterOrEqual(t, recognised, 1)
	decisions, _ := env.model.counts()
	require.Equal(t, 1, decisions)
	require.True(t, waitFor(func() bool {
		states := env.rowStates(t, id)
		return len(states) == 1 && states[0] != store.NotificationStateHeld
	}), "the event has one notification, and it left the hold")
	log, err := a.Store.SmartNotifications.ListDecisions(ctx, store.SmartDecisionFilter{})
	require.NoError(t, err)
	require.Len(t, log, 1)
}
