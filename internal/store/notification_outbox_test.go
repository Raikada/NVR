package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
)

func mustInsertOutboxParents(t *testing.T, s *Store) (string, string) {
	t.Helper()
	cam := newCamera("ob-cam-" + uuid.NewString()[:8])
	mustInsertCamera(t, s, cam)
	e := newEvent(cam.ID, "motion", time.Now().UTC())
	mustInsertEvent(t, s, e)
	tgt := mustInsertTarget(t, s, "webhook", "ob-tgt-"+uuid.NewString()[:8], true)
	return tgt.ID, e.ID
}

func TestNotificationOutbox_InsertAndClaim(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	targetID, eventID := mustInsertOutboxParents(t, s)

	row := &NotificationOutboxRow{
		ID:          uuid.NewString(),
		TargetID:    targetID,
		EventID:     eventID,
		PayloadJSON: `{"x":1}`,
	}
	if err := s.NotificationOutbox.Insert(ctx, row); err != nil {
		t.Fatalf("insert: %v", err)
	}

	claimed, err := s.NotificationOutbox.ClaimBatch(ctx, 10)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if len(claimed) != 1 {
		t.Fatalf("count: %d", len(claimed))
	}
	if claimed[0].State != "in_flight" {
		t.Errorf("state: %q", claimed[0].State)
	}
	// Re-claim must yield 0 rows.
	again, _ := s.NotificationOutbox.ClaimBatch(ctx, 10)
	if len(again) != 0 {
		t.Errorf("re-claim returned %d rows", len(again))
	}
}

func TestNotificationOutbox_ClaimRespectsNextAttemptAt(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	targetID, eventID := mustInsertOutboxParents(t, s)

	future := &NotificationOutboxRow{
		ID:            uuid.NewString(),
		TargetID:      targetID,
		EventID:       eventID,
		PayloadJSON:   `{}`,
		NextAttemptAt: time.Now().Add(time.Hour),
	}
	_ = s.NotificationOutbox.Insert(ctx, future)
	now := &NotificationOutboxRow{
		ID:            uuid.NewString(),
		TargetID:      targetID,
		EventID:       eventID,
		PayloadJSON:   `{}`,
		NextAttemptAt: time.Now().UTC().Add(-time.Minute),
	}
	_ = s.NotificationOutbox.Insert(ctx, now)

	claimed, _ := s.NotificationOutbox.ClaimBatch(ctx, 10)
	if len(claimed) != 1 {
		t.Fatalf("count: %d", len(claimed))
	}
	if claimed[0].ID != now.ID {
		t.Errorf("claimed wrong row: %+v", claimed[0])
	}
}

func TestNotificationOutbox_MarkDeliveredFailedDead(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	targetID, eventID := mustInsertOutboxParents(t, s)

	row := &NotificationOutboxRow{
		ID: uuid.NewString(), TargetID: targetID, EventID: eventID, PayloadJSON: `{}`,
	}
	_ = s.NotificationOutbox.Insert(ctx, row)
	_, _ = s.NotificationOutbox.ClaimBatch(ctx, 10)

	if err := s.NotificationOutbox.MarkFailed(ctx, row.ID, "boom", time.Now().Add(time.Minute)); err != nil {
		t.Fatalf("mark failed: %v", err)
	}
	got, _ := s.NotificationOutbox.ListRecent(ctx, 10)
	if got[0].State != "pending" || got[0].Attempts != 1 || got[0].LastError != "boom" {
		t.Errorf("after fail: %+v", got[0])
	}

	if err := s.NotificationOutbox.MarkDead(ctx, row.ID, "fatal"); err != nil {
		t.Fatalf("mark dead: %v", err)
	}
	got, _ = s.NotificationOutbox.ListRecent(ctx, 10)
	if got[0].State != "dead" {
		t.Errorf("after dead: %+v", got[0])
	}

	row2 := &NotificationOutboxRow{
		ID: uuid.NewString(), TargetID: targetID, EventID: eventID, PayloadJSON: `{}`,
	}
	_ = s.NotificationOutbox.Insert(ctx, row2)
	_, _ = s.NotificationOutbox.ClaimBatch(ctx, 10)
	if err := s.NotificationOutbox.MarkDelivered(ctx, row2.ID); err != nil {
		t.Fatalf("mark delivered: %v", err)
	}
	got, _ = s.NotificationOutbox.ListRecent(ctx, 10)
	for _, r := range got {
		if r.ID == row2.ID {
			if r.State != "delivered" || r.DeliveredAt.IsZero() {
				t.Errorf("delivered not set: %+v", r)
			}
		}
	}
}

func TestNotificationOutbox_Reset(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	targetID, eventID := mustInsertOutboxParents(t, s)

	row := &NotificationOutboxRow{
		ID: uuid.NewString(), TargetID: targetID, EventID: eventID, PayloadJSON: `{}`,
	}
	_ = s.NotificationOutbox.Insert(ctx, row)
	_, _ = s.NotificationOutbox.ClaimBatch(ctx, 10)
	_ = s.NotificationOutbox.MarkDead(ctx, row.ID, "dead")

	if err := s.NotificationOutbox.Reset(ctx, row.ID); err != nil {
		t.Fatalf("reset: %v", err)
	}
	claimed, _ := s.NotificationOutbox.ClaimBatch(ctx, 10)
	if len(claimed) != 1 || claimed[0].ID != row.ID {
		t.Errorf("reset row not claimable: %+v", claimed)
	}
}

// Only a row that failed, or one waiting for its next attempt, can be
// tried again. Anything else stays as it is.
func TestNotificationOutbox_ResetOnlyFailedRows(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	targetID, eventID := mustInsertOutboxParents(t, s)

	for _, state := range []string{
		NotificationStateHeld, NotificationStateMerged, NotificationStateSuppressed, "delivered", "in_flight",
	} {
		row := &NotificationOutboxRow{ID: uuid.NewString(), TargetID: targetID, EventID: eventID, PayloadJSON: `{}`}
		if err := s.NotificationOutbox.Insert(ctx, row); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB.Exec(`UPDATE notification_outbox SET state = ? WHERE id = ?`, state, row.ID); err != nil {
			t.Fatal(err)
		}
		if err := s.NotificationOutbox.Reset(ctx, row.ID); !errors.Is(err, ErrNotificationOutboxNotRetryable) {
			t.Errorf("%s: want ErrNotificationOutboxNotRetryable, got %v", state, err)
		}
		var now string
		if err := s.DB.QueryRow(`SELECT state FROM notification_outbox WHERE id = ?`, row.ID).Scan(&now); err != nil || now != state {
			t.Errorf("%s: the row became %q (%v)", state, now, err)
		}
	}

	// A row waiting out its backoff is brought forward.
	row := &NotificationOutboxRow{ID: uuid.NewString(), TargetID: targetID, EventID: eventID, PayloadJSON: `{}`}
	_ = s.NotificationOutbox.Insert(ctx, row)
	_, _ = s.NotificationOutbox.ClaimBatch(ctx, 10)
	if err := s.NotificationOutbox.MarkFailed(ctx, row.ID, "HTTP 500", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := s.NotificationOutbox.Reset(ctx, row.ID); err != nil {
		t.Fatalf("reset of a waiting row: %v", err)
	}
	if claimed, _ := s.NotificationOutbox.ClaimBatch(ctx, 10); len(claimed) != 1 || claimed[0].ID != row.ID {
		t.Errorf("the waiting row is not due: %+v", claimed)
	}
}

func TestNotificationOutbox_NotFound(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	if err := s.NotificationOutbox.MarkDelivered(ctx, "missing"); !errors.Is(err, ErrNotificationOutboxNotFound) {
		t.Errorf("delivered: %v", err)
	}
	if err := s.NotificationOutbox.MarkFailed(ctx, "missing", "x", time.Now()); !errors.Is(err, ErrNotificationOutboxNotFound) {
		t.Errorf("failed: %v", err)
	}
	if err := s.NotificationOutbox.MarkDead(ctx, "missing", "x"); !errors.Is(err, ErrNotificationOutboxNotFound) {
		t.Errorf("dead: %v", err)
	}
	if err := s.NotificationOutbox.Reset(ctx, "missing"); !errors.Is(err, ErrNotificationOutboxNotFound) {
		t.Errorf("reset: %v", err)
	}
}

// A case notification has no event behind it.
func TestNotificationOutbox_CaseRowWithoutEvent(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	targetID, eventID := mustInsertOutboxParents(t, s)

	caseRow := &NotificationOutboxRow{
		ID: uuid.NewString(), TargetID: targetID,
		Kind: NotificationKindCase, CaseID: "case-1", PayloadJSON: `{"kind":"case"}`,
	}
	if err := s.NotificationOutbox.Insert(ctx, caseRow); err != nil {
		t.Fatalf("insert case row: %v", err)
	}
	// Kind left empty is an event, as every caller wrote it before.
	eventRow := &NotificationOutboxRow{
		ID: uuid.NewString(), TargetID: targetID, EventID: eventID, PayloadJSON: `{}`,
		CreatedAt: time.Now().UTC().Add(-time.Second),
	}
	if err := s.NotificationOutbox.Insert(ctx, eventRow); err != nil {
		t.Fatalf("insert event row: %v", err)
	}

	listed, err := s.NotificationOutbox.ListRecent(ctx, 10)
	if err != nil || len(listed) != 2 {
		t.Fatalf("list: %d rows, %v", len(listed), err)
	}
	if got := listed[0]; got.ID != caseRow.ID || got.Kind != "case" || got.CaseID != "case-1" || got.EventID != "" {
		t.Errorf("case row read back wrong: %+v", got)
	}
	if got := listed[1]; got.Kind != "event" || got.EventID != eventID || got.CaseID != "" {
		t.Errorf("event row read back wrong: %+v", got)
	}

	claimed, err := s.NotificationOutbox.ClaimBatch(ctx, 10)
	if err != nil || len(claimed) != 2 {
		t.Fatalf("claim: %d rows, %v", len(claimed), err)
	}
	for _, c := range claimed {
		switch c.ID {
		case caseRow.ID:
			if c.Kind != "case" || c.CaseID != "case-1" || c.EventID != "" || c.PayloadJSON != `{"kind":"case"}` {
				t.Errorf("claimed case row wrong: %+v", c)
			}
		case eventRow.ID:
			if c.Kind != "event" || c.EventID != eventID {
				t.Errorf("claimed event row wrong: %+v", c)
			}
		}
	}

	// Deleting the event takes its own notifications with it and
	// leaves the case notification alone.
	if _, err := s.DB.ExecContext(ctx, `DELETE FROM events WHERE id = ?`, eventID); err != nil {
		t.Fatalf("delete event: %v", err)
	}
	listed, _ = s.NotificationOutbox.ListRecent(ctx, 10)
	if len(listed) != 1 || listed[0].ID != caseRow.ID {
		t.Errorf("after deleting the event: %+v", listed)
	}
}

func TestNotificationOutbox_InsertRefusesMismatchedKind(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	targetID, eventID := mustInsertOutboxParents(t, s)
	bad := []*NotificationOutboxRow{
		{ID: uuid.NewString(), TargetID: targetID, PayloadJSON: `{}`},                                               // event without its event
		{ID: uuid.NewString(), TargetID: targetID, Kind: NotificationKindCase, EventID: eventID, PayloadJSON: `{}`}, // case tied to an event
		{ID: uuid.NewString(), TargetID: targetID, Kind: "digest", PayloadJSON: `{}`},
	}
	for _, row := range bad {
		if err := s.NotificationOutbox.Insert(ctx, row); err == nil {
			t.Errorf("accepted %+v", row)
		}
	}
	if got, _ := s.NotificationOutbox.ListRecent(ctx, 10); len(got) != 0 {
		t.Errorf("%d refused rows were stored", len(got))
	}
}

func TestNotificationOutbox_ReclaimInFlight(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	targetID, eventID := mustInsertOutboxParents(t, s)

	stuck := &NotificationOutboxRow{
		ID: uuid.NewString(), TargetID: targetID, EventID: eventID, PayloadJSON: `{}`,
		NextAttemptAt: time.Now().UTC().Add(-10 * time.Minute),
	}
	recent := &NotificationOutboxRow{
		ID: uuid.NewString(), TargetID: targetID, Kind: NotificationKindCase, PayloadJSON: `{}`,
		NextAttemptAt: time.Now().UTC().Add(-time.Second),
	}
	waiting := &NotificationOutboxRow{
		ID: uuid.NewString(), TargetID: targetID, EventID: eventID, PayloadJSON: `{}`,
		NextAttemptAt: time.Now().UTC().Add(time.Hour),
	}
	done := &NotificationOutboxRow{
		ID: uuid.NewString(), TargetID: targetID, EventID: eventID, PayloadJSON: `{}`,
		NextAttemptAt: time.Now().UTC().Add(-20 * time.Minute),
	}
	for _, r := range []*NotificationOutboxRow{stuck, recent, waiting, done} {
		if err := s.NotificationOutbox.Insert(ctx, r); err != nil {
			t.Fatalf("insert: %v", err)
		}
	}
	if claimed, _ := s.NotificationOutbox.ClaimBatch(ctx, 10); len(claimed) != 3 {
		t.Fatalf("claimed %d, want 3", len(claimed))
	}
	if err := s.NotificationOutbox.MarkDelivered(ctx, done.ID); err != nil {
		t.Fatal(err)
	}

	// Only what came due before the cut-off moves.
	n, err := s.NotificationOutbox.ReclaimInFlight(ctx, time.Now().Add(-5*time.Minute))
	if err != nil || n != 1 {
		t.Fatalf("reclaimed %d, %v; want 1", n, err)
	}
	states := func() map[string]*NotificationOutboxRow {
		rows, _ := s.NotificationOutbox.ListRecent(ctx, 10)
		out := map[string]*NotificationOutboxRow{}
		for _, r := range rows {
			out[r.ID] = r
		}
		return out
	}
	got := states()
	if got[stuck.ID].State != "pending" || got[stuck.ID].Attempts != 0 {
		t.Errorf("stuck row: %+v", got[stuck.ID])
	}
	if got[recent.ID].State != "in_flight" || got[waiting.ID].State != "pending" || got[done.ID].State != "delivered" {
		t.Errorf("other rows changed: recent=%s waiting=%s done=%s",
			got[recent.ID].State, got[waiting.ID].State, got[done.ID].State)
	}
	// The reclaimed row is due now, not an hour from now.
	claimed, _ := s.NotificationOutbox.ClaimBatch(ctx, 10)
	if len(claimed) != 1 || claimed[0].ID != stuck.ID {
		t.Errorf("reclaimed row not claimable: %+v", claimed)
	}

	// With the cut-off at now, everything still in flight comes back.
	n, err = s.NotificationOutbox.ReclaimInFlight(ctx, time.Now())
	if err != nil || n != 2 {
		t.Fatalf("reclaimed %d, %v; want 2", n, err)
	}
	if got := states(); got[done.ID].State != "delivered" || got[waiting.ID].State != "pending" {
		t.Errorf("finished or waiting rows were touched")
	}
}

// The rebuilt table must keep what the old one had besides the columns:
// the index claims rely on, and the cascade from a target.
func TestNotificationOutbox_RebuiltTableShape(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	var notNull int
	if err := s.DB.QueryRowContext(ctx,
		`SELECT "notnull" FROM pragma_table_info('notification_outbox') WHERE name = 'event_id'`).Scan(&notNull); err != nil {
		t.Fatal(err)
	}
	if notNull != 0 {
		t.Errorf("event_id is still NOT NULL")
	}
	var idx int
	if err := s.DB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = 'idx_outbox_state_next' AND tbl_name = 'notification_outbox'`).Scan(&idx); err != nil || idx != 1 {
		t.Errorf("the claim index is missing after the rebuild (%d, %v)", idx, err)
	}
	// Deleting a target still removes its rows of either kind.
	targetID, eventID := mustInsertOutboxParents(t, s)
	_ = s.NotificationOutbox.Insert(ctx, &NotificationOutboxRow{ID: uuid.NewString(), TargetID: targetID, EventID: eventID, PayloadJSON: `{}`})
	_ = s.NotificationOutbox.Insert(ctx, &NotificationOutboxRow{ID: uuid.NewString(), TargetID: targetID, Kind: NotificationKindCase, PayloadJSON: `{}`})
	if err := s.NotificationTargets.Delete(ctx, targetID); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.NotificationOutbox.ListRecent(ctx, 10); len(got) != 0 {
		t.Errorf("%d rows outlived their target", len(got))
	}
}

// A held row waits for smart notifications: no worker may claim it
// until it is released, by its time coming or for its event.
func TestNotificationOutbox_HeldRows(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	targetID, eventID := mustInsertOutboxParents(t, s)
	_, otherEvent := mustInsertOutboxParents(t, s)
	now := time.Now().UTC()

	soon := &NotificationOutboxRow{ID: uuid.NewString(), TargetID: targetID, EventID: eventID, PayloadJSON: `{"a":1}`}
	later := &NotificationOutboxRow{ID: uuid.NewString(), TargetID: targetID, EventID: otherEvent, PayloadJSON: `{"b":2}`}
	if err := s.NotificationOutbox.InsertHeld(ctx, soon, now.Add(-time.Second)); err != nil {
		t.Fatalf("insert held: %v", err)
	}
	if err := s.NotificationOutbox.InsertHeld(ctx, later, now.Add(15*time.Second)); err != nil {
		t.Fatalf("insert held: %v", err)
	}
	// Even one whose time has come is not delivered while held.
	if claimed, err := s.NotificationOutbox.ClaimBatch(ctx, 10); err != nil || len(claimed) != 0 {
		t.Fatalf("held rows were claimed: %d %v", len(claimed), err)
	}
	// Nor does a restart's reclaim touch them.
	if n, err := s.NotificationOutbox.ReclaimInFlight(ctx, now.Add(time.Hour)); err != nil || n != 0 {
		t.Fatalf("reclaim touched held rows: %d %v", n, err)
	}

	n, err := s.NotificationOutbox.ReleaseHeldDue(ctx, now)
	if err != nil || n != 1 {
		t.Fatalf("release due: %d %v", n, err)
	}
	claimed, err := s.NotificationOutbox.ClaimBatch(ctx, 10)
	if err != nil || len(claimed) != 1 || claimed[0].ID != soon.ID || claimed[0].PayloadJSON != `{"a":1}` {
		t.Fatalf("the due row should be the one delivered: %+v %v", claimed, err)
	}

	// The other is released by its event, and is due at once although
	// its own time has not come.
	if n, err := s.NotificationOutbox.ReleaseHeldEvent(ctx, eventID); err != nil || n != 0 {
		t.Fatalf("an event with nothing held: %d %v", n, err)
	}
	if n, err := s.NotificationOutbox.ReleaseHeldEvent(ctx, otherEvent); err != nil || n != 1 {
		t.Fatalf("release event: %d %v", n, err)
	}
	claimed, err = s.NotificationOutbox.ClaimBatch(ctx, 10)
	if err != nil || len(claimed) != 1 || claimed[0].ID != later.ID {
		t.Fatalf("the released row should be delivered: %+v %v", claimed, err)
	}

	// A release time in the future by the caller's clock still makes
	// the row due by the wall clock.
	third := &NotificationOutboxRow{ID: uuid.NewString(), TargetID: targetID, EventID: eventID, PayloadJSON: `{}`}
	if err := s.NotificationOutbox.InsertHeld(ctx, third, now.Add(15*time.Second)); err != nil {
		t.Fatal(err)
	}
	if n, _ := s.NotificationOutbox.ReleaseHeldDue(ctx, now.Add(14*time.Second)); n != 0 {
		t.Fatalf("released before its time")
	}
	if n, _ := s.NotificationOutbox.ReleaseHeldDue(ctx, now.Add(16*time.Second)); n != 1 {
		t.Fatalf("not released after its time")
	}
	if claimed, _ := s.NotificationOutbox.ClaimBatch(ctx, 10); len(claimed) != 1 || claimed[0].ID != third.ID {
		t.Fatalf("a released row must be due at once")
	}

	// Only an event notification can be held.
	bad := &NotificationOutboxRow{ID: uuid.NewString(), TargetID: targetID, Kind: NotificationKindCase, CaseID: "c", PayloadJSON: `{}`}
	if err := s.NotificationOutbox.InsertHeld(ctx, bad, now); err == nil {
		t.Errorf("a case notification was held")
	}
}

// A combined notification has no event of its own.
func TestNotificationOutbox_SmartKind(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	targetID, eventID := mustInsertOutboxParents(t, s)
	if err := s.NotificationOutbox.Insert(ctx, &NotificationOutboxRow{
		ID: uuid.NewString(), TargetID: targetID, Kind: NotificationKindSmart, EventID: eventID, PayloadJSON: `{}`,
	}); err == nil {
		t.Errorf("a combined notification with an event id was stored")
	}
	row := &NotificationOutboxRow{ID: uuid.NewString(), TargetID: targetID, Kind: NotificationKindSmart, PayloadJSON: `{"k":"smart"}`}
	if err := s.NotificationOutbox.Insert(ctx, row); err != nil {
		t.Fatalf("insert: %v", err)
	}
	claimed, err := s.NotificationOutbox.ClaimBatch(ctx, 10)
	if err != nil || len(claimed) != 1 || claimed[0].Kind != NotificationKindSmart || claimed[0].EventID != "" {
		t.Fatalf("claimed: %+v %v", claimed, err)
	}
	// Removing the event it was about does not remove it.
	if _, err := s.DB.ExecContext(ctx, `DELETE FROM events WHERE id = ?`, eventID); err != nil {
		t.Fatal(err)
	}
	rows, err := s.NotificationOutbox.ListRecent(ctx, 10)
	if err != nil || len(rows) != 1 || rows[0].ID != row.ID {
		t.Fatalf("after its event went: %+v %v", rows, err)
	}
}

// Rows stored in the same millisecond are listed newest first.
func TestNotificationOutbox_ListRecentOrderWithinAMillisecond(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	targetID, eventID := mustInsertOutboxParents(t, s)
	at := time.Now().UTC().Truncate(time.Millisecond)
	var ids []string
	for i := 0; i < 5; i++ {
		row := &NotificationOutboxRow{ID: uuid.NewString(), TargetID: targetID, EventID: eventID, PayloadJSON: `{}`, CreatedAt: at}
		if err := s.NotificationOutbox.Insert(ctx, row); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, row.ID)
	}
	rows, err := s.NotificationOutbox.ListRecent(ctx, 10)
	if err != nil || len(rows) != 5 {
		t.Fatalf("list: %d %v", len(rows), err)
	}
	for i, r := range rows {
		if r.ID != ids[4-i] {
			t.Fatalf("row %d is %s, want the newest first", i, r.ID)
		}
	}
}

func outboxStates(t *testing.T, s *Store, eventID string) map[string][]string {
	t.Helper()
	rows, err := s.DB.Query(`SELECT state, id FROM notification_outbox WHERE event_id = ? ORDER BY id`, eventID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string][]string{}
	for rows.Next() {
		var state, id string
		if err := rows.Scan(&state, &id); err != nil {
			t.Fatal(err)
		}
		out[state] = append(out[state], id)
	}
	return out
}

// EventTargets names every target that has a row for the event which
// is not held, each once, and no target of another event.
func TestNotificationOutbox_EventTargetsIgnoresHeld(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	told, eventID := mustInsertOutboxParents(t, s)
	waiting, otherEvent := mustInsertOutboxParents(t, s)
	settled, _ := mustInsertOutboxParents(t, s)
	elsewhere, _ := mustInsertOutboxParents(t, s)
	now := time.Now().UTC()

	if got, err := s.NotificationOutbox.EventTargets(ctx, eventID); err != nil || len(got) != 0 {
		t.Fatalf("an event with no rows: %v %v", got, err)
	}
	// Two rows of one target: it is named once.
	for i := 0; i < 2; i++ {
		if err := s.NotificationOutbox.Insert(ctx, &NotificationOutboxRow{ID: uuid.NewString(), TargetID: told, EventID: eventID, PayloadJSON: `{}`}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.NotificationOutbox.InsertHeld(ctx, &NotificationOutboxRow{ID: uuid.NewString(), TargetID: waiting, EventID: eventID, PayloadJSON: `{}`}, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	// A row the assistant settled counts as told.
	gone := &NotificationOutboxRow{ID: uuid.NewString(), TargetID: settled, EventID: eventID, PayloadJSON: `{}`}
	if err := s.NotificationOutbox.Insert(ctx, gone); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`UPDATE notification_outbox SET state = ? WHERE id = ?`, NotificationStateSuppressed, gone.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.NotificationOutbox.Insert(ctx, &NotificationOutboxRow{ID: uuid.NewString(), TargetID: elsewhere, EventID: otherEvent, PayloadJSON: `{}`}); err != nil {
		t.Fatal(err)
	}

	got, err := s.NotificationOutbox.EventTargets(ctx, eventID)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{told: true, settled: true}
	if len(got) != len(want) {
		t.Fatalf("EventTargets = %v, want %v", got, want)
	}
	for _, id := range got {
		if !want[id] {
			t.Errorf("EventTargets named %s", id)
		}
	}
	// Once released, the waiting target counts too.
	if _, err := s.NotificationOutbox.ReleaseHeldEvent(ctx, eventID); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.NotificationOutbox.EventTargets(ctx, eventID); len(got) != 3 {
		t.Errorf("after the release EventTargets = %v, want three targets", got)
	}
}

// ReplaceHeld swaps the held rows of one event for new ones: pending
// and due now, or held until a time. Rows that are not held and rows
// of other events are left alone.
func TestNotificationOutbox_ReplaceHeld(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	targetID, eventID := mustInsertOutboxParents(t, s)
	otherTarget, otherEvent := mustInsertOutboxParents(t, s)
	now := time.Now().UTC()

	held := &NotificationOutboxRow{ID: "held-1", TargetID: targetID, EventID: eventID, PayloadJSON: `{"was":"motion"}`}
	if err := s.NotificationOutbox.InsertHeld(ctx, held, now.Add(5*time.Second)); err != nil {
		t.Fatal(err)
	}
	sent := &NotificationOutboxRow{ID: "sent-1", TargetID: otherTarget, EventID: eventID, PayloadJSON: `{}`}
	if err := s.NotificationOutbox.Insert(ctx, sent); err != nil {
		t.Fatal(err)
	}
	otherHeld := &NotificationOutboxRow{ID: "other-held", TargetID: targetID, EventID: otherEvent, PayloadJSON: `{}`}
	if err := s.NotificationOutbox.InsertHeld(ctx, otherHeld, now.Add(5*time.Second)); err != nil {
		t.Fatal(err)
	}

	// Pending and due now.
	if err := s.NotificationOutbox.ReplaceHeld(ctx, eventID, []*NotificationOutboxRow{
		{ID: "new-1", TargetID: targetID, EventID: eventID, PayloadJSON: `{"is":"person"}`},
	}, time.Time{}); err != nil {
		t.Fatalf("replace: %v", err)
	}
	got := outboxStates(t, s, eventID)
	if len(got["held"]) != 0 || len(got["pending"]) != 2 {
		t.Fatalf("after the replace: %v", got)
	}
	if other := outboxStates(t, s, otherEvent); len(other["held"]) != 1 {
		t.Fatalf("another event's held row was touched: %v", other)
	}
	claimed, err := s.NotificationOutbox.ClaimBatch(ctx, 10)
	if err != nil || len(claimed) != 2 {
		t.Fatalf("the new row must be due at once: %d %v", len(claimed), err)
	}
	for _, c := range claimed {
		if c.ID == "new-1" && c.PayloadJSON != `{"is":"person"}` {
			t.Errorf("payload = %s", c.PayloadJSON)
		}
		if c.ID == "held-1" {
			t.Errorf("the replaced row was delivered")
		}
	}

	// Held until a time: not claimable, released when due.
	until := now.Add(15 * time.Second)
	if err := s.NotificationOutbox.InsertHeld(ctx, &NotificationOutboxRow{ID: "held-2", TargetID: targetID, EventID: otherEvent, PayloadJSON: `{}`}, now.Add(5*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := s.NotificationOutbox.ReplaceHeld(ctx, otherEvent, []*NotificationOutboxRow{
		{ID: "new-2", TargetID: targetID, EventID: otherEvent, PayloadJSON: `{}`},
		{ID: "new-3", TargetID: otherTarget, EventID: otherEvent, PayloadJSON: `{}`},
	}, until); err != nil {
		t.Fatalf("replace held: %v", err)
	}
	got = outboxStates(t, s, otherEvent)
	if len(got["held"]) != 2 || len(got) != 1 {
		t.Fatalf("the new rows should be the only ones, held: %v", got)
	}
	if n, _ := s.NotificationOutbox.ReleaseHeldDue(ctx, until.Add(-time.Second)); n != 0 {
		t.Errorf("released before its time")
	}
	if n, _ := s.NotificationOutbox.ReleaseHeldDue(ctx, until); n != 2 {
		t.Errorf("not released at its time")
	}

	// A held row of a target that gets no new row stays as it is: that
	// target would otherwise never be told about the event.
	if err := s.NotificationOutbox.InsertHeld(ctx, &NotificationOutboxRow{ID: "held-3", TargetID: targetID, EventID: eventID, PayloadJSON: `{"was":"motion"}`}, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := s.NotificationOutbox.ReplaceHeld(ctx, eventID, []*NotificationOutboxRow{
		{ID: "new-4", TargetID: otherTarget, EventID: eventID, PayloadJSON: `{}`},
	}, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if got := outboxStates(t, s, eventID); len(got["held"]) != 1 {
		t.Errorf("the held row of a target without a new row should stay: %v", got)
	}
	if err := s.NotificationOutbox.ReplaceHeld(ctx, eventID, nil, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if got := outboxStates(t, s, eventID); len(got["held"]) != 1 {
		t.Errorf("with no rows to put in place nothing should change: %v", got)
	}
	if n, _ := s.NotificationOutbox.ReleaseHeldDue(ctx, now.Add(time.Minute)); n != 1 {
		t.Errorf("the row left alone was not released at its own time")
	}
}

// When a new row cannot be stored, the held rows are still there.
func TestNotificationOutbox_ReplaceHeldIsAtomic(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	targetID, eventID := mustInsertOutboxParents(t, s)
	_, otherEvent := mustInsertOutboxParents(t, s)
	now := time.Now().UTC()
	release := now.Add(5 * time.Second)
	if err := s.NotificationOutbox.InsertHeld(ctx, &NotificationOutboxRow{ID: "held-1", TargetID: targetID, EventID: eventID, PayloadJSON: `{}`}, release); err != nil {
		t.Fatal(err)
	}
	check := func(why string) {
		t.Helper()
		got := outboxStates(t, s, eventID)
		if len(got["held"]) != 1 || got["held"][0] != "held-1" || len(got) != 1 {
			t.Fatalf("%s: the held row must be all there is: %v", why, got)
		}
	}

	// The second insert fails inside the transaction (an id used twice).
	err := s.NotificationOutbox.ReplaceHeld(ctx, eventID, []*NotificationOutboxRow{
		{ID: "new-1", TargetID: targetID, EventID: eventID, PayloadJSON: `{}`},
		{ID: "new-1", TargetID: targetID, EventID: eventID, PayloadJSON: `{}`},
	}, time.Time{})
	if err == nil {
		t.Fatal("two rows with one id were stored")
	}
	check("a failing insert")

	// A target that does not exist.
	if err := s.NotificationOutbox.ReplaceHeld(ctx, eventID, []*NotificationOutboxRow{
		{ID: "new-2", TargetID: "no-such-target", EventID: eventID, PayloadJSON: `{}`},
	}, time.Time{}); err == nil {
		t.Fatal("a row for a missing target was stored")
	}
	check("a missing target")

	// A row of another event, or of another kind, is refused before anything is deleted.
	if err := s.NotificationOutbox.ReplaceHeld(ctx, eventID, []*NotificationOutboxRow{
		{ID: "new-3", TargetID: targetID, EventID: otherEvent, PayloadJSON: `{}`},
	}, time.Time{}); err == nil {
		t.Fatal("a row of another event was accepted")
	}
	if err := s.NotificationOutbox.ReplaceHeld(ctx, eventID, []*NotificationOutboxRow{
		{ID: "new-4", TargetID: targetID, Kind: NotificationKindCase, CaseID: "c", PayloadJSON: `{}`},
	}, time.Time{}); err == nil {
		t.Fatal("a case row was accepted")
	}
	if err := s.NotificationOutbox.ReplaceHeld(ctx, "", nil, time.Time{}); err == nil {
		t.Fatal("an empty event id was accepted")
	}
	check("refused rows")

	// And it is still released at its own time.
	if n, err := s.NotificationOutbox.ReleaseHeldDue(ctx, release); err != nil || n != 1 {
		t.Fatalf("release: %d %v", n, err)
	}
}
