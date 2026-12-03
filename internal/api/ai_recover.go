// Package api: what the journal of the assistant's conversations is
// used for after a stop.
//
// When the recorder starts, every conversation the last run left in
// the middle of a turn is settled before any new turn runs: its open
// tool calls get a result without anything being run, and what is done
// next depends on its kind. A chat waits for the person's next
// message. A case chat gets the answer that was not saved. An
// investigation is left for auto investigations to continue. A guard
// turn, a helper and any other background turn are never continued. A
// spoken conversation at a camera is ended whatever state it was left
// in: nothing is run for it and nothing more is said.
//
// A sweep keeps the journal small afterwards. For every kind but two
// it is working state, not a record: the record is the audit log, the
// case and its saved conversation. A plain chat and the inbox are kept
// until the owner deletes them; the sweep only closes them for the
// provider when they have been quiet.
package api //nolint:revive

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/bluenviron/mediamtx/internal/logger"
	"github.com/bluenviron/mediamtx/internal/rbac"
	"github.com/bluenviron/mediamtx/internal/store"
)

const (
	// aiJournalSweep is how often the journal is tidied.
	aiJournalSweep = 10 * time.Minute
	// aiStuckAfter: a running row no turn of this process holds is
	// settled after this long.
	aiStuckAfter = 30 * time.Minute
	// aiJournalBackstop: no conversation of any kind is kept longer
	// without a step.
	aiJournalBackstop = 24 * time.Hour

	// aiCutAnswerLine is the error line of a case chat answer that was
	// cut off by a stop of the recorder.
	aiCutAnswerLine = "The assistant's answer was cut off before it finished. Ask it to continue."
)

// errAINoStore is why recovery cannot run on an API without a database.
var errAINoStore = errors.New("the recorder database is not open")

// aiToolNamed finds a tool by name among every tool the assistant has
// in any conversation.
func aiToolNamed(name string) *aiTool {
	for i := range caseChatTools {
		if caseChatTools[i].def.Name == name {
			return &caseChatTools[i]
		}
	}
	// The one tool only the assistant's own work has.
	if name == askOwnerTool.def.Name {
		return &askOwnerTool
	}
	return nil
}

// aiToolboxOf makes the toolbox of a stored conversation, for recovery:
// it says who the conversation acted as and which case it was bound to.
func (a *API) aiToolboxOf(c *store.AIConversation) *aiToolbox {
	correlationID := c.CorrelationID
	if correlationID == "" {
		correlationID = c.ID
	}
	tools := caseChatTools
	switch c.Kind {
	case store.AIConvChat, store.AIConvInbox:
		tools = aiTools
	case store.AIConvInvestigation:
		tools = autoInvestigationTools
	case store.AIConvGuard:
		tools = smartGuardTools
	case store.AIConvVoice:
		// A spoken conversation is never settled through its tools
		// (aiRecover ends it before that), so it is given none.
		tools = nil
	}
	return &aiToolbox{
		api:           a,
		role:          rbac.Role(c.Role),
		actorID:       c.Task + ":" + c.Model,
		onBehalfOf:    c.UserID,
		correlationID: correlationID,
		tools:         tools,
		caseID:        c.CaseID,
		actorName:     c.ActorName,
	}
}

// RunAIJournal settles what the last run of the recorder left
// unfinished, then keeps the journal small until ctx ends. Core starts
// it next to RunGuard and RunAutoUpkeep.
func (a *API) RunAIJournal(ctx context.Context) {
	if a.Store == nil {
		return
	}
	if err := a.aiRecoverOnce(ctx); err != nil && ctx.Err() == nil {
		a.Log(logger.Warn, "assistant: conversations cut off by the last stop could not be settled yet: %v", err)
	}
	ticker := time.NewTicker(aiJournalSweep)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			a.aiSweep(ctx, time.Now())
		}
	}
}

// aiRecoverOnce runs aiRecover once per API. A caller that arrives
// while it runs waits for it. A pass that failed is run again by the
// next caller.
func (a *API) aiRecoverOnce(ctx context.Context) error {
	h := a.aiHarness()
	h.recoverMu.Lock()
	defer h.recoverMu.Unlock()
	if h.recovered {
		return nil
	}
	if a.Store == nil {
		return errAINoStore
	}
	if err := a.aiRecover(ctx); err != nil {
		return err
	}
	h.recovered = true
	return nil
}

// aiRecover settles every conversation the last run left unfinished.
// Every step is safe to repeat.
func (a *API) aiRecover(ctx context.Context) error {
	list, err := a.Store.AIConversations.List(ctx)
	if err != nil {
		return err
	}
	for _, c := range list {
		if c.Kind == store.AIConvVoice {
			// A spoken conversation is never resumed: the visitor is
			// gone. It is ended as it is, in whatever state, without
			// asking the model, without settling its open tool calls
			// and without a word through the loudspeaker.
			a.aiEndStored(ctx, c, aiCloseRestart)
			continue
		}
		if c.State == store.AIConvRunning {
			// One process, and recovery runs before any turn: a running
			// row is a leftover.
			if err := a.aiSettleLeftover(ctx, c, aiCloseRestart); err != nil {
				return err
			}
			if aiKept(c.Kind) {
				// It stays, interrupted or idle; the session the last
				// run had open with the provider is over.
				a.aiEndStored(ctx, c, aiCloseRestart)
			}
			continue
		}
		switch c.Kind {
		case store.AIConvChat, store.AIConvInbox:
			// Kept. The session the last run had open is over; the
			// next message opens another.
			a.aiEndStored(ctx, c, aiCloseRestart)
		case store.AIConvCaseChat:
			// This covers a stop between closing a failed turn and
			// saving it.
			if err := a.aiSaveStoredAnswer(ctx, c); err != nil {
				return err
			}
		case store.AIConvGuard:
			// This covers a stop, or a failed write, between closing
			// the guard turn's round and saving what it did.
			if err := a.aiSaveGuardActions(ctx, c); err != nil {
				return err
			}
			a.aiEndStored(ctx, c, aiCloseRestart)
		case store.AIConvHelper, store.AIConvJob:
			a.aiEndStored(ctx, c, aiCloseRestart)
		}
	}
	// A request the owner approved is carried out, also when the
	// recorder stopped in the middle of it.
	a.approvalsResume(ctx)
	return nil
}

// aiSettleLeftover settles a running conversation that no turn holds:
// its open round is closed by rule, and then what its kind needs is
// done. why is restart or stuck.
func (a *API) aiSettleLeftover(ctx context.Context, c *store.AIConversation, why string) error {
	if c.Kind == store.AIConvVoice {
		// Never continued and never settled by rule: only ended.
		a.aiEndStored(ctx, c, why)
		return nil
	}
	if c.TurnEnded == "" {
		if _, _, err := a.aiCloseRound(ctx, c, a.aiToolboxOf(c), aiCloseSpec{
			Why: why, State: store.AIConvInterrupted,
		}); err != nil {
			return err
		}
		c.State = store.AIConvInterrupted
	}
	setState := func(state string) error {
		if err := a.Store.AIConversations.SetState(ctx, c.ID, state); err != nil {
			return err
		}
		c.State = state
		return nil
	}
	switch c.Kind {
	case store.AIConvChat, store.AIConvInbox:
		// Cut mid-turn: the person's next message continues it. The
		// model had finished: nothing was left to do.
		if c.TurnEnded != "" {
			return setState(store.AIConvIdle)
		}
	case store.AIConvCaseChat:
		if err := a.aiSaveStoredAnswer(ctx, c); err != nil {
			return err
		}
		if c.TurnEnded != "" {
			return setState(store.AIConvIdle)
		}
	case store.AIConvInvestigation:
		// Auto investigations continue it, or do only its wrap-up when
		// the model had finished (turn_ended is kept).
		if c.TurnEnded != "" {
			return setState(store.AIConvInterrupted)
		}
	case store.AIConvGuard:
		// Never continued. What it did goes on its decision.
		if err := a.aiSaveGuardActions(ctx, c); err != nil {
			return err
		}
		a.aiEndStored(ctx, c, why)
	default:
		// A helper's parent settles its own delegate call when its
		// round is closed; a job is never continued.
		a.aiEndStored(ctx, c, why)
	}
	return nil
}

// aiSaveStoredAnswer adds the answer of a case chat's newest turn to
// the case's saved conversation when it is not there yet. The message
// has the id the turn itself would have given it, so it is saved once.
func (a *API) aiSaveStoredAnswer(ctx context.Context, c *store.AIConversation) error {
	if c.Turn <= 0 || c.CaseID == "" {
		return nil
	}
	parts, err := a.aiTranscriptOfTurn(ctx, c.ID, c.Turn)
	if err != nil {
		return err
	}
	b, err := json.Marshal(parts)
	if err != nil {
		return err
	}
	m := &store.CaseMessage{
		ID: aiTurnMessageID(c.ID, c.Turn), CaseID: c.CaseID, Role: caseMessageRoleAssistant,
		Author: c.Task + ":" + c.Model, PartsJSON: string(b), Ended: c.TurnEnded,
	}
	if c.TurnEnded == "" {
		m.Error = aiCutAnswerLine
	}
	err = a.Store.CaseMessages.Append(ctx, m)
	if errors.Is(err, store.ErrCaseNotFound) {
		// The case was deleted: there is no transcript to add to.
		return nil
	}
	return err
}

// aiSaveGuardActions writes what a guard turn did to the decision
// about its event: what it is known to have done, and what may or may
// not have happened. A decision that already lists actions is left as
// it is: the turn itself returned and wrote them, in its own words.
func (a *API) aiSaveGuardActions(ctx context.Context, c *store.AIConversation) error {
	if c.JobKey == "" {
		return nil
	}
	calls, err := a.Store.AIConversations.Calls(ctx, c.ID, 0)
	if err != nil {
		return err
	}
	var did []string
	for _, call := range calls {
		if !call.Acts {
			continue
		}
		summary := call.Summary
		if summary == "" {
			summary = call.Name
		}
		switch call.Outcome {
		case store.AICallOK:
			did = append(did, summary)
		case store.AICallUnknown:
			did = append(did, summary+" (may or may not have happened)")
		}
	}
	if len(did) == 0 {
		return nil
	}
	d, err := a.Store.SmartNotifications.GetDecision(ctx, c.JobKey)
	if err != nil {
		return err
	}
	if d == nil || len(d.Actions) > 0 {
		return nil
	}
	return a.Store.SmartNotifications.SetDecisionActions(ctx, c.JobKey, did)
}

// aiSessionInMemory finds the session of a conversation in the stores
// that keep chats.
func (a *API) aiSessionInMemory(id string) (*aiSession, *aiSessionStore) {
	for _, s := range []*aiSessionStore{a.aiSessions(), a.caseChatSessions()} {
		if sess := s.byID(id); sess != nil {
			return sess, s
		}
	}
	return nil, nil
}

// aiEndAnywhere ends a conversation that is not answering: through its
// session when one in memory holds it, else from the store.
func (a *API) aiEndAnywhere(ctx context.Context, c *store.AIConversation, why string) {
	sess, sessions := a.aiSessionInMemory(c.ID)
	if sess == nil {
		a.aiEndStored(ctx, c, why)
		return
	}
	if !sess.mu.TryLock() {
		// It is being used this moment; the next sweep looks again.
		return
	}
	defer sess.mu.Unlock()
	sessions.remove(sess)
	if !sess.closed {
		a.endAISessionLocked(sess, why)
	}
}

// aiSweep keeps the journal small. A conversation a turn of this
// process is running is never touched.
func (a *API) aiSweep(ctx context.Context, now time.Time) {
	if a.Store == nil {
		return
	}
	if err := a.aiRecoverOnce(ctx); err != nil {
		if ctx.Err() == nil {
			a.Log(logger.Warn, "assistant: conversations cut off by the last stop could not be settled yet: %v", err)
		}
		return
	}
	list, err := a.Store.AIConversations.List(ctx)
	if err != nil {
		if ctx.Err() == nil {
			a.Log(logger.Warn, "assistant: the stored conversations could not be read: %v", err)
		}
		return
	}
	h := a.aiHarness()
	for _, c := range list {
		if h.isLive(c.ID) {
			continue
		}
		quiet := now.Sub(c.UpdatedAt)
		switch {
		case aiKept(c.Kind):
			// Kept until the owner deletes it; the backstop is not for
			// it. One a turn left running is settled and stays; one
			// that is open with the provider and quiet is closed for
			// the provider; one that is closed is left alone.
			switch {
			case c.State == store.AIConvRunning:
				if quiet > aiStuckAfter {
					if err := a.aiSettleLeftover(ctx, c, aiCloseStuck); err != nil && ctx.Err() == nil {
						a.Log(logger.Warn, "assistant: a stuck conversation could not be settled (%s): %v", c.ID, err)
					}
				}
			case c.Live && quiet > aiSessionIdle:
				a.aiEndAnywhere(ctx, c, "idle")
			}
		case quiet > aiJournalBackstop:
			a.aiEndAnywhere(ctx, c, "abandoned")
		case c.Kind == store.AIConvVoice:
			// A spoken conversation lasts a few minutes and removes its
			// own row when it ends. One nothing in this process holds is
			// a leftover in any state; it is ended, never continued.
			if quiet > aiJournalSweep {
				a.aiEndStored(ctx, c, "abandoned")
			}
		case c.State == store.AIConvRunning:
			// Nothing in this process holds it: settled as after a
			// restart, without one.
			if quiet > aiStuckAfter {
				if err := a.aiSettleLeftover(ctx, c, aiCloseStuck); err != nil && ctx.Err() == nil {
					a.Log(logger.Warn, "assistant: a stuck conversation could not be settled (%s): %v", c.ID, err)
				}
			}
		case c.Kind == store.AIConvCaseChat:
			if quiet > aiSessionIdle {
				a.aiEndAnywhere(ctx, c, "idle")
			}
		case c.Kind == store.AIConvInvestigation:
			// An interrupted investigation belongs to auto
			// investigations until the backstop.
		default:
			// A guard turn, a helper or a job that is not running is
			// never continued. One sweep's time is left so that a row
			// just opened, whose turn is about to start, is not taken.
			if quiet > aiJournalSweep {
				a.aiEndStored(ctx, c, "abandoned")
			}
		}
	}
	// Questions about things that are gone, questions nobody answered
	// and requests nobody decided are closed (ai_inbox.go).
	a.inboxSweep(ctx, now)
}

// aiEndConnectionStored ends every stored conversation of a connection
// (all, when connectionID is empty) that no turn is running.
func (a *API) aiEndConnectionStored(ctx context.Context, connectionID string) {
	if a.Store == nil {
		return
	}
	list, err := a.Store.AIConversations.List(ctx)
	if err != nil {
		a.Log(logger.Warn, "assistant: the stored conversations could not be read: %v", err)
		return
	}
	h := a.aiHarness()
	for _, c := range list {
		if (connectionID != "" && c.ConnectionID != connectionID) || h.isLive(c.ID) {
			continue
		}
		a.aiEndStored(ctx, c, "connection_changed")
	}
}
