package notifications

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bluenviron/mediamtx/internal/events"
	"github.com/bluenviron/mediamtx/internal/store"
)

// fakeGate stands in for the assistant's side of smart notifications.
type fakeGate struct {
	mu      sync.Mutex
	active  bool
	take    bool
	asked   int
	offered []SmartEvent
	sent    []SmartSent
}

func (g *fakeGate) Active() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.asked++
	return g.active
}

func (g *fakeGate) Offer(e SmartEvent) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.offered = append(g.offered, e)
	return g.take
}

func (g *fakeGate) Sent(n SmartSent) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.sent = append(g.sent, n)
}

func (e *testEnv) subscribe(t *testing.T, id, target string) {
	t.Helper()
	if err := e.store.NotificationSubscriptions.Insert(context.Background(), &store.NotificationSubscription{
		ID: id, TargetID: target, QuietHoursStartMinute: -1, QuietHoursEndMinute: -1,
	}); err != nil {
		t.Fatalf("insert subscription: %v", err)
	}
	e.disp.InvalidateCache()
}

// moreEvent stores another event on the golden camera and returns it
// as the bus would carry it.
func moreEvent(t *testing.T, e *testEnv, id, typ string, at time.Time) events.Event {
	t.Helper()
	row := &store.Event{
		ID: id, CameraID: "cam-front", TypeID: typ, Source: "onvif",
		OccurredAt: at, ReceivedAt: at.Add(100 * time.Millisecond), Severity: "warning",
		PayloadJSON: `{"rule":"Drive"}`, ExpiresAt: at.Add(24 * time.Hour),
	}
	if err := e.store.Events.Insert(context.Background(), row); err != nil {
		t.Fatalf("insert event: %v", err)
	}
	return events.Event{
		ID: row.ID, CameraID: row.CameraID, TypeID: row.TypeID, Source: row.Source,
		OccurredAt: row.OccurredAt, ReceivedAt: row.ReceivedAt, Severity: row.Severity,
		PayloadJSON: json.RawMessage(row.PayloadJSON),
	}
}

func rowsByState(t *testing.T, e *testEnv) map[string][]*store.NotificationOutboxRow {
	t.Helper()
	out := map[string][]*store.NotificationOutboxRow{}
	for _, r := range outboxRows(t, e) {
		out[r.State] = append(out[r.State], r)
	}
	return out
}

func decide(ev events.Event, action, urgency, title, summary string) store.SmartDecision {
	return store.SmartDecision{
		EventID: ev.ID, CameraID: ev.CameraID, EventKind: ev.TypeID, OccurredAt: ev.OccurredAt,
		Action: action, Urgency: urgency, Title: title, Summary: summary,
		Reason: "Test.", Model: "model-x",
	}
}

func noMoreRequests(t *testing.T, ch chan capturedRequest) {
	t.Helper()
	select {
	case r := <-ch:
		t.Errorf("an unexpected delivery arrived: %s", r.Body)
	case <-time.After(150 * time.Millisecond):
	}
}

// With a gate that says it is not active (the switch is off, or the
// assistant is not ready) an event delivery is the same bytes as with
// no gate at all, and the gate is never offered anything.
func TestGolden_EventWebhookUnchangedWithInactiveGate(t *testing.T) {
	e := newTestEnv(t)
	gate := &fakeGate{active: false, take: true}
	e.disp.SetSmartGate(gate)
	srv, got := captureServer(t, http.StatusNoContent)
	e.addWebhookTarget(t, "tgt-hook", srv.URL, "topsecret", true)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.subscribe(t, "sub-1", "tgt-hook")
	ev := goldenEvent(t, e)
	e.disp.handleEvent(ctx, ev)
	if rows := rowsByState(t, e); len(rows["pending"]) != 1 || len(rows) != 1 {
		t.Fatalf("the row should be an ordinary pending one: %v", rows)
	}
	go e.disp.runOutbox(ctx)

	req := waitRequest(t, got)
	delivery := req.Header.Get("X-Raikada-Delivery")
	body := strings.ReplaceAll(string(req.Body), delivery, "DELIVERY-ID")
	checkGolden(t, "event_webhook.golden.json", []byte(body))
	if h := req.Header.Get("X-Raikada-Event"); h != "person" {
		t.Errorf("X-Raikada-Event = %q, want person", h)
	}
	if want := signBody([]byte("topsecret"), req.Body); req.Header.Get("X-Raikada-Signature") != want {
		t.Errorf("signature does not verify")
	}
	if gate.asked != 1 || len(gate.offered) != 0 {
		t.Errorf("an inactive gate was asked %d times and offered %d events", gate.asked, len(gate.offered))
	}
}

// An active gate: the rows are held, not delivered, and the event is
// offered once with each target once.
func TestSmartGate_HoldsAndOffersOncePerEvent(t *testing.T) {
	e := newTestEnv(t)
	gate := &fakeGate{active: true, take: true}
	e.disp.SetSmartGate(gate)
	srv, got := captureServer(t, http.StatusOK)
	e.addWebhookTarget(t, "tgt-a", srv.URL, "s", true)
	e.addWebhookTarget(t, "tgt-b", srv.URL, "s", true)
	e.subscribe(t, "sub-1", "tgt-a")
	e.subscribe(t, "sub-2", "tgt-b")
	e.subscribe(t, "sub-3", "tgt-a") // a second subscription of the same target
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ev := goldenEvent(t, e)
	before := time.Now()
	e.disp.handleEvent(ctx, ev)

	rows := rowsByState(t, e)
	// One row per target: the second subscription of tgt-a adds none.
	if len(rows["held"]) != 2 || len(rows) != 1 {
		t.Fatalf("want two held rows, one per target, got %v", rows)
	}
	if len(gate.offered) != 1 {
		t.Fatalf("offered %d times, want once", len(gate.offered))
	}
	o := gate.offered[0]
	targets := append([]string(nil), o.TargetIDs...)
	if len(targets) != 2 || !((targets[0] == "tgt-a" && targets[1] == "tgt-b") || (targets[0] == "tgt-b" && targets[1] == "tgt-a")) {
		t.Errorf("targets offered: %v", o.TargetIDs)
	}
	if o.Event.ID != ev.ID || o.Camera == nil || o.Camera.ID != "cam-front" || o.Type == nil || o.Type.ID != "person" || len(o.Detections) != 0 {
		t.Errorf("offered event: %+v", o)
	}
	if o.ReleaseAt.Before(before.Add(SmartMaxWait)) || o.ReleaseAt.After(time.Now().Add(SmartMaxWait)) {
		t.Errorf("release time %s is not %s after the event was handled", o.ReleaseAt, SmartMaxWait)
	}
	for _, r := range rows["held"] {
		if !r.NextAttemptAt.Equal(o.ReleaseAt.Truncate(time.Millisecond)) {
			t.Errorf("held row is due at %s, want the release time %s", r.NextAttemptAt, o.ReleaseAt)
		}
	}
	go e.disp.runOutbox(ctx)
	noMoreRequests(t, got)
}

// An event nobody subscribed to is not offered, and events a person
// makes in the client are never held.
func TestSmartGate_NothingToHold(t *testing.T) {
	e := newTestEnv(t)
	gate := &fakeGate{active: true, take: true}
	e.disp.SetSmartGate(gate)
	ctx := context.Background()
	ev := goldenEvent(t, e)
	e.disp.handleEvent(ctx, ev)
	if len(gate.offered) != 0 || len(outboxRows(t, e)) != 0 {
		t.Fatalf("an event with no subscription was offered or queued")
	}

	e.addWebhookTarget(t, "tgt-a", "https://a.invalid", "s", true)
	e.subscribe(t, "sub-1", "tgt-a")
	at := time.Date(2026, 12, 2, 21, 5, 0, 0, time.UTC)
	for _, typ := range []string{"bookmark", "talk"} {
		e.disp.handleEvent(ctx, moreEvent(t, e, "ev-"+typ, typ, at))
	}
	rows := rowsByState(t, e)
	if len(rows["pending"]) != 2 || len(rows) != 1 {
		t.Errorf("a bookmark and a talk must be ordinary pending rows: %v", rows)
	}
	if len(gate.offered) != 0 {
		t.Errorf("a bookmark or a talk was offered to the assistant")
	}
}

// A gate that does not take the event (its queue is full): the
// notification goes out at once and is the ordinary one.
func TestSmartGate_NotTakenIsSentAtOnce(t *testing.T) {
	e := newTestEnv(t)
	gate := &fakeGate{active: true, take: false}
	e.disp.SetSmartGate(gate)
	srv, got := captureServer(t, http.StatusNoContent)
	e.addWebhookTarget(t, "tgt-hook", srv.URL, "topsecret", true)
	e.subscribe(t, "sub-1", "tgt-hook")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.disp.handleEvent(ctx, goldenEvent(t, e))
	if len(gate.offered) != 1 {
		t.Fatalf("offered %d times", len(gate.offered))
	}
	go e.disp.runOutbox(ctx)
	req := waitRequest(t, got)
	body := strings.ReplaceAll(string(req.Body), req.Header.Get("X-Raikada-Delivery"), "DELIVERY-ID")
	checkGolden(t, "event_webhook.golden.json", []byte(body))
}

// The gate takes the event and then never answers. Nothing goes out
// before the limit; after it the ordinary notification does, byte for
// byte what it would have been.
func TestSmartGate_HeldRowsGoOutAfterTheLimit(t *testing.T) {
	e := newTestEnv(t)
	gate := &fakeGate{active: true, take: true}
	e.disp.SetSmartGate(gate)
	srv, got := captureServer(t, http.StatusNoContent)
	e.addWebhookTarget(t, "tgt-hook", srv.URL, "topsecret", true)
	e.subscribe(t, "sub-1", "tgt-hook")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.disp.handleEvent(ctx, goldenEvent(t, e))
	release := gate.offered[0].ReleaseAt
	go e.disp.runOutbox(ctx)

	e.disp.smartTick(ctx, release.Add(-time.Second))
	if rows := rowsByState(t, e); len(rows["held"]) != 1 {
		t.Fatalf("released before the limit: %v", rows)
	}
	noMoreRequests(t, got)

	e.disp.smartTick(ctx, release.Add(time.Second))
	req := waitRequest(t, got)
	delivery := req.Header.Get("X-Raikada-Delivery")
	body := strings.ReplaceAll(string(req.Body), delivery, "DELIVERY-ID")
	checkGolden(t, "event_webhook.golden.json", []byte(body))
	if h := req.Header.Get("X-Raikada-Event"); h != "person" {
		t.Errorf("X-Raikada-Event = %q", h)
	}
	if want := signBody([]byte("topsecret"), req.Body); req.Header.Get("X-Raikada-Signature") != want {
		t.Errorf("signature does not verify")
	}
	waitState(t, e, delivery, "delivered")
	if len(gate.sent) != 0 {
		t.Errorf("an ordinary notification was reported as a combined one")
	}

	// A decision that arrives now is too late and changes nothing.
	ev := gate.offered[0].Event
	_, err := e.disp.ApplySmartDecision(ctx, store.SmartApply{
		Decision: decide(ev, store.SmartActionSuppress, "low", "", ""), Now: time.Now(),
	})
	if !errors.Is(err, store.ErrSmartLate) {
		t.Errorf("late decision: %v", err)
	}
}

// smartGoldenEnv is two events on one camera, both held for one
// webhook target, with the recorder's address and time zone set.
func smartGoldenEnv(t *testing.T) (e *testEnv, gate *fakeGate, got chan capturedRequest, ev1, ev2 events.Event) {
	t.Helper()
	e = newTestEnv(t)
	gate = &fakeGate{active: true, take: true}
	e.disp.SetSmartGate(gate)
	srv, got := captureServer(t, http.StatusNoContent)
	e.addWebhookTarget(t, "tgt-hook", srv.URL, "topsecret", true)
	e.subscribe(t, "sub-1", "tgt-hook")
	setSetting(t, e, "external_url", "https://nvr.example.net:9997")
	setSetting(t, e, "timezone", "Europe/Zurich")
	ev1 = goldenEvent(t, e)
	ev2 = moreEvent(t, e, "ev-0002", "vehicle", time.Date(2026, 12, 2, 21, 4, 19, 0, time.UTC))
	ctx := context.Background()
	e.disp.handleEvent(ctx, ev1)
	e.disp.handleEvent(ctx, ev2)
	if rows := rowsByState(t, e); len(rows["held"]) != 2 {
		t.Fatalf("want both events held: %v", rows)
	}
	return e, gate, got, ev1, ev2
}

const (
	smartGoldenTitle   = `Person, then a car at "Front door" <1>`
	smartGoldenSummary = "A person walked up to the front door & waited.\nA car then pulled into the drive."
)

// TestGolden_SmartWebhookAndEmail pins what a receiver gets for a
// combined notification, and the email made from the same payload.
func TestGolden_SmartWebhookAndEmail(t *testing.T) {
	e, gate, got, ev1, ev2 := smartGoldenEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	now := time.Now()

	// The first event is held to see what follows.
	out, err := e.disp.ApplySmartDecision(ctx, store.SmartApply{
		Decision: decide(ev1, store.SmartActionGroup, "low", "Person at the front door", "A person walked up."),
		Now:      now, Quiet: 20 * time.Second, MaxHold: time.Minute,
	})
	if err != nil || out.Notification == nil || out.Sent != nil || out.Notification.State != store.SmartNotificationPending {
		t.Fatalf("group: %+v %v", out, err)
	}
	id := out.Notification.ID

	// The second makes it worth sending now, as one message.
	out, err = e.disp.ApplySmartDecision(ctx, store.SmartApply{
		Decision: decide(ev2, store.SmartActionSendNow, "high", smartGoldenTitle, smartGoldenSummary),
		GroupID:  id, Now: now.Add(3 * time.Second), Quiet: 20 * time.Second, MaxHold: time.Minute,
	})
	if err != nil || out.Sent == nil || out.Notification.ID != id || out.Notification.State != store.SmartNotificationSent {
		t.Fatalf("send_now: %+v %v", out, err)
	}
	want := SmartSent{NotificationID: id, Urgency: "high", Title: smartGoldenTitle, Model: "model-x", Events: 2, Targets: 1, SentBy: "decision"}
	if *out.Sent != want {
		t.Errorf("sent report\n got %+v\nwant %+v", *out.Sent, want)
	}
	if len(gate.sent) != 0 {
		t.Errorf("a notification the decision sent is reported by ApplySmartDecision, not through the gate")
	}

	go e.disp.runOutbox(ctx)
	req := waitRequest(t, got)
	delivery := req.Header.Get("X-Raikada-Delivery")
	if delivery == "" {
		t.Fatal("the delivery id header is missing")
	}
	if h := req.Header.Get("X-Raikada-Event"); h != "notification.smart" {
		t.Errorf("X-Raikada-Event = %q", h)
	}
	if h := req.Header.Get("Content-Type"); h != "application/json" {
		t.Errorf("Content-Type = %q", h)
	}
	if want := signBody([]byte("topsecret"), req.Body); req.Header.Get("X-Raikada-Signature") != want {
		t.Errorf("signature does not verify with the target's secret")
	}
	// The delivery id and the notification id are random.
	body := strings.ReplaceAll(string(req.Body), delivery, "DELIVERY-ID")
	body = strings.ReplaceAll(body, id, "NOTIFICATION-ID")
	checkGolden(t, "smart_webhook.golden.json", []byte(body))

	row := waitState(t, e, delivery, "delivered")
	if row.Kind != store.NotificationKindSmart || row.EventID != "" {
		t.Errorf("delivery row: %+v", row)
	}
	// The two ordinary notifications are never delivered.
	noMoreRequests(t, got)
	if rows := rowsByState(t, e); len(rows["merged"]) != 2 || len(rows["delivered"]) != 1 || len(rows) != 2 {
		t.Errorf("outbox after sending: %v", rows)
	}

	var p SmartPayload
	if err := json.Unmarshal([]byte(body), &p); err != nil {
		t.Fatal(err)
	}
	if p.Schema != SmartPayloadSchema || p.Kind != "smart" || p.Type != SmartEventName || p.Notification.EventCount != 2 ||
		len(p.Notification.Events) != 2 || p.Notification.Events[0].ID != "ev-0001" || p.Notification.Events[1].ID != "ev-0002" ||
		p.Notification.Path != "#/alerts" || p.Notification.URL != "https://nvr.example.net:9997/#/alerts" {
		t.Errorf("payload: %+v", p)
	}
	subject, html, err := RenderSmartEmail(&p)
	if err != nil {
		t.Fatal(err)
	}
	checkGolden(t, "smart_email.golden.txt", []byte(subject+"\n"+html))
	for _, bad := range []string{`"Front door" <1>`, "& waited"} {
		if strings.Contains(html, bad) {
			t.Errorf("the mail contains %q unescaped", bad)
		}
	}

	// Sending again does nothing: one notification, one delivery.
	e.disp.smartTick(ctx, time.Now().Add(time.Hour))
	noMoreRequests(t, got)
}

// A notification the assistant chose to hold is in the database with
// its time. A recorder that restarts sends it when that time comes,
// with no model involved.
func TestSmart_PendingIsSentByTheTickerAfterARestart(t *testing.T) {
	e, _, got, ev1, _ := smartGoldenEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	now := time.Now()
	out, err := e.disp.ApplySmartDecision(ctx, store.SmartApply{
		Decision: decide(ev1, store.SmartActionGroup, "low", "Person at the front door", "A person walked up."),
		Now:      now, Quiet: 20 * time.Second, MaxHold: time.Minute,
	})
	if err != nil || out.Sent != nil {
		t.Fatalf("group: %+v %v", out, err)
	}

	// The "restart": a new dispatcher on the same database. Its gate
	// is not ready, as after a start with the assistant unreachable.
	svc := events.NewService(e.store.Events, e.store.EventRetention, nil, events.NewBus())
	gate := &fakeGate{}
	d2 := NewDispatcher(e.store, e.vault, svc, e.disp.site, e.disp.signURL, nil)
	d2.SetSmartGate(gate)
	go d2.runOutbox(ctx)

	d2.smartTick(ctx, now.Add(10*time.Second))
	noMoreRequests(t, got)
	if n, _ := e.store.SmartNotifications.Get(ctx, out.Notification.ID); n.State != store.SmartNotificationPending {
		t.Fatalf("sent before its quiet period ended: %+v", n)
	}

	// Past the quiet period, and past the limit of the second event,
	// which is still held with nobody deciding: the combined one goes
	// out, and the undecided event goes out as itself.
	d2.smartTick(ctx, now.Add(21*time.Second))
	byEvent := map[string]capturedRequest{}
	for i := 0; i < 2; i++ {
		r := waitRequest(t, got)
		byEvent[r.Header.Get("X-Raikada-Event")] = r
	}
	if _, ok := byEvent["vehicle"]; !ok {
		t.Errorf("the undecided event should go out as an ordinary notification: %v", byEvent)
	}
	req, ok := byEvent["notification.smart"]
	if !ok {
		t.Fatalf("the waiting notification was not sent")
	}
	var p SmartPayload
	if err := json.Unmarshal(req.Body, &p); err != nil {
		t.Fatal(err)
	}
	if p.Notification.ID != out.Notification.ID || p.Notification.Title != "Person at the front door" ||
		p.Notification.Urgency != "low" || p.Notification.EventCount != 1 || p.Notification.Follows != "" {
		t.Errorf("payload: %+v", p.Notification)
	}
	n, _ := e.store.SmartNotifications.Get(ctx, out.Notification.ID)
	if n.State != store.SmartNotificationSent || n.SentBy != store.SmartSentByQuiet {
		t.Errorf("after the tick: %+v", n)
	}
	// The timer path reports through the gate so it is audited.
	want := []SmartSent{{NotificationID: n.ID, Urgency: "low", Title: "Person at the front door", Model: "model-x", Events: 1, Targets: 1, SentBy: "quiet"}}
	if !reflect.DeepEqual(gate.sent, want) {
		t.Errorf("reported\n got %+v\nwant %+v", gate.sent, want)
	}
}

// Why a notification went out on the timer: the quiet period ended, or
// it had been held as long as anything may be.
func TestSmart_SentByLimit(t *testing.T) {
	e, gate, _, ev1, ev2 := smartGoldenEnv(t)
	ctx := context.Background()
	now := time.Now()
	out, err := e.disp.ApplySmartDecision(ctx, store.SmartApply{
		Decision: decide(ev1, store.SmartActionGroup, "low", "One", ""), Now: now, Quiet: 20 * time.Second, MaxHold: 30 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.disp.ApplySmartDecision(ctx, store.SmartApply{
		Decision: decide(ev2, store.SmartActionGroup, "normal", "Two", ""), GroupID: out.Notification.ID,
		Now: now.Add(15 * time.Second), Quiet: 20 * time.Second, MaxHold: 30 * time.Second,
	}); err != nil {
		t.Fatal(err)
	}
	e.disp.flushSmart(ctx, now.Add(29*time.Second))
	if len(gate.sent) != 0 {
		t.Fatalf("sent before the limit")
	}
	e.disp.flushSmart(ctx, now.Add(30*time.Second))
	if len(gate.sent) != 1 || gate.sent[0].SentBy != store.SmartSentByLimit || gate.sent[0].Events != 2 || gate.sent[0].Urgency != "normal" {
		t.Errorf("reported: %+v", gate.sent)
	}
}

// The ticker read a waiting notification as due, and before it marked
// it sent a decision added a second event to it. The copy the ticker
// holds is not sent; the notification goes out later with both events.
func TestSmart_AStaleCopyIsNotSent(t *testing.T) {
	e, gate, _, ev1, ev2 := smartGoldenEnv(t)
	ctx := context.Background()
	now := time.Now()
	out, err := e.disp.ApplySmartDecision(ctx, store.SmartApply{
		Decision: decide(ev1, store.SmartActionGroup, "low", "One", ""), Now: now, Quiet: 20 * time.Second, MaxHold: time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	due, err := e.store.SmartNotifications.ListDue(ctx, now.Add(20*time.Second))
	if err != nil || len(due) != 1 || due[0].ID != out.Notification.ID {
		t.Fatalf("due: %+v %v", due, err)
	}
	if _, err := e.disp.ApplySmartDecision(ctx, store.SmartApply{
		Decision: decide(ev2, store.SmartActionGroup, "normal", "Two", ""), GroupID: out.Notification.ID,
		GroupShown: store.SmartNotificationPending,
		Now:        now.Add(20 * time.Second), Quiet: 20 * time.Second, MaxHold: time.Minute,
	}); err != nil {
		t.Fatal(err)
	}

	sent, err := e.disp.sendSmart(ctx, due[0], store.SmartSentByQuiet)
	if err != nil || sent != nil {
		t.Fatalf("the copy read before the decision was sent: %+v %v", sent, err)
	}
	if rows := rowsByState(t, e); len(rows["pending"]) != 0 {
		t.Fatalf("a refused send queued rows: %v", rows)
	}
	if n, _ := e.store.SmartNotifications.Get(ctx, out.Notification.ID); n.State != store.SmartNotificationPending {
		t.Fatalf("the notification should still be waiting: %+v", n)
	}

	e.disp.flushSmart(ctx, now.Add(40*time.Second))
	if len(gate.sent) != 1 || gate.sent[0].Events != 2 || gate.sent[0].Title != "Two" || gate.sent[0].Urgency != "normal" {
		t.Errorf("reported: %+v", gate.sent)
	}
}

// A target switched off since is left out, an event removed since is
// left out of the list but still counted, and a follow-up says which
// notification it adds to.
func TestSmart_DisabledTargetGoneEventAndFollows(t *testing.T) {
	e, _, _, ev1, ev2 := smartGoldenEnv(t)
	ctx := context.Background()
	e.addWebhookTarget(t, "tgt-b", "https://b.invalid", "s", true)
	e.subscribe(t, "sub-2", "tgt-b")
	ev3 := moreEvent(t, e, "ev-0003", "person", time.Date(2026, 12, 2, 21, 5, 0, 0, time.UTC))
	e.disp.handleEvent(ctx, ev3)
	now := time.Now()

	first, err := e.disp.ApplySmartDecision(ctx, store.SmartApply{
		Decision: decide(ev1, store.SmartActionGroup, "low", "One", ""), Now: now, Quiet: 20 * time.Second, MaxHold: time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	id := first.Notification.ID
	if _, err := e.disp.ApplySmartDecision(ctx, store.SmartApply{
		Decision: decide(ev3, store.SmartActionGroup, "low", "Two", ""), GroupID: id, Now: now, Quiet: 20 * time.Second, MaxHold: time.Minute,
	}); err != nil {
		t.Fatal(err)
	}
	// ev3 went to both targets; one is switched off and ev1 is removed
	// before the notification goes out.
	if err := e.store.NotificationTargets.SetEnabled(ctx, "tgt-b", false); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.DB.ExecContext(ctx, `DELETE FROM events WHERE id = ?`, ev1.ID); err != nil {
		t.Fatal(err)
	}
	e.disp.flushSmart(ctx, now.Add(time.Minute))

	var payloads []SmartPayload
	for _, r := range outboxRows(t, e) {
		if r.Kind != store.NotificationKindSmart {
			continue
		}
		if r.TargetID != "tgt-hook" {
			t.Errorf("queued for %s, which is switched off", r.TargetID)
		}
		var p SmartPayload
		if err := json.Unmarshal([]byte(r.PayloadJSON), &p); err != nil {
			t.Fatal(err)
		}
		payloads = append(payloads, p)
	}
	if len(payloads) != 1 {
		t.Fatalf("want one delivery, got %d", len(payloads))
	}
	n := payloads[0].Notification
	if n.EventCount != 2 || len(n.Events) != 1 || n.Events[0].ID != "ev-0003" {
		t.Errorf("events: count=%d list=%+v", n.EventCount, n.Events)
	}
	if _, zone := n.Events[0].OccurredAt.Zone(); zone != 3600 {
		t.Errorf("event time should carry the recorder's zone (+01:00), got offset %d", zone)
	}

	// A later event that makes it more serious follows the sent one.
	out, err := e.disp.ApplySmartDecision(ctx, store.SmartApply{
		Decision: decide(ev2, store.SmartActionSendNow, "high", "Now it matters", ""), GroupID: id, Now: time.Now(),
	})
	if err != nil || out.Sent == nil || out.Notification.ID == id {
		t.Fatalf("follow-up: %+v %v", out, err)
	}
	rows, _ := e.store.NotificationOutbox.ListRecent(ctx, 1)
	var raw map[string]json.RawMessage
	var body map[string]json.RawMessage
	_ = json.Unmarshal([]byte(rows[0].PayloadJSON), &raw)
	_ = json.Unmarshal(raw["notification"], &body)
	if string(body["follows"]) != `"`+id+`"` {
		t.Errorf("follows = %s, want %q", body["follows"], id)
	}
	for _, k := range []string{"id", "urgency", "title", "summary", "event_count", "events", "path", "url"} {
		if _, ok := body[k]; !ok {
			t.Errorf("notification.%s is missing from the body", k)
		}
	}
	// The first one had no "follows" key at all.
	var firstRaw, firstBody map[string]json.RawMessage
	_ = json.Unmarshal([]byte(mustJSON(t, payloads[0])), &firstRaw)
	_ = json.Unmarshal(firstRaw["notification"], &firstBody)
	if _, ok := firstBody["follows"]; ok {
		t.Errorf("a notification that follows nothing carries the key")
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// A combined notification by email: the retry rules of every other
// kind, a subject that cannot start a new header, and escaped text.
func TestSmart_Email(t *testing.T) {
	e := newTestEnv(t)
	gate := &fakeGate{active: true, take: true}
	e.disp.SetSmartGate(gate)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := e.store.NotificationTargets.Insert(ctx, &store.NotificationTarget{
		ID: "tgt-mail", Kind: "email", Name: "Ops", EmailAddress: "ops@example.net", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	e.subscribe(t, "sub-1", "tgt-mail")
	setSetting(t, e, "smtp_host", "smtp.example.net")
	setSetting(t, e, "smtp_from_address", "nvr@example.net")
	mails := make(chan sentMail, 4)
	var mu sync.Mutex
	fail := true
	e.disp.sendEmail = func(_ context.Context, s SMTPSettings, recipient, subject, html string) error {
		mu.Lock()
		defer mu.Unlock()
		if fail {
			fail = false
			return errors.New("connection refused")
		}
		mails <- sentMail{s, recipient, subject, html}
		return nil
	}
	ev := goldenEvent(t, e)
	e.disp.handleEvent(ctx, ev)
	title := "Jemand an der Tür <b>jetzt</b>\r\nBcc: evil@example.net"
	out, err := e.disp.ApplySmartDecision(ctx, store.SmartApply{
		Decision: decide(ev, store.SmartActionSendNow, "high", title, "Line one <i>x</i>.\nLine two."), Now: time.Now(),
	})
	if err != nil || out.Sent == nil {
		t.Fatalf("send_now: %+v %v", out, err)
	}
	go e.disp.runOutbox(ctx)

	var id string
	deadline := time.Now().Add(10 * time.Second)
	for id == "" {
		for _, r := range outboxRows(t, e) {
			if r.Kind == store.NotificationKindSmart && r.Attempts == 1 && r.State == "pending" && strings.Contains(r.LastError, "connection refused") {
				id = r.ID
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("a failed mail was not put back for another attempt")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := e.store.NotificationOutbox.Reset(ctx, id); err != nil {
		t.Fatal(err)
	}
	var m sentMail
	select {
	case m = <-mails:
	case <-time.After(10 * time.Second):
		t.Fatal("no mail was sent")
	}
	waitState(t, e, id, "delivered")
	if m.recipient != "ops@example.net" {
		t.Errorf("sent to %q", m.recipient)
	}
	if strings.ContainsAny(m.subject, "\r\n") || !strings.HasPrefix(m.subject, "=?utf-8?q?") {
		t.Errorf("the subject must be one encoded line: %q", m.subject)
	}
	for _, bad := range []string{"<b>jetzt</b>", "<i>x</i>"} {
		if strings.Contains(m.html, bad) {
			t.Errorf("the mail contains %q unescaped", bad)
		}
	}
	for _, want := range []string{
		"Jemand an der Tür &lt;b&gt;jetzt&lt;/b&gt;",
		"Line one &lt;i&gt;x&lt;/i&gt;.\nLine two.",
		"Smart notifications sent this.",
		"Front door &lt;1&gt;",
	} {
		if !strings.Contains(m.html, want) {
			t.Errorf("the mail lacks %q:\n%s", want, m.html)
		}
	}
	if strings.Contains(m.html, "Open alerts") {
		t.Errorf("a link was shown although the recorder does not know its address")
	}
}

func TestRenderSmartEmail_SubjectAndUnsafeLink(t *testing.T) {
	p := &SmartPayload{
		Site: SitePayload{Name: "Home"},
		Notification: SmartBody{
			Title: "Car at the gate", Urgency: "normal", EventCount: 25, URL: "javascript:alert(1)",
			Events: []SmartEventItem{{EventPayload: EventPayload{Type: "vehicle", Camera: CameraPayload{Name: "gate"}}, SnapshotURL: "javascript:alert(2)"}},
		},
	}
	subject, html, err := RenderSmartEmail(p)
	if err != nil {
		t.Fatal(err)
	}
	if subject != "[Home] Car at the gate" {
		t.Errorf("subject = %q", subject)
	}
	if strings.Contains(html, "javascript:") {
		t.Errorf("a script link reached the mail:\n%s", html)
	}
	for _, want := range []string{"<td>gate</td>", "<td>vehicle</td>", "24 more events are not listed.", "Smart notifications combined 25 events into this message."} {
		if !strings.Contains(html, want) {
			t.Errorf("the mail lacks %q:\n%s", want, html)
		}
	}
	p.Notification.Urgency = "high"
	if subject, _, _ := RenderSmartEmail(p); subject != "[Home] Urgent: Car at the gate" {
		t.Errorf("urgent subject = %q", subject)
	}
}

func TestSmartLink(t *testing.T) {
	if p, u := SmartLink(""); p != "#/alerts" || u != "" {
		t.Errorf("no address: %q %q", p, u)
	}
	if p, u := SmartLink(" https://nvr.example.net:9997/ "); p != "#/alerts" || u != "https://nvr.example.net:9997/#/alerts" {
		t.Errorf("with address: %q %q", p, u)
	}
}
