package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/bluenviron/mediamtx/internal/ai"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/motion"
	"github.com/bluenviron/mediamtx/internal/rbac"
	"github.com/bluenviron/mediamtx/internal/store"
)

// The assistant's settings tools (ADR 0001 decision 24): it can read
// and change a camera's name and motion events, and how long each
// recording rule keeps footage. Motion events and retention go through
// the same handler the Devices and Storage pages use, so the checks and
// the audit entries are the same; a name is written to the camera's row. One change is not made at once: keeping
// footage for fewer days deletes footage, so it becomes a request the
// owner approves, like a model install.

// retentionDaysMax is the longest a rule may keep footage, in days. It
// is what the Storage page allows.
const retentionDaysMax = 3650

const aiCutSetting = "Cut off: the recorder cannot say whether the change was made. Read the settings again and make the change again if it is not there."

// errSettingsNobodyAsked refuses a change of settings in a turn nobody
// wrote, such as the one that tells the outcome of a request.
var errSettingsNobodyAsked = errors.New("settings are changed only when a person asks for it in a conversation")

// settingsTools are for administrators, in a chat and the inbox only.
var settingsTools = []aiTool{
	{
		def: ai.ToolDef{
			Name:        "get_camera_settings",
			Description: "Read one camera's settings: its name, the recording rule it uses and how many days that keeps footage, and whether its motion events are on. Read-only.",
			Properties:  map[string]any{"camera": prop("string", descCamera)},
			Required:    []string{"camera"},
		},
		perm: rbac.PermSystemSettingsWrite, adminOnly: true,
		run: toolGetCameraSettings,
	},
	{
		def: ai.ToolDef{
			Name: "set_camera_settings",
			Description: "Change one camera's settings. Give only what should change. The change is made at once and logged. " +
				"Turning motion events off stops this camera raising motion events at all; the quiet time is how long after one motion event the next is held back.",
			Properties: map[string]any{
				"camera":               prop("string", descCamera),
				"name":                 prop("string", "The name people see for the camera. At most 120 characters."),
				"motion_events":        prop("boolean", "Whether the camera's motion events are used."),
				"motion_quiet_seconds": prop("integer", "Seconds after a motion event before the next one counts."),
			},
			Required: []string{"camera"},
		},
		perm: rbac.PermSystemSettingsWrite, adminOnly: true, acts: true,
		run: toolSetCameraSettings,
		afterRestart: func(context.Context, *aiToolbox, *store.AIToolCall) aiSettled {
			return aiSettled{Text: aiCutSetting, Outcome: store.AICallUnknown}
		},
	},
	{
		def: ai.ToolDef{
			Name:        "get_retention",
			Description: "List the recording rules: how many days each keeps footage and which cameras use it. Read-only.",
			Properties:  map[string]any{},
		},
		perm: rbac.PermSystemSettingsWrite, adminOnly: true,
		run: toolGetRetention,
	},
	{
		def: ai.ToolDef{
			Name: "set_retention",
			Description: "Change how many days a recording rule keeps footage. Keeping it for longer, or the same, is done at once. " +
				"Keeping it for fewer days deletes footage and cannot be undone, so that only asks: the owner is shown a card with Approve and Decline, " +
				"nothing changes until they approve, and you are told the outcome later.",
			Properties: map[string]any{
				"rule":   prop("string", "The rule's id or name, from get_retention."),
				"days":   prop("integer", "How many days to keep footage, 1 to 3650."),
				"reason": prop("string", "Why, in one or two plain sentences the owner will read. At most 300 characters."),
			},
			Required: []string{"rule", "days", "reason"},
		},
		perm: rbac.PermSystemSettingsWrite, adminOnly: true, acts: true,
		run: toolSetRetention,
		afterRestart: func(ctx context.Context, t *aiToolbox, c *store.AIToolCall) aiSettled {
			// A request that was stored says so; a change made at once
			// cannot be told from one that was not.
			id := aiCallUUID(aiCallRef{ConvID: c.ConversationID, Seq: c.Seq, Position: c.Position})
			if ap, err := t.api.Store.AIApprovals.Get(ctx, id); err == nil {
				return aiSettled{
					Text:    toJSONText(map[string]any{"requested": true, "approval": ap.ID, "state": ap.State, "note": "The owner was asked. Nothing changes until they approve."}),
					Outcome: store.AICallOK,
				}
			}
			return aiSettled{Text: aiCutSetting, Outcome: store.AICallUnknown}
		},
	},
}

// aiHandle runs one of the API's own handlers for a tool: the same
// checks, the same change and the same audit entry as the page that
// calls it. It returns nil, or the handler's refusal in its words.
func (a *API) aiHandle(h gin.HandlerFunc, method string, params gin.Params, body any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(method, "/", bytes.NewReader(raw))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Params = params
	h(c)
	if w.Code >= 200 && w.Code < 300 {
		return nil
	}
	var said defs.APIError
	if json.Unmarshal(w.Body.Bytes(), &said) == nil && said.Error != "" {
		return errors.New(said.Error)
	}
	return fmt.Errorf("the recorder refused the change (%d %s)", w.Code, http.StatusText(w.Code))
}

// ---- cameras ---------------------------------------------------------------

type aiCameraSettings struct {
	Camera             string `json:"camera"`
	Name               string `json:"name"`
	Rule               string `json:"rule,omitempty"`
	RuleID             string `json:"rule_id,omitempty"`
	KeepDays           int    `json:"keep_days,omitempty"`
	MotionEvents       bool   `json:"motion_events"`
	MotionQuietSeconds int    `json:"motion_quiet_seconds"`
}

// cameraSettings reads what the settings tools show of one camera;
// name is the name people see, which its row holds.
func (a *API) cameraSettings(id, name string) (aiCameraSettings, bool) {
	a.mutex.Lock()
	defer a.mutex.Unlock()
	pathName, ok := pathNameFromCameraID(a.Conf.Paths, id)
	if !ok {
		return aiCameraSettings{}, false
	}
	cam := a.cameraFromConfPath(a.Conf, a.Conf.Paths[pathName])
	out := aiCameraSettings{Camera: id, Name: name}
	if cam.RecordingPolicyID != nil && *cam.RecordingPolicyID != "" {
		if p, ok := a.ensurePoliciesSynthesized()[*cam.RecordingPolicyID]; ok && p != nil {
			out.Rule, out.RuleID, out.KeepDays = p.Name, p.ID, retentionDays(p.RetentionDuration)
		}
	}
	mc := motion.DefaultMotionConfig()
	if existing, ok := a.Conf.MotionConfigs[id]; ok && existing != nil {
		mc = motion.FromConfigConfig(existing)
	}
	out.MotionEvents, out.MotionQuietSeconds = mc.Enabled, mc.CooldownMS/1000
	return out, true
}

func toolGetCameraSettings(ctx context.Context, t *aiToolbox, in json.RawMessage) (ai.ToolResult, map[string]string, error) {
	var args struct{ Camera string }
	if err := decodeToolInput(in, &args); err != nil {
		return ai.ToolResult{}, nil, err
	}
	attrs := map[string]string{"camera": args.Camera}
	_, name, err := t.guardCameraRow(ctx, args.Camera)
	if err != nil {
		return guardFailed(attrs, err)
	}
	s, ok := t.api.cameraSettings(args.Camera, name)
	if !ok {
		return guardFailed(attrs, errors.New("there is no camera with that id; call list_cameras for the ids"))
	}
	return ai.ToolResult{Text: toJSONText(s), Summary: "Read the settings of " + s.Name}, attrs, nil
}

func toolSetCameraSettings(ctx context.Context, t *aiToolbox, in json.RawMessage) (ai.ToolResult, map[string]string, error) {
	var args struct {
		Camera             string  `json:"camera"`
		Name               *string `json:"name"`
		MotionEvents       *bool   `json:"motion_events"`
		MotionQuietSeconds *int    `json:"motion_quiet_seconds"`
	}
	if err := decodeToolInput(in, &args); err != nil {
		return ai.ToolResult{}, nil, err
	}
	attrs := map[string]string{"camera": args.Camera}
	row, was, err := t.guardCameraRow(ctx, args.Camera)
	if err != nil {
		return guardFailed(attrs, err)
	}
	if t.onItsOwn() {
		return ai.ToolResult{}, attrs, errSettingsNobodyAsked
	}
	if args.Name == nil && args.MotionEvents == nil && args.MotionQuietSeconds == nil {
		return ai.ToolResult{}, attrs, errors.New("say what to change: name, motion_events or motion_quiet_seconds")
	}
	a := t.api
	params := gin.Params{{Key: "id", Value: args.Camera}}
	before := was
	var did []string
	if args.Name != nil {
		name := oneLine(*args.Name)
		if name == "" {
			return ai.ToolResult{}, attrs, errors.New("the name cannot be empty")
		}
		if len([]rune(name)) > 120 {
			return ai.ToolResult{}, attrs, errors.New("the name is at most 120 characters")
		}
		// The name people see is the row's alone; the stream's own name
		// never changes, so nothing about recording is touched.
		row.DisplayName = name
		if a.CamerasService != nil {
			err = a.CamerasService.Update(ctx, row)
		} else {
			err = a.Store.Cameras.Update(ctx, row)
		}
		if err != nil {
			return ai.ToolResult{}, attrs, err
		}
		was, attrs["name"] = name, name
		did = append(did, "named it "+name)
	}
	if args.MotionEvents != nil || args.MotionQuietSeconds != nil {
		body := map[string]any{}
		if args.MotionEvents != nil {
			body["enabled"] = *args.MotionEvents
			attrs["motion_events"] = strconv.FormatBool(*args.MotionEvents)
			if *args.MotionEvents {
				did = append(did, "switched its motion events on")
			} else {
				did = append(did, "switched its motion events off")
			}
		}
		if args.MotionQuietSeconds != nil {
			if *args.MotionQuietSeconds < 0 || *args.MotionQuietSeconds > 3600 {
				return ai.ToolResult{}, attrs, errors.New("motion_quiet_seconds is 0 to 3600")
			}
			body["cooldown_ms"] = *args.MotionQuietSeconds * 1000
			attrs["motion_quiet_seconds"] = strconv.Itoa(*args.MotionQuietSeconds)
			did = append(did, fmt.Sprintf("set its quiet time to %d s", *args.MotionQuietSeconds))
		}
		if err := a.aiHandle(a.onV1RecorderCameraMotionConfigPatch, http.MethodPatch, params, body); err != nil {
			return guardFailed(attrs, err)
		}
	}
	now, _ := a.cameraSettings(args.Camera, was)
	return ai.ToolResult{
		Text:    toJSONText(map[string]any{"changed": true, "settings": now}),
		Summary: before + ": " + strings.Join(did, ", "),
	}, attrs, nil
}

// ---- retention -------------------------------------------------------------

// retentionDays is a rule's time as whole days, at least one.
func retentionDays(d time.Duration) int {
	days := int((d + 12*time.Hour) / (24 * time.Hour))
	if days < 1 {
		days = 1
	}
	return days
}

type aiRetentionRule struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	KeepDays int      `json:"keep_days"`
	Cameras  []string `json:"cameras"`
}

// retentionRules lists the recording rules with the cameras on each,
// by name.
func (a *API) retentionRules() []aiRetentionRule {
	names := map[string]string{}
	if a.Store != nil {
		ctx, cancel := aiJournalCtx(context.Background())
		rows, err := a.Store.Cameras.List(ctx, store.ListCamerasFilter{Limit: 500})
		cancel()
		if err == nil {
			for _, r := range rows {
				names[r.ID] = r.DisplayName
			}
		}
	}
	a.mutex.Lock()
	defer a.mutex.Unlock()
	var out []aiRetentionRule
	for _, p := range a.ensurePoliciesSynthesized() {
		if p == nil {
			continue
		}
		rule := aiRetentionRule{ID: p.ID, Name: p.Name, KeepDays: retentionDays(p.RetentionDuration), Cameras: []string{}}
		for _, path := range a.Conf.Paths {
			if path == nil || path.RecordingPolicyID != p.ID {
				continue
			}
			cam := a.cameraFromConfPath(a.Conf, path)
			name := names[cam.ID]
			if name == "" {
				name = cam.Name
			}
			rule.Cameras = append(rule.Cameras, name)
		}
		sort.Strings(rule.Cameras)
		out = append(out, rule)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// retentionRule finds a rule by id, or by name whatever its case.
func (a *API) retentionRule(ref string) (aiRetentionRule, bool) {
	ref = strings.TrimSpace(ref)
	for _, r := range a.retentionRules() {
		if r.ID == ref || strings.EqualFold(r.Name, ref) {
			return r, true
		}
	}
	return aiRetentionRule{}, false
}

func toolGetRetention(_ context.Context, t *aiToolbox, _ json.RawMessage) (ai.ToolResult, map[string]string, error) {
	rules := t.api.retentionRules()
	if rules == nil {
		rules = []aiRetentionRule{}
	}
	return ai.ToolResult{
		Text:    toJSONText(map[string]any{"rules": rules, "note": "Footage older than a rule's days is deleted automatically."}),
		Summary: fmt.Sprintf("Read %d recording rules", len(rules)),
	}, nil, nil
}

// retentionApply sets a rule's days through the Storage page's handler.
func (a *API) retentionApply(ruleID string, days int) error {
	return a.aiHandle(a.onV1RecordingPoliciesPatch, http.MethodPatch, gin.Params{{Key: "id", Value: ruleID}},
		map[string]any{"retention_duration": time.Duration(days) * 24 * time.Hour})
}

// retentionRequest is what a set_retention request for approval asks:
// the rule, the days asked for and the days it kept when asked, kept in
// the request's ModelID as "<rule id>|<days>|<days then>".
func retentionRequest(modelID string) (ruleID string, days, was int, ok bool) {
	parts := strings.Split(modelID, "|")
	if len(parts) != 3 || parts[0] == "" {
		return "", 0, 0, false
	}
	days, err1 := strconv.Atoi(parts[1])
	was, err2 := strconv.Atoi(parts[2])
	return parts[0], days, was, err1 == nil && err2 == nil && days >= 1 && was > days
}

func toolSetRetention(ctx context.Context, t *aiToolbox, in json.RawMessage) (ai.ToolResult, map[string]string, error) {
	var args struct {
		Rule   string `json:"rule"`
		Days   int    `json:"days"`
		Reason string `json:"reason"`
	}
	if err := decodeToolInput(in, &args); err != nil {
		return ai.ToolResult{}, nil, err
	}
	a := t.api
	rule, ok := a.retentionRule(args.Rule)
	switch {
	case t.onItsOwn():
		return ai.ToolResult{}, nil, errSettingsNobodyAsked
	case !ok:
		return ai.ToolResult{}, nil, errors.New("there is no rule with that id or name; get_retention lists them")
	case args.Days < 1 || args.Days > retentionDaysMax:
		return ai.ToolResult{}, nil, fmt.Errorf("days is 1 to %d", retentionDaysMax)
	case oneLine(args.Reason) == "":
		return ai.ToolResult{}, nil, errors.New("give the reason, in a sentence the owner will read")
	}
	attrs := map[string]string{"rule": rule.ID, "days": strconv.Itoa(args.Days), "was": strconv.Itoa(rule.KeepDays)}
	if args.Days == rule.KeepDays {
		return ai.ToolResult{
			Text:    toJSONText(map[string]any{"changed": false, "note": "It already keeps footage for that long."}),
			Summary: fmt.Sprintf("%s already keeps %d days", rule.Name, rule.KeepDays),
		}, attrs, nil
	}
	if args.Days > rule.KeepDays {
		// Longer deletes nothing: done at once.
		if err := a.retentionApply(rule.ID, args.Days); err != nil {
			return guardFailed(attrs, err)
		}
		return ai.ToolResult{
			Text:    toJSONText(map[string]any{"changed": true, "rule": rule.Name, "keep_days": args.Days, "was": rule.KeepDays}),
			Summary: fmt.Sprintf("%s now keeps footage for %d days (was %d)", rule.Name, args.Days, rule.KeepDays),
		}, attrs, nil
	}
	// Shorter deletes footage: the owner decides.
	if a.Store == nil {
		return ai.ToolResult{}, attrs, errAINoStore
	}
	p := approvalProposal{
		Action: store.AIApprovalRetention, ModelID: fmt.Sprintf("%s|%d|%d", rule.ID, args.Days, rule.KeepDays), Reason: args.Reason,
		ActorID: t.actorID, CorrelationID: t.correlationID,
	}
	if t.sess != nil && aiKept(t.sess.kind) && !t.onItsOwn() {
		p.ConversationID = t.sess.id
	}
	if ref, ok := aiCallRefOf(ctx); ok {
		p.ID = aiCallUUID(ref)
	}
	ap, err := aiProposeModel(a, ctx, p)
	var refused *inboxRefusal
	switch {
	case errors.As(err, &refused):
		attrs["requested"] = "false"
		return ai.ToolResult{
			Text:    toJSONText(map[string]any{"requested": false, "reason": refused.Reason}),
			Summary: "Did not ask to shorten " + rule.Name,
		}, attrs, nil
	case err != nil:
		return ai.ToolResult{}, attrs, err
	}
	attrs["requested"], attrs["approval"] = "true", ap.ID
	return ai.ToolResult{
		Text: toJSONText(map[string]any{
			"requested": true, "approval": ap.ID, "state": ap.State,
			"note": "Nothing has changed. The owner has been shown a card with Approve and Decline. You are told the outcome later; do not ask again.",
		}),
		Summary: fmt.Sprintf("Asked the owner to approve: %s keeps %d days instead of %d", rule.Name, args.Days, rule.KeepDays),
	}, attrs, nil
}

// retentionQuestion is the request as the owner reads it, and what
// approving it does.
func (a *API) retentionQuestion(modelID string) (question string, effects []string) {
	ruleID, days, was, ok := retentionRequest(modelID)
	if !ok {
		return "Change how long recordings are kept", nil
	}
	rule, found := a.retentionRule(ruleID)
	if !found {
		return fmt.Sprintf("Keep recordings for %d days instead of %d", days, was), []string{"The rule this was about no longer exists."}
	}
	question = fmt.Sprintf("Keep recordings on “%s” for %d days instead of %d", rule.Name, days, was)
	cams := "no camera"
	switch n := len(rule.Cameras); {
	case n == 1:
		cams = rule.Cameras[0]
	case n > 1:
		cams = fmt.Sprintf("%d cameras (%s)", n, strings.Join(rule.Cameras, ", "))
	}
	return question, []string{
		fmt.Sprintf("Footage older than %d days is deleted. This cannot be undone.", days),
		"Used by " + cams + ".",
	}
}

// retentionApproved carries out an approved set_retention request.
func (a *API) retentionApproved(ap *store.AIApproval) (string, error) {
	ruleID, days, _, ok := retentionRequest(ap.ModelID)
	if !ok {
		return "", errors.New("the request could not be read")
	}
	rule, found := a.retentionRule(ruleID)
	if !found {
		return "", errors.New("the rule no longer exists")
	}
	if rule.KeepDays <= days {
		return fmt.Sprintf("“%s” already keeps recordings for %d days; nothing was changed.", rule.Name, rule.KeepDays), nil
	}
	if err := a.retentionApply(ruleID, days); err != nil {
		return "", err
	}
	return fmt.Sprintf("“%s” now keeps recordings for %d days.", rule.Name, days), nil
}
