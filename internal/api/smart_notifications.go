// Package api: smart notifications, the third card in the AI assistant
// section of the Extensions page.
//
// With it on, an event that would send a notification and reports
// more than motion (elevate.Event) is first shown to the assistant's
// model, which decides: send it now, hold it for a few seconds so
// related events go out as one message, or not send it. Plain motion
// and a camera going offline or coming back never reach the model:
// the dispatcher sends their notifications as usual. An event of the
// same kind on the same camera that follows within elevate.Quiet is a
// repeat: the model is not asked again and the repeat follows the
// decision made about the first one, for at most elevate.Longest. A
// doorbell press is never a repeat. This file is the card and the worker that asks the model. What
// the model is asked and how its answer is read is in
// smart_notifications_decision.go; the log of decisions is read in
// smart_notifications_log.go.
//
// The worker is never what gets a notification out. The dispatcher
// stores an event's ordinary notifications held, with the time they go
// out by themselves, and offers the event here. If this worker is
// slow, fails, is stopped or the recorder restarts, the dispatcher
// sends them unchanged when that time comes (internal/notifications,
// smart.go). An alert is late at worst, never lost.
package api //nolint:revive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bluenviron/mediamtx/internal/ai"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/detect"
	"github.com/bluenviron/mediamtx/internal/elevate"
	"github.com/bluenviron/mediamtx/internal/events"
	"github.com/bluenviron/mediamtx/internal/extensions"
	"github.com/bluenviron/mediamtx/internal/logger"
	"github.com/bluenviron/mediamtx/internal/notifications"
	"github.com/bluenviron/mediamtx/internal/store"
)

const (
	smartExtensionID = "smart_notifications"

	// aiTaskNotifications names the job: its AI actor is
	// "notifications:<model>".
	aiTaskNotifications = "notifications"

	// smartQueueSize is how many events may wait for the model. One
	// more is not taken, and its notifications go out at once.
	smartQueueSize = 64
	// smartQuiet is how long a notification the model chose to hold
	// waits for another event to join it.
	smartQuiet = 20 * time.Second
	// smartMaxHold is the longest a notification is ever held, however
	// many events keep joining it.
	smartMaxHold = 60 * time.Second
	// smartSnapshotWait is how long the worker waits for the camera's
	// snapshot of an event before asking without one.
	smartSnapshotWait = 2 * time.Second
	// smartContextWindow is how far back the model is shown what was
	// sent and what was not.
	smartContextWindow = 10 * time.Minute
	// smartGuardTurnTimeout bounds the turn in which the assistant may
	// look and act after an urgent notification.
	smartGuardTurnTimeout = 60 * time.Second
	// smartMinRemaining: an event with less than this left before its
	// notifications go out by themselves is not put to the model.
	smartMinRemaining = 2 * time.Second
	// smartAnswerMargin is how long before that moment the model call
	// is given up, so the answer can still be carried out in time.
	smartAnswerMargin = 500 * time.Millisecond
	// smartReadyEvery is how often the worker checks that the
	// assistant is still on and connected.
	smartReadyEvery = 30 * time.Second
	// smartWriteTimeout bounds a database write made after the worker
	// was told to stop.
	smartWriteTimeout = 5 * time.Second

	auditActionAINotificationSuppressed = "ai.notification.suppressed"
	auditActionAINotificationGrouped    = "ai.notification.grouped"
	auditActionAINotificationSent       = "ai.notification.sent"
	auditActionAINotificationPassed     = "ai.notification.passed"
	auditResourceSmartNotification      = "smart_notification"
	auditResourceEvent                  = "event"
)

// The reasons an event went out as an ordinary notification.
const (
	smartPassedWaited  = "Sent as usual: it waited too long for the assistant."
	smartPassedLate    = "Sent as usual: the assistant answered after the 15 second limit."
	smartPassedOff     = "Sent as usual: the AI assistant is switched off."
	smartPassedStopped = "Sent as usual: smart notifications was switched off."
)

const smartNotificationsSummary = "The assistant looks at each event that would send a notification and reports more than motion " +
	"(a person, a vehicle or an animal, or a bag, a knife or a bat, a doorbell press, a line crossing, tampering), with its " +
	"snapshot and what else has just happened, and decides: send it now, hold it for a few seconds so " +
	"related events go out as one message, or not send it. Notifications for plain motion, and for a " +
	"camera going offline or coming back, are not shown to it: they are sent as usual. When a camera " +
	"reports the same kind of event again within three minutes, the assistant is not asked again and " +
	"the repeat follows its last decision, for up to ten minutes; a doorbell press is always put to " +
	"it. Its title and summary are stored on the event, so the event list shows them. Every decision and its reason is kept in the triage log. If the assistant has not answered " +
	"within 15 seconds, or is off, the notification is sent as usual, so an alert is never lost. " +
	"Snapshots it looks at are sent to the provider you connect. Notifications about cases are not " +
	"affected."

// SmartNotificationsExtension is the smart notifications card. It
// holds a worker that runs for as long as the card is on.
type SmartNotificationsExtension struct {
	api    *API
	worker *smartWorker
}

// NewSmartNotificationsExtension returns the extension for registering
// with the extension registry, and tells the API's notification
// dispatcher to offer it events. The dispatcher must be set on the API
// first.
func NewSmartNotificationsExtension(a *API) *SmartNotificationsExtension {
	e := &SmartNotificationsExtension{api: a, worker: newSmartWorker(a)}
	if a.NotifDispatcher != nil {
		a.NotifDispatcher.SetSmartGate(e.worker)
	}
	return e
}

// Info implements extensions.Extension.
func (e *SmartNotificationsExtension) Info() extensions.Info {
	return extensions.Info{
		ID:      smartExtensionID,
		Section: defs.ExtensionSectionAIAssistant,
		Name:    "Smart notifications",
		Summary: smartNotificationsSummary,
		// On or off; there is nothing to set.
		Schema: json.RawMessage(`{"type":"object","properties":{}}`),
	}
}

// Requirements implements extensions.Extension: what auto
// investigations needs, the assistant on and a connection.
func (e *SmartNotificationsExtension) Requirements(ctx context.Context) []defs.ExtensionRequirement {
	on, conn := (&AutoInvestigationsExtension{api: e.api}).assistantRequirements(ctx)
	return []defs.ExtensionRequirement{on, conn}
}

// Apply implements extensions.Extension. It starts or stops the
// worker and returns; it does not wait for a model call in flight.
func (e *SmartNotificationsExtension) Apply(ctx context.Context, enabled bool, _ map[string]any) error {
	if !enabled {
		e.worker.stop()
		return nil
	}
	e.worker.start()
	e.worker.refresh(ctx)
	return nil
}

// Status implements extensions.Extension.
func (e *SmartNotificationsExtension) Status(ctx context.Context) defs.ExtensionStatus {
	if e.api.Store == nil {
		return defs.ExtensionStatus{State: defs.ExtensionStateError, Detail: "The recorder database is not open."}
	}
	w := e.worker
	midnight := startOfDay(w.now(), w.location(ctx))
	sent, suppressed, _ := e.api.Store.SmartNotifications.CountSince(ctx, midnight)
	status := defs.ExtensionStatus{
		State: defs.ExtensionStateRunning,
		Metrics: []defs.ExtensionMetric{
			{Label: "Sent today", Value: fmt.Sprint(sent)},
			{Label: "Not sent today", Value: fmt.Sprint(suppressed)},
		},
	}
	on, conn := (&AutoInvestigationsExtension{api: e.api}).assistantRequirements(ctx)
	switch {
	case !on.Met:
		status.State, status.Detail = defs.ExtensionStateNeedsSetup,
			"Waiting: the AI assistant is switched off, so notifications are sent as usual."
	case !conn.Met:
		status.State, status.Detail = defs.ExtensionStateNeedsSetup, "No connection to an AI provider."
	case e.api.assistantLacksModel(ctx):
		status.State, status.Detail = defs.ExtensionStateNeedsSetup,
			"No model is chosen for the AI assistant, so notifications are sent as usual. Choose one on its card."
	case !w.running():
		status.State, status.Detail = defs.ExtensionStateError, "The worker is not running."
	}
	return status
}

// smartWorker asks the model about one held event at a time. It is
// the dispatcher's SmartGate.
type smartWorker struct {
	api *API

	// Seams. Tests replace them before the worker is started.

	// now is the clock.
	now func() time.Time
	// snapshotWait, minRemaining, answerMargin and guardTimeout are the
	// constants of the same names.
	snapshotWait time.Duration
	minRemaining time.Duration
	answerMargin time.Duration
	guardTimeout time.Duration
	// tools returns the tools of the turn after an urgent
	// notification.
	tools func() []aiTool
	// judge writes a decision onto its event; nil uses the API's
	// events service.
	judge func(ctx context.Context, eventID string, j events.Judgement) (*events.Event, error)

	// ready is what Active answers: the switch is on, the assistant is
	// on and a connection exists.
	ready atomic.Bool
	// guardBusy is set while a guard turn runs: there is one at a time.
	guardBusy atomic.Bool
	guards    sync.WaitGroup

	mu  sync.Mutex
	run *smartRun
	// lastDone is closed when the most recent run has stopped
	// completely. A new run waits for it.
	lastDone chan struct{}
}

// smartRun is one run of the worker, from switching on to switching
// off.
type smartRun struct {
	ctx    context.Context
	cancel context.CancelFunc
	queue  chan notifications.SmartEvent
	done   chan struct{}
	// debounce remembers, per camera and kind, the event the model was
	// last asked about, so that its repeats are not put to the model
	// again. It lives as long as the run: after a restart or switching
	// off and on, the next event is asked about.
	debounce *elevate.Debouncer
}

// smartGuardSystem is the system prompt of the guard turn: the guard's
// prompt, and the one sentence on asking the owner. Fixed text.
const smartGuardSystem = smartGuardPrompt + "\n\n" + "One more tool, ask_owner, puts a question in the owner's inbox for them to read later. " + aiAskOwnerSentence + " Nobody answers during this turn."

func newSmartWorker(a *API) *smartWorker {
	return &smartWorker{
		api:          a,
		now:          time.Now,
		snapshotWait: smartSnapshotWait,
		minRemaining: smartMinRemaining,
		answerMargin: smartAnswerMargin,
		guardTimeout: smartGuardTurnTimeout,
		tools:        func() []aiTool { return smartGuardTools },
	}
}

// Active implements notifications.SmartGate.
func (w *smartWorker) Active() bool { return w.ready.Load() }

// Offer implements notifications.SmartGate. It takes the event unless
// the worker is stopped or its queue is full.
func (w *smartWorker) Offer(e notifications.SmartEvent) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.run == nil {
		return false
	}
	select {
	case w.run.queue <- e:
		return true
	default:
		return false
	}
}

// Sent implements notifications.SmartSentReporter: a notification the
// model chose to hold went out on the dispatcher's timer. It is
// written to the audit log like one the worker sent itself.
func (w *smartWorker) Sent(n notifications.SmartSent) {
	w.auditSent(n, n.NotificationID)
}

func (w *smartWorker) start() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.run != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &smartRun{
		ctx: ctx, cancel: cancel, done: make(chan struct{}),
		queue:    make(chan notifications.SmartEvent, smartQueueSize),
		debounce: elevate.NewDebouncer(),
	}
	prev := w.lastDone
	w.run, w.lastDone = r, r.done
	go w.main(r, prev)
}

// stop switches the worker off. It cancels a model call in flight and
// returns at once; the run finishes on its own (see wait).
func (w *smartWorker) stop() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.ready.Store(false)
	if w.run != nil {
		w.run.cancel()
		w.run = nil
	}
}

// wait blocks until the most recent run has stopped completely, or the
// context ends.
func (w *smartWorker) wait(ctx context.Context) error {
	w.mu.Lock()
	done := w.lastDone
	w.mu.Unlock()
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

func (w *smartWorker) running() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.run != nil
}

// refresh works out what Active answers. It reads the database, which
// Active itself must not do.
func (w *smartWorker) refresh(ctx context.Context) {
	if !w.running() {
		w.ready.Store(false)
		return
	}
	on, conn := (&AutoInvestigationsExtension{api: w.api}).assistantRequirements(ctx)
	ready := on.Met && conn.Met
	// Between the check and here the worker may have been stopped.
	w.mu.Lock()
	w.ready.Store(ready && w.run != nil)
	w.mu.Unlock()
}

func (w *smartWorker) location(ctx context.Context) *time.Location {
	return (&autoPipeline{api: w.api}).location(ctx)
}

func (w *smartWorker) log(level logger.Level, format string, args ...any) {
	w.api.Log(level, "smart notifications: "+format, args...)
}

// writeCtx is for a database write that must happen even though the
// run was told to stop.
func (r *smartRun) writeCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(r.ctx), smartWriteTimeout)
}

func (w *smartWorker) main(r *smartRun, prev chan struct{}) {
	defer close(r.done)
	if prev != nil {
		<-prev
	}
	ticker := time.NewTicker(smartReadyEvery)
	defer ticker.Stop()
loop:
	for {
		select {
		case <-r.ctx.Done():
			break loop
		case <-ticker.C:
			w.refresh(r.ctx)
		case e := <-r.queue:
			w.handle(r, e)
		}
	}
	// Whatever is still queued goes out now rather than at its limit.
	// Nothing more can be queued: stop took the run away under the
	// lock Offer holds.
	for {
		select {
		case e := <-r.queue:
			w.pass(r, e, "", smartPassedStopped)
		default:
			w.guards.Wait()
			return
		}
	}
}

// smartEventKind is the name of an event's type as people know it.
func smartEventKind(e *notifications.SmartEvent) string {
	if e.Type != nil && e.Type.DisplayName != "" {
		return e.Type.DisplayName
	}
	return e.Event.TypeID
}

func smartCameraName(c *store.Camera, id string) string {
	if c != nil {
		if c.DisplayName != "" {
			return c.DisplayName
		}
		if c.Name != "" {
			return c.Name
		}
	}
	return id
}

func smartActorID(model string) string {
	if model == "" {
		return aiTaskNotifications
	}
	return aiTaskNotifications + ":" + model
}

// decisionRow is the part of a decision that is the same whatever is
// decided: which event.
func smartDecisionRow(e *notifications.SmartEvent, model string) store.SmartDecision {
	return store.SmartDecision{
		EventID: e.Event.ID, CameraID: e.Event.CameraID, EventKind: e.Event.TypeID,
		OccurredAt: e.Event.OccurredAt, Model: model,
	}
}

// pass lets the event's ordinary notifications go out now and records
// why. It is written even when the run is stopping.
func (w *smartWorker) pass(r *smartRun, e notifications.SmartEvent, model, reason string) {
	reason = autoCut(reason, smartReasonRunes)
	d := smartDecisionRow(&e, model)
	d.Reason, d.DecidedAt = reason, w.now().UTC()
	ctx, cancel := r.writeCtx()
	defer cancel()
	if err := w.api.Store.SmartNotifications.Pass(ctx, &d); err != nil {
		// The held rows still go out by themselves at their limit.
		w.log(logger.Warn, "an event could not be passed on at once: %v", err)
		return
	}
	w.api.emitAudit(defs.AuditLogEntryInput{
		ActorKind:     defs.AuditActorKindAI,
		ActorID:       smartActorID(model),
		Action:        auditActionAINotificationPassed,
		Outcome:       defs.AuditOutcomeSuccess,
		ResourceKind:  auditResourceEvent,
		ResourceID:    e.Event.ID,
		CorrelationID: e.Event.ID,
		Attributes: map[string]string{
			"camera": e.Event.CameraID, "reason": reason, "on_behalf_of": autoOnBehalfOf,
		},
	})
}

// auditSent records that a combined notification went out.
func (w *smartWorker) auditSent(n notifications.SmartSent, correlationID string) {
	w.api.emitAudit(defs.AuditLogEntryInput{
		ActorKind:     defs.AuditActorKindAI,
		ActorID:       smartActorID(n.Model),
		Action:        auditActionAINotificationSent,
		Outcome:       defs.AuditOutcomeSuccess,
		ResourceKind:  auditResourceSmartNotification,
		ResourceID:    n.NotificationID,
		CorrelationID: correlationID,
		Attributes: map[string]string{
			"events": strconv.Itoa(n.Events), "targets": strconv.Itoa(n.Targets),
			"urgency": n.Urgency, "sent_by": n.SentBy, "on_behalf_of": autoOnBehalfOf,
		},
	})
}

// snapshot waits a moment for the picture of the event and returns it
// scaled down, or nil when there is none in time. wantBest says local
// detection reported into this event: it then keeps the picture in
// which it saw the thing best, a few milliseconds after the event is
// published, so the wait goes on for that one and the camera's own
// picture is used only when it has not come by the end of the wait.
func (w *smartWorker) snapshot(ctx context.Context, e *notifications.SmartEvent, actorID string, wantBest bool) []byte {
	if e.Type != nil && !e.Type.CaptureSnapshot && !wantBest {
		return nil
	}
	box := &aiToolbox{api: w.api, actorID: actorID, onBehalfOf: autoOnBehalfOf, correlationID: e.Event.ID}
	poll := min(100*time.Millisecond, max(w.snapshotWait/8, 5*time.Millisecond))
	deadline := time.Now().Add(w.snapshotWait)
	for {
		jpg, kind, _ := box.eventSnapshotJPEG(ctx, e.Event.ID)
		late := !time.Now().Before(deadline)
		if jpg != nil && (late || !wantBest || kind == detect.SnapshotKindBest) {
			// A snapshot shown to a model is footage looked at, and
			// goes in the viewing log like any other.
			box.observeFrames("ai_event_snapshot", e.Event.CameraID, e.Event.OccurredAt, e.Event.OccurredAt, 1)
			return jpg
		}
		if late {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(poll):
		}
	}
}

// eventAsStored is the event's label and trail as the events table has
// them now, which may be more than the message that brought the event
// here carried; that message's own when the row cannot be read.
func (w *smartWorker) eventAsStored(
	ctx context.Context, e *notifications.SmartEvent,
) (label string, steps []defs.EventStep, recognised *defs.EventRecognition) {
	label, steps, recognised = e.Event.Label, e.Event.Steps, e.Event.Recognised
	if row, err := w.api.Store.Events.GetByID(ctx, e.Event.ID); err == nil && row != nil {
		if row.Label != "" {
			label = row.Label
		}
		if trail := eventTrail(row); len(trail) > 0 {
			steps = trail
		}
		if row.RecognisedJSON != "" {
			var rec defs.EventRecognition
			if json.Unmarshal([]byte(row.RecognisedJSON), &rec) == nil {
				recognised = &rec
			}
		}
	}
	return label, steps, recognised
}

// smartByLocalDetection says whether local detection is among those
// who reported an event.
func smartByLocalDetection(steps []defs.EventStep) bool {
	for _, s := range steps {
		if s.By == defs.EventByLocalDetection {
			return true
		}
	}
	return false
}

// textInput gathers what the model is told about one event: the event,
// what else has just happened, and what was sent or not. known is the
// notifications it may name, id to state.
func (w *smartWorker) textInput(
	ctx context.Context, e *notifications.SmartEvent, label string, steps []defs.EventStep, now time.Time, snapshot bool,
) (smartTextInput, map[string]string) {
	st := w.api.Store
	in := smartTextInput{
		Now: now, Loc: w.location(ctx),
		Event: smartEventLine{
			ID: e.Event.ID, At: e.Event.OccurredAt, Camera: smartCameraName(e.Camera, e.Event.CameraID),
			Kind: smartEventKind(e), Label: label, Severity: e.Event.Severity,
		},
		Steps:       steps,
		Detections:  e.Detections,
		Snapshot:    snapshot,
		CameraNames: map[string]string{},
	}
	types := map[string]string{}
	name := func(id string) string {
		n, ok := in.CameraNames[id]
		if !ok {
			cam, _ := st.Cameras.GetByID(ctx, id)
			n = smartCameraName(cam, id)
			in.CameraNames[id] = n
		}
		return n
	}
	if e.Camera != nil {
		in.CameraNames[e.Camera.ID] = in.Event.Camera
	}

	// What else has just happened, oldest first. The list is asked
	// for newest first so that a busy five minutes keeps the latest.
	// Only events that report more than motion are listed: plain motion
	// and cameras going offline or coming back are not sent as context
	// either. A camera can raise hundreds of those in five minutes, so
	// the newest pages are read until enough of the others are found.
	var rows []*store.Event
	filter := store.ListEventsFilter{From: now.Add(-smartRecentEvents), Limit: smartRecentPage}
	for page := 0; page < smartRecentPages && len(rows) < smartRecentEventsMax; page++ {
		list, next, err := st.Events.List(ctx, filter)
		if err != nil {
			break
		}
		for _, row := range list {
			if row.ID != e.Event.ID && elevate.Event(row.TypeID, row.Source) && len(rows) < smartRecentEventsMax {
				rows = append(rows, row)
			}
		}
		if next == "" {
			break
		}
		filter.Cursor = next
	}
	for i := len(rows) - 1; i >= 0; i-- {
		row := rows[i]
		kind, ok := types[row.TypeID]
		if !ok {
			kind = row.TypeID
			if typ, _ := st.EventTypes.GetByID(ctx, row.TypeID); typ != nil && typ.DisplayName != "" {
				kind = typ.DisplayName
			}
			types[row.TypeID] = kind
		}
		in.Recent = append(in.Recent, smartEventLine{
			ID: row.ID, At: row.OccurredAt, Camera: name(row.CameraID), Kind: kind, Label: row.Label, Severity: row.Severity,
		})
	}

	known := map[string]string{}
	since := now.Add(-smartContextWindow)
	if list, err := st.SmartNotifications.Recent(ctx, since, smartNotificationsMax); err == nil {
		in.Notifications = list
		for _, n := range list {
			known[n.ID] = n.State
			for _, d := range n.Decisions {
				name(d.CameraID)
			}
		}
	}
	// What the model itself decided not to send. A repeat that followed
	// such a decision without the model being asked (no model on its
	// row) is left out.
	if list, err := st.SmartNotifications.ListDecisions(ctx, store.SmartDecisionFilter{
		Action: store.SmartActionSuppress, NotBefore: since,
	}); err == nil {
		for _, d := range list {
			if d.Model == "" || len(in.Suppressed) >= smartSuppressedMax {
				continue
			}
			in.Suppressed = append(in.Suppressed, d)
			name(d.CameraID)
		}
	}
	return in, known
}

// handle decides about one event.
func (w *smartWorker) handle(r *smartRun, e notifications.SmartEvent) {
	a, ctx := w.api, r.ctx
	if a.Store == nil || a.NotifDispatcher == nil {
		return
	}
	if !elevate.Event(e.Event.TypeID, e.Event.Source) {
		// The dispatcher never offers such an event. Whoever does still
		// cannot get it to a provider.
		w.pass(r, e, "", notifications.SmartPassedNotElevated)
		return
	}
	enabled, assistant, err := a.aiAssistantSettings(ctx)
	if ctx.Err() != nil {
		w.pass(r, e, "", smartPassedStopped)
		return
	}
	if err != nil || !enabled {
		w.pass(r, e, "", smartPassedOff)
		return
	}
	model, effort := aiModelFor(aiPurposeNotification, assistant)
	if model == "" {
		w.pass(r, e, "", "Sent as usual: no model is chosen for the AI assistant.")
		return
	}
	// A repeat follows the decision about the event that leads its
	// occurrence. This comes before the check for having waited too
	// long: joining needs no model time, and a repeat of something the
	// model chose not to send must not go out only because it queued.
	// The time is the recorder's clock, never the camera's.
	at := autoEventAt(&e.Event)
	if occ, ok := r.debounce.Repeat(e.Event.CameraID, e.Event.TypeID, at); ok && w.join(r, e, occ) {
		return
	}
	if e.ReleaseAt.Sub(w.now()) < w.minRemaining {
		// It queued behind slower ones. Asking now could not finish in
		// time, so it goes out at once instead of at its limit.
		w.pass(r, e, "", smartPassedWaited)
		return
	}

	// A person's face is looked for the moment the event comes in.
	// The first look is waited for, briefly, so that the decision can
	// say who it is.
	if e.Event.TypeID == elevate.TypePerson || e.Event.TypeID == eventTypeDoorbell {
		a.awaitRecognition(ctx, e.Event.ID, smartAwaitRecognition)
	}
	label, steps, recognised := w.eventAsStored(ctx, &e)
	jpg := w.snapshot(ctx, &e, smartActorID(model), smartByLocalDetection(steps))
	in, known := w.textInput(ctx, &e, label, steps, w.now(), jpg != nil)
	// Who was recognised, and what the assistant remembers about this
	// camera and the people and vehicles on file. Standing instructions
	// are not shown here: they are carried out by their own turn.
	in.Recognised = recognised
	in.Memory = a.aiMemoryBlock(ctx, aiMemoryBlockOpts{CameraIDs: []string{e.Event.CameraID}})
	var images [][]byte
	if jpg != nil {
		images = [][]byte{jpg}
	}
	timeout := e.ReleaseAt.Sub(w.now()) - w.answerMargin
	if ctx.Err() != nil {
		w.pass(r, e, model, smartPassedStopped)
		return
	}
	if timeout <= 0 {
		w.pass(r, e, model, smartPassedWaited)
		return
	}
	res, err := a.runAIStructured(ctx, aiStructuredSpec{
		Task: aiTaskNotifications, ConnectionID: assistant.ConnectionID, Model: model, Effort: effort,
		OnBehalfOf: autoOnBehalfOf, CorrelationID: e.Event.ID, ExtraAudit: map[string]string{"event": e.Event.ID},
		System: smartDecisionPrompt, Text: smartDecisionText(in), Images: images,
		Schema: smartDecisionSchema, Timeout: timeout,
	})
	if res != nil && res.Model != "" {
		model = res.Model
	}
	switch {
	case ctx.Err() != nil:
		w.pass(r, e, model, smartPassedStopped)
		return
	case errors.Is(err, ai.ErrRefused):
		w.pass(r, e, model, "Sent as usual: the provider declined to answer.")
		return
	case err != nil:
		w.pass(r, e, model, "Sent as usual: "+sentenceOf(err))
		return
	}
	dec, err := parseSmartDecision(res.JSON, known)
	if err != nil {
		w.pass(r, e, model, "Sent as usual: the assistant's reply could not be used; "+sentenceOf(err))
		return
	}

	row := smartDecisionRow(&e, model)
	row.Action, row.Urgency, row.Title, row.Summary, row.Reason = dec.Action, dec.Urgency, dec.Title, dec.Summary, dec.Reason
	// Carrying out the decision is not cancelled half way by the
	// switch being turned off.
	applyCtx, cancel := r.writeCtx()
	out, err := a.NotifDispatcher.ApplySmartDecision(applyCtx, store.SmartApply{
		Decision: row, GroupID: dec.GroupID, GroupShown: known[dec.GroupID],
		Now: w.now(), Quiet: smartQuiet, MaxHold: smartMaxHold,
	})
	cancel()
	switch {
	case errors.Is(err, store.ErrSmartLate):
		w.pass(r, e, model, smartPassedLate)
		return
	case errors.Is(err, store.ErrSmartUnknownGroup):
		w.pass(r, e, model, "Sent as usual: the notification the assistant chose no longer exists.")
		return
	case err != nil:
		w.log(logger.Warn, "a decision could not be stored: %v", err)
		w.pass(r, e, model, "Sent as usual: the assistant's decision could not be stored.")
		return
	}
	// The model decided and the decision is carried out: this event
	// leads an occurrence. Nothing that ended in a pass starts one, so
	// after a failure the next event asks again.
	r.debounce.Start(e.Event.CameraID, e.Event.TypeID, e.Event.ID, at)

	// What the model made of the event is written on the event itself,
	// so the event list shows it. This is a note on a decision already
	// carried out: when it fails, that is logged and nothing about the
	// notification changes.
	summary := dec.Summary
	if summary == "" {
		summary = dec.Reason
	}
	judgeCtx, cancelJudge := r.writeCtx()
	a.judgeEvent(judgeCtx, w.judge, e.Event.ID, events.Judgement{
		Task: defs.EventTaskNotification, Model: model, Title: dec.Title, Summary: summary, Urgency: dec.Urgency,
	})
	cancelJudge()

	actorID := res.ActorID
	base := defs.AuditLogEntryInput{
		ActorKind:     defs.AuditActorKindAI,
		ActorID:       actorID,
		Outcome:       defs.AuditOutcomeSuccess,
		ResourceKind:  auditResourceEvent,
		ResourceID:    e.Event.ID,
		CorrelationID: e.Event.ID,
	}
	switch dec.Action {
	case store.SmartActionSuppress:
		base.Action = auditActionAINotificationSuppressed
		base.Attributes = map[string]string{"camera": e.Event.CameraID, "reason": dec.Reason, "on_behalf_of": autoOnBehalfOf}
		a.emitAudit(base)
	case store.SmartActionGroup:
		base.Action = auditActionAINotificationGrouped
		base.Attributes = map[string]string{
			"camera": e.Event.CameraID, "notification_id": out.Notification.ID, "urgency": dec.Urgency,
			"reason": dec.Reason, "on_behalf_of": autoOnBehalfOf,
		}
		a.emitAudit(base)
	}
	if out.Sent != nil {
		w.auditSent(*out.Sent, e.Event.ID)
	}

	if dec.Action == store.SmartActionSendNow && dec.Urgency == store.SmartUrgencyHigh &&
		w.guardBusy.CompareAndSwap(false, true) {
		// One guard turn at a time; an urgent event that arrives
		// while one runs is still sent, it just starts no second turn.
		w.guards.Add(1)
		go func() {
			defer w.guards.Done()
			defer w.guardBusy.Store(false)
			w.guardTurn(r, e, in, dec, assistant)
		}()
	}
}

// join settles a repeat by the decision about the event that leads its
// occurrence, without asking the model: no provider call, no snapshot
// read, no viewing-log entry, and never a guard turn. A leader that was
// not sent means the repeat is not sent; one that was sent, or is
// waiting to be, takes the repeat into its notification. It answers
// false when the repeat could not be settled that way (the leader's
// decision or notification is gone), and the event is then put to the
// model like any other.
func (w *smartWorker) join(r *smartRun, e notifications.SmartEvent, occ elevate.Occurrence) bool {
	a := w.api
	lookCtx, cancelLook := r.writeCtx()
	lead, err := a.Store.SmartNotifications.GetDecision(lookCtx, occ.Leader)
	loc := w.location(lookCtx)
	cancelLook()
	if err != nil || lead == nil {
		return false
	}
	first := fmt.Sprintf("A repeat of the %s event at %s on this camera", smartEventKind(&e), occ.First.In(loc).Format("15:04:05"))
	row := smartDecisionRow(&e, "")
	in := store.SmartApply{Repeat: true, Now: w.now(), Quiet: smartQuiet, MaxHold: smartMaxHold}
	switch lead.Action {
	case store.SmartActionSuppress:
		row.Action, row.Urgency = store.SmartActionSuppress, lead.Urgency
		row.Reason = first + ", which was not sent; the assistant was not asked again."
	case store.SmartActionSendNow, store.SmartActionGroup:
		if lead.NotificationID == "" {
			return false
		}
		row.Action = store.SmartActionGroup
		row.Reason = first + "; it joins that notification and the assistant was not asked again."
		in.GroupID, in.GroupShown = lead.NotificationID, store.SmartNotificationSent
	default:
		return false
	}
	row.Reason = autoCut(row.Reason, smartReasonRunes)
	in.Decision = row

	applyCtx, cancel := r.writeCtx()
	out, err := a.NotifDispatcher.ApplySmartDecision(applyCtx, in)
	cancel()
	switch {
	case errors.Is(err, store.ErrSmartLate):
		w.pass(r, e, "", smartPassedLate)
		return true
	case errors.Is(err, store.ErrSmartUnknownGroup):
		return false
	case err != nil:
		w.log(logger.Warn, "a repeat could not be put with the decision it follows: %v", err)
		return false
	}

	entry := defs.AuditLogEntryInput{
		ActorKind:     defs.AuditActorKindAI,
		ActorID:       smartActorID(""),
		Action:        auditActionAINotificationSuppressed,
		Outcome:       defs.AuditOutcomeSuccess,
		ResourceKind:  auditResourceEvent,
		ResourceID:    e.Event.ID,
		CorrelationID: e.Event.ID,
		Attributes: map[string]string{
			"camera": e.Event.CameraID, "reason": row.Reason, "on_behalf_of": autoOnBehalfOf, "repeat_of": occ.Leader,
		},
	}
	if row.Action == store.SmartActionGroup {
		entry.Action = auditActionAINotificationGrouped
		entry.Attributes["notification_id"] = out.Notification.ID
		entry.Attributes["urgency"] = out.Notification.Urgency
	}
	a.emitAudit(entry)
	if out.Sent != nil {
		// A target the first message never reached got one now.
		w.auditSent(*out.Sent, e.Event.ID)
	}
	return true
}

// guardTurn lets the assistant look and act after an urgent
// notification, and records what it did against the decision.
func (w *smartWorker) guardTurn(
	r *smartRun, e notifications.SmartEvent, in smartTextInput, dec smartDecision, assistant aiSettings,
) {
	var mu sync.Mutex
	var did []string
	model, effort := aiModelFor(aiPurposeNotification, assistant)
	_, err := w.api.runAITask(r.ctx, aiTaskSpec{
		Task: aiTaskNotifications, ConnectionID: assistant.ConnectionID, Model: model, Effort: effort,
		System: smartGuardSystem, Brief: smartGuardBrief(in.Event, e.Event.CameraID, in.Loc, dec, in.Recognised, in.Memory),
		Tools: w.tools(), OnBehalfOf: autoOnBehalfOf, CorrelationID: e.Event.ID,
		Timeout:    w.guardTimeout,
		ExtraAudit: map[string]string{"event": e.Event.ID},
		// The turn is journaled as the guard turn of this event. It is
		// never continued: after a stop of the recorder, what it did is
		// written to the decision from the journal.
		Kind: store.AIConvGuard, JobKey: e.Event.ID,
		OnEvent: func(ev defs.AIChatEvent) {
			if ev.Type != defs.AIChatEventTool || ev.Tool == nil || ev.Tool.State != "finished" || ev.Tool.Summary == "" {
				return
			}
			// A call that failed did nothing, and its summary is only
			// the tool's name. One that failed part-way (a sentence
			// that was cut off) has a summary of the part it did, and
			// that is listed.
			if ev.Tool.Failed && ev.Tool.Summary == ev.Tool.Name {
				return
			}
			mu.Lock()
			did = append(did, autoCut(smartOneLine(ev.Tool.Summary), smartReasonRunes))
			mu.Unlock()
		},
	})
	if err != nil && r.ctx.Err() == nil {
		w.log(logger.Warn, "the turn after an urgent notification did not finish: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(did) == 0 {
		return
	}
	// What was done is recorded even when the turn was cut short.
	ctx, cancel := r.writeCtx()
	defer cancel()
	if err := w.api.Store.SmartNotifications.SetDecisionActions(ctx, e.Event.ID, did); err != nil {
		w.log(logger.Warn, "what the assistant did could not be recorded: %v", err)
	}
}
