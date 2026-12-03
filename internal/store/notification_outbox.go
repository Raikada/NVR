package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// What a notification is about. An event row points at its event; a
// case row has no event and names its case; a smart row is one
// combined notification from smart notifications, with no event of
// its own (the events it covers are in its payload).
const (
	NotificationKindEvent = "event"
	NotificationKindCase  = "case"
	NotificationKindSmart = "smart"
)

// The states a row can be in besides the delivery states (pending,
// in_flight, delivered, dead). They belong to smart notifications and
// only event rows ever have them.
const (
	// NotificationStateHeld: waiting for the assistant to decide. The
	// row goes out by itself at next_attempt_at if nothing decides.
	NotificationStateHeld = "held"
	// NotificationStateMerged: the event went out inside a combined
	// notification, so this row is never delivered.
	NotificationStateMerged = "merged"
	// NotificationStateSuppressed: the assistant decided the event was
	// not worth a notification.
	NotificationStateSuppressed = "suppressed"
)

// NotificationOutboxRow is a row in notification_outbox. Hot path —
// workers poll constantly.
type NotificationOutboxRow struct {
	ID            string
	TargetID      string
	Kind          string // event|case|smart; empty means event
	EventID       string // set for an event row only
	CaseID        string // set for a case row only
	PayloadJSON   string
	State         string // pending|in_flight|delivered|dead, and for an event row held|merged|suppressed
	Attempts      int
	NextAttemptAt time.Time
	LastError     string
	CreatedAt     time.Time
	DeliveredAt   time.Time
}

// NotificationOutboxRepo provides outbox lifecycle for the dispatcher.
type NotificationOutboxRepo struct {
	db *sql.DB
}

// ErrNotificationOutboxNotFound is returned by per-id mutators on miss.
var ErrNotificationOutboxNotFound = errors.New("notification outbox row not found")

// ErrNotificationOutboxNotRetryable is returned by Reset for a row
// that is neither dead nor waiting for another attempt.
var ErrNotificationOutboxNotRetryable = errors.New("only a notification that failed can be tried again")

// Insert adds a new outbox row in state 'pending'.
func (r *NotificationOutboxRepo) Insert(ctx context.Context, n *NotificationOutboxRow) error {
	if err := prepareOutboxRow(n); err != nil {
		return err
	}
	n.State = "pending"
	return insertOutboxRow(ctx, r.db, n)
}

// InsertHeld adds an event row that is not delivered yet: it waits in
// state 'held' for smart notifications to decide about its event. If
// nothing has decided by releaseAt, ReleaseHeldDue turns it into an
// ordinary pending row, so the notification is late but never lost.
func (r *NotificationOutboxRepo) InsertHeld(ctx context.Context, n *NotificationOutboxRow, releaseAt time.Time) error {
	if err := prepareOutboxRow(n); err != nil {
		return err
	}
	if n.Kind != NotificationKindEvent {
		return errors.New("only an event notification can be held")
	}
	n.State = NotificationStateHeld
	n.NextAttemptAt = releaseAt
	return insertOutboxRow(ctx, r.db, n)
}

// ReleaseHeldDue makes every held row whose release time has come an
// ordinary pending row, due at once, and says how many there were.
func (r *NotificationOutboxRepo) ReleaseHeldDue(ctx context.Context, now time.Time) (int, error) {
	// Due "at once" is by the wall clock, which is what ClaimBatch
	// compares with.
	due := now
	if wall := time.Now(); wall.Before(due) {
		due = wall
	}
	res, err := r.db.ExecContext(ctx, `
		UPDATE notification_outbox SET state = 'pending', next_attempt_at = ?
		WHERE state = 'held' AND next_attempt_at <= ?
	`, FormatTime(due), FormatTime(now))
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// ReleaseHeldEvent makes the held rows of one event ordinary pending
// rows, due at once, and says how many there were.
func (r *NotificationOutboxRepo) ReleaseHeldEvent(ctx context.Context, eventID string) (int, error) {
	res, err := releaseHeldEvent(ctx, r.db, eventID)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

func releaseHeldEvent(ctx context.Context, db execer, eventID string) (sql.Result, error) {
	return db.ExecContext(ctx, `
		UPDATE notification_outbox SET state = 'pending', next_attempt_at = ?
		WHERE state = 'held' AND event_id = ?
	`, Now(), eventID)
}

// EventTargets returns the ids of the targets that have a row of kind
// event for this event in any state but held: they were told, are being
// told, or the assistant settled it (merged, suppressed).
func (r *NotificationOutboxRepo) EventTargets(ctx context.Context, eventID string) ([]string, error) {
	rows, err := r.db.QueryContext(ctx, `
		SELECT DISTINCT target_id FROM notification_outbox
		WHERE kind = 'event' AND event_id = ? AND state <> 'held'
		ORDER BY target_id
	`, eventID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// ReplaceHeld puts rows in the place of an event's held rows, in one
// transaction: for each target that is given a new row, its held rows of
// this event are deleted. A held row of a target that gets no new row is
// left alone and goes out at its own time. With a zero releaseAt the new
// rows are pending and due now; otherwise they are held until releaseAt.
// Every row must be an event row of this event. When anything fails
// nothing has changed: the held rows are still there.
func (r *NotificationOutboxRepo) ReplaceHeld(ctx context.Context, eventID string, rows []*NotificationOutboxRow, releaseAt time.Time) error {
	if eventID == "" {
		return errors.New("an event notification needs the id of its event")
	}
	now := time.Now().UTC()
	for _, n := range rows {
		if err := prepareOutboxRow(n); err != nil {
			return err
		}
		if n.Kind != NotificationKindEvent || n.EventID != eventID {
			return errors.New("only notifications of the same event can replace its held ones")
		}
		if releaseAt.IsZero() {
			n.State, n.NextAttemptAt = "pending", now
		} else {
			n.State, n.NextAttemptAt = NotificationStateHeld, releaseAt
		}
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	for _, n := range rows {
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM notification_outbox
			WHERE kind = 'event' AND event_id = ? AND state = 'held' AND target_id = ?
		`, eventID, n.TargetID); err != nil {
			return err
		}
	}
	for _, n := range rows {
		if err := insertOutboxRow(ctx, tx, n); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// execer is what *sql.DB and *sql.Tx share for writing.
type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// prepareOutboxRow fills the defaults of a new row and refuses one
// that could not be delivered or cleaned up properly.
func prepareOutboxRow(n *NotificationOutboxRow) error {
	if n.CreatedAt.IsZero() {
		n.CreatedAt = time.Now().UTC()
	}
	if n.NextAttemptAt.IsZero() {
		n.NextAttemptAt = n.CreatedAt
	}
	if n.Kind == "" {
		n.Kind = NotificationKindEvent
	}
	// An event row without its event would be delivered as an event
	// nobody can look up, and a case row tied to an event would vanish
	// when that event expires. Refuse both rather than store them.
	switch n.Kind {
	case NotificationKindEvent:
		if n.EventID == "" {
			return errors.New("an event notification needs the id of its event")
		}
	case NotificationKindCase:
		if n.EventID != "" {
			return errors.New("a case notification cannot carry an event id")
		}
	case NotificationKindSmart:
		// It covers several events and must outlive each of them.
		if n.EventID != "" {
			return errors.New("a combined notification cannot carry an event id")
		}
	default:
		return fmt.Errorf("unknown notification kind %q", n.Kind)
	}
	return nil
}

// insertOutboxRow stores a prepared row in the state it carries.
func insertOutboxRow(ctx context.Context, db execer, n *NotificationOutboxRow) error {
	_, err := db.ExecContext(ctx, `
		INSERT INTO notification_outbox (
			id, target_id, kind, event_id, case_id, payload_json,
			state, attempts, next_attempt_at, last_error, created_at, delivered_at
		)
		VALUES (?, ?, ?, NULLIF(?, ''), ?, ?, ?, ?, ?, NULLIF(?, ''), ?, NULL)
	`,
		n.ID, n.TargetID, n.Kind, n.EventID, n.CaseID, n.PayloadJSON, n.State,
		n.Attempts, FormatTime(n.NextAttemptAt), n.LastError, FormatTime(n.CreatedAt),
	)
	return err
}

// ClaimBatch atomically transitions up to batchSize rows from 'pending'
// (where next_attempt_at <= now) to 'in_flight' and returns them.
// Workers consume the returned rows.
func (r *NotificationOutboxRepo) ClaimBatch(ctx context.Context, batchSize int) ([]*NotificationOutboxRow, error) {
	if batchSize <= 0 {
		batchSize = 16
	}
	rows, err := r.db.QueryContext(ctx, `
		UPDATE notification_outbox
		SET state = 'in_flight'
		WHERE id IN (
			SELECT id FROM notification_outbox
			WHERE state = 'pending' AND next_attempt_at <= ?
			ORDER BY next_attempt_at LIMIT ?
		)
		RETURNING id, target_id, kind, COALESCE(event_id, ''), case_id, payload_json, attempts,
		          next_attempt_at, created_at, COALESCE(last_error, ''),
		          COALESCE(delivered_at, '')
	`, Now(), batchSize)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*NotificationOutboxRow
	for rows.Next() {
		var n NotificationOutboxRow
		var nextAttemptAt, createdAt, deliveredAt string
		if err := rows.Scan(&n.ID, &n.TargetID, &n.Kind, &n.EventID, &n.CaseID, &n.PayloadJSON,
			&n.Attempts, &nextAttemptAt, &createdAt, &n.LastError, &deliveredAt); err != nil {
			return nil, err
		}
		t, err := ParseTime(nextAttemptAt)
		if err != nil {
			return nil, err
		}
		n.NextAttemptAt = t
		t, err = ParseTime(createdAt)
		if err != nil {
			return nil, err
		}
		n.CreatedAt = t
		if deliveredAt != "" {
			if t, err := ParseTime(deliveredAt); err == nil {
				n.DeliveredAt = t
			}
		}
		n.State = "in_flight"
		out = append(out, &n)
	}
	return out, rows.Err()
}

// MarkDelivered transitions a row to state='delivered' with delivered_at = Now().
func (r *NotificationOutboxRepo) MarkDelivered(ctx context.Context, id string) error {
	res, err := r.db.ExecContext(ctx, `
		UPDATE notification_outbox SET state = 'delivered', delivered_at = ?, last_error = NULL
		WHERE id = ?
	`, Now(), id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotificationOutboxNotFound
	}
	return nil
}

// MarkFailed bumps attempts, sets state back to 'pending' (or 'dead' if
// attempts >= maxAttempts), and reschedules to nextAttemptAt.
func (r *NotificationOutboxRepo) MarkFailed(ctx context.Context, id, lastErr string, nextAttemptAt time.Time) error {
	res, err := r.db.ExecContext(ctx, `
		UPDATE notification_outbox
		SET attempts = attempts + 1,
		    state = 'pending',
		    next_attempt_at = ?,
		    last_error = NULLIF(?, '')
		WHERE id = ?
	`, FormatTime(nextAttemptAt), lastErr, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotificationOutboxNotFound
	}
	return nil
}

// MarkDead transitions a row to state='dead'.
func (r *NotificationOutboxRepo) MarkDead(ctx context.Context, id, lastErr string) error {
	res, err := r.db.ExecContext(ctx, `
		UPDATE notification_outbox
		SET state = 'dead', attempts = attempts + 1, last_error = NULLIF(?, '')
		WHERE id = ?
	`, lastErr, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotificationOutboxNotFound
	}
	return nil
}

// Reset makes a row due now: a dead row goes back to 'pending', and a
// pending row that is waiting for its next attempt stops waiting.
// attempts unchanged. Used by /v1/notification-outbox/{id}/retry.
//
// A row in any other state is left alone and ErrNotificationOutboxNotRetryable
// is returned. That matters for smart notifications: a held row is
// still being decided on, a merged one already went out inside a
// combined notification, and a suppressed one was decided against, so
// sending any of them would be a duplicate or an unwanted alert.
func (r *NotificationOutboxRepo) Reset(ctx context.Context, id string) error {
	res, err := r.db.ExecContext(ctx, `
		UPDATE notification_outbox
		SET state = 'pending', next_attempt_at = ?, last_error = NULL
		WHERE id = ? AND state IN ('dead', 'pending')
	`, Now(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return nil
	}
	var state string
	err = r.db.QueryRowContext(ctx, `SELECT state FROM notification_outbox WHERE id = ?`, id).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotificationOutboxNotFound
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("%w: it is %s", ErrNotificationOutboxNotRetryable, state)
}

// ReclaimInFlight returns rows stuck in 'in_flight' to 'pending' so
// they are delivered again, and reports how many. A row is claimed
// in_flight just before it is sent; if the recorder stops before the
// result is written, nothing else ever moves it. Only rows that came
// due at or before dueBefore are touched. attempts is left alone: the
// interrupted try never got an answer. The receiver may see such a
// delivery twice, with the same delivery id.
func (r *NotificationOutboxRepo) ReclaimInFlight(ctx context.Context, dueBefore time.Time) (int, error) {
	now := Now()
	res, err := r.db.ExecContext(ctx, `
		UPDATE notification_outbox
		SET state = 'pending', next_attempt_at = ?
		WHERE state = 'in_flight' AND next_attempt_at <= ?
	`, now, FormatTime(dueBefore))
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// ListRecent returns the most recent rows for the diagnostics endpoint.
// Rows stored in the same millisecond come newest first too.
func (r *NotificationOutboxRepo) ListRecent(ctx context.Context, limit int) ([]*NotificationOutboxRow, error) {
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}
	rows, err := r.db.QueryContext(ctx, notificationOutboxSelect+`
		ORDER BY created_at DESC, rowid DESC LIMIT ?
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*NotificationOutboxRow
	for rows.Next() {
		n, err := scanNotificationOutbox(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

const notificationOutboxSelect = `
SELECT id, target_id, kind, COALESCE(event_id, ''), case_id, payload_json,
       state, attempts, next_attempt_at, COALESCE(last_error, ''),
       created_at, COALESCE(delivered_at, '')
FROM notification_outbox
`

// CaseQueuedSince reports whether a notification about the case was
// queued at or after since, whatever became of it.
func (r *NotificationOutboxRepo) CaseQueuedSince(ctx context.Context, caseID string, since time.Time) (bool, error) {
	var one int
	err := r.db.QueryRowContext(ctx, `
		SELECT 1 FROM notification_outbox WHERE kind = 'case' AND case_id = ? AND created_at >= ? LIMIT 1`,
		caseID, FormatTime(since)).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func scanNotificationOutbox(row rowScanner) (*NotificationOutboxRow, error) {
	var n NotificationOutboxRow
	var nextAttemptAt, createdAt, deliveredAt string
	if err := row.Scan(&n.ID, &n.TargetID, &n.Kind, &n.EventID, &n.CaseID, &n.PayloadJSON,
		&n.State, &n.Attempts, &nextAttemptAt, &n.LastError,
		&createdAt, &deliveredAt); err != nil {
		return nil, err
	}
	t, err := ParseTime(nextAttemptAt)
	if err != nil {
		return nil, err
	}
	n.NextAttemptAt = t
	t, err = ParseTime(createdAt)
	if err != nil {
		return nil, err
	}
	n.CreatedAt = t
	if deliveredAt != "" {
		if t, err := ParseTime(deliveredAt); err == nil {
			n.DeliveredAt = t
		}
	}
	return &n, nil
}
