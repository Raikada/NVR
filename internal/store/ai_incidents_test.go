package store

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestAIIncidentsRoundTrip(t *testing.T) {
	s := openCaseStore(t)
	ctx := context.Background()
	start := time.Date(2026, 12, 1, 22, 0, 0, 0, time.UTC)

	in := &AIIncident{
		ID: "i1", StartedAt: start, EndedAt: start.Add(2 * time.Minute),
		CameraIDs: []string{"cam1", "cam2"}, EventIDs: []string{"e1", "e2", "e3"}, EventKinds: []string{"person", "vehicle"},
	}
	if err := s.AIIncidents.Insert(ctx, in); err != nil {
		t.Fatal(err)
	}
	got, err := s.AIIncidents.Get(ctx, "i1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Kind != AIIncidentKindEvents || got.State != AIIncidentPending || got.Score != nil ||
		!got.StartedAt.Equal(start) || !got.EndedAt.Equal(start.Add(2*time.Minute)) ||
		fmt.Sprint(got.CameraIDs) != "[cam1 cam2]" || fmt.Sprint(got.EventIDs) != "[e1 e2 e3]" ||
		fmt.Sprint(got.EventKinds) != "[person vehicle]" || got.CreatedAt.IsZero() || got.CaseID != "" {
		t.Fatalf("unexpected incident: %+v", got)
	}
	if _, err := s.AIIncidents.Get(ctx, "nope"); !errors.Is(err, ErrAIIncidentNotFound) {
		t.Fatalf("want ErrAIIncidentNotFound, got %v", err)
	}

	// A score of zero is a score: it must not read as "not triaged".
	if err := s.AIIncidents.SetTriage(ctx, "i1", 0, "animal", "A cat on the wall.", "claude-haiku-5-5"); err != nil {
		t.Fatal(err)
	}
	got, _ = s.AIIncidents.Get(ctx, "i1")
	if got.Score == nil || *got.Score != 0 || got.Category != "animal" || got.Reason != "A cat on the wall." ||
		got.TriageModel != "claude-haiku-5-5" || got.State != AIIncidentPending {
		t.Fatalf("triage not stored: %+v", got)
	}
	if err := s.AIIncidents.SetTriage(ctx, "nope", 1, "", "", ""); !errors.Is(err, ErrAIIncidentNotFound) {
		t.Fatalf("want ErrAIIncidentNotFound, got %v", err)
	}

	if err := s.AIIncidents.SetState(ctx, "i1", AIIncidentCaseOpened, "Opened an investigation.", "case-1"); err != nil {
		t.Fatal(err)
	}
	// A later change with no case id keeps the case.
	if err := s.AIIncidents.SetState(ctx, "i1", AIIncidentCaseOpened, "The investigation stopped early.", ""); err != nil {
		t.Fatal(err)
	}
	got, _ = s.AIIncidents.Get(ctx, "i1")
	if got.State != AIIncidentCaseOpened || got.Outcome != "The investigation stopped early." || got.CaseID != "case-1" {
		t.Fatalf("state not stored: %+v", got)
	}
	if err := s.AIIncidents.SetState(ctx, "nope", AIIncidentFailed, "x", ""); !errors.Is(err, ErrAIIncidentNotFound) {
		t.Fatalf("want ErrAIIncidentNotFound, got %v", err)
	}
	byCase, err := s.AIIncidents.ListByCase(ctx, "case-1")
	if err != nil || len(byCase) != 1 || byCase[0].ID != "i1" {
		t.Fatalf("list by case: %v %+v", err, byCase)
	}
	if none, _ := s.AIIncidents.ListByCase(ctx, ""); len(none) != 0 {
		t.Fatalf("an empty case id matches nothing, got %d", len(none))
	}
}

func TestAIIncidentsDedupe(t *testing.T) {
	s := openCaseStore(t)
	ctx := context.Background()
	now := time.Now().UTC()
	anomaly := func(id, key string) *AIIncident {
		return &AIIncident{ID: id, Kind: AIIncidentKindAudit, StartedAt: now, EndedAt: now, DedupeKey: key, AnomalyJSON: `{"kind":"failed_logins"}`}
	}
	isNew, err := s.AIIncidents.InsertIfNew(ctx, anomaly("a1", "k1"))
	if err != nil || !isNew {
		t.Fatalf("first insert: new=%v err=%v", isNew, err)
	}
	isNew, err = s.AIIncidents.InsertIfNew(ctx, anomaly("a2", "k1"))
	if err != nil || isNew {
		t.Fatalf("same key again: new=%v err=%v", isNew, err)
	}
	if isNew, err = s.AIIncidents.InsertIfNew(ctx, anomaly("a3", "k2")); err != nil || !isNew {
		t.Fatalf("another key: new=%v err=%v", isNew, err)
	}
	// Incidents made of events carry no key and never collide.
	for _, id := range []string{"e1", "e2"} {
		if isNew, err = s.AIIncidents.InsertIfNew(ctx, &AIIncident{ID: id, StartedAt: now, EndedAt: now}); err != nil || !isNew {
			t.Fatalf("no key %s: new=%v err=%v", id, isNew, err)
		}
	}
	// A clashing id is a mistake, not a duplicate to pass over.
	if _, err = s.AIIncidents.InsertIfNew(ctx, anomaly("a1", "k9")); err == nil {
		t.Fatal("a second incident with the same id must fail")
	}
	if err = s.AIIncidents.Insert(ctx, anomaly("a4", "k1")); err == nil {
		t.Fatal("Insert must refuse a dedupe key that is already stored")
	}

	got, err := s.AIIncidents.GetByDedupeKey(ctx, "k1")
	if err != nil || got == nil || got.ID != "a1" || got.Kind != AIIncidentKindAudit || got.AnomalyJSON == "" {
		t.Fatalf("by key: %v %+v", err, got)
	}
	if got, err = s.AIIncidents.GetByDedupeKey(ctx, "unknown"); err != nil || got != nil {
		t.Fatalf("unknown key: %v %+v", err, got)
	}
	if got, err = s.AIIncidents.GetByDedupeKey(ctx, ""); err != nil || got != nil {
		t.Fatalf("empty key: %v %+v", err, got)
	}
}

func TestAIIncidentsListPruneAndFail(t *testing.T) {
	s := openCaseStore(t)
	ctx := context.Background()
	base := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
	states := []string{AIIncidentTriaged, AIIncidentPending, AIIncidentCaseOpened, AIIncidentInvestigating, AIIncidentTriaged}
	for i, st := range states {
		at := base.Add(time.Duration(i) * time.Minute)
		if err := s.AIIncidents.Insert(ctx, &AIIncident{ID: fmt.Sprintf("i%d", i), State: st, StartedAt: at, EndedAt: at, CreatedAt: at}); err != nil {
			t.Fatal(err)
		}
	}
	ids := func(list []*AIIncident) string {
		out := ""
		for _, in := range list {
			out += in.ID + " "
		}
		return out
	}

	all, err := s.AIIncidents.List(ctx, AIIncidentFilter{})
	if err != nil || ids(all) != "i4 i3 i2 i1 i0 " {
		t.Fatalf("newest first: %v %q", err, ids(all))
	}
	page, _ := s.AIIncidents.List(ctx, AIIncidentFilter{Limit: 2})
	if ids(page) != "i4 i3 " {
		t.Fatalf("first page: %q", ids(page))
	}
	page, _ = s.AIIncidents.List(ctx, AIIncidentFilter{Limit: 2, Before: page[1].CreatedAt})
	if ids(page) != "i2 i1 " {
		t.Fatalf("second page: %q", ids(page))
	}
	triaged, _ := s.AIIncidents.List(ctx, AIIncidentFilter{State: AIIncidentTriaged})
	if ids(triaged) != "i4 i0 " {
		t.Fatalf("state filter: %q", ids(triaged))
	}
	triaged, _ = s.AIIncidents.List(ctx, AIIncidentFilter{State: AIIncidentTriaged, Before: base.Add(4 * time.Minute)})
	if ids(triaged) != "i0 " {
		t.Fatalf("state and before: %q", ids(triaged))
	}

	if n, err := s.AIIncidents.CountSince(ctx, base.Add(3*time.Minute)); err != nil || n != 2 {
		t.Fatalf("count since: %d %v", n, err)
	}

	n, err := s.AIIncidents.FailUnfinished(ctx, "The recorder restarted before this was looked at.")
	if err != nil || n != 2 {
		t.Fatalf("fail unfinished: %d %v", n, err)
	}
	for id, want := range map[string]string{"i1": AIIncidentFailed, "i3": AIIncidentFailed, "i0": AIIncidentTriaged, "i2": AIIncidentCaseOpened} {
		got, _ := s.AIIncidents.Get(ctx, id)
		if got.State != want {
			t.Fatalf("%s: state %q, want %q", id, got.State, want)
		}
		if want == AIIncidentFailed && got.Outcome != "The recorder restarted before this was looked at." {
			t.Fatalf("%s: outcome %q", id, got.Outcome)
		}
	}

	pruned, err := s.AIIncidents.PruneOlderThan(ctx, base.Add(2*time.Minute))
	if err != nil || pruned != 2 {
		t.Fatalf("prune: %d %v", pruned, err)
	}
	left, _ := s.AIIncidents.List(ctx, AIIncidentFilter{})
	if ids(left) != "i4 i3 i2 " {
		t.Fatalf("after prune: %q", ids(left))
	}
}

func TestAIIncidentsRecentReviewed(t *testing.T) {
	s := openCaseStore(t)
	ctx := context.Background()
	now := time.Now().UTC()
	review := func(id, to string) {
		t.Helper()
		if _, _, err := s.Cases.Edit(ctx, id, func(*Case) (CaseEdit, error) {
			return CaseEdit{Review: &to, ReviewedByJSON: `{"kind":"user","id":"u1"}`}, nil
		}); err != nil {
			t.Fatal(err)
		}
		// Reviews are stamped to the millisecond; keep them apart.
		time.Sleep(3 * time.Millisecond)
	}
	auto := func(id string, score int, category string) {
		t.Helper()
		if err := s.Cases.Insert(ctx, &Case{ID: id, Title: "Title " + id, OpenedByJSON: "{}",
			Origin: CaseOriginAuto, Review: CaseReviewNeeded, Score: score, Category: category}); err != nil {
			t.Fatal(err)
		}
	}
	incident := func(id, caseID string, score int, reason string) {
		t.Helper()
		if err := s.AIIncidents.Insert(ctx, &AIIncident{ID: id, StartedAt: now, EndedAt: now, State: AIIncidentCaseOpened,
			CaseID: caseID, Score: &score, Reason: reason}); err != nil {
			t.Fatal(err)
		}
	}
	auto("confirmed", 90, "person")
	auto("dismissed", 75, "animal")
	auto("expired", 80, "vehicle")
	auto("waiting", 85, "person")
	auto("pruned", 71, "other")
	mustCase(t, s, "by-hand")
	incident("n1", "confirmed", 72, "Someone at the gate.")
	incident("n2", "confirmed", 90, "The same person climbed the gate.")
	incident("n3", "dismissed", 75, "A fox crossed the yard.")
	incident("n4", "expired", 80, "A van stopped.")
	incident("n5", "waiting", 85, "A person at the door.")

	review("pruned", CaseReviewConfirmed)
	review("confirmed", CaseReviewConfirmed)
	review("expired", CaseReviewExpired)
	review("dismissed", CaseReviewDismissed)

	got, err := s.AIIncidents.RecentReviewed(ctx, 10)
	if err != nil || len(got) != 3 {
		t.Fatalf("want the three a person reviewed, got %d (%v): %+v", len(got), err, got)
	}
	if got[0].CaseID != "dismissed" || got[0].Review != CaseReviewDismissed || got[0].Reason != "A fox crossed the yard." ||
		got[0].Score != 75 || got[0].Category != "animal" || got[0].Title != "Title dismissed" || got[0].ReviewedAt.IsZero() {
		t.Fatalf("newest review first: %+v", got[0])
	}
	// The reason is the highest-scoring incident's.
	if got[1].CaseID != "confirmed" || got[1].Reason != "The same person climbed the gate." || got[1].Score != 90 {
		t.Fatalf("second: %+v", got[1])
	}
	// A case whose incidents are gone still counts, without a reason.
	if got[2].CaseID != "pruned" || got[2].Reason != "" {
		t.Fatalf("third: %+v", got[2])
	}
	if one, _ := s.AIIncidents.RecentReviewed(ctx, 1); len(one) != 1 || one[0].CaseID != "dismissed" {
		t.Fatalf("limit: %+v", one)
	}
}

// Incidents a stop cut short are put back in the queue when they are
// recent; finished ones, old ones and ones that failed for another
// reason are left alone.
func TestAIIncidentsReopenFailed(t *testing.T) {
	s := openCaseStore(t)
	ctx := context.Background()
	now := time.Now().UTC()
	score := 90
	add := func(id, state, outcome string, ago time.Duration, sc *int) {
		t.Helper()
		in := &AIIncident{ID: id, State: state, Outcome: outcome, Score: sc, CaseID: "", CreatedAt: now.Add(-ago),
			StartedAt: now, EndedAt: now}
		if id == "scored" {
			in.CaseID = "case-1"
		}
		if err := s.AIIncidents.Insert(ctx, in); err != nil {
			t.Fatal(err)
		}
	}
	add("stopped", AIIncidentFailed, "stopped", 5*time.Minute, nil)
	add("scored", AIIncidentFailed, "restarted", 3*time.Minute, &score)
	add("stale", AIIncidentFailed, "stopped", time.Hour, nil)
	add("other", AIIncidentFailed, "Triage failed.", time.Minute, nil)
	add("done", AIIncidentCaseOpened, "stopped", time.Minute, &score)

	if list, err := s.AIIncidents.ReopenFailed(ctx, now.Add(-20*time.Minute)); err != nil || len(list) != 0 {
		t.Fatalf("no outcomes: %v %d", err, len(list))
	}
	list, err := s.AIIncidents.ReopenFailed(ctx, now.Add(-20*time.Minute), "stopped", "restarted")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].ID != "stopped" || list[1].ID != "scored" {
		t.Fatalf("reopened, oldest first: %+v", list)
	}
	for _, in := range list {
		got, _ := s.AIIncidents.Get(ctx, in.ID)
		if got.State != AIIncidentPending || got.Outcome != "" || in.State != AIIncidentPending || in.Outcome != "" {
			t.Fatalf("%s: state %q outcome %q", in.ID, got.State, got.Outcome)
		}
	}
	if list[1].Score == nil || *list[1].Score != 90 || list[1].CaseID != "case-1" {
		t.Fatalf("the score and the case are kept: %+v", list[1])
	}
	for id, want := range map[string]string{"stale": AIIncidentFailed, "other": AIIncidentFailed, "done": AIIncidentCaseOpened} {
		if got, _ := s.AIIncidents.Get(ctx, id); got.State != want {
			t.Fatalf("%s: state %q, want %q", id, got.State, want)
		}
	}
	// A second call finds nothing left to reopen.
	if list, err := s.AIIncidents.ReopenFailed(ctx, now.Add(-20*time.Minute), "stopped", "restarted"); err != nil || len(list) != 0 {
		t.Fatalf("again: %v %d", err, len(list))
	}
}
