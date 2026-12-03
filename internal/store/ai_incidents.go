package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// Incident kinds and states as stored.
const (
	AIIncidentKindEvents = "events"
	AIIncidentKindAudit  = "audit"

	AIIncidentPending       = "pending"
	AIIncidentTriaged       = "triaged"
	AIIncidentInvestigating = "investigating"
	AIIncidentCaseOpened    = "case_opened"
	AIIncidentFailed        = "failed"
)

// ErrAIIncidentNotFound is returned when no incident has the id.
var ErrAIIncidentNotFound = errors.New("incident not found")

// AIIncident is a row of ai_incidents: camera events close together in
// time, or one audit anomaly, with what triage made of it. A nil Score
// means triage has not run. AnomalyJSON is JSON the API owns.
type AIIncident struct {
	ID          string
	Kind        string
	State       string
	StartedAt   time.Time
	EndedAt     time.Time
	CameraIDs   []string
	EventIDs    []string
	EventKinds  []string
	AnomalyJSON string
	// DedupeKey, when set, is unique: the same anomaly cannot enter
	// twice.
	DedupeKey   string
	Score       *int
	Category    string
	Reason      string
	TriageModel string
	Outcome     string
	CaseID      string
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// AIIncidentsRepo stores the incidents auto investigations looked at.
type AIIncidentsRepo struct {
	db *sql.DB
}

const aiIncidentCols = `id, kind, state, started_at, ended_at, camera_ids_json, event_ids_json, event_kinds_json, anomaly_json, dedupe_key, score, category, reason, triage_model, outcome, case_id, created_at, updated_at`

func encodeStrings(list []string) string {
	if list == nil {
		list = []string{}
	}
	b, _ := json.Marshal(list)
	return string(b)
}

func decodeStrings(s string) []string {
	out := []string{}
	if s != "" {
		_ = json.Unmarshal([]byte(s), &out)
	}
	return out
}

func scanAIIncident(row rowScanner) (*AIIncident, error) {
	var in AIIncident
	var started, ended, created, updated sql.NullString
	var cams, events, kinds string
	var score sql.NullInt64
	if err := row.Scan(&in.ID, &in.Kind, &in.State, &started, &ended, &cams, &events, &kinds,
		&in.AnomalyJSON, &in.DedupeKey, &score, &in.Category, &in.Reason, &in.TriageModel,
		&in.Outcome, &in.CaseID, &created, &updated); err != nil {
		return nil, err
	}
	for _, p := range []struct {
		s    sql.NullString
		into *time.Time
	}{{started, &in.StartedAt}, {ended, &in.EndedAt}, {created, &in.CreatedAt}, {updated, &in.UpdatedAt}} {
		if err := scanTime(p.s, p.into); err != nil {
			return nil, err
		}
	}
	in.CameraIDs, in.EventIDs, in.EventKinds = decodeStrings(cams), decodeStrings(events), decodeStrings(kinds)
	if score.Valid {
		v := int(score.Int64)
		in.Score = &v
	}
	return &in, nil
}

func (r *AIIncidentsRepo) query(ctx context.Context, q string, args ...any) ([]*AIIncident, error) {
	rows, err := r.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*AIIncident
	for rows.Next() {
		in, err := scanAIIncident(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, in)
	}
	return out, rows.Err()
}

func (r *AIIncidentsRepo) insert(ctx context.Context, in *AIIncident, ignoreDuplicate bool) (bool, error) {
	now := time.Now().UTC()
	if in.CreatedAt.IsZero() {
		in.CreatedAt = now
	}
	in.UpdatedAt = in.CreatedAt
	if in.State == "" {
		in.State = AIIncidentPending
	}
	if in.Kind == "" {
		in.Kind = AIIncidentKindEvents
	}
	q := `INSERT INTO ai_incidents (` + aiIncidentCols + `)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
	if ignoreDuplicate {
		// Names the dedupe index, so only "this anomaly is already
		// here" is passed over; a clashing id is still an error.
		q += ` ON CONFLICT(dedupe_key) WHERE dedupe_key <> '' DO NOTHING`
	}
	var score any
	if in.Score != nil {
		score = *in.Score
	}
	res, err := r.db.ExecContext(ctx, q,
		in.ID, in.Kind, in.State, FormatTime(in.StartedAt), FormatTime(in.EndedAt),
		encodeStrings(in.CameraIDs), encodeStrings(in.EventIDs), encodeStrings(in.EventKinds),
		in.AnomalyJSON, in.DedupeKey, score, in.Category, in.Reason, in.TriageModel,
		in.Outcome, in.CaseID, FormatTime(in.CreatedAt), FormatTime(in.UpdatedAt))
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// Insert adds an incident. CreatedAt defaults to now, State to pending
// and Kind to events. A dedupe key that is already stored is an error;
// use InsertIfNew where that is expected.
func (r *AIIncidentsRepo) Insert(ctx context.Context, in *AIIncident) error {
	_, err := r.insert(ctx, in, false)
	return err
}

// InsertIfNew adds an incident unless one with the same dedupe key is
// already stored, and reports whether it was added. The audit check
// runs over overlapping stretches of the log, so it meets the same
// anomaly more than once; only the first becomes an incident.
func (r *AIIncidentsRepo) InsertIfNew(ctx context.Context, in *AIIncident) (bool, error) {
	return r.insert(ctx, in, in.DedupeKey != "")
}

// Get returns one incident.
func (r *AIIncidentsRepo) Get(ctx context.Context, id string) (*AIIncident, error) {
	in, err := scanAIIncident(r.db.QueryRowContext(ctx,
		`SELECT `+aiIncidentCols+` FROM ai_incidents WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrAIIncidentNotFound
	}
	return in, err
}

// GetByDedupeKey returns the incident with the dedupe key, or nil when
// there is none.
func (r *AIIncidentsRepo) GetByDedupeKey(ctx context.Context, key string) (*AIIncident, error) {
	if key == "" {
		return nil, nil
	}
	in, err := scanAIIncident(r.db.QueryRowContext(ctx,
		`SELECT `+aiIncidentCols+` FROM ai_incidents WHERE dedupe_key = ?`, key))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return in, err
}

func (r *AIIncidentsRepo) mustAffect(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrAIIncidentNotFound
	}
	return nil
}

// SetTriage stores what the triage model said about an incident. The
// state is left alone: what follows from the score is decided next and
// written with SetState.
func (r *AIIncidentsRepo) SetTriage(ctx context.Context, id string, score int, category, reason, model string) error {
	return r.mustAffect(r.db.ExecContext(ctx, `
		UPDATE ai_incidents SET score = ?, category = ?, reason = ?, triage_model = ?, updated_at = ? WHERE id = ?`,
		score, category, reason, model, Now(), id))
}

// SetState moves an incident on and says in one sentence what happened
// (outcome). caseID, when not empty, records the case it opened or
// added to; an empty caseID leaves the stored one.
func (r *AIIncidentsRepo) SetState(ctx context.Context, id, state, outcome, caseID string) error {
	return r.mustAffect(r.db.ExecContext(ctx, `
		UPDATE ai_incidents SET state = ?, outcome = ?,
			case_id = CASE WHEN ? <> '' THEN ? ELSE case_id END, updated_at = ? WHERE id = ?`,
		state, outcome, caseID, caseID, Now(), id))
}

// AIIncidentFilter narrows a list of incidents. A zero field does not
// filter; a zero Limit means no limit.
type AIIncidentFilter struct {
	State string
	// Before keeps incidents created strictly before it.
	Before time.Time
	// NotBefore keeps incidents created at or after it.
	NotBefore time.Time
	Limit     int
}

// List returns incidents newest first.
func (r *AIIncidentsRepo) List(ctx context.Context, f AIIncidentFilter) ([]*AIIncident, error) {
	q := `SELECT ` + aiIncidentCols + ` FROM ai_incidents WHERE 1 = 1`
	var args []any
	if f.State != "" {
		q += ` AND state = ?`
		args = append(args, f.State)
	}
	if !f.Before.IsZero() {
		q += ` AND created_at < ?`
		args = append(args, FormatTime(f.Before))
	}
	if !f.NotBefore.IsZero() {
		q += ` AND created_at >= ?`
		args = append(args, FormatTime(f.NotBefore))
	}
	q += ` ORDER BY created_at DESC, id DESC`
	if f.Limit > 0 {
		q += ` LIMIT ?`
		args = append(args, f.Limit)
	}
	return r.query(ctx, q, args...)
}

// ListByCase returns the incidents that opened or added to a case,
// oldest first.
func (r *AIIncidentsRepo) ListByCase(ctx context.Context, caseID string) ([]*AIIncident, error) {
	if caseID == "" {
		return nil, nil
	}
	return r.query(ctx, `SELECT `+aiIncidentCols+` FROM ai_incidents WHERE case_id = ? ORDER BY created_at, id`, caseID)
}

// CountSince counts the incidents created at or after the given time.
func (r *AIIncidentsRepo) CountSince(ctx context.Context, since time.Time) (int, error) {
	var n int
	err := r.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM ai_incidents WHERE created_at >= ?`, FormatTime(since)).Scan(&n)
	return n, err
}

// ReviewedAutoCase is an automatic case a person has confirmed or
// dismissed, with the triage result that opened it. Triage is shown a
// few as examples of what people here care about.
type ReviewedAutoCase struct {
	CaseID   string
	Title    string
	Review   string // CaseReviewConfirmed or CaseReviewDismissed
	Score    int
	Category string
	// Reason is the triage reason of the case's highest-scoring
	// incident; empty when its incidents have been pruned.
	Reason     string
	ReviewedAt time.Time
}

// RecentReviewed returns the automatic cases a person confirmed or
// dismissed most recently, newest review first. Cases closed because
// nobody looked (expired) say nothing about what people want, so they
// are left out.
func (r *AIIncidentsRepo) RecentReviewed(ctx context.Context, limit int) ([]ReviewedAutoCase, error) {
	rows, err := r.db.QueryContext(ctx, `
		SELECT c.id, c.title, c.review, c.score, c.category, c.reviewed_at,
			COALESCE((SELECT n.reason FROM ai_incidents n WHERE n.case_id = c.id AND n.reason <> ''
				ORDER BY n.score DESC, n.created_at LIMIT 1), '')
		FROM cases c
		WHERE c.origin = ? AND c.review IN (?, ?)
		ORDER BY c.reviewed_at DESC, c.id DESC LIMIT ?`,
		CaseOriginAuto, CaseReviewConfirmed, CaseReviewDismissed, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ReviewedAutoCase
	for rows.Next() {
		var c ReviewedAutoCase
		var reviewed sql.NullString
		if err := rows.Scan(&c.CaseID, &c.Title, &c.Review, &c.Score, &c.Category, &reviewed, &c.Reason); err != nil {
			return nil, err
		}
		if err := scanTime(reviewed, &c.ReviewedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// PruneOlderThan removes incidents created before the given time and
// says how many went.
func (r *AIIncidentsRepo) PruneOlderThan(ctx context.Context, before time.Time) (int64, error) {
	res, err := r.db.ExecContext(ctx, `DELETE FROM ai_incidents WHERE created_at < ?`, FormatTime(before))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// FailUnfinished marks every incident still waiting or being
// investigated as failed, with the outcome given, and says how many.
// It is for startup: the work those states describe stopped with the
// process that was doing it.
func (r *AIIncidentsRepo) FailUnfinished(ctx context.Context, outcome string) (int64, error) {
	res, err := r.db.ExecContext(ctx, `
		UPDATE ai_incidents SET state = ?, outcome = ?, updated_at = ? WHERE state IN (?, ?)`,
		AIIncidentFailed, outcome, Now(), AIIncidentPending, AIIncidentInvestigating)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ReopenFailed puts back in the queue the incidents created at or
// after since that were failed with one of the outcomes given: their
// state becomes pending and the outcome is cleared. The score and the
// case they had stay. It returns them oldest first. It is for a start
// after a stop: an incident the worker did not finish because it was
// stopped is taken up again instead of being lost.
func (r *AIIncidentsRepo) ReopenFailed(ctx context.Context, since time.Time, outcomes ...string) ([]*AIIncident, error) {
	if len(outcomes) == 0 {
		return nil, nil
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback() //nolint:errcheck
	args := []any{AIIncidentFailed, FormatTime(since)}
	for _, o := range outcomes {
		args = append(args, o)
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT `+aiIncidentCols+` FROM ai_incidents
		WHERE state = ? AND created_at >= ? AND outcome IN (?`+strings.Repeat(`, ?`, len(outcomes)-1)+`)
		ORDER BY created_at, id`, args...)
	if err != nil {
		return nil, err
	}
	var out []*AIIncident
	for rows.Next() {
		in, err := scanAIIncident(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, in)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	now := Now()
	for _, in := range out {
		if _, err := tx.ExecContext(ctx,
			`UPDATE ai_incidents SET state = ?, outcome = '', updated_at = ? WHERE id = ?`,
			AIIncidentPending, now, in.ID); err != nil {
			return nil, err
		}
		in.State, in.Outcome = AIIncidentPending, ""
	}
	return out, tx.Commit()
}
