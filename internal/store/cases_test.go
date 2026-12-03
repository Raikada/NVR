package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

func openCaseStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func mustCase(t *testing.T, s *Store, id string) *Case {
	t.Helper()
	c := &Case{ID: id, Title: "Back gate", OpenedByJSON: `{"kind":"user","id":"u1","name":"ethan"}`}
	if err := s.Cases.Insert(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestCasesCRUD(t *testing.T) {
	s := openCaseStore(t)
	ctx := context.Background()

	old := &Case{ID: "c-old", Title: "Old", OpenedByJSON: "{}", CreatedAt: time.Now().Add(-time.Hour)}
	if err := s.Cases.Insert(ctx, old); err != nil {
		t.Fatal(err)
	}
	mustCase(t, s, "c-new")

	got, err := s.Cases.Get(ctx, "c-new")
	if err != nil {
		t.Fatal(err)
	}
	if got.State != CaseStateOpen || got.CreatedAt.IsZero() || !got.WindowStart.IsZero() || !got.ClosedAt.IsZero() {
		t.Fatalf("unexpected new case: %+v", got)
	}
	if _, err := s.Cases.Get(ctx, "nope"); !errors.Is(err, ErrCaseNotFound) {
		t.Fatalf("want ErrCaseNotFound, got %v", err)
	}

	list, err := s.Cases.List(ctx, "")
	if err != nil || len(list) != 2 || list[0].ID != "c-new" {
		t.Fatalf("list should be newest first: %v %+v", err, list)
	}

	ws := time.Date(2026, 12, 1, 14, 0, 0, 0, time.UTC)
	we, title, closed := ws.Add(time.Hour), "Renamed", CaseStateClosed
	if _, _, err := s.Cases.Edit(ctx, "c-new", func(*Case) (CaseEdit, error) {
		return CaseEdit{Title: &title, State: &closed, WindowStart: &ws, WindowEnd: &we}, nil
	}); err != nil {
		t.Fatal(err)
	}
	again, _ := s.Cases.Get(ctx, "c-new")
	if again.Title != "Renamed" || again.State != CaseStateClosed || again.ClosedAt.IsZero() ||
		!again.WindowStart.Equal(ws) || !again.WindowEnd.Equal(ws.Add(time.Hour)) {
		t.Fatalf("update not stored: %+v", again)
	}
	if open, _ := s.Cases.List(ctx, CaseStateOpen); len(open) != 1 || open[0].ID != "c-old" {
		t.Fatalf("state filter: %+v", open)
	}
	if closed, _ := s.Cases.List(ctx, CaseStateClosed); len(closed) != 1 || closed[0].ID != "c-new" {
		t.Fatalf("state filter: %+v", closed)
	}

	if err := s.Cases.SetSummary(ctx, "c-old", "A van came twice.", `{"kind":"ai"}`); err != nil {
		t.Fatal(err)
	}
	if c, _ := s.Cases.Get(ctx, "c-old"); c.Summary != "A van came twice." || c.SummaryByJSON != `{"kind":"ai"}` {
		t.Fatalf("summary not stored: %+v", c)
	}
	if err := s.Cases.SetSummary(ctx, "nope", "x", ""); !errors.Is(err, ErrCaseNotFound) {
		t.Fatalf("want ErrCaseNotFound, got %v", err)
	}
	if _, _, err := s.Cases.Edit(ctx, "nope", func(*Case) (CaseEdit, error) { return CaseEdit{}, nil }); !errors.Is(err, ErrCaseNotFound) {
		t.Fatalf("want ErrCaseNotFound, got %v", err)
	}
}

func TestCaseItemsAppendOrderAndWindow(t *testing.T) {
	s := openCaseStore(t)
	ctx := context.Background()
	mustCase(t, s, "c1")
	t0 := time.Date(2026, 12, 1, 14, 0, 0, 0, time.UTC)

	add := func(id, kind string, from, to time.Time, opt CaseItemAppend) error {
		return s.CaseItems.Append(ctx, &CaseItem{
			ID: id, CaseID: "c1", Kind: kind, CameraID: "cam", From: from, To: to,
			BodyJSON: `{"text":"body of ` + id + `"}`, AddedByJSON: "{}",
		}, opt)
	}
	widen := CaseItemAppend{MaxItems: 4, WidenWindow: true}
	if err := add("a", "note", time.Time{}, time.Time{}, CaseItemAppend{MaxItems: 4}); err != nil {
		t.Fatal(err)
	}
	if c, _ := s.Cases.Get(ctx, "c1"); !c.WindowStart.IsZero() {
		t.Fatal("a note must not set the window")
	}
	// The first footage item sets the window.
	if err := add("b", "clip", t0, t0.Add(time.Minute), widen); err != nil {
		t.Fatal(err)
	}
	c, _ := s.Cases.Get(ctx, "c1")
	if !c.WindowStart.Equal(t0) || !c.WindowEnd.Equal(t0.Add(time.Minute)) {
		t.Fatalf("window not set from first item: %v %v", c.WindowStart, c.WindowEnd)
	}
	// One inside leaves it; one outside widens it on that side only.
	if err := add("c", "snapshot", t0.Add(30*time.Second), t0.Add(30*time.Second), widen); err != nil {
		t.Fatal(err)
	}
	if err := add("d", "clip", t0.Add(-time.Hour), t0.Add(-50*time.Minute), widen); err != nil {
		t.Fatal(err)
	}
	c, _ = s.Cases.Get(ctx, "c1")
	if !c.WindowStart.Equal(t0.Add(-time.Hour)) || !c.WindowEnd.Equal(t0.Add(time.Minute)) {
		t.Fatalf("window not widened: %v %v", c.WindowStart, c.WindowEnd)
	}
	if err := add("e", "note", time.Time{}, time.Time{}, widen); !errors.Is(err, ErrCaseFull) {
		t.Fatalf("want ErrCaseFull, got %v", err)
	}

	items, err := s.CaseItems.ListByCase(ctx, "c1")
	if err != nil || len(items) != 4 {
		t.Fatalf("list: %v %d", err, len(items))
	}
	for i, it := range items {
		if it.Position != i+1 || it.ID != string(rune('a'+i)) {
			t.Fatalf("item %d is %s at %d", i, it.ID, it.Position)
		}
	}
	if items[0].BodyJSON == "" || !items[0].From.IsZero() || !items[1].From.Equal(t0) {
		t.Fatalf("columns not round-tripped: %+v %+v", items[0], items[1])
	}

	// Reorder needs exactly the case's ids.
	for _, bad := range [][]string{{"a", "b", "c"}, {"a", "b", "c", "c"}, {"a", "b", "c", "x"}, {"a", "b", "c", "d", "a"}} {
		if err := s.CaseItems.Reorder(ctx, "c1", bad); !errors.Is(err, ErrCaseOrderMismatch) {
			t.Fatalf("order %v: want mismatch, got %v", bad, err)
		}
	}
	if err := s.CaseItems.Reorder(ctx, "nope", nil); !errors.Is(err, ErrCaseNotFound) {
		t.Fatalf("want ErrCaseNotFound, got %v", err)
	}
	if err := s.CaseItems.Reorder(ctx, "c1", []string{"d", "c", "b", "a"}); err != nil {
		t.Fatal(err)
	}
	items, _ = s.CaseItems.ListByCase(ctx, "c1")
	if items[0].ID != "d" || items[3].ID != "a" || items[3].Position != 4 {
		t.Fatalf("not reordered: %s..%s", items[0].ID, items[3].ID)
	}

	// A removed item leaves a gap; the next one still goes last.
	if err := s.CaseItems.Delete(ctx, "c1", "a"); err != nil {
		t.Fatal(err)
	}
	if err := s.CaseItems.Delete(ctx, "c1", "a"); !errors.Is(err, ErrCaseItemNotFound) {
		t.Fatalf("want ErrCaseItemNotFound, got %v", err)
	}
	if err := add("f", "note", time.Time{}, time.Time{}, CaseItemAppend{}); err != nil {
		t.Fatal(err)
	}
	items, _ = s.CaseItems.ListByCase(ctx, "c1")
	if items[len(items)-1].ID != "f" {
		t.Fatalf("new item is not last: %+v", items[len(items)-1])
	}

	// Each of the two texts is written on its own, so an edit of one
	// does not put back an old copy of the other.
	caption, body := "A caption", `{"text":"new"}`
	if err := s.CaseItems.UpdateText(ctx, "c1", "f", &caption, nil); err != nil {
		t.Fatal(err)
	}
	if f, _ := s.CaseItems.Get(ctx, "c1", "f"); f.Caption != caption || f.BodyJSON != `{"text":"body of f"}` {
		t.Fatalf("a caption edit must leave the body: %+v", f)
	}
	if err := s.CaseItems.UpdateText(ctx, "c1", "f", nil, &body); err != nil {
		t.Fatal(err)
	}
	f, err := s.CaseItems.Get(ctx, "c1", "f")
	if err != nil || f.Caption != caption || f.BodyJSON != body {
		t.Fatalf("update not stored: %v %+v", err, f)
	}
	// An item is only reachable through its own case.
	mustCase(t, s, "c2")
	if _, err := s.CaseItems.Get(ctx, "c2", "f"); !errors.Is(err, ErrCaseItemNotFound) {
		t.Fatalf("want ErrCaseItemNotFound, got %v", err)
	}
	if err := s.CaseItems.UpdateText(ctx, "c2", "f", &caption, nil); !errors.Is(err, ErrCaseItemNotFound) {
		t.Fatalf("want ErrCaseItemNotFound, got %v", err)
	}

	// Nothing can be added to a closed or missing case.
	closeCase(t, s, "c1")
	// Nor is what a closed case says rewritten.
	if err := s.CaseItems.UpdateText(ctx, "c1", "f", &caption, &body); !errors.Is(err, ErrCaseClosed) {
		t.Fatalf("want ErrCaseClosed, got %v", err)
	}
	if err := add("g", "note", time.Time{}, time.Time{}, CaseItemAppend{}); !errors.Is(err, ErrCaseClosed) {
		t.Fatalf("want ErrCaseClosed, got %v", err)
	}
	if err := s.CaseItems.Append(ctx, &CaseItem{ID: "h", CaseID: "nope", Kind: "note", AddedByJSON: "{}"}, CaseItemAppend{}); !errors.Is(err, ErrCaseNotFound) {
		t.Fatalf("want ErrCaseNotFound, got %v", err)
	}

	// ListLight filters by case state and leaves bodies out.
	if err := s.CaseItems.Append(ctx, &CaseItem{ID: "z", CaseID: "c2", Kind: "clip", CameraID: "cam", From: t0, To: t0.Add(time.Second), BodyJSON: "{}", AddedByJSON: "{}"}, CaseItemAppend{}); err != nil {
		t.Fatal(err)
	}
	open, err := s.CaseItems.ListLight(ctx, CaseStateOpen)
	if err != nil || len(open) != 1 || open[0].ID != "z" || open[0].BodyJSON != "" || !open[0].From.Equal(t0) {
		t.Fatalf("ListLight(open): %v %+v", err, open)
	}
	if all, _ := s.CaseItems.ListLight(ctx, ""); len(all) != 5 {
		t.Fatalf("ListLight(all) = %d items", len(all))
	}
}

func TestCaseInsertWithItemAndCascadeDelete(t *testing.T) {
	s := openCaseStore(t)
	ctx := context.Background()
	c := &Case{ID: "c1", Title: "From an event", OpenedByJSON: "{}"}
	if err := s.Cases.InsertWithItem(ctx, c, &CaseItem{ID: "i1", Kind: "event", AddedByJSON: "{}"}); err != nil {
		t.Fatal(err)
	}
	items, _ := s.CaseItems.ListByCase(ctx, "c1")
	if len(items) != 1 || items[0].Position != 1 {
		t.Fatalf("first item missing: %+v", items)
	}
	// A failing item takes the case with it.
	err := s.Cases.InsertWithItem(ctx, &Case{ID: "c2", Title: "x", OpenedByJSON: "{}"}, &CaseItem{ID: "i1", Kind: "event", AddedByJSON: "{}"})
	if err == nil {
		t.Fatal("duplicate item id should fail")
	}
	if _, err := s.Cases.Get(ctx, "c2"); !errors.Is(err, ErrCaseNotFound) {
		t.Fatalf("case should have been rolled back, got %v", err)
	}

	if err := s.CaseMessages.Append(ctx, &CaseMessage{ID: "m1", CaseID: "c1", Role: "user"}); err != nil {
		t.Fatal(err)
	}
	if err := s.CaseExports.Insert(ctx, &CaseExport{ID: "e1", CaseID: "c1", RequestedBy: "ethan"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Cases.Delete(ctx, "c1"); err != nil {
		t.Fatal(err)
	}
	if err := s.Cases.Delete(ctx, "c1"); !errors.Is(err, ErrCaseNotFound) {
		t.Fatalf("want ErrCaseNotFound, got %v", err)
	}
	for _, table := range []string{"case_items", "case_messages", "case_exports"} {
		var n int
		if err := s.DB.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil || n != 0 {
			t.Fatalf("%s should be empty after the case is deleted: %v %d", table, err, n)
		}
	}
}

func TestCaseMessages(t *testing.T) {
	s := openCaseStore(t)
	ctx := context.Background()
	mustCase(t, s, "c1")
	mustCase(t, s, "c2")

	msgs := []*CaseMessage{
		{ID: "m1", CaseID: "c1", Role: "user", Author: "ethan", PartsJSON: `[{"text":"Who came in?"}]`},
		{ID: "m2", CaseID: "c1", Role: "assistant", PartsJSON: `[{"text":"A van."}]`, Ended: "end_turn"},
		{ID: "m3", CaseID: "c2", Role: "user"},
		{ID: "m4", CaseID: "c1", Role: "assistant", Error: "The provider did not answer."},
	}
	for _, m := range msgs {
		if err := s.CaseMessages.Append(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	if msgs[0].Seq != 1 || msgs[1].Seq != 2 || msgs[2].Seq != 1 || msgs[3].Seq != 3 {
		t.Fatalf("seq per case: %d %d %d %d", msgs[0].Seq, msgs[1].Seq, msgs[2].Seq, msgs[3].Seq)
	}
	got, err := s.CaseMessages.ListByCase(ctx, "c1")
	if err != nil || len(got) != 3 {
		t.Fatalf("list: %v %d", err, len(got))
	}
	if got[0].ID != "m1" || got[0].Author != "ethan" || got[1].Ended != "end_turn" ||
		got[2].Error == "" || got[2].PartsJSON != "[]" || got[0].CreatedAt.IsZero() {
		t.Fatalf("messages not round-tripped: %+v %+v %+v", got[0], got[1], got[2])
	}
	if err := s.CaseMessages.Append(ctx, &CaseMessage{ID: "m5", CaseID: "nope", Role: "user"}); !errors.Is(err, ErrCaseNotFound) {
		t.Fatalf("want ErrCaseNotFound, got %v", err)
	}
}

func TestCaseExports(t *testing.T) {
	s := openCaseStore(t)
	ctx := context.Background()
	mustCase(t, s, "c1")
	mustCase(t, s, "c2")

	if e, err := s.CaseExports.LatestForCase(ctx, "c1"); err != nil || e != nil {
		t.Fatalf("no export yet: %v %+v", err, e)
	}
	if err := s.CaseExports.Insert(ctx, &CaseExport{ID: "x", CaseID: "nope", RequestedBy: "ethan"}); !errors.Is(err, ErrCaseNotFound) {
		t.Fatalf("want ErrCaseNotFound, got %v", err)
	}

	base := time.Now().UTC().Add(-time.Hour)
	for i, id := range []string{"e1", "e2", "e3"} {
		if err := s.CaseExports.Insert(ctx, &CaseExport{
			ID: id, CaseID: "c1", RequestedBy: "ethan", FilePath: "/vol/case-exports/" + id + ".zip",
			CreatedAt: base.Add(time.Duration(i) * time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.CaseExports.Insert(ctx, &CaseExport{ID: "other", CaseID: "c2", RequestedBy: "ethan"}); err != nil {
		t.Fatal(err)
	}

	if b, err := s.CaseExports.HasBuilding(ctx, "c1"); err != nil || !b {
		t.Fatalf("HasBuilding: %v %v", err, b)
	}
	if err := s.CaseExports.SetProgress(ctx, "e1", 0.5, "Cutting clip 1 of 2"); err != nil {
		t.Fatal(err)
	}
	e1, err := s.CaseExports.Get(ctx, "c1", "e1")
	if err != nil || e1.State != CaseExportBuilding || e1.Progress != 0.5 || e1.Stage != "Cutting clip 1 of 2" {
		t.Fatalf("progress: %v %+v", err, e1)
	}
	if _, err := s.CaseExports.Get(ctx, "c2", "e1"); !errors.Is(err, ErrCaseExportNotFound) {
		t.Fatalf("an export is only reachable through its case, got %v", err)
	}

	if err := s.CaseExports.MarkReady(ctx, "e1", "/vol/case-exports/e1.zip", 1234, "abc", `["Clip 2: the footage is gone"]`); err != nil {
		t.Fatal(err)
	}
	e1, _ = s.CaseExports.Get(ctx, "c1", "e1")
	if e1.State != CaseExportReady || e1.Progress != 1 || e1.Stage != "" || e1.SizeBytes != 1234 ||
		e1.SHA256 != "abc" || e1.SkippedJSON == "" || e1.ReadyAt.IsZero() {
		t.Fatalf("ready: %+v", e1)
	}
	// A late progress update does not reopen it.
	if err := s.CaseExports.SetProgress(ctx, "e1", 0.1, "late"); err != nil {
		t.Fatal(err)
	}
	if e1, _ = s.CaseExports.Get(ctx, "c1", "e1"); e1.Progress != 1 || e1.Stage != "" {
		t.Fatalf("a finished export took a late update: %+v", e1)
	}

	if err := s.CaseExports.MarkFailed(ctx, "e2", "The disk is full."); err != nil {
		t.Fatal(err)
	}
	if e2, _ := s.CaseExports.Get(ctx, "c1", "e2"); e2.State != CaseExportFailed || e2.Error != "The disk is full." {
		t.Fatalf("failed: %+v", e2)
	}
	if err := s.CaseExports.MarkFailed(ctx, "nope", "x"); !errors.Is(err, ErrCaseExportNotFound) {
		t.Fatalf("want ErrCaseExportNotFound, got %v", err)
	}

	latest, err := s.CaseExports.LatestForCase(ctx, "c1")
	if err != nil || latest == nil || latest.ID != "e3" {
		t.Fatalf("latest: %v %+v", err, latest)
	}
	older, err := s.CaseExports.ListOlder(ctx, "c1", "e3")
	if err != nil || len(older) != 2 || older[0].ID != "e2" || older[1].ID != "e1" {
		t.Fatalf("older: %v %+v", err, older)
	}
	for _, o := range older {
		if o.FilePath == "" {
			t.Fatal("older exports must carry their file path so the file can be removed")
		}
		if err := s.CaseExports.Delete(ctx, o.ID); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.CaseExports.Delete(ctx, "e1"); !errors.Is(err, ErrCaseExportNotFound) {
		t.Fatalf("want ErrCaseExportNotFound, got %v", err)
	}
	if all, _ := s.CaseExports.ListByCase(ctx, "c1"); len(all) != 1 || all[0].ID != "e3" {
		t.Fatalf("after delete: %+v", all)
	}

	// A restart fails whatever was still building, in every case.
	failed, err := s.CaseExports.FailAllBuilding(ctx, "The recorder restarted while this was being built.")
	if err != nil || len(failed) != 2 {
		t.Fatalf("FailAllBuilding: %v %d", err, len(failed))
	}
	for _, id := range [][2]string{{"c1", "e3"}, {"c2", "other"}} {
		e, _ := s.CaseExports.Get(ctx, id[0], id[1])
		if e.State != CaseExportFailed || e.Error == "" {
			t.Fatalf("%s should have failed: %+v", id[1], e)
		}
	}
	if b, _ := s.CaseExports.HasBuilding(ctx, "c1"); b {
		t.Fatal("nothing should be building now")
	}
	if again, err := s.CaseExports.FailAllBuilding(ctx, "x"); err != nil || len(again) != 0 {
		t.Fatalf("second FailAllBuilding: %v %d", err, len(again))
	}
}

func closeCase(t *testing.T, s *Store, id string) {
	t.Helper()
	closed := CaseStateClosed
	if _, _, err := s.Cases.Edit(context.Background(), id, func(*Case) (CaseEdit, error) {
		return CaseEdit{State: &closed}, nil
	}); err != nil {
		t.Fatal(err)
	}
}

// An edit writes only what it changes: decided on an old copy of the
// case, it must not put back what someone else changed since.
func TestCaseEditWritesOnlyWhatChanged(t *testing.T) {
	s := openCaseStore(t)
	ctx := context.Background()
	mustCase(t, s, "c1")
	t0 := time.Date(2026, 12, 1, 14, 0, 0, 0, time.UTC)

	// Someone renames the case from a page loaded a while ago...
	stale, err := s.Cases.Get(ctx, "c1")
	if err != nil {
		t.Fatal(err)
	}
	// ...and meanwhile a summary is written, an item widens the
	// window and the case is closed.
	if err := s.Cases.SetSummary(ctx, "c1", "A van came twice.", `{"kind":"ai"}`); err != nil {
		t.Fatal(err)
	}
	if err := s.CaseItems.Append(ctx, &CaseItem{
		ID: "a", CaseID: "c1", Kind: "clip", CameraID: "cam", From: t0, To: t0.Add(time.Minute), AddedByJSON: "{}",
	}, CaseItemAppend{WidenWindow: true}); err != nil {
		t.Fatal(err)
	}
	closeCase(t, s, "c1")

	title := "Renamed"
	before, after, err := s.Cases.Edit(ctx, "c1", func(cur *Case) (CaseEdit, error) {
		if cur.State != CaseStateClosed || cur.Summary == "" {
			t.Fatalf("the edit must be decided on the stored case, got %+v", cur)
		}
		// The page sends back the window and state it loaded.
		return CaseEdit{Title: &title, WindowStart: &cur.WindowStart, WindowEnd: &cur.WindowEnd, State: &cur.State}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if before.Title == title || after.Title != title || before.State != after.State {
		t.Fatalf("before %+v after %+v", before, after)
	}
	got, _ := s.Cases.Get(ctx, "c1")
	if got.Title != title || got.Summary != "A van came twice." || got.SummaryByJSON == "" ||
		!got.WindowStart.Equal(t0) || !got.WindowEnd.Equal(t0.Add(time.Minute)) ||
		got.State != CaseStateClosed || got.ClosedAt.IsZero() {
		t.Fatalf("the rename undid another change: %+v (read earlier: %+v)", got, stale)
	}

	// Reopening clears the closed time and says the state changed.
	open := CaseStateOpen
	before, after, err = s.Cases.Edit(ctx, "c1", func(*Case) (CaseEdit, error) { return CaseEdit{State: &open}, nil })
	if err != nil || before.State != CaseStateClosed || after.State != CaseStateOpen || !after.ClosedAt.IsZero() {
		t.Fatalf("reopen: %v %+v %+v", err, before, after)
	}
	if got, _ := s.Cases.Get(ctx, "c1"); got.State != CaseStateOpen || !got.ClosedAt.IsZero() {
		t.Fatalf("reopen not stored: %+v", got)
	}

	// A refused edit changes nothing.
	refused := errors.New("no")
	if _, _, err := s.Cases.Edit(ctx, "c1", func(*Case) (CaseEdit, error) {
		other := "Other"
		return CaseEdit{Title: &other}, refused
	}); !errors.Is(err, refused) {
		t.Fatalf("want the refusal back, got %v", err)
	}
	if got, _ := s.Cases.Get(ctx, "c1"); got.Title != title {
		t.Fatalf("a refused edit was stored: %+v", got)
	}
}

// A snapshot is one instant; as the first footage of a case it must
// still leave a window with some length.
func TestCaseWindowFromASnapshotHasLength(t *testing.T) {
	s := openCaseStore(t)
	ctx := context.Background()
	mustCase(t, s, "c1")
	t0 := time.Date(2026, 12, 1, 14, 0, 0, 0, time.UTC)
	if err := s.CaseItems.Append(ctx, &CaseItem{
		ID: "a", CaseID: "c1", Kind: "snapshot", CameraID: "cam", From: t0, To: t0, AddedByJSON: "{}",
	}, CaseItemAppend{WidenWindow: true}); err != nil {
		t.Fatal(err)
	}
	c, _ := s.Cases.Get(ctx, "c1")
	if !c.WindowStart.Equal(t0.Add(-time.Minute)) || !c.WindowEnd.Equal(t0.Add(time.Minute)) {
		t.Fatalf("window around a snapshot: %v %v", c.WindowStart, c.WindowEnd)
	}
	// A later snapshot outside widens to it exactly: there is length already.
	if err := s.CaseItems.Append(ctx, &CaseItem{
		ID: "b", CaseID: "c1", Kind: "snapshot", CameraID: "cam", From: t0.Add(time.Hour), To: t0.Add(time.Hour), AddedByJSON: "{}",
	}, CaseItemAppend{WidenWindow: true}); err != nil {
		t.Fatal(err)
	}
	c, _ = s.Cases.Get(ctx, "c1")
	if !c.WindowStart.Equal(t0.Add(-time.Minute)) || !c.WindowEnd.Equal(t0.Add(time.Hour)) {
		t.Fatalf("window widened by a snapshot: %v %v", c.WindowStart, c.WindowEnd)
	}
}

func TestCasesAutoColumnsRoundTrip(t *testing.T) {
	s := openCaseStore(t)
	ctx := context.Background()

	// A case a person opens says so without being told.
	if c, _ := s.Cases.Get(ctx, mustCase(t, s, "by-hand").ID); c.Origin != CaseOriginUser || c.Review != "" ||
		c.Score != 0 || c.Category != "" || c.ReviewedByJSON != "" || !c.ReviewedAt.IsZero() {
		t.Fatalf("a person's case: %+v", c)
	}

	ev := &CaseItem{ID: "it1", Kind: "event", CameraID: "cam1", From: time.Now().UTC(), AddedByJSON: "{}"}
	if err := s.Cases.InsertWithItem(ctx, &Case{ID: "auto", Title: "Person at Gate", OpenedByJSON: `{"kind":"ai"}`,
		Origin: CaseOriginAuto, Review: CaseReviewNeeded, Score: 82, Category: "person"}, ev); err != nil {
		t.Fatal(err)
	}
	c, err := s.Cases.Get(ctx, "auto")
	if err != nil || c.Origin != CaseOriginAuto || c.Review != CaseReviewNeeded || c.Score != 82 || c.Category != "person" ||
		!c.ReviewedAt.IsZero() {
		t.Fatalf("auto case: %v %+v", err, c)
	}

	needing, err := s.Cases.ListFiltered(ctx, CaseFilter{Review: CaseReviewNeeded})
	if err != nil || len(needing) != 1 || needing[0].ID != "auto" {
		t.Fatalf("review filter: %v %+v", err, needing)
	}
	if both, _ := s.Cases.ListFiltered(ctx, CaseFilter{State: CaseStateClosed, Review: CaseReviewNeeded}); len(both) != 0 {
		t.Fatalf("state and review together: %+v", both)
	}
	if all, _ := s.Cases.List(ctx, ""); len(all) != 2 || all[0].Origin == "" {
		t.Fatalf("list: %+v", all)
	}

	// Dismissing is one write: review, who, when, and the close.
	dismissed, closed := CaseReviewDismissed, CaseStateClosed
	before, after, err := s.Cases.Edit(ctx, "auto", func(cur *Case) (CaseEdit, error) {
		if cur.Review != CaseReviewNeeded {
			t.Fatalf("decide should see the stored review, got %q", cur.Review)
		}
		return CaseEdit{Review: &dismissed, ReviewedByJSON: `{"kind":"user","id":"u1"}`, State: &closed}, nil
	})
	if err != nil || before.Review != CaseReviewNeeded || after.Review != CaseReviewDismissed {
		t.Fatalf("edit: %v %+v %+v", err, before, after)
	}
	c, _ = s.Cases.Get(ctx, "auto")
	if c.Review != CaseReviewDismissed || c.State != CaseStateClosed || c.ReviewedByJSON != `{"kind":"user","id":"u1"}` ||
		c.ReviewedAt.IsZero() || c.ClosedAt.IsZero() || c.Score != 82 || c.Category != "person" {
		t.Fatalf("dismissed case: %+v", c)
	}
	// An edit that leaves the review alone keeps who reviewed it.
	title := "Renamed"
	if _, _, err := s.Cases.Edit(ctx, "auto", func(*Case) (CaseEdit, error) { return CaseEdit{Title: &title}, nil }); err != nil {
		t.Fatal(err)
	}
	if c, _ = s.Cases.Get(ctx, "auto"); c.Review != CaseReviewDismissed || c.ReviewedByJSON == "" || c.ReviewedAt.IsZero() {
		t.Fatalf("a rename changed the review: %+v", c)
	}
}

func TestCasesRaiseScore(t *testing.T) {
	s := openCaseStore(t)
	ctx := context.Background()
	if err := s.Cases.Insert(ctx, &Case{ID: "auto", Title: "x", OpenedByJSON: "{}", Origin: CaseOriginAuto,
		Review: CaseReviewNeeded, Score: 75, Category: "vehicle"}); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		score        int
		category     string
		wantChanged  bool
		wantScore    int
		wantCategory string
	}{
		{70, "animal", false, 75, "vehicle"},
		{75, "animal", false, 75, "vehicle"},
		{91, "person", true, 91, "person"},
	} {
		changed, err := s.Cases.RaiseScore(ctx, "auto", step.score, step.category)
		if err != nil || changed != step.wantChanged {
			t.Fatalf("raise to %d: changed=%v err=%v", step.score, changed, err)
		}
		if c, _ := s.Cases.Get(ctx, "auto"); c.Score != step.wantScore || c.Category != step.wantCategory {
			t.Fatalf("after %d: %+v", step.score, c)
		}
	}
	if _, err := s.Cases.RaiseScore(ctx, "nope", 99, "person"); !errors.Is(err, ErrCaseNotFound) {
		t.Fatalf("want ErrCaseNotFound, got %v", err)
	}
}

func TestCasesFindAutoNeedingReview(t *testing.T) {
	s := openCaseStore(t)
	ctx := context.Background()
	t0 := time.Date(2026, 12, 1, 22, 0, 0, 0, time.UTC)
	add := func(id, origin, review, state, cam string, created time.Time) {
		t.Helper()
		c := &Case{ID: id, Title: id, OpenedByJSON: "{}", Origin: origin, Review: review, State: state,
			WindowStart: t0, WindowEnd: t0.Add(5 * time.Minute), CreatedAt: created}
		it := &CaseItem{ID: "it-" + id, Kind: "event", CameraID: cam, From: t0, AddedByJSON: "{}"}
		if err := s.Cases.InsertWithItem(ctx, c, it); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC()
	add("match", CaseOriginAuto, CaseReviewNeeded, CaseStateOpen, "cam1", now.Add(-20*24*time.Hour))
	add("confirmed", CaseOriginAuto, CaseReviewConfirmed, CaseStateOpen, "cam1", now.Add(-time.Hour))
	add("by-hand", CaseOriginUser, "", CaseStateOpen, "cam1", now.Add(-time.Hour))
	add("other-cam", CaseOriginAuto, CaseReviewNeeded, CaseStateOpen, "cam9", now.Add(-time.Hour))

	find := func(from, to time.Time, cams ...string) string {
		t.Helper()
		c, err := s.Cases.FindAutoNeedingReview(ctx, from, to, cams)
		if err != nil {
			t.Fatal(err)
		}
		if c == nil {
			return ""
		}
		return c.ID
	}
	if got := find(t0.Add(4*time.Minute), t0.Add(8*time.Minute), "cam2", "cam1"); got != "match" {
		t.Fatalf("overlapping window and a shared camera: %q", got)
	}
	if got := find(t0.Add(-3*time.Minute), t0, "cam1"); got != "match" {
		t.Fatalf("windows that touch overlap: %q", got)
	}
	if got := find(t0.Add(6*time.Minute), t0.Add(8*time.Minute), "cam1"); got != "" {
		t.Fatalf("after the window: %q", got)
	}
	if got := find(t0, t0.Add(time.Minute), "cam2"); got != "" {
		t.Fatalf("no shared camera: %q", got)
	}
	if got := find(t0, t0.Add(time.Minute)); got != "" {
		t.Fatalf("no cameras: %q", got)
	}

	// A case that has no item yet is found through the incident it was
	// opened for: the link is written before the first item.
	bare := &Case{ID: "bare", Title: "bare", OpenedByJSON: "{}", Origin: CaseOriginAuto, Review: CaseReviewNeeded,
		State: CaseStateOpen, WindowStart: t0.Add(time.Hour), WindowEnd: t0.Add(time.Hour + 5*time.Minute), CreatedAt: now}
	if err := s.Cases.Insert(ctx, bare); err != nil {
		t.Fatal(err)
	}
	if got := find(t0.Add(time.Hour), t0.Add(time.Hour+time.Minute), "cam7"); got != "" {
		t.Fatalf("a case with no item and no incident: %q", got)
	}
	if err := s.AIIncidents.Insert(ctx, &AIIncident{ID: "opener", CaseID: "bare", CameraIDs: []string{"cam6", "cam7"},
		State: AIIncidentInvestigating, StartedAt: now, EndedAt: now}); err != nil {
		t.Fatal(err)
	}
	if got := find(t0.Add(time.Hour), t0.Add(time.Hour+time.Minute), "cam7"); got != "bare" {
		t.Fatalf("a case with no item, through its incident: %q", got)
	}
	if got := find(t0.Add(time.Hour), t0.Add(time.Hour+time.Minute), "cam1"); got != "" {
		t.Fatalf("its incident is on other cameras: %q", got)
	}

	// An audit anomaly has no camera: it joins the case an earlier
	// one opened in the last while.
	for _, in := range []*AIIncident{
		{ID: "old", Kind: AIIncidentKindAudit, CaseID: "match", StartedAt: now, EndedAt: now, CreatedAt: now.Add(-2 * time.Hour)},
		{ID: "ev", Kind: AIIncidentKindEvents, CaseID: "other-cam", StartedAt: now, EndedAt: now, CreatedAt: now.Add(-time.Minute)},
		{ID: "done", Kind: AIIncidentKindAudit, CaseID: "confirmed", StartedAt: now, EndedAt: now, CreatedAt: now.Add(-time.Minute)},
	} {
		if err := s.AIIncidents.Insert(ctx, in); err != nil {
			t.Fatal(err)
		}
	}
	if c, err := s.Cases.FindAutoNeedingReviewByIncidentKind(ctx, AIIncidentKindAudit, now.Add(-time.Hour)); err != nil || c != nil {
		t.Fatalf("nothing recent enough: %v %+v", err, c)
	}
	if c, err := s.Cases.FindAutoNeedingReviewByIncidentKind(ctx, AIIncidentKindAudit, now.Add(-3*time.Hour)); err != nil || c == nil || c.ID != "match" {
		t.Fatalf("the case of the earlier anomaly: %v %+v", err, c)
	}

	// Limits count what auto investigations opened, whatever happened
	// to it since.
	if n, err := s.Cases.CountAutoSince(ctx, now.Add(-2*time.Hour)); err != nil || n != 3 {
		t.Fatalf("count since two hours ago: %d %v", n, err)
	}
	if n, _ := s.Cases.CountAutoSince(ctx, now.Add(-30*24*time.Hour)); n != 4 {
		t.Fatalf("count since a month ago: %d", n)
	}

	overdue, err := s.Cases.ListReviewOverdue(ctx, now.Add(-14*24*time.Hour))
	if err != nil || len(overdue) != 1 || overdue[0].ID != "match" {
		t.Fatalf("overdue: %v %+v", err, overdue)
	}
}
