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
	// smartMu is held while a combined notification is read and sent
	// (the ticker, on the bus consumer) and while a decision is
	// carried out (the smart worker's goroutine). Without it the
	// ticker could send from a copy a decision has just changed.
	smartMu sync.Mutex
	// lastSmartPrune is when old decisions were last removed. Only the
	// bus consumer touches it.
	lastSmartPrune time.Time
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
		httpClient: &http.Client{Timeout: 5 * time.Second},
		logger:     log,
		sendEmail:  SendEmail,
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
			d.handleEvent(ctx, ev)
		}
	}
}

func (d *Dispatcher) handleEvent(ctx context.Context, ev events.Event) {
	subs, err := d.subscriptions(ctx)
	if err != nil {
		if d.logger != nil {
			d.logger.Log(logger.Warn, "[notifications] load subscriptions: %v", err)
		}
		return
	}
	cam, _ := d.store.Cameras.GetByID(ctx, ev.CameraID)
	evType, _ := d.store.EventTypes.GetByID(ctx, ev.TypeID)
	if cam == nil || evType == nil {
		return
	}
	now := time.Now().UTC()
	// With smart notifications on and ready, the rows of an event that
	// reports more than motion are stored held: the assistant decides
	// what becomes of them, and if it has not by releaseAt they go out
	// as they are. A bookmark or a talk is made by a person in the
	// client and is never held. Plain motion and a camera going offline
	// or coming back are never shown to the assistant (elevate.Event):
	// their rows are stored exactly as with smart notifications off.
	gate := d.smartGate()
	active := gate != nil && gate.Active()
	personMade := ev.TypeID == "bookmark" || ev.TypeID == "talk"
	elevated := elevate.Event(ev.TypeID, ev.Source)
	hold := active && !personMade && elevated
	releaseAt := now.Add(SmartMaxWait)
	var heldTargets []string
	queued := 0
	for _, sub := range subs {
		if !matches(sub, ev, now) {
			continue
		}
		p := Build(uuid.New().String(), d.site, &ev, cam, evType)
		if d.signURL != nil {
			p.SnapshotURL = d.signURL(ev.ID, "full")
			p.ThumbnailURL = d.signURL(ev.ID, "thumb")
		}
		raw, _ := json.Marshal(p)
		row := &store.NotificationOutboxRow{
			ID: p.DeliveryID, TargetID: sub.TargetID, EventID: ev.ID,
			PayloadJSON: string(raw), State: "pending",
			NextAttemptAt: now, CreatedAt: now,
		}
		if hold {
			err = d.store.NotificationOutbox.InsertHeld(ctx, row, releaseAt)
		} else {
			err = d.store.NotificationOutbox.Insert(ctx, row)
		}
		if err != nil {
			if d.logger != nil {
				d.logger.Log(logger.Warn, "[notifications] enqueue: %v", err)
			}
			continue
		}
		queued++
		if hold && !containsString(heldTargets, sub.TargetID) {
			heldTargets = append(heldTargets, sub.TargetID)
		}
	}
	if active && !personMade && !elevated && queued > 0 {
		// The notification is already queued as usual. The triage log
		// says why the assistant never saw the event; a failure to write
		// that changes nothing about the notification.
		if err := d.store.SmartNotifications.Pass(ctx, &store.SmartDecision{
			EventID: ev.ID, CameraID: ev.CameraID, EventKind: ev.TypeID, OccurredAt: ev.OccurredAt,
			Reason: SmartPassedNotElevated, DecidedAt: now,
		}); err != nil && d.logger != nil {
			d.logger.Log(logger.Warn, "[notifications] record an event not shown to the assistant: %v", err)
		}
	}
	if hold && len(heldTargets) > 0 && !gate.Offer(SmartEvent{
		Event: ev, Camera: cam, Type: evType, TargetIDs: heldTargets, ReleaseAt: releaseAt,
		Detections: d.detectionsFor(ev),
	}) {
		// Not taken (its queue is full, or it has just stopped): the
		// notifications go out now, as if it were off.
		if _, err := d.store.NotificationOutbox.ReleaseHeldEvent(ctx, ev.ID); err != nil && d.logger != nil {
			d.logger.Log(logger.Warn, "[notifications] release held: %v", err)
		}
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
			ID: r.ID, TargetID: r.TargetID,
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
