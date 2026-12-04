package notifications

import (
	"context"
	"strings"
	"time"

	"github.com/bluenviron/mediamtx/internal/outbox"
)

// TargetKindCloud is the notification target that stands for the
// phones and browsers of everyone who can open the recorder through
// the Raikada cloud. The recorder keeps at most one, and makes it
// itself: it has no address, because the cloud knows who to tell.
const TargetKindCloud = "cloud"

// CloudAlert is a notification in the few words a phone shows.
type CloudAlert struct {
	// ID names what it is about, so a later one replaces an earlier one.
	ID     string
	Title  string
	Body   string
	Camera string
	At     time.Time
	// Path is the place in the web client to open.
	Path string
}

// CloudSender hands an alert to the cloud. An error means it did not
// get there and may be tried again.
type CloudSender func(ctx context.Context, al CloudAlert) error

// SetCloudSender gives the dispatcher the way to the cloud. Without
// one, notifications for the cloud target are given up on.
func (d *Dispatcher) SetCloudSender(fn CloudSender) {
	d.mu.Lock()
	d.cloud = fn
	d.mu.Unlock()
}

func (d *Dispatcher) dispatchCloud(ctx context.Context, al CloudAlert) (outbox.Result, string, error) {
	d.mu.RLock()
	send := d.cloud
	d.mu.RUnlock()
	if send == nil {
		return outbox.ResultDead, "remote access is not available", nil
	}
	if err := send(ctx, al); err != nil {
		return outbox.ResultRetry, "cloud: " + err.Error(), nil
	}
	return outbox.ResultDelivered, "", nil
}

func cameraName(c CameraPayload) string {
	if c.DisplayName != "" {
		return c.DisplayName
	}
	return c.Name
}

// eventAlert words one event: what it is, and where.
func eventAlert(p *Payload) CloudAlert {
	title := p.Event.Thing
	if title == "" {
		title = p.Event.TypeDisplayName
	}
	if title == "" {
		title = p.Event.Type
	}
	return CloudAlert{
		ID: p.Event.ID, Title: title, Camera: cameraName(p.Event.Camera),
		At: p.Event.OccurredAt, Path: smartPath,
	}
}

func caseAlert(p *CasePayload) CloudAlert {
	return CloudAlert{ID: p.Case.ID, Title: p.Case.Title, Body: p.Case.Summary, At: time.Now(), Path: p.Case.Path}
}

// smartAlert words a combined notification: the assistant's title and
// summary, and the camera when every event is from the same one.
func smartAlert(p *SmartPayload) CloudAlert {
	n := p.Notification
	al := CloudAlert{ID: n.ID, Title: n.Title, Body: n.Summary, At: time.Now(), Path: n.Path}
	if n.Follows != "" {
		// What adds to an earlier notification takes its place on the phone.
		al.ID = n.Follows
	}
	for i, ev := range n.Events {
		name := cameraName(ev.Camera)
		if i == 0 {
			al.Camera = name
			al.At = ev.OccurredAt
		} else if !strings.EqualFold(al.Camera, name) {
			al.Camera = ""
		}
	}
	return al
}
