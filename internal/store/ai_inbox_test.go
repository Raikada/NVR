package store

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

var inboxT0 = time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)

func inboxAt(min int) time.Time { return inboxT0.Add(time.Duration(min) * time.Minute) }

func mustQuestion(t *testing.T, s *Store, q AIQuestion) *AIQuestion {
	t.Helper()
	if q.Text == "" {
		q.Text = "Who is this?"
	}
	if q.Topic == "" {
		q.Topic = "topic-" + q.ID
	}
	if q.AskedBy == "" {
		q.AskedBy = "watch:m"
	}
	if err := s.AIQuestions.Insert(context.Background(), &q); err != nil {
		t.Fatalf("insert question: %v", err)
	}
	return &q
}

func questionIDs(list []*AIQuestion) string {
	out := ""
	for _, q := range list {
		out += q.ID + " "
	}
	return out
}

func TestAIQuestions_InsertGet(t *testing.T) {
	s := openCaseStore(t)
	ctx := context.Background()
	if _, err := s.AIQuestions.Get(ctx, "nope"); !errors.Is(err, ErrAIQuestionNotFound) {
		t.Fatalf("a missing question: %v", err)
	}
	// What Insert fills in.
	before := time.Now().UTC().Add(-time.Second)
	bare := &AIQuestion{Text: "Is the side gate meant to be open at night?", Topic: "gate-open", AskedBy: "investigation:m"}
	if err := s.AIQuestions.Insert(ctx, bare); err != nil {
		t.Fatal(err)
	}
	if bare.ID == "" || bare.State != AIQuestionOpen || bare.AskedAt.Before(before) || bare.Choices == nil {
		t.Fatalf("filled in: %+v", bare)
	}
	got, err := s.AIQuestions.Get(ctx, bare.ID)
	if err != nil || got.State != AIQuestionOpen || got.Choices == nil || len(got.Choices) != 0 || !got.ClosedAt.IsZero() ||
		got.AnswerSeq != 0 || got.AboutKind != "" {
		t.Fatalf("read back: %+v err %v", got, err)
	}
	// Everything given is kept.
	full := mustQuestion(t, s, AIQuestion{
		ID: "q1", Text: "Who is this?", Choices: []string{"Family", "A visitor"}, AboutKind: "profile", AboutID: "p1",
		Topic: "who:p1", AskedBy: "watch:m", CorrelationID: "corr", AskedAt: inboxAt(0),
	})
	got, err = s.AIQuestions.Get(ctx, "q1")
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != full.ID || got.Text != "Who is this?" || len(got.Choices) != 2 || got.Choices[1] != "A visitor" ||
		got.AboutKind != "profile" || got.AboutID != "p1" || got.Topic != "who:p1" || got.AskedBy != "watch:m" ||
		got.CorrelationID != "corr" || !got.AskedAt.Equal(inboxAt(0)) {
		t.Fatalf("round trip: %+v", got)
	}
	if err := s.AIQuestions.Insert(ctx, &AIQuestion{ID: "q1", Text: "t", Topic: "t", AskedBy: "a"}); err == nil {
		t.Fatal("the same id was stored twice")
	}
}

// Every change of state starts from open and happens once.
func TestAIQuestions_StateChangesOnlyFromOpen(t *testing.T) {
	s := openCaseStore(t)
	ctx := context.Background()
	q := s.AIQuestions
	for _, id := range []string{"answered", "dismissed", "withdrawn", "expired"} {
		mustQuestion(t, s, AIQuestion{ID: id, AskedAt: inboxAt(0)})
	}
	if ok, err := q.Answer(ctx, "answered", "That is Sam the gardener.", "u1", inboxAt(5)); err != nil || !ok {
		t.Fatalf("answer: ok %v err %v", ok, err)
	}
	for _, state := range []string{AIQuestionDismissed, AIQuestionWithdrawn, AIQuestionExpired} {
		if ok, err := q.Close(ctx, state, state, "why "+state, inboxAt(6)); err != nil || !ok {
			t.Fatalf("close as %s: ok %v err %v", state, ok, err)
		}
	}
	got, _ := q.Get(ctx, "answered")
	if got.State != AIQuestionAnswered || got.Answer != "That is Sam the gardener." || got.AnsweredBy != "u1" ||
		!got.ClosedAt.Equal(inboxAt(5)) || got.ClosedWhy != "" || got.AnswerSeq != 0 {
		t.Fatalf("answered: %+v", got)
	}
	got, _ = q.Get(ctx, "withdrawn")
	if got.State != AIQuestionWithdrawn || got.ClosedWhy != "why withdrawn" || !got.ClosedAt.Equal(inboxAt(6)) || got.Answer != "" {
		t.Fatalf("withdrawn: %+v", got)
	}

	// From any closed state, nothing changes any more.
	for _, id := range []string{"answered", "dismissed", "withdrawn", "expired"} {
		before, _ := q.Get(ctx, id)
		if ok, err := q.Answer(ctx, id, "a second answer", "u2", inboxAt(9)); err != nil || ok {
			t.Fatalf("answering %s again: ok %v err %v", id, ok, err)
		}
		for _, state := range []string{AIQuestionDismissed, AIQuestionWithdrawn, AIQuestionExpired} {
			if ok, err := q.Close(ctx, id, state, "again", inboxAt(9)); err != nil || ok {
				t.Fatalf("closing %s as %s: ok %v err %v", id, state, ok, err)
			}
		}
		after, _ := q.Get(ctx, id)
		if after.State != before.State || after.Answer != before.Answer || after.AnsweredBy != before.AnsweredBy ||
			after.ClosedWhy != before.ClosedWhy || !after.ClosedAt.Equal(before.ClosedAt) {
			t.Fatalf("%s changed after it was closed:\n%+v\n%+v", id, before, after)
		}
	}

	// A question cannot be closed to a state that is not a closing one.
	mustQuestion(t, s, AIQuestion{ID: "still-open"})
	for _, state := range []string{AIQuestionOpen, AIQuestionAnswered, "", "done"} {
		if ok, err := q.Close(ctx, "still-open", state, "", inboxAt(9)); err == nil || ok {
			t.Fatalf("closed as %q: ok %v", state, ok)
		}
		if _, err := q.CloseAbout(ctx, "", "", state, "", inboxAt(9)); err == nil {
			t.Fatalf("CloseAbout as %q was accepted", state)
		}
	}
	if got, _ := q.Get(ctx, "still-open"); got.State != AIQuestionOpen {
		t.Fatalf("a refused close changed the question: %+v", got)
	}
	if ok, err := q.Answer(ctx, "nope", "a", "u", inboxAt(1)); !errors.Is(err, ErrAIQuestionNotFound) || ok {
		t.Fatalf("answering a missing question: ok %v err %v", ok, err)
	}
	if ok, err := q.Close(ctx, "nope", AIQuestionDismissed, "", inboxAt(1)); !errors.Is(err, ErrAIQuestionNotFound) || ok {
		t.Fatalf("closing a missing question: ok %v err %v", ok, err)
	}
}

func TestAIQuestions_Lists(t *testing.T) {
	s := openCaseStore(t)
	ctx := context.Background()
	q := s.AIQuestions
	for name, list := range map[string]func() ([]*AIQuestion, error){
		"All":         func() ([]*AIQuestion, error) { return q.All(ctx) },
		"Open":        func() ([]*AIQuestion, error) { return q.Open(ctx) },
		"Undelivered": func() ([]*AIQuestion, error) { return q.Undelivered(ctx) },
	} {
		if got, err := list(); err != nil || got == nil || len(got) != 0 {
			t.Fatalf("%s on an empty table: %v err %v", name, got, err)
		}
	}
	mustQuestion(t, s, AIQuestion{ID: "c", AskedAt: inboxAt(30)})
	mustQuestion(t, s, AIQuestion{ID: "a", AskedAt: inboxAt(10)})
	mustQuestion(t, s, AIQuestion{ID: "b", AskedAt: inboxAt(20)})
	mustQuestion(t, s, AIQuestion{ID: "d", AskedAt: inboxAt(40)})
	if _, err := q.Close(ctx, "b", AIQuestionDismissed, "", inboxAt(50)); err != nil {
		t.Fatal(err)
	}
	if got, _ := q.All(ctx); questionIDs(got) != "a b c d " {
		t.Fatalf("All: %s", questionIDs(got))
	}
	if got, _ := q.Open(ctx); questionIDs(got) != "a c d " {
		t.Fatalf("Open: %s", questionIDs(got))
	}
	// CountSince counts every state, from since on.
	for since, want := range map[int]int{0: 4, 20: 3, 21: 2, 41: 0} {
		if n, err := q.CountSince(ctx, inboxAt(since)); err != nil || n != want {
			t.Fatalf("CountSince %d: %d err %v, want %d", since, n, err, want)
		}
	}
}

func TestAIQuestions_NewestByTopic(t *testing.T) {
	s := openCaseStore(t)
	ctx := context.Background()
	q := s.AIQuestions
	if got, err := q.NewestByTopic(ctx, "who:p1", time.Time{}); err != nil || got != nil {
		t.Fatalf("no question: %+v err %v", got, err)
	}
	mustQuestion(t, s, AIQuestion{ID: "old", Topic: "who:p1", AskedAt: inboxAt(0)})
	mustQuestion(t, s, AIQuestion{ID: "new", Topic: "who:p1", AskedAt: inboxAt(60)})
	mustQuestion(t, s, AIQuestion{ID: "other", Topic: "who:p2", AskedAt: inboxAt(90)})
	// A closed question still counts: that is how "never twice" works.
	if _, err := q.Close(ctx, "new", AIQuestionDismissed, "", inboxAt(61)); err != nil {
		t.Fatal(err)
	}
	if got, err := q.NewestByTopic(ctx, "who:p1", time.Time{}); err != nil || got == nil || got.ID != "new" || got.State != AIQuestionDismissed {
		t.Fatalf("newest: %+v err %v", got, err)
	}
	if got, _ := q.NewestByTopic(ctx, "who:p1", inboxAt(60)); got == nil || got.ID != "new" {
		t.Fatalf("since the moment it was asked: %+v", got)
	}
	if got, err := q.NewestByTopic(ctx, "who:p1", inboxAt(61)); err != nil || got != nil {
		t.Fatalf("since after it was asked: %+v err %v", got, err)
	}
	if got, _ := q.NewestByTopic(ctx, "who:p3", time.Time{}); got != nil {
		t.Fatalf("another topic: %+v", got)
	}
}

func TestAIQuestions_OpenAboutAndCloseAbout(t *testing.T) {
	s := openCaseStore(t)
	ctx := context.Background()
	q := s.AIQuestions
	if got, err := q.OpenAbout(ctx, "profile", "p1"); err != nil || got != nil {
		t.Fatalf("no question: %+v err %v", got, err)
	}
	mustQuestion(t, s, AIQuestion{ID: "p1-second", AboutKind: "profile", AboutID: "p1", AskedAt: inboxAt(20)})
	mustQuestion(t, s, AIQuestion{ID: "p1-first", AboutKind: "profile", AboutID: "p1", AskedAt: inboxAt(10)})
	mustQuestion(t, s, AIQuestion{ID: "p1-closed", AboutKind: "profile", AboutID: "p1", AskedAt: inboxAt(5)})
	mustQuestion(t, s, AIQuestion{ID: "p2", AboutKind: "profile", AboutID: "p2", AskedAt: inboxAt(1)})
	mustQuestion(t, s, AIQuestion{ID: "camera-p1", AboutKind: "camera", AboutID: "p1", AskedAt: inboxAt(2)})
	mustQuestion(t, s, AIQuestion{ID: "about-nothing", AskedAt: inboxAt(3)})
	if _, err := q.Answer(ctx, "p1-closed", "a", "u1", inboxAt(6)); err != nil {
		t.Fatal(err)
	}

	if got, err := q.OpenAbout(ctx, "profile", "p1"); err != nil || got == nil || got.ID != "p1-first" {
		t.Fatalf("open about p1: %+v err %v", got, err)
	}
	if got, _ := q.OpenAbout(ctx, "event", "p1"); got != nil {
		t.Fatalf("another kind with the same id: %+v", got)
	}

	ids, err := q.CloseAbout(ctx, "profile", "p1", AIQuestionWithdrawn, "The profile was removed.", inboxAt(30))
	if err != nil || len(ids) != 2 || ids[0] != "p1-first" || ids[1] != "p1-second" {
		t.Fatalf("close about p1: %v err %v", ids, err)
	}
	for _, id := range ids {
		got, _ := q.Get(ctx, id)
		if got.State != AIQuestionWithdrawn || got.ClosedWhy != "The profile was removed." || !got.ClosedAt.Equal(inboxAt(30)) {
			t.Fatalf("%s after CloseAbout: %+v", id, got)
		}
	}
	if got, _ := q.Get(ctx, "p1-closed"); got.State != AIQuestionAnswered || got.ClosedWhy != "" {
		t.Fatalf("the answered one was closed again: %+v", got)
	}
	if got, _ := q.Open(ctx); questionIDs(got) != "p2 camera-p1 about-nothing " {
		t.Fatalf("still open: %s", questionIDs(got))
	}
	if got, _ := q.OpenAbout(ctx, "profile", "p1"); got != nil {
		t.Fatalf("open about p1 after CloseAbout: %+v", got)
	}
	// A second time there is nothing left to close.
	if ids, err := q.CloseAbout(ctx, "profile", "p1", AIQuestionWithdrawn, "", inboxAt(31)); err != nil || ids == nil || len(ids) != 0 {
		t.Fatalf("close about p1 again: %v err %v", ids, err)
	}
}

// An answer waits until an inbox message has given it to the assistant.
func TestAIQuestions_UndeliveredAndSetDelivered(t *testing.T) {
	s := openCaseStore(t)
	ctx := context.Background()
	q := s.AIQuestions
	for i, id := range []string{"first-asked", "second-asked", "open", "dismissed", "third-asked"} {
		mustQuestion(t, s, AIQuestion{ID: id, AskedAt: inboxAt(i)})
	}
	// Answered in another order than asked.
	for _, a := range []struct {
		id string
		at int
	}{{"second-asked", 10}, {"third-asked", 11}, {"first-asked", 12}} {
		if ok, err := q.Answer(ctx, a.id, "yes", "u1", inboxAt(a.at)); err != nil || !ok {
			t.Fatalf("answer %s: ok %v err %v", a.id, ok, err)
		}
	}
	if _, err := q.Close(ctx, "dismissed", AIQuestionDismissed, "", inboxAt(13)); err != nil {
		t.Fatal(err)
	}
	if got, _ := q.Undelivered(ctx); questionIDs(got) != "second-asked third-asked first-asked " {
		t.Fatalf("undelivered: %s", questionIDs(got))
	}
	if err := q.SetDelivered(ctx, nil, 7); err != nil {
		t.Fatalf("delivering nothing: %v", err)
	}
	if err := q.SetDelivered(ctx, []string{"second-asked", "first-asked", "no-such"}, 7); err != nil {
		t.Fatal(err)
	}
	if got, _ := q.Undelivered(ctx); questionIDs(got) != "third-asked " {
		t.Fatalf("undelivered after delivery: %s", questionIDs(got))
	}
	for id, want := range map[string]int{"first-asked": 7, "second-asked": 7, "third-asked": 0, "open": 0, "dismissed": 0} {
		if got, _ := q.Get(ctx, id); got.AnswerSeq != want {
			t.Fatalf("%s: answer_seq %d, want %d", id, got.AnswerSeq, want)
		}
	}
}

// ---- approvals ----

func mustApproval(t *testing.T, s *Store, a AIApproval) *AIApproval {
	t.Helper()
	if a.Action == "" {
		a.Action = AIApprovalInstall
	}
	if a.ModelID == "" {
		a.ModelID = "sface"
	}
	if a.Reason == "" {
		a.Reason = "To recognise faces without sending pictures anywhere."
	}
	if a.ConversationID == "" {
		a.ConversationID = "conv-1"
	}
	if a.AskedBy == "" {
		a.AskedBy = "copilot:m"
	}
	if a.AskedAt.IsZero() {
		a.AskedAt = inboxAt(0)
	}
	if a.ExpiresAt.IsZero() {
		a.ExpiresAt = a.AskedAt.Add(24 * time.Hour)
	}
	if err := s.AIApprovals.Insert(context.Background(), &a); err != nil {
		t.Fatalf("insert approval: %v", err)
	}
	return &a
}

func approvalIDs(list []*AIApproval) string {
	out := ""
	for _, a := range list {
		out += a.ID + " "
	}
	return out
}

func TestAIApprovals_InsertGetLists(t *testing.T) {
	s := openCaseStore(t)
	ctx := context.Background()
	r := s.AIApprovals
	if _, err := r.Get(ctx, "nope"); !errors.Is(err, ErrAIApprovalNotFound) {
		t.Fatalf("a missing request: %v", err)
	}
	if got, err := r.ForConversation(ctx, "conv-1"); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("no requests: %v err %v", got, err)
	}
	if got, err := r.InState(ctx, AIApprovalPending); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("none pending: %v err %v", got, err)
	}

	before := time.Now().UTC().Add(-time.Second)
	bare := &AIApproval{Action: AIApprovalRemove, ModelID: "yolo", Reason: "r", ConversationID: "conv-2", AskedBy: "copilot:m", ExpiresAt: time.Now().Add(time.Hour)}
	if err := r.Insert(ctx, bare); err != nil {
		t.Fatal(err)
	}
	if bare.ID == "" || bare.State != AIApprovalPending || bare.AskedAt.Before(before) {
		t.Fatalf("filled in: %+v", bare)
	}
	full := mustApproval(t, s, AIApproval{ID: "a1", CorrelationID: "corr", AskedAt: inboxAt(5)})
	got, err := r.Get(ctx, "a1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Action != AIApprovalInstall || got.ModelID != "sface" || got.Reason != full.Reason || got.State != AIApprovalPending ||
		got.ConversationID != "conv-1" || got.AskedBy != "copilot:m" || got.CorrelationID != "corr" || got.DecidedBy != "" ||
		got.Detail != "" || got.Told || !got.AskedAt.Equal(inboxAt(5)) || !got.ExpiresAt.Equal(inboxAt(5).Add(24*time.Hour)) ||
		!got.DecidedAt.IsZero() || !got.FinishedAt.IsZero() {
		t.Fatalf("round trip: %+v", got)
	}
	mustApproval(t, s, AIApproval{ID: "a0", AskedAt: inboxAt(1)})
	mustApproval(t, s, AIApproval{ID: "a2", AskedAt: inboxAt(9), State: AIApprovalDeclined})
	if got, _ := r.ForConversation(ctx, "conv-1"); approvalIDs(got) != "a0 a1 a2 " {
		t.Fatalf("for the conversation: %s", approvalIDs(got))
	}
	if got, _ := r.ForConversation(ctx, "conv-2"); len(got) != 1 || got[0].ID != bare.ID {
		t.Fatalf("for the other conversation: %s", approvalIDs(got))
	}
	if got, _ := r.InState(ctx, AIApprovalPending); len(got) != 3 || got[0].ID != "a0" || got[1].ID != "a1" || got[2].ID != bare.ID {
		t.Fatalf("pending: %s", approvalIDs(got))
	}
	if got, _ := r.InState(ctx, AIApprovalDeclined); approvalIDs(got) != "a2 " {
		t.Fatalf("declined: %s", approvalIDs(got))
	}
}

func TestAIApprovals_NewestFor(t *testing.T) {
	s := openCaseStore(t)
	ctx := context.Background()
	r := s.AIApprovals
	if got, err := r.NewestFor(ctx, AIApprovalInstall, "sface", time.Time{}); err != nil || got != nil {
		t.Fatalf("no request: %+v err %v", got, err)
	}
	mustApproval(t, s, AIApproval{ID: "old", AskedAt: inboxAt(0), State: AIApprovalDeclined})
	mustApproval(t, s, AIApproval{ID: "new", AskedAt: inboxAt(60), ConversationID: "conv-9"})
	mustApproval(t, s, AIApproval{ID: "remove", Action: AIApprovalRemove, AskedAt: inboxAt(90)})
	mustApproval(t, s, AIApproval{ID: "other-model", ModelID: "yolo", AskedAt: inboxAt(91)})
	if got, _ := r.NewestFor(ctx, AIApprovalInstall, "sface", time.Time{}); got == nil || got.ID != "new" {
		t.Fatalf("newest install of sface: %+v", got)
	}
	if got, _ := r.NewestFor(ctx, AIApprovalInstall, "sface", inboxAt(60)); got == nil || got.ID != "new" {
		t.Fatalf("since the moment it was asked: %+v", got)
	}
	if got, err := r.NewestFor(ctx, AIApprovalInstall, "sface", inboxAt(61)); err != nil || got != nil {
		t.Fatalf("since after it was asked: %+v err %v", got, err)
	}
	if got, _ := r.NewestFor(ctx, AIApprovalRemove, "sface", time.Time{}); got == nil || got.ID != "remove" {
		t.Fatalf("newest removal of sface: %+v", got)
	}
	if got, _ := r.NewestFor(ctx, AIApprovalRemove, "yolo", time.Time{}); got != nil {
		t.Fatalf("a removal nobody asked for: %+v", got)
	}
}

// Decide works once, on a pending request, before it expires.
func TestAIApprovals_Decide(t *testing.T) {
	s := openCaseStore(t)
	ctx := context.Background()
	r := s.AIApprovals
	expires := inboxAt(60)
	mustApproval(t, s, AIApproval{ID: "approve", ExpiresAt: expires})
	mustApproval(t, s, AIApproval{ID: "decline", ExpiresAt: expires})
	mustApproval(t, s, AIApproval{ID: "late", ExpiresAt: expires})
	mustApproval(t, s, AIApproval{ID: "at-the-minute", ExpiresAt: expires})

	if ok, err := r.Decide(ctx, "approve", AIApprovalWorking, "u1", inboxAt(10)); err != nil || !ok {
		t.Fatalf("approve: ok %v err %v", ok, err)
	}
	got, _ := r.Get(ctx, "approve")
	if got.State != AIApprovalWorking || got.DecidedBy != "u1" || !got.DecidedAt.Equal(inboxAt(10)) || !got.FinishedAt.IsZero() {
		t.Fatalf("approved: %+v", got)
	}
	if ok, err := r.Decide(ctx, "decline", AIApprovalDeclined, "u2", inboxAt(11)); err != nil || !ok {
		t.Fatalf("decline: ok %v err %v", ok, err)
	}
	if got, _ := r.Get(ctx, "decline"); got.State != AIApprovalDeclined || got.DecidedBy != "u2" || !got.DecidedAt.Equal(inboxAt(11)) {
		t.Fatalf("declined: %+v", got)
	}

	// Never a second time, in either direction.
	for _, id := range []string{"approve", "decline"} {
		before, _ := r.Get(ctx, id)
		for _, to := range []string{AIApprovalWorking, AIApprovalDeclined} {
			if ok, err := r.Decide(ctx, id, to, "u3", inboxAt(12)); err != nil || ok {
				t.Fatalf("deciding %s again as %s: ok %v err %v", id, to, ok, err)
			}
		}
		if after, _ := r.Get(ctx, id); *after != *before {
			t.Fatalf("%s changed on a second decision:\n%+v\n%+v", id, before, after)
		}
	}
	// Never at or after expires_at, even while the row still says pending.
	for id, at := range map[string]time.Time{"at-the-minute": expires, "late": expires.Add(time.Millisecond)} {
		for _, to := range []string{AIApprovalWorking, AIApprovalDeclined} {
			if ok, err := r.Decide(ctx, id, to, "u1", at); err != nil || ok {
				t.Fatalf("deciding %s as %s at %v: ok %v err %v", id, to, at, ok, err)
			}
		}
		if got, _ := r.Get(ctx, id); got.State != AIApprovalPending || got.DecidedBy != "" || !got.DecidedAt.IsZero() {
			t.Fatalf("%s changed: %+v", id, got)
		}
	}
	// Just before, it still works.
	if ok, err := r.Decide(ctx, "at-the-minute", AIApprovalWorking, "u1", expires.Add(-time.Millisecond)); err != nil || !ok {
		t.Fatalf("a millisecond before it expires: ok %v err %v", ok, err)
	}
	// Never from a state other than pending.
	for _, state := range []string{AIApprovalExpired, AIApprovalDone, AIApprovalFailed, AIApprovalWorking, AIApprovalDeclined} {
		mustApproval(t, s, AIApproval{ID: "was-" + state, State: state, ExpiresAt: expires})
		if ok, err := r.Decide(ctx, "was-"+state, AIApprovalWorking, "u1", inboxAt(10)); err != nil || ok {
			t.Fatalf("deciding a request that is %s: ok %v err %v", state, ok, err)
		}
		if got, _ := r.Get(ctx, "was-"+state); got.State != state {
			t.Fatalf("a request that was %s is now %s", state, got.State)
		}
	}
	// Only to working or declined.
	for _, to := range []string{AIApprovalDone, AIApprovalFailed, AIApprovalExpired, AIApprovalPending, ""} {
		if ok, err := r.Decide(ctx, "late", to, "u1", inboxAt(10)); err == nil || ok {
			t.Fatalf("decided as %q: ok %v", to, ok)
		}
	}
	if ok, err := r.Decide(ctx, "nope", AIApprovalWorking, "u1", inboxAt(10)); !errors.Is(err, ErrAIApprovalNotFound) || ok {
		t.Fatalf("a missing request: ok %v err %v", ok, err)
	}
}

// Eight people press Approve at once: the set-up may start once. On a
// file database, as the recorder runs.
func TestAIApprovals_DecideIsAtomic(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	for round := 0; round < 5; round++ {
		id := "race-" + string(rune('a'+round))
		mustApproval(t, s, AIApproval{ID: id, AskedAt: inboxAt(0), ExpiresAt: inboxAt(60)})
		const n = 8
		var wg sync.WaitGroup
		oks := make([]bool, n)
		errs := make([]error, n)
		start := make(chan struct{})
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				to := AIApprovalWorking
				if i%2 == 1 {
					to = AIApprovalDeclined
				}
				oks[i], errs[i] = s.AIApprovals.Decide(ctx, id, to, "user-"+string(rune('0'+i)), inboxAt(10))
			}(i)
		}
		close(start)
		wg.Wait()
		won := -1
		for i := 0; i < n; i++ {
			if errs[i] != nil {
				t.Fatalf("round %d, caller %d: %v", round, i, errs[i])
			}
			if oks[i] {
				if won >= 0 {
					t.Fatalf("round %d: callers %d and %d both decided", round, won, i)
				}
				won = i
			}
		}
		if won < 0 {
			t.Fatalf("round %d: nobody decided", round)
		}
		got, _ := s.AIApprovals.Get(ctx, id)
		wantState := AIApprovalWorking
		if won%2 == 1 {
			wantState = AIApprovalDeclined
		}
		if got.State != wantState || got.DecidedBy != "user-"+string(rune('0'+won)) {
			t.Fatalf("round %d: caller %d won but the row says %s by %s", round, won, got.State, got.DecidedBy)
		}
	}
}

func TestAIApprovals_Finish(t *testing.T) {
	s := openCaseStore(t)
	ctx := context.Background()
	r := s.AIApprovals
	mustApproval(t, s, AIApproval{ID: "ok"})
	mustApproval(t, s, AIApproval{ID: "bad"})
	mustApproval(t, s, AIApproval{ID: "pending"})
	for _, id := range []string{"ok", "bad"} {
		if ok, err := r.Decide(ctx, id, AIApprovalWorking, "u1", inboxAt(1)); err != nil || !ok {
			t.Fatal(err)
		}
	}
	if err := r.Finish(ctx, "ok", AIApprovalDone, "Face recognition is installed.", inboxAt(5)); err != nil {
		t.Fatal(err)
	}
	if err := r.Finish(ctx, "bad", AIApprovalFailed, "The download stopped half way.", inboxAt(6)); err != nil {
		t.Fatal(err)
	}
	got, _ := r.Get(ctx, "ok")
	if got.State != AIApprovalDone || got.Detail != "Face recognition is installed." || !got.FinishedAt.Equal(inboxAt(5)) ||
		got.DecidedBy != "u1" || got.Told {
		t.Fatalf("done: %+v", got)
	}
	if got, _ := r.Get(ctx, "bad"); got.State != AIApprovalFailed || got.Detail != "The download stopped half way." {
		t.Fatalf("failed: %+v", got)
	}
	// Only a working request finishes, and only once.
	for _, id := range []string{"ok", "bad", "pending"} {
		before, _ := r.Get(ctx, id)
		if err := r.Finish(ctx, id, AIApprovalDone, "again", inboxAt(9)); !errors.Is(err, ErrAIJournalStale) {
			t.Fatalf("finishing %s (%s): %v", id, before.State, err)
		}
		if after, _ := r.Get(ctx, id); *after != *before {
			t.Fatalf("%s changed:\n%+v\n%+v", id, before, after)
		}
	}
	if err := r.Finish(ctx, "nope", AIApprovalDone, "", inboxAt(9)); !errors.Is(err, ErrAIApprovalNotFound) {
		t.Fatalf("a missing request: %v", err)
	}
	for _, state := range []string{AIApprovalWorking, AIApprovalPending, AIApprovalDeclined, AIApprovalExpired, ""} {
		if err := r.Finish(ctx, "pending", state, "", inboxAt(9)); err == nil || errors.Is(err, ErrAIJournalStale) {
			t.Fatalf("finished as %q: %v", state, err)
		}
	}
}

func TestAIApprovals_Expire(t *testing.T) {
	s := openCaseStore(t)
	ctx := context.Background()
	r := s.AIApprovals
	if got, err := r.Expire(ctx, inboxAt(0)); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("nothing to expire: %v err %v", got, err)
	}
	mustApproval(t, s, AIApproval{ID: "due-later-asked", AskedAt: inboxAt(5), ExpiresAt: inboxAt(50)})
	mustApproval(t, s, AIApproval{ID: "due-first-asked", AskedAt: inboxAt(1), ExpiresAt: inboxAt(60)})
	mustApproval(t, s, AIApproval{ID: "not-yet", AskedAt: inboxAt(2), ExpiresAt: inboxAt(61)})
	mustApproval(t, s, AIApproval{ID: "working", AskedAt: inboxAt(3), ExpiresAt: inboxAt(40)})
	mustApproval(t, s, AIApproval{ID: "declined", AskedAt: inboxAt(4), ExpiresAt: inboxAt(40), State: AIApprovalDeclined})
	if ok, err := r.Decide(ctx, "working", AIApprovalWorking, "u1", inboxAt(10)); err != nil || !ok {
		t.Fatal(err)
	}

	got, err := r.Expire(ctx, inboxAt(60))
	if err != nil || approvalIDs(got) != "due-first-asked due-later-asked " {
		t.Fatalf("expired: %s err %v", approvalIDs(got), err)
	}
	for _, a := range got {
		if a.State != AIApprovalExpired || a.ConversationID != "conv-1" || a.ModelID != "sface" {
			t.Fatalf("returned: %+v", a)
		}
	}
	for id, want := range map[string]string{
		"due-first-asked": AIApprovalExpired, "due-later-asked": AIApprovalExpired, "not-yet": AIApprovalPending,
		"working": AIApprovalWorking, "declined": AIApprovalDeclined,
	} {
		if got, _ := r.Get(ctx, id); got.State != want {
			t.Fatalf("%s is %s, want %s", id, got.State, want)
		}
	}
	// Once only.
	if got, err := r.Expire(ctx, inboxAt(60)); err != nil || len(got) != 0 {
		t.Fatalf("expired twice: %s err %v", approvalIDs(got), err)
	}
	// An expired request cannot be approved.
	if ok, err := r.Decide(ctx, "due-first-asked", AIApprovalWorking, "u1", inboxAt(20)); err != nil || ok {
		t.Fatalf("approving an expired request: ok %v err %v", ok, err)
	}
}

// The assistant is told once how each of its requests ended.
func TestAIApprovals_UntoldAndSetTold(t *testing.T) {
	s := openCaseStore(t)
	ctx := context.Background()
	r := s.AIApprovals
	if got, err := r.Untold(ctx, "conv-1"); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("nothing to tell: %v err %v", got, err)
	}
	for i, state := range []string{AIApprovalPending, AIApprovalWorking, AIApprovalDeclined, AIApprovalExpired, AIApprovalDone, AIApprovalFailed} {
		mustApproval(t, s, AIApproval{ID: state, State: state, AskedAt: inboxAt(10 - i)})
	}
	mustApproval(t, s, AIApproval{ID: "elsewhere", State: AIApprovalDone, ConversationID: "conv-2"})
	mustApproval(t, s, AIApproval{ID: "told-already", State: AIApprovalDone, Told: true})

	// Oldest first: they were asked in reverse.
	if got, _ := r.Untold(ctx, "conv-1"); approvalIDs(got) != "failed done expired declined " {
		t.Fatalf("untold: %s", approvalIDs(got))
	}
	if err := r.SetTold(ctx, nil, 3); err != nil {
		t.Fatalf("telling nothing: %v", err)
	}
	if err := r.SetTold(ctx, []string{"done", "declined", "no-such"}, 3); err != nil {
		t.Fatal(err)
	}
	if got, _ := r.Untold(ctx, "conv-1"); approvalIDs(got) != "failed expired " {
		t.Fatalf("untold after telling: %s", approvalIDs(got))
	}
	if got, _ := r.Get(ctx, "done"); !got.Told || got.State != AIApprovalDone {
		t.Fatalf("done after telling: %+v", got)
	}
	if got, _ := r.Untold(ctx, "conv-2"); approvalIDs(got) != "elsewhere " {
		t.Fatalf("the other conversation: %s", approvalIDs(got))
	}
	// Taken back, an outcome is told again; the others stay told.
	if err := r.SetUntold(ctx, nil); err != nil {
		t.Fatalf("taking nothing back: %v", err)
	}
	if err := r.SetUntold(ctx, []string{"done", "no-such"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := r.Untold(ctx, "conv-1"); approvalIDs(got) != "failed done expired " {
		t.Fatalf("untold after taking one back: %s", approvalIDs(got))
	}
}
