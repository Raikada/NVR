package notifications

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/events"
	"github.com/bluenviron/mediamtx/internal/store"
)

func sampleMessage() MessageNotice {
	return MessageNotice{
		Title:   "A courier left a message",
		Summary: "A courier rang at the front door and says the parcel is behind the gate.",
		Urgency: "low",
	}
}

// smartPayloadOf reads a stored smart row's payload.
func smartPayloadOf(t *testing.T, r *store.NotificationOutboxRow) SmartPayload {
	t.Helper()
	var p SmartPayload
	if err := json.Unmarshal([]byte(r.PayloadJSON), &p); err != nil {
		t.Fatalf("payload of %s: %v", r.ID, err)
	}
	return p
}

func TestNotifyMessage_NoTargets(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	id, queued, err := e.disp.NotifyMessage(ctx, sampleMessage())
	if err != nil || queued != 0 || id != "" {
		t.Fatalf("no targets: id=%q queued=%d err=%v", id, queued, err)
	}
	// A target that is switched off is no target.
	e.addWebhookTarget(t, "tgt-off", "https://off.invalid", "s", false)
	if _, queued, err := e.disp.NotifyMessage(ctx, sampleMessage()); err != nil || queued != 0 {
		t.Fatalf("only a disabled target: queued=%d err=%v", queued, err)
	}
	if n := len(outboxRows(t, e)); n != 0 {
		t.Fatalf("%d rows stored", n)
	}
}

func TestNotifyMessage_NeedsATitleAndASummary(t *testing.T) {
	e := newTestEnv(t)
	e.addWebhookTarget(t, "tgt-a", "https://a.invalid", "s", true)
	ctx := context.Background()
	for name, change := range map[string]func(n *MessageNotice){
		"no title":        func(n *MessageNotice) { n.Title = "  " },
		"no summary":      func(n *MessageNotice) { n.Summary = "\n" },
		"unknown urgency": func(n *MessageNotice) { n.Urgency = "critical" },
	} {
		n := sampleMessage()
		change(&n)
		if id, queued, err := e.disp.NotifyMessage(ctx, n); err == nil || queued != 0 || id != "" {
			t.Errorf("%s: id=%q queued=%d err=%v", name, id, queued, err)
		}
	}
	if n := len(outboxRows(t, e)); n != 0 {
		t.Fatalf("%d rows stored for refused messages", n)
	}
}

// Two enabled targets and one that is off, no subscription anywhere, no
// event: each enabled target gets the same notification as a smart row,
// and a webhook receives it like any combined notification.
func TestNotifyMessage_EveryEnabledTargetWithoutAnEvent(t *testing.T) {
	e := newTestEnv(t)
	srvA, gotA := captureServer(t, http.StatusOK)
	srvB, gotB := captureServer(t, http.StatusNoContent)
	srvOff, gotOff := captureServer(t, http.StatusOK)
	e.addWebhookTarget(t, "tgt-a", srvA.URL, "secret-a", true)
	e.addWebhookTarget(t, "tgt-b", srvB.URL, "secret-b", true)
	e.addWebhookTarget(t, "tgt-off", srvOff.URL, "secret-off", false)
	setSetting(t, e, "external_url", "https://nvr.example.net:9997")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	id, queued, err := e.disp.NotifyMessage(ctx, sampleMessage())
	if err != nil || queued != 2 || id == "" {
		t.Fatalf("id=%q queued=%d err=%v, want 2 rows", id, queued, err)
	}
	rows := outboxRows(t, e)
	if len(rows) != 2 {
		t.Fatalf("%d rows stored", len(rows))
	}
	targets := map[string]bool{}
	for _, r := range rows {
		if r.Kind != store.NotificationKindSmart || r.EventID != "" || r.CaseID != "" || r.State != "pending" {
			t.Errorf("row stored wrong: %+v", r)
		}
		targets[r.TargetID] = true
		p := smartPayloadOf(t, r)
		want := SmartPayload{
			Schema: "raikada.notification.v1", DeliveryID: r.ID, Kind: "smart", Type: "notification.smart",
			Site: e.disp.site,
			Notification: SmartBody{
				ID: id, Urgency: "low", Title: "A courier left a message",
				Summary:    "A courier rang at the front door and says the parcel is behind the gate.",
				EventCount: 0, Events: []SmartEventItem{},
				Path: "#/alerts", URL: "https://nvr.example.net:9997/#/alerts",
			},
		}
		if got, wantJSON := mustJSON(t, p), mustJSON(t, want); got != wantJSON {
			t.Errorf("payload\n got %s\nwant %s", got, wantJSON)
		}
		// The list of events is a list, never null.
		if !strings.Contains(r.PayloadJSON, `"events":[]`) || !strings.Contains(r.PayloadJSON, `"event_count":0`) {
			t.Errorf("stored payload: %s", r.PayloadJSON)
		}
	}
	if !targets["tgt-a"] || !targets["tgt-b"] || targets["tgt-off"] {
		t.Errorf("targets queued: %v", targets)
	}

	// Delivery is that of every smart row.
	go e.disp.runOutbox(ctx)
	for secret, ch := range map[string]chan capturedRequest{"secret-a": gotA, "secret-b": gotB} {
		req := waitRequest(t, ch)
		if h := req.Header.Get("X-Raikada-Event"); h != "notification.smart" {
			t.Errorf("X-Raikada-Event = %q", h)
		}
		if want := signBody([]byte(secret), req.Body); req.Header.Get("X-Raikada-Signature") != want {
			t.Errorf("signature does not verify with the target's secret")
		}
		var p SmartPayload
		if err := json.Unmarshal(req.Body, &p); err != nil {
			t.Fatalf("body: %v", err)
		}
		if p.Notification.ID != id || p.DeliveryID != req.Header.Get("X-Raikada-Delivery") {
			t.Errorf("delivered: %+v", p)
		}
		waitState(t, e, p.DeliveryID, "delivered")
	}
	noMoreRequests(t, gotOff)
}

// With an event: the notification carries that one event the way a
// combined notification does, with signed picture addresses.
func TestNotifyMessage_WithAnEvent(t *testing.T) {
	e := newTestEnv(t)
	e.addWebhookTarget(t, "tgt-a", "https://a.invalid", "s", true)
	ctx := context.Background()
	ev := goldenEvent(t, e)

	n := sampleMessage()
	n.Urgency = ""
	n.EventID = ev.ID
	n.Title = "  " + strings.Repeat("é", 100) + "  "
	n.Summary = strings.Repeat("ü", 600)
	id, queued, err := e.disp.NotifyMessage(ctx, n)
	if err != nil || queued != 1 || id == "" {
		t.Fatalf("id=%q queued=%d err=%v", id, queued, err)
	}
	var row *store.NotificationOutboxRow
	for _, r := range outboxRows(t, e) {
		row = r
	}
	p := smartPayloadOf(t, row)
	body := p.Notification
	if body.Urgency != "normal" {
		t.Errorf("no urgency means normal, got %q", body.Urgency)
	}
	if got := []rune(body.Title); len(got) != 80 || got[0] != 'é' {
		t.Errorf("title has %d characters", len(got))
	}
	if got := []rune(body.Summary); len(got) != 500 {
		t.Errorf("summary has %d characters", len(got))
	}
	if body.EventCount != 1 || len(body.Events) != 1 {
		t.Fatalf("events: count %d, %d listed", body.EventCount, len(body.Events))
	}
	item := body.Events[0]
	if item.ID != ev.ID || item.Type != "person" || item.Camera.ID != "cam-front" || item.Camera.DisplayName != "Front door <1>" ||
		!item.OccurredAt.Equal(ev.OccurredAt) || string(item.Payload) != `{"rule":"Zone A","score":0.91}` {
		t.Errorf("event item: %+v", item)
	}
	if item.SnapshotURL != e.disp.signURL(ev.ID, "full") || item.ThumbnailURL != e.disp.signURL(ev.ID, "thumb") {
		t.Errorf("pictures: %q %q", item.SnapshotURL, item.ThumbnailURL)
	}
	// The recorder does not know its address here: a path, no URL.
	if body.Path != "#/alerts" || body.URL != "" {
		t.Errorf("link: %q %q", body.Path, body.URL)
	}

	// The item is the one a combined notification of the same event carries.
	same, ok := e.disp.newSmartItems(ctx).item(ctx, ev.ID)
	if !ok || mustJSON(t, same) != mustJSON(t, item) {
		t.Errorf("the item differs from a combined notification's:\n got %s\nwant %s", mustJSON(t, item), mustJSON(t, same))
	}
	// Every call is its own notification.
	id2, _, err := e.disp.NotifyMessage(ctx, n)
	if err != nil || id2 == "" || id2 == id {
		t.Errorf("a second message: id %q (first %q) err %v", id2, id, err)
	}
}

// An id of an event that does not exist (any more) is not an error: the
// message still goes out, without an event.
func TestNotifyMessage_MissingEvent(t *testing.T) {
	e := newTestEnv(t)
	e.addWebhookTarget(t, "tgt-a", "https://a.invalid", "s", true)
	ctx := context.Background()
	n := sampleMessage()
	n.EventID = "ev-gone"
	id, queued, err := e.disp.NotifyMessage(ctx, n)
	if err != nil || queued != 1 || id == "" {
		t.Fatalf("id=%q queued=%d err=%v", id, queued, err)
	}
	for _, r := range outboxRows(t, e) {
		p := smartPayloadOf(t, r)
		if p.Notification.EventCount != 0 || p.Notification.Events == nil || len(p.Notification.Events) != 0 ||
			!strings.Contains(r.PayloadJSON, `"events":[]`) {
			t.Errorf("payload: %s", r.PayloadJSON)
		}
	}
}

// The mail of a message, with no event and with one.
func TestNotifyMessage_EmailRenders(t *testing.T) {
	e := newTestEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := e.store.NotificationTargets.Insert(ctx, &store.NotificationTarget{
		ID: "tgt-mail", Kind: "email", Name: "Owner", EmailAddress: "owner@example.net", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	setSetting(t, e, "smtp_host", "smtp.example.net")
	setSetting(t, e, "smtp_from_address", "nvr@example.net")
	setSetting(t, e, "external_url", "https://nvr.example.net:9997")
	ev := goldenEvent(t, e)

	n := MessageNotice{
		Title: "Message from <b>the door</b>", Summary: "The visitor said: \"back at <5>\".\nNo name given.", Urgency: "high",
	}
	if _, queued, err := e.disp.NotifyMessage(ctx, n); err != nil || queued != 1 {
		t.Fatalf("without an event: queued=%d err=%v", queued, err)
	}
	n.EventID = ev.ID
	n.Urgency = "normal"
	idWith, queued, err := e.disp.NotifyMessage(ctx, n)
	if err != nil || queued != 1 {
		t.Fatalf("with an event: queued=%d err=%v", queued, err)
	}

	rendered := 0
	for _, r := range outboxRows(t, e) {
		p := smartPayloadOf(t, r)
		subject, html, err := RenderSmartEmail(&p)
		if err != nil {
			t.Fatalf("render: %v", err)
		}
		rendered++
		if strings.ContainsAny(subject, "\r\n") {
			t.Errorf("subject is not one line: %q", subject)
		}
		for _, want := range []string{
			"Message from &lt;b&gt;the door&lt;/b&gt;",
			"back at &lt;5&gt;",
			"Flower &amp; Sons &lt;HQ&gt;",
			`<a href="https://nvr.example.net:9997/#/alerts">Open alerts</a>`,
			"Smart notifications sent this.",
		} {
			if !strings.Contains(html, want) {
				t.Errorf("the mail lacks %q:\n%s", want, html)
			}
		}
		if strings.Contains(html, "<b>the door</b>") || strings.Contains(html, "more events are not listed") {
			t.Errorf("the mail is wrong:\n%s", html)
		}
		if p.Notification.ID == idWith {
			if subject != "[Flower & Sons <HQ>] Message from <b>the door</b>" {
				t.Errorf("subject = %q", subject)
			}
			for _, want := range []string{"<table", "Front door &lt;1&gt;", "Person", ">Snapshot</a>"} {
				if !strings.Contains(html, want) {
					t.Errorf("the mail with an event lacks %q:\n%s", want, html)
				}
			}
		} else {
			if subject != "[Flower & Sons <HQ>] Urgent: Message from <b>the door</b>" {
				t.Errorf("subject = %q", subject)
			}
			if strings.Contains(html, "<table") || strings.Contains(html, "Snapshot") {
				t.Errorf("a mail without an event shows a table:\n%s", html)
			}
		}
	}
	if rendered != 2 {
		t.Fatalf("%d mails rendered, want 2", rendered)
	}

	// And the outbox sends them as it sends every smart row.
	mails := make(chan sentMail, 4)
	e.disp.sendEmail = func(_ context.Context, s SMTPSettings, recipient, subject, html string) error {
		mails <- sentMail{s, recipient, subject, html}
		return nil
	}
	go e.disp.runOutbox(ctx)
	for i := 0; i < 2; i++ {
		select {
		case m := <-mails:
			if m.recipient != "owner@example.net" || !strings.Contains(m.html, "Message from &lt;b&gt;the door&lt;/b&gt;") {
				t.Errorf("mail sent: to %q\n%s", m.recipient, m.html)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("a mail was not sent")
		}
	}
}

// The spoken conversation on an event changing is not a report: the
// dispatcher queues nothing, holds nothing and offers nothing, whatever
// the event is and whoever is subscribed.
func TestTalked_QueuesNothing(t *testing.T) {
	o := newOneEventEnv(t)
	gate := &fakeGate{active: true, take: true}
	o.disp.SetSmartGate(gate)
	asked := 0
	o.disp.SetDetectionSource(func(string, time.Time) json.RawMessage {
		asked++
		return json.RawMessage(`{}`)
	})
	started := o.now.Add(-20 * time.Second)
	for _, typ := range []string{"doorbell", "motion", "person"} {
		ev := moreEvent(t, o.testEnv, "ev-"+typ, typ, o.now)
		ev.Change = events.Talked
		ev.Conversation = &defs.EventConversation{
			State: defs.ConversationActive, StartedBy: defs.ConversationByDoorbell, StartedAt: started,
			Lines: []defs.EventConversationLine{{At: started, By: defs.ConversationLineAssistant, Text: "Hello."}},
		}
		o.disp.handle(context.Background(), ev)
	}
	if n := len(outboxRows(t, o.testEnv)); n != 0 {
		t.Errorf("%d rows queued", n)
	}
	if len(gate.offered) != 0 || gate.asked != 0 || asked != 0 || decisionCount(t, o.testEnv) != 0 || len(o.disp.deferred) != 0 {
		t.Errorf("offered %d, gate asked %d, detection asked %d", len(gate.offered), gate.asked, asked)
	}
}

// The same over the real bus and the real service: a conversation
// stored with Converse reaches the dispatcher as Talked and ends in no
// row, while the event's own notification is the only one.
func TestTalked_OverTheBus(t *testing.T) {
	e := newTestEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.addWebhookTarget(t, "tgt-a", "https://a.invalid", "s", true)
	e.subscribe(t, "sub-1", "tgt-a")
	bus := events.NewBus()
	svc := events.NewService(e.store.Events, e.store.EventRetention, nil, bus)
	e.disp = NewDispatcher(e.store, e.vault, svc, e.disp.site, e.disp.signURL, nil)
	goldenEvent(t, e) // the camera
	go e.disp.runBusConsumer(ctx)

	ev := &events.Event{CameraID: "cam-front", TypeID: "doorbell", Source: "amcrest", Severity: "info"}
	if err := svc.Insert(ctx, ev); err != nil {
		t.Fatalf("insert: %v", err)
	}
	start := time.Now().UTC()
	conv := defs.EventConversation{
		State: defs.ConversationActive, StartedBy: defs.ConversationByDoorbell, StartedAt: start,
		Lines: []defs.EventConversationLine{{At: start, By: defs.ConversationLineAssistant, Text: "Hello."}},
	}
	for i := 0; i < 3; i++ {
		if i == 2 {
			conv.State, conv.Ended = defs.ConversationEnded, defs.ConversationEndedSilence
		}
		if got, err := svc.Converse(ctx, ev.ID, conv); err != nil || got.Change != events.Talked {
			t.Fatalf("converse: %+v err %v", got, err)
		}
	}
	if closed, err := svc.CloseConversations(ctx, defs.ConversationEndedRestart); err != nil || closed != 0 {
		t.Fatalf("close: %d %v", closed, err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for len(outboxRows(t, e)) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the doorbell event itself was not notified about")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// The Talked messages were published after the event: give the
	// consumer time to have handled them.
	time.Sleep(150 * time.Millisecond)
	rows := outboxRows(t, e)
	if len(rows) != 1 {
		t.Fatalf("%d rows in the end, want only the doorbell's own", len(rows))
	}
	for _, r := range rows {
		if r.Kind != store.NotificationKindEvent || r.EventID != ev.ID {
			t.Errorf("row: %+v", r)
		}
	}
}
