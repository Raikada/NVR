package elevate

import "time"

// The sighting types: reports of these can be about the same thing.
const (
	TypeMotion  = "motion"
	TypePerson  = "person"
	TypeVehicle = "vehicle"
	TypeAnimal  = "animal"
	TypeObject  = "object"
)

// UpgradeWithin: a report that names a thing turns a plain motion event of
// the same camera into an event of that thing only when the motion event
// began less than this long before. Later than that, the motion was
// something else, and the named thing gets its own event.
const UpgradeWithin = 30 * time.Second

// Rank orders the sighting types: 0 not a sighting, 1 motion, 2 a named
// thing (person, vehicle, animal, object). A type never moves down.
func Rank(typeID string) int {
	switch typeID {
	case TypeMotion:
		return 1
	case TypePerson, TypeVehicle, TypeAnimal, TypeObject:
		return 2
	}
	return 0
}

// Sighting reports whether reports of this type can join an event that
// is already there.
func Sighting(typeID string) bool { return Rank(typeID) > 0 }

// SightingTypes returns the sighting types.
func SightingTypes() []string {
	return []string{TypeMotion, TypePerson, TypeVehicle, TypeAnimal, TypeObject}
}

// Open is an event that reports may still join.
type Open struct {
	ID     string
	TypeID string
	Label  string
	First  time.Time // when its first report arrived (recorder's clock)
	// Last is when the latest report of its own rank arrived: for a named
	// event the latest named report, for a motion event the latest report.
	Last time.Time
}

// Verdict is what a report is to the events already open.
type Verdict int

// The verdicts of Join.
const (
	New     Verdict = iota // the report becomes a new event
	Repeat                 // it joins open[i]; the type stays
	Upgrade                // it joins open[i], a motion event, and gives it its type
)

// Join decides what a report of typeID (and label, "" when it has none)
// that arrived at `at` is to the events open at its camera. i is -1 for New.
//
// An open event is live while at is less than Quiet after its Last and
// less than Longest after its First. Between several candidates the one
// with the latest Last wins, then the later in the slice.
//
//   - A report that is not a sighting is always New.
//   - A report that names a thing joins a live event of the same type
//     (for an object: and the same label) as a Repeat; else it upgrades a
//     live motion event that began less than UpgradeWithin before; else
//     it is New. A person while a vehicle event is open is a second event.
//   - A motion report joins a live named event, else a live motion event,
//     as a Repeat; else it is New.
func Join(open []Open, typeID, label string, at time.Time) (i int, v Verdict) {
	rank := Rank(typeID)
	if rank == 0 {
		return -1, New
	}
	live := func(o Open) bool {
		return at.Sub(o.Last) < Quiet && at.Sub(o.First) < Longest
	}
	// latest returns the live event that passes ok with the latest Last,
	// the later in the slice between equals; -1 when there is none.
	latest := func(ok func(o Open) bool) int {
		best := -1
		for k, o := range open {
			if !live(o) || !ok(o) {
				continue
			}
			if best < 0 || !o.Last.Before(open[best].Last) {
				best = k
			}
		}
		return best
	}

	if rank == 2 {
		same := latest(func(o Open) bool {
			return o.TypeID == typeID && (typeID != TypeObject || o.Label == label)
		})
		if same >= 0 {
			return same, Repeat
		}
		motion := latest(func(o Open) bool {
			return o.TypeID == TypeMotion && at.Sub(o.First) < UpgradeWithin
		})
		if motion >= 0 {
			return motion, Upgrade
		}
		return -1, New
	}

	if named := latest(func(o Open) bool { return Rank(o.TypeID) == 2 }); named >= 0 {
		return named, Repeat
	}
	if motion := latest(func(o Open) bool { return o.TypeID == TypeMotion }); motion >= 0 {
		return motion, Repeat
	}
	return -1, New
}
