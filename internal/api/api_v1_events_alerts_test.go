package api //nolint:revive

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/events"
	"github.com/bluenviron/mediamtx/internal/store"
)

// Alerts are every event until the assistant reviews events; from then
// on they are what it flagged and what is critical whoever looked.
func TestAlertsAreWhatTheAssistantFlagged(t *testing.T) {
	env := newAutoEnv(t)
	ctx := context.Background()
	at := env.clock.Now().UTC()
	add := func(typ string, score int) string {
		t.Helper()
		ev := &events.Event{CameraID: env.cam3, TypeID: typ, Source: "onvif", OccurredAt: at, ReceivedAt: at, Severity: "info", PayloadJSON: json.RawMessage(`{}`)}
		require.NoError(t, env.svc.Insert(ctx, ev))
		if score >= 0 {
			_, err := env.svc.Judge(ctx, ev.ID, events.Judgement{Task: defs.EventTaskTriage, Model: "m", Summary: "Seen.", Score: &score, Alert: score >= autoThreshold})
			require.NoError(t, err)
		}
		return ev.ID
	}
	letGo := add("person", 20)
	flagged := add("vehicle", 90)
	unseen := add("animal", -1)
	offline := add("camera_offline", -1)

	listed := func(query string) map[string]bool {
		t.Helper()
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodGet, "/v1/events?camera_id="+env.cam3+query, nil)
		env.api.onV1EventsList(c)
		body := rec.Body.Bytes()
		require.Equal(t, 200, rec.Code, string(body))
		var out struct {
			Items []struct {
				ID string `json:"id"`
			} `json:"items"`
		}
		require.NoError(t, json.Unmarshal(body, &out))
		got := map[string]bool{}
		for _, it := range out.Items {
			got[it.ID] = true
		}
		return got
	}
	all := map[string]bool{letGo: true, flagged: true, unseen: true, offline: true}
	require.Equal(t, all, listed("&alerts=true"), "nothing reviews events yet: every event is an alert")

	env.enable(t, nil)
	require.Equal(t, map[string]bool{flagged: true, offline: true}, listed("&alerts=true"))
	require.Equal(t, all, listed(""), "every event is still an event")
}

// raise_alert puts any event in Alerts, whatever triage made of it.
func TestRaiseAlertTool(t *testing.T) {
	env := newAutoEnv(t)
	ctx := context.Background()
	at := env.clock.Now().UTC()
	ev := &events.Event{CameraID: env.cam3, TypeID: "person", Source: "onvif", OccurredAt: at, ReceivedAt: at, Severity: "info", PayloadJSON: json.RawMessage(`{}`)}
	require.NoError(t, env.svc.Insert(ctx, ev))
	low := 15
	_, err := env.svc.Judge(ctx, ev.ID, events.Judgement{Task: defs.EventTaskTriage, Model: "m", Summary: "A delivery.", Score: &low})
	require.NoError(t, err)
	env.enable(t, nil)

	box := &aiToolbox{api: env.api, actorID: "instruction:chosen-model", onBehalfOf: autoOnBehalfOf}
	res, attrs, err := alertTool.run(ctx, box, toolInput(map[string]any{"event": ev.ID, "reason": "A courier left a parcel at the garage, as you asked to be told."}))
	require.NoError(t, err)
	require.False(t, res.IsError)
	require.Equal(t, "ok", attrs["result"])

	rows, _, err := env.api.Store.Events.List(ctx, store.ListEventsFilter{Alerts: true, Limit: 10})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, ev.ID, rows[0].ID)
	got, err := env.svc.Get(ctx, ev.ID)
	require.NoError(t, err)
	require.True(t, got.Assistant.Alert)
	require.Equal(t, 15, *got.Assistant.Score, "the triage verdict is kept")
	last := got.Steps[len(got.Steps)-1]
	require.Equal(t, "Raised to an alert. A courier left a parcel at the garage, as you asked to be told.", last.Text)
	require.Equal(t, "chosen-model", last.Model)

	_, _, err = alertTool.run(ctx, box, toolInput(map[string]any{"event": "nope", "reason": "x"}))
	require.ErrorIs(t, err, errAINoSuchEvent)
	_, _, err = alertTool.run(ctx, box, toolInput(map[string]any{"event": ev.ID, "reason": " "}))
	require.Error(t, err)
}
