package elevate

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/bluenviron/mediamtx/internal/store"
)

// The rule, as a table. The test of the SQL form uses the same table.
var eventCases = []struct {
	typeID, source string
	want           bool
}{
	{"person", "detect", true},
	{"vehicle", "onvif", true},
	{"animal", "detect", true},
	{"doorbell", "onvif", true},
	{"line_cross", "onvif", true},
	{"tamper", "onvif", true},
	{"package", "onvif", true},
	{"io_in", "onvif", true},
	{"audio_alarm", "onvif", true},
	{"bookmark", "user", true},
	{"talk", "user", true},
	{"glass_break", "custom", true}, // a type nobody knows
	{"person", "", true},            // a source that is not known

	{"motion", "onvif", false},
	{"motion", "detect", false},
	{"camera_online", "internal", false},
	{"camera_offline", "internal", false},

	{"talk", store.EventSourceAI, false},
	{"person", store.EventSourceAI, false},
	{"motion", store.EventSourceAI, false},
}

func TestEvent(t *testing.T) {
	for _, c := range eventCases {
		if got := Event(c.typeID, c.source); got != c.want {
			t.Errorf("Event(%q, %q) = %v, want %v", c.typeID, c.source, got, c.want)
		}
	}
}

func TestFootage(t *testing.T) {
	objects := []store.FootageCount{{Label: "person", Count: 1}}
	noted := []store.FootageCount{
		{Label: "chair", Kind: "object", Count: 2},
		{Label: "bottle", Kind: "object", Count: 1},
	}
	seg := func(class store.FootageClass, objs []store.FootageCount) *store.FootageSegment {
		return &store.FootageSegment{Class: class, Objects: objs}
	}
	for _, c := range []struct {
		name     string
		seg      *store.FootageSegment
		elevated int
		want     bool
	}{
		{"no record", nil, 3, false},
		{"motion with objects and events", seg(store.FootageMotion, objects), 2, false},
		{"quiet with objects and events", seg(store.FootageQuiet, objects), 2, false},
		{"unknown with objects and events", seg(store.FootageUnknown, objects), 2, false},
		{"interesting with objects", seg(store.FootageInteresting, objects), 0, true},
		{"interesting with elevated events", seg(store.FootageInteresting, nil), 1, true},
		{"interesting with both", seg(store.FootageInteresting, objects), 4, true},
		{"interesting only because the assistant spoke", seg(store.FootageInteresting, nil), 0, false},
		{"interesting with only noted things", seg(store.FootageInteresting, noted), 0, false},
		{"only noted things and an elevated event", seg(store.FootageInteresting, noted), 1, true},
		{"noted things and a backpack", seg(store.FootageInteresting, append(noted[:2:2], store.FootageCount{Label: "backpack", Kind: "object", Count: 1})), 0, true},
		{"an unknown label of kind vehicle", seg(store.FootageInteresting, []store.FootageCount{{Label: "lorry", Kind: "vehicle", Count: 1}}), 0, true},
		{"an unknown label of kind object", seg(store.FootageInteresting, []store.FootageCount{{Label: "gadget", Kind: "object", Count: 1}}), 0, false},
		{"an unknown label of no kind", seg(store.FootageInteresting, []store.FootageCount{{Label: "gadget", Count: 1}}), 0, false},
		{"motion with a backpack", seg(store.FootageMotion, []store.FootageCount{{Label: "backpack", Kind: "object", Count: 1}}), 0, false},
	} {
		if got := Footage(c.seg, c.elevated); got != c.want {
			t.Errorf("%s: Footage = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestRaisingObjects(t *testing.T) {
	if n := RaisingObjects(nil); n != 0 {
		t.Errorf("no record: %d", n)
	}
	seg := &store.FootageSegment{Objects: []store.FootageCount{
		{Label: "person", Kind: "person", Count: 3},
		{Label: "chair", Kind: "object", Count: 2},
		{Label: "knife", Kind: "object", Count: 1},
		{Label: "truck", Count: 1},                  // a known label needs no kind
		{Label: "lorry", Kind: "vehicle", Count: 1}, // unknown label: by its kind
		{Label: "gadget", Kind: "object", Count: 1},
		{Label: "tv", Kind: "object", Count: 1},
	}}
	if n := RaisingObjects(seg); n != 4 {
		t.Errorf("RaisingObjects = %d, want 4 (person, knife, truck, lorry)", n)
	}
}

// The Go rule and the SQL that counts by it must agree: for every row of
// the table, an event of that type and source alone in a store is
// counted by CountElevatedEvents exactly when Event says yes.
func TestEventAgreesWithSQL(t *testing.T) {
	ctx := context.Background()
	s, err := store.Open(filepath.Join(t.TempDir(), "recorder.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	t0 := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	for i, c := range eventCases {
		if _, err := s.EventTypes.GetByID(ctx, c.typeID); err != nil {
			if err := s.EventTypes.Insert(ctx, &store.EventType{ID: c.typeID, DisplayName: c.typeID, Vendor: "custom"}); err != nil {
				t.Fatalf("event type %s: %v", c.typeID, err)
			}
		}
		// A camera for each row, so each event is alone.
		cam := &store.Camera{
			ID: uuid.NewString(), Name: "cam-" + uuid.NewString(), SourceType: "rtsp",
			SourceURL: "rtsp://example.invalid/stream", Enabled: true,
		}
		if err := s.Cameras.Insert(ctx, cam); err != nil {
			t.Fatalf("camera: %v", err)
		}
		at := t0.Add(time.Duration(i) * time.Minute)
		source := c.source
		if source == "" {
			// The column cannot be empty; any source that is not the
			// assistant's stands for "not known".
			source = "internal"
		}
		if err := s.Events.Insert(ctx, &store.Event{
			ID: uuid.NewString(), CameraID: cam.ID, TypeID: c.typeID, Source: source,
			OccurredAt: at, ReceivedAt: at, ExpiresAt: at.Add(24 * time.Hour),
		}); err != nil {
			t.Fatalf("event %s/%s: %v", c.typeID, c.source, err)
		}

		n, err := s.Footage.CountElevatedEvents(ctx, cam.ID, at.Add(-time.Minute), at.Add(time.Minute))
		if err != nil {
			t.Fatalf("count %s/%s: %v", c.typeID, c.source, err)
		}
		want := 0
		if Event(c.typeID, c.source) {
			want = 1
		}
		if n != want {
			t.Errorf("%s from %q: SQL counts %d, Event says %v", c.typeID, c.source, n, Event(c.typeID, c.source))
		}
		// Both ends of the span are in.
		if n, _ := s.Footage.CountElevatedEvents(ctx, cam.ID, at, at); n != want {
			t.Errorf("%s from %q at both ends: %d, want %d", c.typeID, c.source, n, want)
		}
		// Outside the span it is not counted.
		if n, _ := s.Footage.CountElevatedEvents(ctx, cam.ID, at.Add(time.Second), at.Add(time.Minute)); n != 0 {
			t.Errorf("%s from %q after it happened: %d", c.typeID, c.source, n)
		}

		// EventsIn carries the source, so the Go rule gives the same
		// answer on what the store read back.
		evs, err := s.Footage.EventsIn(ctx, cam.ID, at, at.Add(time.Minute))
		if err != nil || len(evs) != 1 {
			t.Fatalf("events in for %s/%s: %v %v", c.typeID, c.source, evs, err)
		}
		if evs[0].Source != source || evs[0].TypeID != c.typeID {
			t.Errorf("EventsIn returned %+v, want %s from %s", evs[0], c.typeID, source)
		}
		if got := Event(evs[0].TypeID, evs[0].Source); (got && want != 1) || (!got && want != 0) {
			t.Errorf("%s from %q read back: Event = %v, SQL counted %d", c.typeID, source, got, n)
		}
	}

	// Span edges, as for CountInterestingEvents: either of an event's
	// times places it, a bookmark only by the moment it marks.
	cam := &store.Camera{
		ID: uuid.NewString(), Name: "skew", SourceType: "rtsp",
		SourceURL: "rtsp://example.invalid/stream", Enabled: true,
	}
	if err := s.Cameras.Insert(ctx, cam); err != nil {
		t.Fatalf("camera: %v", err)
	}
	min := func(m int) time.Time { return t0.Add(24*time.Hour + time.Duration(m)*time.Minute) }
	add := func(typeID, source string, occurred, received int) {
		t.Helper()
		if err := s.Events.Insert(ctx, &store.Event{
			ID: uuid.NewString(), CameraID: cam.ID, TypeID: typeID, Source: source,
			OccurredAt: min(occurred), ReceivedAt: min(received), ExpiresAt: min(received).Add(24 * time.Hour),
		}); err != nil {
			t.Fatalf("event %s: %v", typeID, err)
		}
	}
	add("tamper", "onvif", 70, 10)           // the camera's clock is an hour ahead
	add("bookmark", "user", 20, 500)         // saved long after the moment it marks
	add("talk", store.EventSourceAI, 75, 12) // the assistant's, also skewed
	add("motion", "onvif", 76, 13)           // plain motion, also skewed
	for _, c := range []struct{ from, to, want int }{
		{0, 15, 1},    // tamper by the time it was received
		{0, 60, 2},    // tamper and the bookmark
		{60, 120, 1},  // tamper by the camera's time
		{480, 540, 0}, // where the bookmark was saved
		{11, 14, 0},   // the assistant's talk and motion only
	} {
		n, err := s.Footage.CountElevatedEvents(ctx, cam.ID, min(c.from), min(c.to))
		if err != nil || n != c.want {
			t.Errorf("elevated in [%d,%d]: n=%d err=%v, want %d", c.from, c.to, n, err, c.want)
		}
	}

	if _, err := s.Footage.CountElevatedEvents(canceled(), cam.ID, min(0), min(1)); !errors.Is(err, context.Canceled) {
		t.Errorf("a failed count must be an error, got %v", err)
	}
}

func canceled() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}
