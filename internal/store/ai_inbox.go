package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
)

// The states of a question the assistant put to the owner, the two
// things it may ask approval for, and the states of such a request.
const (
	AIQuestionOpen      = "open"
	AIQuestionAnswered  = "answered"
	AIQuestionDismissed = "dismissed"
	AIQuestionWithdrawn = "withdrawn"
	AIQuestionExpired   = "expired"

	AIApprovalInstall = "install_model"
	AIApprovalRemove  = "remove_model"
	// AIApprovalRetention asks to shorten how long a recording rule
	// keeps footage. Its ModelID is "<rule id>|<days>".
	AIApprovalRetention = "set_retention"

	AIApprovalPending  = "pending"
	AIApprovalDeclined = "declined"
	AIApprovalExpired  = "expired"
	AIApprovalWorking  = "working"
	AIApprovalDone     = "done"
	AIApprovalFailed   = "failed"
)

// ErrAIQuestionNotFound is returned when there is no such question.
var ErrAIQuestionNotFound = errors.New("there is no such question")

// ErrAIApprovalNotFound is returned when there is no such request for approval.
var ErrAIApprovalNotFound = errors.New("there is no such request")

// changedAny reports whether a statement changed a row. When it changed
// none, the table is asked whether the row is there at all: miss is
// returned when it is not.
func changedAny(ctx context.Context, db *sql.DB, res sql.Result, err error, table, id string, miss error) (bool, error) {
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if n > 0 {
		return true, nil
	}
	var one int
	err = db.QueryRowContext(ctx, `SELECT 1 FROM `+table+` WHERE id = ?`, id).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, miss
	}
	return false, err
}

// marks is "?, ?, ?" for n values.
func marks(n int) string {
	return strings.TrimSuffix(strings.Repeat("?, ", n), ", ")
}

func anyStrings(list []string) []any {
	out := make([]any, len(list))
	for i, v := range list {
		out[i] = v
	}
	return out
}

// ---- questions ----

// AIQuestion is something the assistant asked the owner while working
// on its own. Topic says what is asked, so that the same thing is not
// asked twice. AnswerSeq is the inbox message that gave the assistant
// the answer; 0 while it has not been given.
type AIQuestion struct {
	ID, State, Text                              string
	Choices                                      []string // never nil after a read
	AboutKind, AboutID, Topic, AskedBy           string
	CorrelationID, Answer, AnsweredBy, ClosedWhy string
	AnswerSeq                                    int
	AskedAt, ClosedAt                            time.Time // ClosedAt zero while open
}

// AIQuestionsRepo reads and writes ai_questions.
type AIQuestionsRepo struct{ db *sql.DB }

const aiQuestionCols = `id, state, text, choices_json, about_kind, about_id, topic, asked_by, correlation_id,
	answer, answered_by, answer_seq, closed_why, asked_at, closed_at`

func scanAIQuestion(row rowScanner) (*AIQuestion, error) {
	var q AIQuestion
	var choices string
	var asked, closed sql.NullString
	if err := row.Scan(&q.ID, &q.State, &q.Text, &choices, &q.AboutKind, &q.AboutID, &q.Topic, &q.AskedBy,
		&q.CorrelationID, &q.Answer, &q.AnsweredBy, &q.AnswerSeq, &q.ClosedWhy, &asked, &closed); err != nil {
		return nil, err
	}
	q.Choices = decodeStrings(choices)
	if err := scanTime(asked, &q.AskedAt); err != nil {
		return nil, err
	}
	if err := scanTime(closed, &q.ClosedAt); err != nil {
		return nil, err
	}
	return &q, nil
}

func (r *AIQuestionsRepo) query(ctx context.Context, tail string, args ...any) ([]*AIQuestion, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT `+aiQuestionCols+` FROM ai_questions `+tail, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*AIQuestion{}
	for rows.Next() {
		q, err := scanAIQuestion(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, q)
	}
	return out, rows.Err()
}

func (r *AIQuestionsRepo) one(ctx context.Context, tail string, args ...any) (*AIQuestion, error) {
	q, err := scanAIQuestion(r.db.QueryRowContext(ctx, `SELECT `+aiQuestionCols+` FROM ai_questions `+tail, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return q, err
}

// Insert stores a question. An empty ID gets a uuid, an empty State is
// open, and a zero AskedAt is now.
func (r *AIQuestionsRepo) Insert(ctx context.Context, q *AIQuestion) error {
	if q.ID == "" {
		q.ID = uuid.NewString()
	}
	if q.State == "" {
		q.State = AIQuestionOpen
	}
	if q.AskedAt.IsZero() {
		q.AskedAt = time.Now().UTC()
	}
	if q.Choices == nil {
		q.Choices = []string{}
	}
	var closed any
	if !q.ClosedAt.IsZero() {
		closed = FormatTime(q.ClosedAt)
	}
	_, err := r.db.ExecContext(ctx, `
		INSERT INTO ai_questions (`+aiQuestionCols+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		q.ID, q.State, q.Text, encodeStrings(q.Choices), q.AboutKind, q.AboutID, q.Topic, q.AskedBy, q.CorrelationID,
		q.Answer, q.AnsweredBy, q.AnswerSeq, q.ClosedWhy, FormatTime(q.AskedAt), closed)
	return err
}

// Get returns one question. ErrAIQuestionNotFound.
func (r *AIQuestionsRepo) Get(ctx context.Context, id string) (*AIQuestion, error) {
	q, err := r.one(ctx, `WHERE id = ?`, id)
	if err == nil && q == nil {
		return nil, ErrAIQuestionNotFound
	}
	return q, err
}

// All returns every question, the oldest first. Never nil.
func (r *AIQuestionsRepo) All(ctx context.Context) ([]*AIQuestion, error) {
	return r.query(ctx, `ORDER BY asked_at, rowid`)
}

// Open returns the questions that wait for an answer, the oldest first. Never nil.
func (r *AIQuestionsRepo) Open(ctx context.Context) ([]*AIQuestion, error) {
	return r.query(ctx, `WHERE state = ? ORDER BY asked_at, rowid`, AIQuestionOpen)
}

// NewestByTopic returns the newest question with that topic asked at or
// after since, in any state; nil, nil when there is none.
func (r *AIQuestionsRepo) NewestByTopic(ctx context.Context, topic string, since time.Time) (*AIQuestion, error) {
	return r.one(ctx, `WHERE topic = ? AND asked_at >= ? ORDER BY asked_at DESC, rowid DESC LIMIT 1`,
		topic, FormatTime(since))
}

// OpenAbout returns the oldest open question about one thing; nil, nil when there is none.
func (r *AIQuestionsRepo) OpenAbout(ctx context.Context, aboutKind, aboutID string) (*AIQuestion, error) {
	return r.one(ctx, `WHERE state = ? AND about_kind = ? AND about_id = ? ORDER BY asked_at, rowid LIMIT 1`,
		AIQuestionOpen, aboutKind, aboutID)
}

// CountSince counts the questions asked at or after since, in any state.
func (r *AIQuestionsRepo) CountSince(ctx context.Context, since time.Time) (int, error) {
	var n int
	err := r.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM ai_questions WHERE asked_at >= ?`, FormatTime(since)).Scan(&n)
	return n, err
}

// Answer moves an open question to answered and stores the answer, who
// gave it and when. ok is false when it was not open: nothing changed.
// ErrAIQuestionNotFound when there is no such question.
func (r *AIQuestionsRepo) Answer(ctx context.Context, id, answer, by string, at time.Time) (ok bool, err error) {
	res, err := r.db.ExecContext(ctx, `
		UPDATE ai_questions SET state = ?, answer = ?, answered_by = ?, closed_at = ?
		WHERE id = ? AND state = ?`, AIQuestionAnswered, answer, by, FormatTime(at), id, AIQuestionOpen)
	return changedAny(ctx, r.db, res, err, "ai_questions", id, ErrAIQuestionNotFound)
}

// closingState refuses a state a question cannot be closed to.
func closingState(state string) error {
	switch state {
	case AIQuestionDismissed, AIQuestionWithdrawn, AIQuestionExpired:
		return nil
	}
	return fmt.Errorf("a question cannot be closed as %q", state)
}

// Close moves an open question to dismissed, withdrawn or expired, with
// the reason. ok is false when it was not open: nothing changed.
// ErrAIQuestionNotFound when there is no such question.
func (r *AIQuestionsRepo) Close(ctx context.Context, id, state, why string, at time.Time) (ok bool, err error) {
	if err := closingState(state); err != nil {
		return false, err
	}
	res, err := r.db.ExecContext(ctx, `
		UPDATE ai_questions SET state = ?, closed_why = ?, closed_at = ?
		WHERE id = ? AND state = ?`, state, why, FormatTime(at), id, AIQuestionOpen)
	return changedAny(ctx, r.db, res, err, "ai_questions", id, ErrAIQuestionNotFound)
}

// CloseAbout closes every open question about one thing (to dismissed,
// withdrawn or expired) and returns their ids, the oldest first. Never nil.
func (r *AIQuestionsRepo) CloseAbout(ctx context.Context, aboutKind, aboutID, state, why string, at time.Time) ([]string, error) {
	if err := closingState(state); err != nil {
		return nil, err
	}
	ids := []string{}
	err := inTx(ctx, r.db, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT id FROM ai_questions WHERE state = ? AND about_kind = ? AND about_id = ? ORDER BY asked_at, rowid`,
			AIQuestionOpen, aboutKind, aboutID)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, id)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if len(ids) == 0 {
			return nil
		}
		_, err = tx.ExecContext(ctx, `
			UPDATE ai_questions SET state = ?, closed_why = ?, closed_at = ?
			WHERE state = ? AND about_kind = ? AND about_id = ?`,
			state, why, FormatTime(at), AIQuestionOpen, aboutKind, aboutID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return ids, nil
}

// Undelivered returns the answered questions whose answer the assistant
// has not been given yet (answer_seq 0), in the order they were answered. Never nil.
func (r *AIQuestionsRepo) Undelivered(ctx context.Context) ([]*AIQuestion, error) {
	return r.query(ctx, `WHERE state = ? AND answer_seq = 0 ORDER BY closed_at, asked_at, rowid`, AIQuestionAnswered)
}

// SetDelivered records the inbox message that gave the assistant these answers.
func (r *AIQuestionsRepo) SetDelivered(ctx context.Context, ids []string, seq int) error {
	if len(ids) == 0 {
		return nil
	}
	args := append([]any{seq}, anyStrings(ids)...)
	_, err := r.db.ExecContext(ctx, `UPDATE ai_questions SET answer_seq = ? WHERE id IN (`+marks(len(ids))+`)`, args...)
	return err
}

// ---- approvals ----

// AIApproval is a request by the assistant to install or remove one
// model. Nothing happens until a person approves it. DecidedAt and
// FinishedAt are zero while not set.
type AIApproval struct {
	ID, Action, ModelID, Reason, State, ConversationID string
	AskedBy, CorrelationID, DecidedBy, Detail          string
	Told                                               bool
	AskedAt, ExpiresAt, DecidedAt, FinishedAt          time.Time
}

// AIApprovalsRepo reads and writes ai_approvals.
type AIApprovalsRepo struct{ db *sql.DB }

const aiApprovalCols = `id, action, model_id, reason, state, conversation_id, asked_by, correlation_id,
	decided_by, detail, told, asked_at, expires_at, decided_at, finished_at`

func scanAIApproval(row rowScanner) (*AIApproval, error) {
	var a AIApproval
	var told int
	var asked, expires, decided, finished sql.NullString
	if err := row.Scan(&a.ID, &a.Action, &a.ModelID, &a.Reason, &a.State, &a.ConversationID, &a.AskedBy,
		&a.CorrelationID, &a.DecidedBy, &a.Detail, &told, &asked, &expires, &decided, &finished); err != nil {
		return nil, err
	}
	a.Told = told != 0
	for _, t := range []struct {
		from sql.NullString
		into *time.Time
	}{{asked, &a.AskedAt}, {expires, &a.ExpiresAt}, {decided, &a.DecidedAt}, {finished, &a.FinishedAt}} {
		if err := scanTime(t.from, t.into); err != nil {
			return nil, err
		}
	}
	return &a, nil
}

func scanAIApprovals(rows *sql.Rows) ([]*AIApproval, error) {
	defer rows.Close()
	out := []*AIApproval{}
	for rows.Next() {
		a, err := scanAIApproval(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (r *AIApprovalsRepo) query(ctx context.Context, tail string, args ...any) ([]*AIApproval, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT `+aiApprovalCols+` FROM ai_approvals `+tail, args...)
	if err != nil {
		return nil, err
	}
	return scanAIApprovals(rows)
}

// Insert stores a request. An empty ID gets a uuid, an empty State is
// pending, and a zero AskedAt is now. ExpiresAt is the caller's.
func (r *AIApprovalsRepo) Insert(ctx context.Context, a *AIApproval) error {
	if a.ID == "" {
		a.ID = uuid.NewString()
	}
	if a.State == "" {
		a.State = AIApprovalPending
	}
	if a.AskedAt.IsZero() {
		a.AskedAt = time.Now().UTC()
	}
	optional := func(t time.Time) any {
		if t.IsZero() {
			return nil
		}
		return FormatTime(t)
	}
	_, err := r.db.ExecContext(ctx, `
		INSERT INTO ai_approvals (`+aiApprovalCols+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		a.ID, a.Action, a.ModelID, a.Reason, a.State, a.ConversationID, a.AskedBy, a.CorrelationID,
		a.DecidedBy, a.Detail, boolToInt(a.Told), FormatTime(a.AskedAt), FormatTime(a.ExpiresAt),
		optional(a.DecidedAt), optional(a.FinishedAt))
	return err
}

// Get returns one request. ErrAIApprovalNotFound.
func (r *AIApprovalsRepo) Get(ctx context.Context, id string) (*AIApproval, error) {
	a, err := scanAIApproval(r.db.QueryRowContext(ctx, `SELECT `+aiApprovalCols+` FROM ai_approvals WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrAIApprovalNotFound
	}
	return a, err
}

// ForConversation returns the requests made in one conversation, the oldest first. Never nil.
func (r *AIApprovalsRepo) ForConversation(ctx context.Context, conversationID string) ([]*AIApproval, error) {
	return r.query(ctx, `WHERE conversation_id = ? ORDER BY asked_at, rowid`, conversationID)
}

// InState returns the requests in one state, the oldest first. Never nil.
func (r *AIApprovalsRepo) InState(ctx context.Context, state string) ([]*AIApproval, error) {
	return r.query(ctx, `WHERE state = ? ORDER BY asked_at, rowid`, state)
}

// NewestFor returns the newest request for that action on that model
// asked at or after since, in any state; nil, nil when there is none.
func (r *AIApprovalsRepo) NewestFor(ctx context.Context, action, modelID string, since time.Time) (*AIApproval, error) {
	a, err := scanAIApproval(r.db.QueryRowContext(ctx, `SELECT `+aiApprovalCols+` FROM ai_approvals
		WHERE action = ? AND model_id = ? AND asked_at >= ? ORDER BY asked_at DESC, rowid DESC LIMIT 1`,
		action, modelID, FormatTime(since)))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return a, err
}

// Decide moves a pending request whose expires_at is after at to
// working or declined, in one statement, and stores who decided and
// when. ok is false when it was not pending or had expired: nothing
// changed. Of any number of callers at once, one gets ok.
// ErrAIApprovalNotFound when there is no such request.
func (r *AIApprovalsRepo) Decide(ctx context.Context, id, to, by string, at time.Time) (ok bool, err error) {
	if to != AIApprovalWorking && to != AIApprovalDeclined {
		return false, fmt.Errorf("a request cannot be decided as %q", to)
	}
	when := FormatTime(at)
	res, err := r.db.ExecContext(ctx, `
		UPDATE ai_approvals SET state = ?, decided_by = ?, decided_at = ?
		WHERE id = ? AND state = ? AND expires_at > ?`, to, by, when, id, AIApprovalPending, when)
	return changedAny(ctx, r.db, res, err, "ai_approvals", id, ErrAIApprovalNotFound)
}

// Finish moves a working request to done or failed, with one plain
// sentence about how it went. ErrAIJournalStale when the request is
// not working; ErrAIApprovalNotFound when there is no such request.
func (r *AIApprovalsRepo) Finish(ctx context.Context, id, state, detail string, at time.Time) error {
	if state != AIApprovalDone && state != AIApprovalFailed {
		return fmt.Errorf("a request cannot finish as %q", state)
	}
	res, err := r.db.ExecContext(ctx, `
		UPDATE ai_approvals SET state = ?, detail = ?, finished_at = ?
		WHERE id = ? AND state = ?`, state, detail, FormatTime(at), id, AIApprovalWorking)
	ok, err := changedAny(ctx, r.db, res, err, "ai_approvals", id, ErrAIApprovalNotFound)
	if err != nil {
		return err
	}
	if !ok {
		return ErrAIJournalStale
	}
	return nil
}

// Expire moves every pending request whose expires_at is at or before
// now to expired and returns them as they then are, the oldest first. Never nil.
func (r *AIApprovalsRepo) Expire(ctx context.Context, now time.Time) ([]*AIApproval, error) {
	rows, err := r.db.QueryContext(ctx, `
		UPDATE ai_approvals SET state = ? WHERE state = ? AND expires_at <= ?
		RETURNING `+aiApprovalCols, AIApprovalExpired, AIApprovalPending, FormatTime(now))
	if err != nil {
		return nil, err
	}
	out, err := scanAIApprovals(rows)
	if err != nil {
		return nil, err
	}
	// RETURNING gives the rows in no promised order.
	sort.SliceStable(out, func(i, j int) bool { return out[i].AskedAt.Before(out[j].AskedAt) })
	return out, nil
}

// Untold returns the requests of one conversation that have ended
// (declined, expired, done or failed) and that the assistant has not
// been told about, the oldest first. Never nil.
func (r *AIApprovalsRepo) Untold(ctx context.Context, conversationID string) ([]*AIApproval, error) {
	return r.query(ctx, `WHERE conversation_id = ? AND told = 0 AND state IN (?, ?, ?, ?) ORDER BY asked_at, rowid`,
		conversationID, AIApprovalDeclined, AIApprovalExpired, AIApprovalDone, AIApprovalFailed)
}

// SetTold records that the assistant has been told how these requests
// ended, and the message of their conversation that told it (seq, 1 or
// more): when that message is dropped by a retry they are untold again.
func (r *AIApprovalsRepo) SetTold(ctx context.Context, ids []string, seq int) error {
	if len(ids) == 0 {
		return nil
	}
	if seq < 1 {
		return fmt.Errorf("store: an outcome is told by a message, not by seq %d", seq)
	}
	args := append([]any{seq}, anyStrings(ids)...)
	_, err := r.db.ExecContext(ctx, `UPDATE ai_approvals SET told = ? WHERE id IN (`+marks(len(ids))+`)`, args...)
	return err
}

// SetUntold takes SetTold back: the message that told the assistant
// how these requests ended is no longer shown to it, so the next turn
// of their conversation tells it again.
func (r *AIApprovalsRepo) SetUntold(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	_, err := r.db.ExecContext(ctx, `UPDATE ai_approvals SET told = 0 WHERE id IN (`+marks(len(ids))+`)`, anyStrings(ids)...)
	return err
}
