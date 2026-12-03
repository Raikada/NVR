package notifications

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bluenviron/mediamtx/internal/cameracred"
	"github.com/bluenviron/mediamtx/internal/events"
	"github.com/bluenviron/mediamtx/internal/store"
)

// The golden files under testdata were written by the code as it was
// before notifications learned about cases. Receivers verify the HMAC
// over the raw body, so an event delivery must not change by a single
// byte. Regenerate only on a deliberate change to the event format:
// UPDATE_GOLDEN=1 go test ./internal/notifications/ -run Golden
func checkGolden(t *testing.T, name string, got []byte) {
	t.Helper()
	path := filepath.Join("testdata", name)
	if os.Getenv("UPDATE_GOLDEN") == "1" {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read golden: %v", err)
	}
	if string(want) != string(got) {
		t.Errorf("%s differs from the golden copy.\n got: %s\nwant: %s", name, got, want)
	}
}

type testEnv struct {
	store *store.Store
	vault *cameracred.Vault
	disp  *Dispatcher
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "recorder.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	vault, err := cameracred.Open(dir)
	if err != nil {
		t.Fatalf("open vault: %v", err)
	}
	svc := events.NewService(st.Events, st.EventRetention, nil, events.NewBus())
	disp := NewDispatcher(st, vault, svc,
		SitePayload{ID: "site-1", Name: "Flower & Sons <HQ>"},
		func(eventID, kind string) string {
			return "https://nvr.example.net:9997/v1/media/snapshots/" + eventID + "/" + kind + "?exp=1&sig=abc"
		}, nil)
	return &testEnv{store: st, vault: vault, disp: disp}
}

func (e *testEnv) addWebhookTarget(t *testing.T, id, url, secret string, enabled bool) {
	t.Helper()
	ct, nonce, err := e.vault.Encrypt([]byte(secret))
	if err != nil {
		t.Fatal(err)
	}
	if err := e.store.NotificationTargets.Insert(context.Background(), &store.NotificationTarget{
		ID: id, Kind: "webhook", Name: id, WebhookURL: url,
		WebhookSecretCiphertext: ct, WebhookSecretNonce: nonce, Enabled: enabled,
	}); err != nil {
		t.Fatalf("insert target: %v", err)
	}
}

// capturedRequest is one webhook delivery as the receiver saw it.
type capturedRequest struct {
	Header http.Header
	Body   []byte
}

func captureServer(t *testing.T, status int) (*httptest.Server, chan capturedRequest) {
	t.Helper()
	ch := make(chan capturedRequest, 16)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		ch <- capturedRequest{Header: r.Header.Clone(), Body: body}
		w.WriteHeader(status)
	}))
	t.Cleanup(srv.Close)
	return srv, ch
}

func waitRequest(t *testing.T, ch chan capturedRequest) capturedRequest {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(10 * time.Second):
		t.Fatal("no webhook delivery arrived")
		return capturedRequest{}
	}
}

func goldenEvent(t *testing.T, e *testEnv) events.Event {
	t.Helper()
	ctx := context.Background()
	cam := &store.Camera{
		ID: "cam-front", Name: "front_door", DisplayName: "Front door <1>",
		SourceType: "rtsp", SourceURL: "rtsp://example.invalid/stream", Enabled: true,
	}
	if err := e.store.Cameras.Insert(ctx, cam); err != nil {
		t.Fatalf("insert camera: %v", err)
	}
	at := time.Date(2026, 12, 2, 21, 4, 5, 123000000, time.UTC)
	row := &store.Event{
		ID: "ev-0001", CameraID: cam.ID, TypeID: "person", Source: "onvif",
		OccurredAt: at, ReceivedAt: at.Add(250 * time.Millisecond), Severity: "info",
		PayloadJSON: `{"rule":"Zone A","score":0.91}`,
		RegionJSON:  `{"x":0.1,"y":0.2,"w":0.3,"h":0.4}`,
		ExpiresAt:   at.Add(24 * time.Hour),
	}
	if err := e.store.Events.Insert(ctx, row); err != nil {
		t.Fatalf("insert event: %v", err)
	}
	return events.Event{
		ID: row.ID, CameraID: row.CameraID, TypeID: row.TypeID, Source: row.Source,
		OccurredAt: row.OccurredAt, ReceivedAt: row.ReceivedAt, Severity: row.Severity,
		PayloadJSON: json.RawMessage(row.PayloadJSON), RegionJSON: json.RawMessage(row.RegionJSON),
	}
}

// TestGolden_EventWebhookUnchanged drives one event through the real
// path (subscription match, outbox row, retrying processor, signed
// POST) and compares what the receiver got with the golden copy.
func TestGolden_EventWebhookUnchanged(t *testing.T) {
	e := newTestEnv(t)
	srv, got := captureServer(t, http.StatusNoContent)
	e.addWebhookTarget(t, "tgt-hook", srv.URL, "topsecret", true)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := e.store.NotificationSubscriptions.Insert(ctx, &store.NotificationSubscription{
		ID: "sub-1", TargetID: "tgt-hook", QuietHoursStartMinute: -1, QuietHoursEndMinute: -1,
	}); err != nil {
		t.Fatalf("insert subscription: %v", err)
	}
	ev := goldenEvent(t, e)
	e.disp.handleEvent(ctx, ev)
	go e.disp.runOutbox(ctx)

	req := waitRequest(t, got)
	delivery := req.Header.Get("X-Raikada-Delivery")
	if delivery == "" {
		t.Fatal("the delivery id header is missing")
	}
	// The delivery id is random; everything else is fixed.
	body := strings.ReplaceAll(string(req.Body), delivery, "DELIVERY-ID")
	checkGolden(t, "event_webhook.golden.json", []byte(body))

	if h := req.Header.Get("X-Raikada-Event"); h != "person" {
		t.Errorf("X-Raikada-Event = %q, want person", h)
	}
	if h := req.Header.Get("Content-Type"); h != "application/json" {
		t.Errorf("Content-Type = %q", h)
	}
	if want := signBody([]byte("topsecret"), req.Body); req.Header.Get("X-Raikada-Signature") != want {
		t.Errorf("signature = %q, want %q", req.Header.Get("X-Raikada-Signature"), want)
	}
}

// TestGolden_EventEmailUnchanged pins the subject and HTML of an event
// email.
func TestGolden_EventEmailUnchanged(t *testing.T) {
	e := newTestEnv(t)
	ev := goldenEvent(t, e)
	cam, _ := e.store.Cameras.GetByID(context.Background(), ev.CameraID)
	evType, _ := e.store.EventTypes.GetByID(context.Background(), ev.TypeID)
	p := Build("DELIVERY-ID", e.disp.site, &ev, cam, evType)
	p.SnapshotURL = e.disp.signURL(ev.ID, "full")
	p.ThumbnailURL = e.disp.signURL(ev.ID, "thumb")
	subject, html, err := RenderEmail(p)
	if err != nil {
		t.Fatal(err)
	}
	checkGolden(t, "event_email.golden.txt", []byte(subject+"\n"+html))
}
