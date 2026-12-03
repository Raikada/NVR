package notifications

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

// With a detection source set, an event handed to smart notifications
// carries the source's JSON, and the source is asked about the event's
// camera at the event's time.
func TestSmartEvent_CarriesLocalDetections(t *testing.T) {
	e := newTestEnv(t)
	gate := &fakeGate{active: true, take: true}
	e.disp.SetSmartGate(gate)
	srv, _ := captureServer(t, http.StatusOK)
	e.addWebhookTarget(t, "tgt-a", srv.URL, "s", true)
	e.subscribe(t, "sub-1", "tgt-a")

	const seen = `{"model":"yolo26n","as_of":"2026-12-02T10:00:00Z","objects":[{"track_id":"t1","label":"person","kind":"person","score":0.9,"box":[0.1,0.2,0.3,0.4],"stationary":false,"seen_seconds":4}]}`
	var askedCam string
	var askedAt time.Time
	asked := 0
	e.disp.SetDetectionSource(func(cameraID string, at time.Time) json.RawMessage {
		asked++
		askedCam, askedAt = cameraID, at
		return json.RawMessage(seen)
	})

	ev := goldenEvent(t, e)
	e.disp.handleEvent(context.Background(), ev)

	if len(gate.offered) != 1 {
		t.Fatalf("offered %d times, want once", len(gate.offered))
	}
	if got := string(gate.offered[0].Detections); got != seen {
		t.Errorf("Detections = %s, want the source's JSON", got)
	}
	if asked != 1 {
		t.Errorf("the source was asked %d times, want once", asked)
	}
	if askedCam != ev.CameraID {
		t.Errorf("the source was asked about camera %q, want %q", askedCam, ev.CameraID)
	}
	if !askedAt.Equal(ev.OccurredAt) {
		t.Errorf("the source was asked about %s, want the event's time %s", askedAt, ev.OccurredAt)
	}
}

// Without a source, and with a source that has nothing, the field is
// empty.
func TestSmartEvent_NoLocalDetections(t *testing.T) {
	for _, tc := range []struct {
		name string
		src  DetectionSource
		set  bool
	}{
		{name: "no source"},
		{name: "source set to nil", set: true},
		{name: "source has nothing", set: true, src: func(string, time.Time) json.RawMessage { return nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEnv(t)
			gate := &fakeGate{active: true, take: true}
			e.disp.SetSmartGate(gate)
			srv, _ := captureServer(t, http.StatusOK)
			e.addWebhookTarget(t, "tgt-a", srv.URL, "s", true)
			e.subscribe(t, "sub-1", "tgt-a")
			if tc.set {
				e.disp.SetDetectionSource(tc.src)
			}
			e.disp.handleEvent(context.Background(), goldenEvent(t, e))
			if len(gate.offered) != 1 {
				t.Fatalf("offered %d times, want once", len(gate.offered))
			}
			if len(gate.offered[0].Detections) != 0 {
				t.Errorf("Detections = %s, want empty", gate.offered[0].Detections)
			}
		})
	}
}

// The source is not asked when nothing is held: smart notifications
// off, or an event nobody subscribed to.
func TestSmartEvent_SourceNotAskedWhenNothingIsHeld(t *testing.T) {
	e := newTestEnv(t)
	gate := &fakeGate{active: false, take: true}
	e.disp.SetSmartGate(gate)
	srv, _ := captureServer(t, http.StatusOK)
	e.addWebhookTarget(t, "tgt-a", srv.URL, "s", true)
	e.subscribe(t, "sub-1", "tgt-a")
	asked := 0
	e.disp.SetDetectionSource(func(string, time.Time) json.RawMessage {
		asked++
		return json.RawMessage(`{}`)
	})
	e.disp.handleEvent(context.Background(), goldenEvent(t, e))
	if asked != 0 || len(gate.offered) != 0 {
		t.Errorf("asked %d times, offered %d; want neither", asked, len(gate.offered))
	}
}
