package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pressly/goose/v3"
)

func mustAIConversation(t *testing.T, s *Store, c AIConversation) *AIConversation {
	t.Helper()
	if c.Kind == "" {
		c.Kind = AIConvChat
	}
	if c.State == "" {
		c.State = AIConvIdle
	}
	if c.Task == "" {
		c.Task = "copilot"
	}
	if c.ConnectionID == "" {
		c.ConnectionID = "conn-1"
	}
	if c.Model == "" {
		c.Model = "m"
	}
	if err := s.AIConversations.Insert(context.Background(), &c); err != nil {
		t.Fatalf("insert conversation: %v", err)
	}
	return &c
}

func mustGetAIConversation(t *testing.T, s *Store, id string) *AIConversation {
	t.Helper()
	c, err := s.AIConversations.Get(context.Background(), id)
	if err != nil {
		t.Fatalf("get %s: %v", id, err)
	}
	return c
}

// Migration 0040 goes up, down and up again, and a file database
// writes a committed row to disk before the next step.
func TestMigrations_AIJournalUpAndDown(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	tables := []string{"ai_conversations", "ai_messages", "ai_tool_calls"}
	count := func() int {
		t.Helper()
		var n int
		if err := s.DB.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM sqlite_master WHERE name IN ('ai_conversations', 'ai_messages', 'ai_tool_calls',
				'idx_ai_conversations_case', 'idx_ai_conversations_job')`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if got := count(); got != 5 {
		t.Fatalf("after up: %d of 5 tables and indexes", got)
	}
	var triggers int
	if err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'trigger'`).Scan(&triggers); err != nil || triggers != 0 {
		t.Fatalf("triggers: %d (err %v)", triggers, err)
	}
	mustAIConversation(t, s, AIConversation{ID: "a"})
	if err := goose.DownTo(s.DB, "migrations", 39); err != nil {
		t.Fatalf("down to 0039: %v", err)
	}
	if got := count(); got != 0 {
		t.Fatalf("after down: %d tables and indexes left", got)
	}
	if err := goose.Up(s.DB, "migrations"); err != nil {
		t.Fatalf("up again: %v", err)
	}
	if got := count(); got != 5 {
		t.Fatalf("after up again: %d of 5", got)
	}
	for _, table := range tables {
		var n int
		if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&n); err != nil || n != 0 {
			t.Fatalf("table %s after up again: %d rows, %v", table, n, err)
		}
	}
}

// A committed "started" row must be on disk before the tool runs.
func TestStore_FileDatabaseSyncsEveryCommit(t *testing.T) {
	s := mustOpenStore(t)
	var sync int
	if err := s.DB.QueryRow(`PRAGMA synchronous`).Scan(&sync); err != nil {
		t.Fatal(err)
	}
	if sync != 2 {
		t.Fatalf("PRAGMA synchronous is %d, want 2 (FULL)", sync)
	}
	var mode string
	if err := s.DB.QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil || mode != "wal" {
		t.Fatalf("journal_mode %q (err %v)", mode, err)
	}
}

func TestAIConversations_InsertGetList(t *testing.T) {
	s := openCaseStore(t)
	ctx := context.Background()
	if _, err := s.AIConversations.Get(ctx, "nope"); !errors.Is(err, ErrAIConversationNotFound) {
		t.Fatalf("want ErrAIConversationNotFound, got %v", err)
	}
	old := time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)
	in := mustAIConversation(t, s, AIConversation{
		ID: "a", Kind: AIConvInvestigation, State: AIConvRunning, Task: "investigation", UserID: "auto", Role: "admin",
		ConnectionID: "c9", Model: "model-x", Effort: "high", CaseID: "case-1", JobKey: "case-1", ParentID: "p",
		CorrelationID: "corr", ActorName: "Assistant", CreatedAt: old,
	})
	mustAIConversation(t, s, AIConversation{ID: "b"})
	got := mustGetAIConversation(t, s, "a")
	if got.NextSeq != 1 || got.Turn != 0 || !got.CreatedAt.Equal(old) || !got.UpdatedAt.Equal(old) {
		t.Fatalf("defaults: %+v", got)
	}
	want := *in
	want.CreatedAt, want.UpdatedAt = got.CreatedAt, got.UpdatedAt
	if *got != want {
		t.Fatalf("round trip\n got %+v\nwant %+v", *got, want)
	}
	list, err := s.AIConversations.List(ctx)
	if err != nil || len(list) != 2 || list[0].ID != "a" || list[1].ID != "b" {
		t.Fatalf("list: %+v err %v", list, err)
	}
}

// Messages are numbered without gaps and stamped with their turn; a
// final reply ends the turn but leaves the conversation running.
func TestAIConversations_AppendNumbersAndTurns(t *testing.T) {
	s := openCaseStore(t)
	ctx := context.Background()
	r := s.AIConversations
	mustAIConversation(t, s, AIConversation{ID: "a"})

	if _, _, err := r.AppendUser(ctx, "nope", "", "hi", 0); !errors.Is(err, ErrAIConversationNotFound) {
		t.Fatalf("user message for a missing conversation: %v", err)
	}
	if _, err := r.AppendReply(ctx, "nope", "x", "", nil, 0, 0, AITurnAnswered); !errors.Is(err, ErrAIJournalStale) {
		t.Fatalf("reply for a missing conversation: %v", err)
	}

	seq, turn, err := r.AppendUser(ctx, "a", "It is 14:00.", "Who came by?", 2)
	if err != nil || seq != 1 || turn != 1 {
		t.Fatalf("first user message: seq %d turn %d err %v", seq, turn, err)
	}
	if c := mustGetAIConversation(t, s, "a"); c.State != AIConvRunning || c.Turn != 1 || c.NextSeq != 2 || c.TurnEnded != "" {
		t.Fatalf("after the user message: %+v", c)
	}
	calls := []AIToolCall{
		{CallID: "call_0", Name: "list_cameras", InputJSON: ""},
		{CallID: "call_1", Name: "speak", InputJSON: `{"text":"Hello"}`, Acts: true},
	}
	seq, err = r.AppendReply(ctx, "a", "Looking.", `{"reasoning":"r"}`, calls, 100, 10, "")
	if err != nil || seq != 2 {
		t.Fatalf("reply with calls: seq %d err %v", seq, err)
	}
	if c := mustGetAIConversation(t, s, "a"); c.State != AIConvRunning || c.TurnEnded != "" || c.InputTokens != 100 || c.OutputTokens != 10 {
		t.Fatalf("after a reply with calls: %+v", c)
	}
	if _, err = r.AppendReply(ctx, "a", "x", "", calls, 1, 1, AITurnAnswered); !errors.Is(err, ErrAIJournalStale) {
		t.Fatalf("a final reply with calls: %v", err)
	}
	seq, err = r.AppendReply(ctx, "a", "A van at 14:02.", "", nil, 200, 20, AITurnAnswered)
	if err != nil || seq != 3 {
		t.Fatalf("final reply: seq %d err %v (the refused reply must not have used a number)", seq, err)
	}
	c := mustGetAIConversation(t, s, "a")
	if c.State != AIConvRunning || c.TurnEnded != AITurnAnswered || c.InputTokens != 300 || c.OutputTokens != 30 || c.NextSeq != 4 {
		t.Fatalf("after the final reply: %+v", c)
	}
	if err = r.AddTokens(ctx, "a", 7, 3); err != nil {
		t.Fatal(err)
	}
	if err = r.AddTokens(ctx, "nope", 7, 3); !errors.Is(err, ErrAIConversationNotFound) {
		t.Fatalf("tokens for a missing conversation: %v", err)
	}

	seq, turn, err = r.AppendUser(ctx, "a", "", "And after that?", 0)
	if err != nil || seq != 4 || turn != 2 {
		t.Fatalf("second user message: seq %d turn %d err %v", seq, turn, err)
	}
	c = mustGetAIConversation(t, s, "a")
	if c.TurnEnded != "" || c.Turn != 2 || c.InputTokens != 307 || c.OutputTokens != 33 {
		t.Fatalf("after the second user message: %+v", c)
	}

	msgs, err := r.Messages(ctx, "a", 0)
	if err != nil || len(msgs) != 4 {
		t.Fatalf("messages: %d err %v", len(msgs), err)
	}
	for i, m := range msgs {
		if m.Seq != i+1 || m.CreatedAt.IsZero() || m.ConversationID != "a" {
			t.Fatalf("message %d: %+v", i, m)
		}
	}
	if m := msgs[0]; m.Role != "user" || m.Lead != "It is 14:00." || m.Text != "Who came by?" || m.Pictures != 2 || m.Turn != 1 {
		t.Fatalf("user message: %+v", m)
	}
	if m := msgs[1]; m.Role != "assistant" || m.Text != "Looking." || m.Replay != `{"reasoning":"r"}` || m.Turn != 1 {
		t.Fatalf("reply: %+v", m)
	}
	if msgs[2].Turn != 1 || msgs[3].Turn != 2 {
		t.Fatalf("turns: %d %d", msgs[2].Turn, msgs[3].Turn)
	}
	got, err := r.Calls(ctx, "a", 0)
	if err != nil || len(got) != 2 {
		t.Fatalf("calls: %d err %v", len(got), err)
	}
	if c := got[0]; c.Seq != 2 || c.Position != 0 || c.CallID != "call_0" || c.InputJSON != "{}" || c.State != AICallAsked || c.Acts ||
		!c.StartedAt.IsZero() || !c.FinishedAt.IsZero() {
		t.Fatalf("first call: %+v", c)
	}
	if c := got[1]; c.Position != 1 || c.Name != "speak" || c.InputJSON != `{"text":"Hello"}` || !c.Acts {
		t.Fatalf("second call: %+v", c)
	}
}

func TestAIConversations_CallSteps(t *testing.T) {
	s := openCaseStore(t)
	ctx := context.Background()
	r := s.AIConversations
	mustAIConversation(t, s, AIConversation{ID: "a"})
	if _, _, err := r.AppendUser(ctx, "a", "", "q", 0); err != nil {
		t.Fatal(err)
	}
	seq, err := r.AppendReply(ctx, "a", "", "", []AIToolCall{{CallID: "x", Name: "one"}, {CallID: "y", Name: "two"}}, 0, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC().Truncate(time.Millisecond)

	if err = r.StartCall(ctx, "a", seq, 0, at); err != nil {
		t.Fatalf("start: %v", err)
	}
	if err = r.StartCall(ctx, "a", seq, 0, at); !errors.Is(err, ErrAIJournalStale) {
		t.Fatalf("start twice: %v", err)
	}
	if err = r.StartCall(ctx, "a", seq, 9, at); !errors.Is(err, ErrAIJournalStale) {
		t.Fatalf("start of a call that does not exist: %v", err)
	}
	// From started.
	if err = r.FinishCall(ctx, "a", seq, 0, AICallOK, "three cameras", "Listed the cameras", 4, at.Add(time.Second)); err != nil {
		t.Fatalf("finish from started: %v", err)
	}
	if err = r.FinishCall(ctx, "a", seq, 0, AICallFailed, "again", "", 0, at); !errors.Is(err, ErrAIJournalStale) {
		t.Fatalf("finish twice: %v", err)
	}
	if err = r.StartCall(ctx, "a", seq, 0, at); !errors.Is(err, ErrAIJournalStale) {
		t.Fatalf("start of a finished call: %v", err)
	}
	open, err := r.OpenCalls(ctx, "a")
	if err != nil || len(open) != 1 || open[0].Position != 1 || open[0].State != AICallAsked {
		t.Fatalf("open calls: %+v err %v", open, err)
	}
	// From asked: it never ran.
	if err = r.FinishCall(ctx, "a", seq, 1, AICallNotRun, "not run", "", 0, at); err != nil {
		t.Fatalf("finish from asked: %v", err)
	}
	calls, _ := r.Calls(ctx, "a", 0)
	if c := calls[0]; c.State != AICallFinished || c.Outcome != AICallOK || c.ResultText != "three cameras" ||
		c.Summary != "Listed the cameras" || c.Pictures != 4 || !c.StartedAt.Equal(at) || !c.FinishedAt.Equal(at.Add(time.Second)) {
		t.Fatalf("finished call: %+v", c)
	}
	if c := calls[1]; c.State != AICallFinished || c.Outcome != AICallNotRun || !c.StartedAt.IsZero() || c.FinishedAt.IsZero() {
		t.Fatalf("call that never ran: %+v", c)
	}
	if open, _ = r.OpenCalls(ctx, "a"); len(open) != 0 {
		t.Fatalf("open calls after all finished: %+v", open)
	}
}

// Some servers number the calls of every reply from call_0.
func TestAIConversations_SameCallIDInTwoReplies(t *testing.T) {
	s := openCaseStore(t)
	ctx := context.Background()
	r := s.AIConversations
	mustAIConversation(t, s, AIConversation{ID: "a"})
	if _, _, err := r.AppendUser(ctx, "a", "", "q", 0); err != nil {
		t.Fatal(err)
	}
	first, err := r.AppendReply(ctx, "a", "", "", []AIToolCall{{CallID: "call_0", Name: "one"}}, 0, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	if err = r.CloseRound(ctx, "a", []AICallSettled{{Seq: first, Position: 0, Outcome: AICallOK, ResultText: "1"}}, AIConvRunning, ""); err != nil {
		t.Fatal(err)
	}
	second, err := r.AppendReply(ctx, "a", "", "", []AIToolCall{{CallID: "call_0", Name: "two"}}, 0, 0, "")
	if err != nil {
		t.Fatalf("second reply with the same call id: %v", err)
	}
	if err = r.StartCall(ctx, "a", second, 0, time.Now()); err != nil {
		t.Fatal(err)
	}
	calls, _ := r.Calls(ctx, "a", 0)
	if len(calls) != 2 || calls[0].State != AICallFinished || calls[0].ResultText != "1" || calls[1].State != AICallStarted || calls[1].Name != "two" {
		t.Fatalf("calls: %+v %+v", calls[0], calls[1])
	}
	// Only the newest reply's calls are open.
	open, _ := r.OpenCalls(ctx, "a")
	if len(open) != 1 || open[0].Seq != second {
		t.Fatalf("open: %+v", open)
	}
	if after, _ := r.Calls(ctx, "a", first); len(after) != 1 || after[0].Seq != second {
		t.Fatalf("calls after the first reply: %+v", after)
	}
}

func TestAIConversations_CloseRound(t *testing.T) {
	s := openCaseStore(t)
	ctx := context.Background()
	r := s.AIConversations
	mustAIConversation(t, s, AIConversation{ID: "a"})
	if _, _, err := r.AppendUser(ctx, "a", "", "q", 0); err != nil {
		t.Fatal(err)
	}
	seq, err := r.AppendReply(ctx, "a", "", "", []AIToolCall{
		{CallID: "x", Name: "one"}, {CallID: "y", Name: "siren", Acts: true}, {CallID: "z", Name: "three"},
	}, 0, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	if err = r.FinishCall(ctx, "a", seq, 0, AICallOK, "kept", "", 0, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err = r.StartCall(ctx, "a", seq, 1, time.Now()); err != nil {
		t.Fatal(err)
	}
	err = r.CloseRound(ctx, "a", []AICallSettled{
		{Seq: seq, Position: 0, Outcome: AICallUnknown, ResultText: "must not replace a stored result"},
		{Seq: seq, Position: 1, Outcome: AICallUnknown, ResultText: "may or may not have happened", Summary: "siren"},
		{Seq: seq, Position: 2, Outcome: AICallNotRun, ResultText: "not run"},
	}, AIConvInterrupted, AITurnSteps)
	if err != nil {
		t.Fatalf("close round: %v", err)
	}
	c := mustGetAIConversation(t, s, "a")
	if c.State != AIConvInterrupted || c.TurnEnded != AITurnSteps {
		t.Fatalf("conversation: %+v", c)
	}
	calls, _ := r.Calls(ctx, "a", 0)
	if calls[0].Outcome != AICallOK || calls[0].ResultText != "kept" {
		t.Fatalf("a finished call was changed: %+v", calls[0])
	}
	if calls[1].State != AICallFinished || calls[1].Outcome != AICallUnknown || calls[1].Summary != "siren" || calls[1].FinishedAt.IsZero() || calls[1].StartedAt.IsZero() {
		t.Fatalf("started call: %+v", calls[1])
	}
	if calls[2].State != AICallFinished || calls[2].Outcome != AICallNotRun {
		t.Fatalf("asked call: %+v", calls[2])
	}
	if open, _ := r.OpenCalls(ctx, "a"); len(open) != 0 {
		t.Fatalf("open after closing: %+v", open)
	}
	// Without a turn end, the stored one stays.
	if err = r.CloseRound(ctx, "a", nil, AIConvIdle, ""); err != nil {
		t.Fatal(err)
	}
	if c = mustGetAIConversation(t, s, "a"); c.State != AIConvIdle || c.TurnEnded != AITurnSteps {
		t.Fatalf("after closing with no turn end: %+v", c)
	}
	if err = r.CloseRound(ctx, "nope", nil, AIConvIdle, ""); !errors.Is(err, ErrAIConversationNotFound) {
		t.Fatalf("closing a missing conversation: %v", err)
	}
}

func TestAIConversations_StateClaimDelete(t *testing.T) {
	s := openCaseStore(t)
	ctx := context.Background()
	r := s.AIConversations
	mustAIConversation(t, s, AIConversation{ID: "a"})
	mustAIConversation(t, s, AIConversation{ID: "b"})

	if ok, err := r.Claim(ctx, "a", AIConvInterrupted, AIConvRunning); err != nil || ok {
		t.Fatalf("claim from the wrong state: %v %v", ok, err)
	}
	if c := mustGetAIConversation(t, s, "a"); c.State != AIConvIdle {
		t.Fatalf("state changed by a failed claim: %s", c.State)
	}
	if ok, err := r.Claim(ctx, "a", AIConvIdle, AIConvRunning); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	if ok, err := r.Claim(ctx, "a", AIConvIdle, AIConvRunning); err != nil || ok {
		t.Fatalf("second claim: %v %v", ok, err)
	}
	if ok, err := r.Claim(ctx, "nope", AIConvIdle, AIConvRunning); err != nil || ok {
		t.Fatalf("claim of a missing conversation: %v %v", ok, err)
	}
	if err := r.SetState(ctx, "a", AIConvInterrupted); err != nil {
		t.Fatal(err)
	}
	if c := mustGetAIConversation(t, s, "a"); c.State != AIConvInterrupted {
		t.Fatalf("state: %s", c.State)
	}
	if err := r.SetState(ctx, "nope", AIConvIdle); !errors.Is(err, ErrAIConversationNotFound) {
		t.Fatalf("state of a missing conversation: %v", err)
	}

	for _, id := range []string{"a", "b"} {
		if _, _, err := r.AppendUser(ctx, id, "", "q", 0); err != nil {
			t.Fatal(err)
		}
		if _, err := r.AppendReply(ctx, id, "", "", []AIToolCall{{CallID: "x", Name: "one"}}, 0, 0, ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.Delete(ctx, "nope"); err != nil {
		t.Fatalf("delete of a missing id: %v", err)
	}
	if err := r.Delete(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Get(ctx, "a"); !errors.Is(err, ErrAIConversationNotFound) {
		t.Fatalf("after delete: %v", err)
	}
	for table, want := range map[string]int{"ai_messages": 2, "ai_tool_calls": 1} {
		var n int
		if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&n); err != nil || n != want {
			t.Fatalf("%s: %d rows left, want %d (only b's), err %v", table, n, want, err)
		}
		if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table+" WHERE conversation_id = 'a'").Scan(&n); err != nil || n != 0 {
			t.Fatalf("%s: %d rows of the deleted conversation", table, n)
		}
	}
}

func TestAIConversations_FindNewest(t *testing.T) {
	s := openCaseStore(t)
	ctx := context.Background()
	r := s.AIConversations
	if c, err := r.FindForCase(ctx, AIConvCaseChat, "case-1", "u1"); c != nil || err != nil {
		t.Fatalf("none: %+v %v", c, err)
	}
	if c, err := r.FindByJob(ctx, AIConvInvestigation, "case-1"); c != nil || err != nil {
		t.Fatalf("none: %+v %v", c, err)
	}
	base := time.Now().UTC().Add(-time.Hour)
	mustAIConversation(t, s, AIConversation{ID: "old", Kind: AIConvCaseChat, CaseID: "case-1", UserID: "u1", CreatedAt: base})
	mustAIConversation(t, s, AIConversation{ID: "new", Kind: AIConvCaseChat, CaseID: "case-1", UserID: "u1", CreatedAt: base.Add(time.Minute)})
	mustAIConversation(t, s, AIConversation{ID: "other-user", Kind: AIConvCaseChat, CaseID: "case-1", UserID: "u2", CreatedAt: base.Add(2 * time.Minute)})
	mustAIConversation(t, s, AIConversation{ID: "other-kind", Kind: AIConvChat, CaseID: "case-1", UserID: "u1", CreatedAt: base.Add(3 * time.Minute)})
	mustAIConversation(t, s, AIConversation{ID: "inv-old", Kind: AIConvInvestigation, JobKey: "case-1", CreatedAt: base})
	// Same millisecond: the one inserted later is the newer.
	mustAIConversation(t, s, AIConversation{ID: "inv-new", Kind: AIConvInvestigation, JobKey: "case-1", CreatedAt: base})
	mustAIConversation(t, s, AIConversation{ID: "guard", Kind: AIConvGuard, JobKey: "case-1", CreatedAt: base.Add(time.Minute)})

	if c, err := r.FindForCase(ctx, AIConvCaseChat, "case-1", "u1"); err != nil || c == nil || c.ID != "new" {
		t.Fatalf("for case: %+v %v", c, err)
	}
	if c, err := r.FindByJob(ctx, AIConvInvestigation, "case-1"); err != nil || c == nil || c.ID != "inv-new" {
		t.Fatalf("by job: %+v %v", c, err)
	}
	if c, _ := r.FindByJob(ctx, AIConvInvestigation, "case-2"); c != nil {
		t.Fatalf("another job key: %+v", c)
	}
}

func TestAIConversations_SetCompacted(t *testing.T) {
	s := openCaseStore(t)
	ctx := context.Background()
	r := s.AIConversations
	mustAIConversation(t, s, AIConversation{ID: "a"})
	for i := 0; i < 2; i++ {
		if _, _, err := r.AppendUser(ctx, "a", "", "q", 0); err != nil {
			t.Fatal(err)
		}
		seq, err := r.AppendReply(ctx, "a", "", "", []AIToolCall{{CallID: "x", Name: "one"}}, 0, 0, "")
		if err != nil {
			t.Fatal(err)
		}
		if err = r.FinishCall(ctx, "a", seq, 0, AICallOK, "r", "", 0, time.Now()); err != nil {
			t.Fatal(err)
		}
		if _, err = r.AppendReply(ctx, "a", "done", "", nil, 0, 0, AITurnAnswered); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.SetCompacted(ctx, "a", "<earlier-work>...</earlier-work>", 3, `{"notes":"n"}`); err != nil {
		t.Fatal(err)
	}
	if err := r.SetCompacted(ctx, "nope", "x", 1, ""); !errors.Is(err, ErrAIConversationNotFound) {
		t.Fatalf("missing conversation: %v", err)
	}
	c := mustGetAIConversation(t, s, "a")
	if c.Compacted != "<earlier-work>...</earlier-work>" || c.CompactedSeq != 3 || c.KeptJSON != `{"notes":"n"}` {
		t.Fatalf("conversation: %+v", c)
	}
	msgs, err := r.Messages(ctx, "a", c.CompactedSeq)
	if err != nil || len(msgs) != 3 || msgs[0].Seq != 4 || msgs[0].Role != "user" || msgs[2].Seq != 6 {
		t.Fatalf("messages after the block: %+v err %v", msgs, err)
	}
	calls, err := r.Calls(ctx, "a", c.CompactedSeq)
	if err != nil || len(calls) != 1 || calls[0].Seq != 5 {
		t.Fatalf("calls after the block: %+v err %v", calls, err)
	}
}

// A message that was stored before a restart is not stored again.
func TestCaseMessages_AppendTwiceAddsNothing(t *testing.T) {
	s := openCaseStore(t)
	ctx := context.Background()
	mustCase(t, s, "c1")
	first := &CaseMessage{ID: "m1", CaseID: "c1", Role: "assistant", PartsJSON: `[{"text":"A van."}]`}
	if err := s.CaseMessages.Append(ctx, first); err != nil {
		t.Fatal(err)
	}
	again := &CaseMessage{ID: "m1", CaseID: "c1", Role: "assistant", PartsJSON: `[{"text":"Something else."}]`}
	if err := s.CaseMessages.Append(ctx, again); err != nil {
		t.Fatalf("append of a stored id: %v", err)
	}
	if err := s.CaseMessages.Append(ctx, &CaseMessage{ID: "m2", CaseID: "c1", Role: "user"}); err != nil {
		t.Fatal(err)
	}
	got, err := s.CaseMessages.ListByCase(ctx, "c1")
	if err != nil || len(got) != 2 || got[0].PartsJSON != `[{"text":"A van."}]` || got[1].Seq != 2 {
		t.Fatalf("messages: %+v err %v", got, err)
	}
}

func TestNotificationOutbox_CaseQueuedSince(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	targetID, eventID := mustInsertOutboxParents(t, s)
	at := time.Now().UTC().Truncate(time.Millisecond)
	if err := s.NotificationOutbox.Insert(ctx, &NotificationOutboxRow{
		ID: uuid.NewString(), TargetID: targetID, Kind: NotificationKindCase, CaseID: "case-1",
		PayloadJSON: `{"kind":"case"}`, CreatedAt: at,
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.NotificationOutbox.Insert(ctx, &NotificationOutboxRow{
		ID: uuid.NewString(), TargetID: targetID, EventID: eventID, PayloadJSON: `{}`, CreatedAt: at,
	}); err != nil {
		t.Fatal(err)
	}
	check := func(caseID string, since time.Time, want bool) {
		t.Helper()
		got, err := s.NotificationOutbox.CaseQueuedSince(ctx, caseID, since)
		if err != nil || got != want {
			t.Fatalf("case %q since %s: %v (err %v), want %v", caseID, since.Format(time.RFC3339Nano), got, err, want)
		}
	}
	check("case-1", at.Add(-time.Minute), true)
	check("case-1", at, true)
	check("case-1", at.Add(time.Millisecond), false)
	check("case-2", at.Add(-time.Minute), false)
	// An event row is never a notification about a case.
	check("", at.Add(-time.Minute), false)
	check(eventID, at.Add(-time.Minute), false)

	// Whatever became of it: a delivered row still counts.
	rows, err := s.NotificationOutbox.ClaimBatch(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if err := s.NotificationOutbox.MarkDelivered(ctx, row.ID); err != nil {
			t.Fatal(err)
		}
	}
	check("case-1", at, true)
}

// Deleting a conversation by SQL takes its rows along (foreign keys).
func TestAIConversations_CascadeOnAFileDatabase(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "recorder.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	mustAIConversation(t, s, AIConversation{ID: "a"})
	if _, _, err := s.AIConversations.AppendUser(ctx, "a", "", "q", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AIConversations.AppendReply(ctx, "a", "", "", []AIToolCall{{CallID: "x", Name: "one"}}, 0, 0, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.ExecContext(ctx, `DELETE FROM ai_conversations WHERE id = 'a'`); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := s.DB.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM ai_messages) + (SELECT COUNT(*) FROM ai_tool_calls)`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d rows left after the conversation was deleted (err %v)", n, err)
	}
}
