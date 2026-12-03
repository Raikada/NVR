package track

import (
	"reflect"
	"testing"
	"time"

	"github.com/bluenviron/mediamtx/internal/defs"
)

var t0 = time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

// sim drives a tracker the way the worker does, and collects what it
// produces.
type sim struct {
	c      *Camera
	now    time.Time
	events []Event
	better []Better
}

func newSim(sparse bool) *sim {
	return &sim{c: New("t", sparse), now: t0}
}

func (s *sim) take(o Out) {
	s.events = append(s.events, o.Events...)
	s.better = append(s.better, o.Better...)
}

// seen feeds a picture the detector ran on, then lets step pass.
func (s *sim) seen(step time.Duration, jpeg []byte, dets ...Detection) {
	s.take(s.c.Feed(Picture{At: s.now, Motion: true, Inferred: true, Detections: dets, JPEG: jpeg}))
	s.now = s.now.Add(step)
}

// still feeds a picture without motion, then lets step pass.
func (s *sim) still(step time.Duration) {
	s.take(s.c.Feed(Picture{At: s.now}))
	s.now = s.now.Add(step)
}

// empty feeds n examined pictures with nothing in them, 200 ms apart.
func (s *sim) empty(n int) {
	for i := 0; i < n; i++ {
		s.seen(200*time.Millisecond, nil)
	}
}

func det(label string, score, x, y, w, h float64) Detection {
	return Detection{Label: label, Score: score, Box: [4]float64{x, y, w, h}}
}

func kindsOf(evs []Event) []string {
	out := []string{}
	for _, e := range evs {
		out = append(out, e.Kind)
	}
	return out
}

const ms200 = 200 * time.Millisecond

func TestKindOf(t *testing.T) {
	for label, want := range map[string]string{
		"person": "person", "bicycle": "vehicle", "car": "vehicle", "motorcycle": "vehicle",
		"bus": "vehicle", "truck": "vehicle", "bird": "animal", "cat": "animal", "dog": "animal",
		"horse": "animal", "sheep": "animal", "cow": "animal", "bear": "animal",
		"boat": "vehicle", "train": "vehicle", "airplane": "vehicle",
		"elephant": "animal", "zebra": "animal", "giraffe": "animal",
		"backpack": "object", "knife": "object", "chair": "object", "potted plant": "object",
		"unicorn": "", "": "", "Person": "",
	} {
		if got := KindOf(label); got != want {
			t.Errorf("KindOf(%q) = %q, want %q", label, got, want)
		}
	}
}

// Someone walks through an empty scene: one person event.
func TestWalkThroughGivesOnePersonEvent(t *testing.T) {
	s := newSim(false)
	s.empty(30) // 6 s of nothing: past the "already there" window
	for i := 0; i < 20; i++ {
		s.seen(ms200, nil, det("person", 0.8, 0.05+0.04*float64(i), 0.3, 0.1, 0.4))
	}
	s.empty(15)
	if got := kindsOf(s.events); !reflect.DeepEqual(got, []string{"person"}) {
		t.Fatalf("events = %v, want one person", got)
	}
	e := s.events[0]
	// Confirmed on the third match.
	if want := t0.Add(6*time.Second + 2*ms200); !e.At.Equal(want) {
		t.Errorf("event at %s, want %s (the third match)", e.At, want)
	}
	if e.Object.Label != "person" || e.Object.Kind != "person" || e.Object.TrackID == "" || e.Object.Stationary {
		t.Errorf("object = %+v", e.Object)
	}
	if len(s.c.Objects()) != 0 {
		t.Errorf("still following %v after the person left", s.c.Objects())
	}
}

// A car that is parked when detection starts raises nothing, also when
// the detector loses it and finds it again.
func TestParkedCarAtStartGivesNoEvent(t *testing.T) {
	s := newSim(false)
	car := det("car", 0.9, 0.4, 0.4, 0.3, 0.2)
	// The worker runs the detector on the first picture, sees motion
	// for a while, then re-checks every 10 s.
	for i := 0; i < 10; i++ {
		s.seen(ms200, nil, car)
	}
	for i := 0; i < 9; i++ {
		s.seen(time.Second, nil, car)
		for j := 0; j < 9; j++ {
			s.still(time.Second)
		}
	}
	objs := s.c.Objects()
	if len(objs) != 1 || !objs[0].Stationary || objs[0].Kind != "vehicle" {
		t.Fatalf("objects = %+v, want one stationary vehicle", objs)
	}
	first := objs[0].TrackID

	// A re-check misses it; nothing more is examined until something
	// moves 40 s later, and then it is not found for a moment.
	s.seen(time.Second, nil)
	for j := 0; j < 40; j++ {
		s.still(time.Second)
	}
	s.empty(3)
	if len(s.c.Objects()) != 0 {
		t.Fatalf("the lost car is still followed: %+v", s.c.Objects())
	}
	// Found again, a little shifted.
	for i := 0; i < 10; i++ {
		s.seen(ms200, nil, det("car", 0.9, 0.41, 0.4, 0.3, 0.2))
	}
	objs = s.c.Objects()
	if len(objs) != 1 || objs[0].TrackID == first {
		t.Fatalf("objects = %+v, want one new track", objs)
	}
	if len(s.events) != 0 {
		t.Fatalf("events = %v, want none for a parked car", kindsOf(s.events))
	}
}

// The same parked car driving off is one vehicle event.
func TestParkedCarDrivingOffGivesOneEvent(t *testing.T) {
	s := newSim(false)
	car := det("car", 0.9, 0.4, 0.4, 0.3, 0.2)
	for i := 0; i < 10; i++ {
		s.seen(ms200, nil, car)
	}
	for i := 0; i < 12; i++ {
		s.seen(time.Second, nil, car)
		for j := 0; j < 9; j++ {
			s.still(time.Second)
		}
	}
	if len(s.events) != 0 {
		t.Fatalf("events while parked: %v", kindsOf(s.events))
	}
	for i := 1; i <= 12; i++ {
		s.seen(ms200, nil, det("car", 0.9, 0.4+0.04*float64(i), 0.4, 0.3, 0.2))
	}
	s.empty(15)
	if got := kindsOf(s.events); !reflect.DeepEqual(got, []string{"vehicle"}) {
		t.Fatalf("events = %v, want one vehicle", got)
	}
	// It moved at least half its diagonal (0.18) from where it stood.
	moved := s.events[0].Object.Box[0] - 0.4
	if moved < 0.18 || moved > 0.25 {
		t.Errorf("the event came after it moved %.2f, want just over 0.18", moved)
	}
}

// A car parked at the start that leaves before it ever counted as
// standing still raises its event through the "moved from where it was
// first seen" rule.
func TestInitialTrackThatMovesGivesOneEvent(t *testing.T) {
	s := newSim(false)
	for i := 0; i < 5; i++ {
		s.seen(ms200, nil, det("car", 0.9, 0.1, 0.4, 0.3, 0.2))
	}
	if len(s.events) != 0 {
		t.Fatalf("events before it moved: %v", kindsOf(s.events))
	}
	for i := 1; i <= 10; i++ {
		s.seen(ms200, nil, det("car", 0.9, 0.1+0.04*float64(i), 0.4, 0.3, 0.2))
	}
	if got := kindsOf(s.events); !reflect.DeepEqual(got, []string{"vehicle"}) {
		t.Fatalf("events = %v, want one vehicle", got)
	}
}

// A person who walks in and then stands still for two minutes is one
// track and one event.
func TestStandingPersonStaysOneTrack(t *testing.T) {
	s := newSim(false)
	s.empty(30)
	for i := 0; i < 5; i++ {
		s.seen(ms200, nil, det("person", 0.8, 0.1+0.05*float64(i), 0.3, 0.1, 0.4))
	}
	stand := func(i int) Detection {
		// The box trembles a little, as a real one does.
		j := 0.004 * float64(i%3-1)
		return det("person", 0.8, 0.3+j, 0.3-j, 0.1, 0.4)
	}
	for i := 0; i < 35; i++ { // 7 s until the background has taken him in
		s.seen(ms200, nil, stand(i))
	}
	id := s.c.Objects()[0].TrackID
	for i := 0; i < 12; i++ { // two minutes: a look every 10 s
		s.seen(time.Second, nil, stand(i))
		for j := 0; j < 9; j++ {
			s.still(time.Second)
		}
	}
	objs := s.c.Objects()
	if len(objs) != 1 || objs[0].TrackID != id {
		t.Fatalf("objects = %+v, want the one track %s", objs, id)
	}
	if !objs[0].Stationary {
		t.Errorf("a person standing for two minutes is not stationary")
	}
	if objs[0].SeenSeconds < 120 {
		t.Errorf("seen for %d s, want two minutes or more", objs[0].SeenSeconds)
	}
	if got := kindsOf(s.events); !reflect.DeepEqual(got, []string{"person"}) {
		t.Fatalf("events = %v, want one person", got)
	}
}

// A missed look does not end a track that stands still.
func TestStandingTrackSurvivesOneMiss(t *testing.T) {
	s := newSim(false)
	s.empty(30)
	p := det("person", 0.8, 0.3, 0.3, 0.1, 0.4)
	for i := 0; i < 60; i++ {
		s.seen(ms200, nil, p)
	}
	id := s.c.Objects()[0].TrackID
	s.seen(time.Second, nil) // missed
	for j := 0; j < 5; j++ {
		s.still(time.Second)
	}
	s.seen(ms200, nil, p)
	objs := s.c.Objects()
	if len(objs) != 1 || objs[0].TrackID != id {
		t.Fatalf("objects = %+v, want the one track %s", objs, id)
	}
	if len(s.events) != 1 {
		t.Fatalf("events = %v, want one", kindsOf(s.events))
	}
}

// Two people who cross stay two tracks, and the second is one of the
// first event's "others" only once it is confirmed.
func TestTwoPeopleCrossingKeepTwoTracks(t *testing.T) {
	s := newSim(false)
	s.empty(30)
	for i := 0; i <= 20; i++ {
		f := float64(i)
		s.seen(ms200, nil,
			det("person", 0.8, 0.05+0.04*f, 0.3, 0.1, 0.4),
			det("person", 0.8, 0.85-0.04*f, 0.32, 0.1, 0.4),
		)
		if n := len(s.c.tracks); n != 2 {
			t.Fatalf("picture %d: %d tracks, want 2", i, n)
		}
	}
	if n := len(s.c.Objects()); n != 2 {
		t.Fatalf("%d objects, want 2", n)
	}
	// Both arrived together: one event, not two.
	if got := kindsOf(s.events); !reflect.DeepEqual(got, []string{"person"}) {
		t.Fatalf("events = %v, want one person", got)
	}
}

// A car the model sometimes calls a truck is one vehicle track with
// one name.
func TestLabelFlickerStaysOneVehicle(t *testing.T) {
	s := newSim(false)
	s.empty(30)
	for i := 0; i < 20; i++ {
		label := "car"
		if i%4 == 3 {
			label = "truck"
		}
		s.seen(ms200, nil, det(label, 0.8, 0.1+0.03*float64(i), 0.4, 0.3, 0.2))
	}
	if n := len(s.c.tracks); n != 1 {
		t.Fatalf("%d tracks, want 1", n)
	}
	objs := s.c.Objects()
	if len(objs) != 1 || objs[0].Label != "car" || objs[0].Kind != "vehicle" {
		t.Fatalf("objects = %+v, want one vehicle called car", objs)
	}
	if got := kindsOf(s.events); !reflect.DeepEqual(got, []string{"vehicle"}) {
		t.Fatalf("events = %v, want one vehicle", got)
	}
}

// Low scores never confirm a track, and a word the table of labels
// does not have makes none.
func TestLowScoresAndOtherLabels(t *testing.T) {
	s := newSim(false)
	s.empty(30)
	for i := 0; i < 50; i++ {
		s.seen(ms200, nil,
			det("person", 0.45, 0.1+0.01*float64(i), 0.3, 0.1, 0.4),
			det("unicorn", 0.95, 0.6, 0.6, 0.1, 0.1),
		)
	}
	if n := len(s.c.tracks); n != 1 {
		t.Fatalf("%d tracks, want 1 (a unicorn is not followed)", n)
	}
	if len(s.events) != 0 || len(s.c.Objects()) != 0 {
		t.Fatalf("events %v, objects %+v; want none", kindsOf(s.events), s.c.Objects())
	}
}

// The median counts, not one good look.
func TestMedianScoreConfirms(t *testing.T) {
	s := newSim(false)
	s.empty(30)
	for i, score := range []float64{0.9, 0.4, 0.4} {
		s.seen(ms200, nil, det("dog", score, 0.1+0.02*float64(i), 0.5, 0.1, 0.1))
	}
	if len(s.events) != 0 {
		t.Fatalf("confirmed on a median of 0.4")
	}
	for i := 3; i < 6; i++ {
		s.seen(ms200, nil, det("dog", 0.7, 0.1+0.02*float64(i), 0.5, 0.1, 0.1))
	}
	// Scores so far: 0.9 0.4 0.4 0.7 0.7 0.7: the median is 0.7 from
	// the fifth on (0.4 0.4 0.7 0.7 0.9).
	if got := kindsOf(s.events); !reflect.DeepEqual(got, []string{"animal"}) {
		t.Fatalf("events = %v, want one animal", got)
	}
}

// Keyframes only: far apart in time and place, and two are enough.
func TestSparseModeConfirmsOnTwo(t *testing.T) {
	for _, sparse := range []bool{true, false} {
		s := newSim(sparse)
		for i := 0; i < 4; i++ {
			s.seen(2*time.Second, nil)
		}
		// 0.25 apart: no overlap, 0.6 of a 0.41 diagonal is too
		// little, 1.5 of it is enough.
		s.seen(2*time.Second, nil, det("person", 0.8, 0.10, 0.3, 0.1, 0.4))
		s.seen(2*time.Second, nil, det("person", 0.8, 0.35, 0.3, 0.1, 0.4))
		if sparse {
			if got := kindsOf(s.events); !reflect.DeepEqual(got, []string{"person"}) {
				t.Errorf("sparse: events = %v, want one person after two keyframes", got)
			}
			if n := len(s.c.tracks); n != 1 {
				t.Errorf("sparse: %d tracks, want 1", n)
			}
			// One missed keyframe (4 s) does not end it; three do.
			s.seen(2*time.Second, nil)
			s.seen(2*time.Second, nil)
			if n := len(s.c.tracks); n != 1 {
				t.Errorf("sparse: track dropped after 4 s")
			}
			s.seen(2*time.Second, nil)
			s.seen(2*time.Second, nil)
			if n := len(s.c.tracks); n != 0 {
				t.Errorf("sparse: track kept after 8 s")
			}
		} else if len(s.events) != 0 {
			t.Errorf("dense: events = %v, want none from two far-apart looks", kindsOf(s.events))
		}
	}
}

// At most one event per camera and kind every 10 s; another kind is
// not held back.
func TestEventGap(t *testing.T) {
	s := newSim(false)
	s.empty(30)
	walk := func(label string, y float64, n int) {
		for i := 0; i < n; i++ {
			s.seen(ms200, nil, det(label, 0.8, 0.05+0.04*float64(i), y, 0.1, 0.3))
		}
		s.empty(12)
	}
	walk("person", 0.1, 10) // event; ends about 4.4 s later
	walk("person", 0.5, 10) // 4.4 s after the first event: none
	walk("dog", 0.6, 10)    // another kind: its own event
	s.empty(20)
	walk("person", 0.1, 10) // more than 10 s after the first: event
	if got := kindsOf(s.events); !reflect.DeepEqual(got, []string{"person", "animal", "person"}) {
		t.Fatalf("events = %v, want person, animal, person", got)
	}
	if gap := s.events[2].At.Sub(s.events[0].At); gap < 10*time.Second {
		t.Errorf("two person events %s apart", gap)
	}
}

// A camera that falls silent loses its tracks, and what is there when
// it comes back counts as already there.
func TestCameraSilenceDropsTracks(t *testing.T) {
	s := newSim(false)
	s.empty(30)
	p := det("person", 0.8, 0.3, 0.3, 0.1, 0.4)
	for i := 0; i < 5; i++ {
		s.seen(ms200, nil, p)
	}
	if len(s.c.Objects()) != 1 || len(s.events) != 1 {
		t.Fatalf("setup: objects %+v, events %v", s.c.Objects(), kindsOf(s.events))
	}
	s.take(s.c.Tick(s.now.Add(9 * time.Second)))
	if len(s.c.Objects()) != 1 {
		t.Fatalf("dropped after 9 s of silence")
	}
	s.take(s.c.Tick(s.now.Add(11 * time.Second)))
	if len(s.c.Objects()) != 0 || !s.c.LastResult().IsZero() {
		t.Fatalf("not dropped after 11 s of silence: %+v", s.c.Objects())
	}
	// Back after a minute with the person still there: no new event.
	s.now = s.now.Add(time.Minute)
	for i := 0; i < 10; i++ {
		s.seen(ms200, nil, p)
	}
	if len(s.c.Objects()) != 1 {
		t.Fatalf("objects after coming back: %+v", s.c.Objects())
	}
	if len(s.events) != 1 {
		t.Fatalf("events = %v, want only the first", kindsOf(s.events))
	}
}

// A track the detector has not found for 35 s is dropped even when no
// examined picture says so.
func TestUnmatchedTrackIsSwept(t *testing.T) {
	s := newSim(false)
	s.empty(30)
	p := det("person", 0.8, 0.3, 0.3, 0.1, 0.4)
	for i := 0; i < 5; i++ {
		s.seen(ms200, nil, p)
	}
	for i := 0; i < 34; i++ {
		s.still(time.Second)
	}
	if len(s.c.Objects()) != 1 {
		t.Fatalf("dropped before 35 s")
	}
	s.still(time.Second)
	s.still(time.Second)
	if len(s.c.Objects()) != 0 {
		t.Fatalf("still followed after 36 s without a match")
	}
}

// A picture with motion that was not examined changes nothing.
func TestUnexaminedMotionChangesNothing(t *testing.T) {
	s := newSim(false)
	s.empty(30)
	p := det("person", 0.8, 0.3, 0.3, 0.1, 0.4)
	for i := 0; i < 5; i++ {
		s.seen(ms200, nil, p)
	}
	before := s.c.Objects()
	for i := 0; i < 20; i++ {
		s.take(s.c.Feed(Picture{At: s.now, Motion: true}))
		s.now = s.now.Add(ms200)
	}
	if got := s.c.Objects(); !reflect.DeepEqual(got, before) {
		t.Fatalf("objects changed from %+v to %+v", before, got)
	}
}

// The event carries the best picture so far, and one better picture
// follows: when the track ends, or after 30 s.
func TestBestPicture(t *testing.T) {
	small, big, edge, later := []byte("small"), []byte("big"), []byte("edge"), []byte("later")

	t.Run("replaced when the track ends", func(t *testing.T) {
		s := newSim(false)
		s.empty(30)
		s.seen(ms200, small, det("person", 0.8, 0.10, 0.3, 0.05, 0.2))
		s.seen(ms200, nil, det("person", 0.8, 0.14, 0.3, 0.05, 0.2))
		s.seen(ms200, nil, det("person", 0.8, 0.18, 0.3, 0.05, 0.2))
		if len(s.events) != 1 || string(s.events[0].Picture) != "small" {
			t.Fatalf("event picture = %q, want the first one", s.events[0].Picture)
		}
		// Bigger but cut off by the edge: 0.8*sqrt(0.045)*0.7 = 0.119,
		// against 0.8*sqrt(0.01) = 0.08. Better.
		s.seen(ms200, edge, det("person", 0.8, 0.22, 0.7, 0.15, 0.3))
		// Bigger and whole: 0.8*sqrt(0.045) = 0.170. Better still.
		s.seen(ms200, big, det("person", 0.8, 0.26, 0.3, 0.15, 0.3))
		// A worse one afterwards does not replace it.
		s.seen(ms200, later, det("person", 0.6, 0.30, 0.3, 0.1, 0.2))
		if len(s.better) != 0 {
			t.Fatalf("a better picture went out while the track was alive and young")
		}
		s.empty(15)
		if len(s.better) != 1 || s.better[0].Seq != s.events[0].Seq || string(s.better[0].Picture) != "big" {
			t.Fatalf("better = %+v, want the big picture for event %d", s.better, s.events[0].Seq)
		}
		s.empty(200)
		if len(s.better) != 1 {
			t.Fatalf("a second better picture went out")
		}
	})

	t.Run("replaced after 30 s", func(t *testing.T) {
		s := newSim(false)
		s.empty(30)
		for i := 0; i < 3; i++ {
			s.seen(ms200, small, det("person", 0.8, 0.10+0.04*float64(i), 0.3, 0.05, 0.2))
		}
		s.seen(ms200, big, det("person", 0.8, 0.3, 0.3, 0.15, 0.3))
		for i := 0; i < 28; i++ {
			s.seen(time.Second, nil, det("person", 0.8, 0.3, 0.3, 0.15, 0.3))
		}
		if len(s.better) != 0 {
			t.Fatalf("a better picture went out before 30 s")
		}
		s.take(s.c.Tick(s.events[0].At.Add(30 * time.Second)))
		if len(s.better) != 1 || string(s.better[0].Picture) != "big" {
			t.Fatalf("better = %+v, want the big picture", s.better)
		}
		// An even better one later comes too late.
		s.seen(ms200, later, det("person", 0.95, 0.3, 0.3, 0.3, 0.5))
		s.empty(15)
		if len(s.better) != 1 {
			t.Fatalf("a second better picture went out")
		}
	})

	t.Run("nothing better", func(t *testing.T) {
		s := newSim(false)
		s.empty(30)
		for i := 0; i < 3; i++ {
			s.seen(ms200, big, det("person", 0.8, 0.10+0.04*float64(i), 0.3, 0.15, 0.3))
		}
		s.seen(ms200, small, det("person", 0.8, 0.3, 0.3, 0.05, 0.2))
		s.empty(15)
		if len(s.better) != 0 {
			t.Fatalf("better = %+v, want none", s.better)
		}
	})

	t.Run("an event without a picture gets the first one", func(t *testing.T) {
		s := newSim(false)
		s.empty(30)
		for i := 0; i < 3; i++ {
			s.seen(ms200, nil, det("person", 0.8, 0.10+0.04*float64(i), 0.3, 0.05, 0.2))
		}
		if len(s.events) != 1 || len(s.events[0].Picture) != 0 {
			t.Fatalf("events = %+v", s.events)
		}
		s.seen(ms200, small, det("person", 0.8, 0.3, 0.3, 0.05, 0.2))
		s.empty(15)
		if len(s.better) != 1 || string(s.better[0].Picture) != "small" {
			t.Fatalf("better = %+v, want the first picture", s.better)
		}
	})
}

// Objects reports label, kind, score, box, stationary and seconds, and
// the event lists what else is in view.
func TestObjectsAndOthers(t *testing.T) {
	s := newSim(false)
	car := det("car", 0.9, 0.5, 0.5, 0.3, 0.2)
	for i := 0; i < 60; i++ { // 12 s: parked, initial, stationary
		s.seen(ms200, nil, car)
	}
	if got := s.c.Objects(); len(got) != 1 {
		t.Fatalf("objects = %+v", got)
	}
	want := defs.DetectedObject{
		TrackID: "t1", Label: "car", Kind: "vehicle", Score: 0.9,
		Box: [4]float64{0.5, 0.5, 0.3, 0.2}, Stationary: true, SeenSeconds: 11,
	}
	if got := s.c.Objects()[0]; got != want {
		t.Fatalf("object = %+v, want %+v", got, want)
	}
	for i := 0; i < 3; i++ {
		s.seen(ms200, nil, car, det("person", 0.7, 0.1+0.03*float64(i), 0.2, 0.1, 0.3))
	}
	if len(s.events) != 1 {
		t.Fatalf("events = %v", kindsOf(s.events))
	}
	e := s.events[0]
	if e.Object.TrackID != "t2" || e.Object.Label != "person" || e.Object.Score != 0.7 ||
		e.Object.Box != [4]float64{0.1 + 0.03*2, 0.2, 0.1, 0.3} || e.Object.SeenSeconds != 0 {
		t.Errorf("event object = %+v", e.Object)
	}
	if len(e.Others) != 1 || e.Others[0].TrackID != "t1" || !e.Others[0].Stationary {
		t.Errorf("others = %+v, want the parked car", e.Others)
	}
	if got := s.c.Objects(); len(got) != 2 || got[0].TrackID != "t1" || got[1].TrackID != "t2" {
		t.Errorf("objects = %+v, want t1 then t2", got)
	}
	if New("x", false).Objects() == nil {
		t.Errorf("Objects of an empty tracker is nil")
	}
}

// Two looks 2 s apart keep a track; more than 2 s without it end it.
func TestLostAfterTwoSeconds(t *testing.T) {
	s := newSim(false)
	s.empty(30)
	p := det("person", 0.8, 0.3, 0.3, 0.1, 0.4)
	for i := 0; i < 5; i++ {
		s.seen(ms200, nil, p)
	}
	s.empty(10) // the last of these is 2.0 s after the last match
	if len(s.c.tracks) != 1 {
		t.Fatalf("dropped at 2.0 s")
	}
	s.empty(1)
	if len(s.c.tracks) != 0 {
		t.Fatalf("kept at 2.2 s")
	}
}

// One object the model reports under two labels of the same kind in
// one picture is one track and one event.
func TestTwoLabelsOnOneBoxAreOneObject(t *testing.T) {
	s := newSim(false)
	s.empty(30)
	for i := 0; i < 60; i++ { // 12 s: a car alone
		s.seen(ms200, nil, det("car", 0.9, 0.4, 0.4, 0.3, 0.2))
	}
	for i := 0; i < 15; i++ { // 3 s: the same car, also called a truck
		s.seen(ms200, nil, det("car", 0.9, 0.4, 0.4, 0.3, 0.2), det("truck", 0.7, 0.41, 0.4, 0.3, 0.21))
	}
	if got := kindsOf(s.events); !reflect.DeepEqual(got, []string{"vehicle"}) {
		t.Fatalf("events = %v, want one vehicle", got)
	}
	objs := s.c.Objects()
	if len(objs) != 1 || objs[0].Label != "car" {
		t.Fatalf("objects = %+v, want the one car", objs)
	}
}

// What is left out is the lower score of two different labels of one
// family on one place; nothing else.
func TestFollowedKeepsEverythingElse(t *testing.T) {
	labels := func(dets []candidate) []string {
		out := []string{}
		for _, d := range dets {
			out = append(out, d.Label)
		}
		return out
	}
	for _, tc := range []struct {
		name string
		in   []Detection
		want []string
	}{
		{"the higher score wins", []Detection{det("truck", 0.7, 0.4, 0.4, 0.3, 0.2), det("car", 0.9, 0.4, 0.4, 0.3, 0.2)}, []string{"car"}},
		{"equal scores: the first", []Detection{det("truck", 0.8, 0.4, 0.4, 0.3, 0.2), det("car", 0.8, 0.4, 0.4, 0.3, 0.2)}, []string{"truck"}},
		{"three labels leave one", []Detection{det("bus", 0.6, 0.4, 0.4, 0.3, 0.2), det("car", 0.9, 0.4, 0.4, 0.3, 0.2), det("truck", 0.7, 0.4, 0.4, 0.3, 0.2)}, []string{"car"}},
		{"two cars apart", []Detection{det("car", 0.9, 0.1, 0.4, 0.3, 0.2), det("truck", 0.7, 0.6, 0.4, 0.3, 0.2)}, []string{"car", "truck"}},
		{"the same label twice is the model's decision", []Detection{det("person", 0.9, 0.4, 0.3, 0.1, 0.4), det("person", 0.7, 0.41, 0.3, 0.1, 0.4)}, []string{"person", "person"}},
		{"different kinds on one place", []Detection{det("person", 0.9, 0.4, 0.3, 0.1, 0.4), det("dog", 0.7, 0.4, 0.3, 0.1, 0.4)}, []string{"person", "dog"}},
		{"a word the table does not have", []Detection{det("unicorn", 0.9, 0.4, 0.3, 0.1, 0.4)}, []string{}},
		{"a noted thing is followed", []Detection{det("chair", 0.9, 0.4, 0.3, 0.1, 0.4)}, []string{"chair"}},
		{"a cup on a table", []Detection{det("dining table", 0.9, 0.2, 0.4, 0.5, 0.4), det("cup", 0.7, 0.4, 0.45, 0.05, 0.08)}, []string{"dining table", "cup"}},
		{"two things on one place", []Detection{det("cup", 0.9, 0.4, 0.4, 0.1, 0.1), det("bowl", 0.7, 0.4, 0.4, 0.1, 0.1)}, []string{"cup", "bowl"}},
	} {
		if got := labels(followed(tc.in)); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

// Someone walks out and the scene goes still: the last run of the
// detector found nothing, so the person is not held in view, is never
// called stationary, and the next person at that spot is a new event.
func TestLeavingThenStillSceneEndsTheTrack(t *testing.T) {
	s := newSim(false)
	s.empty(30)
	last := det("person", 0.8, 0.8, 0.3, 0.1, 0.4)
	for i := 0; i < 20; i++ { // 4 s walking to the right
		s.seen(ms200, nil, det("person", 0.8, 0.04+0.04*float64(i), 0.3, 0.1, 0.4))
	}
	s.seen(ms200, nil) // gone; then nothing moves
	for i := 0; i < 20; i++ {
		s.still(time.Second)
		for _, o := range s.c.Objects() {
			if o.Stationary {
				t.Fatalf("%d s after leaving the person is stationary: %+v", i, o)
			}
		}
		if i >= 2 && len(s.c.Objects()) != 0 {
			t.Fatalf("%d s after leaving still in view: %+v", i, s.c.Objects())
		}
	}
	if len(s.events) != 1 {
		t.Fatalf("events = %v, want one so far", kindsOf(s.events))
	}
	first := s.events[0].Object.TrackID

	// A second person appears where the first was last seen and
	// stands there.
	for i := 0; i < 25; i++ {
		s.seen(ms200, nil, last)
	}
	if got := kindsOf(s.events); !reflect.DeepEqual(got, []string{"person", "person"}) {
		t.Fatalf("events = %v, want a second person event", got)
	}
	if s.events[1].Object.TrackID == first {
		t.Errorf("the second person took over the first one's track")
	}
}

// The same, when the last run still found the person: the scene is
// held until the worker's next look, which finds nothing. The track
// ends there and is not remembered as something parked.
func TestHeldTrackEndsAtTheNextEmptyLook(t *testing.T) {
	s := newSim(false)
	s.empty(30)
	p := det("person", 0.8, 0.8, 0.3, 0.1, 0.4)
	for i := 0; i < 20; i++ {
		s.seen(ms200, nil, det("person", 0.8, 0.04+0.04*float64(i), 0.3, 0.1, 0.4))
	}
	for i := 0; i < 11; i++ { // nothing moves; the worker looks again after 10 s
		s.still(time.Second)
	}
	if len(s.c.Objects()) != 1 {
		t.Fatalf("objects = %+v, want the person held until the next look", s.c.Objects())
	}
	s.seen(time.Second, nil) // the look finds nothing
	if len(s.c.Objects()) != 0 {
		t.Fatalf("still in view after an empty look: %+v", s.c.Objects())
	}
	for i := 0; i < 5; i++ {
		s.still(time.Second)
	}
	// Someone new at that spot is not "already there".
	for i := 0; i < 5; i++ {
		s.seen(ms200, nil, p)
	}
	if got := kindsOf(s.events); !reflect.DeepEqual(got, []string{"person", "person"}) {
		t.Fatalf("events = %v, want a second person event", got)
	}
}

// A track the detector found standing still, and then lost, is still
// remembered: found again at that place it raises nothing.
func TestStandingTrackLostIsRemembered(t *testing.T) {
	s := newSim(false)
	s.empty(30)
	car := det("car", 0.9, 0.4, 0.4, 0.3, 0.2)
	for i := 0; i < 60; i++ { // 12 s: found standing
		s.seen(ms200, nil, car)
	}
	s.seen(time.Second, nil) // missed, and nothing moves
	for i := 0; i < 20; i++ {
		s.still(time.Second)
	}
	if len(s.c.Objects()) != 1 {
		t.Fatalf("a parked car missed once was dropped after 21 s")
	}
	for i := 0; i < 20; i++ {
		s.still(time.Second)
	}
	if len(s.c.Objects()) != 0 {
		t.Fatalf("still followed 41 s after the last match")
	}
	for i := 0; i < 10; i++ {
		s.seen(ms200, nil, car)
	}
	if len(s.events) != 1 {
		t.Fatalf("events = %v, want only the first", kindsOf(s.events))
	}
}

// eventLabels lists the events as kind:label.
func eventLabels(evs []Event) []string {
	out := []string{}
	for _, e := range evs {
		out = append(out, e.Kind+":"+e.Object.Label)
	}
	return out
}

func objectLabels(objs []defs.DetectedObject) []string {
	out := []string{}
	for _, o := range objs {
		out = append(out, o.Kind+":"+o.Label)
	}
	return out
}

// A chair that appears, is confirmed, flickers away and is found again
// eleven minutes later (past what the tracker remembers) raises
// nothing: a noted thing never does.
func TestNotedThingNeverRaises(t *testing.T) {
	s := newSim(false)
	s.empty(30)
	chair := det("chair", 0.9, 0.6, 0.6, 0.1, 0.15)
	for i := 0; i < 100; i++ { // 20 s: confirmed, then stationary
		s.seen(ms200, nil, chair)
	}
	objs := s.c.Objects()
	if len(objs) != 1 || objs[0].Label != "chair" || objs[0].Kind != KindObject || !objs[0].Stationary {
		t.Fatalf("objects = %+v, want one stationary chair of kind object", objs)
	}
	for i := 0; i < 11*60; i++ { // 11 min: the detector does not find it
		s.seen(time.Second, nil)
	}
	if n := len(s.c.Objects()); n != 0 {
		t.Fatalf("%d objects while the chair is not found, want 0", n)
	}
	for i := 0; i < 50; i++ { // it is found again, as a new track
		s.seen(ms200, nil, chair)
	}
	if got := objectLabels(s.c.Objects()); !reflect.DeepEqual(got, []string{"object:chair"}) {
		t.Fatalf("objects = %v, want the chair again", got)
	}
	if len(s.events) != 0 || len(s.better) != 0 {
		t.Fatalf("events %v, better %d; a chair raises nothing", eventLabels(s.events), len(s.better))
	}
}

// A potted plant carried across the picture is followed and raises
// nothing, also after it has stood for a long time first.
func TestNotedThingThatMovesRaisesNothing(t *testing.T) {
	s := newSim(false)
	s.empty(30)
	for i := 0; i < 25; i++ {
		s.seen(ms200, []byte("jpeg"), det("potted plant", 0.9, 0.05+0.03*float64(i), 0.5, 0.1, 0.2))
	}
	for i := 0; i < 80; i++ { // it stands for 80 s
		s.seen(time.Second, []byte("jpeg"), det("potted plant", 0.9, 0.8, 0.5, 0.1, 0.2))
	}
	for i := 0; i < 25; i++ { // and is carried back
		s.seen(ms200, []byte("jpeg"), det("potted plant", 0.9, 0.8-0.03*float64(i), 0.5, 0.1, 0.2))
	}
	if got := objectLabels(s.c.Objects()); !reflect.DeepEqual(got, []string{"object:potted plant"}) {
		t.Fatalf("objects = %v, want the plant", got)
	}
	if len(s.events) != 0 || len(s.better) != 0 {
		t.Fatalf("events %v, better %d; a plant raises nothing", eventLabels(s.events), len(s.better))
	}
	for _, tr := range s.c.tracks {
		if tr.eventDone || len(tr.best) != 0 {
			t.Fatalf("a noted track has eventDone %v and a picture of %d bytes", tr.eventDone, len(tr.best))
		}
	}
}

// A backpack that appears raises one object event that names it.
func TestBackpackAppearingRaisesOneObjectEvent(t *testing.T) {
	s := newSim(false)
	s.empty(30)
	for i := 0; i < 100; i++ {
		s.seen(ms200, []byte("jpeg"), det("backpack", 0.8, 0.5, 0.6, 0.1, 0.15))
	}
	if got := eventLabels(s.events); !reflect.DeepEqual(got, []string{"object:backpack"}) {
		t.Fatalf("events = %v, want one object event for a backpack", got)
	}
	e := s.events[0]
	if e.Kind != KindObject || e.Object.Kind != KindObject || string(e.Picture) != "jpeg" {
		t.Fatalf("event = %+v", e)
	}
}

// A backpack that is there when detection starts raises nothing until
// it is moved.
func TestBackpackAlreadyThereRaisesWhenMoved(t *testing.T) {
	s := newSim(false)
	for i := 0; i < 150; i++ { // 30 s lying there
		s.seen(ms200, nil, det("backpack", 0.8, 0.2, 0.6, 0.1, 0.15))
	}
	if len(s.events) != 0 {
		t.Fatalf("events = %v, want none while it lies there", eventLabels(s.events))
	}
	for i := 1; i <= 20; i++ { // someone carries it off
		s.seen(ms200, nil, det("backpack", 0.8, 0.2+0.03*float64(i), 0.6, 0.1, 0.15))
	}
	if got := eventLabels(s.events); !reflect.DeepEqual(got, []string{"object:backpack"}) {
		t.Fatalf("events = %v, want one once it moved", got)
	}
}

// The gap between events is per family: a knife and a backpack three
// seconds apart are two events, two backpacks are one.
func TestKnifeAndBackpackBothRaise(t *testing.T) {
	s := newSim(false)
	s.empty(30)
	knife := det("knife", 0.8, 0.2, 0.3, 0.05, 0.1)
	for i := 0; i < 15; i++ { // 3 s: the knife alone
		s.seen(ms200, nil, knife)
	}
	for i := 0; i < 15; i++ {
		s.seen(ms200, nil, knife, det("backpack", 0.8, 0.6, 0.6, 0.1, 0.15))
	}
	for i := 0; i < 15; i++ { // a second backpack, inside the gap
		s.seen(ms200, nil, knife, det("backpack", 0.8, 0.6, 0.6, 0.1, 0.15), det("backpack", 0.8, 0.1, 0.7, 0.1, 0.15))
	}
	if got := eventLabels(s.events); !reflect.DeepEqual(got, []string{"object:knife", "object:backpack"}) {
		t.Fatalf("events = %v, want a knife and one backpack", got)
	}
	if n := len(s.c.Objects()); n != 3 {
		t.Fatalf("%d objects, want 3", n)
	}
	if d := s.events[1].At.Sub(s.events[0].At); d >= eventGap {
		t.Fatalf("the two events are %v apart; the test means them to be inside the gap", d)
	}
}

// A cup on a dining table: the boxes overlap and both are followed.
// Neither raises anything.
func TestCupOnATableAreBothFollowed(t *testing.T) {
	s := newSim(false)
	s.empty(30)
	for i := 0; i < 30; i++ {
		s.seen(ms200, nil,
			det("dining table", 0.9, 0.2, 0.4, 0.5, 0.4),
			det("cup", 0.8, 0.4, 0.42, 0.06, 0.1),
			// two things the model puts on one place: both stay
			det("bowl", 0.7, 0.6, 0.45, 0.08, 0.08),
			det("vase", 0.75, 0.6, 0.45, 0.08, 0.08),
		)
	}
	want := []string{"object:dining table", "object:cup", "object:bowl", "object:vase"}
	if got := objectLabels(s.c.Objects()); !reflect.DeepEqual(got, want) {
		t.Fatalf("objects = %v, want %v", got, want)
	}
	if n := len(s.c.tracks); n != 4 {
		t.Fatalf("%d tracks, want 4", n)
	}
	if len(s.events) != 0 {
		t.Fatalf("events = %v, want none", eventLabels(s.events))
	}
}

// The labels local detection did not follow before v1.18 count as the
// kind they are.
func TestNewVehiclesAndAnimalsRaise(t *testing.T) {
	for label, kind := range map[string]string{
		"boat": KindVehicle, "train": KindVehicle, "airplane": KindVehicle,
		"elephant": KindAnimal, "zebra": KindAnimal, "giraffe": KindAnimal,
		"handbag": KindObject, "suitcase": KindObject, "baseball bat": KindObject,
	} {
		s := newSim(false)
		s.empty(30)
		for i := 0; i < 10; i++ {
			s.seen(ms200, nil, det(label, 0.8, 0.1+0.03*float64(i), 0.4, 0.3, 0.2))
		}
		if got := eventLabels(s.events); !reflect.DeepEqual(got, []string{kind + ":" + label}) {
			t.Errorf("%s: events = %v, want one %s", label, got, kind)
		}
	}
}

// A person carrying a backpack: the person and the bag are two events
// of two kinds, and each lists the other.
func TestPersonWithABackpack(t *testing.T) {
	s := newSim(false)
	s.empty(30)
	for i := 0; i < 15; i++ {
		x := 0.1 + 0.02*float64(i)
		s.seen(ms200, nil, det("person", 0.9, x, 0.2, 0.15, 0.6), det("backpack", 0.8, x+0.02, 0.3, 0.08, 0.15))
	}
	if got := eventLabels(s.events); !reflect.DeepEqual(got, []string{"person:person", "object:backpack"}) {
		t.Fatalf("events = %v, want a person and a backpack", got)
	}
	if o := s.events[1].Others; len(o) != 1 || o[0].Label != "person" {
		t.Fatalf("the backpack event's others = %+v, want the person", o)
	}
}

// Noted things that stand and are lost do not use up the memory of
// parked things: a parked car lost at dusk, then seventy chairs that
// come and go, and the car found again still raises nothing more.
func TestNotedThingsDoNotPushOutAParkedCar(t *testing.T) {
	s := newSim(false)
	s.empty(30)
	car := det("car", 0.9, 0.4, 0.4, 0.3, 0.2)
	for i := 0; i < 60; i++ { // 12 s: found standing
		s.seen(ms200, nil, car)
	}
	s.seen(time.Second, nil)
	for i := 0; i < 41; i++ { // lost and dropped
		s.still(time.Second)
	}
	if len(s.c.Objects()) != 0 {
		t.Fatalf("the lost car is still followed: %+v", s.c.Objects())
	}
	chairs := []Detection{}
	for i := 0; i < 10; i++ {
		for j := 0; j < 7; j++ {
			chairs = append(chairs, det("chair", 0.9, 0.02+0.095*float64(i), 0.02+0.13*float64(j), 0.05, 0.08))
		}
	}
	for i := 0; i < 60; i++ { // 12 s: seventy chairs found standing
		s.seen(ms200, nil, chairs...)
	}
	if n := len(s.c.Objects()); n != len(chairs) {
		t.Fatalf("%d objects, want %d chairs", n, len(chairs))
	}
	s.seen(time.Second, nil)
	for i := 0; i < 41; i++ { // all lost and dropped
		s.still(time.Second)
	}
	if n := len(s.c.Objects()); n != 0 {
		t.Fatalf("%d objects after the chairs were lost, want 0", n)
	}
	if n := len(s.c.remembered); n != 1 {
		t.Fatalf("%d dropped tracks remembered, want only the car", n)
	}
	for i := 0; i < 10; i++ {
		s.seen(ms200, nil, car)
	}
	if got := eventLabels(s.events); len(got) != 1 {
		t.Fatalf("events = %v, want only the car's first", got)
	}
}
