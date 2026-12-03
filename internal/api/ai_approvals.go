// Package api: installing models with the owner's approval.
//
// The assistant can see what the model library holds and can ask for
// one of its entries to be installed or removed. It can never do
// either itself. install_model and remove_model store a request, the
// client shows it as a card with Approve and Decline, and nothing is
// downloaded, switched on or removed until a signed-in administrator
// presses Approve. That press is the only gate: there is no tool, no
// message and no event that approves, and a request is decided once.
//
// This is the one thing the assistant does through an approval. The
// acts on a camera (light, siren, speaking, moving) stay as they are.
package api //nolint:revive

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/bluenviron/mediamtx/internal/ai"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/extensions"
	"github.com/bluenviron/mediamtx/internal/logger"
	"github.com/bluenviron/mediamtx/internal/modellib"
	"github.com/bluenviron/mediamtx/internal/notifications"
	"github.com/bluenviron/mediamtx/internal/rbac"
	"github.com/bluenviron/mediamtx/internal/store"
)

// Audit actions of a request for approval.
const (
	auditActionAIApprovalRequested = "ai.approval.requested"
	auditActionAIApprovalApproved  = "ai.approval.approved"
	auditActionAIApprovalDeclined  = "ai.approval.declined"
	auditActionAIApprovalExpired   = "ai.approval.expired"
	auditActionAIApprovalFinished  = "ai.approval.finished"
)

// Fixed limits of requests for approval.
const (
	// aiApprovalOpenFor is how long a request waits for the owner.
	aiApprovalOpenFor = 24 * time.Hour
	// aiApprovalsOpenMax is how many requests made by the assistant on
	// its own may wait in the inbox at once.
	aiApprovalsOpenMax = 3
	// aiApprovalReasonRunes is the longest reason a request carries.
	aiApprovalReasonRunes = 300
	// modelSetUpFor is what the model library's audit entries say an
	// install the assistant asked for was for.
	modelSetUpFor = "assistant"
)

// How long an approved install waits for the feature it was for to say
// it is running, and how often it looks. Fixed; tests shorten them.
var (
	aiApprovalReadyWait = 90 * time.Second
	aiApprovalReadyPoll = time.Second
	// aiApprovalRunTimeout is the longest one go at the work of an
	// approved request may take: the downloads, and the wait for the
	// feature. A download that is still running then is waited for
	// again; it is never reported as stopped while it goes on.
	aiApprovalRunTimeout = 30 * time.Minute
)

var (
	errApprovalNotPending = errors.New("This request was already decided.")                  //nolint:revive,staticcheck
	errApprovalExpired    = errors.New("This request has expired. Ask the assistant again.") //nolint:revive,staticcheck
)

// modelSetUpSpec is what installing one model library entry takes.
type modelSetUpSpec struct {
	// together are the entries downloaded, in order; the entry itself
	// is among them.
	together []string
	// localDetection: the Local detection extension is switched on
	// afterwards when it is off.
	localDetection bool
	// effect is the sentence the card shows for what else happens; ""
	// for nothing. effectOnlyWhenOff leaves it out when Local detection
	// is already on.
	effect            string
	effectOnlyWhenOff bool
	// removeEffect is the sentence the card of a removal shows.
	removeEffect string
	// improves is what the assistant is told installing it would improve.
	improves string
}

// modelSetUps says, per entry of the model library, what is downloaded
// with it and what is switched on afterwards. It is fixed.
var modelSetUps = map[string]modelSetUpSpec{
	modellib.IDOnnxRuntime: {
		together: []string{modellib.IDOnnxRuntime},
		improves: "Needed by the object detector and by speech understanding.",
	},
	modellib.IDDetector: {
		together:       []string{modellib.IDOnnxRuntime, modellib.IDDetector},
		localDetection: true,
		effect:         "Switches Local detection on.",
		improves:       "Tell people, vehicles and animals from plain motion on every camera.",
	},
	modellib.IDFace: {
		together:          []string{modellib.IDOnnxRuntime, modellib.IDDetector, modellib.IDFace},
		localDetection:    true,
		effect:            "Switches Local detection on, which face recognition runs in.",
		effectOnlyWhenOff: true,
		removeEffect:      "Switches face recognition off.",
		improves:          "Recognise the people on file by their faces, and the people you keep seeing, instead of by their looks.",
	},
	modellib.IDSpeechEngine: {
		together: []string{modellib.IDSpeechEngine},
		improves: "Speak through a camera's loudspeaker.",
	},
	modellib.IDVoice: {
		together: []string{modellib.IDSpeechEngine, modellib.IDVoice},
		improves: "Speak through a camera's loudspeaker.",
	},
	modellib.IDSpeech: {
		together:     []string{modellib.IDSpeech, modellib.IDOnnxRuntime, modellib.IDSpeechEngine, modellib.IDVoice},
		effect:       "Lets the assistant hold a spoken conversation at a doorbell.",
		removeEffect: "Switches conversations at the doorbell off.",
		improves:     "Hold a short spoken conversation at a doorbell.",
	},
}

// modelSetUpOf is the set-up of an entry; an entry the table does not
// name is downloaded alone.
func modelSetUpOf(id string) modelSetUpSpec {
	if s, ok := modelSetUps[id]; ok {
		return s
	}
	return modelSetUpSpec{together: []string{id}}
}

func (a *API) registerV1AIApprovals(r gin.IRouter) {
	// Deciding takes an administrator or the owner, and the permission
	// to change the recorder's settings. The permission is checked
	// first, so a refusal is written to the audit log as any other.
	write := rbac.RequirePerm(rbac.PermSystemSettingsWrite, a.auditEmitter())
	r.GET("/ai/approvals/:id", a.memoryAdminOnly, a.onV1AIApprovalGet)
	r.POST("/ai/approvals/:id/approve", write, a.memoryAdminOnly, a.onV1AIApprovalApprove)
	r.POST("/ai/approvals/:id/decline", write, a.memoryAdminOnly, a.onV1AIApprovalDecline)
}

// ---- the tools ---------------------------------------------------------

const aiModelsUnavailable = "The model library is not available on this recorder."

// modelTools let the assistant see the model library and ask the owner
// to approve an install or a removal. Neither install_model nor
// remove_model installs or removes anything.
var modelTools = []aiTool{
	{
		def: ai.ToolDef{
			Name: "list_models",
			Description: "List what can be installed on the recorder itself (the object detector, face recognition, speech) with what each does, its size, " +
				"whether it is installed, and what installing it would improve. Read-only.",
			Properties: map[string]any{},
		},
		perm: rbac.PermSystemSettingsWrite, adminOnly: true,
		run: toolListModels,
	},
	{
		def: ai.ToolDef{
			Name: "install_model",
			Description: "Ask the owner to approve installing one entry of list_models. This installs nothing: the owner is shown a card with Approve and Decline, " +
				"and only their press of Approve starts the download. You are told the outcome later. Give the reason in a sentence the owner will read.",
			Properties: map[string]any{
				"id":     prop("string", "The entry's id, from list_models."),
				"reason": prop("string", "Why it would help, in one or two plain sentences. At most 300 characters."),
			},
			Required: []string{"id", "reason"},
		},
		perm: rbac.PermSystemSettingsWrite, adminOnly: true, acts: true,
		run: func(ctx context.Context, t *aiToolbox, in json.RawMessage) (ai.ToolResult, map[string]string, error) {
			return toolProposeModel(ctx, t, in, store.AIApprovalInstall)
		},
		afterRestart: proposeModelAfterRestart,
	},
	{
		def: ai.ToolDef{
			Name: "remove_model",
			Description: "Ask the owner to approve removing one installed entry of list_models. This removes nothing: the owner is shown a card with Approve and Decline, " +
				"and only their press of Approve removes it. You are told the outcome later. Give the reason in a sentence the owner will read.",
			Properties: map[string]any{
				"id":     prop("string", "The entry's id, from list_models."),
				"reason": prop("string", "Why it should go, in one or two plain sentences. At most 300 characters."),
			},
			Required: []string{"id", "reason"},
		},
		perm: rbac.PermSystemSettingsWrite, adminOnly: true, acts: true,
		run: func(ctx context.Context, t *aiToolbox, in json.RawMessage) (ai.ToolResult, map[string]string, error) {
			return toolProposeModel(ctx, t, in, store.AIApprovalRemove)
		},
		afterRestart: proposeModelAfterRestart,
	},
}

func (a *API) modelLib() *modellib.Library {
	a.mutex.RLock()
	defer a.mutex.RUnlock()
	return a.Models
}

func toolListModels(_ context.Context, t *aiToolbox, in json.RawMessage) (ai.ToolResult, map[string]string, error) {
	var args struct{}
	if err := decodeToolInput(in, &args); err != nil {
		return ai.ToolResult{}, nil, err
	}
	lib := t.api.modelLib()
	if lib == nil {
		// Not an error: there is simply nothing to install here.
		return ai.ToolResult{Text: aiModelsUnavailable, Summary: "No model library on this recorder"}, nil, nil
	}
	type row struct {
		ID           string   `json:"id"`
		Name         string   `json:"name"`
		WhatItDoes   string   `json:"what_it_does"`
		Kind         string   `json:"kind"`
		SizeMB       float64  `json:"size_mb"`
		State        string   `json:"state"`
		Supported    bool     `json:"supported"`
		UsedBy       []string `json:"used_by"`
		WouldImprove string   `json:"would_improve"`
	}
	items := lib.List()
	rows := make([]row, 0, len(items))
	for _, m := range items {
		state := string(m.State)
		if m.Error != "" && m.State != defs.ModelStateInstalled && m.State != defs.ModelStateInstalling {
			state = "failed"
		}
		rows = append(rows, row{
			ID: m.ID, Name: m.Name, WhatItDoes: m.Summary, Kind: string(m.Kind),
			SizeMB: float64(m.SizeBytes/(1<<20)*10+m.SizeBytes%(1<<20)*10/(1<<20)) / 10,
			State:  state, Supported: m.Supported,
			UsedBy: append([]string{}, modelUsers[m.ID]...), WouldImprove: modelSetUpOf(m.ID).improves,
		})
	}
	return ai.ToolResult{
		Text:    toJSONText(map[string]any{"models": rows}),
		Summary: "Listed the models that can be installed",
	}, nil, nil
}

const aiApprovalRequestedNote = "Nothing has been installed. The owner has been shown a card with Approve and Decline. " +
	"You will be told the outcome; do not say it is installed until then."

const aiApprovalRemoveNote = "Nothing has been removed. The owner has been shown a card with Approve and Decline. " +
	"You will be told the outcome; do not say it is removed until then."

func toolProposeModel(ctx context.Context, t *aiToolbox, in json.RawMessage, action string) (ai.ToolResult, map[string]string, error) {
	var args struct {
		ID     string `json:"id"`
		Reason string `json:"reason"`
	}
	if err := decodeToolInput(in, &args); err != nil {
		return ai.ToolResult{}, nil, err
	}
	args.ID = strings.TrimSpace(args.ID)
	switch {
	case args.ID == "":
		return ai.ToolResult{}, nil, errors.New("give the id of the entry, from list_models")
	case oneLine(args.Reason) == "":
		return ai.ToolResult{}, nil, errors.New("give the reason, in a sentence the owner will read")
	case t.api.Store == nil:
		return ai.ToolResult{}, nil, errAINoStore
	}
	verb := "install"
	note := aiApprovalRequestedNote
	if action == store.AIApprovalRemove {
		verb, note = "remove", aiApprovalRemoveNote
	}
	p := approvalProposal{
		Action: action, ModelID: args.ID, Reason: args.Reason,
		ActorID: t.actorID, CorrelationID: t.correlationID,
	}
	// A request made in a conversation with a person is shown there;
	// one made by work nobody is watching goes to the inbox, under the
	// rules for such work. A turn of the inbox that nobody wrote (the
	// recorder telling an outcome) is such work too.
	if t.sess != nil && aiKept(t.sess.kind) && !t.onItsOwn() {
		p.ConversationID = t.sess.id
	}
	if ref, ok := aiCallRefOf(ctx); ok {
		// The request's id comes from the call, so a call repeated after
		// a cut asks once.
		p.ID = aiCallUUID(ref)
	}
	attrs := map[string]string{"model": args.ID, "action": action}
	ap, err := aiProposeModel(t.api, ctx, p)
	var refused *inboxRefusal
	switch {
	case errors.As(err, &refused):
		attrs["requested"] = "false"
		return ai.ToolResult{
			Text:    toJSONText(map[string]any{"requested": false, "reason": refused.Reason}),
			Summary: "Did not ask to " + verb + " " + args.ID,
		}, attrs, nil
	case err != nil:
		return ai.ToolResult{}, attrs, err
	}
	attrs["requested"], attrs["approval"] = "true", ap.ID
	return ai.ToolResult{
		Text: toJSONText(map[string]any{
			"requested": true, "approval": ap.ID, "state": ap.State, "note": note,
		}),
		Summary: "Asked the owner to approve: " + verb + " " + t.api.modelName(args.ID),
	}, attrs, nil
}

// proposeModelAfterRestart says what a cut install_model or
// remove_model call is taken to be: the request is there, or it is not.
func proposeModelAfterRestart(ctx context.Context, t *aiToolbox, c *store.AIToolCall) aiSettled {
	id := aiCallUUID(aiCallRef{ConvID: c.ConversationID, Seq: c.Seq, Position: c.Position})
	ap, err := t.api.Store.AIApprovals.Get(ctx, id)
	switch {
	case err == nil:
		return aiSettled{
			Text:    toJSONText(map[string]any{"requested": true, "approval": ap.ID, "state": ap.State, "note": "The owner was asked. Nothing happens until they approve."}),
			Outcome: store.AICallOK,
		}
	case errors.Is(err, store.ErrAIApprovalNotFound):
		return aiSettled{Text: aiCutNotDone, Outcome: store.AICallFailed}
	}
	return aiSettled{
		Text:    "Cut off: the recorder could not check whether the owner was asked. Do not ask again; look with list_models later.",
		Outcome: store.AICallUnknown,
	}
}

// aiProposeModel is how toolProposeModel reaches approvalPropose. It
// is set in init: naming approvalPropose from the tool's initializer
// would make aiTools depend on itself (the inbox it may open is a
// conversation with those tools).
var aiProposeModel func(a *API, ctx context.Context, p approvalProposal) (*store.AIApproval, error)

func init() { aiProposeModel = (*API).approvalPropose }

// aiApprovalOfResult reads the request a finished install_model or
// remove_model call made, for the card the stream shows; nil when the
// call made none.
func (a *API) aiApprovalOfResult(ctx context.Context, tool string, res ai.ToolResult) *defs.AIApproval {
	if (tool != "install_model" && tool != "remove_model" && tool != "set_retention") || res.IsError || a.Store == nil {
		return nil
	}
	var got struct {
		Requested bool   `json:"requested"`
		Approval  string `json:"approval"`
	}
	if json.Unmarshal([]byte(res.Text), &got) != nil || !got.Requested || got.Approval == "" {
		return nil
	}
	rctx, cancel := aiJournalCtx(ctx)
	defer cancel()
	ap, err := a.Store.AIApprovals.Get(rctx, got.Approval)
	if err != nil {
		return nil
	}
	out := a.aiApprovalOut(rctx, ap)
	return &out
}

// ---- proposing -----------------------------------------------------------

// approvalProposal is a request for the owner's approval.
type approvalProposal struct {
	ID             string // "" makes one up
	Action         string // store.AIApprovalInstall | AIApprovalRemove | AIApprovalRetention
	ModelID        string // for AIApprovalRetention, "<rule id>|<days>|<days now>"
	Reason         string // oneLine, cut to aiApprovalReasonRunes (300); required
	ConversationID string // the chat it is asked in; "" means the inbox
	ActorID        string // "<task>:<model>"
	CorrelationID  string
}

// modelName is the name the model library gives an entry; its id when
// it has none.
func (a *API) modelName(id string) string {
	if lib := a.modelLib(); lib != nil {
		if e, ok := lib.Entry(id); ok && e.Name != "" {
			return e.Name
		}
	}
	return id
}

// approvalPropose stores a request for the owner. It returns
// *inboxRefusal when a fixed rule says not to.
func (a *API) approvalPropose(ctx context.Context, p approvalProposal) (*store.AIApproval, error) {
	if a.Store == nil {
		return nil, errAINoStore
	}
	retention := p.Action == store.AIApprovalRetention
	if p.Action != store.AIApprovalInstall && p.Action != store.AIApprovalRemove && !retention {
		return nil, inboxRefuse("A request is to install or remove a model, or to keep recordings for fewer days.")
	}
	reason := cutRunes(oneLine(p.Reason), aiApprovalReasonRunes)
	if reason == "" {
		return nil, inboxRefuse("Give the reason, in a sentence the owner will read.")
	}
	h := a.aiHarness()
	h.askMu.Lock()
	defer h.askMu.Unlock()
	repo := a.Store.AIApprovals
	if p.ID != "" {
		// The same call, made again after a cut, asks once.
		if old, err := repo.Get(ctx, p.ID); err == nil {
			return old, nil
		} else if !errors.Is(err, store.ErrAIApprovalNotFound) {
			return nil, err
		}
	}
	// The rules, in this order.
	install := p.Action == store.AIApprovalInstall
	var m defs.Model
	if retention {
		if _, _, _, ok := retentionRequest(p.ModelID); !ok {
			return nil, inboxRefuse("The request could not be read.")
		}
	} else {
		lib := a.modelLib()
		if lib == nil {
			return nil, inboxRefuse(aiModelsUnavailable)
		}
		var ok bool
		if m, ok = lib.Get(p.ModelID); !ok {
			return nil, inboxRefuse("There is no model with that id. list_models shows what can be installed.")
		}
	}
	switch {
	case retention:
	case install && !m.Supported:
		return nil, inboxRefuse("%s", errModelUnsupported.Error())
	case install && m.State == defs.ModelStateInstalled:
		return nil, inboxRefuse("It is already installed.")
	case !install && m.State == defs.ModelStateInstalling:
		return nil, inboxRefuse("%s", errModelDownloading.Error())
	case !install && m.State != defs.ModelStateInstalled:
		return nil, inboxRefuse("It is not installed.")
	case !install && a.modelInUse(ctx, p.ModelID):
		return nil, inboxRefuse("%s", errModelInUse.Error())
	}
	now := time.Now()
	background := p.ConversationID == ""
	since := time.Time{}
	if background {
		since = now.Add(-aiAskAgainAfter)
	}
	before, err := repo.NewestFor(ctx, p.Action, p.ModelID, since)
	if err != nil {
		return nil, err
	}
	// Whoever asks, one request for the same thing waits at a time.
	newest := before
	if background {
		if newest, err = repo.NewestFor(ctx, p.Action, p.ModelID, time.Time{}); err != nil {
			return nil, err
		}
	}
	if newest != nil && (newest.State == store.AIApprovalWorking ||
		(newest.State == store.AIApprovalPending && newest.ExpiresAt.After(now))) {
		return nil, inboxRefuse("That is already waiting for the owner.")
	}
	if background {
		// Work nobody is watching does not ask for the same thing twice
		// within a month, whatever became of the first request. In a
		// person's chat this does not hold: the person may be asking.
		if before != nil {
			was := "not answered"
			switch before.State {
			case store.AIApprovalDeclined:
				was = "declined"
			case store.AIApprovalDone:
				was = "approved"
			case store.AIApprovalFailed:
				was = "approved, and it failed"
			}
			return nil, inboxRefuse("You asked for this on %s and it was %s. Do not ask again.",
				before.AskedAt.Local().Format("2 January 2006"), was)
		}
	}
	conversationID := p.ConversationID
	if background {
		inbox, err := a.aiInbox(ctx)
		if err != nil {
			return nil, err
		}
		conversationID = inbox.ID
		pending, err := a.aiPendingByConversation(ctx, now)
		if err != nil {
			return nil, err
		}
		if pending[inbox.ID] >= aiApprovalsOpenMax {
			return nil, inboxRefuse("Three requests are already waiting for the owner.")
		}
	}
	ap := &store.AIApproval{
		ID: p.ID, Action: p.Action, ModelID: p.ModelID, Reason: reason, ConversationID: conversationID,
		AskedBy: p.ActorID, CorrelationID: p.CorrelationID,
		AskedAt: now.UTC(), ExpiresAt: now.Add(aiApprovalOpenFor).UTC(),
	}
	if err := repo.Insert(ctx, ap); err != nil {
		return nil, err
	}
	actor := p.ActorID
	if actor == "" {
		actor = aiInboxRecorder
	}
	a.emitAudit(defs.AuditLogEntryInput{
		ActorKind:     defs.AuditActorKindAI,
		ActorID:       actor,
		Action:        auditActionAIApprovalRequested,
		Outcome:       defs.AuditOutcomeSuccess,
		ResourceKind:  "ai_approval",
		ResourceID:    ap.ID,
		CorrelationID: p.CorrelationID,
		Attributes:    map[string]string{"action": p.Action, "model": p.ModelID, "conversation": conversationID},
	})
	if background {
		ask := "Install " + m.Name
		switch {
		case retention:
			ask, _ = a.retentionQuestion(p.ModelID)
		case !install:
			ask = "Remove " + m.Name
		}
		a.inboxNotify(ctx, notifications.MessageNotice{
			Title:   "The assistant asks for your approval",
			Summary: ask + "? " + reason,
			Urgency: "low",
		})
	}
	return ap, nil
}

// ---- wire shape ------------------------------------------------------------

// localDetectionOn reports whether the Local detection extension is
// switched on. An extension that is not registered counts as off.
func (a *API) localDetectionOn(ctx context.Context) bool {
	a.mutex.RLock()
	reg := a.Extensions
	a.mutex.RUnlock()
	if reg == nil {
		return false
	}
	ext, err := reg.Get(ctx, localDetectionExtensionID)
	return err == nil && ext.Enabled
}

// hostList names hosts in one phrase: "a", "a and b", "a, b and c".
func hostList(hosts []string) string {
	switch len(hosts) {
	case 0:
		return ""
	case 1:
		return hosts[0]
	}
	return strings.Join(hosts[:len(hosts)-1], ", ") + " and " + hosts[len(hosts)-1]
}

// aiApprovalOut is a stored request as its card shows it.
func (a *API) aiApprovalOut(ctx context.Context, ap *store.AIApproval) defs.AIApproval {
	out := defs.AIApproval{
		ID: ap.ID, Action: ap.Action, State: ap.State, Reason: ap.Reason,
		Model:          defs.AIApprovalModel{ID: ap.ModelID, Name: ap.ModelID, Also: []string{}, Effects: []string{}},
		ConversationID: ap.ConversationID, AskedAt: ap.AskedAt, ExpiresAt: ap.ExpiresAt,
		DecidedBy: a.aiUserName(ctx, ap.DecidedBy), Detail: ap.Detail,
	}
	if !ap.DecidedAt.IsZero() {
		at := ap.DecidedAt
		out.DecidedAt = &at
	}
	if !ap.FinishedAt.IsZero() {
		at := ap.FinishedAt
		out.FinishedAt = &at
	}
	if ap.Action == store.AIApprovalRetention {
		// The name is the whole question; what approving does follows.
		out.Model.Name, out.Model.Effects = a.retentionQuestion(ap.ModelID)
		return out
	}
	setUp := modelSetUpOf(ap.ModelID)
	lib := a.modelLib()
	if lib != nil {
		if m, ok := lib.Get(ap.ModelID); ok {
			out.Model.Name, out.Model.Summary = m.Name, m.Summary
		}
	}
	if ap.Action == store.AIApprovalRemove {
		if setUp.removeEffect != "" {
			out.Model.Effects = append(out.Model.Effects, setUp.removeEffect)
		}
		return out
	}
	// While the request waits, the card counts what would still be
	// downloaded; once decided it shows the whole set.
	waiting := ap.State == store.AIApprovalPending
	if lib != nil {
		// The hosts are the ones the files really come from, for every
		// entry counted, not the project page of one of them.
		var hosts []string
		seen := map[string]bool{}
		for _, id := range setUp.together {
			m, ok := lib.Get(id)
			if !ok || (waiting && m.State == defs.ModelStateInstalled) {
				continue
			}
			out.Model.SizeBytes += m.SizeBytes
			for _, host := range lib.Hosts(id) {
				if !seen[host] {
					seen[host] = true
					hosts = append(hosts, host)
				}
			}
			if id != ap.ModelID {
				out.Model.Also = append(out.Model.Also, m.Name)
			}
			if ap.State == store.AIApprovalWorking {
				if done, total, installing := lib.Progress(id); installing {
					out.DoneBytes += done
					out.TotalBytes += total
				}
			}
		}
		out.Model.SourceHost = hostList(hosts)
	}
	if setUp.effect != "" && (!setUp.effectOnlyWhenOff || !waiting || !a.localDetectionOn(ctx)) {
		out.Model.Effects = append(out.Model.Effects, setUp.effect)
	}
	return out
}

// ---- deciding --------------------------------------------------------------

// aiApprovalFor reads the request a decision is about. It answers the
// request itself (404) and returns nil when there is none the caller
// can see: a request belongs to the inbox or to one person's chat.
func (a *API) aiApprovalFor(ctx *gin.Context, who aiCaller) *store.AIApproval {
	rctx := ctx.Request.Context()
	ap, err := a.Store.AIApprovals.Get(rctx, ctx.Param("id"))
	if err == nil {
		var c *store.AIConversation
		if c, err = a.Store.AIConversations.Get(rctx, ap.ConversationID); err == nil {
			if aiConversationVisible(c, who.userID, who.role) {
				return ap
			}
			err = store.ErrAIApprovalNotFound
		}
	}
	if errors.Is(err, store.ErrAIApprovalNotFound) || errors.Is(err, store.ErrAIConversationNotFound) {
		a.writeErrorNoLog(ctx, http.StatusNotFound, store.ErrAIApprovalNotFound)
		return nil
	}
	a.writeError(ctx, http.StatusInternalServerError, err)
	return nil
}

// onV1AIApprovalGet serves GET /v1/ai/approvals/{id}.
func (a *API) onV1AIApprovalGet(ctx *gin.Context) {
	who, ok := a.aiCallerOf(ctx)
	if !ok {
		return
	}
	if ap := a.aiApprovalFor(ctx, who); ap != nil {
		ctx.JSON(http.StatusOK, a.aiApprovalOut(ctx.Request.Context(), ap))
	}
}

func (a *API) onV1AIApprovalApprove(ctx *gin.Context) {
	a.aiApprovalDecide(ctx, store.AIApprovalWorking)
}

func (a *API) onV1AIApprovalDecline(ctx *gin.Context) {
	a.aiApprovalDecide(ctx, store.AIApprovalDeclined)
}

// aiApprovalDecide serves the approve and decline endpoints. The
// store's Decide is the only gate: it moves a request out of pending
// once, and only before it expires.
func (a *API) aiApprovalDecide(ctx *gin.Context, to string) {
	who, ok := a.aiCallerOf(ctx)
	if !ok {
		return
	}
	ap := a.aiApprovalFor(ctx, who)
	if ap == nil {
		return
	}
	rctx := ctx.Request.Context()
	repo := a.Store.AIApprovals
	now := time.Now().UTC()
	decided, err := repo.Decide(rctx, ap.ID, to, who.userID, now)
	if err != nil && !errors.Is(err, store.ErrAIApprovalNotFound) {
		a.writeError(ctx, http.StatusInternalServerError, err)
		return
	}
	if !decided {
		ap, err = repo.Get(rctx, ap.ID)
		switch {
		case err != nil:
			a.writeErrorNoLog(ctx, http.StatusNotFound, store.ErrAIApprovalNotFound)
		case ap.State == store.AIApprovalExpired,
			ap.State == store.AIApprovalPending && !ap.ExpiresAt.After(now):
			// Out of time. It is marked now rather than at the next sweep.
			a.approvalsExpire(rctx, now)
			a.writeErrorNoLog(ctx, http.StatusGone, errApprovalExpired)
		default:
			a.writeErrorNoLog(ctx, http.StatusConflict, errApprovalNotPending)
		}
		return
	}
	action := auditActionAIApprovalApproved
	if to == store.AIApprovalDeclined {
		action = auditActionAIApprovalDeclined
	}
	a.emitAudit(defs.AuditLogEntryInput{
		ActorKind:     who.kind,
		ActorID:       who.userID,
		Action:        action,
		Outcome:       defs.AuditOutcomeSuccess,
		ResourceKind:  "ai_approval",
		ResourceID:    ap.ID,
		CorrelationID: ap.CorrelationID,
		SourceIP:      who.ip,
		Attributes:    map[string]string{"action": ap.Action, "model": ap.ModelID},
	})
	if ap, err = repo.Get(rctx, ap.ID); err != nil {
		a.writeError(ctx, http.StatusInternalServerError, err)
		return
	}
	if to == store.AIApprovalWorking {
		a.approvalStart(ap, modellib.Actor{Kind: who.kind, ID: who.userID, SourceIP: who.ip})
	}
	ctx.JSON(http.StatusOK, a.aiApprovalOut(rctx, ap))
}

// approvalsExpire marks the requests nobody decided in time.
func (a *API) approvalsExpire(ctx context.Context, now time.Time) {
	expired, err := a.Store.AIApprovals.Expire(ctx, now.UTC())
	if err != nil {
		if ctx.Err() == nil {
			a.Log(logger.Warn, "assistant: the requests for approval could not be checked: %v", err)
		}
		return
	}
	for _, ap := range expired {
		a.emitAudit(defs.AuditLogEntryInput{
			ActorKind:     defs.AuditActorKindSystem,
			ActorID:       "recorder",
			Action:        auditActionAIApprovalExpired,
			Outcome:       defs.AuditOutcomeSuccess,
			ResourceKind:  "ai_approval",
			ResourceID:    ap.ID,
			CorrelationID: ap.CorrelationID,
			Attributes:    map[string]string{"action": ap.Action, "model": ap.ModelID},
		})
	}
}

// ---- running ---------------------------------------------------------------

// aiApprovalRun does what an approved request asks and returns one
// plain sentence. Tests replace it.
var aiApprovalRun = (*API).approvalDo

// approvalDo carries out an approved request of either kind.
func (a *API) approvalDo(ctx context.Context, ap *store.AIApproval, by modellib.Actor) (string, error) {
	if ap.Action == store.AIApprovalRetention {
		return a.retentionApproved(ap)
	}
	return a.modelSetUp(ctx, ap, by)
}

// approvalStart starts the work of an approved request, once per
// process.
func (a *API) approvalStart(ap *store.AIApproval, by modellib.Actor) {
	h := a.aiHarness()
	h.mu.Lock()
	if h.running[ap.ID] {
		h.mu.Unlock()
		return
	}
	h.running[ap.ID] = true
	h.mu.Unlock()
	h.runs.Add(1)
	go func() {
		defer h.runs.Done()
		defer func() {
			h.mu.Lock()
			delete(h.running, ap.ID)
			h.mu.Unlock()
		}()
		a.approvalRun(ap, by)
	}()
}

// approvalRun carries out one approved request, records how it went
// and tells the assistant.
func (a *API) approvalRun(ap *store.AIApproval, by modellib.Actor) {
	var detail string
	var err error
	for {
		ctx, cancel := context.WithTimeout(context.Background(), aiApprovalRunTimeout)
		detail, err = aiApprovalRun(a, ctx, ap, by)
		cancel()
		// Running out of time ends the wait, not the download. While
		// the library is still fetching, the request stays as it is and
		// is waited for again, so that it is not called failed and then
		// installs all the same.
		if errors.Is(err, context.DeadlineExceeded) && a.approvalStillInstalling(ap) {
			continue
		}
		break
	}
	if errors.Is(err, modellib.ErrStopped) {
		// The recorder is stopping, or its API is being set up again.
		// That is not an outcome: the request stays approved and is
		// carried out when the recorder next starts (approvalsResume).
		a.Log(logger.Info, "assistant: an approved request waits for the recorder to start again (%s)", ap.ID)
		return
	}
	state, outcome := store.AIApprovalDone, defs.AuditOutcomeSuccess
	if err != nil {
		state, outcome = store.AIApprovalFailed, defs.AuditOutcomeFailure
		detail = aiSentence(err.Error())
		if errors.Is(err, context.DeadlineExceeded) {
			detail = "It took too long and was stopped."
		}
	}
	wctx, wcancel := aiJournalCtx(context.Background())
	defer wcancel()
	if err := a.Store.AIApprovals.Finish(wctx, ap.ID, state, detail, time.Now().UTC()); err != nil {
		// The conversation, and the request with it, may have been
		// deleted meanwhile.
		a.Log(logger.Warn, "assistant: the outcome of an approved request could not be recorded (%s): %v", ap.ID, err)
		return
	}
	a.emitAudit(defs.AuditLogEntryInput{
		ActorKind:     defs.AuditActorKindSystem,
		ActorID:       "recorder",
		Action:        auditActionAIApprovalFinished,
		Outcome:       outcome,
		ResourceKind:  "ai_approval",
		ResourceID:    ap.ID,
		CorrelationID: ap.CorrelationID,
		Attributes:    map[string]string{"action": ap.Action, "model": ap.ModelID},
	})
	a.aiTellOutcome(ap.ConversationID)
}

// approvalStillInstalling reports whether the library is still
// fetching any part of what an approved install asks for.
func (a *API) approvalStillInstalling(ap *store.AIApproval) bool {
	lib := a.modelLib()
	if lib == nil || ap.Action != store.AIApprovalInstall {
		return false
	}
	for _, id := range modelSetUpOf(ap.ModelID).together {
		if _, _, installing := lib.Progress(id); installing {
			return true
		}
	}
	return false
}

// approvalsResume gives every request that was being carried out when
// the recorder stopped its runner again. Installing is safe to repeat.
func (a *API) approvalsResume(ctx context.Context) {
	working, err := a.Store.AIApprovals.InState(ctx, store.AIApprovalWorking)
	if err != nil {
		a.Log(logger.Warn, "assistant: the approved requests could not be read: %v", err)
		return
	}
	for _, ap := range working {
		a.approvalStart(ap, modellib.Actor{Kind: defs.AuditActorKindLocalUser, ID: ap.DecidedBy})
	}
}

// aiSentence makes an error's text a sentence: a capital first letter
// and a full stop.
func aiSentence(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "It failed."
	}
	r := []rune(s)
	r[0] = []rune(strings.ToUpper(string(r[0])))[0]
	s = string(r)
	if !strings.HasSuffix(s, ".") && !strings.HasSuffix(s, "!") && !strings.HasSuffix(s, "?") {
		s += "."
	}
	return s
}

// modelFollowUp does what follows asking for one entry to be
// installed. The speech model alone holds no conversation: the runtime
// it runs on and the voice that answers are asked for with it.
func (a *API) modelFollowUp(id string, by modellib.Actor) {
	if id == modellib.IDSpeech {
		a.voiceSpeechInstalled(by)
	}
}

// modelSetUp installs or removes what an approved request names, and
// for an install switches on what the model is for and waits for that
// to say it runs. detail is one plain sentence; err says why it failed.
func (a *API) modelSetUp(ctx context.Context, ap *store.AIApproval, by modellib.Actor) (detail string, err error) {
	lib := a.modelLib()
	if lib == nil {
		return "", errModelsUnavailable
	}
	name := a.modelName(ap.ModelID)
	by.For, by.CorrelationID = modelSetUpFor, ap.ID
	if ap.Action == store.AIApprovalRemove {
		if a.modelInUse(ctx, ap.ModelID) {
			return "", errModelInUse
		}
		err := lib.Remove(ap.ModelID, by)
		switch {
		case errors.Is(err, modellib.ErrBusy):
			return "", errModelDownloading
		case err != nil:
			return "", err
		}
		return name + " was removed.", nil
	}
	setUp := modelSetUpOf(ap.ModelID)
	for _, id := range setUp.together {
		// Ensure waits for the download and the unpacking. Its error is
		// the library's own sentence.
		if _, err := lib.Ensure(ctx, id, by); err != nil {
			return "", err
		}
	}
	a.modelFollowUp(ap.ModelID, by)
	if setUp.localDetection && !a.localDetectionOn(ctx) {
		a.mutex.RLock()
		reg := a.Extensions
		a.mutex.RUnlock()
		if reg == nil {
			return "", errors.New("Local detection is not available on this recorder, so the model is installed and not in use") //nolint:revive,staticcheck
		}
		on := true
		_, change, err := reg.Update(ctx, localDetectionExtensionID, defs.ExtensionUpdate{Enabled: &on})
		if err != nil {
			if errors.Is(err, extensions.ErrNotFound) {
				return "", errors.New("Local detection is not available on this recorder, so the model is installed and not in use") //nolint:revive,staticcheck
			}
			return "", err
		}
		if change.Enabled != nil {
			// The registry does not write this itself; the person who
			// approved is the one who switched it on.
			a.emitAudit(defs.AuditLogEntryInput{
				ActorKind:     by.Kind,
				ActorID:       by.ID,
				Action:        auditActionExtensionEnabled,
				Outcome:       defs.AuditOutcomeSuccess,
				ResourceKind:  "extension",
				ResourceID:    localDetectionExtensionID,
				CorrelationID: ap.ID,
				SourceIP:      by.SourceIP,
				Attributes:    map[string]string{"extension": localDetectionExtensionID, "for": modelSetUpFor},
			})
		}
	}
	// The feature the model is for says when it runs, or why it does not.
	ready := func() (done bool, detail string, err error) {
		switch ap.ModelID {
		case modellib.IDDetector:
			a.mutex.RLock()
			reg := a.Extensions
			a.mutex.RUnlock()
			if reg == nil {
				return true, name + " is installed.", nil
			}
			ext, gerr := reg.Get(ctx, localDetectionExtensionID)
			switch {
			case gerr != nil && ctx.Err() != nil:
				// Out of time, not an answer about the extension.
				return true, "", ctx.Err()
			case gerr != nil:
				return true, name + " is installed.", nil
			case ext.Status.State == defs.ExtensionStateRunning:
				return true, "The object detector is installed and Local detection is running.", nil
			case ext.Status.State == defs.ExtensionStateError:
				return true, "", errors.New(ext.Status.Detail)
			}
		case modellib.IDFace:
			st := a.faceStatus()
			switch st.State {
			case defs.AIFaceReady:
				return true, "Face recognition is installed and running.", nil
			case defs.AIFaceError:
				return true, "", errors.New(st.Detail)
			}
		case modellib.IDSpeech:
			no := a.voiceInstalled(false)
			switch {
			case no == nil:
				return true, "Conversations at the doorbell are ready.", nil
			case no.code == "unsupported":
				return true, "", errors.New(no.sentence)
			}
		default:
			return true, name + " is installed.", nil
		}
		return false, "", nil
	}
	deadline := time.Now().Add(aiApprovalReadyWait)
	for {
		if done, detail, err := ready(); done {
			return detail, err
		}
		if !time.Now().Before(deadline) {
			return "It is installed and still starting.", nil
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(aiApprovalReadyPoll):
		}
	}
}

// ---- telling the assistant ----------------------------------------------------

// aiOutcomeLines says, one sentence a line, how the requests for
// approval of a conversation went that the assistant has not been told.
func (a *API) aiOutcomeLines(ctx context.Context, convID string) aiInboxTold {
	var told aiInboxTold
	untold, err := a.Store.AIApprovals.Untold(ctx, convID)
	if err != nil {
		return told
	}
	var b strings.Builder
	for _, ap := range untold {
		what := "install " + a.modelName(ap.ModelID)
		switch ap.Action {
		case store.AIApprovalRemove:
			what = "remove " + a.modelName(ap.ModelID)
		case store.AIApprovalRetention:
			q, _ := a.retentionQuestion(ap.ModelID)
			what = strings.ToLower(q[:1]) + q[1:]
		}
		var line string
		switch ap.State {
		case store.AIApprovalDone:
			line = "The owner approved your request to " + what + ". " + ap.Detail
		case store.AIApprovalFailed:
			line = "The owner approved your request to " + what + ", and it failed. " + ap.Detail
		case store.AIApprovalDeclined:
			line = "The owner declined your request to " + what + "."
		case store.AIApprovalExpired:
			line = "Your request to " + what + " expired without an answer."
		default:
			continue
		}
		told.approvalIDs = append(told.approvalIDs, ap.ID)
		b.WriteString(strings.TrimSpace(line) + "\n")
	}
	told.text = b.String()
	return told
}

// aiOutcomeLead is aiOutcomeLines as the lead of a chat's turn: each
// outcome marked as the recorder's words.
func (a *API) aiOutcomeLead(ctx context.Context, convID string) aiInboxTold {
	told := a.aiOutcomeLines(ctx, convID)
	if told.text == "" {
		return told
	}
	var b strings.Builder
	for _, line := range strings.Split(strings.TrimSpace(told.text), "\n") {
		b.WriteString("[The recorder: " + line + "]\n")
	}
	told.text = b.String() + "\n"
	return told
}

// aiTellOutcome tells the assistant, in the conversation a request was
// made in, how it went: one turn with no message from anybody, which
// the assistant answers and the client shows when the conversation is
// next read. When the turn cannot run now (the assistant is off, or
// the conversation is answering) the outcome stays untold and goes in
// front of that conversation's next turn.
func (a *API) aiTellOutcome(convID string) {
	ctx, cancel := context.WithTimeout(context.Background(), aiChatTimeout+aiJournalWriteTimeout)
	defer cancel()
	enabled, settings, err := a.aiAssistantSettings(ctx)
	if err != nil || !enabled {
		return
	}
	c, err := a.Store.AIConversations.Get(ctx, convID)
	if err != nil || !aiKept(c.Kind) {
		return
	}
	if untold, err := a.Store.AIApprovals.Untold(ctx, convID); err != nil || len(untold) == 0 {
		return
	}
	// The turn is the conversation's own: its user and its role. The
	// inbox is no one person's, and nobody wrote this turn, so there
	// the assistant works on its own: it cannot confirm a profile,
	// change a confirmed one or take a standing instruction, and it is
	// not given answers of the owner it has not read (those wait for a
	// turn an administrator writes).
	userID := c.UserID
	if c.Kind == store.AIConvInbox {
		userID = autoOnBehalfOf
	}
	call := &aiChatCall{
		userID: userID, role: rbac.Role(c.Role), settings: settings,
		req: defs.AIChatRequest{SessionID: convID},
	}
	cont, no := a.aiContinue(ctx, call, "")
	if no != nil {
		a.Log(logger.Debug, "assistant: an outcome is told with the next message (%s): %v", convID, no.err)
		return
	}
	defer cont.sess.mu.Unlock()
	turn := aiTurn{sess: cont.sess, sessions: a.aiSessions(), call: call}
	a.aiTurnLead(ctx, &turn, cont.row, nil)
	a.runAITurnCore(ctx, turn, nil)
}
