package notifications

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bluenviron/mediamtx/internal/store"
)

func sampleNotice() CaseNotice {
	return CaseNotice{
		CaseID: "case-1", Title: "Person at Front door, 2 Dec 21:04",
		Summary: "A person walked up to the door and left.", Score: 88,
		Category: "person", Severity: "high", Origin: "auto", Review: "needs_review",
	}
}

func setSetting(t *testing.T, e *testEnv, key, value string) {
	t.Helper()
	if err := e.store.SystemSettings.Upsert(context.Background(), key, value, ""); err != nil {
		t.Fatalf("set %s: %v", key, err)
	}
}

func outboxRows(t *testing.T, e *testEnv) map[string]*store.NotificationOutboxRow {
	t.Helper()
	rows, err := e.store.NotificationOutbox.ListRecent(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]*store.NotificationOutboxRow{}
	for _, r := range rows {
		out[r.ID] = r
	}
	return out
}

// waitState polls until the row reaches the state: the worker writes
// the result just after the receiver has answered.
func waitState(t *testing.T, e *testEnv, id, state string) *store.NotificationOutboxRow {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		r := outboxRows(t, e)[id]
		if r != nil && r.State == state {
			return r
		}
		if time.Now().After(deadline) {
			t.Fatalf("row %s did not reach state %s: %+v", id, state, r)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestNotifyCase_WebhookToEveryEnabledTarget(t *testing.T) {
	e := newTestEnv(t)
	srvA, gotA := captureServer(t, http.StatusOK)
	srvB, gotB := captureServer(t, http.StatusNoContent)
	srvOff, gotOff := captureServer(t, http.StatusOK)
	e.addWebhookTarget(t, "tgt-a", srvA.URL, "secret-a", true)
	e.addWebhookTarget(t, "tgt-b", srvB.URL, "secret-b", true)
	e.addWebhookTarget(t, "tgt-off", srvOff.URL, "secret-off", false)
	setSetting(t, e, "external_url", "https://nvr.example.net:9997")
	e.disp.SetFallbackBaseURL("https://localhost:9997")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// No subscription exists: a case does not go through them.
	queued, err := e.disp.NotifyCase(ctx, sampleNotice())
	if err != nil || queued != 2 {
		t.Fatalf("queued=%d err=%v, want 2 rows", queued, err)
	}
	for _, r := range outboxRows(t, e) {
		if r.Kind != store.NotificationKindCase || r.CaseID != "case-1" || r.EventID != "" || r.State != "pending" {
			t.Errorf("row stored wrong: %+v", r)
		}
	}
	go e.disp.runOutbox(ctx)

	seen := map[string]bool{}
	for secret, ch := range map[string]chan capturedRequest{"secret-a": gotA, "secret-b": gotB} {
		req := waitRequest(t, ch)
		if h := req.Header.Get("X-Raikada-Event"); h != "case.needs_review" {
			t.Errorf("X-Raikada-Event = %q", h)
		}
		if h := req.Header.Get("Content-Type"); h != "application/json" {
			t.Errorf("Content-Type = %q", h)
		}
		if want := signBody([]byte(secret), req.Body); req.Header.Get("X-Raikada-Signature") != want {
			t.Errorf("signature does not verify with the target's secret")
		}
		var p CasePayload
		if err := json.Unmarshal(req.Body, &p); err != nil {
			t.Fatalf("body: %v", err)
		}
		if p.DeliveryID == "" || p.DeliveryID != req.Header.Get("X-Raikada-Delivery") || seen[p.DeliveryID] {
			t.Errorf("delivery id %q is missing, differs from the header, or repeats", p.DeliveryID)
		}
		seen[p.DeliveryID] = true
		want := CasePayload{
			Schema: "raikada.case.v1", DeliveryID: p.DeliveryID, Kind: "case", Type: "case.needs_review",
			Site: e.disp.site,
			Case: CaseBody{
				ID: "case-1", Title: "Person at Front door, 2 Dec 21:04",
				Summary: "A person walked up to the door and left.", Score: 88,
				Category: "person", Severity: "high", Origin: "auto", Review: "needs_review",
				Path: "#/investigations/case-1",
				URL:  "https://nvr.example.net:9997/#/investigations/case-1",
			},
		}
		if p != want {
			t.Errorf("payload\n got %+v\nwant %+v", p, want)
		}
		waitState(t, e, p.DeliveryID, "delivered")
	}
	// The exact keys are the contract with whoever receives the webhook.
	var raw map[string]json.RawMessage
	rows := outboxRows(t, e)
	for id := range seen {
		_ = json.Unmarshal([]byte(rows[id].PayloadJSON), &raw)
		var c map[string]json.RawMessage
		_ = json.Unmarshal(raw["case"], &c)
		for _, k := range []string{"id", "title", "summary", "score", "category", "severity", "origin", "review", "path", "url"} {
			if _, ok := c[k]; !ok {
				t.Errorf("case.%s is missing from the body", k)
			}
		}
		if _, ok := raw["event"]; ok {
			t.Errorf("a case body must not carry an event object")
		}
	}
	select {
	case <-gotOff:
		t.Errorf("a target that is switched off was notified")
	default:
	}
}

func TestNotifyCase_NeedsATitleAndACase(t *testing.T) {
	e := newTestEnv(t)
	e.addWebhookTarget(t, "tgt-a", "https://a.invalid", "s", true)
	n := sampleNotice()
	n.Title = "  "
	if _, err := e.disp.NotifyCase(context.Background(), n); err == nil {
		t.Errorf("a notice without a title was accepted")
	}
	n = sampleNotice()
	n.CaseID = ""
	if _, err := e.disp.NotifyCase(context.Background(), n); err == nil {
		t.Errorf("a notice without a case was accepted")
	}
	if rows := outboxRows(t, e); len(rows) != 0 {
		t.Errorf("a refused notice was queued: %d rows", len(rows))
	}
}

// The link in a case notification: the path alone when the recorder
// does not know its address, then the fallback, then the setting. A
// long summary is cut.
func TestNotifyCase_LinkFallbackAndSummaryCut(t *testing.T) {
	e := newTestEnv(t)
	e.addWebhookTarget(t, "tgt-a", "https://a.invalid", "s", true)
	ctx := context.Background()
	payload := func() CasePayload {
		t.Helper()
		rows, _ := e.store.NotificationOutbox.ListRecent(ctx, 1)
		var p CasePayload
		if err := json.Unmarshal([]byte(rows[0].PayloadJSON), &p); err != nil {
			t.Fatal(err)
		}
		return p
	}

	// Neither the setting nor a fallback: the path alone.
	n := sampleNotice()
	if _, err := e.disp.NotifyCase(ctx, n); err != nil {
		t.Fatal(err)
	}
	if p := payload(); p.Case.URL != "" || p.Case.Path != "#/investigations/case-1" {
		t.Errorf("no address known: path=%q url=%q", p.Case.Path, p.Case.URL)
	}

	// The fallback from the API address.
	e.disp.SetFallbackBaseURL("https://localhost:9997/")
	n.CaseID = "case-2"
	n.Summary = strings.Repeat("é", 600)
	if _, err := e.disp.NotifyCase(ctx, n); err != nil {
		t.Fatal(err)
	}
	p := payload()
	if p.Type != CaseEventNeedsReview || p.Case.ID != "case-2" {
		t.Errorf("the second notice: %+v", p)
	}
	if p.Case.Path != "#/investigations/case-2" || p.Case.URL != "https://localhost:9997/#/investigations/case-2" {
		t.Errorf("fallback link: path=%q url=%q", p.Case.Path, p.Case.URL)
	}
	if got := len([]rune(p.Case.Summary)); got != 500 {
		t.Errorf("summary has %d characters, want 500", got)
	}

	// A stored value that is not a plain address is not sent out.
	setSetting(t, e, "external_url", "javascript:alert(1)")
	if _, u := e.disp.CaseURL(ctx, "c 1"); u != "https://localhost:9997/#/investigations/c%201" {
		t.Errorf("bad setting should fall back, got %q", u)
	}
	setSetting(t, e, "external_url", "http://10.0.0.5:8080/")
	if _, u := e.disp.CaseURL(ctx, "case-1"); u != "http://10.0.0.5:8080/#/investigations/case-1" {
		t.Errorf("setting should win, got %q", u)
	}
}

// A failed delivery stays in the outbox to be tried again, exactly as
// an event delivery does.
func TestNotifyCase_FailedDeliveryIsRetried(t *testing.T) {
	e := newTestEnv(t)
	var mu sync.Mutex
	status := http.StatusInternalServerError
	srv, got := captureServer(t, 0)
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		s := status
		mu.Unlock()
		got <- capturedRequest{Header: r.Header.Clone()}
		w.WriteHeader(s)
	})
	e.addWebhookTarget(t, "tgt-a", srv.URL, "s", true)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := e.disp.NotifyCase(ctx, sampleNotice()); err != nil {
		t.Fatal(err)
	}
	go e.disp.runOutbox(ctx)

	first := waitRequest(t, got)
	id := first.Header.Get("X-Raikada-Delivery")
	deadline := time.Now().Add(10 * time.Second)
	var row *store.NotificationOutboxRow
	for {
		row = outboxRows(t, e)[id]
		if row.Attempts == 1 || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if row.State != "pending" || row.Attempts != 1 || !strings.Contains(row.LastError, "HTTP 500") || !row.NextAttemptAt.After(time.Now()) {
		t.Fatalf("after a 500 the row should wait for its next attempt: %+v", row)
	}

	mu.Lock()
	status = http.StatusOK
	mu.Unlock()
	// Bring the next attempt forward instead of waiting out the backoff.
	if err := e.store.NotificationOutbox.Reset(ctx, id); err != nil {
		t.Fatal(err)
	}
	second := waitRequest(t, got)
	if second.Header.Get("X-Raikada-Delivery") != id {
		t.Errorf("the retry must reuse the delivery id")
	}
	waitState(t, e, id, "delivered")
}

type sentMail struct {
	settings                 SMTPSettings
	recipient, subject, html string
}

func TestNotifyCase_Email(t *testing.T) {
	e := newTestEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := e.store.NotificationTargets.Insert(ctx, &store.NotificationTarget{
		ID: "tgt-mail", Kind: "email", Name: "Ops", EmailAddress: "ops@example.net", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	setSetting(t, e, "smtp_host", "smtp.example.net")
	setSetting(t, e, "smtp_from_address", "nvr@example.net")
	setSetting(t, e, "external_url", "https://nvr.example.net:9997")
	mails := make(chan sentMail, 4)
	fail := true
	e.disp.sendEmail = func(_ context.Context, s SMTPSettings, recipient, subject, html string) error {
		if fail {
			fail = false
			return errors.New("connection refused")
		}
		mails <- sentMail{s, recipient, subject, html}
		return nil
	}

	n := sampleNotice()
	n.Title = "Person <script>alert(1)</script> at \"Front\" & back\r\nBcc: evil@example.net"
	n.Summary = "Line one <b>bold</b> & 'quoted'.\nLine two."
	if queued, err := e.disp.NotifyCase(ctx, n); err != nil || queued != 1 {
		t.Fatalf("queued=%d err=%v", queued, err)
	}
	go e.disp.runOutbox(ctx)

	// The first send fails: the row must wait, then go out on retry.
	var id string
	deadline := time.Now().Add(10 * time.Second)
	for id == "" {
		for _, r := range outboxRows(t, e) {
			if r.Attempts == 1 && r.State == "pending" && strings.Contains(r.LastError, "connection refused") {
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

	if m.recipient != "ops@example.net" || m.settings.Host != "smtp.example.net" || m.settings.FromAddress != "nvr@example.net" {
		t.Errorf("sent with %+v to %q", m.settings, m.recipient)
	}
	wantSubject := `[Flower & Sons <HQ>] Needs review: Person <script>alert(1)</script> at "Front" & back  Bcc: evil@example.net`
	if m.subject != wantSubject {
		t.Errorf("subject\n got %q\nwant %q", m.subject, wantSubject)
	}
	if strings.ContainsAny(m.subject, "\r\n") {
		t.Errorf("the subject can start a new mail header")
	}
	for _, bad := range []string{"<script>", "<b>bold</b>", `"Front"`, "& back", "& 'quoted'"} {
		if strings.Contains(m.html, bad) {
			t.Errorf("the mail contains %q unescaped", bad)
		}
	}
	for _, want := range []string{
		"Needs review: Person &lt;script&gt;alert(1)&lt;/script&gt; at &#34;Front&#34; &amp; back",
		"Flower &amp; Sons &lt;HQ&gt;",
		"Line one &lt;b&gt;bold&lt;/b&gt; &amp; &#39;quoted&#39;.\nLine two.",
		"<strong>Score:</strong> 88 of 100 (high)",
		"<strong>Category:</strong> person",
		`<a href="https://nvr.example.net:9997/#/investigations/case-1">Open the investigation</a>`,
	} {
		if !strings.Contains(m.html, want) {
			t.Errorf("the mail lacks %q:\n%s", want, m.html)
		}
	}
}

func TestRenderCaseEmail_UnsafeLink(t *testing.T) {
	p := &CasePayload{
		Type: CaseEventNeedsReview, Site: SitePayload{Name: "Home"},
		Case: CaseBody{Title: "Vehicle at Gate", Score: 91, URL: "javascript:alert(1)"},
	}
	subject, html, err := RenderCaseEmail(p)
	if err != nil {
		t.Fatal(err)
	}
	if subject != "[Home] Needs review: Vehicle at Gate" {
		t.Errorf("subject = %q", subject)
	}
	if strings.Contains(html, "javascript:") {
		t.Errorf("a script link reached the mail:\n%s", html)
	}
	if strings.Contains(html, "Category") {
		t.Errorf("a case with no category shows one:\n%s", html)
	}
}

func TestNormalizeExternalURL(t *testing.T) {
	good := map[string]string{
		"":                              "",
		"   ":                           "",
		"https://nvr.example.net:9997":  "https://nvr.example.net:9997",
		"https://nvr.example.net:9997/": "https://nvr.example.net:9997",
		" http://192.168.1.220:9997/ ":  "http://192.168.1.220:9997",
		"HTTPS://NVR.example.net":       "https://NVR.example.net",
		"https://[fd00::1]:9997":        "https://[fd00::1]:9997",
	}
	for in, want := range good {
		got, err := NormalizeExternalURL(in)
		if err != nil || got != want {
			t.Errorf("%q: got %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{
		"nvr.example.net:9997", "nvr.example.net", "ftp://nvr.example.net", "javascript:alert(1)",
		"https://", "https://nvr.example.net/app", "https://nvr.example.net/?x=1", "https://nvr.example.net?",
		"https://nvr.example.net/#/live", "https://nvr.example.net#", "https://user:pw@nvr.example.net",
		"https://nvr.example.net//", "https://exa mple.net", "https:nvr.example.net",
	} {
		if got, err := NormalizeExternalURL(in); err == nil {
			t.Errorf("%q was accepted as %q", in, got)
		}
	}
}

// Rows a crashed run left in_flight are sent when the dispatcher starts.
func TestDispatcher_ReclaimsInterruptedDeliveries(t *testing.T) {
	e := newTestEnv(t)
	srv, got := captureServer(t, http.StatusOK)
	e.addWebhookTarget(t, "tgt-a", srv.URL, "s", true)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := e.disp.NotifyCase(ctx, sampleNotice()); err != nil {
		t.Fatal(err)
	}
	// What a worker does just before sending; then the "crash".
	claimed, err := e.store.NotificationOutbox.ClaimBatch(ctx, 10)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claim: %v %v", claimed, err)
	}
	if again, _ := e.store.NotificationOutbox.ClaimBatch(ctx, 10); len(again) != 0 {
		t.Fatalf("an in_flight row must not be claimable on its own")
	}

	go e.disp.runOutbox(ctx)
	req := waitRequest(t, got)
	if req.Header.Get("X-Raikada-Delivery") != claimed[0].ID {
		t.Errorf("the reclaimed row was not the one delivered")
	}
	row := waitState(t, e, claimed[0].ID, "delivered")
	if row.Attempts != 0 {
		t.Errorf("an interrupted try should not count as an attempt, got %d", row.Attempts)
	}
}
