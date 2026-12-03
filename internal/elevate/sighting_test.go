package elevate

import (
	"testing"
	"time"
)

var sightT0 = time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)

// sec is sightT0 plus s seconds.
func sec(s int) time.Time { return sightT0.Add(time.Duration(s) * time.Second) }

// op is an open event that began at first and whose latest report of its
// own rank came at last (seconds after sightT0).
func op(id, typeID, label string, first, last int) Open {
	return Open{ID: id, TypeID: typeID, Label: label, First: sec(first), Last: sec(last)}
}

func TestRank(t *testing.T) {
	for typeID, want := range map[string]int{
		"motion": 1, "person": 2, "vehicle": 2, "animal": 2, "object": 2,
		"doorbell": 0, "line_cross": 0, "tamper": 0, "package": 0, "bookmark": 0, "talk": 0,
		"camera_online": 0, "camera_offline": 0, "glass_break": 0, "": 0,
	} {
		if got := Rank(typeID); got != want {
			t.Errorf("Rank(%q) = %d, want %d", typeID, got, want)
		}
		if got := Sighting(typeID); got != (want > 0) {
			t.Errorf("Sighting(%q) = %v", typeID, got)
		}
	}
	for _, typeID := range SightingTypes() {
		if !Sighting(typeID) {
			t.Errorf("SightingTypes has %q, which is not a sighting", typeID)
		}
	}
	if len(SightingTypes()) != 5 {
		t.Errorf("SightingTypes: %v", SightingTypes())
	}
}

func TestJoin(t *testing.T) {
	quiet := int(Quiet / time.Second)     // 180
	longest := int(Longest / time.Second) // 600
	for _, c := range []struct {
		name   string
		open   []Open
		typeID string
		label  string
		at     int
		wantID string // "" for New
		want   Verdict
	}{
		{name: "nothing open, motion", typeID: "motion", at: 0, want: New},
		{name: "nothing open, person", typeID: "person", at: 0, want: New},

		// Rule 1: what is not a sighting is always its own event.
		{name: "doorbell while a person event is open", open: []Open{op("p", "person", "", 0, 0)}, typeID: "doorbell", at: 1, want: New},
		{name: "line crossing", open: []Open{op("p", "person", "", 0, 0)}, typeID: "line_cross", at: 1, want: New},
		{name: "bookmark", open: []Open{op("m", "motion", "", 0, 0)}, typeID: "bookmark", at: 1, want: New},
		{name: "talk", open: []Open{op("p", "person", "", 0, 0)}, typeID: "talk", at: 1, want: New},
		{name: "package", open: []Open{op("m", "motion", "", 0, 0)}, typeID: "package", at: 1, want: New},
		{name: "tamper", open: []Open{op("m", "motion", "", 0, 0)}, typeID: "tamper", at: 1, want: New},
		{name: "a custom type", open: []Open{op("m", "motion", "", 0, 0)}, typeID: "glass_break", at: 1, want: New},

		// Rule 2a: a named report joins a live event of the same type.
		{name: "person joins person", open: []Open{op("p", "person", "", 0, 0)}, typeID: "person", label: "person", at: 60, wantID: "p", want: Repeat},
		{name: "truck joins the vehicle event that began as a car", open: []Open{op("v", "vehicle", "car", 0, 0)}, typeID: "vehicle", label: "truck", at: 5, wantID: "v", want: Repeat},
		{name: "cat joins the animal event of a dog", open: []Open{op("a", "animal", "dog", 0, 0)}, typeID: "animal", label: "cat", at: 5, wantID: "a", want: Repeat},
		{name: "backpack joins backpack", open: []Open{op("o", "object", "backpack", 0, 0)}, typeID: "object", label: "backpack", at: 5, wantID: "o", want: Repeat},
		{name: "backpack does not join knife", open: []Open{op("o", "object", "knife", 0, 0)}, typeID: "object", label: "backpack", at: 5, want: New},
		{name: "backpack picks its own among two objects", open: []Open{op("b", "object", "backpack", 0, 0), op("k", "object", "knife", 2, 2)}, typeID: "object", label: "backpack", at: 5, wantID: "b", want: Repeat},
		{name: "person does not join vehicle", open: []Open{op("v", "vehicle", "car", 0, 0)}, typeID: "person", at: 5, want: New},
		{name: "vehicle does not join person", open: []Open{op("p", "person", "", 0, 0)}, typeID: "vehicle", label: "car", at: 5, want: New},
		{name: "same type wins over an upgrade", open: []Open{op("m", "motion", "", 0, 4), op("p", "person", "", 1, 1)}, typeID: "person", at: 5, wantID: "p", want: Repeat},

		// Rule 2b: a named report upgrades a young motion event.
		{name: "person upgrades motion 1 s old", open: []Open{op("m", "motion", "", 0, 0)}, typeID: "person", at: 1, wantID: "m", want: Upgrade},
		{name: "person upgrades motion 29 s old", open: []Open{op("m", "motion", "", 0, 0)}, typeID: "person", at: 29, wantID: "m", want: Upgrade},
		{name: "exactly UpgradeWithin is too late", open: []Open{op("m", "motion", "", 0, 0)}, typeID: "person", at: 30, want: New},
		{name: "person does not upgrade motion 31 s old", open: []Open{op("m", "motion", "", 0, 0)}, typeID: "person", at: 31, want: New},
		{name: "the age is counted from the first report, not the latest", open: []Open{op("m", "motion", "", 0, 30)}, typeID: "person", at: 31, want: New},
		{name: "object upgrades motion", open: []Open{op("m", "motion", "", 0, 0)}, typeID: "object", label: "knife", at: 2, wantID: "m", want: Upgrade},
		{name: "person upgrades motion beside an open vehicle event", open: []Open{op("v", "vehicle", "car", 0, 0), op("m", "motion", "", 3, 3)}, typeID: "person", at: 5, wantID: "m", want: Upgrade},
		{name: "of two young motion events the later report wins", open: []Open{op("m1", "motion", "", 0, 6), op("m2", "motion", "", 2, 4)}, typeID: "person", at: 8, wantID: "m1", want: Upgrade},
		{name: "equal Last: the later in the slice wins", open: []Open{op("m1", "motion", "", 0, 4), op("m2", "motion", "", 2, 4)}, typeID: "person", at: 8, wantID: "m2", want: Upgrade},

		// Rule 3: motion.
		{name: "motion joins motion", open: []Open{op("m", "motion", "", 0, 0)}, typeID: "motion", at: 100, wantID: "m", want: Repeat},
		{name: "motion joins a live person event", open: []Open{op("p", "person", "", 0, 0)}, typeID: "motion", at: 100, wantID: "p", want: Repeat},
		{name: "motion prefers a live person event over a live motion event", open: []Open{op("p", "person", "", 0, 0), op("m", "motion", "", 50, 90)}, typeID: "motion", at: 100, wantID: "p", want: Repeat},
		{name: "motion prefers a named event wherever it is in the slice", open: []Open{op("m", "motion", "", 50, 90), op("p", "person", "", 0, 0)}, typeID: "motion", at: 100, wantID: "p", want: Repeat},
		{name: "motion joins the named event with the latest report", open: []Open{op("p", "person", "", 0, 10), op("v", "vehicle", "car", 5, 40)}, typeID: "motion", at: 100, wantID: "v", want: Repeat},
		{name: "motion falls back to motion when the person event is over", open: []Open{op("p", "person", "", 0, 0), op("m", "motion", "", 100, 150)}, typeID: "motion", at: 200, wantID: "m", want: Repeat},

		// Live: less than Quiet after Last and less than Longest after First.
		{name: "one second before Quiet is live", open: []Open{op("p", "person", "", 0, 0)}, typeID: "person", at: quiet - 1, wantID: "p", want: Repeat},
		{name: "exactly Quiet after Last is not live", open: []Open{op("p", "person", "", 0, 0)}, typeID: "person", at: quiet, want: New},
		{name: "exactly Quiet after Last is not live for motion", open: []Open{op("m", "motion", "", 0, 0)}, typeID: "motion", at: quiet, want: New},
		{name: "one second before Longest is live", open: []Open{op("p", "person", "", 0, longest-2)}, typeID: "person", at: longest - 1, wantID: "p", want: Repeat},
		{name: "Longest after First is not live although Last was a second ago", open: []Open{op("p", "person", "", 0, longest-1)}, typeID: "person", at: longest, want: New},
		{name: "Longest after First is not live for motion", open: []Open{op("m", "motion", "", 0, longest-1)}, typeID: "motion", at: longest, want: New},
		{name: "a report stamped before Last counts as within", open: []Open{op("p", "person", "", 0, 50)}, typeID: "person", at: 40, wantID: "p", want: Repeat},
	} {
		i, v := Join(c.open, c.typeID, c.label, sec(c.at))
		gotID := ""
		if i >= 0 {
			gotID = c.open[i].ID
		}
		if v != c.want || gotID != c.wantID {
			t.Errorf("%s: joined %q with verdict %d, want %q with %d", c.name, gotID, v, c.wantID, c.want)
		}
		if (v == New) != (i == -1) {
			t.Errorf("%s: index %d with verdict %d", c.name, i, v)
		}
	}
}

// A motion report joins a person event but does not keep it alive for
// reports that name a thing: Last of a named event moves only with named
// reports. Person at 0:00, motion at 2:50, person at 3:10: the second
// person is a new event.
func TestJoinMotionDoesNotKeepANamedEventAlive(t *testing.T) {
	open := []Open{op("p", "person", "", 0, 0)}

	i, v := Join(open, "motion", "", sec(170))
	if v != Repeat || i != 0 {
		t.Fatalf("motion at 2:50: index %d verdict %d, want a repeat of the person event", i, v)
	}
	// The caller leaves Last alone: the report's rank is below the event's.
	if i, v := Join(open, "person", "", sec(190)); v != New || i != -1 {
		t.Fatalf("person at 3:10: index %d verdict %d, want a new event", i, v)
	}
	// Had the 2:50 report been a person, Last would have moved and the
	// 3:10 report would be the same event.
	open[0].Last = sec(170)
	if i, v := Join(open, "person", "", sec(190)); v != Repeat || i != 0 {
		t.Fatalf("person at 3:10 after a person at 2:50: index %d verdict %d", i, v)
	}
}

// Whatever is open and whatever arrives, a named event is never the
// target of an upgrade, and a motion report never upgrades anything: a
// type never moves down or sideways.
func TestJoinNeverMovesATypeDown(t *testing.T) {
	types := []string{"motion", "person", "vehicle", "animal", "object", "doorbell"}
	for _, openType := range types {
		for _, report := range types {
			for _, at := range []int{0, 1, 29, 30, 100, 179, 180, 599, 600} {
				open := []Open{op("e", openType, "", 0, 0)}
				i, v := Join(open, report, "", sec(at))
				if v != Upgrade {
					continue
				}
				if Rank(open[i].TypeID) != 1 || Rank(report) != 2 {
					t.Errorf("a %s report at %d s upgraded a %s event", report, at, openType)
				}
			}
		}
	}
}
