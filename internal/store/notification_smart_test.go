package store

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
)

// smartBench is a store with one camera and two targets.
type smartBench struct {
	t      *testing.T
	s      *Store
	cam    string
	tgtA   string
	tgtB   string
	now    time.Time
	quiet  time.Duration
	maxHld time.Duration
}

func newSmartBench(t *testing.T) *smartBench {
	t.Helper()
	s := mustOpenStore(t)
	cam := newCamera("smart-cam-" + uuid.NewString()[:8])
	mustInsertCamera(t, s, cam)
	return &smartBench{
		t: t, s: s, cam: cam.ID,
		tgtA:  mustInsertTarget(t, s, "webhook", "smart-a-"+uuid.NewString()[:8], true).ID,
		tgtB:  mustInsertTarget(t, s, "webhook", "smart-b-"+uuid.NewString()[:8], true).ID,
		now:   time.Now().UTC().Truncate(time.Millisecond),
		quiet: 20 * time.Second, maxHld: 60 * time.Second,
	}
}

// heldEvent stores an event with one held outbox row per target, as
// the dispatcher does while smart notifications is on.
func (b *smartBench) heldEvent(targets ...string) string {
	b.t.Helper()
	e := newEvent(b.cam, "person", b.now)
	mustInsertEvent(b.t, b.s, e)
	for _, tgt := range targets {
		row := &NotificationOutboxRow{ID: uuid.NewString(), TargetID: tgt, EventID: e.ID, PayloadJSON: `{}`}
		if err := b.s.NotificationOutbox.InsertHeld(context.Background(), row, b.now.Add(15*time.Second)); err != nil {
			b.t.Fatalf("insert held: %v", err)
		}
	}
	return e.ID
}

func (b *smartBench) apply(eventID, action, urgency, title, group string) (*SmartNotification, error) {
	b.t.Helper()
	return b.s.SmartNotifications.Apply(context.Background(), SmartApply{
		Decision: SmartDecision{
			EventID: eventID, CameraID: b.cam, EventKind: "person", OccurredAt: b.now,
			Action: action, Urgency: urgency, Title: title, Summary: "Summary of " + title,
			Reason: "Because.", Model: "model-x",
		},
		GroupID: group, Now: b.now, Quiet: b.quiet, MaxHold: b.maxHld,
	})
}

func (b *smartBench) mustApply(eventID, action, urgency, title, group string) *SmartNotification {
	b.t.Helper()
	n, err := b.apply(eventID, action, urgency, title, group)
	if err != nil {
		b.t.Fatalf("apply %s: %v", action, err)
	}
	return n
}

// states returns the state of every outbox row of an event.
func (b *smartBench) states(eventID string) map[string]int {
	b.t.Helper()
	rows, err := b.s.DB.Query(`SELECT state FROM notification_outbox WHERE event_id = ?`, eventID)
	if err != nil {
		b.t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var st string
		if err := rows.Scan(&st); err != nil {
			b.t.Fatal(err)
		}
		out[st]++
	}
	return out
}

func (b *smartBench) decision(eventID string) *SmartDecision {
	b.t.Helper()
	d, err := b.s.SmartNotifications.GetDecision(context.Background(), eventID)
	if err != nil || d == nil {
		b.t.Fatalf("decision of %s: %v %v", eventID, d, err)
	}
	return d
}

func (b *smartBench) count(table string) int {
	b.t.Helper()
	var n int
	if err := b.s.DB.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil {
		b.t.Fatal(err)
	}
	return n
}

// markSent sends a pending notification the way the dispatcher does.
func (b *smartBench) markSent(n *SmartNotification) {
	b.t.Helper()
	var rows []*NotificationOutboxRow
	for _, tgt := range n.TargetIDs {
		rows = append(rows, &NotificationOutboxRow{ID: uuid.NewString(), TargetID: tgt, Kind: NotificationKindSmart, PayloadJSON: `{}`})
	}
	ok, err := b.s.SmartNotifications.MarkSent(context.Background(), n, SmartSentByDecision, rows)
	if err != nil || !ok {
		b.t.Fatalf("mark sent: %v %v", ok, err)
	}
}

func TestSmartApply_Suppress(t *testing.T) {
	b := newSmartBench(t)
	ev := b.heldEvent(b.tgtA, b.tgtB)
	n := b.mustApply(ev, SmartActionSuppress, SmartUrgencyLow, "", "ignored-group-id")
	if n != nil {
		t.Fatalf("a suppressed event must not end in a notification: %+v", n)
	}
	if got := b.states(ev); !reflect.DeepEqual(got, map[string]int{"suppressed": 2}) {
		t.Errorf("outbox rows: %v", got)
	}
	d := b.decision(ev)
	if d.Action != SmartActionSuppress || d.NotificationID != "" || d.Reason != "Because." || d.Model != "model-x" ||
		d.CameraID != b.cam || d.EventKind != "person" || !d.OccurredAt.Equal(b.now) || !d.DecidedAt.Equal(b.now) {
		t.Errorf("decision: %+v", d)
	}
	if b.count("smart_notifications") != 0 {
		t.Errorf("a suppressed event created a notification")
	}
}

func TestSmartApply_SendNowNew(t *testing.T) {
	b := newSmartBench(t)
	ev := b.heldEvent(b.tgtA, b.tgtB)
	n := b.mustApply(ev, SmartActionSendNow, SmartUrgencyHigh, "Person at the door", "")
	if n.State != SmartNotificationPending || n.Urgency != SmartUrgencyHigh || n.Title != "Person at the door" ||
		n.Summary != "Summary of Person at the door" || n.Follows != "" || n.Model != "model-x" ||
		!n.SendAt.Equal(b.now) || !n.HoldUntil.Equal(b.now) ||
		!reflect.DeepEqual(n.TargetIDs, []string{b.tgtA, b.tgtB}) {
		t.Errorf("notification: %+v", n)
	}
	if got := b.states(ev); !reflect.DeepEqual(got, map[string]int{"merged": 2}) {
		t.Errorf("outbox rows: %v", got)
	}
	if d := b.decision(ev); d.Action != SmartActionSendNow || d.NotificationID != n.ID || d.NotificationState != "pending" {
		t.Errorf("decision: %+v", d)
	}
	due, err := b.s.SmartNotifications.ListDue(context.Background(), b.now)
	if err != nil || len(due) != 1 || due[0].ID != n.ID {
		t.Errorf("a send_now notification must be due at once: %v %v", due, err)
	}
}

func TestSmartApply_GroupNewThenJoinThenSendNow(t *testing.T) {
	b := newSmartBench(t)
	ctx := context.Background()
	start := b.now

	// group with no id: a new notification, held for the quiet period.
	ev1 := b.heldEvent(b.tgtA)
	p := b.mustApply(ev1, SmartActionGroup, SmartUrgencyNormal, "Car in the drive", "")
	if !p.SendAt.Equal(start.Add(b.quiet)) || !p.HoldUntil.Equal(start.Add(b.maxHld)) || p.State != SmartNotificationPending {
		t.Fatalf("held notification: %+v", p)
	}
	if due, _ := b.s.SmartNotifications.ListDue(ctx, start.Add(b.quiet-time.Second)); len(due) != 0 {
		t.Fatalf("it is due before its quiet period ended")
	}

	// group joining it: title and summary replaced, the higher urgency
	// kept, targets added, the quiet period starts again.
	b.now = start.Add(10 * time.Second)
	ev2 := b.heldEvent(b.tgtB)
	p2 := b.mustApply(ev2, SmartActionGroup, SmartUrgencyLow, "Car and a person", p.ID)
	if p2.ID != p.ID || p2.Title != "Car and a person" || p2.Urgency != SmartUrgencyNormal ||
		!reflect.DeepEqual(p2.TargetIDs, []string{b.tgtA, b.tgtB}) ||
		!p2.SendAt.Equal(b.now.Add(b.quiet)) || !p2.HoldUntil.Equal(start.Add(b.maxHld)) {
		t.Fatalf("joined notification: %+v", p2)
	}

	// Joining late cannot push it past the limit.
	b.now = start.Add(55 * time.Second)
	ev3 := b.heldEvent(b.tgtA)
	p3 := b.mustApply(ev3, SmartActionGroup, SmartUrgencyHigh, "Still there", p.ID)
	if !p3.SendAt.Equal(start.Add(b.maxHld)) || p3.Urgency != SmartUrgencyHigh {
		t.Fatalf("the hold limit was not kept: %+v", p3)
	}

	// send_now naming it: the model's urgency, due now.
	b.now = start.Add(56 * time.Second)
	ev4 := b.heldEvent(b.tgtA)
	p4 := b.mustApply(ev4, SmartActionSendNow, SmartUrgencyNormal, "Someone is trying the door", p.ID)
	if p4.ID != p.ID || p4.Urgency != SmartUrgencyNormal || p4.Title != "Someone is trying the door" || !p4.SendAt.Equal(b.now) {
		t.Fatalf("send_now on a waiting notification: %+v", p4)
	}
	ds, err := b.s.SmartNotifications.Decisions(ctx, p.ID)
	if err != nil || len(ds) != 4 {
		t.Fatalf("want the four events in the notification, got %d (%v)", len(ds), err)
	}
	for _, ev := range []string{ev1, ev2, ev3, ev4} {
		if got := b.states(ev); got["merged"] != 1 || len(got) != 1 {
			t.Errorf("outbox rows of %s: %v", ev, got)
		}
	}
	if b.count("smart_notifications") != 1 {
		t.Errorf("joining must not create notifications")
	}
}

func TestSmartApply_GroupIntoSent(t *testing.T) {
	b := newSmartBench(t)
	ev1 := b.heldEvent(b.tgtA)
	s := b.mustApply(ev1, SmartActionSendNow, SmartUrgencyNormal, "Person at the gate", "")
	b.markSent(s)

	// Same target: recorded against the sent one, nothing new.
	ev2 := b.heldEvent(b.tgtA)
	got := b.mustApply(ev2, SmartActionGroup, SmartUrgencyLow, "Same person", s.ID)
	if got.ID != s.ID || got.State != SmartNotificationSent || got.Title != "Person at the gate" {
		t.Fatalf("a joined sent notification must stay as it was sent: %+v", got)
	}
	if d := b.decision(ev2); d.NotificationID != s.ID || d.NotificationState != "sent" || d.Action != SmartActionGroup {
		t.Errorf("decision: %+v", d)
	} else if !d.AfterSent {
		t.Errorf("the log must say this event was added after the notification went out: %+v", d)
	}
	if d := b.decision(ev1); d.AfterSent {
		t.Errorf("the event that was sent is not one added afterwards: %+v", d)
	}
	if b.count("smart_notifications") != 1 {
		t.Fatalf("nothing more should be sent")
	}
	if st := b.states(ev2); st["merged"] != 1 {
		t.Errorf("outbox rows: %v", st)
	}

	// A target the sent one never went to gets a follow-up of its own.
	ev3 := b.heldEvent(b.tgtA, b.tgtB)
	f := b.mustApply(ev3, SmartActionGroup, SmartUrgencyLow, "Still the same person", s.ID)
	if f.ID == s.ID || f.Follows != s.ID || !reflect.DeepEqual(f.TargetIDs, []string{b.tgtB}) ||
		f.State != SmartNotificationPending || !f.SendAt.Equal(b.now) {
		t.Fatalf("follow-up for the new target: %+v", f)
	}
	if d := b.decision(ev3); d.NotificationID != f.ID || d.AfterSent {
		t.Errorf("decision should name the follow-up, which is still to be sent: %+v", d)
	}
}

// The assistant was shown the notification as waiting and chose to add
// the event to it, but the notification went out before the decision
// was carried out. The event still reaches people, in a notification
// that follows the sent one.
func TestSmartApply_GroupIntoOneSentWhileDeciding(t *testing.T) {
	b := newSmartBench(t)
	ctx := context.Background()
	ev1 := b.heldEvent(b.tgtA)
	p := b.mustApply(ev1, SmartActionGroup, SmartUrgencyLow, "Car in the drive", "")
	b.markSent(p)

	ev2 := b.heldEvent(b.tgtA)
	f, err := b.s.SmartNotifications.Apply(ctx, SmartApply{
		Decision: SmartDecision{
			EventID: ev2, CameraID: b.cam, EventKind: "person", OccurredAt: b.now,
			Action: SmartActionGroup, Urgency: SmartUrgencyLow, Title: "Car, then a person", Summary: "Both.",
			Reason: "Same visit.", Model: "model-x",
		},
		GroupID: p.ID, GroupShown: SmartNotificationPending, Now: b.now, Quiet: b.quiet, MaxHold: b.maxHld,
	})
	if err != nil {
		t.Fatal(err)
	}
	if f.ID == p.ID || f.Follows != p.ID || f.State != SmartNotificationPending || f.Title != "Car, then a person" ||
		!reflect.DeepEqual(f.TargetIDs, []string{b.tgtA}) ||
		!f.SendAt.Equal(b.now.Add(b.quiet)) || !f.HoldUntil.Equal(b.now.Add(b.maxHld)) {
		t.Fatalf("want a held follow-up for every target of the event: %+v", f)
	}
	if d := b.decision(ev2); d.NotificationID != f.ID || d.NotificationState != SmartNotificationPending {
		t.Errorf("the decision should name the follow-up: %+v", d)
	}
	if st := b.states(ev2); st["merged"] != 1 {
		t.Errorf("outbox rows: %v", st)
	}
	got, err := b.s.SmartNotifications.Get(ctx, p.ID)
	if err != nil || got.Title != "Car in the drive" || got.State != SmartNotificationSent {
		t.Errorf("the sent notification must stay as it was sent: %+v %v", got, err)
	}
	if due, _ := b.s.SmartNotifications.ListDue(ctx, b.now.Add(b.quiet)); len(due) != 1 || due[0].ID != f.ID {
		t.Errorf("the follow-up should come due after the quiet period: %+v", due)
	}

	// Shown as sent, the assistant knew nothing more would go out.
	ev3 := b.heldEvent(b.tgtA)
	same, err := b.s.SmartNotifications.Apply(ctx, SmartApply{
		Decision: SmartDecision{
			EventID: ev3, CameraID: b.cam, EventKind: "person", OccurredAt: b.now,
			Action: SmartActionGroup, Urgency: SmartUrgencyLow, Title: "Still there", Reason: "Reported.", Model: "model-x",
		},
		GroupID: p.ID, GroupShown: SmartNotificationSent, Now: b.now, Quiet: b.quiet, MaxHold: b.maxHld,
	})
	if err != nil || same.ID != p.ID || b.count("smart_notifications") != 2 {
		t.Fatalf("a group the assistant saw as sent gets nothing more: %+v %v", same, err)
	}
}

// A copy read before a decision changed the notification must not be
// sent: its rows miss the event and the target the decision added.
func TestSmartMarkSent_RefusesAStaleCopy(t *testing.T) {
	b := newSmartBench(t)
	ctx := context.Background()
	ev1 := b.heldEvent(b.tgtA)
	stale := b.mustApply(ev1, SmartActionGroup, SmartUrgencyLow, "Car in the drive", "")

	// A second event joins a moment later, with another target.
	b.now = b.now.Add(3 * time.Second)
	ev2 := b.heldEvent(b.tgtB)
	fresh := b.mustApply(ev2, SmartActionGroup, SmartUrgencyNormal, "Car, then a person", stale.ID)
	if !reflect.DeepEqual(fresh.TargetIDs, []string{b.tgtA, b.tgtB}) {
		t.Fatalf("targets after joining: %v", fresh.TargetIDs)
	}

	row := func(tgt string) *NotificationOutboxRow {
		return &NotificationOutboxRow{ID: uuid.NewString(), TargetID: tgt, Kind: NotificationKindSmart, PayloadJSON: `{}`}
	}
	ok, err := b.s.SmartNotifications.MarkSent(ctx, stale, SmartSentByQuiet, []*NotificationOutboxRow{row(b.tgtA)})
	if err != nil || ok {
		t.Fatalf("a stale copy was sent: %v %v", ok, err)
	}
	var queued int
	if err := b.s.DB.QueryRow(`SELECT COUNT(*) FROM notification_outbox WHERE kind = 'smart'`).Scan(&queued); err != nil || queued != 0 {
		t.Fatalf("a refused send queued %d rows (%v)", queued, err)
	}
	if got, _ := b.s.SmartNotifications.Get(ctx, stale.ID); got.State != SmartNotificationPending || got.Title != "Car, then a person" {
		t.Fatalf("a refused send changed the notification: %+v", got)
	}

	ok, err = b.s.SmartNotifications.MarkSent(ctx, fresh, SmartSentByQuiet, []*NotificationOutboxRow{row(b.tgtA), row(b.tgtB)})
	if err != nil || !ok {
		t.Fatalf("the current copy must be sent: %v %v", ok, err)
	}
}

func TestSmartApply_SendNowIntoSentFollows(t *testing.T) {
	b := newSmartBench(t)
	ev1 := b.heldEvent(b.tgtA)
	s := b.mustApply(ev1, SmartActionSendNow, SmartUrgencyNormal, "Person at the gate", "")
	b.markSent(s)

	ev2 := b.heldEvent(b.tgtA)
	f := b.mustApply(ev2, SmartActionSendNow, SmartUrgencyHigh, "They are climbing the gate", s.ID)
	if f.ID == s.ID || f.Follows != s.ID || f.Urgency != SmartUrgencyHigh || !f.SendAt.Equal(b.now) ||
		!reflect.DeepEqual(f.TargetIDs, []string{b.tgtA}) || f.State != SmartNotificationPending {
		t.Fatalf("follow-up: %+v", f)
	}
}

func TestSmartApply_LateOrUnknownGroupChangesNothing(t *testing.T) {
	b := newSmartBench(t)
	ctx := context.Background()

	// The ordinary notification has gone out already.
	ev := b.heldEvent(b.tgtA)
	if n, err := b.s.NotificationOutbox.ReleaseHeldEvent(ctx, ev); err != nil || n != 1 {
		t.Fatalf("release: %d %v", n, err)
	}
	for _, action := range []string{SmartActionSendNow, SmartActionGroup, SmartActionSuppress} {
		if _, err := b.apply(ev, action, SmartUrgencyHigh, "Too late", ""); !errors.Is(err, ErrSmartLate) {
			t.Errorf("%s: err = %v, want ErrSmartLate", action, err)
		}
	}
	if got := b.states(ev); !reflect.DeepEqual(got, map[string]int{"pending": 1}) {
		t.Errorf("outbox rows changed: %v", got)
	}
	if b.count("smart_notifications") != 0 || b.count("smart_notification_decisions") != 0 {
		t.Errorf("a late decision left rows behind")
	}

	// An event nobody held at all.
	if _, err := b.apply("no-such-event", SmartActionSendNow, SmartUrgencyHigh, "x", ""); !errors.Is(err, ErrSmartLate) {
		t.Errorf("unknown event: %v", err)
	}

	// A group that does not exist: the held rows stay held.
	ev2 := b.heldEvent(b.tgtA)
	if _, err := b.apply(ev2, SmartActionGroup, SmartUrgencyLow, "x", "no-such-notification"); !errors.Is(err, ErrSmartUnknownGroup) {
		t.Errorf("unknown group: %v", err)
	}
	if got := b.states(ev2); !reflect.DeepEqual(got, map[string]int{"held": 1}) {
		t.Errorf("held rows changed: %v", got)
	}
	if b.count("smart_notification_decisions") != 0 {
		t.Errorf("a refused decision was stored")
	}

	if _, err := b.apply(ev2, "passed", "", "", ""); err == nil {
		t.Errorf("Apply accepted an action it cannot carry out")
	}
}

func TestSmartPass_ReleasesAndRecords(t *testing.T) {
	b := newSmartBench(t)
	ctx := context.Background()
	ev := b.heldEvent(b.tgtA, b.tgtB)
	d := &SmartDecision{EventID: ev, CameraID: b.cam, EventKind: "person", OccurredAt: b.now, Reason: "Sent as usual: it failed.", Model: "model-x", DecidedAt: b.now}
	if err := b.s.SmartNotifications.Pass(ctx, d); err != nil {
		t.Fatal(err)
	}
	if got := b.states(ev); !reflect.DeepEqual(got, map[string]int{"pending": 2}) {
		t.Errorf("outbox rows: %v", got)
	}
	claimed, err := b.s.NotificationOutbox.ClaimBatch(ctx, 10)
	if err != nil || len(claimed) != 2 {
		t.Errorf("passed rows must be due at once: %d %v", len(claimed), err)
	}
	got := b.decision(ev)
	if got.Action != SmartActionPassed || got.Reason != "Sent as usual: it failed." || got.NotificationID != "" {
		t.Errorf("decision: %+v", got)
	}
	// Passing again (the rows are gone) is not an error.
	if err := b.s.SmartNotifications.Pass(ctx, d); err != nil {
		t.Errorf("second pass: %v", err)
	}
}

func TestSmartMarkSent_Once(t *testing.T) {
	b := newSmartBench(t)
	ctx := context.Background()
	ev := b.heldEvent(b.tgtA, b.tgtB)
	n := b.mustApply(ev, SmartActionSendNow, SmartUrgencyNormal, "Person", "")
	rows := func() []*NotificationOutboxRow {
		return []*NotificationOutboxRow{
			{ID: uuid.NewString(), TargetID: b.tgtA, Kind: NotificationKindSmart, PayloadJSON: `{"n":1}`},
			{ID: uuid.NewString(), TargetID: b.tgtB, PayloadJSON: `{"n":2}`},
		}
	}
	ok, err := b.s.SmartNotifications.MarkSent(ctx, n, SmartSentByQuiet, rows())
	if err != nil || !ok {
		t.Fatalf("first: %v %v", ok, err)
	}
	ok, err = b.s.SmartNotifications.MarkSent(ctx, n, SmartSentByLimit, rows())
	if err != nil || ok {
		t.Fatalf("second must do nothing: %v %v", ok, err)
	}
	var smartRows int
	if err := b.s.DB.QueryRow(`SELECT COUNT(*) FROM notification_outbox WHERE kind = 'smart' AND state = 'pending' AND event_id IS NULL`).Scan(&smartRows); err != nil || smartRows != 2 {
		t.Errorf("want two delivery rows, got %d (%v)", smartRows, err)
	}
	got, err := b.s.SmartNotifications.Get(ctx, n.ID)
	if err != nil || got.State != SmartNotificationSent || got.SentBy != SmartSentByQuiet || got.SentAt.IsZero() {
		t.Errorf("after sending: %+v %v", got, err)
	}
	if due, _ := b.s.SmartNotifications.ListDue(ctx, b.now.Add(time.Hour)); len(due) != 0 {
		t.Errorf("a sent notification is still due")
	}
	if ok, err := b.s.SmartNotifications.MarkSent(ctx, &SmartNotification{ID: "no-such"}, SmartSentByQuiet, nil); ok || err != nil {
		t.Errorf("unknown id: %v %v", ok, err)
	}
	// A row that names an event is refused before anything is written.
	ev2 := b.heldEvent(b.tgtA)
	n2 := b.mustApply(ev2, SmartActionSendNow, SmartUrgencyNormal, "Other", "")
	if _, err := b.s.SmartNotifications.MarkSent(ctx, n2, SmartSentByQuiet, []*NotificationOutboxRow{
		{ID: uuid.NewString(), TargetID: b.tgtA, Kind: NotificationKindSmart, EventID: ev2, PayloadJSON: `{}`},
	}); err == nil {
		t.Errorf("a combined notification row with an event id was accepted")
	}
	if got, _ := b.s.SmartNotifications.Get(ctx, n2.ID); got.State != SmartNotificationPending {
		t.Errorf("a refused send changed the notification: %+v", got)
	}
}

func TestSmart_RecentListCountPrune(t *testing.T) {
	b := newSmartBench(t)
	ctx := context.Background()
	repo := b.s.SmartNotifications
	start := b.now

	// An old sent one, a recent sent one, a waiting one, a suppressed
	// event and a passed one.
	b.now = start.Add(-2 * time.Hour)
	evOld := b.heldEvent(b.tgtA)
	old := b.mustApply(evOld, SmartActionSendNow, SmartUrgencyLow, "Old", "")
	b.markSent(old)
	if _, err := b.s.DB.Exec(`UPDATE smart_notifications SET sent_at = ? WHERE id = ?`, FormatTime(b.now), old.ID); err != nil {
		t.Fatal(err)
	}

	b.now = start.Add(-3 * time.Minute)
	evSent := b.heldEvent(b.tgtA)
	sent := b.mustApply(evSent, SmartActionSendNow, SmartUrgencyHigh, "Recent", "")
	b.markSent(sent)

	b.now = start.Add(-2 * time.Minute)
	evWait1 := b.heldEvent(b.tgtA)
	wait := b.mustApply(evWait1, SmartActionGroup, SmartUrgencyLow, "Waiting", "")
	b.now = start.Add(-1 * time.Minute)
	evWait2 := b.heldEvent(b.tgtA)
	b.mustApply(evWait2, SmartActionGroup, SmartUrgencyLow, "Waiting, two events", wait.ID)

	b.now = start.Add(-30 * time.Second)
	evSup := b.heldEvent(b.tgtA)
	b.mustApply(evSup, SmartActionSuppress, SmartUrgencyLow, "", "")
	evPass := b.heldEvent(b.tgtA)
	if err := repo.Pass(ctx, &SmartDecision{EventID: evPass, CameraID: b.cam, EventKind: "person", OccurredAt: b.now, Reason: "Sent as usual.", DecidedAt: start}); err != nil {
		t.Fatal(err)
	}

	recent, err := repo.Recent(ctx, start.Add(-10*time.Minute), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(recent) != 2 || recent[0].ID != wait.ID || recent[1].ID != sent.ID {
		t.Fatalf("recent: %+v", recent)
	}
	if len(recent[0].Decisions) != 2 || recent[0].Decisions[0].EventID != evWait1 || recent[0].Decisions[1].EventID != evWait2 {
		t.Errorf("the waiting notification's events: %+v", recent[0].Decisions)
	}
	if one, _ := repo.Recent(ctx, start.Add(-10*time.Minute), 1); len(one) != 1 {
		t.Errorf("limit not kept: %d", len(one))
	}

	all, err := repo.ListDecisions(ctx, SmartDecisionFilter{})
	if err != nil || len(all) != 6 {
		t.Fatalf("all decisions: %d %v", len(all), err)
	}
	if all[0].EventID != evPass || all[1].EventID != evSup || all[5].EventID != evOld {
		t.Errorf("not newest first: %s %s ... %s", all[0].EventID, all[1].EventID, all[5].EventID)
	}
	sup, _ := repo.ListDecisions(ctx, SmartDecisionFilter{Action: SmartActionSuppress})
	if len(sup) != 1 || sup[0].EventID != evSup {
		t.Errorf("filter by action: %+v", sup)
	}
	page, _ := repo.ListDecisions(ctx, SmartDecisionFilter{Before: start.Add(-30 * time.Second), Limit: 2})
	if len(page) != 2 || page[0].EventID != evWait2 || page[1].EventID != evWait1 {
		t.Errorf("before and limit: %+v", page)
	}
	since, _ := repo.ListDecisions(ctx, SmartDecisionFilter{NotBefore: start.Add(-30 * time.Second)})
	if len(since) != 2 {
		t.Errorf("not before: %d", len(since))
	}

	if err := repo.SetDecisionActions(ctx, evSent, []string{"Looked at Driveway live", "Switched the light on at Driveway for 60 s"}); err != nil {
		t.Fatal(err)
	}
	if d := b.decision(evSent); !reflect.DeepEqual(d.Actions, []string{"Looked at Driveway live", "Switched the light on at Driveway for 60 s"}) {
		t.Errorf("actions: %v", d.Actions)
	}
	if d := b.decision(evSup); len(d.Actions) != 0 {
		t.Errorf("actions of another event changed: %v", d.Actions)
	}

	// Sent counts events whose notification went out; the two waiting
	// ones and the passed one are neither.
	nSent, nSup, err := repo.CountSince(ctx, start.Add(-10*time.Minute))
	if err != nil || nSent != 1 || nSup != 1 {
		t.Errorf("counts since ten minutes ago: sent=%d suppressed=%d (%v)", nSent, nSup, err)
	}
	if nSent, _, _ := repo.CountSince(ctx, start.Add(-3*time.Hour)); nSent != 2 {
		t.Errorf("counts since three hours ago: sent=%d", nSent)
	}

	gone, err := repo.PruneOlderThan(ctx, start.Add(-time.Hour))
	if err != nil || gone != 2 {
		t.Fatalf("prune: %d %v", gone, err)
	}
	if n, _ := repo.Get(ctx, old.ID); n != nil {
		t.Errorf("the old notification is still there")
	}
	if left, _ := repo.ListDecisions(ctx, SmartDecisionFilter{}); len(left) != 5 {
		t.Errorf("decisions left: %d", len(left))
	}
	// A notification still waiting is kept however old it is.
	if gone, _ := repo.PruneOlderThan(ctx, start.Add(time.Hour)); gone != 5+1 {
		t.Errorf("second prune removed %d rows", gone)
	}
	if n, _ := repo.Get(ctx, wait.ID); n == nil {
		t.Errorf("a waiting notification was pruned")
	}
}
