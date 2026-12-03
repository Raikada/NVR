// Package api: one event per occurrence on GET /v1/events and the stream.
package api //nolint:revive

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/events"
	"github.com/bluenviron/mediamtx/internal/store"
)

// getJSON reads the whole answer of a GET and decodes it into out.
func getJSON(t *testing.T, hc *http.Client, path string, out any) []byte {
	t.Helper()
	res, err := hc.Get("http://localhost:9997" + path)
	require.NoError(t, err)
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, res.StatusCode, "%s", body)
	require.NoError(t, json.Unmarshal(body, out))
	return body
}

// localDetectionReport is a report as local detection makes it.
func localDetectionReport(camID, typeID, label string, at time.Time) *events.Event {
	box := [4]float64{0.1, 0.2, 0.3, 0.4}
	return &events.Event{
		CameraID: camID, TypeID: typeID, Source: "local_detection", Label: label,
		OccurredAt: at, ReceivedAt: at, Severity: "info",
		PayloadJSON: json.RawMessage(`{"label":"` + label + `","score":0.87}`),
		Steps: []defs.EventStep{{
			By: defs.EventByLocalDetection, Said: typeID, Label: label, Score: 0.87,
			TrackID: "t7", Box: &box, Model: "yolo26n",
		}},
	}
}

func TestV1EventsOneEventFields(t *testing.T) {
	_, hc, st, svc := startEventsAPI(t)
	ctx := context.Background()
	for _, id := range []string{"cam-one", "cam-two"} {
		require.NoError(t, st.Cameras.Insert(ctx, &store.Camera{
			ID: id, Name: strings.ReplaceAll(id, "-", "_"), SourceType: "rtsp", SourceURL: "rtsp://192.0.2.1/s",
		}))
	}
	t0 := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)

	// A row as v1.17.3 wrote it: no label, no trail.
	require.NoError(t, st.Events.Insert(ctx, &store.Event{
		ID: "old-row", CameraID: "cam-two", TypeID: "person", Source: "amcrest",
		OccurredAt: t0.Add(-time.Hour), ReceivedAt: t0.Add(-time.Hour), Severity: "info",
		PayloadJSON: `{"old":true}`, ExpiresAt: t0.Add(24 * time.Hour),
	}))

	// The camera reports motion; a second later local detection says dog;
	// the camera reports motion twice more; the assistant judges it.
	motion := &events.Event{
		CameraID: "cam-one", TypeID: "motion", Source: "amcrest",
		OccurredAt: t0, ReceivedAt: t0, Severity: "info", PayloadJSON: json.RawMessage(`{"cam":1}`),
	}
	require.NoError(t, svc.Insert(ctx, motion))
	dog := localDetectionReport("cam-one", "animal", "dog", t0.Add(time.Second))
	require.NoError(t, svc.Insert(ctx, dog))
	require.Equal(t, motion.ID, dog.ID)
	require.Equal(t, events.Upgraded, dog.Change)
	for _, sec := range []int{20, 40} {
		at := t0.Add(time.Duration(sec) * time.Second)
		rep := &events.Event{CameraID: "cam-one", TypeID: "motion", Source: "amcrest", OccurredAt: at, ReceivedAt: at}
		require.NoError(t, svc.Insert(ctx, rep))
		require.Equal(t, motion.ID, rep.ID)
	}
	_, err := svc.Judge(ctx, motion.ID, events.Judgement{
		Task: defs.EventTaskNotification, Model: "chosen-model", Title: "Dog in the yard",
		Summary: "A dog walked across the yard and left.", Urgency: "low", At: t0.Add(50 * time.Second),
	})
	require.NoError(t, err)
	// A cat at the other camera, for the label filter.
	cat := localDetectionReport("cam-two", "animal", "cat", t0.Add(2*time.Second))
	require.NoError(t, svc.Insert(ctx, cat))

	type wire struct {
		ID         string               `json:"id"`
		TypeID     string               `json:"type_id"`
		Source     string               `json:"source"`
		OccurredAt time.Time            `json:"occurred_at"`
		ReceivedAt time.Time            `json:"received_at"`
		Payload    json.RawMessage      `json:"payload"`
		Label      string               `json:"label"`
		LastAt     *time.Time           `json:"last_at"`
		Reports    int                  `json:"reports"`
		Steps      []defs.EventStep     `json:"steps"`
		Assistant  *defs.EventAssistant `json:"assistant"`
		UpdatedAt  *time.Time           `json:"updated_at"`
	}
	var list struct {
		Items     []json.RawMessage `json:"items"`
		ItemCount int               `json:"item_count"`
	}
	getJSON(t, hc, "/v1/events", &list)
	require.Equal(t, 3, list.ItemCount, "one event per occurrence: the dog, the cat and the old row")

	byID := map[string]wire{}
	rawByID := map[string]string{}
	for _, raw := range list.Items {
		var w wire
		require.NoError(t, json.Unmarshal(raw, &w))
		byID[w.ID] = w
		rawByID[w.ID] = string(raw)
	}

	// The upgraded event reads like a local-detection event; the first
	// report is steps[0]; its id and times are the first report's.
	got := byID[motion.ID]
	require.Equal(t, "animal", got.TypeID)
	require.Equal(t, "local_detection", got.Source)
	require.JSONEq(t, `{"label":"dog","score":0.87}`, string(got.Payload))
	require.Equal(t, "dog", got.Label)
	require.Equal(t, 4, got.Reports)
	require.True(t, got.OccurredAt.Equal(t0) && got.ReceivedAt.Equal(t0))
	require.NotNil(t, got.LastAt)
	require.True(t, got.LastAt.Equal(t0.Add(40*time.Second)))
	require.NotNil(t, got.UpdatedAt)
	require.Len(t, got.Steps, 3)
	require.Equal(t, defs.EventByCamera, got.Steps[0].By)
	require.Equal(t, "amcrest", got.Steps[0].Source)
	require.Equal(t, "motion", got.Steps[0].Said)
	require.Equal(t, 3, got.Steps[0].Count)
	require.NotNil(t, got.Steps[0].LastAt)
	require.Equal(t, defs.EventByLocalDetection, got.Steps[1].By)
	require.Equal(t, "dog", got.Steps[1].Label)
	require.Equal(t, 0.87, got.Steps[1].Score)
	require.Equal(t, "yolo26n", got.Steps[1].Model)
	require.NotNil(t, got.Steps[1].Box)
	require.Equal(t, defs.EventByAssistant, got.Steps[2].By)
	require.Equal(t, defs.EventTaskNotification, got.Steps[2].Said)
	require.Equal(t, "Dog in the yard", got.Steps[2].Title)
	require.NotNil(t, got.Assistant)
	require.Equal(t, "Dog in the yard", got.Assistant.Title)
	require.Equal(t, "A dog walked across the yard and left.", got.Assistant.Summary)
	require.Equal(t, "low", got.Assistant.Urgency)
	require.Equal(t, "chosen-model", got.Assistant.Model)
	require.Equal(t, defs.EventTaskNotification, got.Assistant.Task)

	// An event with one report says nothing about reports or last_at.
	one := rawByID[cat.ID]
	require.Contains(t, one, `"label":"cat"`)
	require.Contains(t, one, `"steps":[`)
	for _, absent := range []string{`"reports"`, `"last_at"`, `"assistant"`, `"updated_at"`} {
		require.NotContains(t, one, absent)
	}

	// A row from before carries none of the new fields.
	old := rawByID["old-row"]
	require.NotEmpty(t, old)
	for _, absent := range []string{`"label"`, `"last_at"`, `"reports"`, `"steps"`, `"assistant"`, `"updated_at"`} {
		require.NotContains(t, old, absent)
	}
	require.Contains(t, old, `"type_id":"person"`)
	require.Contains(t, old, `"payload":{"old":true}`)

	// GET /v1/events/{id} carries the same.
	var single wire
	getJSON(t, hc, "/v1/events/"+motion.ID, &single)
	require.Equal(t, "dog", single.Label)
	require.Equal(t, 4, single.Reports)
	require.Len(t, single.Steps, 3)
	require.NotNil(t, single.Assistant)

	// The label filter: exact labels, comma-separated.
	ids := func(query string) []string {
		var l struct {
			Items []wire `json:"items"`
		}
		getJSON(t, hc, "/v1/events?"+query, &l)
		var out []string
		for _, w := range l.Items {
			out = append(out, w.ID)
		}
		return out
	}
	require.Equal(t, []string{motion.ID}, ids("label=dog"))
	require.ElementsMatch(t, []string{motion.ID, cat.ID}, ids("label="+url.QueryEscape("dog,cat")))
	require.Empty(t, ids("label=horse"))
	require.Empty(t, ids("label=do"))
	require.Equal(t, []string{cat.ID}, ids("label="+url.QueryEscape("dog,cat")+"&camera_id=cam-two"))
	// type_id finds the upgraded event by the type it has now.
	require.ElementsMatch(t, []string{motion.ID, cat.ID}, ids("type_id=animal"))
	require.Empty(t, ids("type_id=motion"))
}

// The stream sends a new event and every later change of it, each as a
// plain data message, with "Change" saying which and the same "ID".
func TestEventsStream_SendsChangesOfAnEvent(t *testing.T) {
	_, _, st, svc := startEventsAPI(t)
	ctx := context.Background()
	require.NoError(t, st.Cameras.Insert(ctx, &store.Camera{
		ID: "cam-stream", Name: "cam_stream", SourceType: "rtsp", SourceURL: "rtsp://192.0.2.1/s",
	}))

	streamCtx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	req, _ := http.NewRequestWithContext(streamCtx, http.MethodGet, "http://localhost:9997/v1/events/stream", nil)
	tr := &http.Transport{}
	t.Cleanup(tr.CloseIdleConnections)
	resp, err := (&http.Client{Transport: tr}).Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { resp.Body.Close() })
	require.Equal(t, http.StatusOK, resp.StatusCode)

	// A second stream that asks for person events only: it must not get
	// the event while it is motion, and must get it once it is a person.
	req2, _ := http.NewRequestWithContext(streamCtx, http.MethodGet, "http://localhost:9997/v1/events/stream?type=person", nil)
	resp2, err := (&http.Client{Transport: tr}).Do(req2)
	require.NoError(t, err)
	t.Cleanup(func() { resp2.Body.Close() })

	// lines hands over what a stream sends, line by line.
	lines := func(body io.Reader) <-chan string {
		ch := make(chan string, 64)
		go func() {
			defer close(ch)
			br := bufio.NewReader(body)
			for {
				line, err := br.ReadString('\n')
				if err != nil {
					return
				}
				ch <- strings.TrimRight(line, "\n")
			}
		}()
		return ch
	}
	all, persons := lines(resp.Body), lines(resp2.Body)

	// Wait for both handlers to have subscribed: each sends ": ok" first.
	waitOK := func(ch <-chan string) {
		t.Helper()
		for {
			select {
			case line, ok := <-ch:
				require.True(t, ok, "the stream ended before it began")
				if line == ": ok" {
					return
				}
			case <-time.After(3 * time.Second):
				t.Fatal("no ': ok' from the stream")
			}
		}
	}
	waitOK(all)
	waitOK(persons)
	// ": ok" is written after the handler subscribed to the bus.

	t0 := time.Now().UTC()
	motion := &events.Event{CameraID: "cam-stream", TypeID: "motion", Source: "amcrest", OccurredAt: t0, ReceivedAt: t0}
	require.NoError(t, svc.Insert(ctx, motion))
	person := localDetectionReport("cam-stream", "person", "person", t0.Add(time.Second))
	require.NoError(t, svc.Insert(ctx, person))
	require.Equal(t, motion.ID, person.ID)
	again := localDetectionReport("cam-stream", "person", "person", t0.Add(2*time.Second))
	require.NoError(t, svc.Insert(ctx, again))
	_, err = svc.Judge(ctx, motion.ID, events.Judgement{
		Task: defs.EventTaskNotification, Model: "chosen-model", Title: "Someone at the gate", Summary: "A person came to the gate.",
	})
	require.NoError(t, err)

	type msg struct {
		ID        string
		TypeID    string
		Change    string
		Label     string
		Reports   int
		Steps     []defs.EventStep
		Assistant *defs.EventAssistant
	}
	// next returns the stream's next data message. Nothing but data
	// lines, comments and blank lines may be on the stream: an "event:"
	// line would keep the message from EventSource.onmessage.
	next := func(ch <-chan string) msg {
		t.Helper()
		for {
			select {
			case line, ok := <-ch:
				require.True(t, ok, "the stream ended")
				if line == "" || strings.HasPrefix(line, ":") {
					continue
				}
				require.True(t, strings.HasPrefix(line, "data: "), "unexpected line on the stream: %q", line)
				var m msg
				require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &m))
				return m
			case <-time.After(3 * time.Second):
				t.Fatal("no message from the stream")
			}
		}
	}

	first := next(all)
	require.Equal(t, "", first.Change)
	require.Equal(t, "motion", first.TypeID)
	require.Equal(t, motion.ID, first.ID)
	require.Len(t, first.Steps, 1)

	second := next(all)
	require.Equal(t, "upgraded", second.Change)
	require.Equal(t, motion.ID, second.ID)
	require.Equal(t, "person", second.TypeID)
	require.Equal(t, "person", second.Label)
	require.Equal(t, 2, second.Reports)
	require.Len(t, second.Steps, 2)

	third := next(all)
	require.Equal(t, "repeated", third.Change)
	require.Equal(t, motion.ID, third.ID)
	require.Equal(t, 3, third.Reports)

	fourth := next(all)
	require.Equal(t, "judged", fourth.Change)
	require.Equal(t, motion.ID, fourth.ID)
	require.NotNil(t, fourth.Assistant)
	require.Equal(t, "Someone at the gate", fourth.Assistant.Title)

	// The filtered stream starts at the upgrade.
	p := next(persons)
	require.Equal(t, "upgraded", p.Change)
	require.Equal(t, motion.ID, p.ID)
	require.Equal(t, "repeated", next(persons).Change)
	require.Equal(t, "judged", next(persons).Change)
	cancel()
}
