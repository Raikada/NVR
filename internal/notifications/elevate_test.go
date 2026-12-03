package notifications

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/bluenviron/mediamtx/internal/store"
)

// deliveredBody runs one event of the given type through a dispatcher
// whose gate is active or not, and returns the webhook body with the
// delivery id replaced, the env and the gate.
func deliveredBody(t *testing.T, typ string, active bool) (string, *testEnv, *fakeGate) {
	t.Helper()
	e := newTestEnv(t)
	gate := &fakeGate{active: active, take: true}
	e.disp.SetSmartGate(gate)
	// Local detection is on but has no recent picture of the camera, so
	// a motion event does not wait for it either.
	asked := 0
	e.disp.SetDetectionSource(func(string, time.Time) json.RawMessage {
		asked++
		return nil
	})
	srv, got := captureServer(t, http.StatusNoContent)
	e.addWebhookTarget(t, "tgt-hook", srv.URL, "topsecret", true)
	e.subscribe(t, "sub-1", "tgt-hook")
	goldenEvent(t, e) // the camera
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ev := moreEvent(t, e, "ev-"+typ, typ, time.Date(2026, 12, 3, 9, 30, 0, 0, time.UTC))

	before := time.Now().UTC().Add(-time.Millisecond)
	e.disp.handleEvent(ctx, ev)
	rows := rowsByState(t, e)
	if len(rows["pending"]) != 1 || len(rows) != 1 {
		t.Fatalf("%s: the row should be an ordinary pending one, not held: %v", typ, rows)
	}
	if due := rows["pending"][0].NextAttemptAt; due.Before(before) || due.After(time.Now().Add(time.Second)) {
		t.Errorf("%s: the row is due at %s, want now", typ, due)
	}
	if len(gate.offered) != 0 {
		t.Errorf("%s: the event was offered to the assistant", typ)
	}
	// Only a motion event asks whether local detection is watching the
	// camera; nothing is asked on behalf of the assistant.
	wantAsked := 0
	if typ == "motion" {
		wantAsked = 1
	}
	if asked != wantAsked {
		t.Errorf("%s: local detection was asked %d times, want %d", typ, asked, wantAsked)
	}

	go e.disp.runOutbox(ctx)
	req := waitRequest(t, got)
	if h := req.Header.Get("X-Raikada-Event"); h != typ {
		t.Errorf("X-Raikada-Event = %q, want %s", h, typ)
	}
	if want := signBody([]byte("topsecret"), req.Body); req.Header.Get("X-Raikada-Signature") != want {
		t.Errorf("%s: signature does not verify", typ)
	}
	noMoreRequests(t, got)
	return strings.ReplaceAll(string(req.Body), req.Header.Get("X-Raikada-Delivery"), "DELIVERY-ID"), e, gate
}

// Plain motion and a camera going offline or coming back are never
// held for the assistant. With smart notifications on, their
// notification is the same bytes at the same time as with it off, the
// event is not offered, and the triage log says why.
func TestSmartGate_NotElevatedGoesOutAsUsual(t *testing.T) {
	for _, typ := range []string{"motion", "camera_offline", "camera_online"} {
		t.Run(typ, func(t *testing.T) {
			off, eOff, _ := deliveredBody(t, typ, false)
			on, eOn, _ := deliveredBody(t, typ, true)
			if on != off {
				t.Errorf("the delivery changed with smart notifications on.\n on: %s\noff: %s", on, off)
			}
			if !strings.Contains(on, `"type":"`+typ+`"`) {
				t.Errorf("not the ordinary event payload: %s", on)
			}

			ctx := context.Background()
			d, err := eOn.store.SmartNotifications.GetDecision(ctx, "ev-"+typ)
			if err != nil || d == nil {
				t.Fatalf("no decision was recorded: %v %v", d, err)
			}
			if d.Action != store.SmartActionPassed || d.Reason != SmartPassedNotElevated || d.Model != "" ||
				d.NotificationID != "" || d.CameraID != "cam-front" || d.EventKind != typ ||
				!d.OccurredAt.Equal(time.Date(2026, 12, 3, 9, 30, 0, 0, time.UTC)) {
				t.Errorf("decision: %+v", d)
			}
			// With the gate inactive nothing is recorded at all.
			if d, err := eOff.store.SmartNotifications.GetDecision(ctx, "ev-"+typ); err != nil || d != nil {
				t.Errorf("a decision was recorded with smart notifications off: %+v %v", d, err)
			}
		})
	}
}

func TestSmartPassedNotElevatedText(t *testing.T) {
	const want = "Sent as usual: motion and camera online or offline events are not shown to the assistant."
	if SmartPassedNotElevated != want {
		t.Errorf("SmartPassedNotElevated = %q", SmartPassedNotElevated)
	}
}

// No decision is recorded for an event nobody subscribed to, nor for
// one a person made in the client, and an event the assistant made
// itself is never offered back to it.
func TestSmartGate_NotElevatedRecordsOnlyWhatWasQueued(t *testing.T) {
	e := newTestEnv(t)
	gate := &fakeGate{active: true, take: true}
	e.disp.SetSmartGate(gate)
	ctx := context.Background()
	goldenEvent(t, e)
	at := time.Date(2026, 12, 3, 9, 30, 0, 0, time.UTC)
	decisions := func() int {
		t.Helper()
		var n int
		if err := e.store.DB.QueryRow(`SELECT COUNT(*) FROM smart_notification_decisions`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// No subscription: nothing queued, nothing recorded.
	e.disp.handleEvent(ctx, moreEvent(t, e, "ev-motion-nobody", "motion", at))
	if len(outboxRows(t, e)) != 0 || decisions() != 0 || len(gate.offered) != 0 {
		t.Fatalf("a motion event nobody subscribed to left something behind")
	}

	// A subscription that does not match (another kind): the same.
	e.addWebhookTarget(t, "tgt-a", "https://a.invalid", "s", true)
	if err := e.store.NotificationSubscriptions.Insert(ctx, &store.NotificationSubscription{
		ID: "sub-person", TargetID: "tgt-a", EventTypeID: "person", QuietHoursStartMinute: -1, QuietHoursEndMinute: -1,
	}); err != nil {
		t.Fatal(err)
	}
	e.disp.InvalidateCache()
	e.disp.handleEvent(ctx, moreEvent(t, e, "ev-motion-other", "motion", at))
	if len(outboxRows(t, e)) != 0 || decisions() != 0 {
		t.Fatalf("a motion event with no matching subscription left something behind")
	}

	// Subscribed to everything from here on.
	e.subscribe(t, "sub-all", "tgt-a")
	for _, typ := range []string{"bookmark", "talk"} {
		e.disp.handleEvent(ctx, moreEvent(t, e, "ev-"+typ, typ, at))
	}
	if rows := rowsByState(t, e); len(rows["pending"]) != 2 || len(rows) != 1 {
		t.Fatalf("a bookmark and a talk must be ordinary pending rows: %v", rows)
	}
	if decisions() != 0 || len(gate.offered) != 0 {
		t.Errorf("a bookmark or a talk was recorded or offered")
	}

	// What the assistant made itself is not shown to it, whatever its
	// kind, and goes out as subscribed (two subscriptions of the one
	// target match: one row).
	own := moreEvent(t, e, "ev-own", "person", at)
	own.Source = store.EventSourceAI
	e.disp.handleEvent(ctx, own)
	if rows := rowsByState(t, e); len(rows["pending"]) != 3 || len(rows) != 1 || len(gate.offered) != 0 {
		t.Errorf("an event the assistant made was held or offered: %v", rows)
	}

	// A person event from a camera is held and offered, as before, and
	// gets no decision from the dispatcher.
	before := decisions()
	e.disp.handleEvent(ctx, moreEvent(t, e, "ev-person", "person", at))
	rows := rowsByState(t, e)
	if len(rows["held"]) != 1 || len(gate.offered) != 1 || gate.offered[0].Event.ID != "ev-person" {
		t.Errorf("a person event must be held once per target and offered once: %v, offered %d", rows, len(gate.offered))
	}
	if decisions() != before {
		t.Errorf("the dispatcher recorded a decision about an event it offered")
	}
}

// A failure to write the triage-log row changes nothing about the
// notification, which is already queued.
func TestSmartGate_NotElevatedSurvivesALogFailure(t *testing.T) {
	e := newTestEnv(t)
	gate := &fakeGate{active: true, take: true}
	e.disp.SetSmartGate(gate)
	e.addWebhookTarget(t, "tgt-a", "https://a.invalid", "s", true)
	e.subscribe(t, "sub-1", "tgt-a")
	goldenEvent(t, e)
	ev := moreEvent(t, e, "ev-motion", "motion", time.Date(2026, 12, 3, 9, 30, 0, 0, time.UTC))
	// The log cannot be written.
	if _, err := e.store.DB.Exec(`ALTER TABLE smart_notification_decisions RENAME TO smart_notification_decisions_gone`); err != nil {
		t.Fatal(err)
	}
	if err := e.store.SmartNotifications.Pass(context.Background(), &store.SmartDecision{EventID: "x"}); err == nil {
		t.Fatal("the log row was written although its table is gone")
	}
	e.disp.handleEvent(context.Background(), ev)
	if rows := rowsByState(t, e); len(rows["pending"]) != 1 || len(rows) != 1 {
		t.Errorf("the notification must be queued whatever became of the log row: %v", rows)
	}
}
