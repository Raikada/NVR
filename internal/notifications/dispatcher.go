package notifications

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/bluenviron/mediamtx/internal/cameracred"
	"github.com/bluenviron/mediamtx/internal/elevate"
	"github.com/bluenviron/mediamtx/internal/events"
	"github.com/bluenviron/mediamtx/internal/logger"
	"github.com/bluenviron/mediamtx/internal/outbox"
	"github.com/bluenviron/mediamtx/internal/store"
)

// SubscriptionView is a denormalized join row for matching.
type SubscriptionView struct {
	ID                    string
	TargetID              string
	TargetKind            string
	EventTypeID           string
	CameraID              string
	MinSeverity           string
	QuietHoursStartMinute int
	QuietHoursEndMinute   int
}

// Dispatcher consumes the events bus, matches subscriptions, enqueues
// outbox rows, and runs the outbox processor that delivers them.
type Dispatcher struct {
	store        *store.Store
	vault        *cameracred.Vault
	events       *events.Service
	bus          <-chan events.Event
	unsub        func()
	site         SitePayload
	signURL      func(eventID, kind string) string
	httpClient   *http.Client
	mu           sync.RWMutex
	cache        []SubscriptionView
	cacheStaleAt time.Time
	logger       logger.Writer
	// fallbackBaseURL is the address used for links to the web client
	// while the external_url setting is empty. Guarded by mu.
	fallbackBaseURL string
	// sendEmail is SendEmail except in tests, which must not send mail.
	sendEmail func(ctx context.Context, s SMTPSettings, recipient, subject, htmlBody string) error
	// gate is smart notifications, when the recorder has it. Guarded
	// by mu: it is set after Run has started.
	gate SmartGate
	// detections says what local detection sees at a camera, when the
	// recorder has it. Guarded by mu like gate.
	detections DetectionSource
	// cloud is the way to the Raikada cloud, when remote access is
	// there. Guarded by mu like gate.
	cloud CloudSender
	// smartMu is held while a combined notification is read and sent
	// (the ticker, on the bus consumer) and while a decision is
	// carried out (the smart worker's goroutine). Without it the
	// ticker could send from a copy a decision has just changed.
	smartMu sync.Mutex
	// lastSmartPrune is when old decisions were last removed. Only the
	// bus consumer touches it.
	lastSmartPrune time.Time
	// deferred holds, by event id, the triage-log lines of motion events
	// that are waiting for local detection. Only the bus consumer
	// touches it. It is memory only: a restart loses a log line, never
	// a notification.
	deferred map[string]deferredPass
	// clock is time.Now except in tests.
	clock func() time.Time
	// eventTargets is the outbox's EventTargets except in tests.
	eventTargets func(ctx context.Context, eventID string) ([]string, error)
}

// DetectionSource says what local detection sees at a camera; nil JSON
// when it has nothing. It must not block.
type DetectionSource func(cameraID string, at time.Time) json.RawMessage

// SetDetectionSource gives the dispatcher local detection. From then on
// an event handed to smart notifications carries what local detection
// sees at the event's camera at the event's time. Nil takes it away.
func (d *Dispatcher) SetDetectionSource(fn DetectionSource) {
	d.mu.Lock()
	d.detections = fn
	d.mu.Unlock()
}

// detectionsFor asks the detection source about an event; nil without
// a source or when it has nothing.
func (d *Dispatcher) detectionsFor(ev events.Event) json.RawMessage {
	d.mu.RLock()
	fn := d.detections
	d.mu.RUnlock()
	if fn == nil {
		return nil
	}
	return fn(ev.CameraID, ev.OccurredAt)
}

// claimedRow is what the outbox worker needs to know about a row
// besides its payload.
type claimedRow struct {
	targetID string
	kind     string
}

// NewDispatcher wires a Dispatcher and immediately subscribes to the
// events bus. Call Run to start the bus consumer + outbox processor.
func NewDispatcher(
	st *store.Store,
	vault *cameracred.Vault,
	evs *events.Service,
	site SitePayload,
	signURL func(eventID, kind string) string,
	log logger.Writer,
) *Dispatcher {
	bus, unsub := evs.Subscribe()
	return &Dispatcher{
		store: st, vault: vault, events: evs,
		bus: bus, unsub: unsub,
		site: site, signURL: signURL,
		httpClient:   &http.Client{Timeout: 5 * time.Second},
		logger:       log,
		sendEmail:    SendEmail,
		clock:        time.Now,
		eventTargets: st.NotificationOutbox.EventTargets,
	}
}

// Run blocks until ctx is cancelled. Spins up: (a) the bus consumer
// goroutine that enqueues outbox rows on matching subscriptions; (b)
// the outbox processor that delivers them.
func (d *Dispatcher) Run(ctx context.Context) {
	go d.runBusConsumer(ctx)
	d.runOutbox(ctx)
	d.unsub()
}

func (d *Dispatcher) runBusConsumer(ctx context.Context) {
	// Held notifications and combined ones waiting to go out are in
	// the database with their times, so whatever a previous run left
	// is dealt with first, and then once a second. This runs whether
	// or not smart notifications is switched on.
	d.smartTick(ctx, time.Now())
	ticker := time.NewTicker(smartTickEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			d.smartTick(ctx, now)
		case ev, ok := <-d.bus:
			if !ok {
				return
			}
			d.handle(ctx, ev)
		}
	}
}

// UpgradeWait is how long the notification of a plain motion event waits
// for local detection to say what moved. It applies only while local
// detection is watching that camera.
const UpgradeWait = 5 * time.Second

// handle deals with one message from the events bus. A new event and an
// event that was given a higher type are notified about; another report
// joining an event, and the assistant's judgement being attached, are
// not: a target gets one message for an event.
func (d *Dispatcher) handle(ctx context.Context, ev events.Event) {
	switch ev.Change {
	case events.Created:
		d.handleEvent(ctx, ev)
	case events.Upgraded:
		d.handleUpgrade(ctx, ev)
	}
}

// watching says whether local detection is looking at a camera now: it
// is on and has examined a picture of that camera in the last seconds.
func (d *Dispatcher) watching(cameraID string, now time.Time) bool {
	d.mu.RLock()
	fn := d.detections
	d.mu.RUnlock()
	return fn != nil && len(fn(cameraID, now)) > 0
}

// eventParts loads what every notification of an event needs. ok is
// false when there is nothing to notify about.
func (d *Dispatcher) eventParts(ctx context.Context, ev events.Event) (subs []SubscriptionView, cam *store.Camera, evType *store.EventType, ok bool) {
	subs, err := d.subscriptions(ctx)
	if err != nil {
		d.logf(logger.Warn, "[notifications] load subscriptions: %v", err)
		return nil, nil, nil, false
	}
	cam, _ = d.store.Cameras.GetByID(ctx, ev.CameraID)
	evType, _ = d.store.EventTypes.GetByID(ctx, ev.TypeID)
	if cam == nil || evType == nil {
		return nil, nil, nil, false
	}
	return subs, cam, evType, true
}

// eventRows builds one outbox row per target that has a subscription
// matching the event, in the order of the subscriptions. The first
// matching subscription of a target wins: a target gets one message for
// an event however many of its subscriptions match. Targets in skip get
// none. With alsoAs set, a subscription that would match the event if
// its type were alsoAs counts as matching too.
func (d *Dispatcher) eventRows(
	ev events.Event, cam *store.Camera, evType *store.EventType,
	subs []SubscriptionView, now time.Time, skip []string, alsoAs string,
) []*store.NotificationOutboxRow {
	was := ev
	was.TypeID = alsoAs
	var rows []*store.NotificationOutboxRow
	var targets []string
	for _, sub := range subs {
		if containsString(skip, sub.TargetID) || containsString(targets, sub.TargetID) {
			continue
		}
		if !matches(sub, ev, now) && (alsoAs == "" || !matches(sub, was, now)) {
			continue
		}
		// A phone is not told of every movement: plain motion stays on
		// the recorder, and reaches the cloud only once it is known what
		// moved.
		if sub.TargetKind == TargetKindCloud && ev.TypeID == elevate.TypeMotion {
			continue
		}
		p := Build(uuid.New().String(), d.site, &ev, cam, evType)
		if d.signURL != nil {
			p.SnapshotURL = d.signURL(ev.ID, "full")
			p.ThumbnailURL = d.signURL(ev.ID, "thumb")
		}
		raw, _ := json.Marshal(p)
		rows = append(rows, &store.NotificationOutboxRow{
			ID: p.DeliveryID, TargetID: sub.TargetID, EventID: ev.ID,
			PayloadJSON: string(raw), State: "pending",
			NextAttemptAt: now, CreatedAt: now,
		})
		targets = append(targets, sub.TargetID)
	}
	return rows
}

// handleEvent queues the notifications of a new event.
func (d *Dispatcher) handleEvent(ctx context.Context, ev events.Event) {
	subs, cam, evType, ok := d.eventParts(ctx, ev)
	if !ok {
		return
	}
	now := d.clock().UTC()
	// With smart notifications on and ready, the rows of an event that
	// reports more than motion are stored held: the assistant decides
	// what becomes of them, and if it has not by releaseAt they go out
	// as they are. A bookmark or a talk is made by a person in the
	// client and is never held. Plain motion and a camera going offline
	// or coming back are never shown to the assistant (elevate.Event).
	gate := d.smartGate()
	q := queued{
		gate: gate, active: gate != nil && gate.Active(),
		personMade: ev.TypeID == "bookmark" || ev.TypeID == "talk",
		elevated:   elevate.Event(ev.TypeID, ev.Source),
	}
	q.hold = q.active && !q.personMade && q.elevated
	// A plain motion event waits a few seconds for local detection to
	// say what moved, so that the one message a target gets can say
	// "person". Only while local detection is watching that camera: with
	// it off, starting, or not seeing the camera, nothing is delayed.
	// The wait uses the held state too, so the tick releases the rows
	// when the time is up, also after a restart.
	q.wait = !q.hold && ev.TypeID == elevate.TypeMotion && d.watching(ev.CameraID, now)
	switch {
	case q.hold:
		q.releaseAt = now.Add(SmartMaxWait)
	case q.wait:
		q.releaseAt = now.Add(UpgradeWait)
	}
	for _, row := range d.eventRows(ev, cam, evType, subs, now, nil, "") {
		var err error
		if q.releaseAt.IsZero() {
			err = d.store.NotificationOutbox.Insert(ctx, row)
		} else {
			err = d.store.NotificationOutbox.InsertHeld(ctx, row, q.releaseAt)
		}
		if err != nil {
			d.logf(logger.Warn, "[notifications] enqueue: %v", err)
			continue
		}
		q.targets = append(q.targets, row.TargetID)
	}
	d.afterQueued(ctx, ev, cam, evType, q, now)
}

// handleUpgrade deals with an event that a later report gave a higher
// type (motion became a person). Targets that were already told about
// it get nothing more. For every other target the notification is built
// from the event as it now is, and takes the place of one still waiting
// to go out as motion. A target subscribed only to motion still gets
// its one message, now saying what moved. A waiting row of a target that
// no longer matches (its quiet hours began during the wait) is not
// replaced and not removed: it goes out as motion when its wait ends.
func (d *Dispatcher) handleUpgrade(ctx context.Context, ev events.Event) {
	// The log line "not shown to the assistant" was about the motion
	// event; it is no longer true.
	delete(d.deferred, ev.ID)
	done, err := d.eventTargets(ctx, ev.ID)
	if err != nil {
		// Whatever is waiting goes out by itself when its time comes.
		d.logf(logger.Warn, "[notifications] event %s was upgraded, but who was told could not be read: %v", ev.ID, err)
		return
	}
	subs, cam, evType, ok := d.eventParts(ctx, ev)
	if !ok {
		return
	}
	now := d.clock().UTC()
	rows := d.eventRows(ev, cam, evType, subs, now, done, elevate.TypeMotion)
	if len(rows) == 0 {
		// Nobody left to tell. A row still waiting (its subscription
		// stopped matching in the meantime) is left to go out as it is.
		return
	}
	gate := d.smartGate()
	q := queued{
		gate: gate, active: gate != nil && gate.Active(),
		personMade: ev.TypeID == "bookmark" || ev.TypeID == "talk",
		elevated:   elevate.Event(ev.TypeID, ev.Source),
	}
	q.hold = q.active && !q.personMade && q.elevated
	if q.hold {
		q.releaseAt = now.Add(SmartMaxWait)
	}
	if err := d.store.NotificationOutbox.ReplaceHeld(ctx, ev.ID, rows, q.releaseAt); err != nil {
		// Nothing was changed: the waiting rows go out as motion.
		d.logf(logger.Warn, "[notifications] replace the waiting notifications of event %s: %v", ev.ID, err)
		return
	}
	for _, row := range rows {
		q.targets = append(q.targets, row.TargetID)
	}
	d.afterQueued(ctx, ev, cam, evType, q, now)
}

// queued is what was decided about an event's rows while they were stored.
type queued struct {
	gate       SmartGate
	active     bool      // smart notifications is on and ready
	personMade bool      // a bookmark or a talk
	elevated   bool      // more than motion
	hold       bool      // the rows are held for the assistant
	wait       bool      // the rows are held for local detection
	releaseAt  time.Time // when held rows go out by themselves; zero: not held
	targets    []string  // the targets a row was stored for
}

// deferredPass is a triage-log line that is written once a motion
// event's wait for local detection is over.
type deferredPass struct {
	due      time.Time
	decision store.SmartDecision
}

// afterQueued does what follows storing an event's rows: the triage-log
// line for an event the assistant is not shown, or the offer to the
// assistant of one whose rows are held for it.
func (d *Dispatcher) afterQueued(ctx context.Context, ev events.Event, cam *store.Camera, evType *store.EventType, q queued, now time.Time) {
	if q.active && !q.personMade && !q.elevated && len(q.targets) > 0 {
		// The triage log says why the assistant never saw the event; a
		// failure to write that changes nothing about the notification.
		dec := store.SmartDecision{
			EventID: ev.ID, CameraID: ev.CameraID, EventKind: ev.TypeID, OccurredAt: ev.OccurredAt,
			Reason: SmartPassedNotElevated, DecidedAt: now,
		}
		if q.wait {
			// Writing it now would send the waiting rows at once (Pass
			// releases them), and it may yet become an event the
			// assistant is shown. The tick writes it when the wait ends.
			if d.deferred == nil {
				d.deferred = map[string]deferredPass{}
			}
			d.deferred[ev.ID] = deferredPass{due: q.releaseAt, decision: dec}
		} else {
			d.recordPass(ctx, &dec)
		}
	}
	if q.hold && len(q.targets) > 0 && !q.gate.Offer(SmartEvent{
		Event: ev, Camera: cam, Type: evType, TargetIDs: q.targets, ReleaseAt: q.releaseAt,
		Detections: d.detectionsFor(ev),
	}) {
		// Not taken (its queue is full, or it has just stopped): the
		// notifications go out now, as if it were off.
		if _, err := d.store.NotificationOutbox.ReleaseHeldEvent(ctx, ev.ID); err != nil {
			d.logf(logger.Warn, "[notifications] release held: %v", err)
		}
	}
}

func (d *Dispatcher) recordPass(ctx context.Context, dec *store.SmartDecision) {
	if err := d.store.SmartNotifications.Pass(ctx, dec); err != nil {
		d.logf(logger.Warn, "[notifications] record an event not shown to the assistant: %v", err)
	}
}

// writeDeferred writes the triage-log lines of motion events whose wait
// for local detection has ended without an upgrade.
func (d *Dispatcher) writeDeferred(ctx context.Context, now time.Time) {
	for id, p := range d.deferred {
		if now.Before(p.due) {
			continue
		}
		delete(d.deferred, id)
		dec := p.decision
		dec.DecidedAt = now.UTC()
		d.recordPass(ctx, &dec)
	}
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func (d *Dispatcher) subscriptions(ctx context.Context) ([]SubscriptionView, error) {
	d.mu.RLock()
	if time.Now().Before(d.cacheStaleAt) && d.cache != nil {
		out := d.cache
		d.mu.RUnlock()
		return out, nil
	}
	d.mu.RUnlock()
	d.mu.Lock()
	defer d.mu.Unlock()
	if time.Now().Before(d.cacheStaleAt) && d.cache != nil {
		return d.cache, nil
	}
	rows, err := d.store.NotificationSubscriptions.ListAllJoined(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]SubscriptionView, len(rows))
	for i, r := range rows {
		out[i] = SubscriptionView{
			ID: r.ID, TargetID: r.TargetID, TargetKind: r.TargetKind,
			EventTypeID: r.EventTypeID, CameraID: r.CameraID, MinSeverity: r.MinSeverity,
			QuietHoursStartMinute: r.QuietHoursStartMinute,
			QuietHoursEndMinute:   r.QuietHoursEndMinute,
		}
	}
	d.cache = out
	d.cacheStaleAt = time.Now().Add(30 * time.Second)
	return out, nil
}

// InvalidateCache is called by API mutations on notification_targets/subscriptions.
func (d *Dispatcher) InvalidateCache() {
	d.mu.Lock()
	d.cacheStaleAt = time.Time{}
	d.mu.Unlock()
}

var severityRank = map[string]int{"": 0, "info": 1, "warning": 2, "critical": 3}

func matches(sub SubscriptionView, ev events.Event, now time.Time) bool {
	if sub.EventTypeID != "" && sub.EventTypeID != ev.TypeID {
		return false
	}
	if sub.CameraID != "" && sub.CameraID != ev.CameraID {
		return false
	}
	if sub.MinSeverity != "" && severityRank[ev.Severity] < severityRank[sub.MinSeverity] {
		return false
	}
	if sub.QuietHoursStartMinute >= 0 && sub.QuietHoursEndMinute >= 0 {
		minute := now.Hour()*60 + now.Minute()
		if inQuietHours(minute, sub.QuietHoursStartMinute, sub.QuietHoursEndMinute) {
			return false
		}
	}
	return true
}

func inQuietHours(minute, start, end int) bool {
	if end > start {
		return minute >= start && minute < end
	}
	return minute >= start || minute < end
}

// reclaimInterrupted puts back rows a previous run claimed and never
// finished. Nothing in this process has claimed a row yet when this is
// called, and only one recorder uses the database, so every in_flight
// row is such a leftover; without this it would stay undelivered for
// good.
func (d *Dispatcher) reclaimInterrupted(ctx context.Context) {
	n, err := d.store.NotificationOutbox.ReclaimInFlight(ctx, time.Now())
	if d.logger == nil {
		return
	}
	if err != nil {
		d.logger.Log(logger.Warn, "[notifications] reclaim interrupted deliveries: %v", err)
	} else if n > 0 {
		d.logger.Log(logger.Info, "[notifications] %d deliveries interrupted by the last shutdown will be sent again", n)
	}
}

func (d *Dispatcher) runOutbox(ctx context.Context) {
	d.reclaimInterrupted(ctx)
	wsender := &WebhookSender{HTTP: d.httpClient, Timeout: 5 * time.Second}
	cfg := outbox.Config{
		Workers:     d.workersFromSettings(ctx),
		MaxAttempts: d.maxAttemptsFromSettings(ctx),
	}
	funcs := outbox.Funcs{
		Claim: func(ctx context.Context, n int) ([]*outbox.Job, error) {
			rows, err := d.store.NotificationOutbox.ClaimBatch(ctx, n)
			if err != nil {
				return nil, err
			}
			out := make([]*outbox.Job, len(rows))
			for i, r := range rows {
				out[i] = &outbox.Job{ID: r.ID, Attempts: r.Attempts, PayloadJSON: r.PayloadJSON, Extra: claimedRow{targetID: r.TargetID, kind: r.Kind}}
			}
			return out, nil
		},
		Dispatch: func(ctx context.Context, j *outbox.Job) (outbox.Result, string, error) {
			claimed := j.Extra.(claimedRow)
			tgt, err := d.store.NotificationTargets.GetByID(ctx, claimed.targetID)
			if err != nil || tgt == nil || !tgt.Enabled {
				return outbox.ResultDead, "target missing or disabled", nil
			}
			if claimed.kind == store.NotificationKindCase {
				return d.dispatchCase(ctx, wsender, tgt, j.PayloadJSON)
			}
			if claimed.kind == store.NotificationKindSmart {
				return d.dispatchSmart(ctx, wsender, tgt, j.PayloadJSON)
			}
			var p Payload
			if err := json.Unmarshal([]byte(j.PayloadJSON), &p); err != nil {
				return outbox.ResultDead, "payload unmarshal: " + err.Error(), nil
			}
			switch tgt.Kind {
			case "webhook":
				secret, derr := d.vault.Decrypt(tgt.WebhookSecretCiphertext, tgt.WebhookSecretNonce)
				if derr != nil {
					return outbox.ResultDead, "decrypt secret: " + derr.Error(), nil
				}
				status, body, err := wsender.Send(ctx, tgt.WebhookURL, secret, &p)
				if err != nil {
					return outbox.ResultRetry, fmt.Sprintf("transport: %v", err), nil
				}
				if status >= 200 && status < 300 {
					return outbox.ResultDelivered, "", nil
				}
				if status >= 400 && status < 500 {
					return outbox.ResultDead, fmt.Sprintf("HTTP %d: %s", status, body), nil
				}
				return outbox.ResultRetry, fmt.Sprintf("HTTP %d: %s", status, body), nil
			case "email":
				ss, err := d.smtpSettings(ctx)
				if err != nil {
					return outbox.ResultRetry, "smtp settings: " + err.Error(), nil
				}
				subject, html, err := RenderEmail(&p)
				if err != nil {
					return outbox.ResultDead, "render: " + err.Error(), nil
				}
				if err := d.sendEmail(ctx, ss, tgt.EmailAddress, subject, html); err != nil {
					return outbox.ResultRetry, "smtp send: " + err.Error(), nil
				}
				return outbox.ResultDelivered, "", nil
			case TargetKindCloud:
				return d.dispatchCloud(ctx, eventAlert(&p))
			default:
				return outbox.ResultDead, "unknown kind: " + tgt.Kind, nil
			}
		},
		MarkDelivered: d.store.NotificationOutbox.MarkDelivered,
		MarkFailed:    d.store.NotificationOutbox.MarkFailed,
		MarkDead:      d.store.NotificationOutbox.MarkDead,
	}
	outbox.NewProcessor(funcs, cfg, d.logger).Run(ctx)
}

// dispatchCase delivers one notification about a case. The outcomes
// mirror the event branch above: 2xx delivered, 4xx given up on,
// anything else tried again later.
func (d *Dispatcher) dispatchCase(ctx context.Context, wsender *WebhookSender, tgt *store.NotificationTarget, payloadJSON string) (outbox.Result, string, error) {
	var p CasePayload
	if err := json.Unmarshal([]byte(payloadJSON), &p); err != nil {
		return outbox.ResultDead, "payload unmarshal: " + err.Error(), nil
	}
	switch tgt.Kind {
	case "webhook":
		secret, derr := d.vault.Decrypt(tgt.WebhookSecretCiphertext, tgt.WebhookSecretNonce)
		if derr != nil {
			return outbox.ResultDead, "decrypt secret: " + derr.Error(), nil
		}
		status, body, err := wsender.SendCase(ctx, tgt.WebhookURL, secret, &p)
		if err != nil {
			return outbox.ResultRetry, fmt.Sprintf("transport: %v", err), nil
		}
		if status >= 200 && status < 300 {
			return outbox.ResultDelivered, "", nil
		}
		if status >= 400 && status < 500 {
			return outbox.ResultDead, fmt.Sprintf("HTTP %d: %s", status, body), nil
		}
		return outbox.ResultRetry, fmt.Sprintf("HTTP %d: %s", status, body), nil
	case "email":
		ss, err := d.smtpSettings(ctx)
		if err != nil {
			return outbox.ResultRetry, "smtp settings: " + err.Error(), nil
		}
		subject, html, err := RenderCaseEmail(&p)
		if err != nil {
			return outbox.ResultDead, "render: " + err.Error(), nil
		}
		// A title can hold any script; a mail header cannot, so the
		// subject is sent as an encoded word when it is not plain ASCII.
		subject = mime.QEncoding.Encode("utf-8", subject)
		if err := d.sendEmail(ctx, ss, tgt.EmailAddress, subject, html); err != nil {
			return outbox.ResultRetry, "smtp send: " + err.Error(), nil
		}
		return outbox.ResultDelivered, "", nil
	case TargetKindCloud:
		return d.dispatchCloud(ctx, caseAlert(&p))
	default:
		return outbox.ResultDead, "unknown kind: " + tgt.Kind, nil
	}
}

func (d *Dispatcher) workersFromSettings(ctx context.Context) int {
	n, _ := d.store.SystemSettings.GetInt(ctx, "outbox_workers", 4)
	return n
}

func (d *Dispatcher) maxAttemptsFromSettings(ctx context.Context) int {
	n, _ := d.store.SystemSettings.GetInt(ctx, "outbox_max_attempts", 8)
	return n
}

func (d *Dispatcher) smtpSettings(ctx context.Context) (SMTPSettings, error) {
	get := func(k string) string {
		s, err := d.store.SystemSettings.Get(ctx, k)
		if err != nil || s == nil {
			return ""
		}
		return s.Value
	}
	port, _ := strconv.Atoi(get("smtp_port"))
	if port == 0 {
		port = 587
	}
	pwCT, _ := hexToBytes(get("smtp_password_ciphertext"))
	pwNonce, _ := hexToBytes(get("smtp_password_nonce"))
	pw := ""
	if len(pwCT) > 0 && len(pwNonce) > 0 {
		decoded, err := d.vault.Decrypt(pwCT, pwNonce)
		if err != nil {
			return SMTPSettings{}, err
		}
		pw = string(decoded)
	}
	useTLS := get("smtp_use_tls") == "true"
	host := get("smtp_host")
	if host == "" {
		return SMTPSettings{}, errors.New("smtp_host not configured")
	}
	return SMTPSettings{
		Host: host, Port: port,
		Username: get("smtp_username"), Password: pw,
		FromAddress: get("smtp_from_address"), UseTLS: useTLS,
	}, nil
}

// hexToBytes decodes a hex-encoded system_settings value (binary stored
// as text). Empty string yields nil (no error).
func hexToBytes(s string) ([]byte, error) {
	if s == "" {
		return nil, nil
	}
	return hex.DecodeString(s)
}

// TestResult captures the outcome of a SendTest delivery.
type TestResult struct {
	TargetID string `json:"target_id"`
	OK       bool   `json:"ok"`             // set by the API: no error and a 2xx status
	Status   int    `json:"status"`         // HTTP status (webhook); 0 means transport error or non-HTTP target
	Body     string `json:"body,omitempty"` // first 256 bytes of response body (webhook)
	Error    string `json:"error,omitempty"`
	Kind     string `json:"kind"` // 'webhook' | 'email'
}

// SendTest synthesizes a __test__ event payload and delivers it
// synchronously to targetID using the same wsender / SendEmail path
// the outbox uses. Returns a TestResult describing the outcome. The
// outbox is NOT touched — this is a one-off diagnostic call.
func (d *Dispatcher) SendTest(ctx context.Context, targetID string) (TestResult, error) {
	tgt, err := d.store.NotificationTargets.GetByID(ctx, targetID)
	if err != nil {
		return TestResult{}, err
	}
	if tgt == nil {
		return TestResult{}, errors.New("notification target not found")
	}
	res := TestResult{TargetID: targetID, Kind: tgt.Kind}
	p := buildTestPayload(d.site, targetID)
	switch tgt.Kind {
	case "webhook":
		secret, derr := d.vault.Decrypt(tgt.WebhookSecretCiphertext, tgt.WebhookSecretNonce)
		if derr != nil {
			res.Error = "decrypt secret: " + derr.Error()
			return res, nil
		}
		wsender := &WebhookSender{HTTP: d.httpClient, Timeout: 5 * time.Second}
		status, body, sendErr := wsender.Send(ctx, tgt.WebhookURL, secret, p)
		res.Status = status
		res.Body = body
		if sendErr != nil {
			res.Error = sendErr.Error()
		}
		return res, nil
	case "email":
		ss, err := d.smtpSettings(ctx)
		if err != nil {
			res.Error = "smtp settings: " + err.Error()
			return res, nil
		}
		subject, html, err := RenderEmail(p)
		if err != nil {
			res.Error = "render: " + err.Error()
			return res, nil
		}
		if err := SendEmail(ctx, ss, tgt.EmailAddress, subject, html); err != nil {
			res.Error = err.Error()
			return res, nil
		}
		res.Status = 200
		return res, nil
	case TargetKindCloud:
		al := eventAlert(p)
		al.Title = "Test notification"
		al.Body = "Notifications from " + d.site.Name + " reach this device."
		if result, reason, _ := d.dispatchCloud(ctx, al); result != outbox.ResultDelivered {
			res.Error = reason
			return res, nil
		}
		res.Status = 200
		return res, nil
	default:
		res.Error = "unknown kind: " + tgt.Kind
		return res, nil
	}
}

// buildTestPayload builds a minimal Payload tagged as a synthetic test.
// The recorder embeds a __test__ TypeID + a fake camera record.
func buildTestPayload(site SitePayload, targetID string) *Payload {
	now := time.Now().UTC()
	return &Payload{
		Schema:     PayloadSchema,
		DeliveryID: uuid.New().String(),
		Site:       site,
		Event: EventPayload{
			ID:              "__test__",
			Type:            "__test__",
			TypeDisplayName: "Notification Target Test",
			Camera: CameraPayload{
				ID: targetID, Name: "test", DisplayName: "Notification Target Test",
			},
			Source:     "system",
			Severity:   "info",
			OccurredAt: now,
			ReceivedAt: now,
			Payload:    json.RawMessage(`{"note":"this is a synthetic test delivery"}`),
		},
	}
}
