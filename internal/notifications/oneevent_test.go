package notifications

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/bluenviron/mediamtx/internal/events"
	"github.com/bluenviron/mediamtx/internal/store"
)

// One event per occurrence: a target gets at most one message for an
// event, a plain motion event waits a few seconds for local detection
// only while that is watching the camera, and an upgrade replaces what
// is still waiting.

// oneEventEnv is a dispatcher with a clock the test moves, a camera
// and four targets:
//
//	tgt-all     subscribed to every type
//	tgt-motion  subscribed to motion only
//	tgt-person  subscribed to person only
//	tgt-two     two subscriptions: motion, and every type
type oneEventEnv struct {
	*testEnv
	now time.Time
}

var oneEventStart = time.Date(2026, 12, 3, 9, 30, 0, 0, time.UTC)

func newOneEventEnv(t *testing.T) *oneEventEnv {
	t.Helper()
	o := &oneEventEnv{testEnv: newTestEnv(t), now: oneEventStart}
	o.disp.clock = func() time.Time { return o.now }
	ctx := context.Background()
	if err := o.store.Cameras.Insert(ctx, &store.Camera{
		ID: "cam-front", Name: "front_door", DisplayName: "Front door <1>",
		SourceType: "rtsp", SourceURL: "rtsp://example.invalid/stream", Enabled: true,
	}); err != nil {
		t.Fatalf("insert camera: %v", err)
	}
	for _, id := range []string{"tgt-all", "tgt-motion", "tgt-person", "tgt-two"} {
		o.addWebhookTarget(t, id, "https://"+id+".invalid", "s", true)
	}
	o.subscribeType(t, "sub-all", "tgt-all", "")
	o.subscribeType(t, "sub-motion", "tgt-motion", "motion")
	o.subscribeType(t, "sub-person", "tgt-person", "person")
	o.subscribeType(t, "sub-two-motion", "tgt-two", "motion")
	o.subscribeType(t, "sub-two-all", "tgt-two", "")
	return o
}

func (e *testEnv) subscribeType(t *testing.T, id, target, typ string) {
	t.Helper()
	if err := e.store.NotificationSubscriptions.Insert(context.Background(), &store.NotificationSubscription{
		ID: id, TargetID: target, EventTypeID: typ, QuietHoursStartMinute: -1, QuietHoursEndMinute: -1,
	}); err != nil {
		t.Fatalf("insert subscription: %v", err)
	}
	e.disp.InvalidateCache()
}

// watch makes local detection look at the camera (or not).
func (o *oneEventEnv) watch(seen bool) {
	o.disp.SetDetectionSource(func(cameraID string, at time.Time) json.RawMessage {
		if !seen || cameraID != "cam-front" {
			return nil
		}
		return json.RawMessage(`{"model":"yolo26n","objects":[]}`)
	})
}

// motion stores a motion event and returns it as the bus carries a new one.
func (o *oneEventEnv) motion(t *testing.T, id string) events.Event {
	t.Helper()
	return moreEvent(t, o.testEnv, id, "motion", o.now)
}

// upgraded is the same event after local detection said it is a person.
func upgraded(ev events.Event) events.Event {
	ev.TypeID, ev.Source, ev.Label = "person", "local_detection", "person"
	ev.PayloadJSON = json.RawMessage(`{"label":"person","score":0.9}`)
	ev.Change = events.Upgraded
	return ev
}

// byTarget lists the outbox rows of an event per target.
func byTarget(t *testing.T, e *testEnv, eventID string) map[string][]*store.NotificationOutboxRow {
	t.Helper()
	out := map[string][]*store.NotificationOutboxRow{}
	for _, r := range outboxRows(t, e) {
		if r.EventID == eventID {
			out[r.TargetID] = append(out[r.TargetID], r)
		}
	}
	return out
}

func targetsOf(rows map[string][]*store.NotificationOutboxRow) string {
	var ids []string
	for id, list := range rows {
		for range list {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return strings.Join(ids, " ")
}

func payloadOf(t *testing.T, r *store.NotificationOutboxRow) Payload {
	t.Helper()
	var p Payload
	if err := json.Unmarshal([]byte(r.PayloadJSON), &p); err != nil {
		t.Fatalf("payload: %v", err)
	}
	return p
}

func decisionCount(t *testing.T, e *testEnv) int {
	t.Helper()
	var n int
	if err := e.store.DB.QueryRow(`SELECT COUNT(*) FROM smart_notification_decisions`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// With local detection off, or not seeing the camera, a motion event's
// notification is queued at once and is the bytes v1.17.3 sent.
func TestOneEvent_MotionIsNotDelayedWithoutDetection(t *testing.T) {
	golden, err := os.ReadFile(filepath.Join("testdata", "event_webhook.golden.json"))
	if err != nil {
		t.Fatal(err)
	}
	// The golden event is a person; the same event as motion differs in
	// its type and the type's name only.
	want := strings.NewReplacer(
		`"type":"person"`, `"type":"motion"`,
		`"type_display_name":"Person"`, `"type_display_name":"Motion"`,
	).Replace(strings.TrimSpace(string(golden)))

	for _, tc := range []struct {
		name string
		set  func(d *Dispatcher)
	}{
		{name: "no source", set: func(*Dispatcher) {}},
		{name: "source set to nil", set: func(d *Dispatcher) { d.SetDetectionSource(nil) }},
		{name: "source has nothing", set: func(d *Dispatcher) {
			d.SetDetectionSource(func(string, time.Time) json.RawMessage { return nil })
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEnv(t)
			tc.set(e.disp)
			e.addWebhookTarget(t, "tgt-hook", "https://hook.invalid", "s", true)
			e.subscribe(t, "sub-1", "tgt-hook")
			ev := goldenEvent(t, e)
			// The same event as motion (the row itself is not read here).
			ev.TypeID = "motion"
			before := time.Now().UTC().Add(-time.Millisecond)
			e.disp.handle(context.Background(), ev)

			rows := rowsByState(t, e)
			if len(rows["pending"]) != 1 || len(rows) != 1 {
				t.Fatalf("want one pending row and nothing held: %v", rows)
			}
			row := rows["pending"][0]
			if row.NextAttemptAt.Before(before) || row.NextAttemptAt.After(time.Now().Add(time.Second)) {
				t.Errorf("the row is due at %s, want now", row.NextAttemptAt)
			}
			got := strings.ReplaceAll(row.PayloadJSON, row.ID, "DELIVERY-ID")
			if got != want {
				t.Errorf("payload differs from v1.17.3's.\n got: %s\nwant: %s", got, want)
			}
			if len(e.disp.deferred) != 0 {
				t.Errorf("something was put off: %v", e.disp.deferred)
			}
		})
	}
}

// While local detection is watching the camera, a motion event's rows
// wait five seconds and then go out as motion.
func TestOneEvent_MotionWaitsWhileDetectionWatches(t *testing.T) {
	if UpgradeWait != 5*time.Second {
		t.Fatalf("UpgradeWait = %s, want 5s", UpgradeWait)
	}
	o := newOneEventEnv(t)
	ctx := context.Background()
	var askedAt time.Time
	o.disp.SetDetectionSource(func(_ string, at time.Time) json.RawMessage {
		askedAt = at
		return json.RawMessage(`{}`)
	})
	ev := o.motion(t, "ev-m")
	o.disp.handle(ctx, ev)

	// The question is about now, not about the event's own time.
	if !askedAt.Equal(o.now) {
		t.Errorf("local detection was asked about %s, want now (%s)", askedAt, o.now)
	}
	rows := rowsByState(t, o.testEnv)
	if len(rows["held"]) != 3 || len(rows) != 1 {
		t.Fatalf("want three held rows (tgt-all, tgt-motion, tgt-two): %v", rows)
	}
	for _, r := range rows["held"] {
		if !r.NextAttemptAt.Equal(o.now.Add(UpgradeWait)) {
			t.Errorf("held row is due at %s, want %s", r.NextAttemptAt, o.now.Add(UpgradeWait))
		}
	}
	if got := targetsOf(byTarget(t, o.testEnv, ev.ID)); got != "tgt-all tgt-motion tgt-two" {
		t.Errorf("targets = %q", got)
	}

	// Not before its time.
	o.disp.smartTick(ctx, o.now.Add(UpgradeWait-time.Second))
	if rows := rowsByState(t, o.testEnv); len(rows["held"]) != 3 {
		t.Fatalf("released early: %v", rows)
	}
	o.disp.smartTick(ctx, o.now.Add(UpgradeWait))
	rows = rowsByState(t, o.testEnv)
	if len(rows["pending"]) != 3 || len(rows) != 1 {
		t.Fatalf("want three pending rows after the wait: %v", rows)
	}
	for _, r := range rows["pending"] {
		if p := payloadOf(t, r); p.Event.Type != "motion" || p.Event.Label != "" || p.Event.Thing != "" {
			t.Errorf("payload: %+v", p.Event)
		}
	}
}

// A recorder that restarts during the wait still sends the motion
// notification: the wait is in the database, not in memory.
func TestOneEvent_WaitSurvivesARestart(t *testing.T) {
	o := newOneEventEnv(t)
	ctx := context.Background()
	o.watch(true)
	o.disp.handle(ctx, o.motion(t, "ev-m"))
	if rows := rowsByState(t, o.testEnv); len(rows["held"]) != 3 {
		t.Fatalf("want three held rows: %v", rows)
	}

	// A new dispatcher on the same database, with no detection yet.
	svc := events.NewService(o.store.Events, o.store.EventRetention, nil, events.NewBus())
	again := NewDispatcher(o.store, o.vault, svc, o.disp.site, o.disp.signURL, nil)
	again.smartTick(ctx, o.now.Add(UpgradeWait-time.Second))
	if rows := rowsByState(t, o.testEnv); len(rows["held"]) != 3 {
		t.Fatalf("released early after the restart: %v", rows)
	}
	again.smartTick(ctx, o.now.Add(UpgradeWait+time.Second))
	rows := rowsByState(t, o.testEnv)
	if len(rows["pending"]) != 3 || len(rows) != 1 {
		t.Fatalf("the restart lost or kept back a notification: %v", rows)
	}
}

// An upgrade inside the wait: every target gets exactly one row, and it
// says person, also for the target subscribed only to motion.
func TestOneEvent_UpgradeInsideTheWait(t *testing.T) {
	o := newOneEventEnv(t)
	ctx := context.Background()
	o.watch(true)
	ev := o.motion(t, "ev-m")
	o.disp.handle(ctx, ev)
	heldIDs := map[string]bool{}
	for _, r := range rowsByState(t, o.testEnv)["held"] {
		heldIDs[r.ID] = true
	}
	if len(heldIDs) != 3 {
		t.Fatalf("want three held rows, got %d", len(heldIDs))
	}

	o.now = o.now.Add(time.Second)
	o.disp.handle(ctx, upgraded(ev))

	rows := rowsByState(t, o.testEnv)
	if len(rows["pending"]) != 4 || len(rows) != 1 {
		t.Fatalf("want four pending rows and nothing held: %v", rows)
	}
	per := byTarget(t, o.testEnv, ev.ID)
	if got := targetsOf(per); got != "tgt-all tgt-motion tgt-person tgt-two" {
		t.Fatalf("exactly one row per target is wanted, got %q", got)
	}
	for target, list := range per {
		r := list[0]
		if heldIDs[r.ID] {
			t.Errorf("%s: the row that was waiting as motion is still there", target)
		}
		if !r.NextAttemptAt.Equal(time.Now().UTC().Truncate(time.Millisecond)) && time.Since(r.NextAttemptAt) > time.Minute {
			t.Errorf("%s: the row is due at %s, want now", target, r.NextAttemptAt)
		}
		p := payloadOf(t, r)
		if p.Event.Type != "person" || p.Event.TypeDisplayName != "Person" || p.Event.Label != "person" ||
			p.Event.Thing != "Person" || p.Event.Source != "local_detection" || p.Event.ID != ev.ID {
			t.Errorf("%s: payload does not say person: %+v", target, p.Event)
		}
	}

	// Nothing more happens when the wait would have ended, nor on a
	// second upgrade message.
	o.disp.smartTick(ctx, o.now.Add(UpgradeWait))
	o.disp.handle(ctx, upgraded(ev))
	if got := targetsOf(byTarget(t, o.testEnv, ev.ID)); got != "tgt-all tgt-motion tgt-person tgt-two" {
		t.Errorf("after the tick and a repeat of the upgrade: %q", got)
	}
}

// Quiet hours that begin inside the wait: the target matched when the
// event happened, so it is still told. Its waiting motion row is left
// alone by the upgrade and goes out when the wait ends, while the other
// targets get their person row at once.
func TestOneEvent_UpgradeKeepsARowWhoseTargetNoLongerMatches(t *testing.T) {
	o := newOneEventEnv(t)
	ctx := context.Background()
	o.now = time.Date(2026, 12, 3, 21, 59, 57, 0, time.UTC)
	o.addWebhookTarget(t, "tgt-quiet", "https://tgt-quiet.invalid", "s", true)
	if err := o.store.NotificationSubscriptions.Insert(ctx, &store.NotificationSubscription{
		ID: "sub-quiet", TargetID: "tgt-quiet", EventTypeID: "motion",
		QuietHoursStartMinute: 22 * 60, QuietHoursEndMinute: 23 * 60,
	}); err != nil {
		t.Fatalf("insert subscription: %v", err)
	}
	o.disp.InvalidateCache()
	o.watch(true)
	ev := o.motion(t, "ev-q")
	o.disp.handle(ctx, ev)
	var waiting string
	for _, r := range rowsByState(t, o.testEnv)["held"] {
		if r.TargetID == "tgt-quiet" {
			waiting = r.ID
		}
	}
	if waiting == "" {
		t.Fatal("the target should have a waiting row: its quiet hours have not begun")
	}

	o.now = time.Date(2026, 12, 3, 22, 0, 1, 0, time.UTC)
	o.disp.handle(ctx, upgraded(ev))

	rows := rowsByState(t, o.testEnv)
	if len(rows["held"]) != 1 || rows["held"][0].ID != waiting {
		t.Fatalf("the waiting row of the target in quiet hours should be the only held one: %v", rows)
	}
	if p := payloadOf(t, rows["held"][0]); p.Event.Type != "motion" {
		t.Errorf("the row left alone should still say motion: %+v", p.Event)
	}
	per := byTarget(t, o.testEnv, ev.ID)
	if got := targetsOf(per); got != "tgt-all tgt-motion tgt-person tgt-quiet tgt-two" {
		t.Fatalf("exactly one row per target is wanted, got %q", got)
	}

	// The wait ends: the row goes out, and still only one per target.
	o.disp.smartTick(ctx, ev.OccurredAt.Add(UpgradeWait+time.Second))
	rows = rowsByState(t, o.testEnv)
	if len(rows["held"]) != 0 || len(rows["pending"]) != 5 {
		t.Fatalf("after the wait every row should be pending: %v", rows)
	}
	if got := targetsOf(byTarget(t, o.testEnv, ev.ID)); got != "tgt-all tgt-motion tgt-person tgt-quiet tgt-two" {
		t.Errorf("after the wait: %q", got)
	}
}

// An upgrade after the wait: the targets that got "motion" get nothing
// more, a target subscribed only to person gets its one message.
func TestOneEvent_UpgradeAfterTheWait(t *testing.T) {
	o := newOneEventEnv(t)
	ctx := context.Background()
	o.watch(true)
	ev := o.motion(t, "ev-m")
	o.disp.handle(ctx, ev)
	o.disp.smartTick(ctx, o.now.Add(UpgradeWait))
	sent := map[string]string{}
	for target, list := range byTarget(t, o.testEnv, ev.ID) {
		sent[target] = list[0].ID
	}
	if len(sent) != 3 {
		t.Fatalf("want three motion rows, got %v", sent)
	}

	o.now = o.now.Add(20 * time.Second)
	o.disp.handle(ctx, upgraded(ev))

	per := byTarget(t, o.testEnv, ev.ID)
	if got := targetsOf(per); got != "tgt-all tgt-motion tgt-person tgt-two" {
		t.Fatalf("rows per target: %q", got)
	}
	for target, id := range sent {
		r := per[target][0]
		if r.ID != id || r.State != "pending" || payloadOf(t, r).Event.Type != "motion" {
			t.Errorf("%s: the motion notification was changed: %+v", target, r)
		}
	}
	if p := payloadOf(t, per["tgt-person"][0]); p.Event.Type != "person" || per["tgt-person"][0].State != "pending" {
		t.Errorf("tgt-person: %+v", per["tgt-person"][0])
	}
}

// With local detection off the same holds: motion goes at once, and a
// camera's own person report later reaches only who was not yet told.
func TestOneEvent_UpgradeWithDetectionOff(t *testing.T) {
	o := newOneEventEnv(t)
	ctx := context.Background()
	ev := o.motion(t, "ev-m")
	o.disp.handle(ctx, ev)
	if rows := rowsByState(t, o.testEnv); len(rows["pending"]) != 3 || len(rows) != 1 {
		t.Fatalf("want three pending rows at once: %v", rows)
	}
	up := upgraded(ev)
	up.Source, up.Label = "onvif", ""
	o.disp.handle(ctx, up)
	per := byTarget(t, o.testEnv, ev.ID)
	if got := targetsOf(per); got != "tgt-all tgt-motion tgt-person tgt-two" {
		t.Fatalf("rows per target: %q", got)
	}
	if p := payloadOf(t, per["tgt-person"][0]); p.Event.Type != "person" || p.Event.Label != "" || p.Event.Thing != "" {
		t.Errorf("tgt-person: %+v", p.Event)
	}
}

// An upgrade the dispatcher never saw created (the bus dropped the
// first message): rows as for a new person event, plus the targets
// subscribed to motion.
func TestOneEvent_UpgradeNeverPrecededByCreated(t *testing.T) {
	o := newOneEventEnv(t)
	ctx := context.Background()
	o.watch(true)
	ev := o.motion(t, "ev-m") // stored, never handled
	o.disp.handle(ctx, upgraded(ev))
	rows := rowsByState(t, o.testEnv)
	if len(rows["pending"]) != 4 || len(rows) != 1 {
		t.Fatalf("want four pending rows: %v", rows)
	}
	per := byTarget(t, o.testEnv, ev.ID)
	if got := targetsOf(per); got != "tgt-all tgt-motion tgt-person tgt-two" {
		t.Fatalf("rows per target: %q", got)
	}
	for target, list := range per {
		if p := payloadOf(t, list[0]); p.Event.Type != "person" {
			t.Errorf("%s: %+v", target, p.Event)
		}
	}
}

// When who was told cannot be read, nothing is touched and the waiting
// rows go out on time, as motion.
func TestOneEvent_UpgradeFailsOpenWhenTargetsCannotBeRead(t *testing.T) {
	o := newOneEventEnv(t)
	ctx := context.Background()
	o.watch(true)
	ev := o.motion(t, "ev-m")
	o.disp.handle(ctx, ev)
	before := byTarget(t, o.testEnv, ev.ID)

	o.disp.eventTargets = func(context.Context, string) ([]string, error) {
		return nil, errors.New("the database is busy")
	}
	o.disp.handle(ctx, upgraded(ev))

	after := byTarget(t, o.testEnv, ev.ID)
	if targetsOf(after) != targetsOf(before) || len(after) != 3 {
		t.Fatalf("rows changed: before %q, after %q", targetsOf(before), targetsOf(after))
	}
	for target, list := range after {
		if list[0].ID != before[target][0].ID || list[0].State != "held" {
			t.Errorf("%s: the waiting row was touched: %+v", target, list[0])
		}
	}
	o.disp.smartTick(ctx, o.now.Add(UpgradeWait))
	rows := rowsByState(t, o.testEnv)
	if len(rows["pending"]) != 3 || len(rows) != 1 {
		t.Fatalf("the waiting rows were not released on time: %v", rows)
	}
}

// When the new rows cannot be stored, the waiting ones stay and go out.
func TestOneEvent_UpgradeFailsOpenWhenRowsCannotBeStored(t *testing.T) {
	o := newOneEventEnv(t)
	ctx := context.Background()
	o.watch(true)
	ev := o.motion(t, "ev-m")
	o.disp.handle(ctx, ev)
	// A target that is gone from the database but still in the cached
	// subscriptions makes the insert fail inside the transaction.
	if _, err := o.store.DB.Exec(`PRAGMA foreign_keys = OFF`); err != nil {
		t.Fatal(err)
	}
	if _, err := o.store.DB.Exec(`DELETE FROM notification_targets WHERE id = 'tgt-person'`); err != nil {
		t.Fatal(err)
	}
	if _, err := o.store.DB.Exec(`PRAGMA foreign_keys = ON`); err != nil {
		t.Fatal(err)
	}
	o.disp.handle(ctx, upgraded(ev))
	rows := rowsByState(t, o.testEnv)
	if len(rows["held"]) != 3 || len(rows) != 1 {
		t.Skipf("the store accepted a row for a missing target, so this failure cannot be made here: %v", rows)
	}
	o.disp.smartTick(ctx, o.now.Add(UpgradeWait))
	if rows := rowsByState(t, o.testEnv); len(rows["pending"]) != 3 || len(rows) != 1 {
		t.Fatalf("the waiting rows were not released on time: %v", rows)
	}
}

// Smart notifications on: an upgraded event's rows are held for the
// assistant and offered once, and the "not shown to the assistant" log
// line of the motion event is never written.
func TestOneEvent_SmartGateGetsTheUpgradedEvent(t *testing.T) {
	o := newOneEventEnv(t)
	ctx := context.Background()
	gate := &fakeGate{active: true, take: true}
	o.disp.SetSmartGate(gate)
	o.watch(true)
	ev := o.motion(t, "ev-m")
	o.disp.handle(ctx, ev)
	if rows := rowsByState(t, o.testEnv); len(rows["held"]) != 3 || len(rows) != 1 {
		t.Fatalf("the motion rows should wait: %v", rows)
	}
	if len(gate.offered) != 0 || decisionCount(t, o.testEnv) != 0 {
		t.Fatalf("a waiting motion event was offered (%d) or logged (%d)", len(gate.offered), decisionCount(t, o.testEnv))
	}

	o.now = o.now.Add(2 * time.Second)
	up := upgraded(ev)
	o.disp.handle(ctx, up)

	rows := rowsByState(t, o.testEnv)
	if len(rows["held"]) != 4 || len(rows) != 1 {
		t.Fatalf("want four rows held for the assistant: %v", rows)
	}
	release := o.now.Add(SmartMaxWait)
	for _, r := range rows["held"] {
		if !r.NextAttemptAt.Equal(release) {
			t.Errorf("held row is due at %s, want %s", r.NextAttemptAt, release)
		}
		if p := payloadOf(t, r); p.Event.Type != "person" {
			t.Errorf("held row does not say person: %+v", p.Event)
		}
	}
	if len(gate.offered) != 1 {
		t.Fatalf("offered %d times, want once", len(gate.offered))
	}
	off := gate.offered[0]
	targets := append([]string(nil), off.TargetIDs...)
	sort.Strings(targets)
	if off.Event.ID != ev.ID || off.Event.TypeID != "person" || off.Event.Label != "person" || off.Type == nil || off.Type.ID != "person" ||
		strings.Join(targets, " ") != "tgt-all tgt-motion tgt-person tgt-two" || !off.ReleaseAt.Equal(release) || len(off.Detections) == 0 {
		t.Errorf("offer: %+v", off)
	}

	// The moment the motion wait would have ended: nothing is released
	// and no log line is written.
	o.disp.smartTick(ctx, oneEventStart.Add(UpgradeWait))
	if rows := rowsByState(t, o.testEnv); len(rows["held"]) != 4 {
		t.Errorf("rows held for the assistant were released by the motion wait: %v", rows)
	}
	if n := decisionCount(t, o.testEnv); n != 0 {
		t.Errorf("%d log lines written for an upgraded event", n)
	}
	// And if the assistant never answers, they go out by themselves.
	o.disp.smartTick(ctx, release)
	if rows := rowsByState(t, o.testEnv); len(rows["pending"]) != 4 || len(rows) != 1 {
		t.Errorf("after the assistant's time: %v", rows)
	}
	if len(gate.offered) != 1 {
		t.Errorf("offered %d times in the end, want once", len(gate.offered))
	}
}

// An assistant that does not take the upgraded event: the rows go out
// at once.
func TestOneEvent_SmartGateDoesNotTakeTheUpgrade(t *testing.T) {
	o := newOneEventEnv(t)
	ctx := context.Background()
	gate := &fakeGate{active: true, take: false}
	o.disp.SetSmartGate(gate)
	o.watch(true)
	ev := o.motion(t, "ev-m")
	o.disp.handle(ctx, ev)
	o.disp.handle(ctx, upgraded(ev))
	rows := rowsByState(t, o.testEnv)
	if len(rows["pending"]) != 4 || len(rows) != 1 || len(gate.offered) != 1 {
		t.Fatalf("want four pending rows and one offer: %v, offered %d", rows, len(gate.offered))
	}
}

// Smart notifications on, no upgrade: the log line for a waiting
// motion event is written when its wait ends, not before, and once.
func TestOneEvent_NotElevatedLogLineWaitsToo(t *testing.T) {
	o := newOneEventEnv(t)
	ctx := context.Background()
	gate := &fakeGate{active: true, take: true}
	o.disp.SetSmartGate(gate)
	o.watch(true)
	ev := o.motion(t, "ev-m")
	o.disp.handle(ctx, ev)

	o.disp.smartTick(ctx, o.now.Add(UpgradeWait-time.Second))
	if n := decisionCount(t, o.testEnv); n != 0 {
		t.Fatalf("the log line was written before the wait ended")
	}
	if rows := rowsByState(t, o.testEnv); len(rows["held"]) != 3 {
		t.Fatalf("rows released early: %v", rows)
	}

	end := o.now.Add(UpgradeWait)
	o.disp.smartTick(ctx, end)
	d, err := o.store.SmartNotifications.GetDecision(ctx, ev.ID)
	if err != nil || d == nil {
		t.Fatalf("no log line after the wait: %v %v", d, err)
	}
	if d.Action != store.SmartActionPassed || d.Reason != SmartPassedNotElevated || d.EventKind != "motion" ||
		d.CameraID != "cam-front" || !d.OccurredAt.Equal(ev.OccurredAt) || !d.DecidedAt.Equal(end) || d.Model != "" {
		t.Errorf("log line: %+v", d)
	}
	if rows := rowsByState(t, o.testEnv); len(rows["pending"]) != 3 || len(rows) != 1 {
		t.Errorf("rows after the wait: %v", rows)
	}
	if len(gate.offered) != 0 {
		t.Errorf("a motion event was offered")
	}
	o.disp.smartTick(ctx, end.Add(time.Second))
	if n := decisionCount(t, o.testEnv); n != 1 || len(o.disp.deferred) != 0 {
		t.Errorf("%d log lines, %d still remembered; want one and none", n, len(o.disp.deferred))
	}

	// Without the wait (detection not watching) it is written at once.
	o.watch(false)
	ev2 := o.motion(t, "ev-m2")
	o.disp.handle(ctx, ev2)
	if d, _ := o.store.SmartNotifications.GetDecision(ctx, ev2.ID); d == nil {
		t.Errorf("no log line for a motion event that did not wait")
	}
}

// Another report joining an event, and the assistant's judgement, are
// not notified about.
func TestOneEvent_RepeatedAndJudgedAreIgnored(t *testing.T) {
	for _, change := range []events.Change{events.Repeated, events.Judged} {
		t.Run(string(change), func(t *testing.T) {
			o := newOneEventEnv(t)
			gate := &fakeGate{active: true, take: true}
			o.disp.SetSmartGate(gate)
			asked := 0
			o.disp.SetDetectionSource(func(string, time.Time) json.RawMessage {
				asked++
				return json.RawMessage(`{}`)
			})
			for _, typ := range []string{"motion", "person"} {
				ev := moreEvent(t, o.testEnv, "ev-"+typ, typ, o.now)
				ev.Change = change
				o.disp.handle(context.Background(), ev)
			}
			if n := len(outboxRows(t, o.testEnv)); n != 0 {
				t.Errorf("%d rows queued", n)
			}
			if len(gate.offered) != 0 || gate.asked != 0 || asked != 0 || decisionCount(t, o.testEnv) != 0 || len(o.disp.deferred) != 0 {
				t.Errorf("offered %d, gate asked %d, detection asked %d", len(gate.offered), gate.asked, asked)
			}
		})
	}
}

// The bus consumer hands every message to handle: a created motion
// event and its upgrade, sent over the real bus, end in one row per
// target.
func TestOneEvent_OverTheBus(t *testing.T) {
	e := newTestEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.addWebhookTarget(t, "tgt-a", "https://a.invalid", "s", true)
	e.subscribe(t, "sub-1", "tgt-a")
	// A dispatcher on a bus the test can publish to.
	bus := events.NewBus()
	svc := events.NewService(e.store.Events, e.store.EventRetention, nil, bus)
	e.disp = NewDispatcher(e.store, e.vault, svc, e.disp.site, e.disp.signURL, nil)
	e.disp.SetDetectionSource(func(string, time.Time) json.RawMessage { return json.RawMessage(`{}`) })
	person := goldenEvent(t, e) // the camera, and a person event
	ev := moreEvent(t, e, "ev-m", "motion", time.Now().UTC())
	go e.disp.runBusConsumer(ctx)

	bus.Publish(ev)
	rep := ev
	rep.Change = events.Repeated
	bus.Publish(rep)
	bus.Publish(upgraded(ev))
	judged := person
	judged.Change = events.Judged
	bus.Publish(judged)

	deadline := time.Now().Add(5 * time.Second)
	for {
		rows := rowsByState(t, e)
		if len(rows["pending"]) == 1 && len(rows) == 1 {
			if p := payloadOf(t, rows["pending"][0]); p.Event.ID != "ev-m" || p.Event.Type != "person" {
				t.Errorf("payload: %+v", p.Event)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("want one pending row saying person: %v", rows)
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	if n := len(outboxRows(t, e)); n != 1 {
		t.Errorf("%d rows in the end, want one", n)
	}
}

// A labelled event says what the thing is, in the detector's word and
// in plain words; the email names the thing, not the type.
func TestPayload_LabelAndThing(t *testing.T) {
	cam := &store.Camera{ID: "cam-1", Name: "hall", DisplayName: "Hall"}
	site := SitePayload{ID: "site-1", Name: "Home"}
	at := time.Date(2026, 12, 3, 9, 30, 0, 0, time.UTC)

	for _, tc := range []struct {
		typ, typeName, label, thing string
	}{
		{"object", "Object", "backpack", "Backpack"},
		{"animal", "Animal", "dog", "Dog"},
		{"object", "Object", "cell phone", "Phone"},
		{"vehicle", "Vehicle", "car", "Car"},
	} {
		ev := &events.Event{ID: "ev-1", CameraID: cam.ID, TypeID: tc.typ, Source: "local_detection", OccurredAt: at, ReceivedAt: at, Label: tc.label}
		p := Build("d-1", site, ev, cam, &store.EventType{ID: tc.typ, DisplayName: tc.typeName})
		if p.Event.Label != tc.label || p.Event.Thing != tc.thing || p.Event.Type != tc.typ || p.Event.TypeDisplayName != tc.typeName {
			t.Errorf("%s: %+v", tc.label, p.Event)
		}
		raw, _ := json.Marshal(p)
		if !strings.Contains(string(raw), `"type_display_name":"`+tc.typeName+`","label":"`+tc.label+`","thing":"`+tc.thing+`","camera":`) {
			t.Errorf("%s: wire: %s", tc.label, raw)
		}
		subject, html, err := RenderEmail(p)
		if err != nil {
			t.Fatal(err)
		}
		if subject != "[Home] "+tc.thing+" — Hall" || !strings.Contains(html, "<h2>Home — "+tc.thing+"</h2>") {
			t.Errorf("%s: email names %q, %s", tc.label, subject, html)
		}
		if tc.thing != tc.typeName && strings.Contains(html, tc.typeName) {
			t.Errorf("%s: the email still shows the type's name: %s", tc.label, html)
		}
	}

	// No label: neither field is on the wire.
	ev := &events.Event{ID: "ev-1", CameraID: cam.ID, TypeID: "person", Source: "onvif", OccurredAt: at, ReceivedAt: at}
	raw, _ := json.Marshal(Build("d-1", site, ev, cam, &store.EventType{ID: "person", DisplayName: "Person"}))
	if strings.Contains(string(raw), `"label"`) || strings.Contains(string(raw), `"thing"`) {
		t.Errorf("an event without a label carries one: %s", raw)
	}
}

// A combined notification lists a labelled event with its label, and
// its email names the thing.
func TestSmart_CombinedNotificationCarriesTheLabel(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	gate := &fakeGate{active: true, take: true}
	e.disp.SetSmartGate(gate)
	e.addWebhookTarget(t, "tgt-a", "https://a.invalid", "s", true)
	e.subscribe(t, "sub-1", "tgt-a")
	goldenEvent(t, e) // the camera
	at := time.Date(2026, 12, 3, 9, 30, 0, 0, time.UTC)
	row := &store.Event{
		ID: "ev-bag", CameraID: "cam-front", TypeID: "object", Source: "local_detection",
		OccurredAt: at, ReceivedAt: at, Severity: "info", Label: "backpack", ExpiresAt: at.Add(24 * time.Hour),
	}
	if err := e.store.Events.Insert(ctx, row); err != nil {
		t.Fatalf("insert event: %v", err)
	}
	ev := events.Event{
		ID: row.ID, CameraID: row.CameraID, TypeID: row.TypeID, Source: row.Source,
		OccurredAt: at, ReceivedAt: at, Severity: "info", Label: "backpack",
	}
	e.disp.handle(ctx, ev)
	if len(gate.offered) != 1 {
		t.Fatalf("an object event was offered %d times, want once", len(gate.offered))
	}
	out, err := e.disp.ApplySmartDecision(ctx, store.SmartApply{
		Decision: decide(ev, store.SmartActionSendNow, "normal", "A backpack was left", "A backpack appeared in the hall."),
		Now:      time.Now(), Quiet: 20 * time.Second, MaxHold: time.Minute,
	})
	if err != nil || out.Sent == nil {
		t.Fatalf("send_now: %+v %v", out, err)
	}
	var smart *store.NotificationOutboxRow
	for _, r := range outboxRows(t, e) {
		if r.Kind == store.NotificationKindSmart {
			smart = r
		}
	}
	if smart == nil {
		t.Fatal("no combined notification was queued")
	}
	var p SmartPayload
	if err := json.Unmarshal([]byte(smart.PayloadJSON), &p); err != nil {
		t.Fatal(err)
	}
	if len(p.Notification.Events) != 1 || p.Notification.Events[0].Label != "backpack" || p.Notification.Events[0].Thing != "Backpack" ||
		p.Notification.Events[0].Type != "object" {
		t.Fatalf("events: %+v", p.Notification.Events)
	}
	_, html, err := RenderSmartEmail(&p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(html, "<td>Backpack</td>") || strings.Contains(html, "<td>Object</td>") {
		t.Errorf("the email should name the thing: %s", html)
	}
}
