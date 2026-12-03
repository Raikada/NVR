package elevate

import (
	"sync"
	"time"
)

const (
	// Quiet: an event of the same kind on the same camera less than this
	// long after the last one belongs to the same occurrence.
	Quiet = 3 * time.Minute
	// Longest: an occurrence never lasts longer than this from its first
	// event. The next event after that is looked at afresh.
	Longest = 10 * time.Minute
)

// The event type of a doorbell press.
const doorbellEventType = "doorbell"

// Debounced reports whether events of this type are debounced at all.
// A doorbell press never is: a person pressed it and is waiting.
func Debounced(typeID string) bool { return typeID != doorbellEventType }

// Occurrence is one thing going on at one camera: an event the
// assistant was asked about and the repeats that followed it.
type Occurrence struct {
	Leader  string    // id of the event that started it
	First   time.Time // when the leader arrived
	Last    time.Time // when the latest event of it arrived
	Repeats int       // events counted in after the leader
}

// debounceKey names one camera and one kind of event.
type debounceKey struct{ camera, kind string }

// Debouncer remembers the current occurrence of every camera and kind.
// It is kept in memory: after a restart the next event leads. Safe for
// use from several goroutines.
type Debouncer struct {
	mu    sync.Mutex
	byKey map[debounceKey]*Occurrence
}

// NewDebouncer returns a debouncer that knows of no occurrence.
func NewDebouncer() *Debouncer {
	return &Debouncer{byKey: map[debounceKey]*Occurrence{}}
}

// Repeat reports whether an event of typeID at cameraID that arrived at
// `at` belongs to the occurrence already started for that camera and
// kind. If so it counts the event in (Last becomes the later of Last and
// at, Repeats goes up) and returns a copy of the occurrence. It answers
// false, and forgets an occurrence that is over, when Debounced(typeID)
// is false, when there is no occurrence, when at is Quiet or more after
// Last, or when at is Longest or more after First. It never starts one.
func (d *Debouncer) Repeat(cameraID, typeID string, at time.Time) (Occurrence, bool) {
	key := debounceKey{cameraID, typeID}
	d.mu.Lock()
	defer d.mu.Unlock()
	o := d.byKey[key]
	if o == nil {
		return Occurrence{}, false
	}
	if !Debounced(typeID) || at.Sub(o.Last) >= Quiet || at.Sub(o.First) >= Longest {
		delete(d.byKey, key)
		return Occurrence{}, false
	}
	if at.After(o.Last) {
		o.Last = at
	}
	o.Repeats++
	return *o, true
}

// Start begins an occurrence led by eventID, replacing any earlier one
// for that camera and kind. It does nothing when Debounced(typeID) is
// false.
func (d *Debouncer) Start(cameraID, typeID, eventID string, at time.Time) {
	if !Debounced(typeID) {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.byKey[debounceKey{cameraID, typeID}] = &Occurrence{Leader: eventID, First: at, Last: at}
}

// Forget drops every occurrence led by one of the given events, so the
// next event of that camera and kind is looked at afresh. It is for an
// occurrence whose leader the assistant never gave an answer about (the
// call failed, or was never made). An occurrence that another event has
// started since is left alone.
func (d *Debouncer) Forget(leaders ...string) {
	if len(leaders) == 0 {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for key, o := range d.byKey {
		for _, id := range leaders {
			if o.Leader == id {
				delete(d.byKey, key)
				break
			}
		}
	}
}
