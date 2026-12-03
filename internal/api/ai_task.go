// Package api: the assistant working with no one at the keyboard.
//
// A background job (auto investigations) uses the same turn as the
// chats, runAITurnCore, so it is bounded and audited the same way.
// What differs is who it works for. There is no person, so there is
// no role to borrow: the job says which tools it may use, and
// everything it does is recorded under the job's own name.
package api //nolint:revive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/bluenviron/mediamtx/internal/ai"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/rbac"
	"github.com/bluenviron/mediamtx/internal/store"
)

const (
	// aiServiceRole is the role a background job's tools are checked
	// against. The job is the recorder's own identity, so it may read
	// the audit log, which the tools keep for administrators. What it
	// can do is still only what its tool list holds: it can look at a
	// camera live, move it, switch its light, sound its siren and say
	// a sentence through its loudspeaker, and no tool removes, exports
	// or changes a setting.
	aiServiceRole = rbac.RoleAdmin
	// aiStructuredTimeout bounds a structured call that gives none.
	aiStructuredTimeout = 2 * time.Minute
)

// aiTaskSpec describes one headless turn.
type aiTaskSpec struct {
	// Task names the job ("investigation"): the actor id is
	// "<Task>:<Model>".
	Task string
	// ConnectionID is the provider connection; empty uses the one the
	// assistant is set to, and failing that the first.
	ConnectionID string
	Model        string
	// Effort is as in the assistant's settings; empty uses the
	// provider's default.
	Effort string
	// System is the fixed prompt; empty uses the case chat's when
	// CaseID is set and the plain chat's otherwise.
	System string
	// Brief is the user message; Images are JPEG pictures sent with it.
	// The current time is put in front of the brief, as in a chat.
	Brief  string
	Images [][]byte
	// Tools are the tools the model may use; nil means the case chat's
	// when CaseID is set and the plain chat's otherwise.
	Tools []aiTool
	// OnBehalfOf is recorded as on_behalf_of on every audit entry and
	// on what is added to a case ("auto").
	OnBehalfOf string
	// ActorName is the name a case shows for what the turn adds
	// ("Auto investigations").
	ActorName string
	// CorrelationID is put on every audit entry of the turn; empty
	// uses the session's id.
	CorrelationID string
	// CaseID binds the case tools to one investigation.
	CaseID string
	// Timeout bounds the turn; zero means the chat's limit.
	Timeout time.Duration
	// OnEvent is given every event of the turn, the same ones a chat
	// streams. A caseTurnRecorder's onEvent builds the saved turn.
	OnEvent func(defs.AIChatEvent)
	// ExtraAudit is added to the ai.session.started entry.
	ExtraAudit map[string]string

	// Kind is the kind of conversation in the journal (store.AIConv*);
	// empty means store.AIConvJob: a turn nobody continues.
	Kind string
	// JobKey finds the conversation again after a stop: the case id of an
	// investigation, the event id of a guard turn.
	JobKey string
	// Subjects is stored with the conversation for the caller to read
	// after a stop: the incident ids of an investigation, comma-separated.
	Subjects string
	// Role is the role the tools are checked against; empty means aiServiceRole.
	Role rbac.Role
	// ParentID is the conversation that started a helper.
	ParentID string
	// MaxRounds limits the tool rounds; 0 means ai.MaxToolRounds.
	MaxRounds int
	// Lead is put in front of Brief, after the time line.
	Lead string
	// SourceIP is recorded on the turn's audit entries.
	SourceIP string
	// ResumeID continues the stored conversation with this id instead of
	// opening one: no message is sent; the model goes on from the journal.
	// ExtraAudit["reason"] says why it is continued (restart or retry).
	ResumeID string
	// Keep leaves the conversation stored when its turn ended or failed
	// with a temporary provider failure, for the caller to finish
	// (aiFinishTask) or to continue (ResumeID).
	Keep bool
}

// errAIResumeGone: ResumeID names a conversation that cannot be continued.
var errAIResumeGone = errors.New("the conversation to continue is gone")

// aiTaskResult is how a headless turn went.
type aiTaskResult struct {
	SessionID string
	// ActorID is the AI actor the turn ran as ("investigation:<model>").
	ActorID string
	// Model is the model that gave the last reply.
	Model string
	Text  string
	// Usage is the tokens the turn consumed.
	Usage     ai.Usage
	ToolCalls int
	// Ended is why the turn stopped; empty when it failed.
	Ended ai.Ended
	// Stopped is a sentence saying why the turn did not simply finish
	// (too long, too many steps, refusal, cut off, failure); empty when
	// it did.
	Stopped string
	// TurnEnded is the journal's turn_ended: "" when the turn failed.
	TurnEnded string
	// Resumable: the turn failed with a temporary provider failure, Keep
	// was set, and the conversation is stored; SessionID is the id to resume.
	Resumable bool
	// kept is the session of a conversation Keep left stored.
	kept *aiSession
}

// aiFinishTask ends a conversation Keep left stored once the caller's
// own after-work is done: ai.session.ended (why), the row is deleted.
func (a *API) aiFinishTask(res *aiTaskResult, why string) {
	if res == nil || res.kept == nil {
		return
	}
	a.endAISessionLocked(res.kept, why)
	res.kept = nil
}

// aiResumeSession makes the session of the stored conversation a task
// continues. It returns errAIResumeGone, before anything runs, when
// the conversation is not one this task can continue.
func (a *API) aiResumeSession(
	ctx context.Context, spec aiTaskSpec, kind, connectionID, system string, tools []aiTool, role rbac.Role, extra map[string]string,
) (*aiSession, error) {
	if err := a.aiRecoverOnce(ctx); err != nil {
		return nil, fmt.Errorf("%w: %v", errAIJournalRead, err)
	}
	c, err := a.Store.AIConversations.Get(ctx, spec.ResumeID)
	if errors.Is(err, store.ErrAIConversationNotFound) {
		return nil, errAIResumeGone
	}
	if err != nil {
		return nil, err
	}
	conn, err := a.aiConnectionFor(ctx, connectionID)
	if err != nil {
		return nil, err
	}
	if c.Kind != kind || c.State != store.AIConvInterrupted || c.TurnEnded != "" ||
		c.ConnectionID != conn.ID || c.Model != spec.Model || c.Effort != spec.Effort {
		return nil, errAIResumeGone
	}
	if _, err := a.aiHistory(ctx, c, false); err != nil {
		if errors.Is(err, errAIBadHistory) {
			return nil, errAIResumeGone
		}
		return nil, err
	}
	sess := a.aiSessionOfRow(c, c.ID, system, tools, role, spec.SourceIP)
	// The newest user message is the one the turn answers.
	msgs, err := a.Store.AIConversations.Messages(ctx, c.ID, 0)
	if err != nil {
		return nil, err
	}
	for _, m := range msgs {
		if m.Role == string(ai.RoleUser) {
			sess.turnSeq = m.Seq
		}
	}
	resumed := map[string]string{"provider": conn.Provider}
	for k, v := range extra {
		resumed[k] = v
	}
	a.auditAISession(auditActionAISessionResumed, sess, resumed)
	return sess, nil
}

// aiTaskReady checks what every headless call needs before it sends
// anything, and settles which connection it uses.
func (a *API) aiTaskReady(ctx context.Context, task, model, connectionID string) (string, error) {
	switch {
	case a.Store == nil || a.Vault == nil:
		return "", errors.New("the AI assistant is not available: the recorder database or key vault is not open")
	case task == "":
		return "", errors.New("a background AI job needs a task name")
	case model == "":
		return "", errAINoModel
	}
	if connectionID == "" {
		// "The assistant's connection": whatever its card is set to.
		if _, settings, err := a.aiAssistantSettings(ctx); err == nil {
			connectionID = settings.ConnectionID
		}
	}
	return connectionID, nil
}

// runAITask runs one headless turn: the model works with its tools
// until it answers, under the timeout and the limit on steps, with the
// ai.session.* and ai.tool.called entries written. It returns an error and no result when the turn
// could not start. When the turn started and then failed or was cut
// short, it returns both: the result says what was used and why it
// stopped.
//
// The turn is journaled like a chat's. Its conversation is removed
// when the turn is over, unless spec.Keep leaves it for the caller.
func (a *API) runAITask(ctx context.Context, spec aiTaskSpec) (*aiTaskResult, error) {
	connectionID, err := a.aiTaskReady(ctx, spec.Task, spec.Model, spec.ConnectionID)
	if err != nil {
		return nil, err
	}
	system, tools := spec.System, spec.Tools
	if system == "" {
		system = aiSystemPrompt
		if spec.CaseID != "" {
			system = aiCaseSystemPrompt
		}
	}
	if tools == nil {
		tools = aiJobTools
		if spec.CaseID != "" {
			tools = caseChatTools
		}
	}
	kind := spec.Kind
	if kind == "" {
		kind = store.AIConvJob
	}
	role := spec.Role
	if role == "" {
		role = aiServiceRole
	}
	call := &aiChatCall{
		userID:   spec.OnBehalfOf,
		role:     role,
		settings: aiSettings{ConnectionID: connectionID, Model: spec.Model, Effort: spec.Effort},
	}
	extra := map[string]string{}
	for k, v := range spec.ExtraAudit {
		extra[k] = v
	}
	if spec.CaseID != "" {
		extra["case_id"] = spec.CaseID
	}
	var sess *aiSession
	if spec.ResumeID != "" {
		sess, err = a.aiResumeSession(ctx, spec, kind, connectionID, system, tools, role, extra)
	} else {
		sess, err = a.openAISession(ctx, call.settings, call.userID, call.role, aiSessionSpec{
			system: system, tools: tools, caseID: spec.CaseID, extraAudit: extra,
			task: spec.Task, correlationID: spec.CorrelationID, actorName: spec.ActorName,
			sourceIP: spec.SourceIP, kind: kind, jobKey: spec.JobKey, subjects: spec.Subjects, parentID: spec.ParentID,
		})
	}
	if err != nil {
		return nil, err
	}
	timeout := spec.Timeout
	if timeout <= 0 {
		timeout = aiChatTimeout
	}
	// The conversation is ended here or left to the caller, so the
	// turn never sets it idle itself.
	turn := aiTurn{
		sess: sess, call: call, onEvent: spec.OnEvent, timeout: timeout, endNow: true,
		maxRounds: spec.MaxRounds, settleLater: true,
	}
	if spec.ResumeID != "" {
		turn.resume = true
	} else {
		turn.lead, turn.question, turn.images = spec.Lead, spec.Brief, spec.Images
	}
	out := a.runAITurnCore(ctx, turn, nil)
	if errors.Is(out.err, errAIResumeGone) {
		// Somebody else took the conversation between the check and the
		// turn; nothing ran and it is not this task's to end.
		return nil, errAIResumeGone
	}

	res := &aiTaskResult{
		SessionID: sess.id, ActorID: sess.toolbox.actorID, Model: out.model, Text: out.text,
		Usage: out.usage, ToolCalls: out.toolCalls, Ended: out.ended, TurnEnded: sess.turnEnded,
	}
	// A failure is worth another try only when it may pass by itself:
	// never a timeout, and never once the caller's own context ended.
	resumable := spec.Keep && out.err != nil && !out.sessionEnded &&
		errors.Is(out.err, ai.ErrTemporary) &&
		!errors.Is(out.err, context.DeadlineExceeded) && !errors.Is(out.err, context.Canceled) &&
		ctx.Err() == nil
	switch {
	case out.sessionEnded:
		// A refusal, or a journal the conversation could not be
		// rebuilt from: ended in the turn.
	case resumable:
		// Left stored and interrupted; the session object is dropped.
		res.Resumable = true
	case out.err != nil:
		a.endAISessionLocked(sess, "error")
	case spec.Keep:
		// Left stored with its turn ended, until the caller has done
		// its own work and calls aiFinishTask.
		res.kept = sess
	case out.ended == ai.EndedSteps:
		a.endAISessionLocked(sess, "steps")
	default:
		// One turn is the whole conversation.
		a.endAISessionLocked(sess, "done")
	}

	if res.Model == "" {
		res.Model = spec.Model
	}
	switch {
	case errors.Is(out.err, context.DeadlineExceeded):
		res.Stopped = aiStoppedTooLong
	case errors.Is(out.err, context.Canceled):
		res.Stopped = "It was stopped."
	case out.err != nil:
		res.Stopped = "It failed: " + out.err.Error() + "."
	case out.toolLimit:
		res.Stopped = aiStoppedTooManySteps
	case out.ended == ai.EndedRefused:
		res.Stopped = "The provider declined to answer."
	case out.ended == ai.EndedTruncated:
		res.Stopped = "The answer was cut off at the length limit."
	}
	return res, out.err
}

// aiStructuredSpec describes one structured call: a question whose
// answer is a JSON object, with no tools.
type aiStructuredSpec struct {
	// Task, ConnectionID, Model, Effort, OnBehalfOf, CorrelationID and
	// ExtraAudit are as in aiTaskSpec.
	Task          string
	ConnectionID  string
	Model         string
	Effort        string
	OnBehalfOf    string
	CorrelationID string
	ExtraAudit    map[string]string
	System        string
	// Text is the user message, sent as it is: say the time in it if
	// the model needs it. Images are JPEG pictures sent with it.
	Text   string
	Images [][]byte
	// Schema is the object the reply must be. The reply is checked for
	// its keys and their types; ranges and lengths are for the caller.
	Schema ai.OutputSchema
	// Timeout bounds the call; zero means two minutes.
	Timeout time.Duration
}

// aiStructuredResult is the answer to a structured call.
type aiStructuredResult struct {
	// JSON is the reply; empty when the call failed.
	JSON      json.RawMessage
	SessionID string
	// ActorID is the AI actor the call ran as ("triage:<model>").
	ActorID string
	Model   string
	// Usage is the tokens the call consumed.
	Usage ai.Usage
}

// runAIStructured makes one structured call with the session audit of
// a turn. It returns an error and no result when the
// call could not start. When the provider was called and the reply
// could not be used (declined, cut off, not the object asked for), it
// returns both, so what the call used is still known. Such a reply is
// never returned as JSON.
func (a *API) runAIStructured(ctx context.Context, spec aiStructuredSpec) (*aiStructuredResult, error) {
	connectionID, err := a.aiTaskReady(ctx, spec.Task, spec.Model, spec.ConnectionID)
	if err != nil {
		return nil, err
	}
	conn, err := a.aiConnectionFor(ctx, connectionID)
	if err != nil {
		return nil, err
	}
	provider, err := a.aiProviderFor(conn)
	if err != nil {
		return nil, err
	}
	id := uuid.NewString()
	correlationID := spec.CorrelationID
	if correlationID == "" {
		correlationID = id
	}
	sess := &aiSession{
		id: id, key: id, task: spec.Task, userID: spec.OnBehalfOf, connectionID: conn.ID, model: spec.Model,
		lastUsed: time.Now(),
		// The toolbox carries who the session is; it has no tools.
		toolbox: &aiToolbox{
			api: a, role: aiServiceRole, actorID: spec.Task + ":" + spec.Model,
			onBehalfOf: spec.OnBehalfOf, correlationID: correlationID, tools: []aiTool{},
		},
	}
	a.startAISession(sess, conn.Provider, spec.ExtraAudit)

	timeout := spec.Timeout
	if timeout <= 0 {
		timeout = aiStructuredTimeout
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	got, callErr := ai.Structured(callCtx, provider, ai.StructuredRequest{
		Model: spec.Model, System: spec.System, Text: spec.Text, Images: spec.Images,
		Schema: spec.Schema, Effort: spec.Effort,
	})

	model := got.Model
	if model == "" {
		model = spec.Model
	}
	// What was consumed goes on the audit entry that ends the session.
	sess.addUsage(got.Usage)
	why := "done"
	switch {
	case errors.Is(callErr, ai.ErrRefused):
		why = "refused"
	case callErr != nil:
		why = "error"
	}
	a.endAISessionLocked(sess, why)

	res := &aiStructuredResult{
		JSON: got.JSON, SessionID: id, ActorID: sess.toolbox.actorID, Model: model,
		Usage: got.Usage,
	}
	switch {
	case errors.Is(callErr, context.DeadlineExceeded):
		callErr = fmt.Errorf("the model took longer than %s and was stopped", timeout.Round(time.Second))
	case callErr != nil:
		res.JSON = nil
	}
	return res, callErr
}
