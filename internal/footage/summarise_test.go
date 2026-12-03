package footage

import (
	"testing"
	"time"

	"github.com/bluenviron/mediamtx/internal/store"
)

var hourStart = time.Date(2026, 12, 1, 14, 0, 0, 0, time.UTC)

// watchedMinutes makes n minutes from the start of the hour, each with
// 300 pictures and no motion.
func watchedMinutes(n int) []store.FootageMinute {
	out := make([]store.FootageMinute, n)
	for i := range out {
		out[i] = store.FootageMinute{CameraID: "cam", Minute: minuteOf(hourStart) + int64(i), Samples: 300}
	}
	return out
}

func moving(label, kind string, ids ...string) map[string]store.FootageMinuteObject {
	return map[string]store.FootageMinuteObject{label: {Kind: kind, IDs: ids}}
}

func event(typeID string, after time.Duration) store.FootageEvent {
	return store.FootageEvent{TypeID: typeID, OccurredAt: hourStart.Add(after)}
}

func hour(minutes []store.FootageMinute, events ...store.FootageEvent) SummaryInput {
	return SummaryInput{
		CameraID: "cam", Path: "/rec/cam/a.mp4",
		Start: hourStart, End: hourStart.Add(time.Hour), Final: true,
		Minutes: minutes, Events: events,
	}
}

func TestSummariseClasses(t *testing.T) {
	strayEveryMinute := watchedMinutes(60)
	for i := range strayEveryMinute {
		strayEveryMinute[i].MotionSamples = 1
	}
	twoInOne := watchedMinutes(60)
	twoInOne[10].MotionSamples = 2
	sparse := watchedMinutes(60)
	for i := range sparse {
		sparse[i].Samples = 20
	}
	sparse[10].MotionSamples = 1
	thirtyOne := watchedMinutes(60)
	for i := range thirtyOne {
		thirtyOne[i].Samples = 31
	}
	thirtyOne[10].MotionSamples = 1
	person := watchedMinutes(60)
	person[10].Objects = moving("person", "person", "t1")
	// A parked car: Observe keeps only moving objects, so the minute
	// has a label with no track ids at most.
	parked := watchedMinutes(60)
	parked[10].Objects = map[string]store.FootageMinuteObject{"car": {Kind: "vehicle"}}
	half := watchedMinutes(30)
	almost := watchedMinutes(53) // 88%
	enough := watchedMinutes(54) // 90%

	tests := []struct {
		name       string
		in         SummaryInput
		class      store.FootageClass
		watchedPct int
		motionPct  int
		active     int
	}{
		{"watched and quiet", hour(watchedMinutes(60)), store.FootageQuiet, 100, 0, 0},
		{"one stray motion picture a minute stays quiet", hour(strayEveryMinute), store.FootageQuiet, 100, 0, 0},
		{"two motion pictures in one minute", hour(twoInOne), store.FootageMotion, 100, 2, 1},
		{"one motion picture on a 20-picture minute", hour(sparse), store.FootageMotion, 100, 2, 1},
		{"one motion picture on a 31-picture minute", hour(thirtyOne), store.FootageQuiet, 100, 0, 0},
		{"a moving object", hour(person), store.FootageInteresting, 100, 2, 1},
		{"a stationary object alone", hour(parked), store.FootageQuiet, 100, 0, 0},
		{"a person event with nothing watched", hour(nil, event("person", time.Minute)), store.FootageInteresting, 0, 0, 0},
		{"a motion event with half watched", hour(half, event("motion", time.Minute)), store.FootageUnknown, 50, 0, 0},
		{"a motion event, all watched", hour(watchedMinutes(60), event("motion", time.Minute)), store.FootageMotion, 100, 0, 0},
		{"camera_offline alone", hour(watchedMinutes(60), event("camera_offline", time.Minute), event("camera_online", 2*time.Minute)), store.FootageQuiet, 100, 0, 0},
		{"an unknown event type", hour(watchedMinutes(60), event("glass_break", time.Minute)), store.FootageInteresting, 100, 0, 0},
		{"a bookmark", hour(watchedMinutes(60), event("bookmark", time.Minute)), store.FootageInteresting, 100, 0, 0},
		{"nothing watched, no events", hour(nil), store.FootageUnknown, 0, 0, 0},
		{"88 percent watched", hour(almost), store.FootageUnknown, 88, 0, 0},
		{"90 percent watched", hour(enough), store.FootageQuiet, 90, 0, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := Summarise(tc.in)
			if got.Class != tc.class {
				t.Errorf("class = %q, want %q", got.Class, tc.class)
			}
			if got.WatchedPct != tc.watchedPct || got.MotionPct != tc.motionPct || got.ActiveMinutes != tc.active {
				t.Errorf("watched %d%%, motion %d%%, active %d; want %d, %d, %d",
					got.WatchedPct, got.MotionPct, got.ActiveMinutes, tc.watchedPct, tc.motionPct, tc.active)
			}
			if got.CameraID != "cam" || got.Path != "/rec/cam/a.mp4" || !got.Final ||
				!got.StartedAt.Equal(tc.in.Start) || !got.EndedAt.Equal(tc.in.End) {
				t.Errorf("the input's fields were not carried over: %+v", got)
			}
			if got.Objects == nil || got.Events == nil || got.Kinds == nil || got.Moments == nil {
				t.Errorf("a list is nil: %+v", got)
			}
		})
	}
}

func TestSummariseCountsAndKinds(t *testing.T) {
	minutes := watchedMinutes(60)
	minutes[5].Objects = map[string]store.FootageMinuteObject{
		"person": {Kind: "person", IDs: []string{"p1", "p2"}},
		"truck":  {Kind: "vehicle", IDs: []string{"v1"}},
	}
	minutes[6].Objects = moving("person", "person", "p2", "p3") // p2 again: counted once
	minutes[7].Objects = moving("car", "vehicle", "v2")
	minutes[20].MotionSamples = 9
	// Rows outside the segment and a repeated minute are not counted.
	minutes = append(minutes,
		store.FootageMinute{Minute: minuteOf(hourStart) - 1, Samples: 300, Objects: moving("dog", "animal", "d1")},
		store.FootageMinute{Minute: minuteOf(hourStart) + 60, Samples: 300, Objects: moving("dog", "animal", "d2")},
		store.FootageMinute{Minute: minuteOf(hourStart) + 5, Samples: 300, Objects: moving("dog", "animal", "d3")},
	)
	got := Summarise(hour(minutes,
		event("doorbell", 10*time.Minute), event("motion", 11*time.Minute), event("motion", 12*time.Minute),
		event("person", 13*time.Minute), event("person", 14*time.Minute), event("person", 15*time.Minute),
		event("camera_offline", 16*time.Minute)))

	wantObjects := []store.FootageCount{
		{Label: "person", Kind: "person", Count: 3},
		{Label: "car", Kind: "vehicle", Count: 1},
		{Label: "truck", Kind: "vehicle", Count: 1},
	}
	if len(got.Objects) != len(wantObjects) {
		t.Fatalf("objects = %+v, want %+v", got.Objects, wantObjects)
	}
	for i, w := range wantObjects {
		if got.Objects[i] != w {
			t.Errorf("objects[%d] = %+v, want %+v", i, got.Objects[i], w)
		}
	}
	wantEvents := []store.FootageCount{{Label: "person", Count: 3}, {Label: "motion", Count: 2}, {Label: "doorbell", Count: 1}}
	if len(got.Events) != len(wantEvents) {
		t.Fatalf("events = %+v, want %+v", got.Events, wantEvents)
	}
	for i, w := range wantEvents {
		if got.Events[i] != w {
			t.Errorf("events[%d] = %+v, want %+v", i, got.Events[i], w)
		}
	}
	wantKinds := []string{"doorbell", "motion", "person", "vehicle"}
	if len(got.Kinds) != len(wantKinds) {
		t.Fatalf("kinds = %v, want %v", got.Kinds, wantKinds)
	}
	for i, w := range wantKinds {
		if got.Kinds[i] != w {
			t.Errorf("kinds = %v, want %v", got.Kinds, wantKinds)
			break
		}
	}
	if got.ActiveMinutes != 4 || got.MotionPct != 7 || got.Class != store.FootageInteresting {
		t.Errorf("active %d, motion %d%%, class %q; want 4, 7 (4 of 60 rounded up), interesting",
			got.ActiveMinutes, got.MotionPct, got.Class)
	}
}

// A segment shorter than a minute still counts one minute, and an
// active minute alone gives the kind "motion".
func TestSummariseShortSegment(t *testing.T) {
	in := SummaryInput{
		Start: hourStart.Add(10 * time.Second), End: hourStart.Add(40 * time.Second),
		Minutes: []store.FootageMinute{{Minute: minuteOf(hourStart), Samples: 100, MotionSamples: 5}},
	}
	got := Summarise(in)
	if got.WatchedPct != 100 || got.MotionPct != 100 || got.Class != store.FootageMotion || got.Final {
		t.Errorf("got %+v", got)
	}
	if len(got.Kinds) != 1 || got.Kinds[0] != "motion" {
		t.Errorf("kinds = %v", got.Kinds)
	}
	// The moment of a minute with no peak time is the minute's start,
	// not earlier than the segment's.
	if len(got.Moments) != 1 || !got.Moments[0].At.Equal(in.Start) || got.Moments[0].What != "motion" {
		t.Errorf("moments = %+v", got.Moments)
	}
}

func momentsOf(seg store.FootageSegment) []string {
	out := make([]string, len(seg.Moments))
	for i, m := range seg.Moments {
		out[i] = m.At.UTC().Format("15:04:05") + " " + m.What
	}
	return out
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestSummariseMoments(t *testing.T) {
	t.Run("ranks, the gap and time order", func(t *testing.T) {
		minutes := watchedMinutes(60)
		// A minute with a person and a car: named after the person.
		minutes[20].Objects = map[string]store.FootageMinuteObject{
			"car":    {Kind: "vehicle", IDs: []string{"v1"}},
			"person": {Kind: "person", IDs: []string{"p1"}},
		}
		minutes[20].PeakAt = hourStart.Add(20*time.Minute + 12*time.Second)
		// A minute with a dog, 10 s after the doorbell: dropped for the gap.
		minutes[30].Objects = moving("dog", "animal", "d1")
		minutes[30].PeakAt = hourStart.Add(30*time.Minute + 10*time.Second)
		// A minute with a car and no peak time: the minute's start.
		minutes[40].Objects = moving("car", "vehicle", "v2")
		// Movement with no object.
		minutes[5].MotionSamples = 4
		minutes[5].PeakAt = hourStart.Add(5*time.Minute + 30*time.Second)
		got := Summarise(hour(minutes,
			event("doorbell", 30*time.Minute),
			event("person", 30*time.Minute+20*time.Second), // 20 s after the doorbell: dropped
			event("line_cross", 50*time.Minute),
			event("motion", 50*time.Minute+5*time.Second), // next to the line crossing: dropped
			event("motion", 55*time.Minute),
			event("camera_offline", 58*time.Minute)))
		want := []string{
			"14:05:30 motion", "14:20:12 person", "14:30:00 doorbell",
			"14:40:00 vehicle", "14:50:00 line_cross", "14:55:00 motion",
		}
		if !sameStrings(momentsOf(got), want) {
			t.Errorf("moments = %v\nwant      %v", momentsOf(got), want)
		}
	})

	t.Run("more events than places are spread evenly", func(t *testing.T) {
		var events []store.FootageEvent
		for i := 0; i < 20; i++ {
			events = append(events, event("person", time.Duration(i)*2*time.Minute))
		}
		minutes := watchedMinutes(60)
		minutes[59].Objects = moving("car", "vehicle", "v1") // a lower rank: no place left
		got := Summarise(hour(minutes, events...))
		// 20 candidates, 8 places: indices 0, 2, 5, 7, 10, 12, 15, 17.
		want := []string{
			"14:00:00 person", "14:04:00 person", "14:10:00 person", "14:14:00 person",
			"14:20:00 person", "14:24:00 person", "14:30:00 person", "14:34:00 person",
		}
		if !sameStrings(momentsOf(got), want) {
			t.Errorf("moments = %v\nwant      %v", momentsOf(got), want)
		}
	})

	t.Run("a lower rank fills the places left, spread", func(t *testing.T) {
		minutes := watchedMinutes(60)
		for i := 10; i < 40; i += 2 { // 15 minutes with a person
			minutes[i].Objects = moving("person", "person", "p")
		}
		got := Summarise(hour(minutes,
			event("doorbell", 1*time.Minute), event("doorbell", 3*time.Minute), event("doorbell", 5*time.Minute)))
		// Three events, then five of the fifteen minutes: 0, 3, 6, 9, 12.
		want := []string{
			"14:01:00 doorbell", "14:03:00 doorbell", "14:05:00 doorbell",
			"14:10:00 person", "14:16:00 person", "14:22:00 person", "14:28:00 person", "14:34:00 person",
		}
		if !sameStrings(momentsOf(got), want) {
			t.Errorf("moments = %v\nwant      %v", momentsOf(got), want)
		}
		if len(got.Moments) != maxMoments {
			t.Errorf("%d moments, want %d", len(got.Moments), maxMoments)
		}
	})
}

func TestSegmentEnd(t *testing.T) {
	start := hourStart
	next := start.Add(time.Hour)
	early := start.Add(30 * time.Minute)
	same := start.Add(250 * time.Microsecond)
	tests := []struct {
		name     string
		modified time.Time
		next     *time.Time
		want     time.Time
		believed bool
	}{
		{"the modification time", start.Add(59 * time.Minute), &next, start.Add(59 * time.Minute), true},
		{"a short file", start.Add(5 * time.Minute), &next, start.Add(5 * time.Minute), true},
		{"closed a moment after the next one began", next.Add(2 * time.Second), &next, next, true},
		{"a little longer than the segment duration", start.Add(60*time.Minute + 20*time.Second), nil, start.Add(60*time.Minute + 20*time.Second), true},
		{"written long after the next one began", start.Add(90 * time.Minute), &next, next, false},
		{"longer than a segment can be", start.Add(90 * time.Minute), nil, start.Add(90 * time.Minute), false},
		{"under a minute", start.Add(20 * time.Second), &next, start.Add(20 * time.Second), false},
		{"closed at its own start (camera clock an hour ahead)", start.Add(time.Second), &next, start.Add(time.Second), false},
		{"the clock was set back: the next file begins half way", start.Add(59 * time.Minute), &early, early, false},
		{"an hour repeated: the next file has the same name", start.Add(time.Hour), &same, start.Add(time.Hour), false},
		{"modified before the start: the next segment", start.Add(-time.Hour), &next, next, false},
		{"modified before the start, no next: the segment duration", start.Add(-time.Hour), nil, start.Add(time.Hour), false},
	}
	for _, tc := range tests {
		got, believed := segmentEnd(start, tc.modified, tc.next, time.Hour)
		if !got.Equal(tc.want) || believed != tc.believed {
			t.Errorf("%s: %s believed=%v, want %s believed=%v", tc.name, got, believed, tc.want, tc.believed)
		}
	}
}

func hasCount(counts []store.FootageCount, want store.FootageCount) bool {
	for _, c := range counts {
		if c == want {
			return true
		}
	}
	return false
}

// A noted thing that moved (a chair, a bottle) is on the record and can
// be searched, but never makes footage interesting. A thing an event is
// raised for does.
func TestSummariseNotedAndRaisingThings(t *testing.T) {
	chair := watchedMinutes(60)
	chair[10].Objects = moving("chair", "object", "c1")
	got := Summarise(hour(chair))
	if got.Class != store.FootageMotion || got.ActiveMinutes != 1 {
		t.Errorf("a moving chair: class %q, %d active minutes; want motion and 1", got.Class, got.ActiveMinutes)
	}
	if len(got.Objects) != 1 || got.Objects[0] != (store.FootageCount{Label: "chair", Kind: "object", Count: 1}) {
		t.Errorf("a moving chair: objects = %+v", got.Objects)
	}
	if !sameStrings(got.Kinds, []string{"motion", "object"}) {
		t.Errorf("a moving chair: kinds = %v, want motion and object", got.Kinds)
	}
	if m := momentsOf(got); len(m) != 1 || got.Moments[0].What != store.FootageMotionEventType {
		t.Errorf("a moving chair: moments = %v, want one motion moment", m)
	}

	// Too little watched still comes first: noted things do not change
	// the class rules.
	few := watchedMinutes(10)
	few[3].Objects = moving("bottle", "object", "b1")
	if got := Summarise(hour(few)); got.Class != store.FootageUnknown {
		t.Errorf("a moving bottle in ten watched minutes: class %q, want unknown", got.Class)
	}

	backpack := watchedMinutes(60)
	backpack[10].Objects = moving("backpack", "object", "b1")
	got = Summarise(hour(backpack))
	if got.Class != store.FootageInteresting {
		t.Errorf("a moving backpack: class %q, want interesting", got.Class)
	}
	if len(got.Moments) != 1 || got.Moments[0].What != "object" {
		t.Errorf("a moving backpack: moments = %+v, want one object moment", got.Moments)
	}
	if !sameStrings(got.Kinds, []string{"motion", "object"}) {
		t.Errorf("a moving backpack: kinds = %v", got.Kinds)
	}

	// A row as v1.17 wrote it.
	dog := watchedMinutes(60)
	dog[10].Objects = moving("dog", "animal", "d1")
	if got := Summarise(hour(dog)); got.Class != store.FootageInteresting {
		t.Errorf("an old row with a dog: class %q, want interesting", got.Class)
	}
	// A label the table does not have goes by its stored kind.
	old := watchedMinutes(60)
	old[10].Objects = moving("lorry", "vehicle", "v1")
	if got := Summarise(hour(old)); got.Class != store.FootageInteresting {
		t.Errorf("an unknown label of kind vehicle: class %q, want interesting", got.Class)
	}
	odd := watchedMinutes(60)
	odd[10].Objects = moving("gadget", "object", "g1")
	if got := Summarise(hour(odd)); got.Class != store.FootageMotion {
		t.Errorf("an unknown label of kind object: class %q, want motion", got.Class)
	}

	// A person and a chair in one minute: the minute is named after the
	// person, and both are listed.
	both := watchedMinutes(60)
	both[10].Objects = map[string]store.FootageMinuteObject{
		"chair":  {Kind: "object", IDs: []string{"c1", "c2"}},
		"person": {Kind: "person", IDs: []string{"p1"}},
	}
	both[11].Objects = map[string]store.FootageMinuteObject{
		"chair":    {Kind: "object", IDs: []string{"c1"}},
		"backpack": {Kind: "object", IDs: []string{"b1"}},
		"dog":      {Kind: "animal", IDs: []string{"d1"}},
	}
	got = Summarise(hour(both))
	if got.Class != store.FootageInteresting {
		t.Errorf("a person and a chair: class %q", got.Class)
	}
	for _, w := range []store.FootageCount{
		{Label: "chair", Kind: "object", Count: 2},
		{Label: "person", Kind: "person", Count: 1},
		{Label: "backpack", Kind: "object", Count: 1},
		{Label: "dog", Kind: "animal", Count: 1},
	} {
		if !hasCount(got.Objects, w) {
			t.Errorf("a person and a chair: objects = %+v, want %+v among them", got.Objects, w)
		}
	}
	if !sameStrings(got.Kinds, []string{"animal", "motion", "object", "person"}) {
		t.Errorf("a person and a chair: kinds = %v", got.Kinds)
	}
	if m := momentsOf(got); len(got.Moments) != 2 || got.Moments[0].What != "person" || got.Moments[1].What != "animal" {
		t.Errorf("a person and a chair: moments = %v, want person then animal", m)
	}
}

func TestKindRank(t *testing.T) {
	order := []string{"person", "vehicle", "animal", "object", "something else"}
	for i, k := range order {
		if got := kindRank(k); got != i {
			t.Errorf("kindRank(%q) = %d, want %d", k, got, i)
		}
	}
}
