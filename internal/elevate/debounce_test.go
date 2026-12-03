package elevate

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

var debounceT0 = time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)

func after(d time.Duration) time.Time { return debounceT0.Add(d) }

func TestConstants(t *testing.T) {
	if Quiet != 3*time.Minute || Longest != 10*time.Minute {
		t.Fatalf("Quiet = %v, Longest = %v", Quiet, Longest)
	}
	if Debounced("doorbell") {
		t.Fatal("a doorbell press must never be debounced")
	}
	for _, typ := range []string{"person", "vehicle", "tamper", "line_cross", "motion", "glass_break", ""} {
		if !Debounced(typ) {
			t.Errorf("%q should be debounced", typ)
		}
	}
}

func TestDebouncer_LeaderThenRepeats(t *testing.T) {
	d := NewDebouncer()
	if _, ok := d.Repeat("cam", "person", after(0)); ok {
		t.Fatal("a repeat with no occurrence")
	}
	// Repeat never starts one.
	if _, ok := d.Repeat("cam", "person", after(time.Second)); ok {
		t.Fatal("Repeat started an occurrence")
	}

	d.Start("cam", "person", "ev-1", after(0))
	o, ok := d.Repeat("cam", "person", after(30*time.Second))
	if !ok || o.Leader != "ev-1" || !o.First.Equal(after(0)) || !o.Last.Equal(after(30*time.Second)) || o.Repeats != 1 {
		t.Fatalf("first repeat: %+v %v", o, ok)
	}
	o, ok = d.Repeat("cam", "person", after(3*time.Minute+29*time.Second))
	if !ok || !o.Last.Equal(after(3*time.Minute+29*time.Second)) || o.Repeats != 2 || !o.First.Equal(after(0)) {
		t.Fatalf("second repeat, just inside Quiet of the last: %+v %v", o, ok)
	}

	// The copy handed out is not the debouncer's own.
	o.Repeats = 99
	o.Leader = "changed"
	if o2, ok := d.Repeat("cam", "person", after(4*time.Minute)); !ok || o2.Repeats != 3 || o2.Leader != "ev-1" {
		t.Fatalf("the returned occurrence is shared: %+v %v", o2, ok)
	}
}

func TestDebouncer_ExactlyQuietIsNotARepeat(t *testing.T) {
	d := NewDebouncer()
	d.Start("cam", "person", "ev-1", after(0))
	if _, ok := d.Repeat("cam", "person", after(Quiet-time.Nanosecond)); !ok {
		t.Fatal("just under Quiet must be a repeat")
	}
	d.Start("cam", "person", "ev-2", after(0))
	if _, ok := d.Repeat("cam", "person", after(Quiet)); ok {
		t.Fatal("exactly Quiet after the last must not be a repeat")
	}
	// The occurrence that is over was forgotten.
	if _, ok := d.Repeat("cam", "person", after(time.Second)); ok {
		t.Fatal("an occurrence that is over was kept")
	}
}

func TestDebouncer_Sliding(t *testing.T) {
	d := NewDebouncer()
	d.Start("cam", "person", "ev-1", after(0))
	for i, min := range []int{2, 4, 6, 8, 9} {
		o, ok := d.Repeat("cam", "person", after(time.Duration(min)*time.Minute))
		if !ok || o.Repeats != i+1 || !o.Last.Equal(after(time.Duration(min)*time.Minute)) {
			t.Fatalf("event at minute %d: %+v %v", min, o, ok)
		}
	}
}

func TestDebouncer_Cap(t *testing.T) {
	d := NewDebouncer()
	d.Start("cam", "person", "ev-1", after(0))
	for s := 60; s < 600; s += 60 {
		if _, ok := d.Repeat("cam", "person", after(time.Duration(s)*time.Second)); !ok {
			t.Fatalf("event at %d s must be a repeat", s)
		}
	}
	if _, ok := d.Repeat("cam", "person", after(Longest-time.Second)); !ok {
		t.Fatal("a second before the cap must be a repeat")
	}
	// The last one was a second ago, but the occurrence is Longest old.
	if _, ok := d.Repeat("cam", "person", after(Longest)); ok {
		t.Fatal("an event Longest after the first must not be a repeat")
	}
	if _, ok := d.Repeat("cam", "person", after(Longest+time.Second)); ok {
		t.Fatal("the capped occurrence was kept")
	}
	// The caller starts afresh, and repeats count from there.
	d.Start("cam", "person", "ev-2", after(Longest))
	if o, ok := d.Repeat("cam", "person", after(Longest+time.Minute)); !ok || o.Leader != "ev-2" || o.Repeats != 1 {
		t.Fatalf("after the cap: %+v %v", o, ok)
	}
}

func TestDebouncer_CamerasAndKindsAreIndependent(t *testing.T) {
	d := NewDebouncer()
	d.Start("cam-a", "person", "ev-1", after(0))
	if _, ok := d.Repeat("cam-b", "person", after(time.Second)); ok {
		t.Fatal("another camera joined")
	}
	if _, ok := d.Repeat("cam-a", "vehicle", after(time.Second)); ok {
		t.Fatal("another kind joined")
	}
	d.Start("cam-b", "person", "ev-2", after(time.Minute))
	d.Start("cam-a", "vehicle", "ev-3", after(2*time.Minute))
	for _, c := range []struct{ cam, kind, leader string }{
		{"cam-a", "person", "ev-1"}, {"cam-b", "person", "ev-2"}, {"cam-a", "vehicle", "ev-3"},
	} {
		o, ok := d.Repeat(c.cam, c.kind, after(2*time.Minute+30*time.Second))
		if !ok || o.Leader != c.leader || o.Repeats != 1 {
			t.Errorf("%s %s: %+v %v", c.cam, c.kind, o, ok)
		}
	}
}

func TestDebouncer_DoorbellIsNeverDebounced(t *testing.T) {
	d := NewDebouncer()
	d.Start("door", "doorbell", "ring-1", after(0))
	if _, ok := d.Repeat("door", "doorbell", after(time.Second)); ok {
		t.Fatal("a second press was taken for a repeat")
	}
	if len(d.byKey) != 0 {
		t.Fatalf("Start kept a doorbell occurrence: %v", d.byKey)
	}

	// Right after a person occurrence on the same camera.
	d.Start("door", "person", "ev-1", after(0))
	if _, ok := d.Repeat("door", "doorbell", after(2*time.Second)); ok {
		t.Fatal("a press was swallowed by a person occurrence")
	}
	d.Start("door", "doorbell", "ring-2", after(2*time.Second))
	if _, ok := d.Repeat("door", "doorbell", after(3*time.Second)); ok {
		t.Fatal("a press was swallowed by an earlier press")
	}
	// The person occurrence is untouched by the presses.
	if o, ok := d.Repeat("door", "person", after(4*time.Second)); !ok || o.Leader != "ev-1" || o.Repeats != 1 {
		t.Fatalf("the person occurrence: %+v %v", o, ok)
	}
}

func TestDebouncer_AtBeforeLast(t *testing.T) {
	d := NewDebouncer()
	d.Start("cam", "person", "ev-1", after(time.Minute))
	if _, ok := d.Repeat("cam", "person", after(2*time.Minute)); !ok {
		t.Fatal("not a repeat")
	}
	// An event that arrived out of order, before the last and even
	// before the first: within, and Last does not go back.
	for i, at := range []time.Time{after(90 * time.Second), after(0)} {
		o, ok := d.Repeat("cam", "person", at)
		if !ok || !o.Last.Equal(after(2*time.Minute)) || !o.First.Equal(after(time.Minute)) || o.Repeats != i+2 {
			t.Fatalf("an earlier event (%v): %+v %v", at, o, ok)
		}
	}
}

func TestDebouncer_StartReplaces(t *testing.T) {
	d := NewDebouncer()
	d.Start("cam", "person", "ev-1", after(0))
	d.Repeat("cam", "person", after(time.Minute))
	d.Start("cam", "person", "ev-2", after(2*time.Minute))
	o, ok := d.Repeat("cam", "person", after(4*time.Minute))
	if !ok || o.Leader != "ev-2" || !o.First.Equal(after(2*time.Minute)) || o.Repeats != 1 {
		t.Fatalf("after a second Start: %+v %v", o, ok)
	}
	// The cap counts from the new leader: 11 minutes after ev-1, 9 after ev-2.
	d.Repeat("cam", "person", after(6*time.Minute))
	d.Repeat("cam", "person", after(8*time.Minute))
	d.Repeat("cam", "person", after(10*time.Minute))
	if _, ok := d.Repeat("cam", "person", after(11*time.Minute)); !ok {
		t.Fatal("the cap was counted from the replaced leader")
	}
	if _, ok := d.Repeat("cam", "person", after(12*time.Minute)); ok {
		t.Fatal("no cap after a replacing Start")
	}
}

// Run with -race.
func TestDebouncer_Concurrent(t *testing.T) {
	d := NewDebouncer()
	const workers, rounds = 16, 500
	var wg sync.WaitGroup
	repeats := make([]int, workers)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			own := fmt.Sprintf("cam-%d", w)
			d.Start(own, "person", "own", after(0))
			for i := 0; i < rounds; i++ {
				at := after(time.Duration(i) * time.Millisecond)
				if _, ok := d.Repeat(own, "person", at); ok {
					repeats[w]++
				}
				// Everyone also works on one shared camera.
				if _, ok := d.Repeat("shared", "person", at); !ok {
					d.Start("shared", "person", fmt.Sprintf("ev-%d-%d", w, i), at)
				}
				d.Start("shared", "doorbell", "ring", at)
				d.Repeat("shared", "doorbell", at)
			}
		}(w)
	}
	wg.Wait()
	for w, n := range repeats {
		if n != rounds {
			t.Errorf("worker %d counted %d repeats on its own camera, want %d", w, n, rounds)
		}
	}
	o, ok := d.Repeat("shared", "person", after(time.Second))
	if !ok || o.Leader == "" {
		t.Fatalf("the shared occurrence: %+v %v", o, ok)
	}
	if _, ok := d.Repeat("shared", "doorbell", after(time.Second)); ok {
		t.Fatal("a doorbell occurrence exists")
	}
}

// Forget drops the occurrences the given events lead and no other.
func TestDebouncer_Forget(t *testing.T) {
	d := NewDebouncer()
	d.Start("cam", "person", "ev-1", after(0))
	d.Start("cam", "vehicle", "ev-2", after(0))
	d.Start("other", "person", "ev-3", after(0))
	d.Forget()
	d.Forget("ev-1", "ev-3", "ev-unknown")
	if _, ok := d.Repeat("cam", "person", after(time.Minute)); ok {
		t.Fatal("a forgotten occurrence still has repeats")
	}
	if _, ok := d.Repeat("other", "person", after(time.Minute)); ok {
		t.Fatal("a forgotten occurrence still has repeats")
	}
	if o, ok := d.Repeat("cam", "vehicle", after(time.Minute)); !ok || o.Leader != "ev-2" {
		t.Fatalf("an occurrence that was not named was forgotten: %+v %v", o, ok)
	}
	// An occurrence another event has started since is left alone.
	d.Start("cam", "person", "ev-4", after(2*time.Minute))
	d.Forget("ev-1")
	if o, ok := d.Repeat("cam", "person", after(3*time.Minute)); !ok || o.Leader != "ev-4" {
		t.Fatalf("the newer occurrence was forgotten: %+v %v", o, ok)
	}
}
