package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// Event is a row in events. Hot path — heavy reads + sustained writes.
type Event struct {
	ID             string
	CameraID       string
	TypeID         string
	Source         string
	OccurredAt     time.Time
	ReceivedAt     time.Time
	Severity       string // empty when NULL
	PayloadJSON    string
	RegionJSON     string
	AcknowledgedAt time.Time // zero if not acknowledged
	AcknowledgedBy string    // empty if not acknowledged
	ExpiresAt      time.Time
	// Label is the specific thing the event is about ("dog", "backpack");
	// empty when the type says it all.
	Label string
	// LastAt is the recorder's clock of the latest report that joined the
	// event; zero when it stands for one report.
	LastAt time.Time
	// Reports is how many reports the event stands for. Insert stores 0 as 1.
	Reports int
	// StepsJSON is the event's trail, a []defs.EventStep, oldest first;
	// empty on rows from before the trail existed.
	StepsJSON string
	// AssistantJSON is a defs.EventAssistant; empty while the assistant
	// has not judged the event.
	AssistantJSON string
	// UpdatedAt is zero when the row never changed after it was stored.
	UpdatedAt time.Time
	// RecognisedJSON is a defs.EventRecognition; empty while nobody and
	// nothing was recognised on the event.
	RecognisedJSON string
	// Known is the ids of the profiles recognised on the event, each
	// between spaces (" id id "); empty when there are none.
	Known string
	// Plate is the plate key (A-Z, 0-9) read on the event; empty when none was.
	Plate string
	// ConversationJSON is a defs.EventConversation: the spoken
	// conversation held on the event. "" when there is none.
	ConversationJSON string
}

// ListEventsFilter is the filter struct for EventsRepo.List.
type ListEventsFilter struct {
	CameraIDs []string  // empty = any
	TypeIDs   []string  // empty = any
	Sources   []string  // empty = any
	Labels    []string  // exact labels ("dog", "backpack"); empty = any
	Known     string    // one profile id: events that person or vehicle was recognised on
	Plate     string    // a plate key (A-Z, 0-9), or part of one: events whose plate contains it
	From      time.Time // zero = unbounded
	To        time.Time // zero = unbounded
	MinSev    string    // empty = any
	OnlyUnack bool
	// Alerts keeps only what an owner should look at when the assistant
	// reviews events: the types nobody should miss, anything above info,
	// and what the assistant found worth attention.
	Alerts bool
	Cursor string // id of the last event seen
	Limit  int    // capped at 500
}

// EventsRepo provides CRUD over events.
type EventsRepo struct {
	db *sql.DB
}

// ErrEventNotFound is returned by GetByID when no row matches.
var ErrEventNotFound = errors.New("event not found")

// Insert adds a new event. Caller is responsible for materializing
// ExpiresAt before calling. The row has no conversation, whatever
// e.ConversationJSON holds.
func (r *EventsRepo) Insert(ctx context.Context, e *Event) error {
	return r.insert(ctx, e, "", false)
}

// InsertConversing adds a new event that is born with a conversation
// (e.ConversationJSON), in one statement: there is never a row of it
// without one. active says whether the conversation is still going on.
func (r *EventsRepo) InsertConversing(ctx context.Context, e *Event, active bool) error {
	return r.insert(ctx, e, e.ConversationJSON, active)
}

func (r *EventsRepo) insert(ctx context.Context, e *Event, conversationJSON string, active bool) error {
	if e.ReceivedAt.IsZero() {
		e.ReceivedAt = time.Now().UTC()
	}
	var ackAt, ackBy any
	if !e.AcknowledgedAt.IsZero() {
		ackAt = FormatTime(e.AcknowledgedAt)
	}
	if e.AcknowledgedBy != "" {
		ackBy = e.AcknowledgedBy
	}
	reports := e.Reports
	if reports <= 0 {
		reports = 1
	}
	on := 0
	if active && conversationJSON != "" {
		on = 1
	}
	_, err := r.db.ExecContext(ctx, `
		INSERT INTO events (
			id, camera_id, type_id, source, occurred_at, received_at,
			severity, payload_json, region_json,
			acknowledged_at, acknowledged_by, expires_at,
			label, steps_json, reports,
			conversation_json, conversation_active
		)
		VALUES (?, ?, ?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), ?, ?, ?,
		        NULLIF(?, ''), NULLIF(?, ''), ?,
		        NULLIF(?, ''), ?)
	`,
		e.ID, e.CameraID, e.TypeID, e.Source,
		FormatTime(e.OccurredAt), FormatTime(e.ReceivedAt),
		e.Severity, e.PayloadJSON, e.RegionJSON,
		ackAt, ackBy, FormatTime(e.ExpiresAt),
		e.Label, e.StepsJSON, reports,
		conversationJSON, on,
	)
	return err
}

// OpenSightings returns a camera's events of the given types whose latest
// report (COALESCE(last_at, received_at)) is at or after since, oldest
// first, at most 50.
func (r *EventsRepo) OpenSightings(ctx context.Context, cameraID string, typeIDs []string, since time.Time) ([]*Event, error) {
	if len(typeIDs) == 0 {
		return nil, nil
	}
	args := []any{cameraID}
	for _, id := range typeIDs {
		args = append(args, id)
	}
	args = append(args, FormatTime(since))
	// The 50 latest, then turned round so the oldest comes first.
	rows, err := r.db.QueryContext(ctx, eventSelect+`
		WHERE camera_id = ? AND type_id IN (`+placeholders(len(typeIDs))+`)
		  AND COALESCE(last_at, received_at) >= ?
		ORDER BY received_at DESC, id DESC LIMIT 50`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Event
	for rows.Next() {
		e, err := scanEvent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, nil
}

// EventJoin is what one more report changes on a stored event.
type EventJoin struct {
	ID        string
	At        time.Time // the report's time on the recorder's clock; last_at becomes the later of the two
	StepsJSON string    // the whole trail after the join
	// From is the report's own time when that is on the recorder's clock
	// and earlier than At (local detection's picture time); zero otherwise.
	// The event's stretch then starts there for the footage records
	// (first_at). occurred_at and received_at never change.
	From time.Time
	// Label is stored when the event has none yet, and always on an upgrade ("" leaves it).
	Label string
	// Upgrade: when TypeID is set and the event is still plain motion,
	// type_id, source and payload_json are replaced and expires_at becomes the later of what is stored and ExpiresAt.
	TypeID, Source, PayloadJSON string
	ExpiresAt                   time.Time
}

// ErrEventNamed is returned by Join for an upgrade of an event that is no
// longer plain motion: it already names a thing, and a named event never
// changes kind. Nothing was changed.
var ErrEventNamed = errors.New("the event already names a thing")

// Join applies it in one UPDATE (reports = reports + 1, updated_at = now)
// that also returns the row as stored, so there is no second read that
// could fail after the change was made. ErrEventNotFound when the event
// is gone. An upgrade applies only to a plain motion event; for any other
// stored type nothing changes and the error is ErrEventNamed.
//
// last_at becomes the later of the report's time and the latest time the
// row already has (last_at, or received_at while it stands for one
// report), so it never moves back. first_at becomes j.From when that is
// earlier than where the event's stretch starts now (first_at, or
// received_at).
func (r *EventsRepo) Join(ctx context.Context, j EventJoin) (*Event, error) {
	at := FormatTime(j.At)
	upgrade := 0
	expires := ""
	if j.TypeID != "" {
		upgrade = 1
		if !j.ExpiresAt.IsZero() {
			expires = FormatTime(j.ExpiresAt)
		}
	}
	from := ""
	if !j.From.IsZero() {
		from = FormatTime(j.From)
	}
	row := r.db.QueryRowContext(ctx, `
		UPDATE events SET
			reports = reports + 1,
			updated_at = ?,
			last_at = CASE WHEN COALESCE(last_at, received_at) > ? THEN COALESCE(last_at, received_at) ELSE ? END,
			first_at = CASE WHEN ? <> '' AND ? < COALESCE(first_at, received_at) THEN ? ELSE first_at END,
			steps_json = NULLIF(?, ''),
			label = CASE WHEN ? = 1 THEN COALESCE(NULLIF(?, ''), label)
			             ELSE COALESCE(label, NULLIF(?, '')) END,
			type_id = CASE WHEN ? = 1 THEN ? ELSE type_id END,
			source = CASE WHEN ? = 1 THEN ? ELSE source END,
			payload_json = CASE WHEN ? = 1 THEN NULLIF(?, '') ELSE payload_json END,
			expires_at = CASE WHEN ? <> '' AND expires_at < ? THEN ? ELSE expires_at END
		WHERE id = ? AND (? = 0 OR type_id = ?)
		RETURNING `+eventRowColumns,
		Now(),
		at, at,
		from, from, from,
		j.StepsJSON,
		upgrade, j.Label, j.Label,
		upgrade, j.TypeID,
		upgrade, j.Source,
		upgrade, j.PayloadJSON,
		expires, expires, expires,
		j.ID, upgrade, FootageMotionEventType,
	)
	e, err := scanEvent(row)
	if err == nil {
		return e, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if upgrade == 0 {
		return nil, ErrEventNotFound
	}
	// Nothing matched: the event is gone, or it is not motion any more.
	if _, err := r.GetByID(ctx, j.ID); err != nil {
		return nil, err
	}
	return nil, ErrEventNamed
}

// SetAssistant stores the assistant's judgement ("" leaves what is there)
// and the trail, sets updated_at, and returns the row. ErrEventNotFound.
func (r *EventsRepo) SetAssistant(ctx context.Context, id, assistantJSON, stepsJSON string) (*Event, error) {
	res, err := r.db.ExecContext(ctx, `
		UPDATE events SET
			assistant_json = COALESCE(NULLIF(?, ''), assistant_json),
			steps_json = NULLIF(?, ''),
			updated_at = ?
		WHERE id = ?`, assistantJSON, stepsJSON, Now(), id)
	if err != nil {
		return nil, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, ErrEventNotFound
	}
	return r.GetByID(ctx, id)
}

// SetRecognised stores who and what was recognised on an event: the
// recognition ("" clears it), the profile ids for the filter, the plate
// key and the trail. It sets updated_at and returns the row as stored.
// Nothing else changes. ErrEventNotFound.
func (r *EventsRepo) SetRecognised(ctx context.Context, id, recognisedJSON, known, plate, stepsJSON string) (*Event, error) {
	row := r.db.QueryRowContext(ctx, `
		UPDATE events SET
			recognised_json = NULLIF(?, ''),
			known = ?,
			plate = ?,
			steps_json = NULLIF(?, ''),
			updated_at = ?
		WHERE id = ?
		RETURNING `+eventRowColumns, recognisedJSON, known, plate, stepsJSON, Now(), id)
	e, err := scanEvent(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrEventNotFound
	}
	return e, err
}

// SetConversation stores the conversation and the trail. active says
// whether it is still going on. It sets updated_at and returns the row
// as stored. Nothing else changes. ErrEventNotFound.
func (r *EventsRepo) SetConversation(ctx context.Context, id, conversationJSON string, active bool, stepsJSON string) (*Event, error) {
	on := 0
	if active {
		on = 1
	}
	row := r.db.QueryRowContext(ctx, `
		UPDATE events SET
			conversation_json = NULLIF(?, ''),
			conversation_active = ?,
			steps_json = NULLIF(?, ''),
			updated_at = ?
		WHERE id = ?
		RETURNING `+eventRowColumns, conversationJSON, on, stepsJSON, Now(), id)
	e, err := scanEvent(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrEventNotFound
	}
	return e, err
}

// ActiveConversationIDs lists the events whose conversation is marked as going on.
func (r *EventsRepo) ActiveConversationIDs(ctx context.Context) ([]string, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT id FROM events WHERE conversation_active = 1 ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// GetByID fetches an event by id.
func (r *EventsRepo) GetByID(ctx context.Context, id string) (*Event, error) {
	row := r.db.QueryRowContext(ctx, eventSelect+` WHERE id = ?`, id)
	e, err := scanEvent(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrEventNotFound
	}
	return e, err
}

// List returns events matching filter, newest first by when they
// occurred (ids are random and say nothing about time). Returns the
// page and the next cursor (id of last row, or "" if no more).
func (r *EventsRepo) List(ctx context.Context, f ListEventsFilter) ([]*Event, string, error) {
	limit := f.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}

	var sb strings.Builder
	sb.WriteString(eventSelect)
	sb.WriteString(" WHERE 1=1")
	var args []any

	if len(f.CameraIDs) > 0 {
		sb.WriteString(" AND camera_id IN (" + placeholders(len(f.CameraIDs)) + ")")
		for _, id := range f.CameraIDs {
			args = append(args, id)
		}
	}
	if len(f.TypeIDs) > 0 {
		sb.WriteString(" AND type_id IN (" + placeholders(len(f.TypeIDs)) + ")")
		for _, id := range f.TypeIDs {
			args = append(args, id)
		}
	}
	if len(f.Sources) > 0 {
		sb.WriteString(" AND source IN (" + placeholders(len(f.Sources)) + ")")
		for _, src := range f.Sources {
			args = append(args, src)
		}
	}
	if len(f.Labels) > 0 {
		sb.WriteString(" AND label IN (" + placeholders(len(f.Labels)) + ")")
		for _, l := range f.Labels {
			args = append(args, l)
		}
	}
	if f.Known != "" {
		sb.WriteString(" AND known LIKE '% ' || ? || ' %'")
		args = append(args, f.Known)
	}
	if f.Plate != "" {
		sb.WriteString(" AND plate LIKE '%' || ? || '%'")
		args = append(args, f.Plate)
	}
	if !f.From.IsZero() {
		sb.WriteString(" AND occurred_at >= ?")
		args = append(args, FormatTime(f.From))
	}
	if !f.To.IsZero() {
		sb.WriteString(" AND occurred_at <= ?")
		args = append(args, FormatTime(f.To))
	}
	if f.MinSev != "" {
		sb.WriteString(" AND severity = ?")
		args = append(args, f.MinSev)
	}
	if f.OnlyUnack {
		sb.WriteString(" AND acknowledged_at IS NULL")
	}
	if f.Alerts {
		// The score and the urgency stand in for "alert" on events
		// judged before that was recorded.
		sb.WriteString(` AND (type_id IN ('camera_offline', 'tamper', 'audio_alarm')
			OR severity IN ('warning', 'critical')
			OR (assistant_json IS NOT NULL AND assistant_json <> '' AND (
				json_extract(assistant_json, '$.alert') = 1
				OR json_extract(assistant_json, '$.score') >= ?
				OR json_extract(assistant_json, '$.urgency') = 'high')))`)
		args = append(args, AlertScore)
	}
	if f.Cursor != "" {
		// Everything after the cursor's event in (occurred_at, id) order.
		sb.WriteString(` AND (occurred_at < (SELECT occurred_at FROM events WHERE id = ?)
			OR (occurred_at = (SELECT occurred_at FROM events WHERE id = ?) AND id < ?))`)
		args = append(args, f.Cursor, f.Cursor, f.Cursor)
	}
	sb.WriteString(" ORDER BY occurred_at DESC, id DESC LIMIT ?")
	args = append(args, limit)

	rows, err := r.db.QueryContext(ctx, sb.String(), args...)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	var out []*Event
	for rows.Next() {
		e, err := scanEvent(rows)
		if err != nil {
			return nil, "", err
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	var nextCursor string
	if len(out) == limit && limit > 0 {
		nextCursor = out[len(out)-1].ID
	}
	return out, nextCursor, nil
}

// Acknowledge marks an event as acknowledged by userID. Idempotent —
// already-acked events are not re-stamped.
func (r *EventsRepo) Acknowledge(ctx context.Context, id, userID string) error {
	res, err := r.db.ExecContext(ctx, `
		UPDATE events SET acknowledged_at = ?, acknowledged_by = ?
		WHERE id = ? AND acknowledged_at IS NULL
	`, Now(), userID, id)
	if err != nil {
		return err
	}
	if _, err := res.RowsAffected(); err != nil {
		return err
	}
	// Idempotent: 0 rows affected is fine when already acked.
	// Verify the id exists at all so callers get ErrEventNotFound if not.
	var exists int
	if err := r.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM events WHERE id = ?`, id).Scan(&exists); err != nil {
		return err
	}
	if exists == 0 {
		return ErrEventNotFound
	}
	return nil
}

// DeleteExpired removes up to batchSize rows where expires_at < Now().
// Returns the count of deleted rows.
func (r *EventsRepo) DeleteExpired(ctx context.Context, batchSize int) (int, error) {
	if batchSize <= 0 {
		batchSize = 100
	}
	res, err := r.db.ExecContext(ctx, `
		DELETE FROM events
		WHERE id IN (
			SELECT id FROM events WHERE expires_at < ? ORDER BY expires_at LIMIT ?
		)
	`, Now(), batchSize)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	return int(n), nil
}

// CountByCameraSince counts events for a camera occurring at or after `since`.
func (r *EventsRepo) CountByCameraSince(ctx context.Context, cameraID string, since time.Time) (int, error) {
	var n int
	err := r.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM events
		WHERE camera_id = ? AND occurred_at >= ?
	`, cameraID, FormatTime(since)).Scan(&n)
	return n, err
}

// placeholders returns "?, ?, ?" with n placeholders.
func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.TrimRight(strings.Repeat("?,", n), ",")
}

// eventRowColumns is what scanEvent reads, in its order.
const eventRowColumns = `id, camera_id, type_id, source, occurred_at, received_at,
       COALESCE(severity, ''), COALESCE(payload_json, ''), COALESCE(region_json, ''),
       COALESCE(acknowledged_at, ''), COALESCE(acknowledged_by, ''), expires_at,
       COALESCE(label, ''), COALESCE(last_at, ''), reports, COALESCE(steps_json, ''),
       COALESCE(assistant_json, ''), COALESCE(updated_at, ''),
       COALESCE(recognised_json, ''), known, plate, COALESCE(conversation_json, '')`

const eventSelect = `
SELECT ` + eventRowColumns + `
FROM events
`

func scanEvent(row rowScanner) (*Event, error) {
	var e Event
	var occurredAt, receivedAt, ackAt, expiresAt, lastAt, updatedAt string
	if err := row.Scan(
		&e.ID, &e.CameraID, &e.TypeID, &e.Source, &occurredAt, &receivedAt,
		&e.Severity, &e.PayloadJSON, &e.RegionJSON,
		&ackAt, &e.AcknowledgedBy, &expiresAt,
		&e.Label, &lastAt, &e.Reports, &e.StepsJSON, &e.AssistantJSON, &updatedAt,
		&e.RecognisedJSON, &e.Known, &e.Plate, &e.ConversationJSON,
	); err != nil {
		return nil, err
	}
	t, err := ParseTime(occurredAt)
	if err != nil {
		return nil, err
	}
	e.OccurredAt = t
	t, err = ParseTime(receivedAt)
	if err != nil {
		return nil, err
	}
	e.ReceivedAt = t
	if ackAt != "" {
		if t, err := ParseTime(ackAt); err == nil {
			e.AcknowledgedAt = t
		}
	}
	t, err = ParseTime(expiresAt)
	if err != nil {
		return nil, err
	}
	e.ExpiresAt = t
	if lastAt != "" {
		if t, err := ParseTime(lastAt); err == nil {
			e.LastAt = t
		}
	}
	if updatedAt != "" {
		if t, err := ParseTime(updatedAt); err == nil {
			e.UpdatedAt = t
		}
	}
	return &e, nil
}

// AcknowledgeAll marks every unacknowledged event acknowledged,
// optionally scoped to a camera and/or an occurred-at cutoff (Phase A
// B3). Returns the number of rows acknowledged.
func (r *EventsRepo) AcknowledgeAll(ctx context.Context, cameraID string, before time.Time, userID string) (int, error) {
	q := `UPDATE events SET acknowledged_at = ?, acknowledged_by = NULLIF(?, '')
	      WHERE acknowledged_at IS NULL`
	args := []any{Now(), userID}
	if cameraID != "" {
		q += ` AND camera_id = ?`
		args = append(args, cameraID)
	}
	if !before.IsZero() {
		q += ` AND occurred_at <= ?`
		args = append(args, FormatTime(before))
	}
	res, err := r.db.ExecContext(ctx, q, args...)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}

// AlertScore is the triage score from which an event is worth the
// owner's attention. The assistant opens an investigation at the same
// score.
const AlertScore = 70
