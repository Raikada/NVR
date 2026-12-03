package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// What smart notifications stores. A SmartNotification is one message
// to people; it may cover several events. A SmartDecision is what the
// assistant decided about one event, and is the triage log.
const (
	SmartNotificationPending = "pending"
	SmartNotificationSent    = "sent"

	SmartActionSendNow  = "send_now"
	SmartActionGroup    = "group"
	SmartActionSuppress = "suppress"
	// SmartActionPassed: the assistant did not decide (the event is
	// one it is never shown, or it was off, slow, or its answer could
	// not be used), so the ordinary notification went out.
	SmartActionPassed = "passed"

	SmartUrgencyLow    = "low"
	SmartUrgencyNormal = "normal"
	SmartUrgencyHigh   = "high"

	// Why a notification went out: the assistant said to send it, no
	// further event joined it for the quiet period, or it had been
	// held as long as anything may be.
	SmartSentByDecision = "decision"
	SmartSentByQuiet    = "quiet"
	SmartSentByLimit    = "limit"
)

var (
	// ErrSmartLate is returned by Apply when the event's ordinary
	// notifications are no longer waiting: they went out by themselves.
	ErrSmartLate = errors.New("the ordinary notification had already gone out")
	// ErrSmartUnknownGroup is returned by Apply when the decision names
	// a notification that does not exist.
	ErrSmartUnknownGroup = errors.New("the decision names a notification that does not exist")
)

// SmartNotification is a row of smart_notifications.
type SmartNotification struct {
	ID      string
	State   string // pending|sent
	Urgency string // low|normal|high
	Title   string
	Summary string
	// Follows is the id of an already sent notification this one adds
	// to; empty for most.
	Follows   string
	Model     string
	TargetIDs []string
	// SendAt is when a pending notification goes out unless a decision
	// changes it; HoldUntil is the latest SendAt may ever become.
	SendAt    time.Time
	HoldUntil time.Time
	SentAt    time.Time
	SentBy    string // decision|quiet|limit
	CreatedAt time.Time
	UpdatedAt time.Time
	// Decisions are the events it covers, oldest first. Only Recent
	// fills it.
	Decisions []*SmartDecision
}

// SmartDecision is a row of smart_notification_decisions.
type SmartDecision struct {
	EventID        string
	CameraID       string
	EventKind      string
	OccurredAt     time.Time
	Action         string // send_now|group|suppress|passed
	Urgency        string
	Title          string
	Summary        string
	Reason         string
	Model          string
	NotificationID string
	// NotificationState is where that notification stands now
	// ("pending" or "sent"); empty when there is none. Read only.
	NotificationState string
	// AfterSent is true when the event was put with a notification
	// that had already gone out: nothing was sent for this event, and
	// its own title and summary reached nobody. Apply sets it.
	AfterSent bool
	// Actions is what the assistant did afterwards, one sentence each.
	Actions   []string
	DecidedAt time.Time
}

// SmartApply is one decision to carry out.
type SmartApply struct {
	// Decision says which event and what was decided. Its Action is
	// send_now, group or suppress; NotificationID and DecidedAt are
	// filled in by Apply.
	Decision SmartDecision
	// GroupID is the notification the event belongs with; empty for a
	// new one.
	GroupID string
	// GroupShown is the state the group was in ("pending" or "sent")
	// when the assistant was shown it, which is some seconds before
	// Apply runs. Empty means it is not known and the state now is
	// taken to be what the assistant saw.
	GroupShown string
	Now        time.Time
	// Quiet is how long a held notification waits for another event
	// to join it; MaxHold is the longest it is ever held.
	Quiet   time.Duration
	MaxHold time.Duration
	// Repeat: the event repeats one the assistant already decided about
	// and was not shown to it. Decision.Action is then suppress, or
	// group with a GroupID. The notification it joins keeps its own
	// title, summary, urgency and model whatever Decision carries, and
	// the event is never promised a message of its own.
	Repeat bool
}

// SmartNotificationsRepo stores combined notifications and the
// decisions behind them.
type SmartNotificationsRepo struct {
	db *sql.DB
}

const smartNotificationCols = `id, state, urgency, title, summary, follows, model, target_ids_json, send_at, hold_until, sent_at, sent_by, created_at, updated_at`

func scanSmartNotification(row rowScanner) (*SmartNotification, error) {
	var n SmartNotification
	var targets string
	var sendAt, holdUntil, sentAt, created, updated sql.NullString
	if err := row.Scan(&n.ID, &n.State, &n.Urgency, &n.Title, &n.Summary, &n.Follows, &n.Model, &targets,
		&sendAt, &holdUntil, &sentAt, &n.SentBy, &created, &updated); err != nil {
		return nil, err
	}
	for _, p := range []struct {
		s    sql.NullString
		into *time.Time
	}{{sendAt, &n.SendAt}, {holdUntil, &n.HoldUntil}, {sentAt, &n.SentAt}, {created, &n.CreatedAt}, {updated, &n.UpdatedAt}} {
		if err := scanTime(p.s, p.into); err != nil {
			return nil, err
		}
	}
	n.TargetIDs = decodeStrings(targets)
	return &n, nil
}

// The decision columns, with where its notification stands now.
const smartDecisionSelect = `
SELECT d.event_id, d.camera_id, d.event_kind, d.occurred_at, d.action, d.urgency, d.title, d.summary,
       d.reason, d.model, d.notification_id, COALESCE(n.state, ''), d.after_sent, d.actions_json, d.decided_at
FROM smart_notification_decisions d
LEFT JOIN smart_notifications n ON n.id = d.notification_id AND d.notification_id <> ''
`

func scanSmartDecision(row rowScanner) (*SmartDecision, error) {
	var d SmartDecision
	var occurred, decided sql.NullString
	var actions string
	if err := row.Scan(&d.EventID, &d.CameraID, &d.EventKind, &occurred, &d.Action, &d.Urgency, &d.Title, &d.Summary,
		&d.Reason, &d.Model, &d.NotificationID, &d.NotificationState, &d.AfterSent, &actions, &decided); err != nil {
		return nil, err
	}
	if err := scanTime(occurred, &d.OccurredAt); err != nil {
		return nil, err
	}
	if err := scanTime(decided, &d.DecidedAt); err != nil {
		return nil, err
	}
	d.Actions = decodeStrings(actions)
	return &d, nil
}

// queryer is what *sql.DB and *sql.Tx share.
type queryer interface {
	execer
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func queryStrings(ctx context.Context, db queryer, q string, args ...any) ([]string, error) {
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func queryDecisions(ctx context.Context, db queryer, q string, args ...any) ([]*SmartDecision, error) {
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*SmartDecision
	for rows.Next() {
		d, err := scanSmartDecision(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (r *SmartNotificationsRepo) queryNotifications(ctx context.Context, q string, args ...any) ([]*SmartNotification, error) {
	rows, err := r.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*SmartNotification
	for rows.Next() {
		n, err := scanSmartNotification(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

var smartUrgencyRank = map[string]int{SmartUrgencyLow: 1, SmartUrgencyNormal: 2, SmartUrgencyHigh: 3}

// SmartHigherUrgency returns the more urgent of two urgencies.
func SmartHigherUrgency(a, b string) string {
	if smartUrgencyRank[b] > smartUrgencyRank[a] {
		return b
	}
	return a
}

// unionStrings returns a followed by what b has that a lacks.
func unionStrings(a, b []string) []string {
	seen := make(map[string]bool, len(a)+len(b))
	out := make([]string, 0, len(a)+len(b))
	for _, list := range [][]string{a, b} {
		for _, s := range list {
			if !seen[s] {
				seen[s] = true
				out = append(out, s)
			}
		}
	}
	return out
}

// minusStrings returns what a has that b lacks.
func minusStrings(a, b []string) []string {
	has := make(map[string]bool, len(b))
	for _, s := range b {
		has[s] = true
	}
	out := []string{}
	for _, s := range a {
		if !has[s] {
			out = append(out, s)
		}
	}
	return out
}

// smartTargetsReached returns the targets that have, or are about to
// have, a message about what the sent notification n covers: its own,
// those of the notification it follows, and those of the notifications
// that follow it.
func smartTargetsReached(ctx context.Context, db queryer, n *SmartNotification) ([]string, error) {
	lists, err := queryStrings(ctx, db, `
		SELECT target_ids_json FROM smart_notifications
		WHERE follows = ? OR (? <> '' AND id = ?)
		ORDER BY created_at, id`, n.ID, n.Follows, n.Follows)
	if err != nil {
		return nil, err
	}
	reached := unionStrings(n.TargetIDs, nil)
	for _, list := range lists {
		reached = unionStrings(reached, decodeStrings(list))
	}
	return reached, nil
}

func getSmartNotification(ctx context.Context, db queryer, id string) (*SmartNotification, error) {
	n, err := scanSmartNotification(db.QueryRowContext(ctx,
		`SELECT `+smartNotificationCols+` FROM smart_notifications WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return n, err
}

// Get returns one notification, or nil when there is none with the id.
func (r *SmartNotificationsRepo) Get(ctx context.Context, id string) (*SmartNotification, error) {
	return getSmartNotification(ctx, r.db, id)
}

func insertSmartNotification(ctx context.Context, db execer, n *SmartNotification) error {
	_, err := db.ExecContext(ctx, `
		INSERT INTO smart_notifications (`+smartNotificationCols+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, '', ?, ?)`,
		n.ID, n.State, n.Urgency, n.Title, n.Summary, n.Follows, n.Model, encodeStrings(n.TargetIDs),
		FormatTime(n.SendAt), FormatTime(n.HoldUntil), FormatTime(n.CreatedAt), FormatTime(n.UpdatedAt))
	return err
}

// putSmartDecision stores the decision about an event, replacing an
// earlier one for the same event.
func putSmartDecision(ctx context.Context, db execer, d *SmartDecision) error {
	_, err := db.ExecContext(ctx, `
		INSERT INTO smart_notification_decisions (
			event_id, camera_id, event_kind, occurred_at, action, urgency, title, summary,
			reason, model, notification_id, after_sent, actions_json, decided_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(event_id) DO UPDATE SET
			camera_id = excluded.camera_id, event_kind = excluded.event_kind, occurred_at = excluded.occurred_at,
			action = excluded.action, urgency = excluded.urgency, title = excluded.title, summary = excluded.summary,
			reason = excluded.reason, model = excluded.model, notification_id = excluded.notification_id,
			after_sent = excluded.after_sent, actions_json = excluded.actions_json, decided_at = excluded.decided_at`,
		d.EventID, d.CameraID, d.EventKind, FormatTime(d.OccurredAt), d.Action, d.Urgency, d.Title, d.Summary,
		d.Reason, d.Model, d.NotificationID, d.AfterSent, encodeStrings(d.Actions), FormatTime(d.DecidedAt))
	return err
}

// Apply settles one event in a single transaction. It first moves the
// event's held outbox rows to "merged" (or "suppressed") and collects
// their targets; if there are none it changes nothing and returns
// ErrSmartLate. Then, by the decision:
//
//	suppress                 nothing is sent
//	send_now, no group       a new notification, sent now
//	send_now, pending group  the group takes this title, summary and urgency and is sent now
//	send_now, sent group     a new notification that follows the sent one, sent now
//	group, no group          a new notification, held for the quiet period
//	group, pending group     the group takes this title and summary, keeps the higher
//	                         urgency, and waits another quiet period (never past its limit)
//	group, sent group        nothing more is sent, unless this event has targets the sent
//	                         one never went to: they get a notification that follows it
//	group, group sent since  the assistant was shown the group as waiting (GroupShown) and
//	                         meant the event to go out with it, but it went out meanwhile:
//	                         a new notification that follows it, held for the quiet period
//
// A repeat (in.Repeat) was not shown to the assistant, so it changes
// nothing a person reads:
//
//	suppress                 nothing is sent, as above
//	group, pending group     the group gains this event and its targets and waits another
//	                         quiet period (never past its limit); its title, summary,
//	                         urgency and model stay
//	group, sent group        nothing more is sent, unless this event has targets the sent
//	                         one never went to: they get a notification that follows it,
//	                         with the sent one's title, summary, urgency and model
//
// The decision row is written in every case and names the notification
// the event ended in. Apply returns that notification, or nil when the
// event was suppressed. "Sent now" means SendAt is Now: the caller
// sends what is due.
func (r *SmartNotificationsRepo) Apply(ctx context.Context, in SmartApply) (*SmartNotification, error) {
	d := in.Decision
	switch d.Action {
	case SmartActionSendNow, SmartActionGroup, SmartActionSuppress:
	default:
		return nil, fmt.Errorf("a decision cannot be %q", d.Action)
	}
	if d.EventID == "" {
		return nil, errors.New("a decision needs the id of its event")
	}
	if in.Repeat && (d.Action == SmartActionSendNow || (d.Action == SmartActionGroup && in.GroupID == "")) {
		return nil, errors.New("a repeat joins a notification or is not sent; it never starts one")
	}
	now := in.Now.UTC()
	d.DecidedAt = now
	d.Actions = nil
	d.AfterSent = false

	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback() //nolint:errcheck

	newState := NotificationStateMerged
	if d.Action == SmartActionSuppress {
		newState = NotificationStateSuppressed
	}
	held, err := queryStrings(ctx, tx, `
		UPDATE notification_outbox SET state = ?
		WHERE event_id = ? AND state = 'held'
		RETURNING target_id`, newState, d.EventID)
	if err != nil {
		return nil, err
	}
	targets := unionStrings(held, nil)
	if len(targets) == 0 {
		return nil, ErrSmartLate
	}

	if d.Action == SmartActionSuppress {
		d.NotificationID = ""
		if err := putSmartDecision(ctx, tx, &d); err != nil {
			return nil, err
		}
		return nil, tx.Commit()
	}

	var group *SmartNotification
	if in.GroupID != "" {
		group, err = getSmartNotification(ctx, tx, in.GroupID)
		if err != nil {
			return nil, err
		}
		if group == nil {
			return nil, ErrSmartUnknownGroup
		}
	}

	// What a new notification says: the decision's words, or for a
	// repeat those of the notification it joins.
	said := SmartNotification{Urgency: d.Urgency, Title: d.Title, Summary: d.Summary, Model: d.Model}
	if in.Repeat {
		said = SmartNotification{Urgency: group.Urgency, Title: group.Title, Summary: group.Summary, Model: group.Model}
		d.Urgency = group.Urgency
	}
	create := func(follows string, to []string, sendAt, holdUntil time.Time) (string, error) {
		n := &SmartNotification{
			ID: uuid.NewString(), State: SmartNotificationPending, Urgency: said.Urgency, Title: said.Title,
			Summary: said.Summary, Follows: follows, Model: said.Model, TargetIDs: to,
			SendAt: sendAt, HoldUntil: holdUntil, CreatedAt: now, UpdatedAt: now,
		}
		return n.ID, insertSmartNotification(ctx, tx, n)
	}

	var id string
	switch {
	case in.Repeat && group.State == SmartNotificationPending:
		id = group.ID
		sendAt := now.Add(in.Quiet)
		if sendAt.After(group.HoldUntil) {
			sendAt = group.HoldUntil
		}
		_, err = tx.ExecContext(ctx, `
			UPDATE smart_notifications SET target_ids_json = ?, send_at = ?, updated_at = ? WHERE id = ?`,
			encodeStrings(unionStrings(group.TargetIDs, targets)), FormatTime(sendAt), FormatTime(now), group.ID)

	case group == nil && d.Action == SmartActionSendNow:
		id, err = create("", targets, now, now)

	case group == nil:
		id, err = create("", targets, now.Add(in.Quiet), now.Add(in.MaxHold))

	case group.State == SmartNotificationPending:
		id = group.ID
		urgency, sendAt := d.Urgency, now
		if d.Action == SmartActionGroup {
			urgency = SmartHigherUrgency(group.Urgency, d.Urgency)
			sendAt = now.Add(in.Quiet)
			if sendAt.After(group.HoldUntil) {
				sendAt = group.HoldUntil
			}
		}
		_, err = tx.ExecContext(ctx, `
			UPDATE smart_notifications
			SET title = ?, summary = ?, urgency = ?, model = ?, target_ids_json = ?, send_at = ?, updated_at = ?
			WHERE id = ?`,
			d.Title, d.Summary, urgency, d.Model, encodeStrings(unionStrings(group.TargetIDs, targets)),
			FormatTime(sendAt), FormatTime(now), group.ID)

	case d.Action == SmartActionSendNow:
		// The group has gone out and this event makes things more
		// serious: a second message that points back at the first.
		id, err = create(group.ID, targets, now, now)

	case in.GroupShown == SmartNotificationPending && !in.Repeat:
		// The assistant chose to add the event to a notification that
		// was still waiting, and that one went out while it was
		// deciding. The event was promised a message, so it gets one
		// of its own that points back at the one just sent.
		id, err = create(group.ID, targets, now.Add(in.Quiet), now.Add(in.MaxHold))

	default:
		// The group has gone out and this event adds nothing urgent.
		// The log says so, because nothing is sent for this event
		// unless a target needs one: a target reached neither by the
		// first message, nor by the one that message follows, nor by
		// one that already follows it. Without the last two every
		// repeat would send such a target the same words again.
		id = group.ID
		d.AfterSent = true
		var reached []string
		reached, err = smartTargetsReached(ctx, tx, group)
		if err != nil {
			return nil, err
		}
		if fresh := minusStrings(targets, reached); len(fresh) > 0 {
			id, err = create(group.ID, fresh, now, now)
			d.AfterSent = false
		}
	}
	if err != nil {
		return nil, err
	}

	d.NotificationID = id
	if err := putSmartDecision(ctx, tx, &d); err != nil {
		return nil, err
	}
	out, err := getSmartNotification(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	return out, tx.Commit()
}

// Pass releases the event's held rows now, so its ordinary
// notifications go out, and records the decision as "passed" with the
// reason. It is not an error when the rows have already gone out.
func (r *SmartNotificationsRepo) Pass(ctx context.Context, d *SmartDecision) error {
	if d.EventID == "" {
		return errors.New("a decision needs the id of its event")
	}
	row := *d
	row.Action, row.NotificationID, row.Actions = SmartActionPassed, "", nil
	if row.DecidedAt.IsZero() {
		row.DecidedAt = time.Now().UTC()
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	if _, err := releaseHeldEvent(ctx, tx, row.EventID); err != nil {
		return err
	}
	if err := putSmartDecision(ctx, tx, &row); err != nil {
		return err
	}
	return tx.Commit()
}

// ListDue returns the pending notifications whose time to go out has
// come, the one waiting longest first.
func (r *SmartNotificationsRepo) ListDue(ctx context.Context, now time.Time) ([]*SmartNotification, error) {
	return r.queryNotifications(ctx, `SELECT `+smartNotificationCols+` FROM smart_notifications
		WHERE state = 'pending' AND send_at <= ? ORDER BY send_at, id`, FormatTime(now))
}

// MarkSent stores the outbox rows that deliver a notification and
// marks it sent, in one transaction. n is the copy of the notification
// the rows were built from. It does nothing and returns false when the
// notification is no longer pending, so a notification goes out once
// however many callers try, and also when a decision has changed the
// notification since n was read: the rows would then carry an old
// title, miss an event or miss a target, and the caller must read it
// again.
func (r *SmartNotificationsRepo) MarkSent(ctx context.Context, n *SmartNotification, sentBy string, rows []*NotificationOutboxRow) (bool, error) {
	for _, row := range rows {
		if row.Kind == "" {
			row.Kind = NotificationKindSmart
		}
		if row.Kind != NotificationKindSmart {
			return false, errors.New("a combined notification is delivered by rows of kind smart")
		}
		if err := prepareOutboxRow(row); err != nil {
			return false, err
		}
		row.State = "pending"
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback() //nolint:errcheck
	now := Now()
	res, err := tx.ExecContext(ctx, `
		UPDATE smart_notifications SET state = 'sent', sent_at = ?, sent_by = ?, updated_at = ?
		WHERE id = ? AND state = 'pending' AND updated_at = ? AND send_at = ?`,
		now, sentBy, now, n.ID, FormatTime(n.UpdatedAt), FormatTime(n.SendAt))
	if err != nil {
		return false, err
	}
	if changed, _ := res.RowsAffected(); changed == 0 {
		return false, nil
	}
	for _, row := range rows {
		if err := insertOutboxRow(ctx, tx, row); err != nil {
			return false, err
		}
	}
	return true, tx.Commit()
}

// Decisions returns the decisions that ended in a notification, the
// oldest event first.
func (r *SmartNotificationsRepo) Decisions(ctx context.Context, notificationID string) ([]*SmartDecision, error) {
	if notificationID == "" {
		return nil, nil
	}
	return queryDecisions(ctx, r.db, smartDecisionSelect+
		` WHERE d.notification_id = ? ORDER BY d.occurred_at, d.rowid`, notificationID)
}

// Recent returns the notifications still waiting and the ones sent at
// or after since, newest first, each with its decisions.
func (r *SmartNotificationsRepo) Recent(ctx context.Context, since time.Time, limit int) ([]*SmartNotification, error) {
	if limit <= 0 {
		limit = 10
	}
	list, err := r.queryNotifications(ctx, `SELECT `+smartNotificationCols+` FROM smart_notifications
		WHERE state = 'pending' OR sent_at >= ?
		ORDER BY created_at DESC, rowid DESC LIMIT ?`, FormatTime(since), limit)
	if err != nil {
		return nil, err
	}
	for _, n := range list {
		if n.Decisions, err = r.Decisions(ctx, n.ID); err != nil {
			return nil, err
		}
	}
	return list, nil
}

// SmartDecisionFilter narrows a list of decisions. A zero field does
// not filter; a zero Limit means no limit.
type SmartDecisionFilter struct {
	Action string
	// Before keeps decisions made strictly before it.
	Before time.Time
	// NotBefore keeps decisions made at or after it.
	NotBefore time.Time
	Limit     int
}

// ListDecisions returns decisions newest first.
func (r *SmartNotificationsRepo) ListDecisions(ctx context.Context, f SmartDecisionFilter) ([]*SmartDecision, error) {
	q := smartDecisionSelect + ` WHERE 1 = 1`
	var args []any
	if f.Action != "" {
		q += ` AND d.action = ?`
		args = append(args, f.Action)
	}
	if !f.Before.IsZero() {
		q += ` AND d.decided_at < ?`
		args = append(args, FormatTime(f.Before))
	}
	if !f.NotBefore.IsZero() {
		q += ` AND d.decided_at >= ?`
		args = append(args, FormatTime(f.NotBefore))
	}
	q += ` ORDER BY d.decided_at DESC, d.rowid DESC`
	if f.Limit > 0 {
		q += ` LIMIT ?`
		args = append(args, f.Limit)
	}
	return queryDecisions(ctx, r.db, q, args...)
}

// GetDecision returns the decision about an event, or nil when the
// event was never decided on.
func (r *SmartNotificationsRepo) GetDecision(ctx context.Context, eventID string) (*SmartDecision, error) {
	d, err := scanSmartDecision(r.db.QueryRowContext(ctx, smartDecisionSelect+` WHERE d.event_id = ?`, eventID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return d, err
}

// SetDecisionActions records what the assistant did after deciding
// about an event, one sentence each.
func (r *SmartNotificationsRepo) SetDecisionActions(ctx context.Context, eventID string, actions []string) error {
	_, err := r.db.ExecContext(ctx,
		`UPDATE smart_notification_decisions SET actions_json = ? WHERE event_id = ?`,
		encodeStrings(actions), eventID)
	return err
}

// CountSince counts the events decided at or after since: sent is the
// ones whose notification has gone out, suppressed the ones the
// assistant decided not to send.
func (r *SmartNotificationsRepo) CountSince(ctx context.Context, since time.Time) (sent, suppressed int, err error) {
	err = r.db.QueryRowContext(ctx, `
		SELECT
			(SELECT COUNT(*) FROM smart_notification_decisions d
			 JOIN smart_notifications n ON n.id = d.notification_id
			 WHERE d.action IN ('send_now', 'group') AND d.decided_at >= ? AND n.state = 'sent'),
			(SELECT COUNT(*) FROM smart_notification_decisions
			 WHERE action = 'suppress' AND decided_at >= ?)`,
		FormatTime(since), FormatTime(since)).Scan(&sent, &suppressed)
	return sent, suppressed, err
}

// PruneOlderThan removes decisions made before the given time and
// sent notifications from before it, and says how many rows went. A
// notification still waiting is never removed.
func (r *SmartNotificationsRepo) PruneOlderThan(ctx context.Context, before time.Time) (int64, error) {
	res, err := r.db.ExecContext(ctx,
		`DELETE FROM smart_notification_decisions WHERE decided_at < ?`, FormatTime(before))
	if err != nil {
		return 0, err
	}
	total, _ := res.RowsAffected()
	res, err = r.db.ExecContext(ctx,
		`DELETE FROM smart_notifications WHERE state = 'sent' AND sent_at < ?`, FormatTime(before))
	if err != nil {
		return total, err
	}
	n, _ := res.RowsAffected()
	return total + n, nil
}
