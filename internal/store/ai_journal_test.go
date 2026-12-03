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

// ---- kept conversations (0043) ----

// A new row is live whatever the caller set, and carries its title.
func TestAIConversations_InsertTitleAndLive(t *testing.T) {
	s := openCaseStore(t)
	in := mustAIConversation(t, s, AIConversation{ID: "a", Title: "Back gate", TitleBy: AITitleAuto})
	if !in.Live {
		t.Fatal("Insert did not mark the row live")
	}
	got := mustGetAIConversation(t, s, "a")
	if got.Title != "Back gate" || got.TitleBy != AITitleAuto || !got.Live || !got.LastMessageAt.IsZero() {
		t.Fatalf("round trip: %+v", got)
	}
}

func keptIDs(list []*AIConversation) string {
	out := ""
	for _, c := range list {
		out += c.ID + " "
	}
	return out
}

// ListKept: only plain chats, only that user's, only with that role;
// the one with the newest message first, a chat without a message by
// the time it was created.
func TestAIConversations_ListKept(t *testing.T) {
	s := openCaseStore(t)
	ctx := context.Background()
	base := time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)
	at := func(min int) time.Time { return base.Add(time.Duration(min) * time.Minute) }

	mustAIConversation(t, s, AIConversation{ID: "old-with-new-message", UserID: "u1", Role: "admin", CreatedAt: at(0)})
	mustAIConversation(t, s, AIConversation{ID: "middle-empty", UserID: "u1", Role: "admin", CreatedAt: at(10)})
	mustAIConversation(t, s, AIConversation{ID: "new-empty", UserID: "u1", Role: "admin", CreatedAt: at(20)})
	mustAIConversation(t, s, AIConversation{ID: "old-message", UserID: "u1", Role: "admin", CreatedAt: at(5), LastMessageAt: at(6)})
	mustAIConversation(t, s, AIConversation{ID: "other-user", UserID: "u2", Role: "admin", CreatedAt: at(1)})
	mustAIConversation(t, s, AIConversation{ID: "other-role", UserID: "u1", Role: "viewer", CreatedAt: at(2)})
	mustAIConversation(t, s, AIConversation{ID: "case-chat", Kind: AIConvCaseChat, UserID: "u1", Role: "admin", CaseID: "c", CreatedAt: at(3)})
	mustAIConversation(t, s, AIConversation{ID: "inbox", Kind: AIConvInbox, UserID: AIInboxUser, Role: "admin", JobKey: AIInboxJobKey, CreatedAt: at(4)})
	mustAIConversation(t, s, AIConversation{ID: "guard", Kind: AIConvGuard, UserID: "u1", Role: "admin", JobKey: "ev", CreatedAt: at(4)})

	// A message now is newer than everything above.
	if _, _, err := s.AIConversations.AppendUser(ctx, "old-with-new-message", "", "hello", 0); err != nil {
		t.Fatal(err)
	}
	got, err := s.AIConversations.ListKept(ctx, "u1", "admin")
	if err != nil {
		t.Fatal(err)
	}
	if ids := keptIDs(got); ids != "old-with-new-message new-empty middle-empty old-message " {
		t.Fatalf("u1 as admin: %s", ids)
	}
	if got[0].LastMessageAt.IsZero() || !got[3].LastMessageAt.Equal(at(6)) {
		t.Fatalf("last message times: %v %v", got[0].LastMessageAt, got[3].LastMessageAt)
	}
	if got, err := s.AIConversations.ListKept(ctx, "u1", "viewer"); err != nil || keptIDs(got) != "other-role " {
		t.Fatalf("u1 as viewer: %s err %v", keptIDs(got), err)
	}
	if got, err := s.AIConversations.ListKept(ctx, "u2", "admin"); err != nil || keptIDs(got) != "other-user " {
		t.Fatalf("u2: %s err %v", keptIDs(got), err)
	}
	if got, err := s.AIConversations.ListKept(ctx, "nobody", "admin"); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("nobody: %v err %v", got, err)
	}
	// List still has every row.
	if all, err := s.AIConversations.List(ctx); err != nil || len(all) != 9 {
		t.Fatalf("List: %d rows err %v", len(all), err)
	}
}

func TestAIConversations_Inbox(t *testing.T) {
	s := openCaseStore(t)
	ctx := context.Background()
	if _, err := s.AIConversations.Inbox(ctx); !errors.Is(err, ErrAIConversationNotFound) {
		t.Fatalf("no inbox yet: %v", err)
	}
	mustAIConversation(t, s, AIConversation{ID: "a-chat", UserID: "u1", Role: "admin", JobKey: AIInboxJobKey})
	if _, err := s.AIConversations.Inbox(ctx); !errors.Is(err, ErrAIConversationNotFound) {
		t.Fatalf("a chat is not the inbox: %v", err)
	}
	mustAIConversation(t, s, AIConversation{ID: "the-inbox", Kind: AIConvInbox, UserID: AIInboxUser, Role: "admin", JobKey: AIInboxJobKey})
	got, err := s.AIConversations.Inbox(ctx)
	if err != nil || got.ID != "the-inbox" || got.Kind != AIConvInbox {
		t.Fatalf("inbox: %+v err %v", got, err)
	}
}

// SetTitle writes always without onlyIfBy, and with it only while the
// title is by one of those.
func TestAIConversations_SetTitle(t *testing.T) {
	s := openCaseStore(t)
	ctx := context.Background()
	mustAIConversation(t, s, AIConversation{ID: "a"})
	before := mustGetAIConversation(t, s, "a").UpdatedAt
	title := func() string {
		c := mustGetAIConversation(t, s, "a")
		return c.Title + "/" + c.TitleBy
	}

	// The automatic title goes on a conversation without one, once.
	if ok, err := s.AIConversations.SetTitle(ctx, "a", "who was at", AITitleAuto, ""); err != nil || !ok || title() != "who was at/auto" {
		t.Fatalf("automatic: ok %v err %v title %s", ok, err, title())
	}
	if ok, err := s.AIConversations.SetTitle(ctx, "a", "again", AITitleAuto, ""); err != nil || ok || title() != "who was at/auto" {
		t.Fatalf("automatic twice: ok %v err %v title %s", ok, err, title())
	}
	// The model's replaces the automatic one.
	if ok, err := s.AIConversations.SetTitle(ctx, "a", "Visitors at the gate", AITitleModel, "", AITitleAuto); err != nil || !ok || title() != "Visitors at the gate/model" {
		t.Fatalf("model: ok %v err %v title %s", ok, err, title())
	}
	// A person renames it; the model does not write over that.
	if ok, err := s.AIConversations.SetTitle(ctx, "a", "Gate", AITitlePerson); err != nil || !ok || title() != "Gate/person" {
		t.Fatalf("person: ok %v err %v title %s", ok, err, title())
	}
	if ok, err := s.AIConversations.SetTitle(ctx, "a", "Model again", AITitleModel, "", AITitleAuto, AITitleModel); err != nil || ok || title() != "Gate/person" {
		t.Fatalf("model after a rename: ok %v err %v title %s", ok, err, title())
	}
	if ok, err := s.AIConversations.SetTitle(ctx, "a", "Gate 2", AITitlePerson); err != nil || !ok || title() != "Gate 2/person" {
		t.Fatalf("person again: ok %v err %v title %s", ok, err, title())
	}
	if after := mustGetAIConversation(t, s, "a").UpdatedAt; !after.Equal(before) {
		t.Fatalf("a title moved updated_at from %v to %v", before, after)
	}
	for _, only := range [][]string{nil, {AITitleAuto}} {
		if ok, err := s.AIConversations.SetTitle(ctx, "gone", "x", AITitlePerson, only...); !errors.Is(err, ErrAIConversationNotFound) || ok {
			t.Fatalf("a missing conversation (only %v): ok %v err %v", only, ok, err)
		}
	}
}

// SetLive false ends the provider's side: the token counts start again.
// Neither direction counts as activity.
func TestAIConversations_SetLive(t *testing.T) {
	s := openCaseStore(t)
	ctx := context.Background()
	old := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Millisecond)
	mustAIConversation(t, s, AIConversation{ID: "a", InputTokens: 900, OutputTokens: 80, CreatedAt: old})

	if err := s.AIConversations.SetLive(ctx, "a", false); err != nil {
		t.Fatal(err)
	}
	got := mustGetAIConversation(t, s, "a")
	if got.Live || got.InputTokens != 0 || got.OutputTokens != 0 || !got.UpdatedAt.Equal(old) {
		t.Fatalf("after closing: %+v", got)
	}
	if err := s.AIConversations.AddTokens(ctx, "a", 5, 6); err != nil {
		t.Fatal(err)
	}
	stamped := mustGetAIConversation(t, s, "a").UpdatedAt
	if err := s.AIConversations.SetLive(ctx, "a", true); err != nil {
		t.Fatal(err)
	}
	got = mustGetAIConversation(t, s, "a")
	if !got.Live || got.InputTokens != 5 || got.OutputTokens != 6 || !got.UpdatedAt.Equal(stamped) {
		t.Fatalf("after opening again: %+v", got)
	}
	if err := s.AIConversations.SetLive(ctx, "gone", false); !errors.Is(err, ErrAIConversationNotFound) {
		t.Fatalf("a missing conversation: %v", err)
	}
}

func TestAIConversations_Rehome(t *testing.T) {
	s := openCaseStore(t)
	ctx := context.Background()
	mustAIConversation(t, s, AIConversation{ID: "a", ConnectionID: "c1", Model: "m1", Effort: "low"})
	mustAIConversation(t, s, AIConversation{ID: "b", ConnectionID: "c1", Model: "m1"})
	for _, id := range []string{"a", "b"} {
		if _, _, err := s.AIConversations.AppendUser(ctx, id, "", "q", 0); err != nil {
			t.Fatal(err)
		}
		if _, err := s.AIConversations.AppendReply(ctx, id, "answer", "replay-"+id, nil, 1, 1, AITurnAnswered); err != nil {
			t.Fatal(err)
		}
	}
	replays := func(id string) string {
		msgs, err := s.AIConversations.Messages(ctx, id, 0)
		if err != nil {
			t.Fatal(err)
		}
		out := ""
		for _, m := range msgs {
			out += "[" + m.Replay + "]"
		}
		return out
	}

	// Another effort on the same model: what the model wants back stays.
	if err := s.AIConversations.Rehome(ctx, "a", "c1", "m1", "high", false); err != nil {
		t.Fatal(err)
	}
	got := mustGetAIConversation(t, s, "a")
	if got.ConnectionID != "c1" || got.Model != "m1" || got.Effort != "high" || replays("a") != "[][replay-a]" {
		t.Fatalf("without dropReplay: %+v %s", got, replays("a"))
	}
	// Another model: it goes, and only for this conversation.
	if err := s.AIConversations.Rehome(ctx, "a", "c2", "m2", "", true); err != nil {
		t.Fatal(err)
	}
	got = mustGetAIConversation(t, s, "a")
	if got.ConnectionID != "c2" || got.Model != "m2" || got.Effort != "" || replays("a") != "[][]" {
		t.Fatalf("with dropReplay: %+v %s", got, replays("a"))
	}
	if replays("b") != "[][replay-b]" {
		t.Fatalf("another conversation lost its replay: %s", replays("b"))
	}
	msgs, _ := s.AIConversations.Messages(ctx, "a", 0)
	if len(msgs) != 2 || msgs[1].Text != "answer" {
		t.Fatalf("the messages changed: %+v", msgs)
	}
	if err := s.AIConversations.Rehome(ctx, "gone", "c", "m", "", true); !errors.Is(err, ErrAIConversationNotFound) {
		t.Fatalf("a missing conversation: %v", err)
	}
}

func TestAIConversations_FirstUserText(t *testing.T) {
	s := openCaseStore(t)
	ctx := context.Background()
	mustAIConversation(t, s, AIConversation{ID: "a"})
	if got, err := s.AIConversations.FirstUserText(ctx, "a"); err != nil || got != "" {
		t.Fatalf("no message: %q err %v", got, err)
	}
	if got, err := s.AIConversations.FirstUserText(ctx, "gone"); err != nil || got != "" {
		t.Fatalf("no conversation: %q err %v", got, err)
	}
	for _, text := range []string{"who was at the gate?", "and yesterday?"} {
		if _, _, err := s.AIConversations.AppendUser(ctx, "a", "lead", text, 0); err != nil {
			t.Fatal(err)
		}
		if _, err := s.AIConversations.AppendReply(ctx, "a", "an answer", "", nil, 0, 0, AITurnAnswered); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := s.AIConversations.FirstUserText(ctx, "a"); err != nil || got != "who was at the gate?" {
		t.Fatalf("first text: %q err %v", got, err)
	}
}

// AppendUser and AppendReply both move last_message_at.
func TestAIConversations_LastMessageAt(t *testing.T) {
	s := openCaseStore(t)
	ctx := context.Background()
	mustAIConversation(t, s, AIConversation{ID: "a"})
	start := time.Now().UTC().Add(-time.Second)
	if _, _, err := s.AIConversations.AppendUser(ctx, "a", "", "q", 0); err != nil {
		t.Fatal(err)
	}
	first := mustGetAIConversation(t, s, "a").LastMessageAt
	if first.Before(start) {
		t.Fatalf("after the user message: %v", first)
	}
	if _, err := s.DB.ExecContext(ctx, `UPDATE ai_conversations SET last_message_at = ? WHERE id = 'a'`, FormatTime(start.Add(-time.Hour))); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AIConversations.AppendReply(ctx, "a", "answer", "", nil, 0, 0, AITurnAnswered); err != nil {
		t.Fatal(err)
	}
	if got := mustGetAIConversation(t, s, "a").LastMessageAt; got.Before(start) {
		t.Fatalf("after the reply: %v", got)
	}
}

// twoTurns makes a conversation with two finished turns: the first with
// a tool call that looked at two pictures, the second with one picture
// the person sent and a tool call that looked at one.
func twoTurns(t *testing.T, s *Store, id string) (secondUserSeq int) {
	t.Helper()
	ctx := context.Background()
	mustAIConversation(t, s, AIConversation{ID: id, UserID: "u1", Role: "admin"})
	c := s.AIConversations
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	turn := func(text string, sent [][]byte, seen [][]byte) int {
		t.Helper()
		userSeq, _, err := c.AppendUser(ctx, id, "lead", text, len(sent))
		must(err)
		_, err = c.AddPictures(ctx, id, userSeq, -1, sent)
		must(err)
		seq, err := c.AppendReply(ctx, id, "", "replay", []AIToolCall{{CallID: "c", Name: "look"}}, 10, 2, "")
		must(err)
		must(c.StartCall(ctx, id, seq, 0, time.Now()))
		must(c.FinishCall(ctx, id, seq, 0, AICallOK, "seen", "looked", len(seen), time.Now()))
		_, err = c.AddPictures(ctx, id, seq, 0, seen)
		must(err)
		_, err = c.AppendReply(ctx, id, "answer to "+text, "", nil, 10, 2, AITurnAnswered)
		must(err)
		must(c.CloseRound(ctx, id, nil, AIConvIdle, ""))
		return userSeq
	}
	turn("first", nil, [][]byte{[]byte("f1"), []byte("f2")})
	return turn("second", [][]byte{[]byte("mine-0"), []byte("mine-1")}, [][]byte{[]byte("s1")})
}

func TestAIConversations_DropLastTurn(t *testing.T) {
	s := openCaseStore(t)
	ctx := context.Background()
	c := s.AIConversations
	secondSeq := twoTurns(t, s, "a")
	twoTurns(t, s, "other")
	if secondSeq != 4 {
		t.Fatalf("the second turn begins at seq %d, want 4", secondSeq)
	}
	// Make the first turn's message older, to see last_message_at fall back to it.
	if _, err := s.DB.ExecContext(ctx, `UPDATE ai_messages SET created_at = '2026-12-01T08:00:00.000Z' WHERE conversation_id = 'a' AND seq <= 3`); err != nil {
		t.Fatal(err)
	}

	text, pictures, err := c.DropLastTurn(ctx, "a")
	if err != nil {
		t.Fatalf("drop: %v", err)
	}
	if text != "second" || len(pictures) != 2 || string(pictures[0]) != "mine-0" || string(pictures[1]) != "mine-1" {
		t.Fatalf("returned %q and %d pictures %q", text, len(pictures), pictures)
	}
	got := mustGetAIConversation(t, s, "a")
	if got.Turn != 1 || got.State != AIConvIdle || got.TurnEnded != AITurnAnswered || got.NextSeq != 7 {
		t.Fatalf("after the drop: %+v", got)
	}
	if want := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC); !got.LastMessageAt.Equal(want) {
		t.Fatalf("last_message_at %v, want %v", got.LastMessageAt, want)
	}
	msgs, _ := c.Messages(ctx, "a", 0)
	calls, _ := c.Calls(ctx, "a", 0)
	pics, _ := c.Pictures(ctx, "a")
	if len(msgs) != 3 || msgs[2].Text != "answer to first" || len(calls) != 1 || calls[0].Seq != 2 || len(pics) != 2 || pics[0].Seq != 2 {
		t.Fatalf("left: %d messages, %d calls, %d pictures", len(msgs), len(calls), len(pics))
	}
	// The other conversation is untouched.
	msgs, _ = c.Messages(ctx, "other", 0)
	pics, _ = c.Pictures(ctx, "other")
	if len(msgs) != 6 || len(pics) != 5 {
		t.Fatalf("the other conversation: %d messages, %d pictures", len(msgs), len(pics))
	}
	// The next message gets a number that was never used, and turn 2 again.
	seq, turn, err := c.AppendUser(ctx, "a", "", "second, again", 0)
	if err != nil || seq != 7 || turn != 2 {
		t.Fatalf("the message after the drop: seq %d turn %d err %v", seq, turn, err)
	}

	// Refused while it is answering.
	if _, _, err := c.DropLastTurn(ctx, "a"); !errors.Is(err, ErrAIJournalStale) {
		t.Fatalf("while running: %v", err)
	}
	if got := mustGetAIConversation(t, s, "a"); got.Turn != 2 || got.State != AIConvRunning {
		t.Fatalf("a refused drop changed the conversation: %+v", got)
	}
	// An interrupted turn can be dropped: that is what retry is for.
	if err := c.SetState(ctx, "a", AIConvInterrupted); err != nil {
		t.Fatal(err)
	}
	if text, pictures, err := c.DropLastTurn(ctx, "a"); err != nil || text != "second, again" || len(pictures) != 0 {
		t.Fatalf("an interrupted turn: %q %d err %v", text, len(pictures), err)
	}
	// Down to no turn at all, and then no further.
	if text, _, err := c.DropLastTurn(ctx, "a"); err != nil || text != "first" {
		t.Fatalf("the first turn: %q err %v", text, err)
	}
	got = mustGetAIConversation(t, s, "a")
	if got.Turn != 0 || !got.LastMessageAt.IsZero() {
		t.Fatalf("with no turn left: %+v", got)
	}
	if pics, _ := c.Pictures(ctx, "a"); len(pics) != 0 {
		t.Fatalf("%d pictures left", len(pics))
	}
	if _, _, err := c.DropLastTurn(ctx, "a"); !errors.Is(err, ErrAIJournalStale) {
		t.Fatalf("at turn 0: %v", err)
	}
	if _, _, err := c.DropLastTurn(ctx, "gone"); !errors.Is(err, ErrAIConversationNotFound) {
		t.Fatalf("a missing conversation: %v", err)
	}
}

// A turn the recorder ran to tell an outcome has no message to ask
// again; a dropped message that told an outcome leaves it untold.
func TestAIConversations_DropLastTurnAndOutcomes(t *testing.T) {
	s := openCaseStore(t)
	ctx := context.Background()
	c := s.AIConversations
	twoTurns(t, s, "a")
	mustApproval(t, s, AIApproval{ID: "late", State: AIApprovalDeclined, ConversationID: "a"})
	mustApproval(t, s, AIApproval{ID: "second", State: AIApprovalDeclined, ConversationID: "b"})
	mustApproval(t, s, AIApproval{ID: "elsewhere", State: AIApprovalDone, ConversationID: "elsewhere"})
	if err := s.AIApprovals.SetTold(ctx, []string{"late"}, 0); err == nil {
		t.Fatal("told by message 0")
	}
	// The recorder's own turn: no text, no picture.
	if _, _, err := c.AppendUser(ctx, "a", "[The recorder: done]", "", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := c.AppendReply(ctx, "a", "Good.", "", nil, 1, 1, AITurnAnswered); err != nil {
		t.Fatal(err)
	}
	if err := s.AIApprovals.SetTold(ctx, []string{"late"}, 7); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.DropLastTurn(ctx, "a"); !errors.Is(err, ErrAIJournalStale) {
		t.Fatalf("the recorder's own turn: %v", err)
	}
	if msgs, _ := c.Messages(ctx, "a", 0); len(msgs) != 8 || mustGetAIConversation(t, s, "a").Turn != 3 {
		t.Fatalf("a refused drop changed the conversation: %d messages", len(msgs))
	}
	if got, _ := s.AIApprovals.Get(ctx, "late"); !got.Told {
		t.Fatal("a refused drop left an outcome untold")
	}

	// A person's message that told an outcome: dropped, it is untold again.
	otherSeq := twoTurns(t, s, "b")
	mustApproval(t, s, AIApproval{ID: "early", State: AIApprovalDone, ConversationID: "b"})
	if err := s.AIApprovals.SetTold(ctx, []string{"early"}, 1); err != nil {
		t.Fatal(err)
	}
	if err := s.AIApprovals.SetTold(ctx, []string{"second", "elsewhere"}, otherSeq); err != nil {
		t.Fatal(err)
	}
	if text, _, err := c.DropLastTurn(ctx, "b"); err != nil || text != "second" {
		t.Fatalf("drop: %q err %v", text, err)
	}
	for id, want := range map[string]bool{"early": true, "second": false, "elsewhere": true, "late": true} {
		if got, _ := s.AIApprovals.Get(ctx, id); got.Told != want {
			t.Fatalf("%s told %v, want %v", id, got.Told, want)
		}
	}
	if got, _ := s.AIApprovals.Untold(ctx, "b"); approvalIDs(got) != "second " {
		t.Fatalf("untold: %s", approvalIDs(got))
	}
}

// A turn that the summary already stands for cannot be dropped.
func TestAIConversations_DropLastTurnAndCompaction(t *testing.T) {
	s := openCaseStore(t)
	ctx := context.Background()
	c := s.AIConversations
	secondSeq := twoTurns(t, s, "a")
	for _, seq := range []int{secondSeq, secondSeq + 2} {
		if err := c.SetCompacted(ctx, "a", "summary", seq, ""); err != nil {
			t.Fatal(err)
		}
		if _, _, err := c.DropLastTurn(ctx, "a"); !errors.Is(err, ErrAIJournalStale) {
			t.Fatalf("compacted up to %d, the turn begins at %d: %v", seq, secondSeq, err)
		}
	}
	if msgs, _ := c.Messages(ctx, "a", 0); len(msgs) != 6 {
		t.Fatalf("a refused drop removed messages: %d left", len(msgs))
	}
	if err := c.SetCompacted(ctx, "a", "summary", secondSeq-1, ""); err != nil {
		t.Fatal(err)
	}
	if text, _, err := c.DropLastTurn(ctx, "a"); err != nil || text != "second" {
		t.Fatalf("compacted up to just before the turn: %q err %v", text, err)
	}
}

func TestAIConversations_Pictures(t *testing.T) {
	s := openCaseStore(t)
	ctx := context.Background()
	c := s.AIConversations
	mustAIConversation(t, s, AIConversation{ID: "a"})
	mustAIConversation(t, s, AIConversation{ID: "b"})

	if ids, err := c.AddPictures(ctx, "a", 1, -1, nil); err != nil || ids == nil || len(ids) != 0 {
		t.Fatalf("no pictures: %v err %v", ids, err)
	}
	if _, err := c.AddPictures(ctx, "gone", 1, -1, [][]byte{[]byte("x")}); !errors.Is(err, ErrAIConversationNotFound) {
		t.Fatalf("a missing conversation: %v", err)
	}
	call, err := c.AddPictures(ctx, "a", 2, 1, [][]byte{[]byte("call-1")})
	if err != nil {
		t.Fatal(err)
	}
	sent, err := c.AddPictures(ctx, "a", 1, -1, [][]byte{[]byte("sent-0"), []byte("sent-1")})
	if err != nil || len(sent) != 2 || sent[0] == sent[1] {
		t.Fatalf("sent: %v err %v", sent, err)
	}
	// More for the same call go after the ones it has.
	more, err := c.AddPictures(ctx, "a", 2, 1, [][]byte{[]byte("call-1b")})
	if err != nil {
		t.Fatal(err)
	}
	first, err := c.AddPictures(ctx, "a", 2, 0, [][]byte{[]byte("call-0")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.AddPictures(ctx, "b", 1, -1, [][]byte{[]byte("b's")}); err != nil {
		t.Fatal(err)
	}

	list, err := c.Pictures(ctx, "a")
	if err != nil || len(list) != 5 {
		t.Fatalf("list: %d err %v", len(list), err)
	}
	want := []struct {
		id            string
		seq, pos, idx int
	}{{sent[0], 1, -1, 0}, {sent[1], 1, -1, 1}, {first[0], 2, 0, 0}, {call[0], 2, 1, 0}, {more[0], 2, 1, 1}}
	for i, w := range want {
		p := list[i]
		if p.ID != w.id || p.ConversationID != "a" || p.Seq != w.seq || p.Position != w.pos || p.Idx != w.idx || p.CreatedAt.IsZero() {
			t.Fatalf("picture %d: %+v, want %+v", i, p, w)
		}
	}
	if list, err := c.Pictures(ctx, "none"); err != nil || list == nil || len(list) != 0 {
		t.Fatalf("pictures of nothing: %v err %v", list, err)
	}

	if jpeg, err := c.PictureJPEG(ctx, "a", sent[1]); err != nil || string(jpeg) != "sent-1" {
		t.Fatalf("read: %q err %v", jpeg, err)
	}
	// A picture is only served within its own conversation.
	if _, err := c.PictureJPEG(ctx, "b", sent[1]); !errors.Is(err, ErrAIConversationNotFound) {
		t.Fatalf("another conversation's picture: %v", err)
	}
	if _, err := c.PictureJPEG(ctx, "a", "no-such"); !errors.Is(err, ErrAIConversationNotFound) {
		t.Fatalf("no such picture: %v", err)
	}
}

// A conversation keeps its newest AIChatPicturesKept pictures.
func TestAIConversations_PicturesAreTrimmed(t *testing.T) {
	s := openCaseStore(t)
	ctx := context.Background()
	c := s.AIConversations
	mustAIConversation(t, s, AIConversation{ID: "a"})
	mustAIConversation(t, s, AIConversation{ID: "b"})
	if _, err := c.AddPictures(ctx, "b", 1, -1, [][]byte{[]byte("b's")}); err != nil {
		t.Fatal(err)
	}
	four := func(seq int) [][]byte {
		out := [][]byte{}
		for i := 0; i < 4; i++ {
			out = append(out, []byte{byte(seq), byte(i)})
		}
		return out
	}
	var firstIDs []string
	for seq := 1; seq <= AIChatPicturesKept/4; seq++ {
		ids, err := c.AddPictures(ctx, "a", seq, 0, four(seq))
		if err != nil {
			t.Fatal(err)
		}
		if seq == 1 {
			firstIDs = ids
		}
	}
	if list, _ := c.Pictures(ctx, "a"); len(list) != AIChatPicturesKept || list[0].ID != firstIDs[0] {
		t.Fatalf("at the limit: %d pictures", len(list))
	}
	// Three more: the three oldest go.
	last := AIChatPicturesKept/4 + 1
	if _, err := c.AddPictures(ctx, "a", last, -1, four(last)[:3]); err != nil {
		t.Fatal(err)
	}
	list, _ := c.Pictures(ctx, "a")
	if len(list) != AIChatPicturesKept {
		t.Fatalf("over the limit: %d pictures", len(list))
	}
	if list[0].ID != firstIDs[3] || list[0].Seq != 1 || list[0].Idx != 3 || list[len(list)-1].Seq != last {
		t.Fatalf("what was kept: first %+v last %+v", list[0], list[len(list)-1])
	}
	for _, gone := range firstIDs[:3] {
		if _, err := c.PictureJPEG(ctx, "a", gone); !errors.Is(err, ErrAIConversationNotFound) {
			t.Fatalf("a trimmed picture is still there: %v", err)
		}
	}
	if list, _ := c.Pictures(ctx, "b"); len(list) != 1 {
		t.Fatalf("the other conversation has %d pictures", len(list))
	}
}

// Delete takes the conversation's pictures and requests along, and
// nobody else's; so does deleting the row by SQL for the pictures.
func TestAIConversations_DeleteTakesPicturesAndApprovals(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	c := s.AIConversations
	for _, id := range []string{"a", "b", "by-sql"} {
		mustAIConversation(t, s, AIConversation{ID: id})
		if _, err := c.AddPictures(ctx, id, 1, -1, [][]byte{[]byte("x"), []byte("y")}); err != nil {
			t.Fatal(err)
		}
		if err := s.AIApprovals.Insert(ctx, &AIApproval{
			ID: "ap-" + id, Action: AIApprovalInstall, ModelID: "m", Reason: "r", ConversationID: id, AskedBy: "copilot:m",
			ExpiresAt: time.Now().Add(time.Hour),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Delete(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if list, _ := c.Pictures(ctx, "a"); len(list) != 0 {
		t.Fatalf("%d pictures left after Delete", len(list))
	}
	if _, err := s.AIApprovals.Get(ctx, "ap-a"); !errors.Is(err, ErrAIApprovalNotFound) {
		t.Fatalf("the request after Delete: %v", err)
	}
	if list, _ := c.Pictures(ctx, "b"); len(list) != 2 {
		t.Fatalf("the other conversation has %d pictures", len(list))
	}
	if _, err := s.AIApprovals.Get(ctx, "ap-b"); err != nil {
		t.Fatalf("the other conversation's request: %v", err)
	}
	if _, err := s.DB.ExecContext(ctx, `DELETE FROM ai_conversations WHERE id = 'by-sql'`); err != nil {
		t.Fatal(err)
	}
	if list, _ := c.Pictures(ctx, "by-sql"); len(list) != 0 {
		t.Fatalf("%d pictures left after the row was deleted by SQL", len(list))
	}
}

// Why a turn failed is kept on the conversation and cleared by the
// next message.
func TestAIConversationTurnError(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	c := &AIConversation{ID: "c-err", Kind: AIConvChat, State: AIConvIdle, Task: "copilot", ConnectionID: "x", Model: "m"}
	if err := s.AIConversations.Insert(ctx, c); err != nil {
		t.Fatal(err)
	}
	if err := s.AIConversations.SetTurnError(ctx, c.ID, "It failed."); err != nil {
		t.Fatal(err)
	}
	got, err := s.AIConversations.Get(ctx, c.ID)
	if err != nil || got.TurnError != "It failed." {
		t.Fatalf("got %v %v", got, err)
	}
	if _, _, err := s.AIConversations.AppendUser(ctx, c.ID, "", "again", 0); err != nil {
		t.Fatal(err)
	}
	if got, err = s.AIConversations.Get(ctx, c.ID); err != nil || got.TurnError != "" {
		t.Fatalf("not cleared: %v %v", got, err)
	}
}
