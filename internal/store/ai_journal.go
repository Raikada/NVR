package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
)

// What a conversation is for, the state it is in, how far a tool call
// got, and how a turn ended.
const (
	AIConvChat          = "chat"
	AIConvCaseChat      = "case_chat"
	AIConvInvestigation = "investigation"
	AIConvGuard         = "guard"
	AIConvHelper        = "helper"
	// AIConvJob is a background turn that is never continued and has no after-work.
	AIConvJob = "job"
	// AIConvVoice is a spoken conversation at a camera; never resumed.
	AIConvVoice = "voice"
	// AIConvInbox is the one conversation in which the assistant writes
	// to the owner on its own: its questions and his answers.
	AIConvInbox = "inbox"
	// AIInboxJobKey is the job_key of the one inbox conversation.
	AIInboxJobKey = "inbox"
	// AIInboxUser is its user_id: it belongs to no one person.
	AIInboxUser = "inbox"

	// Who wrote a kept conversation's title.
	AITitleAuto   = "auto"   // the first words of the first message
	AITitleModel  = "model"  // written by the model
	AITitlePerson = "person" // the owner renamed it

	// AIChatPicturesKept is how many pictures one conversation keeps;
	// AddPictures removes the oldest beyond it.
	AIChatPicturesKept = 120

	AIConvIdle        = "idle"
	AIConvRunning     = "running"
	AIConvInterrupted = "interrupted"

	AICallAsked    = "asked"
	AICallStarted  = "started"
	AICallFinished = "finished"

	AICallOK      = "ok"
	AICallFailed  = "failed"
	AICallNotRun  = "not_run"
	AICallUnknown = "unknown"

	AITurnAnswered  = "answered"
	AITurnTruncated = "truncated"
	AITurnRefused   = "refused"
	AITurnSteps     = "steps"
)

// ErrAIConversationNotFound is returned when there is no such conversation.
var ErrAIConversationNotFound = errors.New("conversation not found")

// ErrAIJournalStale: the step does not follow from what is stored (a
// call started twice, a reply for a conversation that is gone).
var ErrAIJournalStale = errors.New("the conversation's record does not allow this step")

// AIConversation is one conversation of the assistant with a model. A
// plain chat and the inbox are kept until the owner deletes them; every
// other kind is working state, deleted when it ends.
type AIConversation struct {
	ID, Kind, State, Task, UserID, Role, ConnectionID, Model, Effort string
	CaseID, JobKey, ParentID, CorrelationID, ActorName               string
	// Subjects is what the conversation is about, for the caller to
	// tell after a stop: an investigation's incident ids, comma-separated.
	Subjects                  string
	Turn, NextSeq             int
	TurnEnded                 string
	// TurnError is why the newest turn failed, in a sentence; "" when
	// it did not.
	TurnError string
	Compacted                 string
	CompactedSeq              int
	KeptJSON                  string
	InputTokens, OutputTokens int64
	CreatedAt, UpdatedAt      time.Time
	// Title and TitleBy ("" | auto | model | person) are a kept conversation's.
	Title, TitleBy string
	// Live: the audit log has an ai.session.started for it with no
	// ai.session.ended after it. A row is live when it is inserted.
	Live bool
	// LastMessageAt is when the newest message was added; zero before the first.
	LastMessageAt time.Time
}

// AIChatPicture is a small copy of a picture of a kept conversation,
// without its bytes. Position is -1 for a picture a person sent with
// the user message Seq; otherwise it is the position of the tool call
// of assistant message Seq that looked at it.
type AIChatPicture struct {
	ID, ConversationID string
	Seq, Position, Idx int
	CreatedAt          time.Time
}

// AIMessage is one message of a conversation: a user message (lead and
// text) or the assistant's complete reply.
type AIMessage struct {
	ConversationID string
	Seq, Turn      int
	Role           string
	Lead, Text     string
	Pictures       int
	Replay         string
	CreatedAt      time.Time
}

// AIToolCall is one tool call a reply asked for.
type AIToolCall struct {
	ConversationID                                               string
	Seq, Position                                                int
	CallID, Name, InputJSON, State, Outcome, ResultText, Summary string
	Pictures                                                     int
	Acts                                                         bool
	// StartedAt and FinishedAt are zero when not set.
	StartedAt, FinishedAt time.Time
}

// AICallSettled is the result given to a call that has none.
type AICallSettled struct {
	Seq, Position                int
	Outcome, ResultText, Summary string
}

// AIConversationsRepo keeps the assistant's conversations.
type AIConversationsRepo struct{ db *sql.DB }

const aiConversationCols = `id, kind, state, task, user_id, role, connection_id, model, effort,
	case_id, job_key, parent_id, correlation_id, subjects, actor_name, turn, next_seq, turn_ended,
	compacted, compacted_seq, kept_json, input_tokens, output_tokens, created_at, updated_at,
	title, title_by, live, last_message_at, turn_error`

func scanAIConversation(row rowScanner) (*AIConversation, error) {
	var c AIConversation
	var created, updated, lastMessage sql.NullString
	var live int
	if err := row.Scan(&c.ID, &c.Kind, &c.State, &c.Task, &c.UserID, &c.Role, &c.ConnectionID, &c.Model, &c.Effort,
		&c.CaseID, &c.JobKey, &c.ParentID, &c.CorrelationID, &c.Subjects, &c.ActorName, &c.Turn, &c.NextSeq, &c.TurnEnded,
		&c.Compacted, &c.CompactedSeq, &c.KeptJSON, &c.InputTokens, &c.OutputTokens, &created, &updated,
		&c.Title, &c.TitleBy, &live, &lastMessage, &c.TurnError); err != nil {
		return nil, err
	}
	c.Live = live != 0
	if err := scanTime(lastMessage, &c.LastMessageAt); err != nil {
		return nil, err
	}
	if err := scanTime(created, &c.CreatedAt); err != nil {
		return nil, err
	}
	if err := scanTime(updated, &c.UpdatedAt); err != nil {
		return nil, err
	}
	return &c, nil
}

// Insert stores a new conversation. A zero NextSeq becomes 1, and
// times that are not set become now. A new row is always live: Live is
// set on c whatever it held.
func (r *AIConversationsRepo) Insert(ctx context.Context, c *AIConversation) error {
	c.Live = true
	var lastMessage any
	if !c.LastMessageAt.IsZero() {
		lastMessage = FormatTime(c.LastMessageAt)
	}
	now := time.Now().UTC()
	if c.CreatedAt.IsZero() {
		c.CreatedAt = now
	}
	if c.UpdatedAt.IsZero() {
		c.UpdatedAt = c.CreatedAt
	}
	if c.NextSeq <= 0 {
		c.NextSeq = 1
	}
	_, err := r.db.ExecContext(ctx, `
		INSERT INTO ai_conversations (`+aiConversationCols+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, '')`,
		c.ID, c.Kind, c.State, c.Task, c.UserID, c.Role, c.ConnectionID, c.Model, c.Effort,
		c.CaseID, c.JobKey, c.ParentID, c.CorrelationID, c.Subjects, c.ActorName, c.Turn, c.NextSeq, c.TurnEnded,
		c.Compacted, c.CompactedSeq, c.KeptJSON, c.InputTokens, c.OutputTokens,
		FormatTime(c.CreatedAt), FormatTime(c.UpdatedAt), c.Title, c.TitleBy, lastMessage)
	return err
}

func getAIConversation(ctx context.Context, q dbtx, id string) (*AIConversation, error) {
	c, err := scanAIConversation(q.QueryRowContext(ctx,
		`SELECT `+aiConversationCols+` FROM ai_conversations WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrAIConversationNotFound
	}
	return c, err
}

// Get returns ErrAIConversationNotFound when there is none.
func (r *AIConversationsRepo) Get(ctx context.Context, id string) (*AIConversation, error) {
	return getAIConversation(ctx, r.db, id)
}

// List returns every conversation, oldest first: the kept ones and the working state alike.
func (r *AIConversationsRepo) List(ctx context.Context) ([]*AIConversation, error) {
	rows, err := r.db.QueryContext(ctx,
		`SELECT `+aiConversationCols+` FROM ai_conversations ORDER BY created_at, rowid`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*AIConversation
	for rows.Next() {
		c, err := scanAIConversation(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (r *AIConversationsRepo) newest(ctx context.Context, where string, args ...any) (*AIConversation, error) {
	c, err := scanAIConversation(r.db.QueryRowContext(ctx,
		`SELECT `+aiConversationCols+` FROM ai_conversations WHERE `+where+
			` ORDER BY created_at DESC, rowid DESC LIMIT 1`, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return c, err
}

// FindForCase: the newest conversation of that kind in that case for that user; nil, nil when none.
func (r *AIConversationsRepo) FindForCase(ctx context.Context, kind, caseID, userID string) (*AIConversation, error) {
	return r.newest(ctx, `kind = ? AND case_id = ? AND user_id = ?`, kind, caseID, userID)
}

// FindByJob: the newest conversation of that kind with that job key; nil, nil when none.
func (r *AIConversationsRepo) FindByJob(ctx context.Context, kind, jobKey string) (*AIConversation, error) {
	return r.newest(ctx, `kind = ? AND job_key = ?`, kind, jobKey)
}

// changedOne turns "no row was changed" into miss.
func changedOne(res sql.Result, err, miss error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return miss
	}
	return nil
}

// SetState sets the state and updated_at. ErrAIConversationNotFound when the row is gone.
func (r *AIConversationsRepo) SetState(ctx context.Context, id, state string) error {
	res, err := r.db.ExecContext(ctx,
		`UPDATE ai_conversations SET state = ?, updated_at = ? WHERE id = ?`, state, Now(), id)
	return changedOne(res, err, ErrAIConversationNotFound)
}

// SetTurnError records why the newest turn failed; "" clears it.
func (r *AIConversationsRepo) SetTurnError(ctx context.Context, id, text string) error {
	res, err := r.db.ExecContext(ctx, `UPDATE ai_conversations SET turn_error = ? WHERE id = ?`, text, id)
	return changedOne(res, err, ErrAIConversationNotFound)
}

// Claim sets the state to `to` only when it is `from`, and reports whether it did.
func (r *AIConversationsRepo) Claim(ctx context.Context, id, from, to string) (bool, error) {
	res, err := r.db.ExecContext(ctx,
		`UPDATE ai_conversations SET state = ?, updated_at = ? WHERE id = ? AND state = ?`, to, Now(), id, from)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// Delete removes a conversation with its messages, calls and pictures,
// and the requests for approval made in it. A missing id is not an error.
func (r *AIConversationsRepo) Delete(ctx context.Context, id string) error {
	return inTx(ctx, r.db, func(tx *sql.Tx) error {
		// The tables cascade; the explicit deletes keep this right even
		// on a connection that has foreign keys switched off.
		for _, q := range []string{
			`DELETE FROM ai_approvals WHERE conversation_id = ?`,
			`DELETE FROM ai_chat_pictures WHERE conversation_id = ?`,
			`DELETE FROM ai_tool_calls WHERE conversation_id = ?`,
			`DELETE FROM ai_messages WHERE conversation_id = ?`,
			`DELETE FROM ai_conversations WHERE id = ?`,
		} {
			if _, err := tx.ExecContext(ctx, q, id); err != nil {
				return err
			}
		}
		return nil
	})
}

// The steps. Each is one transaction and sets updated_at.

// takeSeq reads the conversation's turn and next seq and advances the
// seq. miss is returned when the conversation is gone.
func takeSeq(ctx context.Context, tx *sql.Tx, id string, miss error) (seq, turn int, err error) {
	err = tx.QueryRowContext(ctx, `SELECT next_seq, turn FROM ai_conversations WHERE id = ?`, id).Scan(&seq, &turn)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, miss
	}
	if err != nil {
		return 0, 0, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE ai_conversations SET next_seq = ? WHERE id = ?`, seq+1, id)
	return seq, turn, err
}

// AppendUser adds a user message, adds one to turn, clears turn_ended, sets state running and last_message_at.
func (r *AIConversationsRepo) AppendUser(ctx context.Context, id, lead, text string, pictures int) (seq, turn int, err error) {
	err = inTx(ctx, r.db, func(tx *sql.Tx) error {
		var terr error
		if seq, turn, terr = takeSeq(ctx, tx, id, ErrAIConversationNotFound); terr != nil {
			return terr
		}
		turn++
		now := Now()
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO ai_messages (conversation_id, seq, turn, role, lead, text, pictures, created_at)
			VALUES (?, ?, ?, 'user', ?, ?, ?, ?)`, id, seq, turn, lead, text, pictures, now); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			UPDATE ai_conversations SET turn = ?, turn_ended = '', turn_error = '', state = ?, updated_at = ?, last_message_at = ?
			WHERE id = ?`,
			turn, AIConvRunning, now, now, id)
		return err
	})
	if err != nil {
		return 0, 0, err
	}
	return seq, turn, nil
}

// AppendReply adds a complete reply with the calls it asks for (state
// asked) and adds its tokens. turnEnded is "" for a reply whose tools
// are to run; otherwise it is stored as turn_ended. The state stays
// running either way, and last_message_at is set. ErrAIJournalStale when turnEnded != "" and calls
// is not empty, or the conversation is gone.
func (r *AIConversationsRepo) AppendReply(ctx context.Context, id, text, replay string, calls []AIToolCall,
	inputTokens, outputTokens int64, turnEnded string,
) (seq int, err error) {
	if turnEnded != "" && len(calls) > 0 {
		return 0, ErrAIJournalStale
	}
	err = inTx(ctx, r.db, func(tx *sql.Tx) error {
		var turn int
		var terr error
		if seq, turn, terr = takeSeq(ctx, tx, id, ErrAIJournalStale); terr != nil {
			return terr
		}
		now := Now()
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO ai_messages (conversation_id, seq, turn, role, text, replay, created_at)
			VALUES (?, ?, ?, 'assistant', ?, ?, ?)`, id, seq, turn, text, replay, now); err != nil {
			return err
		}
		for i, call := range calls {
			input := call.InputJSON
			if input == "" {
				input = "{}"
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO ai_tool_calls (conversation_id, seq, position, call_id, name, input_json, state, acts)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
				id, seq, i, call.CallID, call.Name, input, AICallAsked, boolToInt(call.Acts)); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, `
			UPDATE ai_conversations
			SET input_tokens = input_tokens + ?, output_tokens = output_tokens + ?, turn_ended = ?, updated_at = ?,
				last_message_at = ?
			WHERE id = ?`, inputTokens, outputTokens, turnEnded, now, now, id)
		return err
	})
	if err != nil {
		return 0, err
	}
	return seq, nil
}

// AddTokens adds to the totals (a summary call, a helper's share).
func (r *AIConversationsRepo) AddTokens(ctx context.Context, id string, inputTokens, outputTokens int64) error {
	res, err := r.db.ExecContext(ctx, `
		UPDATE ai_conversations
		SET input_tokens = input_tokens + ?, output_tokens = output_tokens + ?, updated_at = ?
		WHERE id = ?`, inputTokens, outputTokens, Now(), id)
	return changedOne(res, err, ErrAIConversationNotFound)
}

func touchAIConversation(ctx context.Context, tx *sql.Tx, id string) error {
	_, err := tx.ExecContext(ctx, `UPDATE ai_conversations SET updated_at = ? WHERE id = ?`, Now(), id)
	return err
}

// StartCall moves a call from asked to started. ErrAIJournalStale when it is not asked.
func (r *AIConversationsRepo) StartCall(ctx context.Context, id string, seq, position int, at time.Time) error {
	return inTx(ctx, r.db, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE ai_tool_calls SET state = ?, started_at = ?
			WHERE conversation_id = ? AND seq = ? AND position = ? AND state = ?`,
			AICallStarted, FormatTime(at), id, seq, position, AICallAsked)
		if err := changedOne(res, err, ErrAIJournalStale); err != nil {
			return err
		}
		return touchAIConversation(ctx, tx, id)
	})
}

// FinishCall stores a call's result; from asked (never ran) or started. ErrAIJournalStale when finished already.
func (r *AIConversationsRepo) FinishCall(ctx context.Context, id string, seq, position int,
	outcome, resultText, summary string, pictures int, at time.Time,
) error {
	return inTx(ctx, r.db, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE ai_tool_calls
			SET state = ?, outcome = ?, result_text = ?, summary = ?, pictures = ?, finished_at = ?
			WHERE conversation_id = ? AND seq = ? AND position = ? AND state IN (?, ?)`,
			AICallFinished, outcome, resultText, summary, pictures, FormatTime(at),
			id, seq, position, AICallAsked, AICallStarted)
		if err := changedOne(res, err, ErrAIJournalStale); err != nil {
			return err
		}
		return touchAIConversation(ctx, tx, id)
	})
}

const aiToolCallCols = `conversation_id, seq, position, call_id, name, input_json, state, outcome,
	result_text, summary, pictures, acts, started_at, finished_at`

func queryAIToolCalls(ctx context.Context, db *sql.DB, where string, args ...any) ([]*AIToolCall, error) {
	rows, err := db.QueryContext(ctx,
		`SELECT `+aiToolCallCols+` FROM ai_tool_calls WHERE `+where+` ORDER BY seq, position`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*AIToolCall
	for rows.Next() {
		var c AIToolCall
		var acts int
		var started, finished sql.NullString
		if err := rows.Scan(&c.ConversationID, &c.Seq, &c.Position, &c.CallID, &c.Name, &c.InputJSON, &c.State,
			&c.Outcome, &c.ResultText, &c.Summary, &c.Pictures, &acts, &started, &finished); err != nil {
			return nil, err
		}
		c.Acts = acts != 0
		if err := scanTime(started, &c.StartedAt); err != nil {
			return nil, err
		}
		if err := scanTime(finished, &c.FinishedAt); err != nil {
			return nil, err
		}
		out = append(out, &c)
	}
	return out, rows.Err()
}

// OpenCalls: the calls of the newest assistant message that are not finished, in order.
func (r *AIConversationsRepo) OpenCalls(ctx context.Context, id string) ([]*AIToolCall, error) {
	return queryAIToolCalls(ctx, r.db, `conversation_id = ? AND state <> ? AND seq = (
		SELECT MAX(seq) FROM ai_messages WHERE conversation_id = ? AND role = 'assistant')`,
		id, AICallFinished, id)
}

// CloseRound finishes the given calls, sets the state and, when
// turnEnded is not "", turn_ended: all together. A call that is
// finished already keeps the result it has.
func (r *AIConversationsRepo) CloseRound(ctx context.Context, id string, settled []AICallSettled, state, turnEnded string) error {
	return inTx(ctx, r.db, func(tx *sql.Tx) error {
		now := Now()
		res, err := tx.ExecContext(ctx, `
			UPDATE ai_conversations
			SET state = ?, turn_ended = CASE WHEN ? = '' THEN turn_ended ELSE ? END, updated_at = ?
			WHERE id = ?`, state, turnEnded, turnEnded, now, id)
		if err := changedOne(res, err, ErrAIConversationNotFound); err != nil {
			return err
		}
		for _, s := range settled {
			if _, err := tx.ExecContext(ctx, `
				UPDATE ai_tool_calls
				SET state = ?, outcome = ?, result_text = ?, summary = ?, finished_at = ?
				WHERE conversation_id = ? AND seq = ? AND position = ? AND state <> ?`,
				AICallFinished, s.Outcome, s.ResultText, s.Summary, now,
				id, s.Seq, s.Position, AICallFinished); err != nil {
				return err
			}
		}
		return nil
	})
}

// Messages returns the messages with seq > afterSeq, in order.
func (r *AIConversationsRepo) Messages(ctx context.Context, id string, afterSeq int) ([]*AIMessage, error) {
	rows, err := r.db.QueryContext(ctx, `
		SELECT conversation_id, seq, turn, role, lead, text, pictures, replay, created_at
		FROM ai_messages WHERE conversation_id = ? AND seq > ? ORDER BY seq`, id, afterSeq)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*AIMessage
	for rows.Next() {
		var m AIMessage
		var created sql.NullString
		if err := rows.Scan(&m.ConversationID, &m.Seq, &m.Turn, &m.Role, &m.Lead, &m.Text, &m.Pictures,
			&m.Replay, &created); err != nil {
			return nil, err
		}
		if err := scanTime(created, &m.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, &m)
	}
	return out, rows.Err()
}

// Calls returns the tool calls with seq > afterSeq, in order.
func (r *AIConversationsRepo) Calls(ctx context.Context, id string, afterSeq int) ([]*AIToolCall, error) {
	return queryAIToolCalls(ctx, r.db, `conversation_id = ? AND seq > ?`, id, afterSeq)
}

// SetCompacted stores the block that stands for everything up to seq.
func (r *AIConversationsRepo) SetCompacted(ctx context.Context, id, block string, seq int, keptJSON string) error {
	res, err := r.db.ExecContext(ctx, `
		UPDATE ai_conversations SET compacted = ?, compacted_seq = ?, kept_json = ?, updated_at = ? WHERE id = ?`,
		block, seq, keptJSON, Now(), id)
	return changedOne(res, err, ErrAIConversationNotFound)
}

// ---- kept conversations ----

func (r *AIConversationsRepo) list(ctx context.Context, tail string, args ...any) ([]*AIConversation, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT `+aiConversationCols+` FROM ai_conversations `+tail, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*AIConversation{}
	for rows.Next() {
		c, err := scanAIConversation(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ListKept returns the plain chats of one user held with one role, the
// one with the newest message first. A chat without a message yet
// stands where the time it was created puts it. Never nil.
func (r *AIConversationsRepo) ListKept(ctx context.Context, userID, role string) ([]*AIConversation, error) {
	return r.list(ctx, `WHERE kind = ? AND user_id = ? AND role = ?
		ORDER BY COALESCE(last_message_at, created_at) DESC, rowid DESC`, AIConvChat, userID, role)
}

// Inbox returns the inbox conversation, or ErrAIConversationNotFound
// while the assistant has not written to the owner yet.
func (r *AIConversationsRepo) Inbox(ctx context.Context) (*AIConversation, error) {
	c, err := r.newest(ctx, `kind = ? AND job_key = ?`, AIConvInbox, AIInboxJobKey)
	if err != nil {
		return nil, err
	}
	if c == nil {
		return nil, ErrAIConversationNotFound
	}
	return c, nil
}

// SetTitle writes a title and who it is by. With onlyIfBy it writes
// only while title_by is one of those values ("" stands for a
// conversation without a title). changed says whether it wrote. It
// does not touch updated_at: a title is not activity.
// ErrAIConversationNotFound when the conversation is gone.
func (r *AIConversationsRepo) SetTitle(ctx context.Context, id, title, by string, onlyIfBy ...string) (changed bool, err error) {
	q := `UPDATE ai_conversations SET title = ?, title_by = ? WHERE id = ?`
	args := []any{title, by, id}
	if len(onlyIfBy) > 0 {
		q += ` AND title_by IN (?` + strings.Repeat(`, ?`, len(onlyIfBy)-1) + `)`
		for _, v := range onlyIfBy {
			args = append(args, v)
		}
	}
	res, err := r.db.ExecContext(ctx, q, args...)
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
	err = r.db.QueryRowContext(ctx, `SELECT 1 FROM ai_conversations WHERE id = ?`, id).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrAIConversationNotFound
	}
	return false, err
}

// SetLive sets live. Setting it false also sets input_tokens and
// output_tokens to 0: the provider's side of the conversation is over,
// and the next message starts a new one. It does not touch updated_at.
// ErrAIConversationNotFound when the conversation is gone.
func (r *AIConversationsRepo) SetLive(ctx context.Context, id string, live bool) error {
	q := `UPDATE ai_conversations SET live = 1 WHERE id = ?`
	if !live {
		q = `UPDATE ai_conversations SET live = 0, input_tokens = 0, output_tokens = 0 WHERE id = ?`
	}
	res, err := r.db.ExecContext(ctx, q, id)
	return changedOne(res, err, ErrAIConversationNotFound)
}

// Rehome moves a conversation to another connection, model and effort.
// With dropReplay every message's replay is cleared: what one model
// wants sent back means nothing to another. It does not touch
// updated_at. ErrAIConversationNotFound when the conversation is gone.
func (r *AIConversationsRepo) Rehome(ctx context.Context, id, connectionID, model, effort string, dropReplay bool) error {
	return inTx(ctx, r.db, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE ai_conversations SET connection_id = ?, model = ?, effort = ? WHERE id = ?`,
			connectionID, model, effort, id)
		if err := changedOne(res, err, ErrAIConversationNotFound); err != nil {
			return err
		}
		if !dropReplay {
			return nil
		}
		_, err = tx.ExecContext(ctx, `UPDATE ai_messages SET replay = '' WHERE conversation_id = ? AND replay <> ''`, id)
		return err
	})
}

// FirstUserText is the text of the first user message; "" when there is none.
func (r *AIConversationsRepo) FirstUserText(ctx context.Context, id string) (string, error) {
	var text string
	err := r.db.QueryRowContext(ctx, `
		SELECT text FROM ai_messages WHERE conversation_id = ? AND role = 'user' ORDER BY seq LIMIT 1`, id).Scan(&text)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return text, err
}

// DropLastTurn removes the newest turn: its messages, tool calls and
// pictures, and takes one from turn. It returns the user message's text
// and the stored copies of its pictures, in order. The state becomes
// idle, turn_ended 'answered', and last_message_at the time of the
// newest message that is left. Message numbers are not used again.
// The outcomes of requests that the dropped turn told the assistant
// are untold again, so the turn that replaces it tells them.
//
// ErrAIJournalStale when the conversation is running, has no turn, the
// turn begins at or before compacted_seq, or its message has no text
// and no picture: that turn was the recorder's own (it told the
// assistant how a request ended) and there is nothing to ask again.
// ErrAIConversationNotFound when the conversation is gone.
func (r *AIConversationsRepo) DropLastTurn(ctx context.Context, id string) (text string, pictures [][]byte, err error) {
	err = inTx(ctx, r.db, func(tx *sql.Tx) error {
		var state string
		var turn, compactedSeq int
		err := tx.QueryRowContext(ctx, `SELECT state, turn, compacted_seq FROM ai_conversations WHERE id = ?`, id).
			Scan(&state, &turn, &compactedSeq)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrAIConversationNotFound
		}
		if err != nil {
			return err
		}
		if state == AIConvRunning || turn < 1 {
			return ErrAIJournalStale
		}
		var seq int
		err = tx.QueryRowContext(ctx, `
			SELECT seq, text FROM ai_messages WHERE conversation_id = ? AND turn = ? AND role = 'user'
			ORDER BY seq LIMIT 1`, id, turn).Scan(&seq, &text)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrAIJournalStale
		}
		if err != nil {
			return err
		}
		if seq <= compactedSeq {
			return ErrAIJournalStale
		}
		rows, err := tx.QueryContext(ctx, `
			SELECT jpeg FROM ai_chat_pictures WHERE conversation_id = ? AND seq = ? AND position = -1 ORDER BY idx`, id, seq)
		if err != nil {
			return err
		}
		for rows.Next() {
			var jpeg []byte
			if err := rows.Scan(&jpeg); err != nil {
				rows.Close()
				return err
			}
			pictures = append(pictures, jpeg)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if text == "" && len(pictures) == 0 {
			return ErrAIJournalStale
		}
		if _, err := tx.ExecContext(ctx, `UPDATE ai_approvals SET told = 0 WHERE conversation_id = ? AND told >= ?`, id, seq); err != nil {
			return err
		}
		for _, q := range []string{
			`DELETE FROM ai_chat_pictures WHERE conversation_id = ? AND seq >= ?`,
			`DELETE FROM ai_tool_calls WHERE conversation_id = ? AND seq >= ?`,
			`DELETE FROM ai_messages WHERE conversation_id = ? AND seq >= ?`,
		} {
			if _, err := tx.ExecContext(ctx, q, id, seq); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `
			UPDATE ai_conversations
			SET turn = turn - 1, state = ?, turn_ended = ?, updated_at = ?,
				last_message_at = (SELECT MAX(created_at) FROM ai_messages WHERE conversation_id = ?)
			WHERE id = ?`, AIConvIdle, AITurnAnswered, Now(), id, id)
		return err
	})
	if err != nil {
		return "", nil, err
	}
	return text, pictures, nil
}

// AddPictures stores small JPEGs for one message (position -1) or one
// tool call, in the order given and after any already stored for it,
// then trims the conversation to its newest AIChatPicturesKept. It
// returns the new pictures' ids. ErrAIConversationNotFound when the
// conversation is gone.
func (r *AIConversationsRepo) AddPictures(ctx context.Context, id string, seq, position int, jpegs [][]byte) (ids []string, err error) {
	ids = []string{}
	if len(jpegs) == 0 {
		return ids, nil
	}
	err = inTx(ctx, r.db, func(tx *sql.Tx) error {
		var one int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM ai_conversations WHERE id = ?`, id).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrAIConversationNotFound
		}
		if err != nil {
			return err
		}
		var next int
		if err := tx.QueryRowContext(ctx, `
			SELECT COALESCE(MAX(idx) + 1, 0) FROM ai_chat_pictures WHERE conversation_id = ? AND seq = ? AND position = ?`,
			id, seq, position).Scan(&next); err != nil {
			return err
		}
		now := Now()
		for i, jpeg := range jpegs {
			if jpeg == nil {
				jpeg = []byte{}
			}
			pid := uuid.NewString()
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO ai_chat_pictures (id, conversation_id, seq, position, idx, jpeg, created_at)
				VALUES (?, ?, ?, ?, ?, ?, ?)`, pid, id, seq, position, next+i, jpeg, now); err != nil {
				return err
			}
			ids = append(ids, pid)
		}
		_, err = tx.ExecContext(ctx, `
			DELETE FROM ai_chat_pictures WHERE conversation_id = ? AND id NOT IN (
				SELECT id FROM ai_chat_pictures WHERE conversation_id = ?
				ORDER BY seq DESC, position DESC, idx DESC LIMIT ?)`, id, id, AIChatPicturesKept)
		return err
	})
	if err != nil {
		return nil, err
	}
	return ids, nil
}

// Pictures lists a conversation's pictures without their bytes, in
// order: by message, then call, then place. Never nil.
func (r *AIConversationsRepo) Pictures(ctx context.Context, id string) ([]*AIChatPicture, error) {
	rows, err := r.db.QueryContext(ctx, `
		SELECT id, conversation_id, seq, position, idx, created_at FROM ai_chat_pictures
		WHERE conversation_id = ? ORDER BY seq, position, idx`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*AIChatPicture{}
	for rows.Next() {
		var p AIChatPicture
		var created sql.NullString
		if err := rows.Scan(&p.ID, &p.ConversationID, &p.Seq, &p.Position, &p.Idx, &created); err != nil {
			return nil, err
		}
		if err := scanTime(created, &p.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, &p)
	}
	return out, rows.Err()
}

// PictureJPEG returns one picture of one conversation;
// ErrAIConversationNotFound when that conversation has no such picture.
func (r *AIConversationsRepo) PictureJPEG(ctx context.Context, conversationID, pictureID string) ([]byte, error) {
	var jpeg []byte
	err := r.db.QueryRowContext(ctx, `
		SELECT jpeg FROM ai_chat_pictures WHERE id = ? AND conversation_id = ?`, pictureID, conversationID).Scan(&jpeg)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrAIConversationNotFound
	}
	return jpeg, err
}
