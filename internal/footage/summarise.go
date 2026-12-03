package footage

import (
	"sort"
	"time"

	"github.com/bluenviron/mediamtx/internal/labels"
	"github.com/bluenviron/mediamtx/internal/store"
)

// SummaryInput is what a segment's record is made from.
type SummaryInput struct {
	CameraID string
	Path     string
	Start    time.Time
	End      time.Time
	Final    bool
	Minutes  []store.FootageMinute // rows of [minute(Start), minuteCeil(End))
	Events   []store.FootageEvent  // of [Start, End)
}

// minuteOf is the minute a time falls in; minuteCeil is the first
// minute that starts at or after it.
func minuteOf(t time.Time) int64   { return t.Unix() / 60 }
func minuteCeil(t time.Time) int64 { return (t.Unix() + 59) / 60 }

// minuteMoving reports whether a moving object was followed in a minute.
func minuteMoving(m *store.FootageMinute) bool {
	for _, o := range m.Objects {
		if len(o.IDs) > 0 {
			return true
		}
	}
	return false
}

// objectRaises reports whether an object on a minute's row is a thing
// an event is raised for (labels.Raises). A row may hold a label the
// table does not have; it then goes by the kind stored with it: a
// person, a vehicle or an animal is.
func objectRaises(label, kind string) bool {
	if _, known := labels.Of(label); known {
		return labels.Raises(label)
	}
	switch kind {
	case labels.KindPerson, labels.KindVehicle, labels.KindAnimal:
		return true
	}
	return false
}

// minuteRaising reports whether a moving object that an event is raised
// for was followed in a minute. Only such a minute makes footage
// interesting: a chair that was moved is noted, and no more.
func minuteRaising(m *store.FootageMinute) bool {
	for label, o := range m.Objects {
		if len(o.IDs) > 0 && objectRaises(label, o.Kind) {
			return true
		}
	}
	return false
}

// minuteActive reports whether a watched minute had movement: a moving
// object, two pictures with motion, or one picture with motion at a
// camera watched by keyframes only. One stray picture among many is
// noise.
func minuteActive(m *store.FootageMinute) bool {
	if m.Samples < 1 {
		return false
	}
	if minuteMoving(m) || m.MotionSamples >= 2 {
		return true
	}
	return m.MotionSamples == 1 && m.Samples <= sparsePictures
}

// kindRank orders the kinds of one minute: a person says more than a
// vehicle, a vehicle more than an animal, an animal more than a thing.
func kindRank(kind string) int {
	switch kind {
	case labels.KindPerson:
		return 0
	case labels.KindVehicle:
		return 1
	case labels.KindAnimal:
		return 2
	case labels.KindObject:
		return 3
	}
	return 4
}

// minuteKind is the kind a minute is named after: the highest kind
// among its moving objects that an event is raised for.
func minuteKind(m *store.FootageMinute) string {
	best := ""
	for label, o := range m.Objects {
		if len(o.IDs) == 0 || o.Kind == "" || !objectRaises(label, o.Kind) {
			continue
		}
		if best == "" || kindRank(o.Kind) < kindRank(best) ||
			(kindRank(o.Kind) == kindRank(best) && o.Kind < best) {
			best = o.Kind
		}
	}
	if best == "" {
		return store.FootageMotionEventType
	}
	return best
}

func sortCounts(c []store.FootageCount) {
	sort.Slice(c, func(i, j int) bool {
		if c[i].Count != c[j].Count {
			return c[i].Count > c[j].Count
		}
		return c[i].Label < c[j].Label
	})
}

func neutral(typeID string) bool {
	for _, n := range store.FootageNeutralEventTypes {
		if typeID == n {
			return true
		}
	}
	return false
}

// Summarise is the whole rule set as a function with no side effects:
// it turns the minutes local detection reported and the events of a
// segment into the segment's record.
func Summarise(in SummaryInput) store.FootageSegment {
	seg := store.FootageSegment{
		CameraID:  in.CameraID,
		Path:      in.Path,
		StartedAt: in.Start,
		EndedAt:   in.End,
		Final:     in.Final,
		Objects:   []store.FootageCount{},
		Events:    []store.FootageCount{},
		Kinds:     []string{},
		Moments:   []store.FootageMoment{},
	}

	first, end := minuteOf(in.Start), minuteCeil(in.End)
	total := end - first
	if total < 1 {
		total = 1
		end = first + 1
	}

	// The minutes: each counted once, only those of the segment.
	rows := make([]*store.FootageMinute, 0, len(in.Minutes))
	seen := map[int64]bool{}
	for i := range in.Minutes {
		m := &in.Minutes[i]
		if m.Minute < first || m.Minute >= end || seen[m.Minute] {
			continue
		}
		seen[m.Minute] = true
		rows = append(rows, m)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Minute < rows[j].Minute })

	var (
		watched, active int
		moving          bool                           // a moving thing an event is raised for
		ids             = map[string]map[string]bool{} // label -> track ids
		labelKind       = map[string]string{}
		kinds           = map[string]bool{}
		objectMoments   []store.FootageMoment
		motionMoments   []store.FootageMoment
	)
	for _, m := range rows {
		if m.Samples < 1 {
			continue
		}
		watched++
		if !minuteActive(m) {
			continue
		}
		active++
		at := m.PeakAt
		if at.IsZero() {
			at = time.Unix(m.Minute*60, 0)
		}
		if at.Before(in.Start) {
			at = in.Start
		}
		if minuteRaising(m) {
			moving = true
			objectMoments = append(objectMoments, store.FootageMoment{At: at, What: minuteKind(m)})
		} else {
			// Movement without an object, or only of noted things.
			motionMoments = append(motionMoments, store.FootageMoment{At: at, What: store.FootageMotionEventType})
		}
		// Every moving thing is listed, noted ones too: that is what
		// makes "chair" searchable.
		for label, o := range m.Objects {
			if len(o.IDs) == 0 {
				continue
			}
			if ids[label] == nil {
				ids[label] = map[string]bool{}
			}
			for _, id := range o.IDs {
				ids[label][id] = true
			}
			if o.Kind != "" {
				if labelKind[label] == "" {
					labelKind[label] = o.Kind
				}
				kinds[o.Kind] = true
			}
		}
	}

	seg.WatchedPct = int(int64(watched) * 100 / total)
	if seg.WatchedPct > 100 {
		seg.WatchedPct = 100
	}
	if watched > 0 {
		seg.MotionPct = (active*100 + watched - 1) / watched
	}
	seg.ActiveMinutes = active

	for label, set := range ids {
		seg.Objects = append(seg.Objects, store.FootageCount{Label: label, Kind: labelKind[label], Count: len(set)})
	}
	sortCounts(seg.Objects)

	// The events.
	var (
		interestingEvent, motionEvent bool
		counts                        = map[string]int{}
		eventMoments                  []store.FootageMoment
	)
	events := append([]store.FootageEvent(nil), in.Events...)
	sort.SliceStable(events, func(i, j int) bool { return events[i].OccurredAt.Before(events[j].OccurredAt) })
	for _, ev := range events {
		if neutral(ev.TypeID) {
			continue
		}
		counts[ev.TypeID]++
		kinds[ev.TypeID] = true
		if store.FootageEventInteresting(ev.TypeID) {
			interestingEvent = true
			eventMoments = append(eventMoments, store.FootageMoment{At: ev.OccurredAt, What: ev.TypeID})
		} else {
			motionEvent = true
			motionMoments = append(motionMoments, store.FootageMoment{At: ev.OccurredAt, What: store.FootageMotionEventType})
		}
	}
	for typeID, n := range counts {
		seg.Events = append(seg.Events, store.FootageCount{Label: typeID, Count: n})
	}
	sortCounts(seg.Events)

	if active > 0 || motionEvent {
		kinds[store.FootageMotionEventType] = true
	}
	for k := range kinds {
		if k != "" {
			seg.Kinds = append(seg.Kinds, k)
		}
	}
	sort.Strings(seg.Kinds)

	// The class: the first rule that fits. Too little watched comes
	// before "motion" and "quiet", so footage nobody looked at is never
	// called empty.
	switch {
	case interestingEvent || moving:
		seg.Class = store.FootageInteresting
	case int64(watched)*100 < watchedEnough*total:
		seg.Class = store.FootageUnknown
	case motionEvent || active > 0:
		seg.Class = store.FootageMotion
	default:
		seg.Class = store.FootageQuiet
	}

	sort.SliceStable(motionMoments, func(i, j int) bool { return motionMoments[i].At.Before(motionMoments[j].At) })
	seg.Moments = pickMoments(eventMoments, objectMoments, motionMoments)
	return seg
}

// pickMoments chooses at most maxMoments from the ranks, the first rank
// first. Each rank is in time order.
func pickMoments(ranks ...[]store.FootageMoment) []store.FootageMoment {
	chosen := []store.FootageMoment{}
	for _, rank := range ranks {
		places := maxMoments - len(chosen)
		if places <= 0 {
			break
		}
		var keep []store.FootageMoment
		for _, c := range rank {
			if nearAny(chosen, c.At) || nearAny(keep, c.At) {
				continue
			}
			keep = append(keep, c)
		}
		if n := len(keep); n > places {
			spread := make([]store.FootageMoment, 0, places)
			for i := 0; i < places; i++ {
				spread = append(spread, keep[i*n/places])
			}
			keep = spread
		}
		chosen = append(chosen, keep...)
	}
	sort.SliceStable(chosen, func(i, j int) bool { return chosen[i].At.Before(chosen[j].At) })
	return chosen
}

func nearAny(moments []store.FootageMoment, at time.Time) bool {
	for _, m := range moments {
		d := at.Sub(m.At)
		if d < 0 {
			d = -d
		}
		if d < momentGap {
			return true
		}
	}
	return false
}
