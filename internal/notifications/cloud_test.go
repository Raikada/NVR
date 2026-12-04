package notifications

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/events"
	"github.com/bluenviron/mediamtx/internal/outbox"
	"github.com/bluenviron/mediamtx/internal/store"
)

func TestCloudAlertWording(t *testing.T) {
	at := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	ev := EventPayload{
		ID: "e1", Type: "person", TypeDisplayName: "Person",
		Camera: CameraPayload{ID: "c1", Name: "front", DisplayName: "Front door"}, OccurredAt: at,
	}
	require.Equal(t,
		CloudAlert{ID: "e1", Title: "Person", Camera: "Front door", At: at, Path: "#/alerts"},
		eventAlert(&Payload{Event: ev}))

	dog := ev
	dog.Thing = "Dog"
	require.Equal(t, "Dog", eventAlert(&Payload{Event: dog}).Title)

	back := ev
	back.ID = "e2"
	back.Camera = CameraPayload{ID: "c2", Name: "back"}
	smart := &SmartPayload{Notification: SmartBody{
		ID: "n1", Title: "Someone at the door", Summary: "A courier left a parcel.", Path: "#/alerts",
		Events: []SmartEventItem{{EventPayload: ev}},
	}}
	require.Equal(t,
		CloudAlert{ID: "n1", Title: "Someone at the door", Body: "A courier left a parcel.", Camera: "Front door", At: at, Path: "#/alerts"},
		smartAlert(smart))

	// Two cameras: no one camera to name. What adds to an earlier
	// notification replaces it.
	smart.Notification.Events = append(smart.Notification.Events, SmartEventItem{EventPayload: back})
	smart.Notification.Follows = "n0"
	al := smartAlert(smart)
	require.Empty(t, al.Camera)
	require.Equal(t, "n0", al.ID)

	c := caseAlert(&CasePayload{Case: CaseBody{ID: "k1", Title: "Break-in", Summary: "Glass broke.", Path: "#/cases/k1"}})
	require.Equal(t, "k1", c.ID)
	require.Equal(t, "Break-in", c.Title)
	require.Equal(t, "#/cases/k1", c.Path)
}

func TestDispatchCloud(t *testing.T) {
	d := &Dispatcher{}
	res, reason, err := d.dispatchCloud(context.Background(), CloudAlert{Title: "x"})
	require.NoError(t, err)
	require.Equal(t, outbox.ResultDead, res)
	require.NotEmpty(t, reason)

	var got []CloudAlert
	fail := true
	d.SetCloudSender(func(_ context.Context, al CloudAlert) error {
		if fail {
			return errors.New("not connected to the cloud")
		}
		got = append(got, al)
		return nil
	})
	// The cloud being away is tried again, not given up on.
	res, reason, _ = d.dispatchCloud(context.Background(), CloudAlert{Title: "x"})
	require.Equal(t, outbox.ResultRetry, res)
	require.Contains(t, reason, "not connected")

	fail = false
	res, _, _ = d.dispatchCloud(context.Background(), CloudAlert{ID: "e1", Title: "Person"})
	require.Equal(t, outbox.ResultDelivered, res)
	require.Equal(t, []CloudAlert{{ID: "e1", Title: "Person"}}, got)
}

func TestCloudTargetIsNotToldOfPlainMotion(t *testing.T) {
	d := &Dispatcher{}
	subs := []SubscriptionView{
		{ID: "s1", TargetID: "mail", TargetKind: "email", QuietHoursStartMinute: -1, QuietHoursEndMinute: -1},
		{ID: "s2", TargetID: "phones", TargetKind: TargetKindCloud, QuietHoursStartMinute: -1, QuietHoursEndMinute: -1},
	}
	cam := &store.Camera{ID: "c1", Name: "front"}
	targets := func(typeID string) []string {
		ev := events.Event{ID: "e1", CameraID: "c1", TypeID: typeID, OccurredAt: time.Now()}
		var out []string
		for _, r := range d.eventRows(ev, cam, &store.EventType{ID: typeID, DisplayName: typeID}, subs, time.Now(), nil, "") {
			out = append(out, r.TargetID)
		}
		return out
	}
	require.Equal(t, []string{"mail"}, targets("motion"))
	require.Equal(t, []string{"mail", "phones"}, targets("person"))
}
