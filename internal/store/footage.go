package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// What the recorder notes about recorded footage: what local detection
// saw in each minute (footage_minutes, kept briefly), and one record for
// each recorded segment file summing it up (footage_segments), with a
// search row of its words in footage_fts.

// FootageClass says how much a segment is worth keeping.
type FootageClass string

// The classes of a segment.
const (
	FootageInteresting FootageClass = "interesting"
	FootageMotion      FootageClass = "motion"
	FootageQuiet       FootageClass = "quiet"
	FootageUnknown     FootageClass = "unknown"
)

// Description states (footage_segments.desc_state).
const (
	FootageDescNone    = ""
	FootageDescWanted  = "wanted"
	FootageDescDone    = "done"
	FootageDescFailed  = "failed"
	FootageDescSkipped = "skipped"
)

// FootageMotionEventType is the event type that says only "something
// moved".
const FootageMotionEventType = "motion"

// EventSourceAI is the source of an event the assistant made itself
// (today: what it said through a camera, type "talk").
const EventSourceAI = "ai"

// FootageNeutralEventTypes are the event types that say nothing about
// what the footage shows.
var FootageNeutralEventTypes = []string{"camera_online", "camera_offline"}

// FootageEventInteresting reports whether an event of this type makes footage interesting.
// Every type does, known or not, except motion and the neutral ones.
func FootageEventInteresting(typeID string) bool {
	if typeID == FootageMotionEventType {
		return false
	}
	for _, n := range FootageNeutralEventTypes {
		if typeID == n {
			return false
		}
	}
	return true
}

// ErrFootageNotFound is returned when a segment has no record.
var ErrFootageNotFound = errors.New("no footage record")

// ErrFootageBadCursor is returned by Search for a cursor it did not
// hand out.
var ErrFootageBadCursor = errors.New("the footage search cursor cannot be read")

// The most events EventsIn returns.
const footageEventsLimit = 5000

// footageBookmarkEventType is the event a person adds by hand. Its
// time is the moment the person chose, never a camera's clock.
const footageBookmarkEventType = "bookmark"

// footageEventInSpan is the SQL test for "this row of events belongs
// to the span". Segment spans are on the recorder's clock, but
// occurred_at may be the camera's own clock, which can be wrong. So an
// event belongs when either occurred_at or received_at (always the
// recorder's clock) falls in the span. A bookmark is matched by
// occurred_at only: the moment was chosen by a person, and when it was
// saved says nothing about the footage.
//
// One event may stand for several reports over a stretch of time
// (received_at to last_at, both the recorder's clock). Such an event
// also belongs to every span that stretch touches: it began before the
// span ended and its latest report came at or after the span began.
//
// The stretch can begin before received_at. A report by local detection
// is about a picture taken a moment before the report was stored, and
// when it joins an event its own time is kept in first_at if that is
// earlier. Without it, a car seen just before a segment's end whose
// event was received just after would leave that segment without the
// event. lastOp is "<" or "<=". The test takes the arguments of
// footageEventSpanArgs.
func footageEventInSpan(lastOp string) string {
	return `((occurred_at >= ? AND occurred_at ` + lastOp + ` ?)
		OR (type_id <> ? AND received_at >= ? AND received_at ` + lastOp + ` ?)
		OR (last_at IS NOT NULL AND type_id <> ? AND COALESCE(first_at, received_at) ` + lastOp + ` ? AND last_at >= ?))`
}

func footageEventSpanArgs(from, to time.Time) []any {
	f, t := FormatTime(from), FormatTime(to)
	return []any{f, t, footageBookmarkEventType, f, t, footageBookmarkEventType, t, f}
}

// The most words of a search that are used.
const footageMatchWords = 8

// FootageMinuteObject is the moving objects of one label seen in a
// minute.
type FootageMinuteObject struct {
	Kind string   `json:"kind"`
	IDs  []string `json:"ids"`
}

// FootageMinute is a row of footage_minutes.
type FootageMinute struct {
	CameraID      string
	Minute        int64 // unix seconds / 60
	Samples       int
	MotionSamples int
	Objects       map[string]FootageMinuteObject // by label; moving objects only
	PeakAt        time.Time                      // zero: nothing moved
}

// FootageCount is how many of one thing a segment has.
type FootageCount struct {
	Label string `json:"label"`          // an object label ("person", "truck") or an event type id
	Kind  string `json:"kind,omitempty"` // objects only: person | vehicle | animal | object
	Count int    `json:"count"`
}

// FootageMoment is a time inside a segment worth looking at.
type FootageMoment struct {
	At   time.Time `json:"at"`
	What string    `json:"what"` // an event type id, an object kind, or "motion"
}

// FootageEvent is what the footage records need of a row of events.
type FootageEvent struct {
	TypeID     string
	Source     string // what made the event; "" when not known
	OccurredAt time.Time
}

// FootageSegment is a row of footage_segments.
type FootageSegment struct {
	ID            int64
	CameraID      string
	Path          string
	StartedAt     time.Time
	EndedAt       time.Time
	Final         bool
	WatchedPct    int
	MotionPct     int
	ActiveMinutes int
	Objects       []FootageCount  // by label, most first
	Events        []FootageCount  // Label is the event type id, most first; neutral types left out
	Kinds         []string        // sorted, no duplicates
	Moments       []FootageMoment // in time order
	Class         FootageClass
	Description   string
	DescState     string
	DescAttempts  int
	DescModel     string
	DescribedAt   time.Time
	UpdatedAt     time.Time
}

// FootageRepo reads and writes the footage tables.
type FootageRepo struct{ db *sql.DB }

// ---- minutes ----

// UpsertMinutes writes rows in one transaction. A row that exists is never lowered:
// samples and motion_samples become the larger of old and new, objects_json the longer
// text of the two, peak_at the old one when it is set.
func (r *FootageRepo) UpsertMinutes(ctx context.Context, rows []FootageMinute) error {
	if len(rows) == 0 {
		return nil
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO footage_minutes (camera_id, minute, samples, motion_samples, objects_json, peak_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(camera_id, minute) DO UPDATE SET
			samples        = max(samples, excluded.samples),
			motion_samples = max(motion_samples, excluded.motion_samples),
			objects_json   = CASE WHEN length(excluded.objects_json) > length(objects_json)
			                      THEN excluded.objects_json ELSE objects_json END,
			peak_at        = COALESCE(peak_at, excluded.peak_at)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for i := range rows {
		m := &rows[i]
		objects := make(map[string]FootageMinuteObject, len(m.Objects))
		for label, o := range m.Objects {
			if o.IDs == nil {
				o.IDs = []string{}
			}
			objects[label] = o
		}
		raw, err := json.Marshal(objects)
		if err != nil {
			return fmt.Errorf("footage minute objects: %w", err)
		}
		var peak any
		if !m.PeakAt.IsZero() {
			peak = FormatTime(m.PeakAt)
		}
		if _, err := stmt.ExecContext(ctx, m.CameraID, m.Minute, m.Samples, m.MotionSamples, string(raw), peak); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Minutes returns a camera's rows with from <= minute < to, oldest first.
func (r *FootageRepo) Minutes(ctx context.Context, cameraID string, from, to int64) ([]FootageMinute, error) {
	rows, err := r.db.QueryContext(ctx, `
		SELECT camera_id, minute, samples, motion_samples, objects_json, peak_at
		FROM footage_minutes
		WHERE camera_id = ? AND minute >= ? AND minute < ?
		ORDER BY minute`, cameraID, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FootageMinute
	for rows.Next() {
		var (
			m       FootageMinute
			objects string
			peak    sql.NullString
		)
		if err := rows.Scan(&m.CameraID, &m.Minute, &m.Samples, &m.MotionSamples, &objects, &peak); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(objects), &m.Objects); err != nil {
			return nil, fmt.Errorf("footage minute %d of camera %s: objects: %w", m.Minute, m.CameraID, err)
		}
		if err := scanTime(peak, &m.PeakAt); err != nil {
			return nil, fmt.Errorf("footage minute %d of camera %s: peak: %w", m.Minute, m.CameraID, err)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// DeleteMinutesBefore removes the rows of every camera older than
// minute and returns how many.
func (r *FootageRepo) DeleteMinutesBefore(ctx context.Context, minute int64) (int, error) {
	res, err := r.db.ExecContext(ctx, `DELETE FROM footage_minutes WHERE minute < ?`, minute)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}

// ---- the events table, read only ----

// EventsIn returns a camera's events in [from, to), oldest first, at most 5000. An event
// is in the span when its occurred_at is, when the recorder received it then, or when it
// began earlier and a later report of it came in or after the span (see
// footageEventInSpan). The time returned is always inside the span: occurred_at when that
// is in it, else the time it was received when that is, else the time of the earliest
// picture a joined report was about (first_at) when that is, else the span's start (the
// event began earlier and was still going). Source is what made the event.
func (r *FootageRepo) EventsIn(ctx context.Context, cameraID string, from, to time.Time) ([]FootageEvent, error) {
	f, t := FormatTime(from), FormatTime(to)
	args := []any{f, t, f, t, f, t, f, cameraID}
	args = append(args, footageEventSpanArgs(from, to)...)
	args = append(args, footageEventsLimit)
	rows, err := r.db.QueryContext(ctx, `
		SELECT type_id, source,
		       CASE WHEN occurred_at >= ? AND occurred_at < ? THEN occurred_at
		            WHEN received_at >= ? AND received_at < ? THEN received_at
		            WHEN first_at >= ? AND first_at < ? THEN first_at
		            ELSE ? END AS at
		FROM events
		WHERE camera_id = ? AND `+footageEventInSpan("<")+`
		ORDER BY at, id LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FootageEvent
	for rows.Next() {
		var (
			e  FootageEvent
			at string
		)
		if err := rows.Scan(&e.TypeID, &e.Source, &at); err != nil {
			return nil, err
		}
		if e.OccurredAt, err = ParseTime(at); err != nil {
			return nil, fmt.Errorf("event time %q: %w", at, err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// footageDullEventTypes are the event types that do not make footage
// interesting, as SQL arguments.
func footageDullEventTypes() []any {
	out := []any{FootageMotionEventType}
	for _, t := range FootageNeutralEventTypes {
		out = append(out, t)
	}
	return out
}

// CountInterestingEvents counts the events in [from, to] whose type is interesting
// (section 2). An event is in the span by either of its times; see footageEventInSpan.
func (r *FootageRepo) CountInterestingEvents(ctx context.Context, cameraID string, from, to time.Time) (int, error) {
	dull := footageDullEventTypes()
	args := []any{cameraID}
	args = append(args, footageEventSpanArgs(from, to)...)
	args = append(args, dull...)
	var n int
	err := r.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM events
		WHERE camera_id = ? AND `+footageEventInSpan("<=")+`
		  AND type_id NOT IN (`+placeholders(len(dull))+`)`, args...).Scan(&n)
	return n, err
}

// CountElevatedEvents counts the events in [from, to] that are more than
// motion and were not made by the assistant: the SQL form of
// elevate.Event. An event is in the span by the same test as
// CountInterestingEvents.
func (r *FootageRepo) CountElevatedEvents(ctx context.Context, cameraID string, from, to time.Time) (int, error) {
	dull := footageDullEventTypes()
	args := []any{cameraID}
	args = append(args, footageEventSpanArgs(from, to)...)
	args = append(args, dull...)
	args = append(args, EventSourceAI)
	var n int
	err := r.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM events
		WHERE camera_id = ? AND `+footageEventInSpan("<=")+`
		  AND type_id NOT IN (`+placeholders(len(dull))+`)
		  AND source <> ?`, args...).Scan(&n)
	return n, err
}

// ---- segment records ----

const footageSegmentColumns = `id, camera_id, path, started_at, ended_at, final, watched_pct, motion_pct,
	active_minutes, objects_json, events_json, kinds, moments_json, class, description,
	desc_state, desc_attempts, desc_model, described_at, updated_at`

// scanFootageSegment reads one row. A JSON column that cannot be parsed
// is an error when strict; otherwise the field is left empty.
func scanFootageSegment(row rowScanner, strict bool) (*FootageSegment, error) {
	var (
		s                        FootageSegment
		started, ended, updated  string
		objects, events, moments string
		kinds, class             string
		final                    int
		described                sql.NullString
	)
	if err := row.Scan(&s.ID, &s.CameraID, &s.Path, &started, &ended, &final, &s.WatchedPct, &s.MotionPct,
		&s.ActiveMinutes, &objects, &events, &kinds, &moments, &class, &s.Description,
		&s.DescState, &s.DescAttempts, &s.DescModel, &described, &updated); err != nil {
		return nil, err
	}
	var err error
	if s.StartedAt, err = ParseTime(started); err != nil {
		return nil, fmt.Errorf("footage record %d: started_at: %w", s.ID, err)
	}
	if s.EndedAt, err = ParseTime(ended); err != nil {
		return nil, fmt.Errorf("footage record %d: ended_at: %w", s.ID, err)
	}
	if s.UpdatedAt, err = ParseTime(updated); err != nil {
		return nil, fmt.Errorf("footage record %d: updated_at: %w", s.ID, err)
	}
	if err := scanTime(described, &s.DescribedAt); err != nil {
		return nil, fmt.Errorf("footage record %d: described_at: %w", s.ID, err)
	}
	s.Final = final != 0
	s.Class = FootageClass(class)
	s.Kinds = strings.Fields(kinds)
	if err := json.Unmarshal([]byte(objects), &s.Objects); err != nil {
		if strict {
			return nil, fmt.Errorf("footage record %d: objects: %w", s.ID, err)
		}
		s.Objects = nil
	}
	if err := json.Unmarshal([]byte(events), &s.Events); err != nil {
		if strict {
			return nil, fmt.Errorf("footage record %d: events: %w", s.ID, err)
		}
		s.Events = nil
	}
	if err := json.Unmarshal([]byte(moments), &s.Moments); err != nil {
		if strict {
			return nil, fmt.Errorf("footage record %d: moments: %w", s.ID, err)
		}
		s.Moments = nil
	}
	return &s, nil
}

// footageJSONOK reports whether the three JSON columns of a row parse.
func footageJSONOK(objects, events, moments string) bool {
	var (
		c []FootageCount
		m []FootageMoment
	)
	return json.Unmarshal([]byte(objects), &c) == nil &&
		json.Unmarshal([]byte(events), &c) == nil &&
		json.Unmarshal([]byte(moments), &m) == nil
}

// footageKinds returns kinds sorted and without duplicates. A kind
// that is empty or has white space in it cannot be stored in the kinds
// column (it is a list of words) and is left out.
func footageKinds(kinds []string) []string {
	seen := make(map[string]bool, len(kinds))
	out := make([]string, 0, len(kinds))
	for _, k := range kinds {
		if k == "" || strings.IndexFunc(k, unicode.IsSpace) >= 0 || seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// footageKindsColumn is the stored form: a space before and after each
// kind, and one space alone when there is none.
func footageKindsColumn(kinds []string) string {
	if len(kinds) == 0 {
		return " "
	}
	return " " + strings.Join(kinds, " ") + " "
}

// footageSeen is the "seen" text of a record's search row: its object
// labels and kinds, with "_" as a space so "line_cross" is found by
// "line cross".
func footageSeen(objects []FootageCount, kinds []string) string {
	words := make([]string, 0, len(objects)+len(kinds))
	for _, o := range objects {
		if o.Label != "" {
			words = append(words, o.Label)
		}
	}
	words = append(words, kinds...)
	return strings.ReplaceAll(strings.Join(words, " "), "_", " ")
}

// rewriteFootageSearchRow replaces the search row of record id.
func rewriteFootageSearchRow(ctx context.Context, tx *sql.Tx, id int64, description, seen string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM footage_fts WHERE rowid = ?`, id); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO footage_fts (rowid, description, seen) VALUES (?, ?, ?)`,
		id, description, seen)
	return err
}

// Indexed returns every record path of a camera and whether the record is final.
func (r *FootageRepo) Indexed(ctx context.Context, cameraID string) (map[string]bool, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT path, final FROM footage_segments WHERE camera_id = ?`, cameraID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var (
			path  string
			final int
		)
		if err := rows.Scan(&path, &final); err != nil {
			return nil, err
		}
		out[path] = final != 0
	}
	return out, rows.Err()
}

// Upsert writes the computed fields of seg under its Path (ID, description fields and
// UpdatedAt of seg are ignored) and rewrites the record's search row, in one transaction.
// A record that is already final is left exactly as it is. wantDescription sets
// desc_state to "wanted" when it is "" and never otherwise.
func (r *FootageRepo) Upsert(ctx context.Context, seg *FootageSegment, wantDescription bool) error {
	if seg == nil || seg.Path == "" {
		return errors.New("a footage record needs a path")
	}
	objects := seg.Objects
	if objects == nil {
		objects = []FootageCount{}
	}
	events := seg.Events
	if events == nil {
		events = []FootageCount{}
	}
	moments := seg.Moments
	if moments == nil {
		moments = []FootageMoment{}
	}
	objectsJSON, err := json.Marshal(objects)
	if err != nil {
		return fmt.Errorf("footage objects: %w", err)
	}
	eventsJSON, err := json.Marshal(events)
	if err != nil {
		return fmt.Errorf("footage events: %w", err)
	}
	momentsJSON, err := json.Marshal(moments)
	if err != nil {
		return fmt.Errorf("footage moments: %w", err)
	}
	kinds := footageKinds(seg.Kinds)
	class := seg.Class
	if class == "" {
		class = FootageUnknown
	}
	final := 0
	if seg.Final {
		final = 1
	}

	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck

	var (
		id          int64
		wasFinal    int
		description string
	)
	err = tx.QueryRowContext(ctx, `SELECT id, final, description FROM footage_segments WHERE path = ?`, seg.Path).
		Scan(&id, &wasFinal, &description)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		state := FootageDescNone
		if wantDescription {
			state = FootageDescWanted
		}
		res, err := tx.ExecContext(ctx, `
			INSERT INTO footage_segments (camera_id, path, started_at, ended_at, final, watched_pct, motion_pct,
				active_minutes, objects_json, events_json, kinds, moments_json, class, desc_state, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			seg.CameraID, seg.Path, FormatTime(seg.StartedAt), FormatTime(seg.EndedAt), final,
			seg.WatchedPct, seg.MotionPct, seg.ActiveMinutes, string(objectsJSON), string(eventsJSON),
			footageKindsColumn(kinds), string(momentsJSON), string(class), state, Now())
		if err != nil {
			return err
		}
		if id, err = res.LastInsertId(); err != nil {
			return err
		}
	case err != nil:
		return err
	case wasFinal != 0:
		return nil
	default:
		q := `UPDATE footage_segments SET camera_id = ?, started_at = ?, ended_at = ?, final = ?,
				watched_pct = ?, motion_pct = ?, active_minutes = ?, objects_json = ?, events_json = ?,
				kinds = ?, moments_json = ?, class = ?, updated_at = ?`
		if wantDescription {
			q += `, desc_state = CASE WHEN desc_state = '' THEN 'wanted' ELSE desc_state END`
		}
		if _, err := tx.ExecContext(ctx, q+` WHERE id = ?`,
			seg.CameraID, FormatTime(seg.StartedAt), FormatTime(seg.EndedAt), final,
			seg.WatchedPct, seg.MotionPct, seg.ActiveMinutes, string(objectsJSON), string(eventsJSON),
			footageKindsColumn(kinds), string(momentsJSON), string(class), Now(), id); err != nil {
			return err
		}
	}
	if err := rewriteFootageSearchRow(ctx, tx, id, description, footageSeen(objects, kinds)); err != nil {
		return err
	}
	return tx.Commit()
}

// GetByPath returns the record of a segment file, or ErrFootageNotFound.
func (r *FootageRepo) GetByPath(ctx context.Context, path string) (*FootageSegment, error) {
	s, err := scanFootageSegment(r.db.QueryRowContext(ctx,
		`SELECT `+footageSegmentColumns+` FROM footage_segments WHERE path = ?`, path), true)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrFootageNotFound
	}
	return s, err
}

// Removable returns a camera's final records of class quiet or motion, by path.
// A record that cannot be read is left out: its segment is kept as if
// it had no record.
func (r *FootageRepo) Removable(ctx context.Context, cameraID string) (map[string]*FootageSegment, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT `+footageSegmentColumns+` FROM footage_segments
		WHERE camera_id = ? AND final = 1 AND class IN (?, ?)`,
		cameraID, string(FootageQuiet), string(FootageMotion))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]*FootageSegment{}
	for rows.Next() {
		s, err := scanFootageSegment(rows, true)
		if err != nil {
			continue
		}
		out[s.Path] = s
	}
	return out, rows.Err()
}

// Ranks returns, for final records that ended at or before endedBefore, 0 for quiet and
// 1 for motion, by path. Other records are not in the map, and neither
// is a record that cannot be read.
//
// A record is also left out when the events table now has an
// interesting event in its span (the test CountInterestingEvents
// makes): a bookmark or another event added after the record was made
// does not change the record's class, and such footage must not be
// the first to go when the disk is full.
func (r *FootageRepo) Ranks(ctx context.Context, endedBefore time.Time) (map[string]int, error) {
	dull := footageDullEventTypes()
	args := []any{
		string(FootageQuiet), string(FootageMotion), FormatTime(endedBefore),
		footageBookmarkEventType, footageBookmarkEventType,
	}
	args = append(args, dull...)
	rows, err := r.db.QueryContext(ctx, `
		SELECT path, class, started_at, objects_json, events_json, moments_json FROM footage_segments AS s
		WHERE final = 1 AND class IN (?, ?) AND ended_at <= ?
		  AND NOT EXISTS (
			SELECT 1 FROM events AS e
			WHERE e.camera_id = s.camera_id
			  AND ((e.occurred_at >= s.started_at AND e.occurred_at <= s.ended_at)
			    OR (e.type_id <> ? AND e.received_at >= s.started_at AND e.received_at <= s.ended_at)
			    OR (e.last_at IS NOT NULL AND e.type_id <> ? AND COALESCE(e.first_at, e.received_at) <= s.ended_at AND e.last_at >= s.started_at))
			  AND e.type_id NOT IN (`+placeholders(len(dull))+`))`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var path, class, started, objects, events, moments string
		if err := rows.Scan(&path, &class, &started, &objects, &events, &moments); err != nil {
			return nil, err
		}
		if _, err := ParseTime(started); err != nil || !footageJSONOK(objects, events, moments) {
			continue
		}
		switch FootageClass(class) {
		case FootageQuiet:
			out[path] = 0
		case FootageMotion:
			out[path] = 1
		}
	}
	return out, rows.Err()
}

// MarkInteresting sets a record's class to interesting. No record is not an error.
func (r *FootageRepo) MarkInteresting(ctx context.Context, path string) error {
	_, err := r.db.ExecContext(ctx, `UPDATE footage_segments SET class = ?, updated_at = ? WHERE path = ?`,
		string(FootageInteresting), Now(), path)
	return err
}

// DeleteByPath removes a record and its search row. No record is not an error.
func (r *FootageRepo) DeleteByPath(ctx context.Context, path string) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM footage_fts WHERE rowid IN (SELECT id FROM footage_segments WHERE path = ?)`, path); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM footage_segments WHERE path = ?`, path); err != nil {
		return err
	}
	return tx.Commit()
}

// DeleteEndedBefore removes records (and search rows) that ended before t.
func (r *FootageRepo) DeleteEndedBefore(ctx context.Context, t time.Time) (int, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback() //nolint:errcheck
	before := FormatTime(t)
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM footage_fts WHERE rowid IN (SELECT id FROM footage_segments WHERE ended_at < ?)`, before); err != nil {
		return 0, err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM footage_segments WHERE ended_at < ?`, before)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	return int(n), tx.Commit()
}

// ---- descriptions ----

// NextWanted returns the record to describe next: desc_state "wanted" and final, fewest
// attempts first, then oldest. nil, nil when there is none. A JSON
// column that cannot be parsed comes back empty, so one bad row cannot
// hold up every description behind it.
func (r *FootageRepo) NextWanted(ctx context.Context) (*FootageSegment, error) {
	s, err := scanFootageSegment(r.db.QueryRowContext(ctx, `SELECT `+footageSegmentColumns+`
		FROM footage_segments WHERE desc_state = 'wanted' AND final = 1
		ORDER BY desc_attempts, started_at, id LIMIT 1`), false)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return s, err
}

// TrimWanted keeps the newest keep "wanted" records (by started_at) and marks the older
// ones "skipped". It returns how many it marked.
func (r *FootageRepo) TrimWanted(ctx context.Context, keep int) (int, error) {
	if keep < 0 {
		keep = 0
	}
	res, err := r.db.ExecContext(ctx, `
		UPDATE footage_segments SET desc_state = 'skipped', updated_at = ?
		WHERE desc_state = 'wanted' AND id NOT IN (
			SELECT id FROM footage_segments WHERE desc_state = 'wanted'
			ORDER BY started_at DESC, id DESC LIMIT ?)`, Now(), keep)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}

// SetDescription stores the text (may be empty: the model saw nothing), sets the state to
// "done" and rewrites the search row, in one transaction.
func (r *FootageRepo) SetDescription(ctx context.Context, id int64, text, model string, at time.Time) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	var objectsJSON, kinds string
	err = tx.QueryRowContext(ctx, `SELECT objects_json, kinds FROM footage_segments WHERE id = ?`, id).
		Scan(&objectsJSON, &kinds)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrFootageNotFound
	}
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE footage_segments SET description = ?, desc_state = 'done', desc_model = ?,
			described_at = ?, updated_at = ? WHERE id = ?`,
		text, model, FormatTime(at), Now(), id); err != nil {
		return err
	}
	// Labels that cannot be read are left out of the search row; the
	// kinds and the description are still found.
	var objects []FootageCount
	if json.Unmarshal([]byte(objectsJSON), &objects) != nil {
		objects = nil
	}
	if err := rewriteFootageSearchRow(ctx, tx, id, text, footageSeen(objects, strings.Fields(kinds))); err != nil {
		return err
	}
	return tx.Commit()
}

// DescriptionFailed adds one to desc_attempts and, when that reaches maxAttempts, sets the
// state to "failed". It reports whether it did.
func (r *FootageRepo) DescriptionFailed(ctx context.Context, id int64, maxAttempts int) (bool, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback() //nolint:errcheck
	var attempts int
	err = tx.QueryRowContext(ctx, `
		UPDATE footage_segments SET desc_attempts = desc_attempts + 1, updated_at = ?
		WHERE id = ? RETURNING desc_attempts`, Now(), id).Scan(&attempts)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrFootageNotFound
	}
	if err != nil {
		return false, err
	}
	failed := attempts >= maxAttempts
	if failed {
		if _, err := tx.ExecContext(ctx, `UPDATE footage_segments SET desc_state = 'failed' WHERE id = ?`, id); err != nil {
			return false, err
		}
	}
	return failed, tx.Commit()
}

// SetDescState sets the state ("skipped" or "failed").
func (r *FootageRepo) SetDescState(ctx context.Context, id int64, state string) error {
	if state != FootageDescSkipped && state != FootageDescFailed {
		return fmt.Errorf("a description state can be set to %q or %q, not %q",
			FootageDescSkipped, FootageDescFailed, state)
	}
	res, err := r.db.ExecContext(ctx, `UPDATE footage_segments SET desc_state = ?, updated_at = ? WHERE id = ?`,
		state, Now(), id)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrFootageNotFound
	}
	return nil
}

// ---- search ----

// FootageQuery says which records Search returns.
type FootageQuery struct {
	CameraIDs []string  // empty: every camera
	From, To  time.Time // zero: open. A record matches when it overlaps: ended_at > From and started_at < To
	Kinds     []string  // any of these is in the record's kinds; empty: any
	MinMotion int       // motion_pct >= this; 0: any
	Words     string    // free text; see FootageMatchExpr
	Limit     int       // 1..100; other values mean 30
	Cursor    string    // from a previous page
}

// Search returns records that had activity (kinds <> ' ' OR description <> ”), newest
// first (started_at DESC, id DESC), and the cursor of the next page ("" on the last).
// A cursor it cannot read is an error. A JSON column that cannot be
// parsed comes back empty.
func (r *FootageRepo) Search(ctx context.Context, q FootageQuery) ([]*FootageSegment, string, error) {
	limit := q.Limit
	if limit < 1 || limit > 100 {
		limit = 30
	}
	var (
		sb   strings.Builder
		args []any
	)
	sb.WriteString(`SELECT ` + footageSegmentColumns + ` FROM footage_segments
		WHERE (kinds <> ' ' OR description <> '')`)
	// Each list goes in as one JSON argument, so the size of the
	// statement does not grow with what the caller sends.
	if len(q.CameraIDs) > 0 {
		list, err := json.Marshal(q.CameraIDs)
		if err != nil {
			return nil, "", err
		}
		sb.WriteString(` AND camera_id IN (SELECT value FROM json_each(?))`)
		args = append(args, string(list))
	}
	if !q.From.IsZero() {
		sb.WriteString(` AND ended_at > ?`)
		args = append(args, FormatTime(q.From))
	}
	if !q.To.IsZero() {
		sb.WriteString(` AND started_at < ?`)
		args = append(args, FormatTime(q.To))
	}
	if len(q.Kinds) > 0 {
		list, err := json.Marshal(q.Kinds)
		if err != nil {
			return nil, "", err
		}
		// instr and not LIKE: "_" is a wildcard in LIKE.
		sb.WriteString(` AND EXISTS (SELECT 1 FROM json_each(?) WHERE instr(kinds, ' ' || value || ' ') > 0)`)
		args = append(args, string(list))
	}
	if q.MinMotion > 0 {
		sb.WriteString(` AND motion_pct >= ?`)
		args = append(args, q.MinMotion)
	}
	if expr := FootageMatchExpr(q.Words); expr != "" {
		sb.WriteString(` AND id IN (SELECT rowid FROM footage_fts WHERE footage_fts MATCH ?)`)
		args = append(args, expr)
	}
	if q.Cursor != "" {
		at, id, err := parseFootageCursor(q.Cursor)
		if err != nil {
			return nil, "", err
		}
		sb.WriteString(` AND (started_at < ? OR (started_at = ? AND id < ?))`)
		args = append(args, at, at, id)
	}
	sb.WriteString(` ORDER BY started_at DESC, id DESC LIMIT ?`)
	args = append(args, limit+1)

	rows, err := r.db.QueryContext(ctx, sb.String(), args...)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	out := make([]*FootageSegment, 0, limit)
	for rows.Next() {
		s, err := scanFootageSegment(rows, false)
		if err != nil {
			return nil, "", err
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	next := ""
	if len(out) > limit {
		out = out[:limit]
		last := out[limit-1]
		next = FormatTime(last.StartedAt) + "|" + strconv.FormatInt(last.ID, 10)
	}
	return out, next, nil
}

// parseFootageCursor reads "started_at|id" and returns the time in the
// stored form.
func parseFootageCursor(cursor string) (string, int64, error) {
	i := strings.LastIndexByte(cursor, '|')
	if i < 0 {
		return "", 0, ErrFootageBadCursor
	}
	at, err := ParseTime(cursor[:i])
	if err != nil {
		return "", 0, ErrFootageBadCursor
	}
	id, err := strconv.ParseInt(cursor[i+1:], 10, 64)
	if err != nil || id < 0 {
		return "", 0, ErrFootageBadCursor
	}
	return FormatTime(at), id, nil
}

// FootageMatchExpr turns what a person typed into an FTS5 MATCH expression: the text is
// cut into runs of letters and digits; at most the first 8 are used, each in double
// quotes, joined by spaces (all must match), and the last gets a * so a word being typed
// matches. "" when there is no word. The user's text never reaches MATCH in any other
// form. The case is left as typed: the index's tokenizer folds the case of a quoted
// word the same way it folded the stored text, and Go's newer Unicode tables would
// lower-case some scripts that the tokenizer does not.
func FootageMatchExpr(words string) string {
	runs := strings.FieldsFunc(words, func(c rune) bool {
		return !unicode.IsLetter(c) && !unicode.IsDigit(c)
	})
	if len(runs) == 0 {
		return ""
	}
	if len(runs) > footageMatchWords {
		runs = runs[:footageMatchWords]
	}
	var sb strings.Builder
	for i, w := range runs {
		if i > 0 {
			sb.WriteByte(' ')
		}
		sb.WriteByte('"')
		sb.WriteString(w)
		sb.WriteByte('"')
	}
	sb.WriteByte('*')
	return sb.String()
}
