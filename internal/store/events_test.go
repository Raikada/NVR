package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func mustInsertEvent(t *testing.T, s *Store, e *Event) {
	t.Helper()
	if err := s.Events.Insert(context.Background(), e); err != nil {
		t.Fatalf("insert event: %v", err)
	}
}

func newEvent(camID, typeID string, occurredAt time.Time) *Event {
	return &Event{
		ID:         uuid.NewString(),
		CameraID:   camID,
		TypeID:     typeID,
		Source:     "internal",
		OccurredAt: occurredAt,
		ReceivedAt: occurredAt,
		ExpiresAt:  occurredAt.Add(24 * time.Hour),
	}
}

func TestEvents_InsertAndGet(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	cam := newCamera("ev-cam")
	mustInsertCamera(t, s, cam)

	when := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	e := newEvent(cam.ID, "motion", when)
	e.Severity = "warning"
	e.PayloadJSON = `{"x":1}`
	e.RegionJSON = `[[0,0],[1,1]]`
	mustInsertEvent(t, s, e)

	got, err := s.Events.GetByID(ctx, e.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.CameraID != cam.ID || got.TypeID != "motion" || got.Severity != "warning" {
		t.Errorf("got %+v", got)
	}
	if got.PayloadJSON != `{"x":1}` || got.RegionJSON != `[[0,0],[1,1]]` {
		t.Errorf("payload/region: %+v", got)
	}
	if !got.OccurredAt.Equal(when) {
		t.Errorf("occurred_at: %v", got.OccurredAt)
	}
}

func TestEvents_InsertWithoutSeverity(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	cam := newCamera("ev-no-sev")
	mustInsertCamera(t, s, cam)

	when := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	e := newEvent(cam.ID, "motion", when)
	mustInsertEvent(t, s, e)

	got, err := s.Events.GetByID(ctx, e.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Severity != "" {
		t.Errorf("severity: %q", got.Severity)
	}
}

func TestEvents_GetByID_NotFound(t *testing.T) {
	s := mustOpenStore(t)
	_, err := s.Events.GetByID(context.Background(), "missing")
	if !errors.Is(err, ErrEventNotFound) {
		t.Errorf("expected ErrEventNotFound; got %v", err)
	}
}

func TestEvents_ListFilters(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()

	cam1 := newCamera("ev-list-1")
	cam2 := newCamera("ev-list-2")
	mustInsertCamera(t, s, cam1)
	mustInsertCamera(t, s, cam2)

	base := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 5; i++ {
		e := newEvent(cam1.ID, "motion", base.Add(time.Duration(i)*time.Hour))
		e.Severity = "info"
		mustInsertEvent(t, s, e)
	}
	for i := 0; i < 3; i++ {
		e := newEvent(cam2.ID, "doorbell", base.Add(time.Duration(i)*time.Hour))
		e.Severity = "critical"
		mustInsertEvent(t, s, e)
	}

	got, _, err := s.Events.List(ctx, ListEventsFilter{})
	if err != nil {
		t.Fatalf("list all: %v", err)
	}
	if len(got) != 8 {
		t.Errorf("all: %d", len(got))
	}

	got, _, _ = s.Events.List(ctx, ListEventsFilter{CameraIDs: []string{cam1.ID}})
	if len(got) != 5 {
		t.Errorf("by camera: %d", len(got))
	}

	got, _, _ = s.Events.List(ctx, ListEventsFilter{TypeIDs: []string{"doorbell"}})
	if len(got) != 3 {
		t.Errorf("by type: %d", len(got))
	}

	got, _, _ = s.Events.List(ctx, ListEventsFilter{
		From: base.Add(2 * time.Hour),
		To:   base.Add(3 * time.Hour),
	})
	if len(got) != 3 { // motion @ +2,+3 + doorbell @ +2.
		t.Errorf("time range: %d", len(got))
	}

	got, _, _ = s.Events.List(ctx, ListEventsFilter{MinSev: "critical"})
	if len(got) != 3 {
		t.Errorf("min sev: %d", len(got))
	}
}

func TestEvents_ListPagination(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	cam := newCamera("ev-page")
	mustInsertCamera(t, s, cam)

	base := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	ids := make([]string, 0, 10)
	for i := 0; i < 10; i++ {
		e := newEvent(cam.ID, "motion", base.Add(time.Duration(i)*time.Minute))
		mustInsertEvent(t, s, e)
		ids = append(ids, e.ID)
	}

	page1, cursor1, err := s.Events.List(ctx, ListEventsFilter{Limit: 4})
	if err != nil {
		t.Fatalf("page1: %v", err)
	}
	if len(page1) != 4 || cursor1 == "" {
		t.Fatalf("page1 len=%d cursor=%q", len(page1), cursor1)
	}
	page2, cursor2, _ := s.Events.List(ctx, ListEventsFilter{Limit: 4, Cursor: cursor1})
	if len(page2) != 4 || cursor2 == "" {
		t.Fatalf("page2 len=%d cursor=%q", len(page2), cursor2)
	}
	page3, cursor3, _ := s.Events.List(ctx, ListEventsFilter{Limit: 4, Cursor: cursor2})
	if len(page3) != 2 || cursor3 != "" {
		t.Errorf("page3 len=%d cursor=%q", len(page3), cursor3)
	}
	// Pages should be disjoint.
	seen := map[string]bool{}
	for _, e := range page1 {
		seen[e.ID] = true
	}
	for _, e := range page2 {
		if seen[e.ID] {
			t.Fatalf("dup id: %s", e.ID)
		}
		seen[e.ID] = true
	}
	for _, e := range page3 {
		if seen[e.ID] {
			t.Fatalf("dup id: %s", e.ID)
		}
		seen[e.ID] = true
	}
}

func TestEvents_OnlyUnack(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	cam := newCamera("ev-ack")
	mustInsertCamera(t, s, cam)
	user := &LocalUser{ID: uuid.NewString(), Username: "u-ack", PasswordHash: "h", IsActive: true}
	_ = s.LocalUsers.Insert(ctx, user)

	when := time.Now().UTC()
	e1 := newEvent(cam.ID, "motion", when)
	mustInsertEvent(t, s, e1)
	e2 := newEvent(cam.ID, "motion", when.Add(time.Second))
	mustInsertEvent(t, s, e2)

	if err := s.Events.Acknowledge(ctx, e1.ID, user.ID); err != nil {
		t.Fatalf("ack: %v", err)
	}
	got, _, _ := s.Events.List(ctx, ListEventsFilter{OnlyUnack: true})
	if len(got) != 1 || got[0].ID != e2.ID {
		t.Errorf("only unack: %+v", got)
	}
}

func TestEvents_AcknowledgeIdempotent(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	cam := newCamera("ack-idem")
	mustInsertCamera(t, s, cam)
	user := &LocalUser{ID: uuid.NewString(), Username: "u-idem", PasswordHash: "h", IsActive: true}
	_ = s.LocalUsers.Insert(ctx, user)

	e := newEvent(cam.ID, "motion", time.Now().UTC())
	mustInsertEvent(t, s, e)

	if err := s.Events.Acknowledge(ctx, e.ID, user.ID); err != nil {
		t.Fatalf("first ack: %v", err)
	}
	got, _ := s.Events.GetByID(ctx, e.ID)
	first := got.AcknowledgedAt

	time.Sleep(2 * time.Millisecond)
	if err := s.Events.Acknowledge(ctx, e.ID, user.ID); err != nil {
		t.Fatalf("second ack: %v", err)
	}
	got, _ = s.Events.GetByID(ctx, e.ID)
	if !got.AcknowledgedAt.Equal(first) {
		t.Errorf("ack timestamp got rewritten")
	}

	if err := s.Events.Acknowledge(ctx, "missing", user.ID); !errors.Is(err, ErrEventNotFound) {
		t.Errorf("expected ErrEventNotFound; got %v", err)
	}
}

func TestEvents_DeleteExpired(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	cam := newCamera("ev-exp")
	mustInsertCamera(t, s, cam)

	now := time.Now().UTC()
	// Two expired, one in the future.
	for i := 0; i < 2; i++ {
		e := newEvent(cam.ID, "motion", now.Add(-time.Hour))
		e.ExpiresAt = now.Add(-time.Minute - time.Duration(i)*time.Second)
		mustInsertEvent(t, s, e)
	}
	live := newEvent(cam.ID, "motion", now)
	live.ExpiresAt = now.Add(time.Hour)
	mustInsertEvent(t, s, live)

	n, err := s.Events.DeleteExpired(ctx, 100)
	if err != nil {
		t.Fatalf("delete expired: %v", err)
	}
	if n != 2 {
		t.Errorf("count: %d", n)
	}
	got, err := s.Events.GetByID(ctx, live.ID)
	if err != nil || got == nil {
		t.Errorf("live row removed unexpectedly: %v", err)
	}
}

func TestEvents_CountByCameraSince(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	cam := newCamera("ev-count")
	mustInsertCamera(t, s, cam)

	base := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 4; i++ {
		mustInsertEvent(t, s, newEvent(cam.ID, "motion", base.Add(time.Duration(i)*time.Hour)))
	}

	n, err := s.Events.CountByCameraSince(ctx, cam.ID, base.Add(2*time.Hour))
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 2 {
		t.Errorf("count: %d", n)
	}
}

// Used to keep fmt import alive even if other tests are pruned.
var _ = fmt.Sprintf

// Ids are random, so "newest first" has to come from the time the
// event occurred, page after page.
func TestEvents_ListIsNewestFirstByTime(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	if err := s.Cameras.Insert(ctx, &Camera{ID: "cam-order", Name: "order", SourceType: "rtsp", SourceURL: "rtsp://192.0.2.1/s", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	// Ids deliberately run against time.
	ids := []string{"e", "a", "d", "b", "c", "f", "0"}
	for i, id := range ids {
		at := base.Add(time.Duration(i) * time.Minute)
		err := s.Events.Insert(ctx, &Event{
			ID: id, CameraID: "cam-order", TypeID: "motion", Source: "test",
			OccurredAt: at, ReceivedAt: at, Severity: "info", ExpiresAt: at.Add(24 * time.Hour),
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	var got []string
	cursor := ""
	for page := 0; page < 10; page++ {
		evs, next, err := s.Events.List(ctx, ListEventsFilter{CameraIDs: []string{"cam-order"}, Limit: 3, Cursor: cursor})
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range evs {
			got = append(got, e.ID)
		}
		if next == "" {
			break
		}
		cursor = next
	}
	want := "0 f c b d a e"
	if strings.Join(got, " ") != want {
		t.Errorf("order: got %q, want %q", strings.Join(got, " "), want)
	}
}

// A row stores its label, trail and report count; a row written without
// them reads back empty, with one report.
func TestEvents_InsertLabelAndTrail(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	cam := newCamera("trail-cam")
	mustInsertCamera(t, s, cam)
	when := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)

	plain := newEvent(cam.ID, "motion", when)
	mustInsertEvent(t, s, plain)
	got, err := s.Events.GetByID(ctx, plain.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Label != "" || !got.LastAt.IsZero() || got.Reports != 1 || got.StepsJSON != "" ||
		got.AssistantJSON != "" || !got.UpdatedAt.IsZero() {
		t.Fatalf("a plain row has new fields set: %+v", got)
	}

	full := newEvent(cam.ID, "animal", when)
	full.Label = "dog"
	full.StepsJSON = `[{"by":"local_detection","said":"animal","label":"dog"}]`
	full.Reports = 3
	mustInsertEvent(t, s, full)
	got, err = s.Events.GetByID(ctx, full.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Label != "dog" || got.StepsJSON != full.StepsJSON || got.Reports != 3 {
		t.Fatalf("label, trail and reports: %+v", got)
	}
}

func TestEvents_JoinRepeat(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	cam := newCamera("join-cam")
	mustInsertCamera(t, s, cam)
	when := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)

	e := newEvent(cam.ID, "person", when)
	e.Source = "amcrest"
	e.Severity = "warning"
	e.PayloadJSON = `{"from":"camera"}`
	e.StepsJSON = `[{"by":"camera","said":"person"}]`
	e.AcknowledgedAt = when.Add(time.Second)
	mustInsertEvent(t, s, e)

	before := time.Now().UTC().Add(-time.Second)
	got, err := s.Events.Join(ctx, EventJoin{
		ID: e.ID, At: when.Add(20 * time.Second), StepsJSON: `[{"by":"camera"},{"by":"local_detection"}]`,
		Label: "person",
	})
	if err != nil {
		t.Fatalf("join: %v", err)
	}
	if got.Reports != 2 || !got.LastAt.Equal(when.Add(20*time.Second)) || got.Label != "person" ||
		got.StepsJSON != `[{"by":"camera"},{"by":"local_detection"}]` {
		t.Fatalf("after a repeat: %+v", got)
	}
	if got.UpdatedAt.Before(before) {
		t.Fatalf("updated_at was not set: %v", got.UpdatedAt)
	}
	// A repeat changes nothing else.
	if got.TypeID != "person" || got.Source != "amcrest" || got.PayloadJSON != `{"from":"camera"}` ||
		got.Severity != "warning" || !got.OccurredAt.Equal(when) || !got.ReceivedAt.Equal(when) ||
		!got.ExpiresAt.Equal(e.ExpiresAt) || !got.AcknowledgedAt.Equal(when.Add(time.Second)) {
		t.Fatalf("a repeat changed what it must not: %+v", got)
	}

	// The label is stored only while there is none; an earlier report
	// does not move last_at back; reports keeps counting.
	got, err = s.Events.Join(ctx, EventJoin{
		ID: e.ID, At: when.Add(5 * time.Second), StepsJSON: `[{"by":"camera"}]`, Label: "someone else",
	})
	if err != nil {
		t.Fatalf("second join: %v", err)
	}
	if got.Reports != 3 || got.Label != "person" || !got.LastAt.Equal(when.Add(20*time.Second)) {
		t.Fatalf("after a second repeat: %+v", got)
	}
	// A report stamped before the event began leaves last_at at the
	// time the event has.
	early := newEvent(cam.ID, "motion", when)
	mustInsertEvent(t, s, early)
	got, err = s.Events.Join(ctx, EventJoin{ID: early.ID, At: when.Add(-time.Minute), StepsJSON: `[]`})
	if err != nil || !got.LastAt.Equal(when) || got.Reports != 2 || got.Label != "" {
		t.Fatalf("a report from before the event: %+v err %v", got, err)
	}

	if _, err := s.Events.Join(ctx, EventJoin{ID: "missing", At: when, StepsJSON: `[]`}); !errors.Is(err, ErrEventNotFound) {
		t.Fatalf("join on a missing event: %v", err)
	}
}

func TestEvents_JoinUpgrade(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	cam := newCamera("upgrade-cam")
	mustInsertCamera(t, s, cam)
	when := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)

	// Motion is kept 90 days.
	e := newEvent(cam.ID, "motion", when)
	e.Source = "onvif"
	e.Severity = "info"
	e.PayloadJSON = `{"from":"camera"}`
	e.RegionJSON = `[[0,0]]`
	e.ExpiresAt = when.Add(90 * 24 * time.Hour)
	mustInsertEvent(t, s, e)

	// A person is kept 7: expires_at must not come forward.
	got, err := s.Events.Join(ctx, EventJoin{
		ID: e.ID, At: when.Add(time.Second), StepsJSON: `[{"by":"camera"},{"by":"local_detection"}]`,
		Label: "person", TypeID: "person", Source: "local_detection", PayloadJSON: `{"from":"detector"}`,
		ExpiresAt: when.Add(7 * 24 * time.Hour),
	})
	if err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	if got.TypeID != "person" || got.Source != "local_detection" || got.PayloadJSON != `{"from":"detector"}` ||
		got.Label != "person" || got.Reports != 2 || !got.LastAt.Equal(when.Add(time.Second)) {
		t.Fatalf("after the upgrade: %+v", got)
	}
	if !got.ExpiresAt.Equal(when.Add(90 * 24 * time.Hour)) {
		t.Fatalf("expires_at came forward: %v", got.ExpiresAt)
	}
	if got.ID != e.ID || !got.OccurredAt.Equal(when) || !got.ReceivedAt.Equal(when) ||
		got.Severity != "info" || got.RegionJSON != `[[0,0]]` {
		t.Fatalf("the upgrade changed what it must not: %+v", got)
	}
	if evs, _, _ := s.Events.List(ctx, ListEventsFilter{TypeIDs: []string{"person"}}); len(evs) != 1 || evs[0].ID != e.ID {
		t.Fatalf("type_id=person does not find the upgraded event: %+v", evs)
	}
	if evs, _, _ := s.Events.List(ctx, ListEventsFilter{TypeIDs: []string{"motion"}}); len(evs) != 0 {
		t.Fatalf("type_id=motion still finds it: %+v", evs)
	}

	// The other way round: a short-lived event that takes a type kept
	// longer is kept longer. An upgrade always stores its label, and an
	// empty one leaves what is there; an empty payload clears the old one.
	short := newEvent(cam.ID, "motion", when)
	short.Label = "old"
	short.PayloadJSON = `{"a":1}`
	short.ExpiresAt = when.Add(time.Hour)
	mustInsertEvent(t, s, short)
	got, err = s.Events.Join(ctx, EventJoin{
		ID: short.ID, At: when.Add(time.Second), StepsJSON: `[]`,
		TypeID: "vehicle", Source: "local_detection", ExpiresAt: when.Add(48 * time.Hour),
	})
	if err != nil {
		t.Fatalf("second upgrade: %v", err)
	}
	if !got.ExpiresAt.Equal(when.Add(48*time.Hour)) || got.Label != "old" || got.PayloadJSON != "" || got.TypeID != "vehicle" {
		t.Fatalf("after the second upgrade: %+v", got)
	}
	third := newEvent(cam.ID, "motion", when)
	third.Label = "old"
	third.ExpiresAt = when.Add(48 * time.Hour)
	mustInsertEvent(t, s, third)
	got, err = s.Events.Join(ctx, EventJoin{
		ID: third.ID, At: when.Add(2 * time.Second), StepsJSON: `[]`,
		Label: "truck", TypeID: "vehicle", Source: "local_detection",
	})
	if err != nil || got.Label != "truck" || !got.ExpiresAt.Equal(when.Add(48*time.Hour)) || got.Reports != 2 {
		t.Fatalf("an upgrade with a label and no expiry: %+v err %v", got, err)
	}
}

func TestEvents_SetAssistant(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	cam := newCamera("judge-cam")
	mustInsertCamera(t, s, cam)
	when := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	e := newEvent(cam.ID, "person", when)
	e.StepsJSON = `[{"by":"camera"}]`
	mustInsertEvent(t, s, e)

	got, err := s.Events.SetAssistant(ctx, e.ID, `{"task":"notification"}`, `[{"by":"camera"},{"by":"assistant"}]`)
	if err != nil {
		t.Fatalf("set: %v", err)
	}
	if got.AssistantJSON != `{"task":"notification"}` || got.StepsJSON != `[{"by":"camera"},{"by":"assistant"}]` ||
		got.UpdatedAt.IsZero() || got.Reports != 1 || !got.LastAt.IsZero() {
		t.Fatalf("after set: %+v", got)
	}
	// "" leaves the judgement and still stores the trail.
	got, err = s.Events.SetAssistant(ctx, e.ID, "", `[{"by":"camera"},{"by":"assistant"},{"by":"assistant"}]`)
	if err != nil {
		t.Fatalf("set with no judgement: %v", err)
	}
	if got.AssistantJSON != `{"task":"notification"}` || !strings.HasSuffix(got.StepsJSON, `{"by":"assistant"}]`) ||
		strings.Count(got.StepsJSON, "assistant") != 2 {
		t.Fatalf("after set with no judgement: %+v", got)
	}
	if _, err := s.Events.SetAssistant(ctx, "missing", `{}`, `[]`); !errors.Is(err, ErrEventNotFound) {
		t.Fatalf("set on a missing event: %v", err)
	}
}

func TestEvents_ListByLabel(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	cam := newCamera("label-cam")
	mustInsertCamera(t, s, cam)
	when := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	for i, c := range []struct{ typ, label string }{
		{"animal", "dog"}, {"animal", "cat"}, {"vehicle", "car"}, {"motion", ""}, {"animal", "dog"},
	} {
		e := newEvent(cam.ID, c.typ, when.Add(time.Duration(i)*time.Minute))
		e.Label = c.label
		mustInsertEvent(t, s, e)
	}
	count := func(f ListEventsFilter) int {
		t.Helper()
		evs, _, err := s.Events.List(ctx, f)
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		return len(evs)
	}
	if n := count(ListEventsFilter{Labels: []string{"dog"}}); n != 2 {
		t.Fatalf("dog: %d", n)
	}
	if n := count(ListEventsFilter{Labels: []string{"dog", "car"}}); n != 3 {
		t.Fatalf("dog or car: %d", n)
	}
	if n := count(ListEventsFilter{Labels: []string{"horse"}}); n != 0 {
		t.Fatalf("horse: %d", n)
	}
	// The label is matched whole.
	if n := count(ListEventsFilter{Labels: []string{"do"}}); n != 0 {
		t.Fatalf("part of a label: %d", n)
	}
	if n := count(ListEventsFilter{Labels: []string{"dog"}, TypeIDs: []string{"vehicle"}}); n != 0 {
		t.Fatalf("dog among vehicles: %d", n)
	}
	if n := count(ListEventsFilter{}); n != 5 {
		t.Fatalf("no label filter: %d", n)
	}
}

func TestEvents_OpenSightings(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	cam := newCamera("open-cam")
	mustInsertCamera(t, s, cam)
	other := newCamera("open-other")
	mustInsertCamera(t, s, other)
	t0 := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	at := func(min int) time.Time { return t0.Add(time.Duration(min) * time.Minute) }

	add := func(id, camID, typ string, min int) {
		t.Helper()
		e := newEvent(camID, typ, at(min))
		e.ID = id
		mustInsertEvent(t, s, e)
	}
	add("old-motion", cam.ID, "motion", 0)
	add("old-person", cam.ID, "person", 1) // a later report joins it at minute 12
	add("doorbell", cam.ID, "doorbell", 11)
	add("vehicle", cam.ID, "vehicle", 11)
	add("motion", cam.ID, "motion", 12)
	add("elsewhere", other.ID, "person", 12)
	if _, err := s.Events.Join(ctx, EventJoin{ID: "old-person", At: at(12), StepsJSON: `[]`}); err != nil {
		t.Fatalf("join: %v", err)
	}

	types := []string{"motion", "person", "vehicle", "animal", "object"}
	evs, err := s.Events.OpenSightings(ctx, cam.ID, types, at(10))
	if err != nil {
		t.Fatalf("open sightings: %v", err)
	}
	var ids []string
	for _, e := range evs {
		ids = append(ids, e.ID)
	}
	// Oldest first; the old person event is in by its latest report, the
	// old motion event is out, the doorbell is not a sighting.
	if got := strings.Join(ids, " "); got != "old-person vehicle motion" {
		t.Fatalf("open sightings: %q", got)
	}
	if !evs[0].LastAt.Equal(at(12)) || !evs[0].ReceivedAt.Equal(at(1)) {
		t.Fatalf("the joined event: %+v", evs[0])
	}
	// At exactly since it is in.
	if evs, _ := s.Events.OpenSightings(ctx, cam.ID, types, at(12)); len(evs) != 2 {
		t.Fatalf("since minute 12: %d", len(evs))
	}
	if evs, _ := s.Events.OpenSightings(ctx, cam.ID, []string{"person"}, at(0)); len(evs) != 1 {
		t.Fatalf("only person: %d", len(evs))
	}
	if evs, err := s.Events.OpenSightings(ctx, cam.ID, nil, at(0)); err != nil || len(evs) != 0 {
		t.Fatalf("no types: %d err %v", len(evs), err)
	}

	// At most 50, and then the latest 50, oldest first.
	many := newCamera("open-many")
	mustInsertCamera(t, s, many)
	for i := 0; i < 60; i++ {
		e := newEvent(many.ID, "motion", t0.Add(time.Duration(i)*time.Second))
		e.ID = fmt.Sprintf("m-%02d", i)
		mustInsertEvent(t, s, e)
	}
	evs, err = s.Events.OpenSightings(ctx, many.ID, types, t0)
	if err != nil || len(evs) != 50 || evs[0].ID != "m-10" || evs[49].ID != "m-59" {
		t.Fatalf("the cap: %d rows, err %v", len(evs), err)
	}
}

// A named event never changes kind: an upgrade of an event that is no
// longer motion changes nothing and says so.
func TestEvents_JoinUpgradesOnlyMotion(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	cam := newCamera("named-cam")
	mustInsertCamera(t, s, cam)
	when := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)

	e := newEvent(cam.ID, "motion", when)
	mustInsertEvent(t, s, e)
	person, err := s.Events.Join(ctx, EventJoin{
		ID: e.ID, At: when.Add(time.Second), StepsJSON: `[{"by":"local_detection"}]`,
		Label: "person", TypeID: "person", Source: "local_detection", PayloadJSON: `{"p":1}`,
	})
	if err != nil || person.TypeID != "person" {
		t.Fatalf("upgrade to person: %+v err %v", person, err)
	}

	_, err = s.Events.Join(ctx, EventJoin{
		ID: e.ID, At: when.Add(2 * time.Second), StepsJSON: `[]`,
		Label: "car", TypeID: "vehicle", Source: "local_detection", PayloadJSON: `{"v":1}`,
	})
	if !errors.Is(err, ErrEventNamed) {
		t.Fatalf("an upgrade of a person event: got %v, want ErrEventNamed", err)
	}
	got, err := s.Events.GetByID(ctx, e.ID)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if got.TypeID != "person" || got.Label != "person" || got.PayloadJSON != `{"p":1}` ||
		got.Reports != 2 || !got.LastAt.Equal(when.Add(time.Second)) || got.StepsJSON != `[{"by":"local_detection"}]` {
		t.Fatalf("the refused upgrade changed the row: %+v", got)
	}

	// A repeat still joins it.
	got, err = s.Events.Join(ctx, EventJoin{ID: e.ID, At: when.Add(3 * time.Second), StepsJSON: `[]`})
	if err != nil || got.Reports != 3 || got.TypeID != "person" {
		t.Fatalf("a repeat on the person event: %+v err %v", got, err)
	}

	// An upgrade of an event that is gone is still "not found".
	_, err = s.Events.Join(ctx, EventJoin{ID: "missing", At: when, StepsJSON: `[]`, TypeID: "person"})
	if !errors.Is(err, ErrEventNotFound) {
		t.Fatalf("an upgrade of a missing event: got %v, want ErrEventNotFound", err)
	}
}

// The alerts filter keeps the types nobody should miss and what the
// assistant found worth attention, and nothing it looked at and let go.
func TestEventsListAlerts(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	if err := s.Cameras.Insert(ctx, &Camera{ID: "cam-a", Name: "a", SourceType: "rtsp", SourceURL: "rtsp://x/s", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	add := func(id, typeID, assistant string) {
		t.Helper()
		if err := s.Events.Insert(ctx, &Event{
			ID: id, CameraID: "cam-a", TypeID: typeID, Source: "detect", OccurredAt: now, Severity: "info",
			PayloadJSON: `{}`, ExpiresAt: now.Add(time.Hour),
		}); err != nil {
			t.Fatal(err)
		}
		if assistant != "" {
			if _, err := s.Events.SetAssistant(ctx, id, assistant, `[]`); err != nil {
				t.Fatal(err)
			}
		}
	}
	add("plain", "motion", "")
	add("dismissed", "person", `{"task":"triage","summary":"x","score":20,"model":"m"}`)
	add("scored", "person", `{"task":"triage","summary":"x","score":70,"model":"m"}`)
	add("flagged", "vehicle", `{"task":"notification","summary":"x","alert":true,"model":"m"}`)
	add("quiet", "vehicle", `{"task":"notification","summary":"x","urgency":"low","model":"m"}`)
	add("offline", "camera_offline", "")
	rows, _, err := s.Events.List(ctx, ListEventsFilter{Alerts: true, Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, r := range rows {
		got[r.ID] = true
	}
	want := map[string]bool{"scored": true, "flagged": true, "offline": true}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for id := range want {
		if !got[id] {
			t.Fatalf("missing %s in %v", id, got)
		}
	}
}
