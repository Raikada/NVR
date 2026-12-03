// Tests of the assistant's event tools with one event per occurrence:
// finding events by the thing they are about, reading an event's trail
// and what the assistant made of it, and which stored picture it is
// shown.
package api //nolint:revive

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/detect"
	"github.com/bluenviron/mediamtx/internal/frames"
	"github.com/bluenviron/mediamtx/internal/rbac"
	"github.com/bluenviron/mediamtx/internal/store"
)

func TestSearchEventsByThingAndGetEventTrail(t *testing.T) {
	env := newCaseChatEnv(t)
	insertCameras(t, env)
	ctx := context.Background()
	at := env.base.UTC()
	last := at.Add(90 * time.Second)
	score := 0.87
	steps, err := json.Marshal([]defs.EventStep{
		{At: at, By: defs.EventByCamera, Source: "onvif", Said: "motion", Count: 3, LastAt: &last},
		{At: at.Add(time.Second), By: defs.EventByLocalDetection, Said: "animal", Label: "dog", Score: score, Model: "yolo26n"},
		{At: at.Add(3 * time.Second), By: defs.EventByAssistant, Said: defs.EventTaskNotification, Model: "claude-opus-5-5", Title: "Dog in the garden", Text: "A dog is loose in the garden.", Urgency: "low"},
	})
	require.NoError(t, err)
	judgement, err := json.Marshal(defs.EventAssistant{
		Task: defs.EventTaskNotification, Title: "Dog in the garden", Summary: "A dog is loose in the garden.",
		Urgency: "low", Model: "claude-opus-5-5", At: at.Add(3 * time.Second),
	})
	require.NoError(t, err)
	for _, ev := range []*store.Event{
		{
			ID: "ev-dog", CameraID: env.cam1, TypeID: "animal", Source: detect.EventSource, Label: "dog",
			LastAt: last, Reports: 4, StepsJSON: string(steps),
		},
		{ID: "ev-cat", CameraID: env.cam1, TypeID: "animal", Source: detect.EventSource, Label: "cat"},
		{ID: "ev-backpack", CameraID: env.cam2, TypeID: "object", Source: detect.EventSource, Label: "backpack"},
		// An event from before events said what the thing was.
		{ID: "ev-old", CameraID: env.cam2, TypeID: "person", Source: "onvif"},
	} {
		ev.OccurredAt, ev.ReceivedAt, ev.Severity = at, at, "info"
		ev.PayloadJSON, ev.ExpiresAt = `{}`, time.Now().Add(time.Hour)
		require.NoError(t, env.api.Store.Events.Insert(ctx, ev))
	}
	// A join and a judgement, as the events service stores them.
	_, err = env.api.Store.Events.Join(ctx, store.EventJoin{ID: "ev-dog", At: last, StepsJSON: string(steps)})
	require.NoError(t, err)
	_, err = env.api.Store.Events.SetAssistant(ctx, "ev-dog", string(judgement), string(steps))
	require.NoError(t, err)

	box := &aiToolbox{api: env.api, role: rbac.RoleAdmin}
	type row struct {
		ID      string `json:"id"`
		Kind    string `json:"kind"`
		Thing   string `json:"thing"`
		Title   string `json:"title"`
		Reports int    `json:"reports"`
		Until   string `json:"until"`
	}
	search := func(args map[string]any) ([]row, map[string]string) {
		t.Helper()
		args["from"], args["to"] = at.Add(-time.Minute).Format(time.RFC3339), at.Add(time.Minute).Format(time.RFC3339)
		res, attrs, err := toolSearchEvents(ctx, box, toolInput(args))
		require.NoError(t, err)
		var out struct {
			Events []row `json:"events"`
		}
		require.NoError(t, json.Unmarshal([]byte(res.Text), &out))
		return out.Events, attrs
	}
	ids := func(rows []row) []string {
		out := []string{}
		for _, r := range rows {
			out = append(out, r.ID)
		}
		return out
	}

	all, attrs := search(map[string]any{})
	require.ElementsMatch(t, []string{"ev-dog", "ev-cat", "ev-backpack", "ev-old"}, ids(all))
	require.NotContains(t, attrs, "thing")
	for _, r := range all {
		switch r.ID {
		case "ev-dog":
			require.Equal(t, row{
				ID: "ev-dog", Kind: "animal", Thing: "dog", Title: "Dog in the garden",
				Reports: 5, Until: last.Local().Format(time.RFC3339),
			}, r)
		case "ev-old":
			// One report, no label, never judged: only what it always had.
			require.Equal(t, row{ID: "ev-old", Kind: "person"}, r)
		case "ev-cat":
			require.Equal(t, row{ID: "ev-cat", Kind: "animal", Thing: "cat"}, r)
		}
	}

	// By the detector's word, however it is typed.
	dogs, attrs := search(map[string]any{"thing": " Dog "})
	require.Equal(t, []string{"ev-dog"}, ids(dogs))
	require.Equal(t, "dog", attrs["thing"])
	bags, _ := search(map[string]any{"thing": "backpack", "kind": "object"})
	require.Equal(t, []string{"ev-backpack"}, ids(bags))
	none, _ := search(map[string]any{"thing": "dog", "camera": env.cam2})
	require.Empty(t, none)
	none, _ = search(map[string]any{"thing": "giraffe"})
	require.Empty(t, none)
	animals, _ := search(map[string]any{"kind": "animal"})
	require.ElementsMatch(t, []string{"ev-dog", "ev-cat"}, ids(animals))

	// get_event: the trail and the judgement.
	get := func(id string) map[string]json.RawMessage {
		t.Helper()
		res, _, err := toolGetEvent(ctx, box, toolInput(map[string]any{"event_id": id}))
		require.NoError(t, err)
		var out map[string]json.RawMessage
		require.NoError(t, json.Unmarshal([]byte(res.Text), &out))
		return out
	}
	dog := get("ev-dog")
	require.JSONEq(t, `"dog"`, string(dog["thing"]))
	require.JSONEq(t, `5`, string(dog["reports"]))
	var trail []defs.EventStep
	require.NoError(t, json.Unmarshal(dog["reported_by"], &trail))
	require.Len(t, trail, 3)
	require.Equal(t, defs.EventByCamera, trail[0].By)
	require.Equal(t, 3, trail[0].Count)
	require.Equal(t, defs.EventByLocalDetection, trail[1].By)
	require.Equal(t, "dog", trail[1].Label)
	require.Equal(t, defs.EventByAssistant, trail[2].By)
	var judged defs.EventAssistant
	require.NoError(t, json.Unmarshal(dog["assistant"], &judged))
	require.Equal(t, "Dog in the garden", judged.Title)
	require.Equal(t, "A dog is loose in the garden.", judged.Summary)

	old := get("ev-old")
	for _, key := range []string{"thing", "reports", "until", "reported_by", "assistant"} {
		require.NotContains(t, old, key)
	}

	// Both tools tell the model what an event is now.
	for _, tool := range aiTools {
		switch tool.def.Name {
		case "search_events":
			require.Contains(t, tool.def.Description, "An event is one occurrence and may stand for several reports")
			require.Contains(t, tool.def.Properties, "thing")
		case "get_event":
			require.Contains(t, tool.def.Description, "An event is one occurrence and may stand for several reports")
		}
	}
	require.Contains(t, searchFootageTool.def.Properties["kind"].(map[string]any)["description"], "object")
}

// The picture the assistant is shown of an event: the one local
// detection kept when there is one, because the thing is in it; then
// the camera's own; then its thumbnail.
func TestEventSnapshotPrefersTheBestPicture(t *testing.T) {
	env := newCaseChatEnv(t)
	insertCameras(t, env)
	ctx := context.Background()
	dir := t.TempDir()
	add := func(id string, pictures map[string]int) {
		t.Helper()
		require.NoError(t, env.api.Store.Events.Insert(ctx, &store.Event{
			ID: id, CameraID: env.cam1, TypeID: "person", Source: "onvif", OccurredAt: env.base.UTC(),
			Severity: "info", PayloadJSON: `{}`, ExpiresAt: time.Now().Add(time.Hour),
		}))
		for kind, width := range pictures {
			var data []byte
			if width > 0 {
				jpg, err := frames.JPEG(image.NewRGBA(image.Rect(0, 0, width, 36)), 0)
				require.NoError(t, err)
				data = jpg
			} else {
				// A JPEG header with nothing behind it.
				data = []byte{0xFF, 0xD8, 0xFF, 0xE0, 0, 0}
			}
			path := filepath.Join(dir, id+"-"+kind+".jpg")
			require.NoError(t, os.WriteFile(path, data, 0o600))
			require.NoError(t, env.api.Store.EventSnapshots.Insert(ctx, &store.EventSnapshot{
				EventID: id, Kind: kind, Path: path, SizeBytes: int64(len(data)),
			}))
		}
	}
	add("ev-all", map[string]int{"best": 48, "full": 64, "thumb": 32})
	add("ev-camera", map[string]int{"full": 64, "thumb": 32})
	add("ev-broken-best", map[string]int{"best": 0, "full": 64})
	add("ev-none", nil)

	box := &aiToolbox{api: env.api, role: rbac.RoleAdmin}
	width := func(jpg []byte) int {
		t.Helper()
		cfg, _, err := image.DecodeConfig(bytes.NewReader(jpg))
		require.NoError(t, err)
		return cfg.Width
	}

	jpg, kind, stored := box.eventSnapshotJPEG(ctx, "ev-all")
	require.Equal(t, detect.SnapshotKindBest, kind)
	require.True(t, stored)
	require.Equal(t, 48, width(jpg))

	jpg, kind, _ = box.eventSnapshotJPEG(ctx, "ev-camera")
	require.Equal(t, "full", kind)
	require.Equal(t, 64, width(jpg))

	// A best picture that cannot be read does not hide the camera's.
	jpg, kind, _ = box.eventSnapshotJPEG(ctx, "ev-broken-best")
	require.Equal(t, "full", kind)
	require.Equal(t, 64, width(jpg))

	jpg, kind, stored = box.eventSnapshotJPEG(ctx, "ev-none")
	require.Nil(t, jpg)
	require.Empty(t, kind)
	require.False(t, stored)
	require.Equal(t, []string{"best", "full", "thumb"}, eventSnapshotKinds)

	// get_event says which picture it is.
	res, _, err := toolGetEvent(ctx, box, toolInput(map[string]any{"event_id": "ev-all"}))
	require.NoError(t, err)
	require.Len(t, res.Images, 1)
	require.Equal(t, 48, width(res.Images[0]))
	require.Contains(t, res.Text, "the picture local detection kept of this event")
	res, _, err = toolGetEvent(ctx, box, toolInput(map[string]any{"event_id": "ev-camera"}))
	require.NoError(t, err)
	require.Contains(t, res.Text, "the picture the camera sent with this event")
}
