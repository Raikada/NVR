package notifications

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/bluenviron/mediamtx/internal/store"
)

// The longest title and summary of a message, in characters.
const (
	messageTitleMaxRunes   = 80
	messageSummaryMaxRunes = 500
)

// MessageNotice is something the assistant tells the owner in its own
// words, outside the usual notification about an event: a visitor left
// a message at the door.
type MessageNotice struct {
	Title   string // required; cut to 80 characters
	Summary string // required; cut to 500 characters
	Urgency string // low | normal | high; "" means normal
	EventID string // optional: the event it is about
}

// NotifyMessage queues the message for every enabled notification
// target, whatever its subscriptions (as NotifyCase does), and returns
// once the rows are stored. With no enabled target it returns 0, nil.
//
// The message goes out as a combined notification (kind "smart",
// raikada.notification.v1), so webhooks, mail and push deliver it like
// any other. id is the notification's id, the same for every target.
// When EventID names an event that still exists, the notification
// carries that event and its pictures; an id of no event is not an
// error, and the message goes out without one. A target whose row could
// not be stored is reported in err while the others are still queued.
func (d *Dispatcher) NotifyMessage(ctx context.Context, n MessageNotice) (id string, queued int, err error) {
	title := strings.TrimSpace(n.Title)
	if title == "" {
		return "", 0, errors.New("a message to the owner needs a title")
	}
	summary := strings.TrimSpace(n.Summary)
	if summary == "" {
		return "", 0, errors.New("a message to the owner needs a summary")
	}
	urgency := n.Urgency
	switch urgency {
	case "":
		urgency = store.SmartUrgencyNormal
	case store.SmartUrgencyLow, store.SmartUrgencyNormal, store.SmartUrgencyHigh:
	default:
		return "", 0, fmt.Errorf("a message to the owner cannot have urgency %q: use low, normal or high", urgency)
	}
	targets, err := d.store.NotificationTargets.ListEnabled(ctx)
	if err != nil {
		return "", 0, fmt.Errorf("list notification targets: %w", err)
	}
	if len(targets) == 0 {
		return "", 0, nil
	}

	items := []SmartEventItem{}
	if n.EventID != "" {
		if item, ok := d.newSmartItems(ctx).item(ctx, n.EventID); ok {
			items = append(items, item)
		}
	}
	path, absolute := SmartLink(d.clientBaseURL(ctx))
	id = uuid.New().String()
	body := SmartBody{
		ID: id, Urgency: urgency,
		Title:      truncateRunes(title, messageTitleMaxRunes),
		Summary:    truncateRunes(summary, messageSummaryMaxRunes),
		EventCount: len(items), Events: items,
		Path: path, URL: absolute,
	}
	now := time.Now().UTC()
	var errs []error
	for _, t := range targets {
		p := SmartPayload{
			Schema: SmartPayloadSchema, DeliveryID: uuid.New().String(),
			Kind: store.NotificationKindSmart, Type: SmartEventName,
			Site: d.site, Notification: body,
		}
		raw, merr := json.Marshal(p)
		if merr != nil {
			errs = append(errs, merr)
			continue
		}
		row := &store.NotificationOutboxRow{
			ID: p.DeliveryID, TargetID: t.ID, Kind: store.NotificationKindSmart,
			PayloadJSON: string(raw), State: "pending",
			NextAttemptAt: now, CreatedAt: now,
		}
		if ierr := d.store.NotificationOutbox.Insert(ctx, row); ierr != nil {
			errs = append(errs, fmt.Errorf("queue notification for target %s: %w", t.ID, ierr))
			continue
		}
		queued++
	}
	return id, queued, errors.Join(errs...)
}
