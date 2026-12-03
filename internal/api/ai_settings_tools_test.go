package api

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/rbac"
	"github.com/bluenviron/mediamtx/internal/store"
)

// set_camera_settings changes a camera's name and its motion events at
// once, through the handlers the Devices page uses.
func TestSetCameraSettingsChangesAtOnce(t *testing.T) {
	env := newApprovalEnv(t)
	// The test's cameras are rows of the store; settings live in the
	// configuration.
	cnf := tempConf(t, "paths:\n  cam1:\n    source: publisher\n")
	env.api.mutex.Lock()
	env.api.Conf = cnf
	env.api.mutex.Unlock()
	require.NoError(t, env.api.Store.Cameras.Insert(context.Background(), &store.Camera{
		ID: env.cam1, Name: "cam1", SourceType: "rtsp", SourceURL: "rtsp://192.0.2.1/s", Enabled: true,
	}))
	env.calls("Done.", toolCallOf("t1", "set_camera_settings", map[string]any{
		"camera": env.cam1, "name": "  Front door ", "motion_events": false, "motion_quiet_seconds": 45,
	}))
	code, _, msg := env.chat(t, defs.AIChatRequest{Message: "Call camera one Front door and stop its motion events."})
	require.Equal(t, http.StatusOK, code, msg)

	got, ok := env.api.cameraSettings(env.cam1, "")
	require.True(t, ok)
	row, err := env.api.Store.Cameras.GetByID(context.Background(), env.cam1)
	require.NoError(t, err)
	require.Equal(t, "Front door", row.DisplayName)
	require.False(t, got.MotionEvents)
	require.Equal(t, 45, got.MotionQuietSeconds)
	require.Empty(t, env.approvals(t), "nothing to approve")
}

// set_retention keeps footage longer at once. Keeping it for fewer days
// deletes footage: that only asks, and happens when the owner approves.
func TestSetRetentionShorterOnlyAsksUntilApproved(t *testing.T) {
	env := newApprovalEnv(t)
	rules := env.api.retentionRules()
	require.NotEmpty(t, rules)
	rule := rules[0]
	days := func() int {
		r, ok := env.api.retentionRule(rule.ID)
		require.True(t, ok)
		return r.KeepDays
	}
	longer := rule.KeepDays + 10

	env.calls("It keeps more now.", toolCallOf("t1", "set_retention", map[string]any{
		"rule": strings.ToUpper(rule.Name), "days": longer, "reason": "The owner asked.",
	}))
	code, _, msg := env.chat(t, defs.AIChatRequest{Message: "Keep recordings longer."})
	require.Equal(t, http.StatusOK, code, msg)
	require.Equal(t, longer, days(), "longer is done at once")
	require.Empty(t, env.approvals(t))

	shorter := longer - 3
	env.calls("I have asked.", toolCallOf("t2", "set_retention", map[string]any{
		"rule": rule.ID, "days": shorter, "reason": "The disk is nearly full.",
	}))
	code, events, msg := env.chat(t, defs.AIChatRequest{Message: "The disk is filling up."})
	require.Equal(t, http.StatusOK, code, msg)
	require.Equal(t, longer, days(), "shorter changes nothing until approved")
	var card *defs.AIApproval
	for _, ev := range events {
		if ev.Type == defs.AIChatEventApproval {
			card = ev.Approval
		}
	}
	require.NotNil(t, card, "the chat shows the card")
	require.Equal(t, defs.AIApprovalSetRetention, card.Action)
	require.Equal(t, defs.AIApprovalPending, card.State)
	require.Contains(t, card.Model.Name, rule.Name)
	require.Contains(t, card.Model.Name, "days instead of")
	require.NotEmpty(t, card.Model.Effects)
	require.Contains(t, card.Model.Effects[0], "cannot be undone")

	env.says("It is done.")
	code, decided, body := env.decide(t, card.ID, "approve")
	require.Equal(t, http.StatusOK, code, body)
	require.Equal(t, defs.AIApprovalWorking, decided.State)
	env.waitRuns()
	require.Equal(t, shorter, days())
	done := env.approval(t, card.ID)
	require.Equal(t, store.AIApprovalDone, done.State, done.Detail)
	require.Contains(t, done.Detail, "now keeps recordings for")
	// The card still reads as it was asked.
	require.Equal(t, card.Model.Name, env.card(t, card.ID).Model.Name)
}

// A declined request changes nothing.
func TestSetRetentionDeclined(t *testing.T) {
	env := newApprovalEnv(t)
	rule := env.api.retentionRules()[0]
	if rule.KeepDays < 2 {
		t.Skip("the test rule keeps one day")
	}
	env.calls("I have asked.", toolCallOf("t1", "set_retention", map[string]any{
		"rule": rule.ID, "days": rule.KeepDays - 1, "reason": "To save space.",
	}))
	code, _, msg := env.chat(t, defs.AIChatRequest{Message: "Save some space."})
	require.Equal(t, http.StatusOK, code, msg)
	asked := env.approvals(t)
	require.Len(t, asked, 1)
	env.says("Understood.")
	code, _, body := env.decide(t, asked[0].ID, "decline")
	require.Equal(t, http.StatusOK, code, body)
	env.waitRuns()
	now, _ := env.api.retentionRule(rule.ID)
	require.Equal(t, rule.KeepDays, now.KeepDays)
}

// The settings tools are an administrator's.
func TestSettingsToolsAreAdminOnly(t *testing.T) {
	for _, role := range []rbac.Role{rbac.RoleOperator, rbac.RoleViewer} {
		names := toolNames(aiToolDefs(role))
		for _, name := range []string{"get_camera_settings", "set_camera_settings", "get_retention", "set_retention"} {
			require.NotContains(t, names, name, role)
		}
	}
}
