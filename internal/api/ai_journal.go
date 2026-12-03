// Package api: the journal of the assistant's conversations.
//
// Every conversation with a model is written to the store step by
// step (internal/store/ai_journal.go): the message sent, each reply,
// each tool call before it runs and its result after. The model's own
// memory of a conversation lives with the provider adapter, in this
// process; the journal is what that memory is rebuilt from after a
// failed turn, a stopped turn or a restart. Reasoning and API keys are
// never written to it. Pictures are not part of what the model is
// shown again; a plain chat and the inbox keep small copies of them
// beside the journal, only so the client can show the conversation
// again.
//
// A plain chat and the inbox are kept until the owner deletes them
// (aiKept): ending one only closes it for the provider. Every other
// kind is working state, removed when it ends.
package api //nolint:revive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bluenviron/mediamtx/internal/ai"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/logger"
	"github.com/bluenviron/mediamtx/internal/rbac"
	"github.com/bluenviron/mediamtx/internal/store"
)

// Audit actions the journal adds.
const (
	// auditActionAISessionInterrupted: a turn was cut off and its open
	// tool calls were given a result without running anything.
	auditActionAISessionInterrupted = "ai.session.interrupted"
	// auditActionAISessionResumed: a background turn was continued from
	// its journal.
	auditActionAISessionResumed = "ai.session.resumed"
)

const (
	// aiJournalWriteTimeout is how long one write to the journal may
	// take. A write uses its own clock, so a stopped turn still records
	// what its tools did.
	aiJournalWriteTimeout = 30 * time.Second
	// aiJournalRetryWait is the pause before the result of a tool that
	// acts is written a second time.
	aiJournalRetryWait = time.Second
	// aiHelpersAtOnce is how many helpers may run at once, for the
	// whole recorder.
	aiHelpersAtOnce = 2
)

// What the model reads as the result of a call that was cut off, and
// what is put in front of the next message after a cut.
const (
	aiCutNotRun     = "Not run: the assistant's turn was cut off before this call started (the recorder restarted or could not write to its database). Call it again if you still need it."
	aiStoppedNotRun = "Not run: the turn was stopped before this call started. Call it again if you still need it."
	aiCutAgain      = "Cut off: this call was running when the assistant's turn was cut off (the recorder restarted or could not write to its database), and its result was not recorded. It changed nothing. Call it again if you still need it."
	aiCutNotDone    = "Not done: this call was cut off before its result was recorded, and the recorder has checked: nothing was changed. Call it again if you still want it."

	aiInterruptedNote = "[Your previous answer was cut off before it finished: the turn failed or was stopped, or the recorder restarted. " +
		"The tool results above say what was done and what was not. Do not repeat an action because of the cut: look first.]\n\n"
	aiContinueHint = " Send a message to continue."
)

// Why a round is closed without running anything.
const (
	aiCloseRestart = "restart"
	aiCloseStopped = "stopped"
	aiCloseFailed  = "failed"
	aiCloseSteps   = "steps"
	aiCloseStuck   = "stuck"
)

// What a person is told when the journal cannot be used.
const (
	aiJournalUnreadable = "The recorder's database could not be read, so the assistant did not start."
	aiJournalUnwritable = "The recorder's database could not be written, so the assistant did not start."
)

var (
	// errAIJournalRead is why a conversation cannot be opened or found
	// when the journal cannot be read.
	errAIJournalRead = errors.New("the recorder's database could not be read")
	// errAIJournalWrite is why a conversation cannot be opened when its
	// row cannot be stored.
	errAIJournalWrite = errors.New("the recorder's database could not be written")
	// errAIStillAnswering: a turn of this process is running in the
	// conversation.
	errAIStillAnswering = errors.New("the assistant is still answering the last message in this conversation")
	// errAIBadHistory: what is stored of a conversation cannot be sent
	// to a model.
	errAIBadHistory = errors.New("the conversation's record cannot be continued")
)

// aiHarness is what the assistant's harness keeps for one API, in memory.
type aiHarness struct {
	recoverMu sync.Mutex // held while recovery runs: callers wait for it
	recovered bool       // set only when a pass succeeded

	// loadMu makes "find the chat in memory or load it from the store"
	// one step, so two requests cannot both load it.
	loadMu sync.Mutex

	mu      sync.Mutex
	live    map[string]bool  // ids of conversations a turn of this process is running
	limits  map[string]int64 // connectionID + "|" + model -> token limit learned from a refusal
	helpers chan struct{}    // one place per helper that may run at once (aiHelpersAtOnce)
	// running holds the ids of approved requests whose work is being
	// done by this process (ai_approvals.go).
	running map[string]bool

	// titles counts the title calls in flight and runs the approved
	// requests being carried out, so tests can wait for them.
	titles sync.WaitGroup
	runs   sync.WaitGroup
	// askMu makes "check the rules, then store the question" one step,
	// and the same for a request for approval.
	askMu sync.Mutex
}

var (
	aiHarnessesMu sync.Mutex
	aiHarnesses   = map[*API]*aiHarness{}
)

// aiHarness returns the harness state of this API, made on first use.
func (a *API) aiHarness() *aiHarness {
	aiHarnessesMu.Lock()
	defer aiHarnessesMu.Unlock()
	h, ok := aiHarnesses[a]
	if !ok {
		h = &aiHarness{
			live:    map[string]bool{},
			limits:  map[string]int64{},
			helpers: make(chan struct{}, aiHelpersAtOnce),
			running: map[string]bool{},
		}
		aiHarnesses[a] = h
	}
	return h
}

func (h *aiHarness) setLive(id string, on bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if on {
		h.live[id] = true
	} else {
		delete(h.live, id)
	}
}

func (h *aiHarness) isLive(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.live[id]
}

// learnedLimit is 0 when the model never refused a conversation as too long.
func (h *aiHarness) learnedLimit(connectionID, model string) int64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.limits[connectionID+"|"+model]
}

// learn stores max(ai.LearnedFloor, LearnedShare*refusedAt), keeping
// the smaller when one is known.
func (h *aiHarness) learn(connectionID, model string, refusedAt int64) {
	limit := int64(float64(refusedAt) * ai.LearnedShare)
	if limit < ai.LearnedFloor {
		limit = ai.LearnedFloor
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	key := connectionID + "|" + model
	if old, ok := h.limits[key]; !ok || limit < old {
		h.limits[key] = limit
	}
}

// aiJournalCtx is the context of a write to the journal: the turn's
// without its cancellation, with the journal's own time limit.
func aiJournalCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), aiJournalWriteTimeout)
}

// aiCallRef names one tool call of one conversation.
type aiCallRef struct {
	ConvID        string
	Seq, Position int
}

type aiCallKey struct{}

// aiCallRefOf returns the tool call a context belongs to.
func aiCallRefOf(ctx context.Context) (aiCallRef, bool) {
	ref, ok := ctx.Value(aiCallKey{}).(aiCallRef)
	return ref, ok
}

type aiCallPos struct{ Seq, Position int }

// aiJournal writes one conversation's steps to the store. It is the
// ai.Steps of every turn. Its writes use their own context: the turn's
// without its cancellation, limited to aiJournalWriteTimeout, so a
// stopped turn still records what its tools did.
type aiJournal struct {
	api  *API
	id   string
	sess *aiSession

	mu  sync.Mutex
	seq int            // the newest assistant message
	pos map[string]int // call id -> position in that message
	// acts says, per call id of that message, whether its tool changes
	// something.
	acts map[string]bool
	// audits holds, per call id, the ai.tool.called entry to write once
	// the result is stored.
	audits map[string]defs.AuditLogEntryInput
	// unsaved are results that could not be written.
	unsaved map[aiCallPos]store.AICallSettled
}

func newAIJournal(a *API, sess *aiSession) *aiJournal {
	return &aiJournal{
		api: a, id: sess.id, sess: sess,
		pos: map[string]int{}, acts: map[string]bool{},
		audits:  map[string]defs.AuditLogEntryInput{},
		unsaved: map[aiCallPos]store.AICallSettled{},
	}
}

// aiTurnEndedOf is the journal's word for how a final reply ended.
func aiTurnEndedOf(stop ai.StopReason) string {
	switch stop {
	case ai.StopMaxTokens:
		return store.AITurnTruncated
	case ai.StopRefusal:
		return store.AITurnRefused
	default:
		return store.AITurnAnswered
	}
}

// Replied implements ai.Steps.
func (j *aiJournal) Replied(ctx context.Context, turn *ai.Turn, final bool) error {
	ended := ""
	if final {
		ended = aiTurnEndedOf(turn.Stop)
	}
	calls := make([]store.AIToolCall, 0, len(turn.ToolCalls))
	pos := make(map[string]int, len(turn.ToolCalls))
	acts := make(map[string]bool, len(turn.ToolCalls))
	for i, c := range turn.ToolCalls {
		tool := j.sess.toolbox.tool(c.Name)
		does := tool != nil && tool.acts
		calls = append(calls, store.AIToolCall{CallID: c.ID, Name: c.Name, InputJSON: string(c.Input), Acts: does})
		pos[c.ID], acts[c.ID] = i, does
	}
	wctx, cancel := aiJournalCtx(ctx)
	defer cancel()
	u := turn.Usage
	seq, err := j.api.Store.AIConversations.AppendReply(wctx, j.id, turn.Text, string(turn.Replay), calls,
		u.InputTokens+u.CacheReadTokens+u.CacheWriteTokens, u.OutputTokens, ended)
	if err != nil {
		return fmt.Errorf("the assistant's reply could not be recorded: %w", err)
	}
	j.mu.Lock()
	j.seq, j.pos, j.acts = seq, pos, acts
	j.mu.Unlock()
	if final {
		j.sess.turnEnded = ended
	}
	return nil
}

// ToolStarted implements ai.Steps. The tool runs only if the journal
// says "started" first.
func (j *aiJournal) ToolStarted(ctx context.Context, call ai.ToolCall) error {
	ref, ok := j.ref(call.ID)
	if !ok {
		return fmt.Errorf("the call of %s is not in the assistant's record, so it was not run", call.Name)
	}
	wctx, cancel := aiJournalCtx(ctx)
	defer cancel()
	if err := j.api.Store.AIConversations.StartCall(wctx, j.id, ref.Seq, ref.Position, time.Now()); err != nil {
		return fmt.Errorf("the call of %s could not be recorded, so it was not run: %w", call.Name, err)
	}
	return nil
}

// ToolFinished implements ai.Steps. The audit entry of the call is
// written after its result is in the journal, whether or not that
// write worked: journal first, audit after.
func (j *aiJournal) ToolFinished(ctx context.Context, call ai.ToolCall, res *ai.ToolResult, ran bool) error {
	defer j.emitAudit(call.ID)
	ref, ok := j.ref(call.ID)
	if !ok {
		return fmt.Errorf("the call of %s is not in the assistant's record", call.Name)
	}
	outcome := store.AICallOK
	switch {
	case !ran:
		outcome = store.AICallNotRun
	case res.IsError:
		outcome = store.AICallFailed
	}
	summary := res.Summary
	if summary == "" {
		summary = call.Name
	}
	write := func() error {
		wctx, cancel := aiJournalCtx(ctx)
		defer cancel()
		// The journal holds only how many pictures there were.
		return j.api.Store.AIConversations.FinishCall(wctx, j.id, ref.Seq, ref.Position,
			outcome, res.Text, summary, len(res.Images), time.Now())
	}
	err := write()
	if err == nil && ran && aiKept(j.sess.kind) && len(res.Images) > 0 {
		// A kept conversation shows again what the call looked at.
		wctx, cancel := aiJournalCtx(ctx)
		j.api.aiKeepPictures(wctx, j.id, ref.Seq, ref.Position, res.Images)
		cancel()
	}
	j.mu.Lock()
	does := j.acts[call.ID]
	j.mu.Unlock()
	if err != nil && does {
		// What a tool did to a camera or a case must not be lost to one
		// slow write.
		time.Sleep(aiJournalRetryWait)
		err = write()
	}
	if err == nil {
		return nil
	}
	// The real result is kept here and used when the round is closed.
	j.mu.Lock()
	j.unsaved[aiCallPos{ref.Seq, ref.Position}] = store.AICallSettled{
		Seq: ref.Seq, Position: ref.Position, Outcome: outcome, ResultText: res.Text, Summary: summary,
	}
	j.mu.Unlock()
	return fmt.Errorf("the result of %s could not be recorded: %w", call.Name, err)
}

// ref names the call being run, for anything that must be done once only.
func (j *aiJournal) ref(callID string) (aiCallRef, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	p, ok := j.pos[callID]
	if !ok {
		return aiCallRef{}, false
	}
	return aiCallRef{ConvID: j.id, Seq: j.seq, Position: p}, true
}

// holdAudit keeps a call's audit entry until its result is stored.
func (j *aiJournal) holdAudit(callID string, e defs.AuditLogEntryInput) {
	j.mu.Lock()
	j.audits[callID] = e
	j.mu.Unlock()
}

func (j *aiJournal) emitAudit(callID string) {
	j.mu.Lock()
	e, ok := j.audits[callID]
	delete(j.audits, callID)
	j.mu.Unlock()
	if ok {
		j.api.emitAudit(e)
	}
}

// flushAudits writes every audit entry still held. A turn calls it
// when its run is over, so no entry outlives the turn unwritten.
func (j *aiJournal) flushAudits() {
	j.mu.Lock()
	held := j.audits
	j.audits = map[string]defs.AuditLogEntryInput{}
	j.mu.Unlock()
	for _, e := range held {
		j.api.emitAudit(e)
	}
}

// takeUnsaved returns the results that could not be written and
// forgets them.
func (j *aiJournal) takeUnsaved() map[aiCallPos]store.AICallSettled {
	j.mu.Lock()
	defer j.mu.Unlock()
	out := j.unsaved
	j.unsaved = map[aiCallPos]store.AICallSettled{}
	if len(out) == 0 {
		return nil
	}
	return out
}

// aiSettled is what a call that had started and has no result is
// taken to be.
type aiSettled struct {
	Text    string // what the model reads as the call's result
	Outcome string // store.AICallOK (it did happen), AICallFailed (it did not), AICallUnknown
}

// aiCloseSpec says how a round is closed.
type aiCloseSpec struct {
	Why       string // restart|stopped|failed|steps|stuck
	State     string // the conversation's state afterwards
	TurnEnded string // "" or store.AITurnSteps
	// Unsaved are real results the journal could not write when the tools finished.
	Unsaved map[aiCallPos]store.AICallSettled
}

// auditAIStored writes an audit entry about a stored conversation, as
// the AI actor it ran as.
func (a *API) auditAIStored(action string, c *store.AIConversation, t *aiToolbox, extra map[string]string) {
	attrs := map[string]string{"task": c.Task, "model": c.Model, "on_behalf_of": t.onBehalfOf}
	for k, v := range extra {
		attrs[k] = v
	}
	a.emitAudit(defs.AuditLogEntryInput{
		ActorKind:     defs.AuditActorKindAI,
		ActorID:       t.actorID,
		Action:        action,
		Outcome:       defs.AuditOutcomeSuccess,
		ResourceKind:  "ai_session",
		ResourceID:    c.ID,
		CorrelationID: t.correlationID,
		SourceIP:      t.sourceIP,
		Attributes:    attrs,
	})
}

// aiCloseRound gives every call of the newest reply that has no result
// one, without running anything, and sets the conversation's state.
func (a *API) aiCloseRound(
	ctx context.Context, c *store.AIConversation, t *aiToolbox, s aiCloseSpec,
) (unknown, notRun int, err error) {
	open, err := a.Store.AIConversations.OpenCalls(ctx, c.ID)
	if err != nil {
		return 0, 0, err
	}
	type ruled struct {
		call  *store.AIToolCall
		after string
		ok    bool
	}
	settled := make([]store.AICallSettled, 0, len(open))
	var byRule []ruled
	for _, call := range open {
		if u, ok := s.Unsaved[aiCallPos{call.Seq, call.Position}]; ok {
			settled = append(settled, u)
			continue
		}
		out := store.AICallSettled{Seq: call.Seq, Position: call.Position, Summary: call.Name}
		if call.State == store.AICallAsked {
			out.Outcome = store.AICallNotRun
			switch s.Why {
			case aiCloseSteps:
				out.ResultText = ai.ToolLimitNotice
			case aiCloseStopped, aiCloseFailed:
				out.ResultText = aiStoppedNotRun
			default:
				out.ResultText = aiCutNotRun
			}
			notRun++
			settled = append(settled, out)
			continue
		}
		// It had started. Nothing is run: the tool's own rule says what
		// the call is taken to be.
		got := aiSettled{Text: aiCutAgain, Outcome: store.AICallFailed}
		after := "cut_off"
		tool := t.tool(call.Name)
		if tool == nil {
			tool = aiToolNamed(call.Name)
		}
		if tool != nil && tool.afterRestart != nil {
			got = tool.afterRestart(ctx, t, call)
			switch {
			case got.Outcome == store.AICallOK:
				after = "done"
			case got.Outcome == store.AICallUnknown:
				after = "unknown"
			case strings.HasPrefix(got.Text, aiCutAgain):
				after = "cut_off"
			default:
				got.Outcome = store.AICallFailed
				after = "not_done"
			}
		}
		if got.Outcome == store.AICallUnknown {
			unknown++
		}
		out.Outcome, out.ResultText = got.Outcome, got.Text
		settled = append(settled, out)
		byRule = append(byRule, ruled{call: call, after: after, ok: got.Outcome == store.AICallOK})
	}
	if err := a.Store.AIConversations.CloseRound(ctx, c.ID, settled, s.State, s.TurnEnded); err != nil {
		return 0, 0, err
	}
	for _, r := range byRule {
		outcome := defs.AuditOutcomeFailure
		if r.ok {
			outcome = defs.AuditOutcomeSuccess
		}
		a.emitAudit(defs.AuditLogEntryInput{
			ActorKind:     defs.AuditActorKindAI,
			ActorID:       t.actorID,
			Action:        auditActionAIToolCalled,
			Outcome:       outcome,
			ResourceKind:  "ai_tool",
			ResourceID:    r.call.Name,
			CorrelationID: t.correlationID,
			SourceIP:      t.sourceIP,
			Attributes:    map[string]string{"tool": r.call.Name, "on_behalf_of": t.onBehalfOf, "after_restart": r.after},
		})
	}
	if s.Why != aiCloseSteps {
		a.auditAIStored(auditActionAISessionInterrupted, c, t, map[string]string{
			"reason": s.Why, "calls_unknown": strconv.Itoa(unknown), "calls_not_run": strconv.Itoa(notRun),
		})
	}
	return unknown, notRun, nil
}

// aiCloseTurn closes the open round of a session's turn that did not
// end by itself. When the journal cannot be written the session keeps
// what is to be done, and its next turn does it first.
func (a *API) aiCloseTurn(ctx context.Context, sess *aiSession, s aiCloseSpec) bool {
	s.Unsaved = sess.journal.takeUnsaved()
	wctx, cancel := aiJournalCtx(ctx)
	defer cancel()
	c, err := a.Store.AIConversations.Get(wctx, sess.id)
	if err == nil {
		_, _, err = a.aiCloseRound(wctx, c, sess.toolbox, s)
	}
	if err != nil {
		sess.unsettled = &s
		a.Log(logger.Warn, "assistant: the end of a turn could not be recorded (conversation %s): %v", sess.id, err)
		return false
	}
	return true
}

// aiSettleTurn marks a turn's after-work as done: a conversation whose
// turn ended goes idle. The caller of a turn with settleLater calls it
// once it has saved what it saves.
func (a *API) aiSettleTurn(sess *aiSession) {
	if sess.closed || sess.turnEnded == "" || sess.journal == nil {
		return
	}
	wctx, cancel := aiJournalCtx(context.Background())
	defer cancel()
	if err := a.Store.AIConversations.SetState(wctx, sess.id, store.AIConvIdle); err != nil &&
		!errors.Is(err, store.ErrAIConversationNotFound) {
		// The row stays running with its turn ended; the sweep sets it
		// idle later.
		a.Log(logger.Warn, "assistant: a finished turn could not be recorded as finished (conversation %s): %v", sess.id, err)
	}
}

// aiPicturesNotKept is the line a user message ends with in a rebuilt
// history when pictures came with it.
func aiPicturesNotKept(n int) string {
	return "\n[" + strconv.Itoa(n) + " pictures came with this message and are not kept.]"
}

// aiResultPicturesNotKept is the same for a tool result.
func aiResultPicturesNotKept(n int) string {
	return "\n[" + strconv.Itoa(n) + " pictures were returned and are not kept. Ask for them again if you need them.]"
}

// aiHistory is the history a conversation is rebuilt from: the
// compacted block, if there is one, then every message after
// compacted_seq, each tool round with one result per call. openRound
// leaves out the results of the newest reply when it has tool calls:
// the caller is about to send them.
func (a *API) aiHistory(ctx context.Context, c *store.AIConversation, openRound bool) ([]ai.Message, error) {
	return a.aiHistoryFor(ctx, c, openRound, 0)
}

// aiHistoryFor is aiHistory for a caller that gives the user message
// withPictures its pictures back: that message is not said to have
// lost them.
func (a *API) aiHistoryFor(
	ctx context.Context, c *store.AIConversation, openRound bool, withPictures int,
) ([]ai.Message, error) {
	msgs, err := a.Store.AIConversations.Messages(ctx, c.ID, c.CompactedSeq)
	if err != nil {
		return nil, err
	}
	calls, err := a.Store.AIConversations.Calls(ctx, c.ID, c.CompactedSeq)
	if err != nil {
		return nil, err
	}
	bySeq := map[int][]*store.AIToolCall{}
	for _, call := range calls {
		bySeq[call.Seq] = append(bySeq[call.Seq], call)
	}
	var h []ai.Message
	addUser := func(text string) {
		// Two user messages never follow each other: the block and the
		// first kept message, or two questions around a lost reply.
		if n := len(h); n > 0 && h[n-1].Role == ai.RoleUser {
			h[n-1].Text += "\n\n" + text
			return
		}
		h = append(h, ai.Message{Role: ai.RoleUser, Text: text})
	}
	if c.Compacted != "" {
		addUser(c.Compacted)
	}
	for i, m := range msgs {
		if m.Role == string(ai.RoleUser) {
			text := m.Lead + m.Text
			if m.Pictures > 0 && m.Seq != withPictures {
				text += aiPicturesNotKept(m.Pictures)
			}
			addUser(text)
			continue
		}
		reply := ai.Message{Role: ai.RoleAssistant, Text: m.Text}
		if m.Replay != "" {
			reply.Replay = json.RawMessage(m.Replay)
		}
		asked := bySeq[m.Seq]
		for _, call := range asked {
			reply.ToolCalls = append(reply.ToolCalls, ai.ToolCall{
				ID: call.CallID, Name: call.Name, Input: json.RawMessage(call.InputJSON),
			})
		}
		if strings.TrimSpace(reply.Text) == "" {
			// A provider refuses text that is empty or only white space.
			reply.Text = ""
			if len(asked) == 0 {
				reply.Text = "(no reply)"
			}
		}
		h = append(h, reply)
		if len(asked) == 0 || (openRound && i == len(msgs)-1) {
			continue
		}
		round := ai.Message{Role: ai.RoleTool}
		for _, call := range asked {
			if call.State != store.AICallFinished {
				return nil, fmt.Errorf("%w: the call of %s has no result", errAIBadHistory, call.Name)
			}
			text := call.ResultText
			if call.Pictures > 0 {
				text += aiResultPicturesNotKept(call.Pictures)
			}
			round.Results = append(round.Results, ai.ToolResult{
				Text: text, IsError: call.Outcome != store.AICallOK, Summary: call.Summary,
			})
		}
		h = append(h, round)
	}
	if err := ai.CheckHistory(h); err != nil {
		return nil, fmt.Errorf("%w: %v", errAIBadHistory, err)
	}
	return h, nil
}

// aiNoProviderError is why a conversation cannot be rebuilt when no
// provider can be made for its connection (its key cannot be read, or
// its kind is not known). Its text is that of the error it holds.
type aiNoProviderError struct{ err error }

func (e *aiNoProviderError) Error() string { return e.err.Error() }

func (e *aiNoProviderError) Unwrap() error { return e.err }

// aiRebuildImpossible reports whether a rebuild failed for a reason
// that does not pass: what is stored cannot be sent to a model, the
// connection is gone, or no provider can be made for it. Any other
// failure (the database could not be read, the request ended) leaves
// the conversation as it was, for the next try.
func aiRebuildImpossible(err error) bool {
	var noProvider *aiNoProviderError
	return errors.Is(err, errAIBadHistory) ||
		errors.Is(err, store.ErrAIConnectionNotFound) ||
		errors.As(err, &noProvider)
}

// aiRebuild builds the session's model conversation from its journal
// and makes it the session's. It sets sess.picBytes to the bytes of
// sess.turnImages. The pictures of the turn go back on the last user
// message on every rebuild, so a rebuild in the middle of a turn does
// not lose them.
func (a *API) aiRebuild(ctx context.Context, sess *aiSession, openRound bool) (ai.Conversation, error) {
	c, err := a.Store.AIConversations.Get(ctx, sess.id)
	if err != nil {
		return nil, err
	}
	withPictures := 0
	if len(sess.turnImages) > 0 {
		withPictures = sess.turnSeq
	}
	h, err := a.aiHistoryFor(ctx, c, openRound, withPictures)
	if err != nil {
		return nil, err
	}
	var picBytes int64
	if len(sess.turnImages) > 0 {
		for i := len(h) - 1; i >= 0; i-- {
			if h[i].Role == ai.RoleUser {
				h[i].Images = sess.turnImages
				break
			}
		}
		for _, img := range sess.turnImages {
			picBytes += int64(len(img))
		}
	}
	conn, err := a.Store.AIConnections.Get(ctx, sess.connectionID)
	if err != nil {
		return nil, err
	}
	provider, err := a.aiProviderFor(conn)
	if err != nil {
		return nil, &aiNoProviderError{err: err}
	}
	// The model and the effort are the conversation's own: they were
	// settled by aiModelFor when it was opened.
	conv := provider.NewConversation(ai.ConversationConfig{
		Model:   sess.model,
		System:  sess.system,
		Tools:   aiToolDefsOf(sess.toolbox.toolList(), sess.toolbox.role),
		Effort:  sess.effort,
		History: h,
	})
	sess.conv, sess.picBytes = conv, picBytes
	return conv, nil
}

// aiSessionOfRow makes the session of a stored conversation. Its
// model conversation is built when it is next needed.
func (a *API) aiSessionOfRow(c *store.AIConversation, key, system string, tools []aiTool, role rbac.Role, sourceIP string) *aiSession {
	correlationID := c.CorrelationID
	if correlationID == "" {
		correlationID = c.ID
	}
	sess := &aiSession{
		id:           c.ID,
		key:          key,
		kind:         c.Kind,
		system:       system,
		task:         c.Task,
		userID:       c.UserID,
		connectionID: c.ConnectionID,
		model:        c.Model,
		effort:       c.Effort,
		turn:         c.Turn,
		turnEnded:    c.TurnEnded,
		lastUsed:     c.UpdatedAt,
		// The model has been told about the case once a message is stored.
		primed:      c.Turn > 0,
		interrupted: c.State == store.AIConvInterrupted,
		usage:       ai.Usage{InputTokens: c.InputTokens, OutputTokens: c.OutputTokens},
		toolbox: &aiToolbox{
			api:           a,
			role:          role,
			actorID:       c.Task + ":" + c.Model,
			onBehalfOf:    c.UserID,
			correlationID: correlationID,
			sourceIP:      sourceIP,
			tools:         tools,
			caseID:        c.CaseID,
			actorName:     c.ActorName,
		},
	}
	sess.toolbox.sess = sess
	sess.journal = newAIJournal(a, sess)
	return sess
}

// aiLoadSession makes a session of a stored chat, the inbox or a case
// chat and puts it in sessions. nil when the conversation is of another
// kind. The caller has checked that it is this user's.
func (a *API) aiLoadSession(
	ctx context.Context, c *store.AIConversation, sourceIP string, sessions *aiSessionStore,
) (*aiSession, error) {
	if err := a.aiRecoverOnce(ctx); err != nil {
		return nil, err
	}
	var key, system string
	var tools []aiTool
	switch c.Kind {
	case store.AIConvChat, store.AIConvInbox:
		key, system, tools = c.ID, aiSystemPrompt, aiTools
	case store.AIConvCaseChat:
		key, system, tools = caseChatKey(c.CaseID, c.UserID), aiCaseSystemPrompt, caseChatTools
	default:
		return nil, nil
	}
	if c.State == store.AIConvRunning {
		if a.aiHarness().isLive(c.ID) {
			return nil, errAIStillAnswering
		}
		// Recovery has run, so nothing should be running that no turn
		// holds. If something is, it is closed as a stuck turn.
		if c.TurnEnded == "" {
			if _, _, err := a.aiCloseRound(ctx, c, a.aiToolboxOf(c), aiCloseSpec{
				Why: aiCloseStuck, State: store.AIConvInterrupted,
			}); err != nil {
				return nil, err
			}
			c.State = store.AIConvInterrupted
		}
	}
	sess := a.aiSessionOfRow(c, key, system, tools, rbac.Role(c.Role), sourceIP)
	if aiKept(c.Kind) && c.Turn > 0 && c.Compacted == aiDeclinedBlock {
		// The provider declined this conversation and nothing has been
		// written since, so the model is shown none of it: not what the
		// recorder told it at the start either (what the assistant
		// remembers, the standing instructions). The next message says
		// that again.
		if msgs, err := a.Store.AIConversations.Messages(ctx, c.ID, c.CompactedSeq); err == nil && len(msgs) == 0 {
			sess.primed = false
		}
	}
	if sessions != nil {
		for _, old := range sessions.put(sess) {
			a.endAISession(old, "idle")
		}
	}
	return sess, nil
}

// aiTranscriptOfTurn is a turn's answer as the parts a case saves:
// the text written, and one finished chip per call (failed when its
// outcome is not ok), in order.
func (a *API) aiTranscriptOfTurn(ctx context.Context, convID string, turn int) ([]defs.CaseMessagePart, error) {
	msgs, err := a.Store.AIConversations.Messages(ctx, convID, 0)
	if err != nil {
		return nil, err
	}
	calls, err := a.Store.AIConversations.Calls(ctx, convID, 0)
	if err != nil {
		return nil, err
	}
	bySeq := map[int][]*store.AIToolCall{}
	for _, call := range calls {
		bySeq[call.Seq] = append(bySeq[call.Seq], call)
	}
	parts := []defs.CaseMessagePart{}
	for _, m := range msgs {
		if m.Turn != turn || m.Role != string(ai.RoleAssistant) {
			continue
		}
		parts = append(parts, aiPartsOfReply(m, bySeq[m.Seq], nil)...)
	}
	return parts, nil
}

// aiPartsOfReply is one stored reply as parts: its text, then one
// finished chip per call. pictures, when given, are the ids of the
// stored copies of what each call looked at, by the call's position.
func aiPartsOfReply(m *store.AIMessage, calls []*store.AIToolCall, pictures map[int][]string) []defs.CaseMessagePart {
	var parts []defs.CaseMessagePart
	if text := strings.TrimSpace(m.Text); text != "" {
		parts = append(parts, defs.CaseMessagePart{Text: text})
	}
	for _, call := range calls {
		summary := call.Summary
		if summary == "" {
			summary = call.Name
		}
		parts = append(parts, defs.CaseMessagePart{Tool: &defs.AIChatTool{
			ID: call.CallID, Name: call.Name, State: "finished", Summary: summary,
			Failed:   call.State != store.AICallFinished || call.Outcome != store.AICallOK,
			Pictures: pictures[call.Position],
		}})
	}
	return parts
}

// aiTurnMessageID is the id of the case message that holds a turn's answer.
func aiTurnMessageID(convID string, turn int) string {
	return convID + ":" + strconv.Itoa(turn)
}

// aiKept reports whether conversations of a kind are kept until the
// owner deletes them: the plain chat and the inbox. Ending one only
// closes it for the provider.
func aiKept(kind string) bool {
	return kind == store.AIConvChat || kind == store.AIConvInbox
}

// aiEndStored ends a stored conversation no session holds: the
// ai.session.ended entry with the stored token totals and why, then
// the row is deleted. A kept conversation is only closed for the
// provider, and only when it was open: its row stays.
func (a *API) aiEndStored(ctx context.Context, c *store.AIConversation, why string) {
	if aiKept(c.Kind) && !c.Live {
		return
	}
	a.auditAIStored(auditActionAISessionEnded, c, a.aiToolboxOf(c), map[string]string{
		"reason":        why,
		"input_tokens":  strconv.FormatInt(c.InputTokens, 10),
		"output_tokens": strconv.FormatInt(c.OutputTokens, 10),
	})
	if aiKept(c.Kind) {
		if err := a.Store.AIConversations.SetLive(ctx, c.ID, false); err != nil {
			a.Log(logger.Warn, "assistant: a conversation could not be marked closed (%s): %v", c.ID, err)
			return
		}
		c.Live, c.InputTokens, c.OutputTokens = false, 0, 0
		return
	}
	if err := a.Store.AIConversations.Delete(ctx, c.ID); err != nil {
		a.Log(logger.Warn, "assistant: an ended conversation could not be removed (%s): %v", c.ID, err)
	}
}
