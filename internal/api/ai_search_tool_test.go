package api //nolint:revive

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/ai"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/rbac"
	"github.com/bluenviron/mediamtx/internal/store"
)

func TestSearchFootageToolIsListed(t *testing.T) {
	// Right after search_events, for anyone who may watch recordings.
	names := toolNames(aiToolDefs(rbac.RoleViewer))
	require.Contains(t, names, "search_footage")
	for i, n := range names {
		if n == "search_events" {
			require.Equal(t, "search_footage", names[i+1])
		}
	}
	require.Contains(t, toolNames(aiToolDefsOf(caseChatTools, rbac.RoleViewer)), "search_footage")
	require.Contains(t, toolNames(aiToolDefsOf(aiReadTools, aiServiceRole)), "search_footage")
	require.NotContains(t, toolNames(aiToolDefs(rbac.RoleAudit)), "search_footage")

	// No property is required, and the prompt says when to use it.
	for _, d := range aiToolDefs(rbac.RoleViewer) {
		if d.Name == "search_footage" {
			require.Empty(t, d.Required)
			require.Len(t, d.Properties, 6)
		}
	}
	require.Contains(t, aiSystemPrompt, "1. Find the time first. Use search_events, search_footage and list_recordings to narrow where to look before decoding anything. search_footage finds footage by what was in it, and by words when it has been described.\n")
}

func TestSearchFootageTool(t *testing.T) {
	env := newAITestEnv(t)
	st := env.api.Store
	ctx := context.Background()
	day := time.Date(2026, 12, 1, 0, 0, 0, 0, time.Local)
	at := func(h, m, s int) time.Time {
		return day.Add(time.Duration(h)*time.Hour + time.Duration(m)*time.Minute + time.Duration(s)*time.Second)
	}
	const front, yard = "cam-front", "cam-yard"

	footageSeed(t, st, store.FootageSegment{
		CameraID: front, Path: "/recordings/front/2026-12-01_10-00-00-000000.mp4",
		StartedAt: at(10, 0, 0), EndedAt: at(11, 0, 0), Final: true, WatchedPct: 100, MotionPct: 12,
		Objects: []store.FootageCount{{Label: "person", Kind: "person", Count: 2}},
		Events:  []store.FootageCount{{Label: "doorbell", Count: 1}},
		Kinds:   []string{"doorbell", "person"},
		Moments: []store.FootageMoment{{At: at(10, 12, 5), What: "person"}, {At: at(10, 12, 40), What: "doorbell"}},
		Class:   store.FootageInteresting,
	}, "A white van stops at the gate and a man carries a parcel to the door.")
	footageSeed(t, st, store.FootageSegment{
		CameraID: yard, Path: "/recordings/yard/2026-12-01_12-00-00-000000.mp4",
		StartedAt: at(12, 0, 0), EndedAt: at(12, 20, 0), WatchedPct: 40, MotionPct: 30,
		Events: []store.FootageCount{{Label: "motion", Count: 4}}, Kinds: []string{"motion"},
		Class: store.FootageUnknown, DescState: store.FootageDescWanted,
	}, "")

	box := &aiToolbox{api: env.api, role: rbac.RoleViewer, actorID: "copilot:claude-opus-5-5", onBehalfOf: "user-1", correlationID: "corr-footage"}
	call := func(in map[string]any) ai.ToolResult {
		t.Helper()
		raw, err := json.Marshal(in)
		require.NoError(t, err)
		return box.Call(ctx, ai.ToolCall{ID: "t1", Name: "search_footage", Input: raw})
	}
	type row struct {
		Camera          string `json:"camera"`
		From            string `json:"from"`
		To              string `json:"to"`
		InProgress      bool   `json:"in_progress"`
		OpenAt          string `json:"open_at"`
		MovementPercent *int   `json:"movement_percent"`
		Objects         []string
		Events          []string
		Moments         []struct{ At, What string }
		Description     *string `json:"description"`
		Described       bool    `json:"described"`
	}
	read := func(res ai.ToolResult) ([]row, string) {
		t.Helper()
		require.False(t, res.IsError, res.Text)
		var out struct {
			Footage []row  `json:"footage"`
			Note    string `json:"note"`
		}
		require.NoError(t, json.Unmarshal([]byte(res.Text), &out))
		return out.Footage, out.Note
	}
	rfc := func(v time.Time) string { return v.Format(time.RFC3339) }

	// No argument at all: everything, newest first.
	res := call(map[string]any{})
	rows, note := read(res)
	require.Equal(t, "Found 2 stretches of footage", res.Summary)
	require.Empty(t, note)
	require.Len(t, rows, 2)
	require.NotContains(t, res.Text, ".mp4")

	now, door := rows[0], rows[1]
	require.Equal(t, yard, now.Camera)
	require.True(t, now.InProgress)
	require.Nil(t, now.MovementPercent, "not watched: the movement number means nothing")
	require.Equal(t, []string{"motion ×4"}, now.Events)
	require.Empty(t, now.Objects)
	require.Empty(t, now.Moments)
	require.Nil(t, now.Description)
	require.False(t, now.Described)
	require.Equal(t, rfc(at(12, 0, 0)), now.OpenAt)

	require.Equal(t, front, door.Camera)
	require.Equal(t, rfc(at(10, 0, 0)), door.From)
	require.Equal(t, rfc(at(11, 0, 0)), door.To)
	require.False(t, door.InProgress)
	require.NotContains(t, res.Text[strings.Index(res.Text, front):], "in_progress", "left out unless true")
	require.Equal(t, 12, *door.MovementPercent)
	require.Equal(t, []string{"person ×2"}, door.Objects)
	require.Equal(t, []string{"doorbell ×1"}, door.Events)
	require.Len(t, door.Moments, 2)
	require.Equal(t, rfc(at(10, 12, 40)), door.Moments[1].At)
	require.Equal(t, "doorbell", door.Moments[1].What)
	require.Contains(t, *door.Description, "white van")
	require.True(t, door.Described)
	require.Equal(t, rfc(at(10, 12, 5)), door.OpenAt)

	// Words, a kind, and a range: the summary says the range, the
	// player opens at the kind, and the audit entry says what was
	// searched for.
	long := "white van " + strings.Repeat("x", 100)
	res = call(map[string]any{
		"camera": front, "from": rfc(at(9, 0, 0)), "to": rfc(at(13, 0, 0)),
		"words": "white vans", "kind": "doorbell", "min_motion": 10,
	})
	rows, _ = read(res)
	require.Len(t, rows, 1)
	require.Equal(t, rfc(at(10, 12, 40)), rows[0].OpenAt)
	require.Equal(t, "Found 1 stretches of footage, "+clockSpan(at(9, 0, 0), at(13, 0, 0)), res.Summary)

	rows, _ = read(call(map[string]any{"words": "bicycle"}))
	require.Empty(t, rows)
	rows, _ = read(call(map[string]any{"kind": "motion"}))
	require.Len(t, rows, 1)
	require.Equal(t, yard, rows[0].Camera)
	rows, _ = read(call(map[string]any{"min_motion": 20}))
	require.Len(t, rows, 1)
	rows, _ = read(call(map[string]any{"from": rfc(at(11, 30, 0))}))
	require.Len(t, rows, 1)
	require.Equal(t, yard, rows[0].Camera)
	read(call(map[string]any{"words": long}))

	// What cannot be read is refused in the words the other tools use.
	bad := call(map[string]any{"from": "yesterday"})
	require.True(t, bad.IsError)
	require.Equal(t, "from must be an RFC 3339 time with an offset, such as 2026-12-01T14:00:00-06:00", bad.Text)
	bad = call(map[string]any{"to": "noon"})
	require.True(t, bad.IsError)
	require.Contains(t, bad.Text, "to must be an RFC 3339 time with an offset")
	bad = call(map[string]any{"from": rfc(at(11, 0, 0)), "to": rfc(at(10, 0, 0))})
	require.True(t, bad.IsError)
	require.Equal(t, "to must be after from", bad.Text)
	require.True(t, call(map[string]any{"kind": "Person!"}).IsError)
	require.True(t, call(map[string]any{"min_motion": 101}).IsError)
	require.True(t, call(map[string]any{"limit": 500}).IsError, "an argument the tool does not have")

	// A role that may not watch recordings is refused.
	denied := (&aiToolbox{api: env.api, role: rbac.RoleAudit, actorID: "copilot:m", onBehalfOf: "user-2"}).
		Call(ctx, ai.ToolCall{Name: "search_footage", Input: json.RawMessage(`{}`)})
	require.True(t, denied.IsError)

	var entries []defs.AuditLogEntry
	for _, e := range auditActions(t)[auditActionAIToolCalled] {
		if e.CorrelationID == "corr-footage" {
			entries = append(entries, e)
		}
	}
	require.NotEmpty(t, entries)
	for _, e := range entries {
		require.Equal(t, "search_footage", e.ResourceID)
		require.Equal(t, "user-1", e.Attributes["on_behalf_of"])
		require.NotContains(t, e.Attributes, "frame_count", "the tool looks at no picture")
	}
	// The first call had nothing to say; the second says all of it.
	require.Equal(t, map[string]string{"tool": "search_footage", "on_behalf_of": "user-1"}, entries[0].Attributes)
	require.Equal(t, map[string]string{
		"tool": "search_footage", "on_behalf_of": "user-1", "camera": front,
		"from": at(9, 0, 0).UTC().Format(time.RFC3339), "to": at(13, 0, 0).UTC().Format(time.RFC3339),
		"words": "white vans", "kind": "doorbell", "min_motion": "10",
	}, entries[1].Attributes)
	var longest string
	for _, e := range entries {
		if len(e.Attributes["words"]) > len(longest) {
			longest = e.Attributes["words"]
		}
	}
	require.Len(t, []rune(longest), aiToolAuditWords)
	require.Equal(t, long[:aiToolAuditWords], longest)

	// More than a page: the note says so.
	for i := 0; i < aiToolMaxFootageRows; i++ {
		start := at(14, 0, 0).Add(time.Duration(i) * time.Hour)
		footageSeed(t, st, store.FootageSegment{
			CameraID: front, Path: "/recordings/front/more-" + start.Format("2006-01-02_15") + ".mp4",
			StartedAt: start, EndedAt: start.Add(time.Hour), Final: true, Kinds: []string{"person"},
			Class: store.FootageInteresting,
		}, "")
	}
	res = call(map[string]any{})
	rows, note = read(res)
	require.Len(t, rows, aiToolMaxFootageRows)
	require.Equal(t, "Only the first 30 are shown; narrow the range or add words to see the rest.", note)
	require.Equal(t, "Found 30 stretches of footage", res.Summary)
}

// The switch that lets footage with nothing in it be removed sooner
// takes exactly true or false, and changing it is a retention change
// to the audit rules.
func TestSystemSettings_KeepInterestingFootage(t *testing.T) {
	_, hc, st, _ := startSystemAPI(t)
	patch := func(value string) int {
		t.Helper()
		body, _ := json.Marshal(map[string]string{"retention_keep_interesting": value})
		req, _ := http.NewRequest(http.MethodPatch,
			"http://localhost:9997/v1/system/settings", strings.NewReader(string(body)))
		req.Header.Set("Content-Type", "application/json")
		res, err := hc.Do(req)
		require.NoError(t, err)
		defer res.Body.Close()
		return res.StatusCode
	}
	stored := func() string {
		t.Helper()
		got, err := st.SystemSettings.Get(context.Background(), "retention_keep_interesting")
		require.NoError(t, err)
		return got.Value
	}

	require.Equal(t, "false", stored(), "off until someone switches it on")
	require.Equal(t, http.StatusOK, patch("true"))
	require.Equal(t, "true", stored())
	for _, bad := range []string{"yes", "", "1", "True", " true"} {
		require.Equal(t, http.StatusBadRequest, patch(bad), "%q", bad)
		require.Equal(t, "true", stored())
	}
	require.Equal(t, http.StatusOK, patch("false"))
	require.Equal(t, "false", stored())
}

func TestAuditRulesSeeFootageTiers(t *testing.T) {
	settings := func(keys string) *defs.AuditLogEntry {
		return &defs.AuditLogEntry{Action: "system.settings_updated", Attributes: map[string]string{"keys": keys}}
	}
	require.True(t, isRetentionChange(settings("retention_keep_interesting")))
	require.True(t, isRetentionChange(settings("language,retention_keep_interesting,site_name")))
	require.True(t, isRetentionChange(settings("storage_pressure_enabled")))
	require.False(t, isRetentionChange(settings("site_name,timezone")))

	require.True(t, isFootageRemoval(&defs.AuditLogEntry{Action: "storage.tier_cleanup"}))
	require.True(t, isFootageRemoval(&defs.AuditLogEntry{Action: "storage.pressure_cleanup"}))
	require.False(t, isFootageRemoval(&defs.AuditLogEntry{Action: "storage.volume_added"}))
}
