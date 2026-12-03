// Package track follows what the detector finds at one camera from
// picture to picture and decides when that is an event. It is plain Go
// and has no clock of its own: every time comes from the caller, so it
// is tested without waiting.
package track

import (
	"math"
	"sort"
	"strconv"
	"time"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/labels"
)

// The kinds of thing local detection follows, which are also the types
// of the events it raises. What each of the detector's labels counts as
// is in package labels and nowhere else.
const (
	KindPerson  = labels.KindPerson
	KindVehicle = labels.KindVehicle
	KindAnimal  = labels.KindAnimal
	KindObject  = labels.KindObject
)

// Fixed constants; none of them is a setting.
const (
	// A detection joins a track at this overlap or more, or when the
	// centres are closer than this share of the larger box diagonal.
	matchIoU        = 0.3
	matchDiagonals  = 0.6
	sparseMatchIoU  = 0.1
	sparseDiagonals = 1.5

	// A track the detector no longer finds is dropped once it was last
	// found longer ago than this. The long time is for a track the
	// detector has found standing still; one that only looks still
	// because the scene stopped moving gets the short one.
	lostAfter           = 2 * time.Second
	sparseLostAfter     = 6 * time.Second
	stationaryLostAfter = 35 * time.Second

	// One object the model reports under two labels of one family (a
	// pickup as both car and truck) is one detection: of two boxes
	// with different labels of the same family that overlap this much,
	// the one with the lower score is left out.
	sameObjectIoU = 0.5
	// All tracks of a camera are dropped when it has sent nothing for
	// this long.
	silenceAfter = 10 * time.Second

	// Stationary: the centre has stayed within
	// max(stationaryMinRadius, stationaryRadius x diagonal) of where
	// it settled for stationaryAfter.
	stationaryAfter     = 10 * time.Second
	stationaryMinRadius = 0.02
	stationaryRadius    = 0.2

	// Confirmed: this many matches and a median score, over the last
	// scoreWindow, of confirmScore or more.
	confirmMatches       = 3
	sparseConfirmMatches = 2
	confirmScore         = 0.55
	scoreWindow          = 10

	// What was already there when detection started is "initial".
	initialWindow = 5 * time.Second
	// A stationary track that was dropped is remembered this long, so
	// the same parked car found again is initial too.
	rememberDropped = 10 * time.Minute
	refoundIoU      = 0.5
	maxRemembered   = 64

	// An initial track, or one that stood for restBeforeSpell, raises
	// an event once its centre has moved max(moveMin, moveDiagonals x
	// its first diagonal).
	moveMin         = 0.05
	moveDiagonals   = 0.5
	restBeforeSpell = 60 * time.Second

	// At most one event per camera and family (labels.Family) in this
	// time.
	eventGap = 10 * time.Second

	// A better picture replaces the event's once, when the track ends
	// or this long after the event, whichever is first.
	betterAfter = 30 * time.Second
	// A box this close to the picture's edge is probably cut off.
	edgeMargin  = 0.005
	edgePenalty = 0.7
)

// KindOf returns the kind a model's label counts as (person, vehicle,
// animal or object), or "" for a label that is not followed.
func KindOf(label string) string { return labels.KindOf(label) }

// Detection is one thing the detector found in a picture.
type Detection struct {
	Label string
	Score float64
	Box   [4]float64 // x, y, width, height as fractions of the picture
}

// Picture is what the worker reported about one examined picture.
type Picture struct {
	At         time.Time
	Motion     bool
	Inferred   bool // the detector ran on it
	Detections []Detection
	JPEG       []byte // the picture itself, when the worker attached it
}

// Event is an event that is due.
type Event struct {
	// Seq names the event in a later Better.
	Seq uint64
	At  time.Time
	// Kind is the event's type: person, vehicle, animal, or object for
	// a bag, a knife or a bat (Object.Label says which).
	Kind    string
	Object  defs.DetectedObject
	Others  []defs.DetectedObject // what else is followed at that moment
	Picture []byte                // the track's best picture so far; may be empty
}

// Better is a better picture of the object of an earlier event. There
// is at most one per event.
type Better struct {
	Seq     uint64
	Picture []byte
}

// Out is what a step produced.
type Out struct {
	Events []Event
	Better []Better
}

type scored struct {
	score float64
	label string
}

type point struct{ x, y float64 }

type track struct {
	id   string
	kind string
	// family is what the track may be matched with (labels.Family) and
	// raises whether it can raise an event at all. Both are fixed when
	// the track is made.
	family string
	raises bool

	box     [4]float64
	score   float64
	recent  []scored // the last scoreWindow matches
	matches int

	firstAt time.Time
	// lastMatch is when the detector last found it; lastSeen also
	// moves on pictures without motion, where it is held in place.
	lastMatch time.Time
	lastSeen  time.Time
	firstPos  point
	firstDiag float64

	// anchor is where it settled; it moves when the track leaves it.
	anchor          point
	anchorSince     time.Time
	stationary      bool
	stationarySince time.Time
	// stoodFound: the detector has found it since it became
	// stationary, so it really is standing there. A picture without
	// motion can make a track stationary too, but that alone does not
	// show it is still there.
	stoodFound bool
	// missing: the detector's last run on this camera did not find it.
	// It is then no longer held in place by pictures without motion.
	missing bool

	initial bool
	// eventDone: this spell of activity has had its event, or lost it
	// to the gap between events.
	eventDone bool
	// A track that stood long enough and left its place: it starts a
	// new spell once it is restMoved from restPos.
	leftRest bool
	restPos  point
	// spellOpen: a new spell began, so the initial rule no longer
	// holds the event back.
	spellOpen bool

	best      []byte
	bestValue float64
	// The event waiting for a better picture, if any.
	pendingSeq   uint64
	pendingAt    time.Time
	pendingValue float64 // the value of the picture the event went out with
	pending      bool
}

type dropped struct {
	family string
	box    [4]float64
	at     time.Time
}

// Camera follows the objects at one camera. It is not safe for
// concurrent use.
type Camera struct {
	prefix string
	sparse bool

	nextID  uint64
	nextSeq uint64
	tracks  []*track

	firstResult time.Time // zero: nothing received since it started or fell silent
	lastResult  time.Time
	lastEvent   map[string]time.Time // by family
	remembered  []dropped
}

// New returns a tracker for one camera. prefix starts every track id.
// sparse is the mode for a camera that sends keyframes only.
func New(prefix string, sparse bool) *Camera {
	return &Camera{prefix: prefix, sparse: sparse, lastEvent: map[string]time.Time{}}
}

// LastResult is the time of the last picture fed; zero when there has
// been none since the camera started or fell silent.
func (c *Camera) LastResult() time.Time { return c.lastResult }

func centre(b [4]float64) point { return point{b[0] + b[2]/2, b[1] + b[3]/2} }

func diagonal(b [4]float64) float64 { return math.Hypot(b[2], b[3]) }

func distance(a, b point) float64 { return math.Hypot(a.x-b.x, a.y-b.y) }

func iou(a, b [4]float64) float64 {
	x1 := math.Max(a[0], b[0])
	y1 := math.Max(a[1], b[1])
	x2 := math.Min(a[0]+a[2], b[0]+b[2])
	y2 := math.Min(a[1]+a[3], b[1]+b[3])
	if x2 <= x1 || y2 <= y1 {
		return 0
	}
	inter := (x2 - x1) * (y2 - y1)
	union := a[2]*a[3] + b[2]*b[3] - inter
	if union <= 0 {
		return 0
	}
	return inter / union
}

func touchesEdge(b [4]float64) bool {
	return b[0] <= edgeMargin || b[1] <= edgeMargin ||
		b[0]+b[2] >= 1-edgeMargin || b[1]+b[3] >= 1-edgeMargin
}

func pictureValue(d Detection) float64 {
	v := d.Score * math.Sqrt(math.Max(0, d.Box[2]*d.Box[3]))
	if touchesEdge(d.Box) {
		v *= edgePenalty
	}
	return v
}

func (c *Camera) thresholds() (minIoU, diagonals float64, lost time.Duration, confirm int) {
	if c.sparse {
		return sparseMatchIoU, sparseDiagonals, sparseLostAfter, sparseConfirmMatches
	}
	return matchIoU, matchDiagonals, lostAfter, confirmMatches
}

func (t *track) medianScore() float64 {
	if len(t.recent) == 0 {
		return 0
	}
	s := make([]float64, len(t.recent))
	for i, r := range t.recent {
		s[i] = r.score
	}
	sort.Float64s(s)
	n := len(s)
	if n%2 == 1 {
		return s[n/2]
	}
	return (s[n/2-1] + s[n/2]) / 2
}

// label is the word most of the recent matches used; between equals,
// the latest. A car the model sometimes calls a truck stays a car.
func (t *track) label() string {
	counts := map[string]int{}
	best, bestN := "", 0
	for i := len(t.recent) - 1; i >= 0; i-- {
		l := t.recent[i].label
		counts[l]++
	}
	for i := len(t.recent) - 1; i >= 0; i-- {
		l := t.recent[i].label
		if counts[l] > bestN {
			best, bestN = l, counts[l]
		}
	}
	return best
}

func (c *Camera) confirmed(t *track) bool {
	_, _, _, need := c.thresholds()
	return t.matches >= need && t.medianScore() >= confirmScore
}

func (t *track) moveNeeded() float64 { return math.Max(moveMin, moveDiagonals*t.firstDiag) }

func (t *track) object() defs.DetectedObject {
	return defs.DetectedObject{
		TrackID:     t.id,
		Label:       t.label(),
		Kind:        t.kind,
		Score:       t.score,
		Box:         t.box,
		Stationary:  t.stationary,
		SeenSeconds: int(t.lastSeen.Sub(t.firstAt) / time.Second),
	}
}

// Objects lists what is being followed: the confirmed tracks, oldest
// first. It is never nil.
func (c *Camera) Objects() []defs.DetectedObject {
	out := []defs.DetectedObject{}
	for _, t := range c.tracks {
		if c.confirmed(t) {
			out = append(out, t.object())
		}
	}
	return out
}

func (c *Camera) others(than *track) []defs.DetectedObject {
	var out []defs.DetectedObject
	for _, t := range c.tracks {
		if t != than && c.confirmed(t) {
			out = append(out, t.object())
		}
	}
	return out
}

// flush hands over the better picture an event is waiting for, if the
// track has one, and stops the wait.
func (t *track) flush(out *Out) {
	if !t.pending {
		return
	}
	t.pending = false
	if len(t.best) > 0 && t.bestValue > t.pendingValue {
		out.Better = append(out.Better, Better{Seq: t.pendingSeq, Picture: t.best})
	}
}

func (c *Camera) drop(t *track, at time.Time, out *Out) {
	t.flush(out)
	// Only a track that can raise is remembered: the memory serves the
	// "initial" rule alone, and a noted thing never uses it, so chairs
	// and plants that come and go must not push a parked car out.
	if t.raises && t.stationary && t.stoodFound {
		c.remembered = append(c.remembered, dropped{family: t.family, box: t.box, at: at})
		if len(c.remembered) > maxRemembered {
			c.remembered = c.remembered[len(c.remembered)-maxRemembered:]
		}
	}
}

func (c *Camera) forget(now time.Time) {
	keep := c.remembered[:0]
	for _, d := range c.remembered {
		if now.Sub(d.at) <= rememberDropped {
			keep = append(keep, d)
		}
	}
	c.remembered = keep
}

func (c *Camera) refound(family string, box [4]float64) bool {
	for _, d := range c.remembered {
		if d.family == family && iou(d.box, box) >= refoundIoU {
			return true
		}
	}
	return false
}

// silence drops everything when the camera has sent nothing for a
// while. What is seen when it comes back counts as already there.
func (c *Camera) silence(now time.Time, out *Out) {
	if c.lastResult.IsZero() || now.Sub(c.lastResult) <= silenceAfter {
		return
	}
	for _, t := range c.tracks {
		c.drop(t, c.lastResult, out)
	}
	c.tracks = nil
	c.firstResult = time.Time{}
	c.lastResult = time.Time{}
}

// lostLimit is how long after the detector last found a track it is
// kept when the detector no longer finds it.
func (c *Camera) lostLimit(t *track) time.Duration {
	if t.stationary && t.stoodFound {
		return stationaryLostAfter
	}
	_, _, lost, _ := c.thresholds()
	return lost
}

// sweep drops tracks that cannot still be there. One the detector's
// last run did not find goes once its time is up: when the scene has
// gone still the worker does not run the detector again after a run
// that found nothing, so no later picture would end it. Any other goes
// when the detector has not found it for the long time: while its last
// run found something the worker runs it at least every 10 s.
func (c *Camera) sweep(now time.Time, out *Out) {
	keep := c.tracks[:0]
	for _, t := range c.tracks {
		since := now.Sub(t.lastMatch)
		if since > stationaryLostAfter || (t.missing && since > c.lostLimit(t)) {
			c.drop(t, now, out)
			continue
		}
		keep = append(keep, t)
	}
	for i := len(keep); i < len(c.tracks); i++ {
		c.tracks[i] = nil
	}
	c.tracks = keep
}

func (c *Camera) flushDue(now time.Time, out *Out) {
	for _, t := range c.tracks {
		if t.pending && now.Sub(t.pendingAt) >= betterAfter {
			t.flush(out)
		}
	}
}

// Tick lets time pass without a picture: tracks end when the camera
// falls silent, and a waiting better picture goes out when its time
// has come.
func (c *Camera) Tick(now time.Time) Out {
	var out Out
	c.silence(now, &out)
	c.sweep(now, &out)
	c.flushDue(now, &out)
	c.forget(now)
	return out
}

// Feed takes the worker's report on one picture.
func (c *Camera) Feed(p Picture) Out {
	var out Out
	c.silence(p.At, &out)
	if c.firstResult.IsZero() {
		c.firstResult = p.At
	}
	if p.At.After(c.lastResult) {
		c.lastResult = p.At
	}
	c.forget(p.At)

	switch {
	case p.Inferred:
		c.match(p, &out)
	case !p.Motion:
		// Nothing moved, so everything the detector found on its last
		// run is where it was. What that run did not find is not held:
		// it has probably left, and sweep ends it.
		for _, t := range c.tracks {
			if !t.missing {
				c.advance(t, p.At, &out, nil, 0)
			}
		}
	}
	// A picture with motion that was not examined changes nothing.

	c.sweep(p.At, &out)
	c.flushDue(p.At, &out)
	return out
}

type pair struct {
	t, d int
	iou  float64
	dist float64
}

type candidate struct {
	Detection
	kind   string
	family string
	raises bool
}

// followed returns the detections of a picture that are followed, each
// object once. The model's own overlap filter works per label, so one
// object can come under two labels of the same family; the lower score
// of such a pair is left out. Boxes with the same label are the
// model's own decision and are all kept. Things of different families
// never hide each other: a cup on a table is a cup and a table.
func followed(detections []Detection) []candidate {
	var dets []candidate
	for _, d := range detections {
		if i, ok := labels.Of(d.Label); ok {
			dets = append(dets, candidate{d, i.Kind, labels.Family(d.Label), i.Raises})
		}
	}
	keep := dets[:0]
	for i, d := range dets {
		double := false
		for j, o := range dets {
			if i == j || o.family != d.family || o.Label == d.Label || iou(o.Box, d.Box) < sameObjectIoU {
				continue
			}
			if o.Score > d.Score || (o.Score == d.Score && j < i) {
				double = true
				break
			}
		}
		if !double {
			keep = append(keep, d)
		}
	}
	return keep
}

func (c *Camera) match(p Picture, out *Out) {
	minIoU, diagonals, _, _ := c.thresholds()
	dets := followed(p.Detections)

	var pairs []pair
	for ti, t := range c.tracks {
		for di, d := range dets {
			if d.family != t.family {
				continue
			}
			o := iou(t.box, d.Box)
			dist := distance(centre(t.box), centre(d.Box))
			reach := diagonals * math.Max(diagonal(t.box), diagonal(d.Box))
			if o >= minIoU || dist < reach {
				pairs = append(pairs, pair{ti, di, o, dist})
			}
		}
	}
	sort.SliceStable(pairs, func(i, j int) bool {
		if pairs[i].iou != pairs[j].iou {
			return pairs[i].iou > pairs[j].iou
		}
		return pairs[i].dist < pairs[j].dist
	})
	trackHas := make([]bool, len(c.tracks))
	detHas := make([]bool, len(dets))
	existing := len(c.tracks)
	for _, pr := range pairs {
		if trackHas[pr.t] || detHas[pr.d] {
			continue
		}
		trackHas[pr.t], detHas[pr.d] = true, true
		c.update(c.tracks[pr.t], dets[pr.d].Detection, p, out)
	}
	for di, d := range dets {
		if detHas[di] {
			continue
		}
		c.nextID++
		pos := centre(d.Box)
		t := &track{
			id:          c.prefix + strconv.FormatUint(c.nextID, 10),
			kind:        d.kind,
			family:      d.family,
			raises:      d.raises,
			firstAt:     p.At,
			firstPos:    pos,
			firstDiag:   diagonal(d.Box),
			anchor:      pos,
			anchorSince: p.At,
			initial:     p.At.Sub(c.firstResult) <= initialWindow || c.refound(d.family, d.Box),
		}
		c.tracks = append(c.tracks, t)
		c.update(t, d.Detection, p, out)
	}

	// Tracks the detector did not find in this picture.
	keep := c.tracks[:0]
	for ti, t := range c.tracks {
		if ti < existing && !trackHas[ti] {
			if p.At.Sub(t.lastMatch) > c.lostLimit(t) {
				c.drop(t, p.At, out)
				continue
			}
			t.missing = true
		}
		keep = append(keep, t)
	}
	for i := len(keep); i < len(c.tracks); i++ {
		c.tracks[i] = nil
	}
	c.tracks = keep
}

// update applies a matched detection to its track.
func (c *Camera) update(t *track, d Detection, p Picture, out *Out) {
	t.box = d.Box
	t.score = d.Score
	t.matches++
	t.recent = append(t.recent, scored{d.Score, d.Label})
	if len(t.recent) > scoreWindow {
		t.recent = t.recent[len(t.recent)-scoreWindow:]
	}
	t.lastMatch = p.At
	t.missing = false
	c.advance(t, p.At, out, p.JPEG, pictureValue(d))
	t.stoodFound = t.stationary
}

// advance moves a track to a new time at its present box: where it has
// settled, whether a new spell has begun, and whether an event is due.
// picture is the picture the box was found in, when there is one, and
// value how good a picture of the object it is.
func (c *Camera) advance(t *track, at time.Time, out *Out, picture []byte, value float64) {
	t.lastSeen = at
	pos := centre(t.box)

	radius := math.Max(stationaryMinRadius, stationaryRadius*diagonal(t.box))
	if distance(pos, t.anchor) > radius {
		if t.stationary && at.Sub(t.stationarySince) >= restBeforeSpell && !t.leftRest {
			t.leftRest = true
			t.restPos = t.anchor
		}
		t.stationary = false
		t.anchor = pos
		t.anchorSince = at
	} else if !t.stationary && at.Sub(t.anchorSince) >= stationaryAfter {
		t.stationary = true
		t.stationarySince = at
	}

	if t.leftRest && distance(pos, t.restPos) >= t.moveNeeded() {
		// It stood for a long time and has now gone somewhere: a new
		// spell of activity, with its own event and its own pictures.
		t.leftRest = false
		t.flush(out)
		t.spellOpen = true
		t.eventDone = false
		t.best, t.bestValue = nil, 0
	}
	if !t.raises {
		// A noted thing (a chair, a bottle) is followed and listed, but
		// it never raises an event whatever it does, so it needs no
		// picture either.
		return
	}
	if len(picture) > 0 && value > t.bestValue {
		t.best, t.bestValue = picture, value
	}

	if t.eventDone || !c.confirmed(t) {
		return
	}
	if t.initial && !t.spellOpen && distance(pos, t.firstPos) < t.moveNeeded() {
		return
	}
	t.eventDone = true
	if last, ok := c.lastEvent[t.family]; ok && at.Sub(last) < eventGap {
		// Another event of this family has just gone out for this
		// camera; this object is one of its "others".
		return
	}
	c.lastEvent[t.family] = at
	c.nextSeq++
	t.flush(out)
	t.pending = true
	t.pendingSeq = c.nextSeq
	t.pendingAt = at
	t.pendingValue = t.bestValue
	out.Events = append(out.Events, Event{
		Seq:     c.nextSeq,
		At:      at,
		Kind:    t.kind,
		Object:  t.object(),
		Others:  c.others(t),
		Picture: t.best,
	})
}
