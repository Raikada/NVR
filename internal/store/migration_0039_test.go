package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pressly/goose/v3"
)

// eventColumns returns the names of the columns of the events table.
func eventColumns(t *testing.T, s *Store) map[string]bool {
	t.Helper()
	rows, err := s.DB.Query(`SELECT name FROM pragma_table_info('events')`)
	if err != nil {
		t.Fatalf("table info: %v", err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan: %v", err)
		}
		out[name] = true
	}
	return out
}

var oneEventColumns = []string{"label", "last_at", "first_at", "reports", "steps_json", "assistant_json", "updated_at"}

// Migration 0039 is applied to a recorder that already has events,
// snapshots, subscriptions and a custom event type an operator named
// "object". Everything must survive Up, Down and Up again, and the
// operator's type must stay the operator's.
func TestMigrations_OneEventKeepsExistingRows(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "recorder.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer s.Close()
	ctx := context.Background()

	if err := goose.DownTo(s.DB, "migrations", 38); err != nil {
		t.Fatalf("down to 0038: %v", err)
	}
	cols := eventColumns(t, s)
	for _, c := range oneEventColumns {
		if cols[c] {
			t.Fatalf("column %s is still there after going back to 0038", c)
		}
	}
	var n int
	if err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM event_types WHERE id = 'object'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("0038 has %d object types (err %v)", n, err)
	}

	// The recorder as v1.17.3 left it.
	cam := newCamera("mig39-cam")
	mustInsertCamera(t, s, cam)
	when := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	if _, err := s.DB.ExecContext(ctx, `
		INSERT INTO event_types (id, display_name, vendor, description, capture_snapshot)
		VALUES ('object', 'Thing on the bench', 'custom', 'made by an operator', 0)`); err != nil {
		t.Fatalf("custom object type: %v", err)
	}
	insertOld := func(id, typeID string, at time.Time) {
		t.Helper()
		if _, err := s.DB.ExecContext(ctx, `
			INSERT INTO events (id, camera_id, type_id, source, occurred_at, received_at, severity, payload_json, expires_at)
			VALUES (?, ?, ?, 'onvif', ?, ?, 'info', '{"x":1}', ?)`,
			id, cam.ID, typeID, FormatTime(at), FormatTime(at), FormatTime(at.Add(24*time.Hour))); err != nil {
			t.Fatalf("insert event %s as 0038 has it: %v", id, err)
		}
	}
	insertOld("ev-motion", "motion", when)
	insertOld("ev-person", "person", when.Add(time.Minute))
	insertOld("ev-custom-object", "object", when.Add(2*time.Minute))
	if err := s.EventSnapshots.Insert(ctx, &EventSnapshot{
		EventID: "ev-person", Kind: "full", Width: 640, Height: 360, Path: "/snap/ev-person-full.jpg",
		SizeBytes: 10, FetchedAt: when,
	}); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	tgt := mustInsertTarget(t, s, "webhook", "mig39-target", true)
	for _, typeID := range []string{"object", "person"} {
		if err := s.NotificationSubscriptions.Insert(ctx, &NotificationSubscription{
			ID: "sub-" + typeID, TargetID: tgt.ID, EventTypeID: typeID,
			QuietHoursStartMinute: -1, QuietHoursEndMinute: -1,
		}); err != nil {
			t.Fatalf("subscription to %s: %v", typeID, err)
		}
	}

	check := func(stage string, withColumns bool) {
		t.Helper()
		cols := eventColumns(t, s)
		for _, c := range oneEventColumns {
			if cols[c] != withColumns {
				t.Fatalf("%s: column %s present = %v", stage, c, cols[c])
			}
		}
		var name, vendor string
		var capture int
		if err := s.DB.QueryRowContext(ctx,
			`SELECT display_name, vendor, capture_snapshot FROM event_types WHERE id = 'object'`).Scan(&name, &vendor, &capture); err != nil {
			t.Fatalf("%s: the operator's object type is gone: %v", stage, err)
		}
		if name != "Thing on the bench" || vendor != "custom" || capture != 0 {
			t.Fatalf("%s: the operator's object type was changed: %q %q %d", stage, name, vendor, capture)
		}
		for table, want := range map[string]int{
			"events": 3, "event_snapshots": 1, "notification_subscriptions": 2,
		} {
			var n int
			if err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+table).Scan(&n); err != nil || n != want {
				t.Fatalf("%s: %s has %d rows, want %d (err %v)", stage, table, n, want, err)
			}
		}
	}

	if err := goose.Up(s.DB, "migrations"); err != nil {
		t.Fatalf("apply 0039: %v", err)
	}
	check("after 0039", true)

	// Rows from before read as events with one report and nothing new.
	for _, id := range []string{"ev-motion", "ev-person", "ev-custom-object"} {
		e, err := s.Events.GetByID(ctx, id)
		if err != nil {
			t.Fatalf("get %s: %v", id, err)
		}
		if e.Label != "" || !e.LastAt.IsZero() || e.Reports != 1 || e.StepsJSON != "" ||
			e.AssistantJSON != "" || !e.UpdatedAt.IsZero() {
			t.Fatalf("%s reads with new fields set: %+v", id, e)
		}
		if e.PayloadJSON != `{"x":1}` || e.Source != "onvif" {
			t.Fatalf("%s lost what it had: %+v", id, e)
		}
	}
	// The new columns work on an old row.
	if _, err := s.Events.Join(ctx, EventJoin{
		ID: "ev-motion", At: when.Add(5 * time.Second), StepsJSON: `[{"by":"camera"}]`,
		Label: "person", TypeID: "person", Source: "local_detection", PayloadJSON: `{"y":2}`,
		ExpiresAt: when.Add(7 * 24 * time.Hour),
	}); err != nil {
		t.Fatalf("join on a row from before: %v", err)
	}
	if evs, _, err := s.Events.List(ctx, ListEventsFilter{Labels: []string{"person"}}); err != nil || len(evs) != 1 {
		t.Fatalf("list by label: %d, err %v", len(evs), err)
	}
	var idx int
	if err := s.DB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = 'idx_events_label'`).Scan(&idx); err != nil || idx != 1 {
		t.Fatalf("idx_events_label: %d (err %v)", idx, err)
	}

	if err := goose.DownTo(s.DB, "migrations", 38); err != nil {
		t.Fatalf("down to 0038 again: %v", err)
	}
	// The operator's type, its event and its subscription are not ours to remove.
	check("after going back", false)
	if err := s.DB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE name = 'idx_events_label'`).Scan(&idx); err != nil || idx != 0 {
		t.Fatalf("idx_events_label after going back: %d (err %v)", idx, err)
	}
	// What an upgrade changed in released columns stays; the row is whole.
	var typeID, source string
	if err := s.DB.QueryRowContext(ctx,
		`SELECT type_id, source FROM events WHERE id = 'ev-motion'`).Scan(&typeID, &source); err != nil || typeID != "person" {
		t.Fatalf("ev-motion after going back: %q %q (err %v)", typeID, source, err)
	}

	if err := goose.Up(s.DB, "migrations"); err != nil {
		t.Fatalf("apply 0039 a second time: %v", err)
	}
	check("after 0039 a second time", true)
	e, err := s.Events.GetByID(ctx, "ev-motion")
	if err != nil {
		t.Fatalf("get after the second up: %v", err)
	}
	if e.Reports != 1 || e.Label != "" || e.StepsJSON != "" || !e.LastAt.IsZero() {
		t.Fatalf("after the second up the row should read as one from before: %+v", e)
	}
	// And the store works: a new event with a label and a trail.
	fresh := newEvent(cam.ID, "animal", when.Add(time.Hour))
	fresh.Label = "dog"
	fresh.StepsJSON = `[{"by":"local_detection","said":"animal"}]`
	mustInsertEvent(t, s, fresh)
	got, err := s.Events.GetByID(ctx, fresh.ID)
	if err != nil || got.Label != "dog" || got.Reports != 1 || got.StepsJSON == "" {
		t.Fatalf("insert after the second up: %+v err %v", got, err)
	}
}

// On a recorder where 0039 made the object type itself, going back
// removes the type together with the events and subscriptions that name
// it (they could not exist without it), and nothing else.
func TestMigrations_OneEventDownRemovesItsOwnType(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "recorder.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer s.Close()
	ctx := context.Background()

	typ, err := s.EventTypes.GetByID(ctx, "object")
	if err != nil {
		t.Fatalf("0039 did not make the object type: %v", err)
	}
	if typ.DisplayName != "Object" || typ.Vendor != "internal" {
		t.Fatalf("object type: %+v", typ)
	}
	var capture int
	if err := s.DB.QueryRowContext(ctx,
		`SELECT capture_snapshot FROM event_types WHERE id = 'object'`).Scan(&capture); err != nil || capture != 1 {
		t.Fatalf("object type captures a snapshot: %d (err %v)", capture, err)
	}
	// Kept as long as a person: there is no retention row of its own.
	keep, err := s.EventRetention.GetEffective(ctx, "object")
	if err != nil || keep != 7*24*time.Hour {
		t.Fatalf("object events are kept %v (err %v), want the default 7 days", keep, err)
	}

	cam := newCamera("mig39-own")
	mustInsertCamera(t, s, cam)
	when := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	obj := newEvent(cam.ID, "object", when)
	obj.Label = "backpack"
	mustInsertEvent(t, s, obj)
	person := newEvent(cam.ID, "person", when)
	person.Label = "person"
	mustInsertEvent(t, s, person)
	tgt := mustInsertTarget(t, s, "webhook", "mig39-own-target", true)
	for _, typeID := range []string{"object", "person"} {
		if err := s.NotificationSubscriptions.Insert(ctx, &NotificationSubscription{
			ID: uuid.NewString(), TargetID: tgt.ID, EventTypeID: typeID,
			QuietHoursStartMinute: -1, QuietHoursEndMinute: -1,
		}); err != nil {
			t.Fatalf("subscription to %s: %v", typeID, err)
		}
	}

	if err := goose.DownTo(s.DB, "migrations", 38); err != nil {
		t.Fatalf("down to 0038: %v", err)
	}
	for q, want := range map[string]int{
		`SELECT COUNT(*) FROM event_types WHERE id = 'object'`:                           0,
		`SELECT COUNT(*) FROM events WHERE type_id = 'object'`:                           0,
		`SELECT COUNT(*) FROM events WHERE type_id = 'person'`:                           1,
		`SELECT COUNT(*) FROM notification_subscriptions WHERE event_type_id = 'object'`: 0,
		`SELECT COUNT(*) FROM notification_subscriptions WHERE event_type_id = 'person'`: 1,
	} {
		var n int
		if err := s.DB.QueryRowContext(ctx, q).Scan(&n); err != nil || n != want {
			t.Fatalf("after going back, %s = %d, want %d (err %v)", q, n, want, err)
		}
	}

	if err := goose.Up(s.DB, "migrations"); err != nil {
		t.Fatalf("apply 0039 again: %v", err)
	}
	if _, err := s.EventTypes.GetByID(ctx, "object"); err != nil {
		t.Fatalf("the object type is not back: %v", err)
	}
	got, err := s.Events.GetByID(ctx, person.ID)
	if err != nil || got.Label != "" || got.Reports != 1 {
		t.Fatalf("the person event after going back and forth: %+v err %v", got, err)
	}
}
