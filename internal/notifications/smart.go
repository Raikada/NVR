package notifications

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html/template"
	"mime"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/bluenviron/mediamtx/internal/events"
	"github.com/bluenviron/mediamtx/internal/logger"
	"github.com/bluenviron/mediamtx/internal/outbox"
	"github.com/bluenviron/mediamtx/internal/store"
)

// Smart notifications, the dispatcher's side.
//
// With the switch on, the ordinary notifications of an event that
// reports more than motion (elevate.Event), new or upgraded from
// motion, are stored held and the
// event is offered to the assistant (the SmartGate), which decides:
// send now, hold briefly so related events go out as one message, or
// do not send. Plain motion and a camera going offline or coming back
// are never held or offered: their notifications go out as subscribed
// and the triage log notes it (SmartPassedNotElevated). This file holds what must work without
// the assistant: releasing held rows whose time has come, sending a
// combined notification when it is due, and delivering it. All of it
// reads the database, so it also puts right what a restart interrupted.

// SmartMaxWait is how long an event's notifications wait for the
// assistant. After that they go out as ordinary notifications.
const SmartMaxWait = 15 * time.Second

// SmartPassedNotElevated is why an event with a subscription went out
// without the assistant seeing it.
const SmartPassedNotElevated = "Sent as usual: motion and camera online or offline events are not shown to the assistant."

const (
	// SmartPayloadSchema is the schema string of a combined notification.
	SmartPayloadSchema = "raikada.notification.v1"
	// SmartEventName is sent as the X-Raikada-Event header and as
	// "type" in the body.
	SmartEventName = "notification.smart"

	// smartPath is where a combined notification links to in the web
	// client.
	smartPath = "#/alerts"
	// smartPayloadEvents is how many events a combined notification
	// spells out. The count of all of them is given beside the list.
	smartPayloadEvents = 20
	// smartTickEvery is how often held and waiting notifications are
	// checked.
	smartTickEvery = time.Second
	// smartPruneEvery and smartRetention keep the triage log from
	// growing for ever.
	smartPruneEvery = time.Hour
	smartRetention  = 90 * 24 * time.Hour
)

// SmartEvent is one event whose ordinary notifications are being held.
type SmartEvent struct {
	Event     events.Event
	Camera    *store.Camera
	Type      *store.EventType
	TargetIDs []string  // targets whose subscription matched; no repeats
	ReleaseAt time.Time // when the held rows go out by themselves
	// Detections is what local detection sees at the event's camera at
	// the event's time (defs.LocalDetections as JSON), from the
	// dispatcher's DetectionSource. Empty means none: local detection
	// is off, or it has no recent picture of that camera.
	Detections json.RawMessage
}

// SmartGate is smart notifications as the dispatcher sees it.
type SmartGate interface {
	// Active says whether events should be held for a decision: the
	// switch is on and the assistant is ready. It is cheap and never
	// blocks.
	Active() bool
	// Offer hands over an event whose notifications are held. It
	// never blocks; false means the event was not taken, and the
	// dispatcher sends its notifications at once.
	Offer(e SmartEvent) bool
}

// SmartSent says a combined notification went out.
type SmartSent struct {
	NotificationID string
	Urgency        string
	Title          string
	// Model is the model whose decisions made the notification.
	Model   string
	Events  int
	Targets int
	// SentBy is why it went out: "decision", "quiet" or "limit".
	SentBy string
}

// SmartSentReporter is a SmartGate that wants to know when a combined
// notification goes out on a timer, so that it is audited like one the
// assistant sent itself.
type SmartSentReporter interface {
	Sent(n SmartSent)
}

// SetSmartGate tells the dispatcher who decides about held events;
// nil means nobody, and nothing is held.
func (d *Dispatcher) SetSmartGate(g SmartGate) {
	d.mu.Lock()
	d.gate = g
	d.mu.Unlock()
}

func (d *Dispatcher) smartGate() SmartGate {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.gate
}

// SmartPayload is the JSON body POSTed to webhook targets for a
// combined notification, and what a smart row in notification_outbox
// stores.
type SmartPayload struct {
	Schema       string      `json:"schema"`
	DeliveryID   string      `json:"delivery_id"`
	Kind         string      `json:"kind"` // always "smart"
	Type         string      `json:"type"` // always "notification.smart"
	Site         SitePayload `json:"site"`
	Notification SmartBody   `json:"notification"`
}

// SmartBody is the notification itself inside a SmartPayload.
type SmartBody struct {
	ID      string `json:"id"`
	Urgency string `json:"urgency"` // low|normal|high
	Title   string `json:"title"`
	Summary string `json:"summary"`
	// Follows is the id of an earlier notification this one adds to.
	Follows string `json:"follows,omitempty"`
	// EventCount is how many events the notification covers. Events
	// lists them oldest first, the newest 20 at most.
	EventCount int              `json:"event_count"`
	Events     []SmartEventItem `json:"events"`
	// Path is the place in the web client, relative to wherever the
	// client is served. URL is the same place as an absolute address,
	// empty when the recorder does not know its own address.
	Path string `json:"path"`
	URL  string `json:"url"`
}

// SmartEventItem is one event of a combined notification: the same
// fields as "event" in raikada.event.v1, and its pictures. Its times
// carry the recorder's time zone.
type SmartEventItem struct {
	EventPayload
	SnapshotURL  string `json:"snapshot_url"`
	ThumbnailURL string `json:"thumbnail_url"`
}

// smartTick is the part of smart notifications that needs no model.
// It is what makes the feature fail open: a held notification whose
// time has come goes out as it is, and a combined one goes out when
// due, whatever became of the assistant.
func (d *Dispatcher) smartTick(ctx context.Context, now time.Time) {
	if _, err := d.store.NotificationOutbox.ReleaseHeldDue(ctx, now); err != nil && ctx.Err() == nil {
		d.logf(logger.Warn, "[notifications] release held notifications: %v", err)
	}
	d.writeDeferred(ctx, now)
	d.flushSmart(ctx, now)
	if now.Sub(d.lastSmartPrune) >= smartPruneEvery {
		d.lastSmartPrune = now
		if _, err := d.store.SmartNotifications.PruneOlderThan(ctx, now.Add(-smartRetention)); err != nil && ctx.Err() == nil {
			d.logf(logger.Warn, "[notifications] prune the notification log: %v", err)
		}
	}
}

func (d *Dispatcher) logf(level logger.Level, format string, args ...any) {
	if d.logger != nil {
		d.logger.Log(level, format, args...)
	}
}

// flushSmart sends every combined notification whose time has come.
func (d *Dispatcher) flushSmart(ctx context.Context, now time.Time) {
	sent := d.sendDueSmart(ctx, now)
	if len(sent) == 0 {
		return
	}
	// Told outside smartMu: the gate may take its time.
	if r, ok := d.smartGate().(SmartSentReporter); ok {
		for _, s := range sent {
			r.Sent(s)
		}
	}
}

// sendDueSmart reads what is due and sends it, all under smartMu, so
// that a decision cannot change a notification between the moment it
// is read here and the moment it is marked sent.
func (d *Dispatcher) sendDueSmart(ctx context.Context, now time.Time) []SmartSent {
	d.smartMu.Lock()
	defer d.smartMu.Unlock()
	due, err := d.store.SmartNotifications.ListDue(ctx, now)
	if err != nil {
		if ctx.Err() == nil {
			d.logf(logger.Warn, "[notifications] list combined notifications: %v", err)
		}
		return nil
	}
	var out []SmartSent
	for _, n := range due {
		sentBy := store.SmartSentByQuiet
		switch {
		case !n.HoldUntil.After(n.CreatedAt):
			// Never held: a decision said to send it, and the send
			// did not happen then (a restart, say).
			sentBy = store.SmartSentByDecision
		case !n.SendAt.Before(n.HoldUntil):
			sentBy = store.SmartSentByLimit
		}
		sent, err := d.sendSmart(ctx, n, sentBy)
		if err != nil {
			if ctx.Err() == nil {
				d.logf(logger.Warn, "[notifications] send combined notification %s: %v", n.ID, err)
			}
			continue
		}
		if sent != nil {
			out = append(out, *sent)
		}
	}
	return out
}

// location is the recorder's time zone (system setting "timezone").
func (d *Dispatcher) location(ctx context.Context) *time.Location {
	if s, err := d.store.SystemSettings.Get(ctx, "timezone"); err == nil && s != nil && s.Value != "" {
		if loc, err := time.LoadLocation(s.Value); err == nil {
			return loc
		}
	}
	return time.Local
}

// SmartLink returns where a combined notification points in the web
// client: the path inside the client, and the absolute URL under base
// (empty when base is).
func SmartLink(base string) (path, absolute string) {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if base == "" {
		return smartPath, ""
	}
	return smartPath, base + "/" + smartPath
}

// smartItems builds the event items of a notification's body. It
// remembers the cameras and event types it has read, so a notification
// about many events of one camera reads that camera once.
type smartItems struct {
	d     *Dispatcher
	loc   *time.Location
	cams  map[string]*store.Camera
	types map[string]*store.EventType
}

func (d *Dispatcher) newSmartItems(ctx context.Context) *smartItems {
	return &smartItems{
		d: d, loc: d.location(ctx),
		cams: map[string]*store.Camera{}, types: map[string]*store.EventType{},
	}
}

// item is one stored event as a notification carries it: the fields of
// "event" in raikada.event.v1 with times in the recorder's zone, and
// signed addresses of its pictures. ok is false when the event, its
// camera or its type no longer exists.
func (b *smartItems) item(ctx context.Context, eventID string) (item SmartEventItem, ok bool) {
	d := b.d
	row, err := d.store.Events.GetByID(ctx, eventID)
	if err != nil || row == nil {
		return SmartEventItem{}, false
	}
	cam, known := b.cams[row.CameraID]
	if !known {
		cam, _ = d.store.Cameras.GetByID(ctx, row.CameraID)
		b.cams[row.CameraID] = cam
	}
	typ, known := b.types[row.TypeID]
	if !known {
		typ, _ = d.store.EventTypes.GetByID(ctx, row.TypeID)
		b.types[row.TypeID] = typ
	}
	if cam == nil || typ == nil {
		return SmartEventItem{}, false
	}
	ev := events.Event{
		ID: row.ID, CameraID: row.CameraID, TypeID: row.TypeID, Source: row.Source,
		OccurredAt: row.OccurredAt.In(b.loc), ReceivedAt: row.ReceivedAt.In(b.loc), Severity: row.Severity,
		Label: row.Label,
	}
	if row.PayloadJSON != "" {
		ev.PayloadJSON = json.RawMessage(row.PayloadJSON)
	}
	if row.RegionJSON != "" {
		ev.RegionJSON = json.RawMessage(row.RegionJSON)
	}
	item = SmartEventItem{EventPayload: Build("", d.site, &ev, cam, typ).Event}
	if d.signURL != nil {
		item.SnapshotURL = d.signURL(row.ID, "full")
		item.ThumbnailURL = d.signURL(row.ID, "thumb")
	}
	return item, true
}

// smartBody builds the body of a combined notification from what is
// stored: the events it covers that still exist, with their cameras
// and pictures.
func (d *Dispatcher) smartBody(ctx context.Context, n *store.SmartNotification) (SmartBody, error) {
	decisions, err := d.store.SmartNotifications.Decisions(ctx, n.ID)
	if err != nil {
		return SmartBody{}, err
	}
	build := d.newSmartItems(ctx)
	items := make([]SmartEventItem, 0, len(decisions))
	for _, dec := range decisions {
		// An event removed since (retention) is left out. The count
		// still says it was part of this.
		if item, ok := build.item(ctx, dec.EventID); ok {
			items = append(items, item)
		}
	}
	if len(items) > smartPayloadEvents {
		items = items[len(items)-smartPayloadEvents:]
	}
	path, absolute := SmartLink(d.clientBaseURL(ctx))
	return SmartBody{
		ID: n.ID, Urgency: n.Urgency, Title: n.Title, Summary: n.Summary, Follows: n.Follows,
		EventCount: len(decisions), Events: items, Path: path, URL: absolute,
	}, nil
}

// sendSmart queues a combined notification for each of its targets
// that is still enabled and marks it sent. It returns nil when someone
// else had sent it already, or when n is no longer what is stored (a
// decision changed it since it was read): then nothing is queued and
// whoever holds the new copy sends it. Delivery is done by the same
// retrying outbox as everything else. The caller holds smartMu.
func (d *Dispatcher) sendSmart(ctx context.Context, n *store.SmartNotification, sentBy string) (*SmartSent, error) {
	body, err := d.smartBody(ctx, n)
	if err != nil {
		return nil, err
	}
	enabled, err := d.store.NotificationTargets.ListEnabled(ctx)
	if err != nil {
		return nil, fmt.Errorf("list notification targets: %w", err)
	}
	on := make(map[string]bool, len(enabled))
	for _, t := range enabled {
		on[t.ID] = true
	}
	now := time.Now().UTC()
	var rows []*store.NotificationOutboxRow
	for _, targetID := range n.TargetIDs {
		if !on[targetID] {
			continue
		}
		p := SmartPayload{
			Schema: SmartPayloadSchema, DeliveryID: uuid.New().String(),
			Kind: store.NotificationKindSmart, Type: SmartEventName,
			Site: d.site, Notification: body,
		}
		raw, err := json.Marshal(p)
		if err != nil {
			return nil, err
		}
		rows = append(rows, &store.NotificationOutboxRow{
			ID: p.DeliveryID, TargetID: targetID, Kind: store.NotificationKindSmart,
			PayloadJSON: string(raw), NextAttemptAt: now, CreatedAt: now,
		})
	}
	ok, err := d.store.SmartNotifications.MarkSent(ctx, n, sentBy, rows)
	if err != nil || !ok {
		return nil, err
	}
	return &SmartSent{
		NotificationID: n.ID, Urgency: n.Urgency, Title: n.Title, Model: n.Model,
		Events: body.EventCount, Targets: len(rows), SentBy: sentBy,
	}, nil
}

// SmartOutcome is what carrying out a decision led to.
type SmartOutcome struct {
	// Notification is the notification the event ended in; nil when
	// the event was suppressed.
	Notification *store.SmartNotification
	// Sent is set when the decision made a notification go out now.
	Sent *SmartSent
}

// ApplySmartDecision carries out the assistant's decision about one
// held event (see store.SmartNotificationsRepo.Apply) and sends the
// notification at once when the decision says so. It returns
// store.ErrSmartLate, having changed nothing, when the event's
// ordinary notifications have already gone out.
func (d *Dispatcher) ApplySmartDecision(ctx context.Context, in store.SmartApply) (SmartOutcome, error) {
	// The decision is stored and, when it says so, sent without the
	// ticker reading or sending the same notification in between.
	d.smartMu.Lock()
	defer d.smartMu.Unlock()
	n, err := d.store.SmartNotifications.Apply(ctx, in)
	if err != nil {
		return SmartOutcome{}, err
	}
	out := SmartOutcome{Notification: n}
	if n == nil || n.State != store.SmartNotificationPending || n.SendAt.After(in.Now) {
		return out, nil
	}
	sent, err := d.sendSmart(ctx, n, store.SmartSentByDecision)
	if err != nil {
		// The decision is stored and the notification is due: the
		// next tick sends it.
		d.logf(logger.Warn, "[notifications] send combined notification %s: %v", n.ID, err)
		return out, nil
	}
	if sent != nil {
		out.Sent = sent
		n.State = store.SmartNotificationSent
	}
	return out, nil
}

// dispatchSmart delivers one combined notification. The outcomes are
// those of the other kinds: 2xx delivered, 4xx given up on, anything
// else tried again later.
func (d *Dispatcher) dispatchSmart(ctx context.Context, wsender *WebhookSender, tgt *store.NotificationTarget, payloadJSON string) (outbox.Result, string, error) {
	var p SmartPayload
	if err := json.Unmarshal([]byte(payloadJSON), &p); err != nil {
		return outbox.ResultDead, "payload unmarshal: " + err.Error(), nil
	}
	switch tgt.Kind {
	case "webhook":
		secret, derr := d.vault.Decrypt(tgt.WebhookSecretCiphertext, tgt.WebhookSecretNonce)
		if derr != nil {
			return outbox.ResultDead, "decrypt secret: " + derr.Error(), nil
		}
		status, body, err := wsender.SendSmart(ctx, tgt.WebhookURL, secret, &p)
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
		subject, html, err := RenderSmartEmail(&p)
		if err != nil {
			return outbox.ResultDead, "render: " + err.Error(), nil
		}
		// The title is text a model wrote and can hold any script; a
		// mail header cannot, so the subject is sent as an encoded
		// word when it is not plain ASCII.
		subject = mime.QEncoding.Encode("utf-8", subject)
		if err := d.sendEmail(ctx, ss, tgt.EmailAddress, subject, html); err != nil {
			return outbox.ResultRetry, "smtp send: " + err.Error(), nil
		}
		return outbox.ResultDelivered, "", nil
	case TargetKindCloud:
		return d.dispatchCloud(ctx, smartAlert(&p))
	default:
		return outbox.ResultDead, "unknown kind: " + tgt.Kind, nil
	}
}

// smartEmailTemplate is plain for the reason the case one is: mail
// clients differ, and the title and summary are text a model wrote,
// so every value goes through html/template's escaping and nothing is
// marked safe.
const smartEmailTemplate = `<!DOCTYPE html>
<html><body style="font-family: sans-serif">
<h2>{{.P.Notification.Title}}</h2>
<p>{{.P.Site.Name}}</p>
{{if .P.Notification.Summary}}<p style="white-space: pre-wrap">{{.P.Notification.Summary}}</p>
{{end}}{{if .Rows}}<table cellpadding="4" style="border-collapse: collapse">
<tr><th align="left">Time</th><th align="left">Camera</th><th align="left">Event</th><th align="left">Picture</th></tr>
{{range .Rows}}<tr><td>{{.When}}</td><td>{{.Camera}}</td><td>{{.Kind}}</td><td>{{if .SnapshotURL}}<a href="{{.SnapshotURL}}">Snapshot</a>{{end}}</td></tr>
{{end}}</table>
{{end}}{{if .More}}<p>{{.More}}</p>
{{end}}{{if .P.Notification.URL}}<p><a href="{{.P.Notification.URL}}">Open alerts</a></p>
{{end}}<p style="color: #666">{{.Footer}}</p>
</body></html>`

var smartEmailTmpl = template.Must(template.New("smart_email").Parse(smartEmailTemplate))

type smartEmailRow struct {
	When, Camera, Kind, SnapshotURL string
}

// RenderSmartEmail returns the subject and HTML body of the email for
// a combined notification. The subject is one line of plain text, as
// for a case. Times are shown in the zone the payload carries, which
// is the recorder's.
func RenderSmartEmail(p *SmartPayload) (subject, htmlBody string, err error) {
	n := &p.Notification
	data := struct {
		P      *SmartPayload
		Rows   []smartEmailRow
		More   string
		Footer string
	}{P: p, Footer: "Smart notifications sent this."}
	if n.EventCount > 1 {
		data.Footer = fmt.Sprintf("Smart notifications combined %d events into this message.", n.EventCount)
	}
	for i := range n.Events {
		ev := &n.Events[i]
		camera := ev.Camera.DisplayName
		if camera == "" {
			camera = ev.Camera.Name
		}
		kind := ev.Thing
		if kind == "" {
			kind = ev.TypeDisplayName
		}
		if kind == "" {
			kind = ev.Type
		}
		data.Rows = append(data.Rows, smartEmailRow{
			When: ev.OccurredAt.Format("Mon 2 Jan 15:04:05"), Camera: camera, Kind: kind, SnapshotURL: ev.SnapshotURL,
		})
	}
	if more := n.EventCount - len(n.Events); more > 0 && len(n.Events) > 0 {
		data.More = fmt.Sprintf("%d more events are not listed.", more)
	}
	var buf bytes.Buffer
	if err := smartEmailTmpl.Execute(&buf, data); err != nil {
		return "", "", err
	}
	subject = fmt.Sprintf("[%s] %s", p.Site.Name, n.Title)
	if n.Urgency == store.SmartUrgencyHigh {
		subject = fmt.Sprintf("[%s] Urgent: %s", p.Site.Name, n.Title)
	}
	return oneLine(subject), buf.String(), nil
}
