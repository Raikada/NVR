package store

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

var footageT0 = time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)

// footageSeg is a record of one hour starting hour hours after
// footageT0, with nothing in it.
func footageSeg(cam string, hour int) *FootageSegment {
	start := footageT0.Add(time.Duration(hour) * time.Hour)
	return &FootageSegment{
		CameraID:   cam,
		Path:       fmt.Sprintf("/rec/%s/%03d.mp4", cam, hour),
		StartedAt:  start,
		EndedAt:    start.Add(time.Hour),
		Final:      true,
		WatchedPct: 100,
		Class:      FootageQuiet,
	}
}

func mustUpsertFootage(t *testing.T, s *Store, seg *FootageSegment, want bool) *FootageSegment {
	t.Helper()
	ctx := context.Background()
	if err := s.Footage.Upsert(ctx, seg, want); err != nil {
		t.Fatalf("upsert %s: %v", seg.Path, err)
	}
	got, err := s.Footage.GetByPath(ctx, seg.Path)
	if err != nil {
		t.Fatalf("get %s: %v", seg.Path, err)
	}
	return got
}

func footageSearchRow(t *testing.T, s *Store, id int64) (description, seen string, found bool) {
	t.Helper()
	rows, err := s.DB.Query(`SELECT description, seen FROM footage_fts WHERE rowid = ?`, id)
	if err != nil {
		t.Fatalf("read search row: %v", err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		if err := rows.Scan(&description, &seen); err != nil {
			t.Fatalf("scan search row: %v", err)
		}
		n++
	}
	if n > 1 {
		t.Fatalf("record %d has %d search rows", id, n)
	}
	return description, seen, n == 1
}

func footagePaths(segs []*FootageSegment) []string {
	out := make([]string, 0, len(segs))
	for _, s := range segs {
		out = append(out, s.Path)
	}
	return out
}

func mustSearchFootage(t *testing.T, s *Store, q FootageQuery) []string {
	t.Helper()
	got, _, err := s.Footage.Search(context.Background(), q)
	if err != nil {
		t.Fatalf("search %+v: %v", q, err)
	}
	return footagePaths(got)
}

func TestFootage_EventInteresting(t *testing.T) {
	for typ, want := range map[string]bool{
		"motion": false, "camera_online": false, "camera_offline": false,
		"person": true, "vehicle": true, "doorbell": true, "line_cross": true,
		"bookmark": true, "talk": true, "something_new": true,
	} {
		if got := FootageEventInteresting(typ); got != want {
			t.Errorf("FootageEventInteresting(%q) = %v, want %v", typ, got, want)
		}
	}
}

func TestFootage_UpsertMinutesNeverLowers(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	peak := footageT0.Add(12 * time.Second)
	minute := footageT0.Unix() / 60
	first := FootageMinute{
		CameraID: "cam", Minute: minute, Samples: 300, MotionSamples: 40,
		Objects: map[string]FootageMinuteObject{"person": {Kind: "person", IDs: []string{"a", "b"}}},
		PeakAt:  peak,
	}
	if err := s.Footage.UpsertMinutes(ctx, []FootageMinute{first}); err != nil {
		t.Fatalf("first write: %v", err)
	}
	read := func() FootageMinute {
		t.Helper()
		got, err := s.Footage.Minutes(ctx, "cam", minute, minute+1)
		if err != nil || len(got) != 1 {
			t.Fatalf("minutes: %v, %d rows", err, len(got))
		}
		return got[0]
	}
	if got := read(); !reflect.DeepEqual(got.Objects, first.Objects) || !got.PeakAt.Equal(peak) ||
		got.Samples != 300 || got.MotionSamples != 40 {
		t.Fatalf("after the first write: %+v", got)
	}

	// Smaller numbers, fewer objects and another peak change nothing.
	if err := s.Footage.UpsertMinutes(ctx, []FootageMinute{{
		CameraID: "cam", Minute: minute, Samples: 10, MotionSamples: 1,
		Objects: map[string]FootageMinuteObject{"cat": {Kind: "animal", IDs: []string{"z"}}},
		PeakAt:  peak.Add(20 * time.Second),
	}}); err != nil {
		t.Fatalf("smaller write: %v", err)
	}
	if got := read(); got.Samples != 300 || got.MotionSamples != 40 ||
		!reflect.DeepEqual(got.Objects, first.Objects) || !got.PeakAt.Equal(peak) {
		t.Fatalf("a smaller write lowered the row: %+v", got)
	}

	// Larger numbers and more objects win; the peak stays.
	more := map[string]FootageMinuteObject{
		"person": {Kind: "person", IDs: []string{"a", "b", "c"}},
		"truck":  {Kind: "vehicle", IDs: []string{"t"}},
	}
	if err := s.Footage.UpsertMinutes(ctx, []FootageMinute{{
		CameraID: "cam", Minute: minute, Samples: 310, MotionSamples: 55, Objects: more,
		PeakAt: peak.Add(-5 * time.Second),
	}}); err != nil {
		t.Fatalf("larger write: %v", err)
	}
	if got := read(); got.Samples != 310 || got.MotionSamples != 55 ||
		!reflect.DeepEqual(got.Objects, more) || !got.PeakAt.Equal(peak) {
		t.Fatalf("after a larger write: %+v", got)
	}
}

func TestFootage_MinutesRangeAndDelete(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	var rows []FootageMinute
	for i := int64(0); i < 5; i++ {
		rows = append(rows, FootageMinute{CameraID: "cam", Minute: 100 + i, Samples: 5})
	}
	rows = append(rows, FootageMinute{CameraID: "other", Minute: 101, Samples: 5})
	if err := s.Footage.UpsertMinutes(ctx, rows); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := s.Footage.UpsertMinutes(ctx, nil); err != nil {
		t.Fatalf("writing nothing: %v", err)
	}
	got, err := s.Footage.Minutes(ctx, "cam", 101, 104)
	if err != nil {
		t.Fatalf("minutes: %v", err)
	}
	if len(got) != 3 || got[0].Minute != 101 || got[2].Minute != 103 {
		t.Fatalf("101 <= minute < 104: %+v", got)
	}
	// A row with nothing in it reads back with no objects and no peak.
	if len(got[0].Objects) != 0 || !got[0].PeakAt.IsZero() {
		t.Fatalf("an empty minute: %+v", got[0])
	}
	n, err := s.Footage.DeleteMinutesBefore(ctx, 102)
	if err != nil || n != 3 {
		t.Fatalf("delete before 102: n=%d err=%v", n, err)
	}
	if got, _ := s.Footage.Minutes(ctx, "cam", 0, 1000); len(got) != 3 || got[0].Minute != 102 {
		t.Fatalf("after the delete: %+v", got)
	}
}

func TestFootage_Upsert(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()

	if _, err := s.Footage.GetByPath(ctx, "/rec/none.mp4"); !errors.Is(err, ErrFootageNotFound) {
		t.Fatalf("a missing record: %v", err)
	}

	seg := footageSeg("cam", 0)
	seg.Final = false
	seg.WatchedPct = 50
	seg.Class = FootageUnknown
	got := mustUpsertFootage(t, s, seg, false)
	if got.ID == 0 || got.Final || got.WatchedPct != 50 || got.Class != FootageUnknown ||
		got.DescState != FootageDescNone || len(got.Kinds) != 0 || len(got.Objects) != 0 ||
		!got.StartedAt.Equal(seg.StartedAt) || !got.EndedAt.Equal(seg.EndedAt) || got.UpdatedAt.IsZero() {
		t.Fatalf("after the insert: %+v", got)
	}
	id := got.ID
	if _, seen, ok := footageSearchRow(t, s, id); !ok || seen != "" {
		t.Fatalf("search row after the insert: %q found=%v", seen, ok)
	}

	// While it is not final every computed field follows.
	seg.WatchedPct, seg.MotionPct, seg.ActiveMinutes = 100, 25, 15
	seg.Objects = []FootageCount{{Label: "person", Kind: "person", Count: 2}, {Label: "pickup_truck", Kind: "vehicle", Count: 1}}
	seg.Events = []FootageCount{{Label: "line_cross", Count: 3}}
	seg.Kinds = []string{"vehicle", "person", "line_cross", "person", ""}
	seg.Moments = []FootageMoment{{At: seg.StartedAt.Add(5 * time.Minute), What: "person"}}
	seg.Class = FootageInteresting
	seg.EndedAt = seg.EndedAt.Add(time.Minute)
	got = mustUpsertFootage(t, s, seg, false)
	if got.ID != id || got.WatchedPct != 100 || got.MotionPct != 25 || got.ActiveMinutes != 15 ||
		got.Class != FootageInteresting || !got.EndedAt.Equal(seg.EndedAt) ||
		!reflect.DeepEqual(got.Objects, seg.Objects) || !reflect.DeepEqual(got.Events, seg.Events) ||
		!reflect.DeepEqual(got.Kinds, []string{"line_cross", "person", "vehicle"}) ||
		len(got.Moments) != 1 || !got.Moments[0].At.Equal(seg.Moments[0].At) || got.Moments[0].What != "person" {
		t.Fatalf("after the update: %+v", got)
	}
	if got.DescState != FootageDescNone {
		t.Fatalf("the state moved without wantDescription: %q", got.DescState)
	}
	if _, seen, _ := footageSearchRow(t, s, id); seen != "person pickup truck line cross person vehicle" {
		t.Fatalf("search row after the update: %q", seen)
	}

	// wantDescription moves "" to "wanted" and nothing else.
	if got = mustUpsertFootage(t, s, seg, true); got.DescState != FootageDescWanted {
		t.Fatalf("wantDescription: %q", got.DescState)
	}
	if err := s.Footage.SetDescState(ctx, id, FootageDescSkipped); err != nil {
		t.Fatalf("set skipped: %v", err)
	}
	if got = mustUpsertFootage(t, s, seg, true); got.DescState != FootageDescSkipped {
		t.Fatalf("wantDescription moved %q", got.DescState)
	}
	// What the caller puts in the description fields is ignored.
	if err := s.Footage.SetDescription(ctx, id, "A van stops.", "model-a", footageT0); err != nil {
		t.Fatalf("set description: %v", err)
	}
	seg.Description, seg.DescState, seg.DescModel, seg.DescAttempts = "other", FootageDescFailed, "x", 9
	seg.Final = true
	got = mustUpsertFootage(t, s, seg, true)
	if !got.Final || got.Description != "A van stops." || got.DescState != FootageDescDone ||
		got.DescModel != "model-a" || got.DescAttempts != 0 || !got.DescribedAt.Equal(footageT0) {
		t.Fatalf("after the final write: %+v", got)
	}
	if desc, seen, _ := footageSearchRow(t, s, id); desc != "A van stops." || !strings.Contains(seen, "pickup truck") {
		t.Fatalf("search row lost the description: %q / %q", desc, seen)
	}

	// Once final, nothing changes.
	before := got
	later := footageSeg("cam", 0)
	later.Final = false
	later.WatchedPct, later.MotionPct, later.Class = 1, 99, FootageQuiet
	later.Kinds = []string{"animal"}
	later.Objects = []FootageCount{{Label: "dog", Kind: "animal", Count: 1}}
	got = mustUpsertFootage(t, s, later, true)
	if !reflect.DeepEqual(got, before) {
		t.Fatalf("a final record changed:\n was %+v\n now %+v", before, got)
	}
	if _, seen, _ := footageSearchRow(t, s, id); strings.Contains(seen, "dog") {
		t.Fatalf("the search row of a final record changed: %q", seen)
	}

	// A new record that wants a description starts as wanted; with no
	// class it is unknown.
	fresh := footageSeg("cam", 1)
	fresh.Class = ""
	if got = mustUpsertFootage(t, s, fresh, true); got.DescState != FootageDescWanted || got.Class != FootageUnknown {
		t.Fatalf("a new wanted record: %+v", got)
	}
	if err := s.Footage.Upsert(ctx, &FootageSegment{}, false); err == nil {
		t.Fatal("a record with no path was accepted")
	}

	idx, err := s.Footage.Indexed(ctx, "cam")
	if err != nil || len(idx) != 2 || !idx[seg.Path] || !idx[fresh.Path] {
		t.Fatalf("indexed: %v err=%v", idx, err)
	}
	if idx, _ := s.Footage.Indexed(ctx, "nobody"); len(idx) != 0 {
		t.Fatalf("indexed of another camera: %v", idx)
	}
}

func TestFootage_MarkInterestingAndDelete(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	var ids []int64
	for h := 0; h < 4; h++ {
		seg := footageSeg("cam", h)
		seg.Kinds = []string{"motion"}
		ids = append(ids, mustUpsertFootage(t, s, seg, false).ID)
	}
	p0, p1 := footageSeg("cam", 0).Path, footageSeg("cam", 1).Path

	if err := s.Footage.MarkInteresting(ctx, p0); err != nil {
		t.Fatalf("mark: %v", err)
	}
	if got, _ := s.Footage.GetByPath(ctx, p0); got.Class != FootageInteresting || !got.Final {
		t.Fatalf("after mark: %+v", got)
	}
	if err := s.Footage.MarkInteresting(ctx, "/rec/none.mp4"); err != nil {
		t.Fatalf("marking a missing record: %v", err)
	}

	if err := s.Footage.DeleteByPath(ctx, p1); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if err := s.Footage.DeleteByPath(ctx, p1); err != nil {
		t.Fatalf("deleting a missing record: %v", err)
	}
	if _, err := s.Footage.GetByPath(ctx, p1); !errors.Is(err, ErrFootageNotFound) {
		t.Fatalf("the record is still there: %v", err)
	}
	if _, _, ok := footageSearchRow(t, s, ids[1]); ok {
		t.Fatal("the search row outlived its record")
	}

	// Hours 0 and 2 ended before the end of hour 2 plus a moment; hour 3 did not.
	n, err := s.Footage.DeleteEndedBefore(ctx, footageT0.Add(3*time.Hour).Add(time.Second))
	if err != nil || n != 2 {
		t.Fatalf("delete ended before: n=%d err=%v", n, err)
	}
	if idx, _ := s.Footage.Indexed(ctx, "cam"); len(idx) != 1 || !idx[footageSeg("cam", 3).Path] {
		t.Fatalf("left after the delete: %v", idx)
	}
	var rows int
	if err := s.DB.QueryRow(`SELECT COUNT(*) FROM footage_fts`).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("search rows left: %d err=%v", rows, err)
	}
}

// seedFootageSearch writes six records and returns their paths by name.
func seedFootageSearch(t *testing.T, s *Store) map[string]string {
	t.Helper()
	ctx := context.Background()
	paths := map[string]string{}
	add := func(name, cam string, hour int, edit func(*FootageSegment)) *FootageSegment {
		seg := footageSeg(cam, hour)
		if edit != nil {
			edit(seg)
		}
		paths[name] = seg.Path
		return mustUpsertFootage(t, s, seg, false)
	}
	add("quiet", "a", 0, nil) // no activity: never returned
	add("person", "a", 1, func(f *FootageSegment) {
		f.Kinds = []string{"person", "motion"}
		f.Objects = []FootageCount{{Label: "person", Kind: "person", Count: 1}}
		f.MotionPct = 40
		f.Class = FootageInteresting
	})
	add("truck", "a", 2, func(f *FootageSegment) {
		f.Kinds = []string{"vehicle"}
		f.Objects = []FootageCount{{Label: "truck", Kind: "vehicle", Count: 1}}
		f.MotionPct = 10
		f.Class = FootageInteresting
	})
	add("line", "b", 1, func(f *FootageSegment) {
		f.Kinds = []string{"line_cross"}
		f.Events = []FootageCount{{Label: "line_cross", Count: 1}}
		f.MotionPct = 5
		f.Class = FootageInteresting
	})
	add("lineX", "b", 2, func(f *FootageSegment) {
		f.Kinds = []string{"lineXcross"}
		f.MotionPct = 80
		f.Class = FootageInteresting
	})
	parcel := add("parcel", "b", 3, func(f *FootageSegment) {
		f.Kinds = []string{"person", "doorbell"}
		f.MotionPct = 60
		f.Class = FootageInteresting
		f.Final = false
	})
	if err := s.Footage.SetDescription(ctx, parcel.ID, "A man walks to the door carrying a parcel", "m", footageT0); err != nil {
		t.Fatalf("describe: %v", err)
	}
	return paths
}

func TestFootage_Search(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	p := seedFootageSearch(t, s)
	want := func(name string, q FootageQuery, names ...string) {
		t.Helper()
		exp := make([]string, 0, len(names))
		for _, n := range names {
			exp = append(exp, p[n])
		}
		if got := mustSearchFootage(t, s, q); !reflect.DeepEqual(got, exp) {
			t.Errorf("%s:\n got  %v\n want %v", name, got, exp)
		}
	}

	// Newest first; of two that started together the later record first.
	// The record with no activity is never there.
	want("everything", FootageQuery{}, "parcel", "lineX", "truck", "line", "person")
	want("one camera", FootageQuery{CameraIDs: []string{"a"}}, "truck", "person")
	want("two cameras", FootageQuery{CameraIDs: []string{"a", "b"}}, "parcel", "lineX", "truck", "line", "person")
	want("no such camera", FootageQuery{CameraIDs: []string{"zz"}})
	want("kind person", FootageQuery{Kinds: []string{"person"}}, "parcel", "person")
	want("kind vehicle or doorbell", FootageQuery{Kinds: []string{"vehicle", "doorbell"}}, "parcel", "truck")
	want("kind line_cross is not lineXcross", FootageQuery{Kinds: []string{"line_cross"}}, "line")
	want("part of a kind", FootageQuery{Kinds: []string{"pers"}})
	want("a kind with wildcards", FootageQuery{Kinds: []string{"%"}})
	want("motion 40", FootageQuery{MinMotion: 40}, "parcel", "lineX", "person")
	want("motion 81", FootageQuery{MinMotion: 81})
	want("words", FootageQuery{Words: "parcel"}, "parcel")
	want("combined", FootageQuery{CameraIDs: []string{"b"}, Kinds: []string{"person", "line_cross"}, MinMotion: 50,
		Words: "door", From: footageT0, To: footageT0.Add(10 * time.Hour)}, "parcel")
	want("combined, wrong camera", FootageQuery{CameraIDs: []string{"a"}, Kinds: []string{"person"}, Words: "door"})

	// Overlap: hour 1 is [T+1h, T+2h). A range that ends at its start or
	// starts at its end does not touch it; one that reaches a second in does.
	h := func(d time.Duration) time.Time { return footageT0.Add(d) }
	want("to at the start of hour 1", FootageQuery{To: h(time.Hour)})
	want("to just inside hour 1", FootageQuery{To: h(time.Hour + time.Second)}, "line", "person")
	want("from at the end of hour 1", FootageQuery{From: h(2 * time.Hour)}, "parcel", "lineX", "truck")
	want("from just before the end of hour 1", FootageQuery{From: h(2*time.Hour - time.Second), To: h(2 * time.Hour)}, "line", "person")
	want("a range inside hour 2", FootageQuery{From: h(2*time.Hour + 10*time.Minute), To: h(2*time.Hour + 20*time.Minute)}, "lineX", "truck")

	// A record with no kinds but a description did have activity.
	bare := mustUpsertFootage(t, s, footageSeg("c", 9), false)
	if err := s.Footage.SetDescription(ctx, bare.ID, "Leaves blow across the yard", "m", footageT0); err != nil {
		t.Fatalf("describe: %v", err)
	}
	if got := mustSearchFootage(t, s, FootageQuery{CameraIDs: []string{"c"}}); len(got) != 1 {
		t.Fatalf("a described record with no kinds: %v", got)
	}

	// A row with JSON that cannot be read comes back with the field empty.
	if _, err := s.DB.Exec(`UPDATE footage_segments SET objects_json = '{broken' WHERE path = ?`, p["truck"]); err != nil {
		t.Fatalf("break a row: %v", err)
	}
	got, _, err := s.Footage.Search(ctx, FootageQuery{Kinds: []string{"vehicle"}})
	if err != nil || len(got) != 1 || got[0].Objects != nil || got[0].MotionPct != 10 {
		t.Fatalf("search over a broken row: %+v err=%v", got, err)
	}
	if _, err := s.Footage.GetByPath(ctx, p["truck"]); err == nil {
		t.Fatal("GetByPath read a row with broken JSON")
	}
}

func TestFootage_SearchPaging(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	const total = 11
	for i := 0; i < total; i++ {
		// Two cameras share every hour, so started_at alone does not order them.
		seg := footageSeg(fmt.Sprintf("cam%d", i%2), i/2)
		seg.Kinds = []string{"motion"}
		mustUpsertFootage(t, s, seg, false)
	}
	all := mustSearchFootage(t, s, FootageQuery{Limit: 100})
	if len(all) != total {
		t.Fatalf("one page of everything: %d", len(all))
	}

	var paged []string
	cursor := ""
	for page := 0; ; page++ {
		if page > total {
			t.Fatal("paging does not end")
		}
		got, next, err := s.Footage.Search(ctx, FootageQuery{Limit: 3, Cursor: cursor})
		if err != nil {
			t.Fatalf("page %d: %v", page, err)
		}
		if len(got) == 0 || len(got) > 3 {
			t.Fatalf("page %d has %d records", page, len(got))
		}
		paged = append(paged, footagePaths(got)...)
		if next == "" {
			break
		}
		last := got[len(got)-1]
		if next != fmt.Sprintf("%s|%d", FormatTime(last.StartedAt), last.ID) {
			t.Fatalf("cursor %q is not the last row of the page", next)
		}
		cursor = next
	}
	if !reflect.DeepEqual(paged, all) {
		t.Fatalf("paged:\n got  %v\n want %v", paged, all)
	}

	// A page that ends exactly on the last record has no cursor.
	if _, next, _ := s.Footage.Search(ctx, FootageQuery{Limit: total}); next != "" {
		t.Fatalf("cursor after the last record: %q", next)
	}
	// A limit out of range means 30.
	for i := total; i < 40; i++ {
		seg := footageSeg("more", i)
		seg.Kinds = []string{"motion"}
		mustUpsertFootage(t, s, seg, false)
	}
	for _, limit := range []int{0, -1, 101} {
		if got, next, _ := s.Footage.Search(ctx, FootageQuery{Limit: limit}); len(got) != 30 || next == "" {
			t.Fatalf("limit %d: %d records, cursor %q", limit, len(got), next)
		}
	}

	for _, bad := range []string{"x", "|", "2026-11-20T10:00:00.000Z", "2026-11-20T10:00:00.000Z|", "2026-11-20T10:00:00.000Z|abc",
		"yesterday|4", "|4", "2026-11-20T10:00:00.000Z|-1", "1' OR 1=1 --|1"} {
		if _, _, err := s.Footage.Search(ctx, FootageQuery{Cursor: bad}); !errors.Is(err, ErrFootageBadCursor) {
			t.Errorf("cursor %q: err=%v", bad, err)
		}
	}
}

func TestFootage_SearchWords(t *testing.T) {
	s := mustOpenStore(t)
	p := seedFootageSearch(t, s)
	find := func(words string) []string {
		t.Helper()
		return mustSearchFootage(t, s, FootageQuery{Words: words})
	}
	one := func(words, name string) {
		t.Helper()
		if got := find(words); !reflect.DeepEqual(got, []string{p[name]}) {
			t.Errorf("%q: got %v, want %s", words, got, p[name])
		}
	}
	one("walking parcels", "parcel") // stemming
	one("WALKED  Door!", "parcel")
	one("truck", "truck")     // a label, no description
	one("tru", "truck")       // a word being typed
	one("doorbell", "parcel") // a kind
	one("line cross", "line") // "_" is a space in the search row
	one("line_cross", "line")
	if got := find("parcel truck"); len(got) != 0 {
		t.Errorf("every word must match: %v", got)
	}
	if got := find("giraffe"); len(got) != 0 {
		t.Errorf("a word nobody wrote: %v", got)
	}
	// No word: the filter is left out.
	if got := find("  ?! "); len(got) != 5 {
		t.Errorf("no words: %d records", len(got))
	}
}

func TestFootage_MatchExpr(t *testing.T) {
	for in, want := range map[string]string{
		"":                    "",
		"   ":                 "",
		`"`:                   "",
		"*":                   "",
		":":                   "",
		"NEAR(":               `"NEAR"*`,
		`foo" OR bar*`:        `"foo" "OR" "bar"*`,
		"-x":                  `"x"*`,
		"Walking PARCELS":     `"Walking" "PARCELS"*`,
		"line_cross":          `"line" "cross"*`,
		"café 24h":            `"café" "24h"*`,
		"a b c d e f g h i j": `"a" "b" "c" "d" "e" "f" "g" "h"*`,
		"description:door":    `"description" "door"*`,
		"a AND NOT b":         `"a" "AND" "NOT" "b"*`,
	} {
		if got := FootageMatchExpr(in); got != want {
			t.Errorf("FootageMatchExpr(%q) = %q, want %q", in, got, want)
		}
	}

	// Whatever is typed, the search runs.
	s := mustOpenStore(t)
	seedFootageSearch(t, s)
	for _, words := range []string{
		`foo" OR bar*`, "NEAR(", ":", "-x", "", `"`, `""`, "*", "^", "(", ")", "a AND", "OR", "NOT", "AND OR NOT",
		"NEAR(a b, 3)", "description:door", "{description seen}: a", "a + b", "a*b", "'; DROP TABLE footage_segments; --",
		"\x00", "door\x00bell", "日本語 🚚", "ǅ", strings.Repeat("word ", 500), strings.Repeat("x", 5000),
	} {
		if _, _, err := s.Footage.Search(context.Background(), FootageQuery{Words: words}); err != nil {
			t.Errorf("search for %q: %v", words, err)
		}
	}
	if got := mustSearchFootage(t, s, FootageQuery{}); len(got) != 5 {
		t.Fatalf("the records after all that: %d", len(got))
	}
}

// A word is found whatever its case, in the search and in the stored
// text, also in a script whose lower case the tokenizer does not know
// (Cherokee).
func TestFootage_SearchWordCase(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	seg := footageSeg("a", 0)
	seg.Class = FootageInteresting
	rec := mustUpsertFootage(t, s, seg, true)
	if err := s.Footage.SetDescription(ctx, rec.ID, "ᏣᎳᎩ man Walks past the GATE, Straße", "model", footageT0); err != nil {
		t.Fatalf("describe: %v", err)
	}
	for _, words := range []string{"ᏣᎳᎩ", "ᏣᎳ", "gate", "GATE", "Gate", "WALKING", "walks", "STRAßE gate", "straße"} {
		if got := mustSearchFootage(t, s, FootageQuery{Words: words}); len(got) != 1 {
			t.Errorf("search for %q found %d records", words, len(got))
		}
	}
	if got := mustSearchFootage(t, s, FootageQuery{Words: "fence"}); len(got) != 0 {
		t.Errorf("a word that is not there found %d records", len(got))
	}
}

// Lists of any length are searched without an SQL error.
func TestFootage_SearchLongLists(t *testing.T) {
	s := mustOpenStore(t)
	seedFootageSearch(t, s)
	all := mustSearchFootage(t, s, FootageQuery{})
	var kinds, cams []string
	for i := 0; i < 40000; i++ {
		kinds = append(kinds, fmt.Sprintf("kind%d", i))
		cams = append(cams, fmt.Sprintf("cam%d", i))
	}
	if got := mustSearchFootage(t, s, FootageQuery{Kinds: kinds, CameraIDs: cams}); len(got) != 0 {
		t.Fatalf("kinds and cameras nothing has: %v", got)
	}
	recs, _, err := s.Footage.Search(context.Background(), FootageQuery{})
	if err != nil || len(recs) == 0 {
		t.Fatalf("search: %v", err)
	}
	kind := recs[0].Kinds[0]
	want := mustSearchFootage(t, s, FootageQuery{Kinds: []string{kind}, CameraIDs: []string{recs[0].CameraID}})
	got := mustSearchFootage(t, s, FootageQuery{
		Kinds: append(kinds, kind, kind), CameraIDs: append(cams, recs[0].CameraID, recs[0].CameraID),
	})
	if len(want) == 0 || len(want) > len(all) || !reflect.DeepEqual(got, want) {
		t.Fatalf("long lists with one real value:\n got  %v\n want %v", got, want)
	}
	// Characters that mean something in LIKE or JSON are plain text.
	for _, k := range []string{"_", "%", `"`, `\`, "per_on", "]", ""} {
		if got := mustSearchFootage(t, s, FootageQuery{Kinds: []string{k}}); len(got) != 0 {
			t.Errorf("kind %q found %v", k, got)
		}
	}
}

func TestFootage_RemovableAndRanks(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	add := func(cam string, hour int, class FootageClass, final bool) string {
		seg := footageSeg(cam, hour)
		seg.Class, seg.Final = class, final
		mustUpsertFootage(t, s, seg, false)
		return seg.Path
	}
	quiet := add("a", 0, FootageQuiet, true)
	motion := add("a", 1, FootageMotion, true)
	add("a", 2, FootageInteresting, true)
	add("a", 3, FootageUnknown, true)
	add("a", 4, FootageQuiet, false) // not final
	broken := add("a", 5, FootageQuiet, true)
	odd := add("a", 6, FootageQuiet, true)
	late := add("a", 30, FootageMotion, true)
	other := add("b", 0, FootageMotion, true)
	marked := add("a", 7, FootageQuiet, true)

	if _, err := s.DB.Exec(`UPDATE footage_segments SET moments_json = 'nonsense' WHERE path = ?`, broken); err != nil {
		t.Fatalf("break a row: %v", err)
	}
	if _, err := s.DB.Exec(`UPDATE footage_segments SET class = 'boring' WHERE path = ?`, odd); err != nil {
		t.Fatalf("odd class: %v", err)
	}
	if err := s.Footage.MarkInteresting(ctx, marked); err != nil {
		t.Fatalf("mark: %v", err)
	}

	rem, err := s.Footage.Removable(ctx, "a")
	if err != nil {
		t.Fatalf("removable: %v", err)
	}
	if len(rem) != 3 || rem[quiet] == nil || rem[motion] == nil || rem[late] == nil {
		t.Fatalf("removable of a: %v", rem)
	}
	if rem[quiet].Class != FootageQuiet || rem[motion].Class != FootageMotion || rem[quiet].Path != quiet {
		t.Fatalf("removable rows: %+v %+v", rem[quiet], rem[motion])
	}
	if rem, _ := s.Footage.Removable(ctx, "b"); len(rem) != 1 || rem[other] == nil {
		t.Fatalf("removable of b: %v", rem)
	}
	if rem, err := s.Footage.Removable(ctx, "nobody"); err != nil || len(rem) != 0 {
		t.Fatalf("removable of nobody: %v err=%v", rem, err)
	}

	ranks, err := s.Footage.Ranks(ctx, footageT0.Add(10*time.Hour))
	if err != nil {
		t.Fatalf("ranks: %v", err)
	}
	if want := map[string]int{quiet: 0, motion: 1, other: 1}; !reflect.DeepEqual(ranks, want) {
		t.Fatalf("ranks:\n got  %v\n want %v", ranks, want)
	}
	// "At or before": a record that ended exactly then is in.
	ranks, _ = s.Footage.Ranks(ctx, footageT0.Add(time.Hour))
	if want := map[string]int{quiet: 0, other: 1}; !reflect.DeepEqual(ranks, want) {
		t.Fatalf("ranks at the end of hour 0: %v", ranks)
	}
	if ranks, _ = s.Footage.Ranks(ctx, footageT0.Add(time.Hour-time.Millisecond)); len(ranks) != 0 {
		t.Fatalf("ranks before anything ended: %v", ranks)
	}
}

// A quiet or motion record whose span has since gained a bookmark or
// another interesting event is not ranked, so a full disk does not take
// it first. The record itself is not changed.
func TestFootage_RanksLeaveOutLaterEvents(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	cam := newCamera("ranks-cam")
	mustInsertCamera(t, s, cam)
	other := newCamera("ranks-other")
	mustInsertCamera(t, s, other)
	add := func(camID string, hour int, class FootageClass) string {
		seg := footageSeg(camID, hour)
		seg.Class = class
		mustUpsertFootage(t, s, seg, false)
		return seg.Path
	}
	hour := func(h int, min int) time.Time {
		return footageT0.Add(time.Duration(h)*time.Hour + time.Duration(min)*time.Minute)
	}
	plain := add(cam.ID, 0, FootageQuiet)
	bookmarked := add(cam.ID, 1, FootageQuiet)
	dull := add(cam.ID, 2, FootageMotion)
	skewed := add(cam.ID, 3, FootageMotion)
	savedNow := add(cam.ID, 4, FootageQuiet)
	otherCam := add(other.ID, 1, FootageQuiet)
	long := hour(200, 0)

	// A bookmark put on a past moment, saved much later.
	bm := newEvent(cam.ID, "bookmark", hour(1, 30))
	bm.ReceivedAt = hour(4, 30)
	mustInsertEvent(t, s, bm)
	// Movement and a camera coming back say nothing.
	mustInsertEvent(t, s, newEvent(cam.ID, "motion", hour(2, 10)))
	mustInsertEvent(t, s, newEvent(cam.ID, "camera_online", hour(2, 20)))
	// A camera whose clock is far off: the recorder got it in hour 3.
	tamper := newEvent(cam.ID, "tamper", hour(90, 0))
	tamper.ReceivedAt = hour(3, 15)
	mustInsertEvent(t, s, tamper)

	ranks, err := s.Footage.Ranks(ctx, long)
	if err != nil {
		t.Fatalf("ranks: %v", err)
	}
	// savedNow holds only the time the bookmark was saved, which does
	// not count for a bookmark.
	if want := map[string]int{plain: 0, dull: 1, savedNow: 0, otherCam: 0}; !reflect.DeepEqual(ranks, want) {
		t.Fatalf("ranks:\n got  %v\n want %v", ranks, want)
	}
	for _, p := range []string{bookmarked, skewed} {
		rec, err := s.Footage.GetByPath(ctx, p)
		if err != nil || rec.Class == FootageInteresting {
			t.Fatalf("%s: record changed or unreadable: %+v err=%v", p, rec, err)
		}
	}
}

func TestFootage_Descriptions(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()

	if got, err := s.Footage.NextWanted(ctx); got != nil || err != nil {
		t.Fatalf("nothing waiting: %+v err=%v", got, err)
	}
	ids := map[int]int64{}
	for h := 0; h < 5; h++ {
		seg := footageSeg("cam", h)
		seg.Kinds = []string{"person"}
		seg.Objects = []FootageCount{{Label: "person", Kind: "person", Count: 1}}
		ids[h] = mustUpsertFootage(t, s, seg, true).ID
	}
	// Not final and older than all of them: not its turn yet.
	open := footageSeg("cam", -1)
	open.Final = false
	open.Kinds = []string{"person"}
	mustUpsertFootage(t, s, open, true)
	// Not wanted.
	mustUpsertFootage(t, s, footageSeg("cam", -2), false)

	next := func() int64 {
		t.Helper()
		got, err := s.Footage.NextWanted(ctx)
		if err != nil || got == nil {
			t.Fatalf("next wanted: %+v err=%v", got, err)
		}
		return got.ID
	}
	if got := next(); got != ids[0] {
		t.Fatalf("the oldest goes first: got %d want %d", got, ids[0])
	}
	// One that failed once goes behind those never tried.
	if failed, err := s.Footage.DescriptionFailed(ctx, ids[0], 3); err != nil || failed {
		t.Fatalf("first failure: failed=%v err=%v", failed, err)
	}
	if got := next(); got != ids[1] {
		t.Fatalf("after a failure of the oldest: got %d want %d", got, ids[1])
	}
	if failed, _ := s.Footage.DescriptionFailed(ctx, ids[0], 3); failed {
		t.Fatal("failed at the second attempt of three")
	}
	failed, err := s.Footage.DescriptionFailed(ctx, ids[0], 3)
	if err != nil || !failed {
		t.Fatalf("third failure: failed=%v err=%v", failed, err)
	}
	got, _ := s.Footage.GetByPath(ctx, footageSeg("cam", 0).Path)
	if got.DescState != FootageDescFailed || got.DescAttempts != 3 {
		t.Fatalf("after three failures: %+v", got)
	}
	if _, err := s.Footage.DescriptionFailed(ctx, 99999, 3); !errors.Is(err, ErrFootageNotFound) {
		t.Fatalf("failure of a missing record: %v", err)
	}

	// An empty description is done, with no words of its own.
	if err := s.Footage.SetDescription(ctx, ids[1], "", "model-b", footageT0.Add(time.Minute)); err != nil {
		t.Fatalf("empty description: %v", err)
	}
	got, _ = s.Footage.GetByPath(ctx, footageSeg("cam", 1).Path)
	if got.DescState != FootageDescDone || got.Description != "" || got.DescModel != "model-b" ||
		!got.DescribedAt.Equal(footageT0.Add(time.Minute)) {
		t.Fatalf("after an empty description: %+v", got)
	}
	if desc, seen, ok := footageSearchRow(t, s, ids[1]); !ok || desc != "" || seen != "person person" {
		t.Fatalf("search row after an empty description: %q / %q found=%v", desc, seen, ok)
	}
	if got := next(); got != ids[2] {
		t.Fatalf("after one is done: got %d want %d", got, ids[2])
	}
	// A new description replaces the words of the old one.
	if err := s.Footage.SetDescription(ctx, ids[2], "A courier leaves a box", "m", footageT0); err != nil {
		t.Fatalf("describe: %v", err)
	}
	if err := s.Footage.SetDescription(ctx, ids[2], "A cat sits on the wall", "m", footageT0); err != nil {
		t.Fatalf("describe again: %v", err)
	}
	if got := mustSearchFootage(t, s, FootageQuery{Words: "courier"}); len(got) != 0 {
		t.Fatalf("the old description is still found: %v", got)
	}
	if got := mustSearchFootage(t, s, FootageQuery{Words: "cat"}); len(got) != 1 {
		t.Fatalf("the new description is not found: %v", got)
	}
	if err := s.Footage.SetDescription(ctx, 99999, "x", "m", footageT0); !errors.Is(err, ErrFootageNotFound) {
		t.Fatalf("describing a missing record: %v", err)
	}

	if err := s.Footage.SetDescState(ctx, ids[3], FootageDescFailed); err != nil {
		t.Fatalf("set failed: %v", err)
	}
	if got, _ := s.Footage.GetByPath(ctx, footageSeg("cam", 3).Path); got.DescState != FootageDescFailed {
		t.Fatalf("after SetDescState: %q", got.DescState)
	}
	if err := s.Footage.SetDescState(ctx, ids[4], "wanted"); err == nil {
		t.Fatal("SetDescState accepted a state it does not set")
	}
	if err := s.Footage.SetDescState(ctx, 99999, FootageDescSkipped); !errors.Is(err, ErrFootageNotFound) {
		t.Fatalf("state of a missing record: %v", err)
	}
}

func TestFootage_TrimWanted(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	// Written newest first, so the order is by time and not by id.
	for h := 4; h >= 0; h-- {
		seg := footageSeg("cam", h)
		seg.Kinds = []string{"person"}
		mustUpsertFootage(t, s, seg, true)
	}
	done := mustUpsertFootage(t, s, footageSeg("cam", -5), true)
	if err := s.Footage.SetDescription(ctx, done.ID, "old", "m", footageT0); err != nil {
		t.Fatalf("describe: %v", err)
	}

	n, err := s.Footage.TrimWanted(ctx, 2)
	if err != nil || n != 3 {
		t.Fatalf("trim: n=%d err=%v", n, err)
	}
	for h := 0; h < 5; h++ {
		got, _ := s.Footage.GetByPath(ctx, footageSeg("cam", h).Path)
		want := FootageDescSkipped
		if h >= 3 {
			want = FootageDescWanted
		}
		if got.DescState != want {
			t.Errorf("hour %d: %q, want %q", h, got.DescState, want)
		}
	}
	if got, _ := s.Footage.GetByPath(ctx, done.Path); got.DescState != FootageDescDone {
		t.Fatalf("a described record was touched: %q", got.DescState)
	}
	if n, _ := s.Footage.TrimWanted(ctx, 2); n != 0 {
		t.Fatalf("a second trim marked %d", n)
	}
	if n, _ := s.Footage.TrimWanted(ctx, 0); n != 2 {
		t.Fatalf("trim to none marked %d", n)
	}
}

func TestFootage_Events(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	cam := newCamera("footage-cam")
	mustInsertCamera(t, s, cam)
	other := newCamera("footage-other")
	mustInsertCamera(t, s, other)
	if err := s.EventTypes.Insert(ctx, &EventType{ID: "glass_break", DisplayName: "Glass break", Vendor: "custom"}); err != nil {
		t.Fatalf("custom event type: %v", err)
	}

	at := func(min int) time.Time { return footageT0.Add(time.Duration(min) * time.Minute) }
	for _, e := range []struct {
		typ string
		min int
	}{
		{"camera_online", 0}, {"motion", 1}, {"person", 2}, {"motion", 3}, {"bookmark", 4},
		{"glass_break", 5}, {"camera_offline", 6}, {"person", 60},
	} {
		mustInsertEvent(t, s, newEvent(cam.ID, e.typ, at(e.min)))
	}
	mustInsertEvent(t, s, newEvent(other.ID, "person", at(2)))

	// from <= occurred_at < to, oldest first.
	evs, err := s.Footage.EventsIn(ctx, cam.ID, at(1), at(60))
	if err != nil {
		t.Fatalf("events in: %v", err)
	}
	var types []string
	for i, e := range evs {
		types = append(types, e.TypeID)
		if i > 0 && e.OccurredAt.Before(evs[i-1].OccurredAt) {
			t.Fatalf("not oldest first: %+v", evs)
		}
	}
	if want := []string{"motion", "person", "motion", "bookmark", "glass_break", "camera_offline"}; !reflect.DeepEqual(types, want) {
		t.Fatalf("events in [1,60): %v", types)
	}
	if !evs[1].OccurredAt.Equal(at(2)) {
		t.Fatalf("event time: %v", evs[1].OccurredAt)
	}

	// motion, camera_online and camera_offline do not count; person,
	// bookmark and a type nobody knows do. Both ends are in.
	n, err := s.Footage.CountInterestingEvents(ctx, cam.ID, at(0), at(59))
	if err != nil || n != 3 {
		t.Fatalf("interesting in [0,59]: n=%d err=%v", n, err)
	}
	if n, _ := s.Footage.CountInterestingEvents(ctx, cam.ID, at(2), at(60)); n != 4 {
		t.Fatalf("interesting in [2,60]: %d", n)
	}
	if n, _ := s.Footage.CountInterestingEvents(ctx, cam.ID, at(0), at(1)); n != 0 {
		t.Fatalf("only motion and online: %d", n)
	}
	if n, _ := s.Footage.CountInterestingEvents(ctx, cam.ID, at(6), at(50)); n != 0 {
		t.Fatalf("only offline: %d", n)
	}
	if n, _ := s.Footage.CountInterestingEvents(ctx, other.ID, at(0), at(100)); n != 1 {
		t.Fatalf("the other camera: %d", n)
	}
}

// A camera with a wrong clock stamps its events with a time that is
// not when they happened. The recorder's own time of receiving them
// places them too.
func TestFootage_EventsByReceivedTime(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	cam := newCamera("skew-cam")
	mustInsertCamera(t, s, cam)
	at := func(min int) time.Time { return footageT0.Add(time.Duration(min) * time.Minute) }

	// The camera says minute 70; the recorder got it at minute 10.
	skewed := newEvent(cam.ID, "tamper", at(70))
	skewed.ReceivedAt = at(10)
	mustInsertEvent(t, s, skewed)
	// A bookmark for minute 20, saved at minute 500.
	bm := newEvent(cam.ID, "bookmark", at(20))
	bm.ReceivedAt = at(500)
	mustInsertEvent(t, s, bm)
	// An ordinary event, both times the same: counted once.
	mustInsertEvent(t, s, newEvent(cam.ID, "person", at(30)))

	evs, err := s.Footage.EventsIn(ctx, cam.ID, at(0), at(60))
	if err != nil {
		t.Fatalf("events in: %v", err)
	}
	got := map[string]time.Time{}
	for i, e := range evs {
		got[e.TypeID] = e.OccurredAt
		if i > 0 && e.OccurredAt.Before(evs[i-1].OccurredAt) {
			t.Fatalf("not oldest first: %+v", evs)
		}
	}
	// The skewed event comes back at the time it was received, which is inside the span.
	if len(evs) != 3 || !got["tamper"].Equal(at(10)) || !got["bookmark"].Equal(at(20)) || !got["person"].Equal(at(30)) {
		t.Fatalf("events in the first hour: %+v", evs)
	}
	// It is also still found by the camera's own time.
	if evs, _ := s.Footage.EventsIn(ctx, cam.ID, at(60), at(120)); len(evs) != 1 || !evs[0].OccurredAt.Equal(at(70)) {
		t.Fatalf("events in the second hour: %+v", evs)
	}
	// The time a bookmark was saved does not place it.
	if evs, _ := s.Footage.EventsIn(ctx, cam.ID, at(480), at(540)); len(evs) != 0 {
		t.Fatalf("events where the bookmark was saved: %+v", evs)
	}

	if n, err := s.Footage.CountInterestingEvents(ctx, cam.ID, at(0), at(15)); err != nil || n != 1 {
		t.Fatalf("interesting by received time: n=%d err=%v", n, err)
	}
	if n, _ := s.Footage.CountInterestingEvents(ctx, cam.ID, at(0), at(60)); n != 3 {
		t.Fatalf("interesting in the first hour: %d", n)
	}
	if n, _ := s.Footage.CountInterestingEvents(ctx, cam.ID, at(480), at(540)); n != 0 {
		t.Fatalf("interesting where the bookmark was saved: %d", n)
	}
}

// EventsIn says what made each event, and CountElevatedEvents counts
// what CountInterestingEvents does except the assistant's own events.
func TestFootage_ElevatedEvents(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	cam := newCamera("elevated-cam")
	mustInsertCamera(t, s, cam)
	other := newCamera("elevated-other")
	mustInsertCamera(t, s, other)
	at := func(min int) time.Time { return footageT0.Add(time.Duration(min) * time.Minute) }

	add := func(camID, typ, source string, min int) {
		e := newEvent(camID, typ, at(min))
		e.Source = source
		mustInsertEvent(t, s, e)
	}
	add(cam.ID, "camera_online", "internal", 0)
	add(cam.ID, "motion", "onvif", 1)
	add(cam.ID, "person", "detect", 2)
	add(cam.ID, "talk", EventSourceAI, 3)
	add(cam.ID, "talk", "user", 4)
	add(cam.ID, "person", EventSourceAI, 5)
	add(cam.ID, "camera_offline", "internal", 6)
	add(cam.ID, "doorbell", "onvif", 60)
	add(other.ID, "person", "detect", 2)

	evs, err := s.Footage.EventsIn(ctx, cam.ID, at(0), at(60))
	if err != nil {
		t.Fatalf("events in: %v", err)
	}
	var got []string
	for _, e := range evs {
		got = append(got, e.TypeID+"/"+e.Source)
	}
	want := []string{
		"camera_online/internal", "motion/onvif", "person/detect", "talk/ai", "talk/user",
		"person/ai", "camera_offline/internal",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("events with their source: %v", got)
	}

	// Both ends are in, as for CountInterestingEvents.
	for _, c := range []struct {
		from, to              int
		elevated, interesting int
	}{
		{0, 59, 2, 4},   // person and the user's talk; not the assistant's two
		{2, 60, 3, 5},   // the doorbell at the end is in
		{0, 1, 0, 0},    // only online and motion
		{3, 3, 0, 1},    // only the assistant's talk
		{5, 6, 0, 1},    // the assistant's person event and offline
		{61, 120, 0, 0}, // nothing
	} {
		n, err := s.Footage.CountElevatedEvents(ctx, cam.ID, at(c.from), at(c.to))
		if err != nil || n != c.elevated {
			t.Fatalf("elevated in [%d,%d]: n=%d err=%v, want %d", c.from, c.to, n, err, c.elevated)
		}
		if n, _ := s.Footage.CountInterestingEvents(ctx, cam.ID, at(c.from), at(c.to)); n != c.interesting {
			t.Fatalf("interesting in [%d,%d]: %d, want %d (must not change)", c.from, c.to, n, c.interesting)
		}
	}
	if n, _ := s.Footage.CountElevatedEvents(ctx, other.ID, at(0), at(100)); n != 1 {
		t.Fatalf("the other camera: %d", n)
	}
}

// The span test of CountElevatedEvents is that of CountInterestingEvents:
// either of an event's times places it, a bookmark only by the moment
// it marks.
func TestFootage_ElevatedEventsByReceivedTime(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	cam := newCamera("elevated-skew-cam")
	mustInsertCamera(t, s, cam)
	at := func(min int) time.Time { return footageT0.Add(time.Duration(min) * time.Minute) }

	skewed := newEvent(cam.ID, "tamper", at(70))
	skewed.ReceivedAt = at(10)
	mustInsertEvent(t, s, skewed)
	bm := newEvent(cam.ID, "bookmark", at(20))
	bm.ReceivedAt = at(500)
	mustInsertEvent(t, s, bm)
	mustInsertEvent(t, s, newEvent(cam.ID, "person", at(30)))
	said := newEvent(cam.ID, "talk", at(75))
	said.Source = EventSourceAI
	said.ReceivedAt = at(12)
	mustInsertEvent(t, s, said)

	for _, c := range []struct{ from, to, want int }{
		{0, 15, 1},    // the tamper event, by the time it was received
		{0, 60, 3},    // tamper, bookmark, person; each once
		{60, 120, 1},  // the tamper event again, by the camera's time
		{480, 540, 0}, // when the bookmark was saved does not place it
		{11, 13, 0},   // only the assistant's talk
	} {
		n, err := s.Footage.CountElevatedEvents(ctx, cam.ID, at(c.from), at(c.to))
		if err != nil || n != c.want {
			t.Fatalf("elevated in [%d,%d]: n=%d err=%v, want %d", c.from, c.to, n, err, c.want)
		}
	}
}

// One event may stand for a stretch of time: reports that joined it
// after its first. Such an event belongs to every span the stretch
// touches, so footage that held a report of it is never classed lower
// than when every report was an event of its own.
func TestFootage_EventsThatLast(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	cam := newCamera("lasting-cam")
	mustInsertCamera(t, s, cam)
	at := func(min int) time.Time { return footageT0.Add(time.Duration(min) * time.Minute) }
	join := func(id string, min int) {
		t.Helper()
		if _, err := s.Events.Join(ctx, EventJoin{ID: id, At: at(min), StepsJSON: `[]`}); err != nil {
			t.Fatalf("join %s: %v", id, err)
		}
	}

	// A person event that began at minute 55 and whose latest report came
	// at minute 63: it reaches into the hour that starts at minute 60.
	person := newEvent(cam.ID, "person", at(55))
	person.Source = "local_detection"
	mustInsertEvent(t, s, person)
	join(person.ID, 63)
	// A motion event over the same stretch.
	motion := newEvent(cam.ID, "motion", at(56))
	mustInsertEvent(t, s, motion)
	join(motion.ID, 62)
	// The assistant's own event, lasting too (never elevated).
	talk := newEvent(cam.ID, "talk", at(57))
	talk.Source = EventSourceAI
	mustInsertEvent(t, s, talk)
	join(talk.ID, 61)
	// A bookmark is placed by the moment it marks only, whatever last_at says.
	bm := newEvent(cam.ID, "bookmark", at(20))
	bm.ReceivedAt = at(50)
	mustInsertEvent(t, s, bm)
	join(bm.ID, 200)
	// An event with one report in the first hour: exactly as before.
	single := newEvent(cam.ID, "vehicle", at(30))
	mustInsertEvent(t, s, single)

	// The hour that starts at minute 60: the three lasting events, at the
	// span's start, because they began earlier and were still going.
	evs, err := s.Footage.EventsIn(ctx, cam.ID, at(60), at(120))
	if err != nil {
		t.Fatalf("events in: %v", err)
	}
	got := map[string]time.Time{}
	for _, e := range evs {
		got[e.TypeID+"/"+e.Source] = e.OccurredAt
	}
	if len(evs) != 3 || !got["person/local_detection"].Equal(at(60)) || !got["motion/internal"].Equal(at(60)) ||
		!got["talk/ai"].Equal(at(60)) {
		t.Fatalf("events in the second hour: %+v", evs)
	}
	// In the hour they began in they are at their own time.
	evs, err = s.Footage.EventsIn(ctx, cam.ID, at(0), at(60))
	if err != nil {
		t.Fatalf("events in: %v", err)
	}
	got = map[string]time.Time{}
	for i, e := range evs {
		got[e.TypeID] = e.OccurredAt
		if i > 0 && e.OccurredAt.Before(evs[i-1].OccurredAt) {
			t.Fatalf("not oldest first: %+v", evs)
		}
	}
	if len(evs) != 5 || !got["person"].Equal(at(55)) || !got["motion"].Equal(at(56)) || !got["talk"].Equal(at(57)) ||
		!got["bookmark"].Equal(at(20)) || !got["vehicle"].Equal(at(30)) {
		t.Fatalf("events in the first hour: %+v", evs)
	}
	// A span inside the stretch, touching neither end of it.
	if evs, _ := s.Footage.EventsIn(ctx, cam.ID, at(58), at(59)); len(evs) != 3 {
		t.Fatalf("events in a span inside the stretch: %+v", evs)
	}
	// After the latest report, and before the first: nothing.
	if evs, _ := s.Footage.EventsIn(ctx, cam.ID, at(64), at(120)); len(evs) != 0 {
		t.Fatalf("events after the stretch: %+v", evs)
	}
	if evs, _ := s.Footage.EventsIn(ctx, cam.ID, at(31), at(50)); len(evs) != 0 {
		t.Fatalf("events before the stretch: %+v", evs)
	}
	// The bookmark's last_at does not place it.
	if evs, _ := s.Footage.EventsIn(ctx, cam.ID, at(100), at(180)); len(evs) != 0 {
		t.Fatalf("events where only the bookmark's last_at is: %+v", evs)
	}

	for _, c := range []struct {
		from, to              int
		elevated, interesting int
	}{
		{60, 120, 1, 2}, // person; and the assistant's talk is interesting but not elevated
		{58, 59, 1, 2},  // inside the stretch
		{63, 70, 1, 1},  // the person's latest report is at the span's start
		{64, 120, 0, 0}, // after everything
		{31, 54, 0, 0},  // before everything (the bookmark was saved at 50, which does not count)
		{0, 54, 2, 2},   // the vehicle and the bookmark, as before
		{55, 55, 1, 1},  // the person's first report at both ends
		{100, 180, 0, 0},
	} {
		n, err := s.Footage.CountElevatedEvents(ctx, cam.ID, at(c.from), at(c.to))
		if err != nil || n != c.elevated {
			t.Errorf("elevated in [%d,%d]: n=%d err=%v, want %d", c.from, c.to, n, err, c.elevated)
		}
		n, err = s.Footage.CountInterestingEvents(ctx, cam.ID, at(c.from), at(c.to))
		if err != nil || n != c.interesting {
			t.Errorf("interesting in [%d,%d]: n=%d err=%v, want %d", c.from, c.to, n, err, c.interesting)
		}
	}
}

// Ranks leaves out a record whose span an interesting event reaches
// into, although the event began before the record did.
func TestFootage_RanksLeaveOutEventsThatLast(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	cam := newCamera("lasting-ranks")
	mustInsertCamera(t, s, cam)

	first := footageSeg(cam.ID, 0)
	first.Class = FootageMotion
	first.Final = true
	mustUpsertFootage(t, s, first, true)
	second := footageSeg(cam.ID, 1)
	second.Class = FootageMotion
	second.Final = true
	mustUpsertFootage(t, s, second, true)
	third := footageSeg(cam.ID, 2)
	third.Class = FootageMotion
	third.Final = true
	mustUpsertFootage(t, s, third, true)

	ranks, err := s.Footage.Ranks(ctx, footageT0.Add(24*time.Hour))
	if err != nil || len(ranks) != 3 {
		t.Fatalf("ranks before any event: %v err %v", ranks, err)
	}

	// A person event that began five minutes before the second record
	// and was still being reported three minutes into it.
	e := newEvent(cam.ID, "person", second.StartedAt.Add(-5*time.Minute))
	mustInsertEvent(t, s, e)
	if _, err := s.Events.Join(ctx, EventJoin{ID: e.ID, At: second.StartedAt.Add(3 * time.Minute), StepsJSON: `[]`}); err != nil {
		t.Fatalf("join: %v", err)
	}
	ranks, err = s.Footage.Ranks(ctx, footageT0.Add(24*time.Hour))
	if err != nil {
		t.Fatalf("ranks: %v", err)
	}
	if _, in := ranks[first.Path]; in {
		t.Errorf("the record the event began in is still ranked: %v", ranks)
	}
	if _, in := ranks[second.Path]; in {
		t.Errorf("the record the event reached into is still ranked: %v", ranks)
	}
	if _, in := ranks[third.Path]; !in {
		t.Errorf("the record after the event is not ranked: %v", ranks)
	}
}

// Local detection's report is about a picture taken a moment before the
// report was stored. When it joins an event that was received after a
// segment's end, the segment the picture is from still holds the event.
func TestFootage_JoinedReportKeepsItsPictureTime(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	cam := newCamera("boundary-cam")
	mustInsertCamera(t, s, cam)
	before := footageSeg(cam.ID, 0)
	before.Class = FootageMotion
	mustUpsertFootage(t, s, before, true)
	after := footageSeg(cam.ID, 1)
	after.Class = FootageMotion
	mustUpsertFootage(t, s, after, true)
	edge := after.StartedAt

	// The camera's motion report arrives 0.1 s into the second hour.
	e := newEvent(cam.ID, "motion", edge.Add(100*time.Millisecond))
	mustInsertEvent(t, s, e)
	// Detection's vehicle report, stored at 0.4 s, is about a picture
	// from 0.4 s before the hour ended.
	picture := edge.Add(-400 * time.Millisecond)
	if _, err := s.Events.Join(ctx, EventJoin{
		ID: e.ID, At: edge.Add(400 * time.Millisecond), From: picture, StepsJSON: `[]`,
		Label: "car", TypeID: "vehicle", Source: "local_detection",
	}); err != nil {
		t.Fatalf("join: %v", err)
	}

	evs, err := s.Footage.EventsIn(ctx, cam.ID, before.StartedAt, before.EndedAt)
	if err != nil || len(evs) != 1 || evs[0].TypeID != "vehicle" || !evs[0].OccurredAt.Equal(picture) {
		t.Fatalf("events of the hour the picture is from: %+v err %v", evs, err)
	}
	if n, err := s.Footage.CountInterestingEvents(ctx, cam.ID, before.StartedAt, before.EndedAt.Add(-time.Millisecond)); err != nil || n != 1 {
		t.Fatalf("interesting events of that hour: %d err %v", n, err)
	}
	if n, err := s.Footage.CountElevatedEvents(ctx, cam.ID, before.StartedAt, before.EndedAt.Add(-time.Millisecond)); err != nil || n != 1 {
		t.Fatalf("elevated events of that hour: %d err %v", n, err)
	}
	evs, err = s.Footage.EventsIn(ctx, cam.ID, after.StartedAt, after.EndedAt)
	if err != nil || len(evs) != 1 || !evs[0].OccurredAt.Equal(e.OccurredAt) {
		t.Fatalf("events of the hour it was received in: %+v err %v", evs, err)
	}
	ranks, err := s.Footage.Ranks(ctx, footageT0.Add(24*time.Hour))
	if err != nil || len(ranks) != 0 {
		t.Fatalf("both hours hold the vehicle event and must not be ranked: %v err %v", ranks, err)
	}

	// A later time does not move the start of the stretch, and neither
	// does a join without one.
	if _, err := s.Events.Join(ctx, EventJoin{ID: e.ID, At: edge.Add(time.Second), From: edge.Add(900 * time.Millisecond), StepsJSON: `[]`}); err != nil {
		t.Fatalf("second join: %v", err)
	}
	if _, err := s.Events.Join(ctx, EventJoin{ID: e.ID, At: edge.Add(2 * time.Second), StepsJSON: `[]`}); err != nil {
		t.Fatalf("third join: %v", err)
	}
	evs, err = s.Footage.EventsIn(ctx, cam.ID, before.StartedAt, before.EndedAt)
	if err != nil || len(evs) != 1 || !evs[0].OccurredAt.Equal(picture) {
		t.Fatalf("after later joins: %+v err %v", evs, err)
	}

	// An event that only repeats, with no picture time, still belongs to
	// the hour it was received in alone.
	cam2 := newCamera("boundary-cam-2")
	mustInsertCamera(t, s, cam2)
	p := newEvent(cam2.ID, "person", edge.Add(100*time.Millisecond))
	mustInsertEvent(t, s, p)
	if _, err := s.Events.Join(ctx, EventJoin{ID: p.ID, At: edge.Add(time.Second), StepsJSON: `[]`}); err != nil {
		t.Fatalf("join: %v", err)
	}
	if evs, err := s.Footage.EventsIn(ctx, cam2.ID, before.StartedAt, before.EndedAt); err != nil || len(evs) != 0 {
		t.Fatalf("an event received after the hour without a picture time: %+v err %v", evs, err)
	}
}
