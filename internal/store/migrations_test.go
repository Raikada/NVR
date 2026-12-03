package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/pressly/goose/v3"
)

// TestMigrations_AllTablesExist verifies that opening the DB applies every
// migration through 0023 and creates each expected table. We probe each
// table with `SELECT COUNT(*)` (returns 0 on empty); if a table is missing
// SQLite returns "no such table" which fails the test.
func TestMigrations_AllTablesExist(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(filepath.Join(dir, "recorder.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer s.Close()

	tables := []string{
		// 0001-0002 (existing)
		"local_users",
		"onvif_subscriptions",
		// 0003-0023 (new)
		"roles",
		"camera_groups",
		"cameras",
		"camera_credentials",
		"camera_capabilities",
		"camera_health",
		"recording_policies",
		"recording_schedules",
		"event_types",
		"event_retention",
		"events",
		"event_snapshots",
		"clips",
		"clip_segments",
		"notification_targets",
		"notification_subscriptions",
		"notification_outbox",
		"audit_log",
		"cloud_outbox",
		"system_settings",
		// 0043
		"ai_chat_pictures",
		"ai_questions",
		"ai_approvals",
	}
	ctx := context.Background()
	for _, table := range tables {
		var n int
		row := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table)
		if err := row.Scan(&n); err != nil {
			t.Errorf("table %s: %v", table, err)
		}
	}
}

// TestMigrations_SeedRows verifies that the migrations that include INSERT
// statements left their rows behind.
func TestMigrations_SeedRows(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(filepath.Join(dir, "recorder.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer s.Close()

	cases := []struct {
		query    string
		expected int
		desc     string
	}{
		{"SELECT COUNT(*) FROM roles", 5, "roles seeded with five tiers (Phase A B2)"},
		{"SELECT COUNT(*) FROM recording_policies WHERE id='policy_default'", 1, "default policy seeded"},
		{"SELECT COUNT(*) FROM event_types", 15, "event types seeded (incl. bookmark, Phase A B3, talk, and object)"},
		{"SELECT COUNT(*) FROM event_retention WHERE type_id='__default__'", 1, "default retention seeded"},
		{"SELECT COUNT(*) FROM system_settings WHERE key='lockout_threshold'", 1, "system_settings seeded"},
	}
	for _, tc := range cases {
		var n int
		if err := s.DB.QueryRow(tc.query).Scan(&n); err != nil {
			t.Errorf("%s: %v", tc.desc, err)
			continue
		}
		if n != tc.expected {
			t.Errorf("%s: expected %d rows, got %d", tc.desc, tc.expected, n)
		}
	}
}

// TestMigrations_AutoInvestigationsKeepsExistingRows takes a database
// back to how 0034 left it, puts a case and an event notification in
// it, and applies 0035 on top: the case must come out as one a person
// opened, and the notification must survive its table being rebuilt.
func TestMigrations_AutoInvestigationsKeepsExistingRows(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "recorder.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer s.Close()
	ctx := context.Background()

	cam := newCamera("mig-cam")
	mustInsertCamera(t, s, cam)
	ev := newEvent(cam.ID, "motion", time.Now().UTC())
	mustInsertEvent(t, s, ev)
	tgt := mustInsertTarget(t, s, "webhook", "mig-target", true)

	if err := goose.DownTo(s.DB, "migrations", 34); err != nil {
		t.Fatalf("down to 0034: %v", err)
	}
	if _, err := s.DB.ExecContext(ctx, `SELECT 1 FROM ai_incidents`); err == nil {
		t.Fatal("ai_incidents should be gone after going back to 0034")
	}
	if _, err := s.DB.ExecContext(ctx, `
		INSERT INTO cases (id, title, state, opened_by_json, created_at, updated_at)
		VALUES ('case-old', 'Back gate', 'open', '{}', '2026-12-01T10:00:00.000Z', '2026-12-01T10:00:00.000Z')`); err != nil {
		t.Fatalf("insert a case as 0034 has it: %v", err)
	}
	if _, err := s.DB.ExecContext(ctx, `
		INSERT INTO notification_outbox (id, target_id, event_id, payload_json, state, attempts, next_attempt_at, last_error, created_at)
		VALUES ('ob-old', ?, ?, '{"x":1}', 'failed', 2, '2026-12-01T10:05:00.000Z', 'timed out', '2026-12-01T10:00:00.000Z')`,
		tgt.ID, ev.ID); err != nil {
		t.Fatalf("insert an outbox row as 0034 has it: %v", err)
	}

	if err := goose.Up(s.DB, "migrations"); err != nil {
		t.Fatalf("apply 0035 on top: %v", err)
	}

	c, err := s.Cases.Get(ctx, "case-old")
	if err != nil {
		t.Fatalf("the case did not survive: %v", err)
	}
	if c.Title != "Back gate" || c.Origin != CaseOriginUser || c.Review != "" || c.Score != 0 ||
		c.Category != "" || c.ReviewedByJSON != "" || !c.ReviewedAt.IsZero() {
		t.Fatalf("an existing case should read as one a person opened: %+v", c)
	}

	var kind, caseID, state, lastErr, payload string
	var eventID sql.NullString
	var attempts int
	if err := s.DB.QueryRowContext(ctx, `
		SELECT kind, event_id, case_id, state, attempts, last_error, payload_json
		FROM notification_outbox WHERE id = 'ob-old'`).
		Scan(&kind, &eventID, &caseID, &state, &attempts, &lastErr, &payload); err != nil {
		t.Fatalf("the outbox row did not survive: %v", err)
	}
	if kind != "event" || eventID.String != ev.ID || caseID != "" || state != "failed" ||
		attempts != 2 || lastErr != "timed out" || payload != `{"x":1}` {
		t.Fatalf("outbox row changed: kind=%q event=%q case=%q state=%q attempts=%d err=%q payload=%q",
			kind, eventID.String, caseID, state, attempts, lastErr, payload)
	}

	// A notification about a case has no event, and removing an event
	// still takes its notifications with it.
	if _, err := s.DB.ExecContext(ctx, `
		INSERT INTO notification_outbox (id, target_id, kind, case_id, payload_json, state, next_attempt_at, created_at)
		VALUES ('ob-case', ?, 'case', 'case-old', '{}', 'pending', '2026-12-01T10:05:00.000Z', '2026-12-01T10:00:00.000Z')`,
		tgt.ID); err != nil {
		t.Fatalf("an outbox row without an event: %v", err)
	}
	if _, err := s.DB.ExecContext(ctx, `DELETE FROM events WHERE id = ?`, ev.ID); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM notification_outbox`).Scan(&left); err != nil || left != 1 {
		t.Fatalf("want only the case notification left, got %d (%v)", left, err)
	}
}

// TestMigrations_SmartNotificationsUpAndDown checks 0036 both ways:
// its four tables exist, and going back removes them, removes combined
// notifications (they cannot be delivered without the tables) and
// lets held ones go out as ordinary notifications.
func TestMigrations_SmartNotificationsUpAndDown(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "recorder.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer s.Close()
	ctx := context.Background()
	tables := []string{"smart_notifications", "smart_notification_decisions", "camera_guard", "camera_guard_actions"}
	for _, table := range tables {
		var n int
		if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&n); err != nil {
			t.Errorf("table %s: %v", table, err)
		}
	}

	cam := newCamera("mig36-cam")
	mustInsertCamera(t, s, cam)
	ev := newEvent(cam.ID, "motion", time.Now().UTC())
	mustInsertEvent(t, s, ev)
	tgt := mustInsertTarget(t, s, "webhook", "mig36-target", true)
	release := time.Now().UTC().Add(15 * time.Second)
	held := &NotificationOutboxRow{ID: "ob-held", TargetID: tgt.ID, EventID: ev.ID, PayloadJSON: `{"x":1}`}
	if err := s.NotificationOutbox.InsertHeld(ctx, held, release); err != nil {
		t.Fatalf("insert held: %v", err)
	}
	if err := s.NotificationOutbox.Insert(ctx, &NotificationOutboxRow{
		ID: "ob-smart", TargetID: tgt.ID, Kind: NotificationKindSmart, PayloadJSON: `{}`,
	}); err != nil {
		t.Fatalf("insert smart: %v", err)
	}
	if err := s.NotificationOutbox.Insert(ctx, &NotificationOutboxRow{
		ID: "ob-case", TargetID: tgt.ID, Kind: NotificationKindCase, CaseID: "case-1", PayloadJSON: `{}`,
	}); err != nil {
		t.Fatalf("insert case: %v", err)
	}
	// The guard tables hang off the camera.
	if _, err := s.DB.ExecContext(ctx, `INSERT INTO camera_guard (camera_id, probed_at) VALUES (?, ?)`, cam.ID, Now()); err != nil {
		t.Fatalf("camera_guard: %v", err)
	}
	if _, err := s.DB.ExecContext(ctx, `INSERT INTO camera_guard_actions (camera_id, kind, undo_at, created_at) VALUES (?, 'siren', ?, ?)`, cam.ID, Now(), Now()); err != nil {
		t.Fatalf("camera_guard_actions: %v", err)
	}
	if _, err := s.DB.ExecContext(ctx, `INSERT INTO camera_guard_actions (camera_id, kind, undo_at, created_at) VALUES (?, 'siren', ?, ?)`, cam.ID, Now(), Now()); err == nil {
		t.Fatalf("one camera held two siren actions")
	}

	if err := goose.DownTo(s.DB, "migrations", 35); err != nil {
		t.Fatalf("down to 0035: %v", err)
	}
	for _, table := range tables {
		if _, err := s.DB.ExecContext(ctx, "SELECT 1 FROM "+table); err == nil {
			t.Errorf("%s should be gone after going back to 0035", table)
		}
	}
	rows, err := s.NotificationOutbox.ListRecent(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, r := range rows {
		got[r.ID] = r.State
	}
	if len(got) != 2 || got["ob-held"] != "pending" || got["ob-case"] != "pending" {
		t.Fatalf("after going back: want the held row pending and the case row kept, got %v", got)
	}
	// It kept its release time, so it goes out then at the latest.
	for _, r := range rows {
		if r.ID == "ob-held" && r.NextAttemptAt.After(release) {
			t.Errorf("the released row is due at %s, after its release time", r.NextAttemptAt)
		}
	}

	if err := goose.Up(s.DB, "migrations"); err != nil {
		t.Fatalf("apply 0036 again: %v", err)
	}
	for _, table := range tables {
		var n int
		if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&n); err != nil || n != 0 {
			t.Errorf("table %s after reapplying: n=%d err=%v", table, n, err)
		}
	}
}

// TestMigrations_AIConnectionModelsUpAndDown checks 0037 both ways: a
// connection stored before it reads back with no models, going back
// removes the two columns and keeps the connection, and applying it
// again works.
func TestMigrations_AIConnectionModelsUpAndDown(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "recorder.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer s.Close()
	ctx := context.Background()

	if err := goose.DownTo(s.DB, "migrations", 36); err != nil {
		t.Fatalf("down to 0036: %v", err)
	}
	if _, err := s.DB.ExecContext(ctx, `SELECT default_model, triage_model FROM ai_connections`); err == nil {
		t.Fatal("the model columns should be gone after going back to 0036")
	}
	// A connection as a recorder on 0036 stored it.
	if _, err := s.DB.ExecContext(ctx, `
		INSERT INTO ai_connections (id, name, provider, base_url, key_ciphertext, key_nonce, key_last4, created_at, updated_at)
		VALUES ('old', 'Claude', 'anthropic', '', x'0102', x'03', 'wxyz', ?, ?)`, Now(), Now()); err != nil {
		t.Fatalf("insert on 0036: %v", err)
	}

	if err := goose.Up(s.DB, "migrations"); err != nil {
		t.Fatalf("apply 0037: %v", err)
	}
	got, err := s.AIConnections.Get(ctx, "old")
	if err != nil {
		t.Fatalf("the connection did not survive 0037: %v", err)
	}
	if got.Name != "Claude" || got.Provider != "anthropic" || got.KeyLast4 != "wxyz" ||
		got.DefaultModel != "" {
		t.Fatalf("after 0037: %+v", got)
	}
	if err := s.AIConnections.Insert(ctx, &AIConnection{
		ID: "new", Name: "OpenAI", Provider: "openai", KeyCiphertext: []byte{1}, KeyNonce: []byte{2},
		DefaultModel: "big",
	}); err != nil {
		t.Fatalf("insert on 0037: %v", err)
	}

	// Going back keeps both connections and drops only the models.
	if err := goose.DownTo(s.DB, "migrations", 36); err != nil {
		t.Fatalf("down to 0036 again: %v", err)
	}
	var n int
	if err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM ai_connections`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("after going back: n=%d err=%v", n, err)
	}
	if err := goose.Up(s.DB, "migrations"); err != nil {
		t.Fatalf("apply 0037 again: %v", err)
	}
	got, err = s.AIConnections.Get(ctx, "new")
	if err != nil || got.Provider != "openai" || got.DefaultModel != "" {
		t.Fatalf("after reapplying: %+v err %v", got, err)
	}
}

// TestMigrations_FootageUpAndDown checks 0038 both ways: the footage
// tables, the search table and the retention switch are there, going
// back removes them all (and what the tiers pass wrote about its last
// run), and applying it again works.
func TestMigrations_FootageUpAndDown(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "recorder.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer s.Close()
	ctx := context.Background()

	tables := []string{"footage_minutes", "footage_segments", "footage_fts"}
	check := func(when string, want bool) {
		t.Helper()
		for _, table := range tables {
			var n int
			if err := s.DB.QueryRowContext(ctx,
				`SELECT COUNT(*) FROM sqlite_master WHERE name = ?`, table).Scan(&n); err != nil {
				t.Fatalf("%s: look for %s: %v", when, table, err)
			}
			if (n == 1) != want {
				t.Fatalf("%s: table %s present=%v, want %v", when, table, n == 1, want)
			}
		}
		var value string
		err := s.DB.QueryRowContext(ctx,
			`SELECT value FROM system_settings WHERE key = 'retention_keep_interesting'`).Scan(&value)
		if want && (err != nil || value != "false") {
			t.Fatalf("%s: retention_keep_interesting = %q, err %v", when, value, err)
		}
		if !want && err != sql.ErrNoRows {
			t.Fatalf("%s: retention_keep_interesting is still there (err %v)", when, err)
		}
	}
	check("after opening", true)

	// A record with words, and what the tiers pass leaves behind.
	seg := &FootageSegment{
		CameraID: "cam", Path: "/rec/cam/1.mp4",
		StartedAt: time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC),
		EndedAt:   time.Date(2026, 11, 20, 11, 0, 0, 0, time.UTC),
		Final:     true, Kinds: []string{"person"}, Class: FootageInteresting,
	}
	if err := s.Footage.Upsert(ctx, seg, false); err != nil {
		t.Fatalf("upsert on 0038: %v", err)
	}
	if got, _, err := s.Footage.Search(ctx, FootageQuery{Words: "person"}); err != nil || len(got) != 1 {
		t.Fatalf("search on 0038: %d records, err %v", len(got), err)
	}
	for _, key := range []string{"retention_tiers_last_run_at", "retention_tiers_last_removed_segments", "retention_tiers_last_freed_bytes"} {
		if _, err := s.DB.ExecContext(ctx,
			`INSERT INTO system_settings (key, value, updated_at) VALUES (?, '1', ?)`, key, Now()); err != nil {
			t.Fatalf("insert %s: %v", key, err)
		}
	}

	if err := goose.DownTo(s.DB, "migrations", 37); err != nil {
		t.Fatalf("down to 0037: %v", err)
	}
	check("after going back to 0037", false)
	var left int
	if err := s.DB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE name LIKE '%footage%'`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("after going back: %d things named footage are left (err %v)", left, err)
	}
	if err := s.DB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM system_settings WHERE key LIKE 'retention_tiers_%'`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("after going back: %d retention_tiers settings are left (err %v)", left, err)
	}
	// The settings of earlier migrations are untouched.
	var pressure string
	if err := s.DB.QueryRowContext(ctx,
		`SELECT value FROM system_settings WHERE key = 'storage_pressure_enabled'`).Scan(&pressure); err != nil {
		t.Fatalf("an earlier setting is gone: %v", err)
	}

	if err := goose.Up(s.DB, "migrations"); err != nil {
		t.Fatalf("apply 0038 again: %v", err)
	}
	check("after applying again", true)
	if got, _, err := s.Footage.Search(ctx, FootageQuery{}); err != nil || len(got) != 0 {
		t.Fatalf("after applying again: %d records, err %v", len(got), err)
	}
	if err := s.Footage.Upsert(ctx, seg, false); err != nil {
		t.Fatalf("upsert after applying again: %v", err)
	}
}
