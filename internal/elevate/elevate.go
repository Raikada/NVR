// Package elevate says what recorder activity may be shown to the AI
// assistant without a person asking, and when a repeat of the same
// thing is not shown again.
package elevate

import (
	"github.com/bluenviron/mediamtx/internal/labels"
	"github.com/bluenviron/mediamtx/internal/store"
)

// Event reports whether an event is more than motion, so that it may be
// put to the assistant on the recorder's own initiative. It is: every
// event type except plain motion and a camera going offline or coming
// back (store.FootageEventInteresting), and never an event the assistant
// made itself (source store.EventSourceAI), so the assistant cannot
// trigger itself.
func Event(typeID, source string) bool {
	return source != store.EventSourceAI && store.FootageEventInteresting(typeID)
}

// RaisingObjects counts the entries of seg.Objects that are things an
// event is raised for (labels.Raises; for a label the table does not
// have: kind person, vehicle or animal). A moved chair or bottle is on
// the record so it can be searched, and is not counted.
func RaisingObjects(seg *store.FootageSegment) int {
	if seg == nil {
		return 0
	}
	n := 0
	for _, o := range seg.Objects {
		if _, known := labels.Of(o.Label); known {
			if labels.Raises(o.Label) {
				n++
			}
			continue
		}
		switch o.Kind {
		case labels.KindPerson, labels.KindVehicle, labels.KindAnimal:
			n++
		}
	}
	return n
}

// Footage reports whether a segment's record is footage the assistant
// may be shown without being asked: its class is interesting, and it is
// so because local detection followed a moving person, vehicle or
// animal, or a bag, a knife or a bat (RaisingObjects), or because of an
// event that passes Event.
// elevatedEvents is how many events in the segment's span pass Event.
// Class motion, quiet and unknown are never elevated. A segment that is
// interesting only because the assistant spoke in it is not elevated.
func Footage(seg *store.FootageSegment, elevatedEvents int) bool {
	return seg != nil && seg.Class == store.FootageInteresting &&
		(RaisingObjects(seg) > 0 || elevatedEvents > 0)
}
