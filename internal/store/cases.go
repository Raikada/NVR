package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Case states and export states as stored.
const (
	CaseStateOpen   = "open"
	CaseStateClosed = "closed"

	CaseExportBuilding = "building"
	CaseExportReady    = "ready"
	CaseExportFailed   = "failed"

	// Who opened a case, and where the review of an automatic one
	// stands. A case a person opened has no review ("").
	CaseOriginUser = "user"
	CaseOriginAuto = "auto"

	CaseReviewNeeded    = "needs_review"
	CaseReviewConfirmed = "confirmed"
	CaseReviewDismissed = "dismissed"
	CaseReviewExpired   = "expired"
)

// CaseInstantWindowPad is how far either side of a single moment a
// case's time window is opened when that moment is all it covers.
const CaseInstantWindowPad = time.Minute

// Errors the case repos return.
var (
	ErrCaseNotFound       = errors.New("investigation not found")
	ErrCaseItemNotFound   = errors.New("item not found in this investigation")
	ErrCaseExportNotFound = errors.New("download not found for this investigation")
	// ErrCaseClosed is returned when something is added to a closed case.
	ErrCaseClosed = errors.New("the investigation is closed")
	// ErrCaseFull is returned when a case already holds the most items
	// it may.
	ErrCaseFull = errors.New("the investigation is full")
	// ErrCaseOrderMismatch is returned when a new order does not name
	// exactly the items of the case.
	ErrCaseOrderMismatch = errors.New("the order must list every item of the investigation exactly once")
)

// Case is a row of cases. The actor columns hold JSON the API owns.
// A zero time means the column is NULL.
type Case struct {
	ID            string
	Title         string
	State         string
	Summary       string
	SummaryByJSON string
	WindowStart   time.Time
	WindowEnd     time.Time
	OpenedByJSON  string
	CreatedAt     time.Time
	UpdatedAt     time.Time
	ClosedAt      time.Time

	// Origin is CaseOriginUser or CaseOriginAuto; empty means user
	// when inserting.
	Origin string
	// Review is "" for a case a person opened, else one of the
	// CaseReview values.
	Review         string
	ReviewedByJSON string
	ReviewedAt     time.Time
	// Score (0 to 100) and Category are the triage result that opened
	// an automatic case.
	Score    int
	Category string
}

// CaseItem is a row of case_items. A zero From or To means NULL.
type CaseItem struct {
	ID           string
	CaseID       string
	Kind         string
	Position     int
	Caption      string
	CameraID     string
	From         time.Time
	To           time.Time
	EverySeconds float64
	CropJSON     string
	BodyJSON     string
	AddedByJSON  string
	CreatedAt    time.Time
}

// CaseMessage is a row of case_messages.
type CaseMessage struct {
	ID        string
	CaseID    string
	Seq       int
	Role      string
	Author    string
	PartsJSON string
	Ended     string
	Error     string
	CreatedAt time.Time
}

// CaseExport is a row of case_exports. A zero ReadyAt means NULL.
type CaseExport struct {
	ID          string
	CaseID      string
	State       string
	Progress    float64
	Stage       string
	FilePath    string
	SizeBytes   int64
	SHA256      string
	Error       string
	SkippedJSON string
	RequestedBy string
	CreatedAt   time.Time
	ReadyAt     time.Time
}

func nullableTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return FormatTime(t)
}

func scanTime(s sql.NullString, into *time.Time) error {
	if !s.Valid || s.String == "" {
		*into = time.Time{}
		return nil
	}
	t, err := ParseTime(s.String)
	if err != nil {
		return err
	}
	*into = t
	return nil
}

// dbtx is what a repo method needs to run on the database or inside a
// transaction.
type dbtx interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func inTx(ctx context.Context, db *sql.DB, fn func(tx *sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// ---------------------------------------------------------------- cases

// CasesRepo stores investigations.
type CasesRepo struct {
	db *sql.DB
}

const caseCols = `id, title, state, summary, summary_by_json, window_start, window_end, opened_by_json, created_at, updated_at, closed_at, origin, review, reviewed_by_json, reviewed_at, score, category`

// caseColsC is caseCols for a query that joins other tables.
const caseColsC = `c.id, c.title, c.state, c.summary, c.summary_by_json, c.window_start, c.window_end, c.opened_by_json, c.created_at, c.updated_at, c.closed_at, c.origin, c.review, c.reviewed_by_json, c.reviewed_at, c.score, c.category`

func scanCase(row rowScanner) (*Case, error) {
	var c Case
	var ws, we, created, updated, closed, reviewed sql.NullString
	if err := row.Scan(&c.ID, &c.Title, &c.State, &c.Summary, &c.SummaryByJSON, &ws, &we,
		&c.OpenedByJSON, &created, &updated, &closed,
		&c.Origin, &c.Review, &c.ReviewedByJSON, &reviewed, &c.Score, &c.Category); err != nil {
		return nil, err
	}
	for _, p := range []struct {
		s    sql.NullString
		into *time.Time
	}{{ws, &c.WindowStart}, {we, &c.WindowEnd}, {created, &c.CreatedAt}, {updated, &c.UpdatedAt}, {closed, &c.ClosedAt}, {reviewed, &c.ReviewedAt}} {
		if err := scanTime(p.s, p.into); err != nil {
			return nil, err
		}
	}
	return &c, nil
}

func getCase(ctx context.Context, q dbtx, id string) (*Case, error) {
	c, err := scanCase(q.QueryRowContext(ctx, `SELECT `+caseCols+` FROM cases WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrCaseNotFound
	}
	return c, err
}

func insertCase(ctx context.Context, q dbtx, c *Case) error {
	now := time.Now().UTC()
	if c.CreatedAt.IsZero() {
		c.CreatedAt = now
	}
	c.UpdatedAt = c.CreatedAt
	if c.State == "" {
		c.State = CaseStateOpen
	}
	if c.Origin == "" {
		c.Origin = CaseOriginUser
	}
	_, err := q.ExecContext(ctx, `
		INSERT INTO cases (`+caseCols+`)
		VALUES (?, ?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, ''), ?, ?, ?, NULLIF(?, ''), ?, ?, ?, NULLIF(?, ''), ?, ?)`,
		c.ID, c.Title, c.State, c.Summary, c.SummaryByJSON,
		nullableTime(c.WindowStart), nullableTime(c.WindowEnd), c.OpenedByJSON,
		FormatTime(c.CreatedAt), FormatTime(c.UpdatedAt), nullableTime(c.ClosedAt),
		c.Origin, c.Review, c.ReviewedByJSON, nullableTime(c.ReviewedAt), c.Score, c.Category)
	return err
}

// Insert adds a case. CreatedAt defaults to now and State to open.
func (r *CasesRepo) Insert(ctx context.Context, c *Case) error {
	return insertCase(ctx, r.db, c)
}

// InsertWithItem adds a case and its first item together, so a case
// started from an event never exists without that event.
func (r *CasesRepo) InsertWithItem(ctx context.Context, c *Case, it *CaseItem) error {
	return inTx(ctx, r.db, func(tx *sql.Tx) error {
		if err := insertCase(ctx, tx, c); err != nil {
			return err
		}
		it.CaseID = c.ID
		it.Position = 1
		return insertCaseItem(ctx, tx, it)
	})
}

// Get returns one case.
func (r *CasesRepo) Get(ctx context.Context, id string) (*Case, error) {
	return getCase(ctx, r.db, id)
}

// List returns cases newest first. state is "open", "closed" or ""
// for both.
func (r *CasesRepo) List(ctx context.Context, state string) ([]*Case, error) {
	return r.ListFiltered(ctx, CaseFilter{State: state})
}

// CaseFilter narrows a list of cases. An empty field does not filter.
type CaseFilter struct {
	State  string
	Review string
}

// ListFiltered returns the cases that match, newest first.
func (r *CasesRepo) ListFiltered(ctx context.Context, f CaseFilter) ([]*Case, error) {
	var where []string
	var args []any
	if f.State != "" {
		where, args = append(where, `state = ?`), append(args, f.State)
	}
	if f.Review != "" {
		where, args = append(where, `review = ?`), append(args, f.Review)
	}
	q := `SELECT ` + caseCols + ` FROM cases`
	if len(where) > 0 {
		q += ` WHERE ` + strings.Join(where, ` AND `)
	}
	return r.query(ctx, q+` ORDER BY created_at DESC, id DESC`, args...)
}

func (r *CasesRepo) query(ctx context.Context, q string, args ...any) ([]*Case, error) {
	rows, err := r.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Case
	for rows.Next() {
		c, err := scanCase(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// FindAutoNeedingReview returns the newest open automatic case that
// still needs review, whose time window overlaps from..to and that is
// about one of the cameras: it has an item from one, or an incident on
// one opened it or was added to it. The incident counts because a case
// is linked to its incident the moment it is opened, before its first
// item is in. It returns nil when there is none. Auto investigations
// add to such a case instead of opening a second one about the same
// thing.
func (r *CasesRepo) FindAutoNeedingReview(ctx context.Context, from, to time.Time, cameraIDs []string) (*Case, error) {
	if len(cameraIDs) == 0 {
		return nil, nil
	}
	marks := `?` + strings.Repeat(`, ?`, len(cameraIDs)-1)
	args := []any{CaseOriginAuto, CaseReviewNeeded, CaseStateOpen, FormatTime(to), FormatTime(from)}
	// The cameras are named twice in the query.
	for i := 0; i < 2; i++ {
		for _, id := range cameraIDs {
			args = append(args, id)
		}
	}
	list, err := r.query(ctx, `
		SELECT `+caseColsC+` FROM cases c
		WHERE c.origin = ? AND c.review = ? AND c.state = ?
			AND c.window_start IS NOT NULL AND c.window_end IS NOT NULL
			AND c.window_start <= ? AND c.window_end >= ?
			AND (EXISTS (SELECT 1 FROM case_items i WHERE i.case_id = c.id
					AND i.camera_id IN (`+marks+`))
				OR EXISTS (SELECT 1 FROM ai_incidents n, json_each(n.camera_ids_json) cam
					WHERE n.case_id = c.id AND cam.value IN (`+marks+`)))
		ORDER BY c.created_at DESC, c.id DESC LIMIT 1`, args...)
	if err != nil || len(list) == 0 {
		return nil, err
	}
	return list[0], nil
}

// FindAutoNeedingReviewByIncidentKind returns the newest open
// automatic case that still needs review and has an incident of the
// given kind created at or after since, or nil. An audit anomaly has
// no camera to match on, so a second anomaly soon after the first
// joins the first one's case this way.
func (r *CasesRepo) FindAutoNeedingReviewByIncidentKind(ctx context.Context, kind string, since time.Time) (*Case, error) {
	list, err := r.query(ctx, `
		SELECT `+caseColsC+` FROM cases c
		WHERE c.origin = ? AND c.review = ? AND c.state = ?
			AND EXISTS (SELECT 1 FROM ai_incidents n WHERE n.case_id = c.id
				AND n.kind = ? AND n.created_at >= ?)
		ORDER BY c.created_at DESC, c.id DESC LIMIT 1`,
		CaseOriginAuto, CaseReviewNeeded, CaseStateOpen, kind, FormatTime(since))
	if err != nil || len(list) == 0 {
		return nil, err
	}
	return list[0], nil
}

// ListReviewOverdue returns the open automatic cases that still need
// review and were opened before the given time, oldest first.
func (r *CasesRepo) ListReviewOverdue(ctx context.Context, openedBefore time.Time) ([]*Case, error) {
	return r.query(ctx, `
		SELECT `+caseCols+` FROM cases
		WHERE origin = ? AND review = ? AND state = ? AND created_at < ?
		ORDER BY created_at, id`,
		CaseOriginAuto, CaseReviewNeeded, CaseStateOpen, FormatTime(openedBefore))
}

// CountAutoSince counts the cases auto investigations opened at or
// after the given time, whatever became of them since. The hourly and
// daily limits on new cases are checked against it.
func (r *CasesRepo) CountAutoSince(ctx context.Context, since time.Time) (int, error) {
	var n int
	err := r.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM cases WHERE origin = ? AND created_at >= ?`,
		CaseOriginAuto, FormatTime(since)).Scan(&n)
	return n, err
}

// RaiseScore records a later triage result on a case when it scored
// higher than what the case has: the case keeps its highest score and
// the category that came with it. It reports whether anything changed.
func (r *CasesRepo) RaiseScore(ctx context.Context, id string, score int, category string) (bool, error) {
	res, err := r.db.ExecContext(ctx,
		`UPDATE cases SET score = ?, category = ?, updated_at = ? WHERE id = ? AND score < ?`,
		score, category, Now(), id, score)
	if err != nil {
		return false, err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return true, nil
	}
	// Nothing written: either the case is gone or it already scored
	// as high.
	if _, err := getCase(ctx, r.db, id); err != nil {
		return false, err
	}
	return false, nil
}

// CaseEdit is a change to a case. A nil field is left as it is stored.
type CaseEdit struct {
	Title       *string
	WindowStart *time.Time
	WindowEnd   *time.Time
	// State is CaseStateOpen or CaseStateClosed. Closing stamps
	// closed_at and reopening clears it.
	State *string
	// Review moves an automatic case's review on. With it,
	// ReviewedByJSON says who decided ("" when the recorder did) and
	// reviewed_at is stamped.
	Review         *string
	ReviewedByJSON string
}

// Edit changes a case. decide is shown the case as it is stored and
// returns what to change, or an error to change nothing; it runs
// inside the transaction, so it must not use the database itself.
//
// Only the columns that really change are written. An edit decided on
// a copy read earlier would put back whatever someone else changed in
// between: a rename would undo a window an item had just widened, or
// reopen a case another request had just closed. The summary is not
// written here at all; SetSummary owns it.
//
// before and after are the case as it was and as it is now. The caller
// compares their State to know whether the footage holds must be
// worked out again.
func (r *CasesRepo) Edit(ctx context.Context, id string, decide func(cur *Case) (CaseEdit, error)) (before, after *Case, err error) {
	err = inTx(ctx, r.db, func(tx *sql.Tx) error {
		cur, err := getCase(ctx, tx, id)
		if err != nil {
			return err
		}
		shown := *cur
		e, err := decide(&shown)
		if err != nil {
			return err
		}
		next := *cur
		var set []string
		var args []any
		if e.Title != nil && *e.Title != cur.Title {
			next.Title = *e.Title
			set, args = append(set, `title = ?`), append(args, next.Title)
		}
		if e.WindowStart != nil && !e.WindowStart.Equal(cur.WindowStart) {
			next.WindowStart = e.WindowStart.UTC()
			set, args = append(set, `window_start = NULLIF(?, '')`), append(args, nullableTime(next.WindowStart))
		}
		if e.WindowEnd != nil && !e.WindowEnd.Equal(cur.WindowEnd) {
			next.WindowEnd = e.WindowEnd.UTC()
			set, args = append(set, `window_end = NULLIF(?, '')`), append(args, nullableTime(next.WindowEnd))
		}
		if e.State != nil && *e.State != cur.State {
			next.State, next.ClosedAt = *e.State, time.Time{}
			if next.State == CaseStateClosed {
				next.ClosedAt = time.Now().UTC()
			}
			set = append(set, `state = ?`, `closed_at = NULLIF(?, '')`)
			args = append(args, next.State, nullableTime(next.ClosedAt))
		}
		if e.Review != nil && *e.Review != cur.Review {
			next.Review, next.ReviewedByJSON, next.ReviewedAt = *e.Review, e.ReviewedByJSON, time.Now().UTC()
			set = append(set, `review = ?`, `reviewed_by_json = ?`, `reviewed_at = ?`)
			args = append(args, next.Review, next.ReviewedByJSON, FormatTime(next.ReviewedAt))
		}
		before, after = cur, &next
		if len(set) == 0 {
			return nil
		}
		next.UpdatedAt = time.Now().UTC()
		set, args = append(set, `updated_at = ?`), append(args, FormatTime(next.UpdatedAt), id)
		_, err = tx.ExecContext(ctx, `UPDATE cases SET `+strings.Join(set, ", ")+` WHERE id = ?`, args...)
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	return before, after, nil
}

// SetSummary replaces the summary and who wrote it (a JSON actor;
// pass "" with an empty summary).
func (r *CasesRepo) SetSummary(ctx context.Context, id, summary, byJSON string) error {
	res, err := r.db.ExecContext(ctx,
		`UPDATE cases SET summary = ?, summary_by_json = ?, updated_at = ? WHERE id = ?`,
		summary, byJSON, Now(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrCaseNotFound
	}
	return nil
}

// Delete removes a case with its items, messages and export rows.
// Export files are the caller's to remove first.
func (r *CasesRepo) Delete(ctx context.Context, id string) error {
	res, err := r.db.ExecContext(ctx, `DELETE FROM cases WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrCaseNotFound
	}
	return nil
}

func touchCase(ctx context.Context, q dbtx, id string) error {
	_, err := q.ExecContext(ctx, `UPDATE cases SET updated_at = ? WHERE id = ?`, Now(), id)
	return err
}

// ---------------------------------------------------------------- items

// CaseItemsRepo stores the folder of each case.
type CaseItemsRepo struct {
	db *sql.DB
}

const caseItemCols = `id, case_id, kind, position, caption, camera_id, from_time, to_time, every_seconds, crop_json, body_json, added_by_json, created_at`

// caseItemLightCols leaves the body out: an audit excerpt's body can
// be large and list views do not show it.
const caseItemLightCols = `i.id, i.case_id, i.kind, i.position, i.caption, i.camera_id, i.from_time, i.to_time, i.every_seconds, i.crop_json, '', i.added_by_json, i.created_at`

func scanCaseItem(row rowScanner) (*CaseItem, error) {
	var it CaseItem
	var from, to, created sql.NullString
	if err := row.Scan(&it.ID, &it.CaseID, &it.Kind, &it.Position, &it.Caption, &it.CameraID,
		&from, &to, &it.EverySeconds, &it.CropJSON, &it.BodyJSON, &it.AddedByJSON, &created); err != nil {
		return nil, err
	}
	if err := scanTime(from, &it.From); err != nil {
		return nil, err
	}
	if err := scanTime(to, &it.To); err != nil {
		return nil, err
	}
	if err := scanTime(created, &it.CreatedAt); err != nil {
		return nil, err
	}
	return &it, nil
}

func scanCaseItems(rows *sql.Rows) ([]*CaseItem, error) {
	defer rows.Close()
	var out []*CaseItem
	for rows.Next() {
		it, err := scanCaseItem(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

func insertCaseItem(ctx context.Context, q dbtx, it *CaseItem) error {
	if it.CreatedAt.IsZero() {
		it.CreatedAt = time.Now().UTC()
	}
	_, err := q.ExecContext(ctx, `
		INSERT INTO case_items (`+caseItemCols+`)
		VALUES (?, ?, ?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, ''), ?, ?, ?, ?, ?)`,
		it.ID, it.CaseID, it.Kind, it.Position, it.Caption, it.CameraID,
		nullableTime(it.From), nullableTime(it.To), it.EverySeconds, it.CropJSON, it.BodyJSON,
		it.AddedByJSON, FormatTime(it.CreatedAt))
	return err
}

// CaseItemAppend says how Append treats the case around the new item.
type CaseItemAppend struct {
	// MaxItems is the most items the case may hold; 0 means no limit.
	MaxItems int
	// WidenWindow makes the case's window cover the item's From..To:
	// it sets the window when the case has none and stretches it when
	// the item lies outside.
	WidenWindow bool
}

// Append adds an item at the end of its case's folder. The position,
// the item limit, the open check and the window change happen in one
// transaction, so two people adding at once cannot share a position.
func (r *CaseItemsRepo) Append(ctx context.Context, it *CaseItem, opt CaseItemAppend) error {
	return inTx(ctx, r.db, func(tx *sql.Tx) error {
		c, err := getCase(ctx, tx, it.CaseID)
		if err != nil {
			return err
		}
		if c.State != CaseStateOpen {
			return ErrCaseClosed
		}
		var count, maxPos int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*), COALESCE(MAX(position), 0) FROM case_items WHERE case_id = ?`, it.CaseID).
			Scan(&count, &maxPos); err != nil {
			return err
		}
		if opt.MaxItems > 0 && count >= opt.MaxItems {
			return ErrCaseFull
		}
		it.Position = maxPos + 1
		if err := insertCaseItem(ctx, tx, it); err != nil {
			return err
		}
		if opt.WidenWindow && !it.From.IsZero() {
			from, to := it.From, it.To
			if to.IsZero() {
				to = from
			}
			ws, we := c.WindowStart, c.WindowEnd
			if ws.IsZero() || from.Before(ws) {
				ws = from
			}
			if we.IsZero() || to.After(we) {
				we = to
			}
			if !ws.Before(we) {
				// A snapshot is one instant. A window with no length
				// shows nothing in the player and is refused when a
				// person saves it, so open it around the moment.
				ws, we = ws.Add(-CaseInstantWindowPad), we.Add(CaseInstantWindowPad)
			}
			if _, err := tx.ExecContext(ctx,
				`UPDATE cases SET window_start = ?, window_end = ? WHERE id = ?`,
				FormatTime(ws), FormatTime(we), it.CaseID); err != nil {
				return err
			}
		}
		return touchCase(ctx, tx, it.CaseID)
	})
}

// Get returns one item of a case.
func (r *CaseItemsRepo) Get(ctx context.Context, caseID, itemID string) (*CaseItem, error) {
	it, err := scanCaseItem(r.db.QueryRowContext(ctx,
		`SELECT `+caseItemCols+` FROM case_items WHERE id = ? AND case_id = ?`, itemID, caseID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrCaseItemNotFound
	}
	return it, err
}

// ListByCase returns a case's folder in order.
func (r *CaseItemsRepo) ListByCase(ctx context.Context, caseID string) ([]*CaseItem, error) {
	rows, err := r.db.QueryContext(ctx,
		`SELECT `+caseItemCols+` FROM case_items WHERE case_id = ? ORDER BY position, created_at, id`, caseID)
	if err != nil {
		return nil, err
	}
	return scanCaseItems(rows)
}

// ListLight returns the items of every case in the given state ("" for
// all), without their bodies, grouped by case and in folder order.
// Lists and the hold index use it.
func (r *CaseItemsRepo) ListLight(ctx context.Context, caseState string) ([]*CaseItem, error) {
	q := `SELECT ` + caseItemLightCols + ` FROM case_items i JOIN cases c ON c.id = i.case_id`
	var args []any
	if caseState != "" {
		q += ` WHERE c.state = ?`
		args = append(args, caseState)
	}
	q += ` ORDER BY i.case_id, i.position, i.created_at, i.id`
	rows, err := r.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	return scanCaseItems(rows)
}

// UpdateText changes an item's caption, its body, or both; a nil one
// is left as stored, so two people editing different fields of one
// item do not undo each other. The case must be open: what a closed
// case says is not rewritten without reopening it first, and the check
// is in the same transaction as the write.
func (r *CaseItemsRepo) UpdateText(ctx context.Context, caseID, itemID string, caption, bodyJSON *string) error {
	return inTx(ctx, r.db, func(tx *sql.Tx) error {
		c, err := getCase(ctx, tx, caseID)
		if err != nil {
			return err
		}
		var n int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM case_items WHERE id = ? AND case_id = ?`, itemID, caseID).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			return ErrCaseItemNotFound
		}
		if c.State != CaseStateOpen {
			return ErrCaseClosed
		}
		var set []string
		var args []any
		if caption != nil {
			set, args = append(set, `caption = ?`), append(args, *caption)
		}
		if bodyJSON != nil {
			set, args = append(set, `body_json = ?`), append(args, *bodyJSON)
		}
		if len(set) == 0 {
			return nil
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE case_items SET `+strings.Join(set, ", ")+` WHERE id = ? AND case_id = ?`,
			append(args, itemID, caseID)...); err != nil {
			return err
		}
		return touchCase(ctx, tx, caseID)
	})
}

// Delete removes one item from a case.
func (r *CaseItemsRepo) Delete(ctx context.Context, caseID, itemID string) error {
	return inTx(ctx, r.db, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM case_items WHERE id = ? AND case_id = ?`, itemID, caseID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrCaseItemNotFound
		}
		return touchCase(ctx, tx, caseID)
	})
}

// Reorder puts a case's items in the order of ids, which must name
// each of them exactly once.
func (r *CaseItemsRepo) Reorder(ctx context.Context, caseID string, ids []string) error {
	return inTx(ctx, r.db, func(tx *sql.Tx) error {
		if _, err := getCase(ctx, tx, caseID); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT id FROM case_items WHERE case_id = ?`, caseID)
		if err != nil {
			return err
		}
		have := map[string]bool{}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			have[id] = true
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if len(ids) != len(have) {
			return ErrCaseOrderMismatch
		}
		seen := make(map[string]bool, len(ids))
		for _, id := range ids {
			if !have[id] || seen[id] {
				return ErrCaseOrderMismatch
			}
			seen[id] = true
		}
		for i, id := range ids {
			if _, err := tx.ExecContext(ctx,
				`UPDATE case_items SET position = ? WHERE id = ? AND case_id = ?`, i+1, id, caseID); err != nil {
				return err
			}
		}
		return touchCase(ctx, tx, caseID)
	})
}

// ------------------------------------------------------------- messages

// CaseMessagesRepo stores the assistant conversation kept with a case.
type CaseMessagesRepo struct {
	db *sql.DB
}

// Append adds a turn after the last one of its case and fills in Seq.
func (r *CaseMessagesRepo) Append(ctx context.Context, m *CaseMessage) error {
	if m.CreatedAt.IsZero() {
		m.CreatedAt = time.Now().UTC()
	}
	if m.PartsJSON == "" {
		m.PartsJSON = "[]"
	}
	return inTx(ctx, r.db, func(tx *sql.Tx) error {
		if _, err := getCase(ctx, tx, m.CaseID); err != nil {
			return err
		}
		// A message that is stored already is not stored twice: whoever
		// repeats a step after a restart gives it the id it had.
		var exists int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM case_messages WHERE id = ?`, m.ID).Scan(&exists); err != nil {
			return err
		}
		if exists > 0 {
			return nil
		}
		if err := tx.QueryRowContext(ctx,
			`SELECT COALESCE(MAX(seq), 0) + 1 FROM case_messages WHERE case_id = ?`, m.CaseID).Scan(&m.Seq); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO case_messages (id, case_id, seq, role, author, parts_json, ended, error, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			m.ID, m.CaseID, m.Seq, m.Role, m.Author, m.PartsJSON, m.Ended, m.Error, FormatTime(m.CreatedAt))
		return err
	})
}

// ListByCase returns a case's conversation, oldest first.
func (r *CaseMessagesRepo) ListByCase(ctx context.Context, caseID string) ([]*CaseMessage, error) {
	rows, err := r.db.QueryContext(ctx, `
		SELECT id, case_id, seq, role, author, parts_json, ended, error, created_at
		FROM case_messages WHERE case_id = ? ORDER BY seq`, caseID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*CaseMessage
	for rows.Next() {
		var m CaseMessage
		var created sql.NullString
		if err := rows.Scan(&m.ID, &m.CaseID, &m.Seq, &m.Role, &m.Author, &m.PartsJSON, &m.Ended, &m.Error, &created); err != nil {
			return nil, err
		}
		if err := scanTime(created, &m.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, &m)
	}
	return out, rows.Err()
}

// -------------------------------------------------------------- exports

// CaseExportsRepo stores the builds of each case's ZIP.
type CaseExportsRepo struct {
	db *sql.DB
}

const caseExportCols = `id, case_id, state, progress, stage, file_path, size_bytes, sha256, error, skipped_json, requested_by, created_at, ready_at`

func scanCaseExport(row rowScanner) (*CaseExport, error) {
	var e CaseExport
	var created, ready sql.NullString
	if err := row.Scan(&e.ID, &e.CaseID, &e.State, &e.Progress, &e.Stage, &e.FilePath, &e.SizeBytes,
		&e.SHA256, &e.Error, &e.SkippedJSON, &e.RequestedBy, &created, &ready); err != nil {
		return nil, err
	}
	if err := scanTime(created, &e.CreatedAt); err != nil {
		return nil, err
	}
	if err := scanTime(ready, &e.ReadyAt); err != nil {
		return nil, err
	}
	return &e, nil
}

func (r *CaseExportsRepo) list(ctx context.Context, where string, args ...any) ([]*CaseExport, error) {
	rows, err := r.db.QueryContext(ctx,
		`SELECT `+caseExportCols+` FROM case_exports `+where+` ORDER BY created_at DESC, id DESC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*CaseExport
	for rows.Next() {
		e, err := scanCaseExport(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (r *CaseExportsRepo) mustAffect(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrCaseExportNotFound
	}
	return nil
}

// Insert adds an export. State defaults to building and CreatedAt to
// now. FilePath may be set now or by MarkReady.
func (r *CaseExportsRepo) Insert(ctx context.Context, e *CaseExport) error {
	if e.CreatedAt.IsZero() {
		e.CreatedAt = time.Now().UTC()
	}
	if e.State == "" {
		e.State = CaseExportBuilding
	}
	_, err := r.db.ExecContext(ctx, `
		INSERT INTO case_exports (`+caseExportCols+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULLIF(?, ''))`,
		e.ID, e.CaseID, e.State, e.Progress, e.Stage, e.FilePath, e.SizeBytes, e.SHA256, e.Error,
		e.SkippedJSON, e.RequestedBy, FormatTime(e.CreatedAt), nullableTime(e.ReadyAt))
	if err != nil && strings.Contains(err.Error(), "FOREIGN KEY") {
		return ErrCaseNotFound
	}
	return err
}

// Get returns one export of a case.
func (r *CaseExportsRepo) Get(ctx context.Context, caseID, exportID string) (*CaseExport, error) {
	e, err := scanCaseExport(r.db.QueryRowContext(ctx,
		`SELECT `+caseExportCols+` FROM case_exports WHERE id = ? AND case_id = ?`, exportID, caseID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrCaseExportNotFound
	}
	return e, err
}

// LatestForCase returns the newest export of a case, or nil when it
// has none.
func (r *CaseExportsRepo) LatestForCase(ctx context.Context, caseID string) (*CaseExport, error) {
	e, err := scanCaseExport(r.db.QueryRowContext(ctx,
		`SELECT `+caseExportCols+` FROM case_exports WHERE case_id = ? ORDER BY created_at DESC, id DESC LIMIT 1`, caseID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return e, err
}

// ListByCase returns every export of a case, newest first.
func (r *CaseExportsRepo) ListByCase(ctx context.Context, caseID string) ([]*CaseExport, error) {
	return r.list(ctx, `WHERE case_id = ?`, caseID)
}

// ListOlder returns the exports of a case other than keepID, newest
// first: the ones a new export replaces.
func (r *CaseExportsRepo) ListOlder(ctx context.Context, caseID, keepID string) ([]*CaseExport, error) {
	return r.list(ctx, `WHERE case_id = ? AND id <> ?`, caseID, keepID)
}

// HasBuilding reports whether an export of the case is being built.
func (r *CaseExportsRepo) HasBuilding(ctx context.Context, caseID string) (bool, error) {
	var n int
	err := r.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM case_exports WHERE case_id = ? AND state = ?`, caseID, CaseExportBuilding).Scan(&n)
	return n > 0, err
}

// SetProgress records how far a build has got. It only touches a row
// that is still building, so a late update cannot reopen a finished
// or failed export.
func (r *CaseExportsRepo) SetProgress(ctx context.Context, id string, progress float64, stage string) error {
	_, err := r.db.ExecContext(ctx,
		`UPDATE case_exports SET progress = ?, stage = ? WHERE id = ? AND state = ?`,
		progress, stage, id, CaseExportBuilding)
	return err
}

// MarkReady finishes an export: where the file is, its size and hash,
// and what was left out (a JSON list, or "").
func (r *CaseExportsRepo) MarkReady(ctx context.Context, id, filePath string, sizeBytes int64, sha256, skippedJSON string) error {
	return r.mustAffect(r.db.ExecContext(ctx, `
		UPDATE case_exports SET state = ?, progress = 1, stage = '', file_path = ?, size_bytes = ?,
			sha256 = ?, skipped_json = ?, error = '', ready_at = ?
		WHERE id = ?`,
		CaseExportReady, filePath, sizeBytes, sha256, skippedJSON, Now(), id))
}

// MarkFailed ends an export with the reason it failed.
func (r *CaseExportsRepo) MarkFailed(ctx context.Context, id, reason string) error {
	return r.mustAffect(r.db.ExecContext(ctx,
		`UPDATE case_exports SET state = ?, stage = '', error = ? WHERE id = ?`,
		CaseExportFailed, reason, id))
}

// FailAllBuilding marks every export still building as failed with
// reason, and returns them as they were, so the caller can remove
// their partial files. Run at startup: a build does not survive a
// restart.
func (r *CaseExportsRepo) FailAllBuilding(ctx context.Context, reason string) ([]*CaseExport, error) {
	building, err := r.list(ctx, `WHERE state = ?`, CaseExportBuilding)
	if err != nil {
		return nil, err
	}
	if len(building) == 0 {
		return nil, nil
	}
	_, err = r.db.ExecContext(ctx,
		`UPDATE case_exports SET state = ?, stage = '', error = ? WHERE state = ?`,
		CaseExportFailed, reason, CaseExportBuilding)
	return building, err
}

// Delete removes one export row. Its file is the caller's to remove
// first.
func (r *CaseExportsRepo) Delete(ctx context.Context, id string) error {
	return r.mustAffect(r.db.ExecContext(ctx, `DELETE FROM case_exports WHERE id = ?`, id))
}
