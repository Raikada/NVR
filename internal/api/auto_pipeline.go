// Package api: the auto investigations worker.
//
// The pipeline turns camera events into incidents and moves each
// incident through triage and, when it scores high enough, an
// investigation. Its parts never wait on one another:
//
//	bus -> pump -> grouper -> triage queue -> triager -> investigation queue -> investigators (2)
//	                             ^
//	               housekeeper (audit anomalies)
//
// The pump only copies events off the bus, so slow model calls cannot
// fill the bus's buffer. The grouper picks the events that count and groups
// events into incidents; it touches the database but never a model.
// Only an event that reports more than motion counts (elevate.Event,
// and under it the fixed list autoEventKinds), and a camera that keeps
// reporting the same kind of event starts one incident, not one for
// every event: its repeats are debounced (elevate.Debouncer).
// The triager makes one model call per incident. Investigations are
// the slow part and at most two run at once. Neither queue ever makes
// the step before it wait: a full one gives up an entry instead.
//
// Closing cases nobody reviewed and pruning the triage log do not
// belong to the worker: they go on while it is switched off (see
// RunAutoUpkeep).
//
// Time comes from a clock that tests replace, and the worker is woken
// by ticks rather than sleeping until a deadline, so a test can move
// the clock and tick.
package api //nolint:revive

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/elevate"
	"github.com/bluenviron/mediamtx/internal/events"
	"github.com/bluenviron/mediamtx/internal/logger"
	"github.com/bluenviron/mediamtx/internal/notifications"
	"github.com/bluenviron/mediamtx/internal/store"
)

const (
	// autoEventQueueSize is the pump's own buffer between the bus and
	// the grouper.
	autoEventQueueSize = 1024
	// autoTriageQueueMax is how many incidents may wait for triage.
	// When one more arrives the oldest is dropped: a recent incident
	// is worth more than a stale one.
	autoTriageQueueMax = 32
	// autoInvestigationQueueMax is how many scored incidents may wait
	// for one of the investigators. When one more arrives the one with
	// the lowest score is given up.
	autoInvestigationQueueMax = 16
	// autoInvestigators is how many investigations run at once.
	autoInvestigators = 2
	// autoCatchUp is how far back a starting worker looks for events
	// it was not running for.
	autoCatchUp = 10 * time.Minute
	// autoMaxIncidentEvents bounds one incident. A camera that fires
	// every second for the whole window says nothing more with its
	// five hundredth event than with its two hundredth.
	autoMaxIncidentEvents = 200

	autoAnomalyEvery = 15 * time.Minute
	// autoAnomalyOverlap is how far each audit check reaches back into
	// the stretch the last one covered, for entries written late. The
	// dedupe key keeps an anomaly seen twice from entering twice.
	autoAnomalyOverlap    = time.Minute
	autoExpiryEvery       = time.Hour
	autoPruneEvery        = 24 * time.Hour
	autoUpkeepTick        = time.Minute
	autoAssistantRecheck  = 30 * time.Second
	autoTickEvery         = time.Second
	autoSnapshotWait      = 10 * time.Second
	autoInvestigationTime = 10 * time.Minute
	// autoWriteTimeout bounds a database write made after the worker
	// was told to stop, when its own context is already cancelled.
	autoWriteTimeout = 5 * time.Second
)

// autoPipeline is the auto investigations worker and what outlives a
// run of it: the settings, and what the card's status shows.
type autoPipeline struct {
	api *API

	// Seams. Tests replace them before the pipeline is started.

	// now is the clock.
	now func() time.Time
	// newTicker returns the channel that wakes the grouper and the
	// housekeeper, and a function that stops it.
	newTicker func() (<-chan time.Time, func())
	// snapshotWait is how long triage waits for the cameras' snapshots
	// of an incident's events to be stored.
	snapshotWait time.Duration
	// investigationTimeout bounds one investigation.
	investigationTimeout time.Duration
	// subscribe returns the camera events; nil uses the API's events
	// service.
	subscribe func() (<-chan events.Event, func())
	// notify queues a case notification; nil uses the API's dispatcher.
	notify func(ctx context.Context, n notifications.CaseNotice) (int, error)
	// judge writes a triage score onto an event; nil uses the API's
	// events service.
	judge func(ctx context.Context, eventID string, j events.Judgement) (*events.Event, error)

	mu       sync.Mutex
	settings autoSettings
	run      *autoRun
	// lastDone is closed when the most recent run has stopped
	// completely. A new run waits for it, so two never write at once.
	lastDone chan struct{}
	// problem is why the worker cannot do its job, for the card.
	problem string
}

var (
	autoPipelinesMu sync.Mutex
	// autoPipelines holds the pipeline of each API, for the upkeep
	// loop, which runs whether or not the card is switched on and has
	// to know whether the worker is running.
	autoPipelines = map[*API]*autoPipeline{}
)

func newAutoPipeline(a *API) *autoPipeline {
	p := &autoPipeline{
		api: a,
		now: time.Now,
		newTicker: func() (<-chan time.Time, func()) {
			t := time.NewTicker(autoTickEvery)
			return t.C, t.Stop
		},
		snapshotWait:         autoSnapshotWait,
		investigationTimeout: autoInvestigationTime,
	}
	autoPipelinesMu.Lock()
	autoPipelines[a] = p
	autoPipelinesMu.Unlock()
	return p
}

// autoRunning reports whether this API's auto investigations worker is
// running.
func (a *API) autoRunning() bool {
	autoPipelinesMu.Lock()
	p := autoPipelines[a]
	autoPipelinesMu.Unlock()
	if p == nil {
		return false
	}
	running, _ := p.snapshot()
	return running
}

// autoRun is one run of the worker, from switching on to switching
// off.
type autoRun struct {
	p      *autoPipeline
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}

	events      chan events.Event
	triage      *autoTriageQueue
	investigate *autoInvestigationQueue
	// house wakes the housekeeper.
	house chan struct{}

	// group is the incident being collected. Only the grouper touches
	// it.
	group *autoGroup
	// skip holds the events already in a stored incident when the run
	// started; catching up must not triage them again.
	skip map[string]bool
	// unasked holds the events in skip whose incident ended without a
	// score. They are not triaged again, but they start no occurrence
	// either: the assistant gave no answer about them.
	unasked map[string]bool
	// debounce remembers, per camera and kind of event, the occurrence
	// that already started an incident, so its repeats start no other.
	// It begins empty with the run. The grouper keeps it; triage only
	// forgets the occurrences of an incident that got no score.
	debounce *elevate.Debouncer
	// again holds the events whose incident got no answer from the
	// assistant (it was not stored, was dropped, or its triage failed).
	// An event is one occurrence, so the camera's next report joins the
	// same event instead of making a new one; for these events that
	// report is taken as if the event were new, so a failure does not
	// silence the camera for as long as the event lasts. againMu guards
	// it: the pump reads it, the grouper and the triager write it.
	againMu sync.Mutex
	again   map[string]bool

	// assistantOn caches whether the AI assistant is switched on, for
	// the per-event check.
	assistantOn atomic.Bool

	// admit serialises finding the case an incident belongs with and
	// creating a new one, so two incidents about the same thing do
	// not each open a case.
	admit sync.Mutex
	// caseBusy marks the cases an investigator is working on: two
	// investigations must not write the same case's summary at the
	// same time. casePending holds, per such case, the incidents that
	// arrived for it meanwhile; its investigator takes them next.
	// taken holds the incidents an investigation continued after a stop
	// finished although another investigator was handed them: the
	// stored conversation had been briefed with them. Their copy still
	// in the queue is dropped when its turn comes. caseMu guards all
	// three.
	caseMu      sync.Mutex
	caseBusy    map[string]bool
	casePending map[string][]*store.AIIncident
	taken       map[string]bool

	// receivedEvents counts the reports the pump has taken off the
	// bus: handed on, left out because they only joined an event that
	// is already there, or dropped. droppedEvents counts those it had
	// no room for.
	receivedEvents atomic.Int64
	// started is closed once the run is subscribed to the events and
	// has closed what the run before it left. A test waits for it, so
	// what it publishes next is not lost to a run still starting.
	started       chan struct{}
	droppedEvents atomic.Int64
	// housekeptAt is the clock time, in nanoseconds, of the last
	// housekeeping pass that finished.
	housekeptAt atomic.Int64
}

// autoGroup is the incident being collected.
type autoGroup struct {
	// first is when its first event arrived; the window runs from it.
	first  time.Time
	events []events.Event
	seen   map[string]bool
	// more counts events past autoMaxIncidentEvents.
	more int
	// led holds the events of this group that started an occurrence.
	led []string
}

// autoTriageQueue is the bounded queue of incidents waiting for
// triage. Unlike a channel it can give up its oldest entry.
type autoTriageQueue struct {
	mu    sync.Mutex
	items []*store.AIIncident
	max   int
	wake  chan struct{}
}

func newAutoTriageQueue(max int) *autoTriageQueue {
	return &autoTriageQueue{max: max, wake: make(chan struct{}, 1)}
}

// push adds an incident and never blocks. When the queue is full it
// returns the oldest one, which it has dropped to make room.
func (q *autoTriageQueue) push(in *store.AIIncident) (dropped *store.AIIncident) {
	q.mu.Lock()
	if len(q.items) >= q.max {
		dropped = q.items[0]
		q.items = q.items[1:]
	}
	q.items = append(q.items, in)
	q.mu.Unlock()
	select {
	case q.wake <- struct{}{}:
	default:
	}
	return dropped
}

func (q *autoTriageQueue) pop() *store.AIIncident {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.items) == 0 {
		return nil
	}
	in := q.items[0]
	q.items = q.items[1:]
	return in
}

// autoInvestigationQueue is the bounded queue of scored incidents
// waiting for an investigator. It never makes triage wait.
type autoInvestigationQueue struct {
	mu    sync.Mutex
	items []*store.AIIncident
	max   int
	wake  chan struct{}
}

func newAutoInvestigationQueue(max int) *autoInvestigationQueue {
	return &autoInvestigationQueue{max: max, wake: make(chan struct{}, 1)}
}

func (q *autoInvestigationQueue) signal() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

// push adds a scored incident and never blocks. When the queue is
// over its size it gives up the incident with the lowest score, the
// longest-waiting one among equals, and returns it. That can be the
// one just added.
func (q *autoInvestigationQueue) push(in *store.AIIncident) (dropped *store.AIIncident) {
	q.mu.Lock()
	q.items = append(q.items, in)
	if len(q.items) > q.max {
		low := 0
		for i, it := range q.items {
			if *it.Score < *q.items[low].Score {
				low = i
			}
		}
		dropped = q.items[low]
		q.items = append(q.items[:low:low], q.items[low+1:]...)
	}
	q.mu.Unlock()
	q.signal()
	return dropped
}

// pop returns the incident that has waited longest, or nil. With more
// waiting it wakes the next investigator.
func (q *autoInvestigationQueue) pop() *store.AIIncident {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.items) == 0 {
		return nil
	}
	in := q.items[0]
	q.items = q.items[1:]
	if len(q.items) > 0 {
		q.signal()
	}
	return in
}

// ---- switching on and off ---------------------------------------------

// start switches the pipeline on with the settings, or hands a running
// one its new settings. A running worker keeps the incident it is
// collecting and everything queued; each step reads the settings when
// it runs.
func (p *autoPipeline) start(s autoSettings) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.settings = s
	if p.run != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &autoRun{
		p: p, ctx: ctx, cancel: cancel, done: make(chan struct{}), started: make(chan struct{}),
		events:      make(chan events.Event, autoEventQueueSize),
		triage:      newAutoTriageQueue(autoTriageQueueMax),
		investigate: newAutoInvestigationQueue(autoInvestigationQueueMax),
		house:       make(chan struct{}, 1),
		skip:        map[string]bool{},
		unasked:     map[string]bool{},
		debounce:    elevate.NewDebouncer(),
		again:       map[string]bool{},
		caseBusy:    map[string]bool{},
		casePending: map[string][]*store.AIIncident{},
		taken:       map[string]bool{},
	}
	prev := p.lastDone
	p.run, p.lastDone, p.problem = r, r.done, ""
	go r.main(prev)
}

// stop switches the pipeline off. It cancels model calls in flight and
// returns at once; the run finishes on its own (see wait).
func (p *autoPipeline) stop() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.run != nil {
		p.run.cancel()
		p.run = nil
	}
}

// wait blocks until the most recent run has stopped completely, or the
// context ends. With no run there is nothing to wait for.
func (p *autoPipeline) wait(ctx context.Context) error {
	p.mu.Lock()
	done := p.lastDone
	p.mu.Unlock()
	if done == nil {
		return nil
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *autoPipeline) current() autoSettings {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.settings
}

// snapshot returns what the card's status shows: whether the worker
// is running, and why it cannot do its job if it cannot.
func (p *autoPipeline) snapshot() (running bool, problem string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.run != nil, p.problem
}

func (p *autoPipeline) setProblem(msg string) {
	p.mu.Lock()
	p.problem = msg
	p.mu.Unlock()
}

// location is the recorder's time zone (system setting "timezone"),
// the zone of every time shown to a model or put in a title.
func (p *autoPipeline) location(ctx context.Context) *time.Location {
	if p.api.Store != nil {
		if s, err := p.api.Store.SystemSettings.Get(ctx, "timezone"); err == nil && s != nil && s.Value != "" {
			if loc, err := time.LoadLocation(s.Value); err == nil {
				return loc
			}
		}
	}
	return time.Local
}

func (p *autoPipeline) log(level logger.Level, format string, args ...any) {
	p.api.Log(level, "auto investigations: "+format, args...)
}

// ---- one run ------------------------------------------------------------

// writeCtx is for a database write that must happen even though the
// run was told to stop: saying how an incident ended.
func (r *autoRun) writeCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(r.ctx), autoWriteTimeout)
}

// setState records how far an incident got. It is written even when
// the run is stopping.
func (r *autoRun) setState(id, state, outcome, caseID string) {
	ctx, cancel := r.writeCtx()
	defer cancel()
	if err := r.p.api.Store.AIIncidents.SetState(ctx, id, state, outcome, caseID); err != nil &&
		!errors.Is(err, store.ErrAIIncidentNotFound) {
		r.p.log(logger.Warn, "incident %s: its state could not be stored: %v", id, err)
	}
}

func (r *autoRun) main(prev <-chan struct{}) {
	defer close(r.done)
	p := r.p
	if prev != nil {
		// The run before this one may still be writing how its
		// incidents ended.
		select {
		case <-prev:
		case <-r.ctx.Done():
			// Still wait: it was cancelled too and ends promptly, and
			// "done" must mean nothing of this pipeline is running.
			<-prev
		}
	}
	if r.ctx.Err() != nil || p.api.Store == nil {
		return
	}

	// The assistant's conversations the last run of the recorder left
	// unfinished are settled first, so an investigation taken up below
	// finds its conversation as recovery leaves it. A failure here is
	// not the end: each investigation asks for it again.
	if err := p.api.aiRecoverOnce(r.ctx); err != nil && r.ctx.Err() == nil {
		p.log(logger.Warn, "conversations cut off by the last stop could not be settled yet: %v", err)
	}

	// Whatever was waiting or under investigation when the recorder
	// last stopped was not finished by anyone. The recent ones are
	// taken up again; the rest stay failed.
	if _, err := p.api.Store.AIIncidents.FailUnfinished(r.ctx, autoRestartOutcome); err != nil {
		p.log(logger.Warn, "unfinished incidents could not be closed: %v", err)
	}
	r.resumeUnfinished()

	subscribe := p.subscribe
	if subscribe == nil && p.api.EventsService != nil {
		subscribe = p.api.EventsService.Subscribe
	}
	var bus <-chan events.Event
	if subscribe != nil {
		var unsubscribe func()
		// Subscribed before catching up, so no event falls between.
		bus, unsubscribe = subscribe()
		defer unsubscribe()
	} else {
		p.setProblem("Camera events are not available on this recorder, so only audit anomalies are triaged.")
	}
	r.refreshAssistant()

	ticks, stopTicks := p.newTicker()
	defer stopTicks()
	// From here an event that is published reaches this run, and the
	// incidents left by the last one have been closed.
	close(r.started)

	var wg sync.WaitGroup
	spawn := func(f func()) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f()
		}()
	}
	if bus != nil {
		spawn(func() { r.pump(bus) })
	}
	spawn(func() { r.grouper(ticks) })
	spawn(r.triager)
	for i := 0; i < autoInvestigators; i++ {
		spawn(r.investigator)
	}
	spawn(r.housekeeper)
	wg.Wait()

	// Stopped. Nothing else is writing incidents now; what was left
	// waiting says so, and the next start has nothing to guess.
	ctx, cancel := r.writeCtx()
	defer cancel()
	if _, err := p.api.Store.AIIncidents.FailUnfinished(ctx, autoStoppedOutcome); err != nil {
		p.log(logger.Warn, "unfinished incidents could not be closed: %v", err)
	}
}

// resumeUnfinished puts back in the queues the recent incidents that a
// stop or a restart cut short: the one that was still being collected,
// those waiting for triage, and those scored and waiting for, or in
// the middle of, an investigation. A routine restart must not cost
// more than a crash would. Only incidents as recent as the events a
// start catches up on are taken up; older ones stay failed, because an
// investigation of something from hours ago would arrive as a
// surprise. Finished incidents are never touched, so nothing runs
// twice.
func (r *autoRun) resumeUnfinished() {
	p := r.p
	list, err := p.api.Store.AIIncidents.ReopenFailed(r.ctx, p.now().Add(-2*autoCatchUp),
		autoStoppedOutcome, autoRestartOutcome)
	if err != nil {
		if r.ctx.Err() == nil {
			p.log(logger.Warn, "unfinished incidents could not be taken up again: %v", err)
		}
		return
	}
	for _, in := range list {
		if in.Score != nil && *in.Score >= autoThreshold {
			r.queueForInvestigation(in)
		} else {
			r.queueForTriage(in)
		}
	}
}

// judgeEvent writes what the assistant made of an event onto the
// event, where the event list shows it. It is a note on something
// already decided: when it cannot be written (the event was removed
// since, the database is busy) that is logged and nothing else
// changes.
//
// judge is a test's stand-in for the events service; nil uses the
// service.
func (a *API) judgeEvent(
	ctx context.Context, judge func(context.Context, string, events.Judgement) (*events.Event, error),
	eventID string, j events.Judgement,
) {
	if eventID == "" || j.Summary == "" {
		return
	}
	if judge == nil {
		if a.EventsService == nil {
			return
		}
		judge = a.EventsService.Judge
	}
	if _, err := judge(ctx, eventID, j); err != nil {
		a.Log(logger.Warn, "the assistant's judgement could not be stored on event %s: %v", eventID, err)
	}
}

// forget ends the occurrences these events started, and marks the
// events to be asked about again at their next report: the assistant
// gave no answer about them.
func (r *autoRun) forget(eventIDs ...string) {
	r.debounce.Forget(eventIDs...)
	r.againMu.Lock()
	for _, id := range eventIDs {
		r.again[id] = true
	}
	r.againMu.Unlock()
}

// askAgain says whether an event is marked by forget.
func (r *autoRun) askAgain(eventID string) bool {
	r.againMu.Lock()
	defer r.againMu.Unlock()
	return r.again[eventID]
}

// pump copies events from the bus to the worker's own queue. It never
// blocks: with the queue full the event is dropped and counted. The
// bus also carries news about events that are already there. A new
// event and one that was given a higher type (motion that turned out
// to be a person) go on. Another report joining an event goes no
// further, unless nobody answered about that event the first time
// (see forget); the assistant's own judgement being attached never
// does.
func (r *autoRun) pump(bus <-chan events.Event) {
	for {
		select {
		case <-r.ctx.Done():
			return
		case ev, ok := <-bus:
			if !ok {
				return
			}
			switch ev.Change {
			case events.Judged:
				continue
			case events.Recognised, events.Talked:
				// A name put on an event, or a line of the spoken
				// conversation on it, is not a report: nothing is
				// triaged or investigated because of it.
				continue
			case events.Repeated:
				if !r.askAgain(ev.ID) {
					// A report, so it is counted, but it goes no further.
					r.receivedEvents.Add(1)
					continue
				}
				// Nobody answered about this event the first time: its
				// next report is put forward like a new event.
			}
			select {
			case r.events <- ev:
			default:
				if r.droppedEvents.Add(1) == 1 {
					r.p.log(logger.Warn, "events are arriving faster than they can be grouped; some are not triaged")
				}
			}
			r.receivedEvents.Add(1)
		}
	}
}

// ---- grouping ---------------------------------------------------------

// autoEventAt is the moment an event counts as happening for the
// window: when the recorder received it. A camera's own clock can be
// hours off. An event that was just given a higher type counts from
// when it became what it is: the motion it began as was nothing to
// act on. One that another report just joined counts from that report.
func autoEventAt(ev *events.Event) time.Time {
	switch {
	case ev.Change == events.Upgraded && !ev.UpdatedAt.IsZero():
		return ev.UpdatedAt
	case ev.Change == events.Repeated && !ev.LastAt.IsZero():
		return ev.LastAt
	}
	if !ev.ReceivedAt.IsZero() {
		return ev.ReceivedAt
	}
	return ev.OccurredAt
}

// autoKeeps says whether an event may start or join an incident: it
// is one of the fixed kinds, and it passes the rule every unasked call
// to the assistant goes by (more than motion, and not made by the
// assistant itself).
func autoKeeps(ev *events.Event) bool {
	return ev.ID != "" && ev.CameraID != "" && autoEventKinds[ev.TypeID] && elevate.Event(ev.TypeID, ev.Source)
}

func (r *autoRun) grouper(ticks <-chan time.Time) {
	r.catchUp()
	for {
		select {
		case <-r.ctx.Done():
			r.abandonGroup()
			return
		case ev := <-r.events:
			r.handleEvent(&ev)
		case <-ticks:
			// Events that arrived before this tick are taken first:
			// one that belongs to the incident must not find it
			// closed because the tick happened to be picked first.
			r.drainEvents()
			r.closeGroupIfDue()
			select {
			case r.house <- struct{}{}:
			default:
			}
		}
	}
}

func (r *autoRun) drainEvents() {
	for {
		select {
		case ev := <-r.events:
			r.handleEvent(&ev)
		default:
			return
		}
	}
}

// catchUp feeds the grouper the events of the last ten minutes that
// are in no incident yet: the ones that arrived while the recorder
// was restarting. Events of an incident that a stop cut short are not
// among them: that incident itself is taken up again (see
// resumeUnfinished). Older ones are left alone; an investigation of
// something from hours ago would arrive as a surprise.
//
// The events of the elevate.Longest before those ten minutes are read
// too, only to learn which occurrences were going on: an event that
// was debounced as a repeat before the restart is still a repeat
// after it, also when the event that led its occurrence is older than
// ten minutes.
func (r *autoRun) catchUp() {
	p := r.p
	now := p.now()
	since := now.Add(-autoCatchUp)
	primeFrom := since.Add(-elevate.Longest)
	// An incident is stored after its events arrive, so looking back
	// that much further finds every incident that holds one of them,
	// with room for a camera whose clock is ahead.
	known, err := p.api.Store.AIIncidents.List(r.ctx, store.AIIncidentFilter{NotBefore: primeFrom.Add(-autoCatchUp)})
	if err != nil {
		p.log(logger.Warn, "recent incidents could not be read: %v", err)
		return
	}
	for _, in := range known {
		unasked := in.State == store.AIIncidentFailed && in.Score == nil
		for _, id := range in.EventIDs {
			r.skip[id] = true
			if unasked {
				r.unasked[id] = true
				// Its next report is asked about (see forget).
				r.againMu.Lock()
				r.again[id] = true
				r.againMu.Unlock()
			}
		}
	}
	kinds := make([]string, 0, len(autoEventKinds))
	for kind := range autoEventKinds {
		kinds = append(kinds, kind)
	}
	rows, _, err := p.api.Store.Events.List(r.ctx, store.ListEventsFilter{From: primeFrom, TypeIDs: kinds, Limit: 500})
	if err != nil {
		p.log(logger.Warn, "recent events could not be read: %v", err)
		return
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].ReceivedAt.Before(rows[j].ReceivedAt) })
	for _, row := range rows {
		ev := &events.Event{
			ID: row.ID, CameraID: row.CameraID, TypeID: row.TypeID, Source: row.Source,
			OccurredAt: row.OccurredAt, ReceivedAt: row.ReceivedAt, Severity: row.Severity,
		}
		if row.ReceivedAt.Before(since) && row.OccurredAt.Before(since) {
			r.primeWith(ev)
			continue
		}
		r.handleEvent(ev)
	}
}

// primeWith counts an event from before the catch-up window toward the
// occurrences that were going on, and starts no incident with it. An
// event of a stored incident continues or starts its occurrence, as it
// did when it arrived; any other only continues one.
func (r *autoRun) primeWith(ev *events.Event) {
	if !autoKeeps(ev) || r.unasked[ev.ID] {
		return
	}
	at := autoEventAt(ev)
	if _, ok := r.debounce.Repeat(ev.CameraID, ev.TypeID, at); !ok && r.skip[ev.ID] {
		r.debounce.Start(ev.CameraID, ev.TypeID, ev.ID, at)
	}
}

// handleEvent takes one event into the incident being collected, or
// starts one with it. A repeat (the same kind of event on the same
// camera within elevate.Quiet of the last one, for at most
// elevate.Longest) may join an incident that is being collected, where
// it is context for the one triage call that incident costs anyway,
// but it never starts one: no incident, no triage call, no
// investigation. The event itself stays in the events table. A
// doorbell press is never a repeat.
//
// An occurrence stands for something the assistant gave an answer
// about. When the incident its leader is in is not stored, or ends
// without a score, the occurrence is forgotten (see closeGroup,
// queueForTriage and failTriage) and the camera's next event leads.
func (r *autoRun) handleEvent(ev *events.Event) {
	if !autoKeeps(ev) {
		return
	}
	at := autoEventAt(ev)
	if ev.Change == events.Repeated {
		// Only a report of an event nobody answered about gets here
		// (see pump). It is no longer an event that a stored incident
		// already covers.
		delete(r.skip, ev.ID)
		delete(r.unasked, ev.ID)
	}
	if r.skip[ev.ID] {
		// Already in a stored incident. It still counts toward its
		// occurrence, so after a restart its repeats are not triaged as
		// new; unless that incident got no score.
		if !r.unasked[ev.ID] {
			r.primeWith(ev)
		}
		return
	}
	if !r.assistantOn.Load() {
		return
	}
	_, repeat := r.debounce.Repeat(ev.CameraID, ev.TypeID, at)
	if r.group != nil && !at.Before(r.group.first.Add(autoIncidentWindow)) {
		// The event belongs to the next incident; the tick that would
		// have closed this one has not come yet.
		r.closeGroup()
	}
	if r.group == nil {
		if repeat {
			// A repeat never starts an incident.
			return
		}
		r.group = &autoGroup{first: at, seen: map[string]bool{}}
	}
	g := r.group
	if !repeat {
		r.debounce.Start(ev.CameraID, ev.TypeID, ev.ID, at)
		g.led = append(g.led, ev.ID)
	}
	if g.seen[ev.ID] {
		// Caught up from the store and then delivered by the bus.
		return
	}
	g.seen[ev.ID] = true
	r.againMu.Lock()
	delete(r.again, ev.ID)
	r.againMu.Unlock()
	if len(g.events) >= autoMaxIncidentEvents {
		g.more++
		return
	}
	g.events = append(g.events, *ev)
}

func (r *autoRun) closeGroupIfDue() {
	if r.group != nil && !r.p.now().Before(r.group.first.Add(autoIncidentWindow)) {
		r.closeGroup()
	}
}

// incidentOf builds the stored form of a group.
func (g *autoGroup) incident(now time.Time) *store.AIIncident {
	in := &store.AIIncident{
		ID: uuid.NewString(), Kind: store.AIIncidentKindEvents, State: store.AIIncidentPending, CreatedAt: now.UTC(),
	}
	sort.SliceStable(g.events, func(i, j int) bool { return g.events[i].OccurredAt.Before(g.events[j].OccurredAt) })
	cams, kinds := map[string]bool{}, map[string]bool{}
	for i := range g.events {
		ev := &g.events[i]
		at := ev.OccurredAt
		if at.IsZero() {
			at = autoEventAt(ev)
		}
		if in.StartedAt.IsZero() || at.Before(in.StartedAt) {
			in.StartedAt = at.UTC()
		}
		if at.After(in.EndedAt) {
			in.EndedAt = at.UTC()
		}
		in.EventIDs = append(in.EventIDs, ev.ID)
		if !cams[ev.CameraID] {
			cams[ev.CameraID] = true
			in.CameraIDs = append(in.CameraIDs, ev.CameraID)
		}
		if !kinds[ev.TypeID] {
			kinds[ev.TypeID] = true
			in.EventKinds = append(in.EventKinds, ev.TypeID)
		}
	}
	return in
}

// closeGroup stores the incident being collected and queues it for
// triage.
func (r *autoRun) closeGroup() {
	g := r.group
	r.group = nil
	if g == nil || len(g.events) == 0 {
		return
	}
	in := g.incident(r.p.now())
	if err := r.p.api.Store.AIIncidents.Insert(r.ctx, in); err != nil {
		r.p.log(logger.Warn, "an incident of %d events could not be stored: %v", len(g.events), err)
		// Nobody will look at it, so what follows is not a repeat.
		r.forget(g.led...)
		return
	}
	r.queueForTriage(in)
}

// abandonGroup stores the incident being collected when the run stops
// before its window ended, so the triage log shows it was seen and a
// start soon after takes it up again.
func (r *autoRun) abandonGroup() {
	g := r.group
	r.group = nil
	if g == nil || len(g.events) == 0 {
		return
	}
	in := g.incident(r.p.now())
	in.State, in.Outcome = store.AIIncidentFailed, autoStoppedOutcome
	ctx, cancel := r.writeCtx()
	defer cancel()
	if err := r.p.api.Store.AIIncidents.Insert(ctx, in); err != nil {
		r.p.log(logger.Warn, "an incident of %d events could not be stored: %v", len(g.events), err)
	}
}

func (r *autoRun) queueForTriage(in *store.AIIncident) {
	if dropped := r.triage.push(in); dropped != nil {
		r.forget(dropped.EventIDs...)
		r.setState(dropped.ID, store.AIIncidentFailed,
			fmt.Sprintf("Dropped before triage: more than %d incidents were waiting, and newer ones go first.", autoTriageQueueMax), "")
	}
}

// queueForInvestigation hands a scored incident to the investigators
// without waiting for them. With too many already waiting, the one
// with the lowest score is not investigated, and says so.
func (r *autoRun) queueForInvestigation(in *store.AIIncident) {
	if dropped := r.investigate.push(in); dropped != nil {
		r.setState(dropped.ID, store.AIIncidentFailed, fmt.Sprintf(
			"Scored %d, but not investigated: more than %d incidents were waiting for an investigation, and the higher scores go first.",
			*dropped.Score, autoInvestigationQueueMax), "")
	}
}

// ---- workers --------------------------------------------------------------

func (r *autoRun) triager() {
	for {
		in := r.triage.pop()
		if in == nil {
			select {
			case <-r.ctx.Done():
				return
			case <-r.triage.wake:
			}
			continue
		}
		if r.ctx.Err() != nil {
			// Left pending; the end of the run says why.
			return
		}
		r.triageIncident(in)
	}
}

func (r *autoRun) investigator() {
	for {
		in := r.investigate.pop()
		if in == nil {
			select {
			case <-r.ctx.Done():
				return
			case <-r.investigate.wake:
			}
			continue
		}
		if r.ctx.Err() != nil {
			// Left as it is; the end of the run says why.
			return
		}
		r.investigateIncident(in)
	}
}

// ---- housekeeping -----------------------------------------------------------

func (r *autoRun) refreshAssistant() {
	enabled, _, err := r.p.api.aiAssistantSettings(r.ctx)
	r.assistantOn.Store(err == nil && enabled)
}

// autoUpkeep remembers when the two passes of upkeep last ran.
type autoUpkeep struct {
	lastExpiry, lastPrune time.Time
}

// autoUpkeepPass closes the automatic cases nobody reviewed in 14
// days, at most once an hour, and prunes the triage log, at most once
// a day. Each is done on the first pass. Every pass also closes the
// investigations the recorder stopped in the middle of that nobody
// took up again.
func (a *API) autoUpkeepPass(ctx context.Context, now time.Time, st *autoUpkeep) {
	if st.lastExpiry.IsZero() || now.Sub(st.lastExpiry) >= autoExpiryEvery {
		st.lastExpiry = now
		olderThan := now.Add(-autoHoldDays * 24 * time.Hour)
		if n, err := a.closeExpiredReviews(ctx, olderThan); err != nil {
			if ctx.Err() == nil {
				a.Log(logger.Warn, "auto investigations: unreviewed cases could not all be closed: %v", err)
			}
		} else if n > 0 {
			a.Log(logger.Info, "auto investigations: closed %d case(s) nobody reviewed in %d days", n, autoHoldDays)
		}
	}
	if st.lastPrune.IsZero() || now.Sub(st.lastPrune) >= autoPruneEvery {
		st.lastPrune = now
		if _, err := a.pruneAIIncidents(ctx, now); err != nil && ctx.Err() == nil {
			a.Log(logger.Warn, "auto investigations: the triage log could not be pruned: %v", err)
		}
	}
	a.autoCloseOrphans(ctx, now)
}

// autoCloseOrphans finishes, without a model, every investigation the
// recorder stopped in the middle of that nobody took up again: its
// stored conversation is interrupted and has been quiet for longer
// than the window in which it would have been continued. The case gets
// the answer as far as it went and says that it stopped early; nobody
// is notified, because nobody finished looking.
//
// While the worker runs and an incident of the case is still waiting,
// the conversation is left alone: the worker will reach it and decides
// then whether to continue it or to start afresh.
func (a *API) autoCloseOrphans(ctx context.Context, now time.Time) {
	if a.Store == nil || a.aiRecoverOnce(ctx) != nil {
		return
	}
	list, err := a.Store.AIConversations.List(ctx)
	if err != nil {
		return
	}
	running := a.autoRunning()
	for _, c := range list {
		if ctx.Err() != nil {
			return
		}
		if c.Kind != store.AIConvInvestigation || c.State != store.AIConvInterrupted || c.JobKey == "" ||
			a.aiHarness().isLive(c.ID) || now.Sub(c.UpdatedAt) <= aiResumeWindow {
			continue
		}
		if err := a.autoCloseOrphan(ctx, c, running); err != nil && ctx.Err() == nil {
			a.Log(logger.Warn, "auto investigations: an investigation that stopped could not be closed (%s): %v", c.JobKey, err)
		}
	}
}

func (a *API) autoCloseOrphan(ctx context.Context, c *store.AIConversation, running bool) error {
	caseID := c.JobKey
	incidents, err := a.Store.AIIncidents.ListByCase(ctx, caseID)
	if err != nil {
		return err
	}
	var waiting []*store.AIIncident
	for _, in := range incidents {
		if in.State == store.AIIncidentPending || in.State == store.AIIncidentInvestigating {
			waiting = append(waiting, in)
		}
	}
	if running && len(waiting) > 0 {
		return nil
	}
	stopped, errLine := autoStoppedOf(c.TurnEnded), ""
	if c.TurnEnded == "" {
		stopped, errLine = autoNotTakenUp, autoNotTakenUp
	}
	if err := a.saveStoredInvestigation(ctx, c, errLine); err != nil {
		return err
	}
	if stopped != "" {
		by := autoCaseCaller(c.Model, c.CorrelationID)
		by.ItemID = autoStoppedEarlyID(c.ID)
		_, err := a.addCaseItem(ctx, caseID, defs.CaseItemCreate{Kind: defs.CaseItemNote, Text: autoStoppedEarlyNote(stopped)}, by)
		switch {
		case err == nil, errors.Is(err, store.ErrCaseNotFound), errors.Is(err, store.ErrCaseClosed):
			// A case that is gone or closed takes no note.
		default:
			return err
		}
	}
	for _, in := range waiting {
		if err := a.Store.AIIncidents.SetState(ctx, in.ID, store.AIIncidentCaseOpened, autoOrphanOutcome, caseID); err != nil &&
			!errors.Is(err, store.ErrAIIncidentNotFound) {
			return err
		}
	}
	a.aiEndStored(ctx, c, "abandoned")
	return nil
}

// RunAutoUpkeep closes automatic cases nobody reviewed and prunes the
// triage log for as long as the recorder runs, whether or not auto
// investigations is switched on: a case it opened must not keep its
// footage for ever because the card was switched off afterwards. It
// blocks until ctx ends.
func (a *API) RunAutoUpkeep(ctx context.Context) {
	if a.Store == nil {
		<-ctx.Done()
		return
	}
	var st autoUpkeep
	tick := time.NewTicker(autoUpkeepTick)
	defer tick.Stop()
	for {
		a.autoUpkeepPass(ctx, time.Now(), &st)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// housekeeper does the worker's own work that follows the clock rather
// than an event: the audit check every 15 minutes, also done once when
// the run starts. It runs apart from the grouper because the audit
// check reads the whole audit log.
func (r *autoRun) housekeeper() {
	p := r.p
	var lastAssistant, lastAnomaly time.Time
	for {
		now := p.now()
		if lastAssistant.IsZero() || now.Sub(lastAssistant) >= autoAssistantRecheck {
			lastAssistant = now
			r.refreshAssistant()
		}
		switch {
		case lastAnomaly.IsZero():
			lastAnomaly = now
			r.checkAnomalies(now.Add(-autoAnomalyEvery), now)
		case now.Sub(lastAnomaly) >= autoAnomalyEvery:
			from := lastAnomaly.Add(-autoAnomalyOverlap)
			lastAnomaly = now
			r.checkAnomalies(from, now)
		}
		r.housekeptAt.Store(now.UnixNano())
		select {
		case <-r.ctx.Done():
			return
		case <-r.house:
		}
	}
}

// autoAnomalyKey identifies an audit anomaly across checks: its kind
// and the audit entries behind it. An anomaly with no entries (a
// camera going offline comes from events; checkAnomalies leaves it
// out) is told apart by its camera and moment.
func autoAnomalyKey(a *defs.AuditAnomaly) string {
	ids := append([]string(nil), a.EntryIDs...)
	sort.Strings(ids)
	if len(ids) == 0 {
		ids = []string{a.CameraID, a.OccurredAt.UTC().Format(time.RFC3339)}
	}
	sum := sha256.Sum256([]byte(string(a.Kind) + "\n" + strings.Join(ids, "\n")))
	return hex.EncodeToString(sum[:])
}

// checkAnomalies runs the audit check over a stretch of the log and
// makes an incident of each anomaly not seen before.
func (r *autoRun) checkAnomalies(from, to time.Time) {
	p := r.p
	if !r.assistantOn.Load() {
		return
	}
	found, err := p.api.auditAnomalies(r.ctx, from, to)
	if err != nil {
		if r.ctx.Err() == nil {
			p.log(logger.Warn, "the audit log could not be checked for anomalies: %v", err)
		}
		return
	}
	for i := range found.Items {
		item := &found.Items[i]
		// What the AI did is never a reason for the AI to investigate:
		// its own entries would otherwise feed it for ever.
		if item.ActorKind == string(defs.AuditActorKindAI) {
			continue
		}
		// "Camera went offline" is built from nothing but
		// camera-offline events, which are never shown to the assistant
		// unasked (elevate.Event): a camera that drops in and out would
		// otherwise be triaged every 15 minutes. The anomaly still
		// appears in the audit analysis a person, or the assistant when
		// asked, reads.
		if item.Kind == defs.AuditAnomalyCameraOffline {
			continue
		}
		raw, err := json.Marshal(item)
		if err != nil {
			continue
		}
		in := &store.AIIncident{
			ID: uuid.NewString(), Kind: store.AIIncidentKindAudit, State: store.AIIncidentPending,
			StartedAt: item.OccurredAt.UTC(), EndedAt: item.OccurredAt.UTC(),
			AnomalyJSON: string(raw), DedupeKey: autoAnomalyKey(item), CreatedAt: p.now().UTC(),
		}
		if item.CameraID != "" {
			in.CameraIDs = []string{item.CameraID}
		}
		isNew, err := p.api.Store.AIIncidents.InsertIfNew(r.ctx, in)
		if err != nil {
			p.log(logger.Warn, "an audit anomaly could not be stored: %v", err)
			continue
		}
		if isNew {
			r.queueForTriage(in)
		}
	}
}
