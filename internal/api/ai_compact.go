// Package api: shortening a conversation that has grown too long.
//
// A conversation is shortened by replacing its older part with one
// block: the first message as it was sent, what the person said later,
// what the assistant did and where it looked (all taken from the
// journal by code), and notes on the rest written by the model. The
// newest exchanges are kept word for word. Pictures are never part of
// it: they are not stored and never sent to the call that writes the
// notes.
//
// It happens at the start of a turn once the conversation has passed
// ai.CompactAtTokens. In the middle of a turn it happens only when it
// must: the provider refused the request, the pictures held would make
// the next request too large, or the size passed a limit this model
// has refused at before.
package api //nolint:revive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bluenviron/mediamtx/internal/ai"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/logger"
	"github.com/bluenviron/mediamtx/internal/store"
)

// auditActionAISessionCompacted: older parts of a conversation were
// replaced by a block.
const auditActionAISessionCompacted = "ai.session.compacted"

// errAINothingToCompact: there is nothing before the part that must be
// kept word for word.
var errAINothingToCompact = errors.New("nothing to compact")

const (
	// aiMaxCompactionsPerTurn is how often one turn may have its
	// conversation shortened. A turn that needs more is not getting
	// anywhere.
	aiMaxCompactionsPerTurn = 8
	// aiCompactedMessage is what the person is told.
	aiCompactedMessage = "Older parts of this conversation were summarised to save space."
	// aiSummaryAttempts is how often the notes are asked for before the
	// block is made without them.
	aiSummaryAttempts = 2
	// aiSummaryHalvings is how often one attempt gives the summariser
	// half as much when the model says the record is too long for it.
	aiSummaryHalvings = 3
)

// Why a conversation is shortened, as the audit entry says it.
const (
	aiCompactSize     = "size"
	aiCompactPictures = "pictures"
	aiCompactTooLong  = "too_long"
)

// aiPicturesLeftOut is added to a tool result whose pictures are left
// out because the request does not fit the model with them.
func aiPicturesLeftOut(n int) string {
	return "\n[" + strconv.Itoa(n) + " pictures were left out: with them this does not fit the model. Ask for fewer frames at a time.]"
}

// aiCompactedEvent is the event that says older parts were summarised.
func aiCompactedEvent() defs.AIChatEvent {
	return defs.AIChatEvent{Type: defs.AIChatEventCompacted, Message: aiCompactedMessage}
}

func aiUsageIsZero(u ai.Usage) bool {
	return u.InputTokens == 0 && u.OutputTokens == 0 && u.CacheReadTokens == 0 && u.CacheWriteTokens == 0
}

func aiPictureBytes(images [][]byte) int64 {
	var n int64
	for _, img := range images {
		n += int64(len(img))
	}
	return n
}

func aiResultPictureBytes(results []ai.ToolResult) int64 {
	var n int64
	for i := range results {
		n += aiPictureBytes(results[i].Images)
	}
	return n
}

// aiContextSize is how full the model's context is, in tokens: what
// the newest reply consumed plus the results about to be sent. When
// the provider reported no usage it is an estimate of the stored
// history. It is 0 when even that cannot be read.
func (a *API) aiContextSize(sess *aiSession, last ai.Usage, pending []ai.ToolResult) int64 {
	if !aiUsageIsZero(last) {
		return last.InputTokens + last.CacheReadTokens + last.CacheWriteTokens + last.OutputTokens +
			ai.EstimateResults(pending)
	}
	ctx, cancel := aiJournalCtx(context.Background())
	defer cancel()
	c, err := a.Store.AIConversations.Get(ctx, sess.id)
	if err != nil {
		return 0
	}
	// The pending results are in the journal already; they are counted
	// once, with their pictures.
	h, err := a.aiHistory(ctx, c, len(pending) > 0)
	if err != nil {
		return 0
	}
	return ai.EstimateTokens(h) + ai.EstimateResults(pending)
}

// aiFixedSize estimates, in tokens, what every request of the
// conversation carries besides its messages: the system prompt and the
// tool list.
func aiFixedSize(sess *aiSession) int64 {
	chars := len(sess.system)
	if sess.toolbox != nil {
		for _, def := range aiToolDefsOf(sess.toolbox.toolList(), sess.toolbox.role) {
			chars += len(def.Name) + len(def.Description)
			if b, err := json.Marshal(def.Properties); err == nil {
				chars += len(b)
			}
		}
	}
	return int64(chars / 4)
}

// aiContextLimit is the size from which a conversation is shortened at
// the start of a turn: ai.CompactAtTokens, or less when this model has
// refused a conversation as too long before.
func (a *API) aiContextLimit(sess *aiSession) int64 {
	limit := int64(ai.CompactAtTokens)
	if learned := a.aiHarness().learnedLimit(sess.connectionID, sess.model); learned > 0 && learned < limit {
		limit = learned
	}
	return limit
}

// aiCompactAtStart says whether the conversation is shortened before
// the turn that is starting, and why; "" when it is not. question is
// the message as it will be sent. This is the normal moment: nothing
// is in flight.
func (a *API) aiCompactAtStart(sess *aiSession, question string) string {
	// The pictures the model's own memory holds only count while that
	// memory is alive: a rebuilt one holds none of them.
	if sess.conv != nil && sess.picBytes >= ai.CompactAtPictureBytes {
		return aiCompactPictures
	}
	if a.aiContextSize(sess, sess.lastUsage, nil)+int64(len(question)/4) >= a.aiContextLimit(sess) {
		return aiCompactSize
	}
	return ""
}

// aiUnit is one unit of a conversation for compaction: a user message,
// or a reply with the calls it asked for and their results. A call and
// its result are always in the same unit, so they are summarised
// together or kept together.
type aiUnit struct {
	msg   *store.AIMessage
	calls []*store.AIToolCall
}

// size estimates the unit in tokens, as ai.EstimateTokens would.
func (u *aiUnit) size() int64 {
	chars := len(u.msg.Lead) + len(u.msg.Text) + len(u.msg.Replay)
	for _, c := range u.calls {
		chars += len(c.Name) + len(c.InputJSON) + len(c.ResultText)
	}
	return int64(chars / 4)
}

// span is the unit as the summariser and the kept lists read it.
func (u *aiUnit) span() ai.SpanMessage {
	m := ai.SpanMessage{
		Role: ai.Role(u.msg.Role), Lead: u.msg.Lead, Text: u.msg.Text,
		Pictures: u.msg.Pictures, At: u.msg.CreatedAt,
	}
	for _, c := range u.calls {
		outcome := c.Outcome
		if c.State != store.AICallFinished {
			outcome = store.AICallUnknown
		}
		at := c.FinishedAt
		if at.IsZero() {
			at = c.StartedAt
		}
		if at.IsZero() {
			at = u.msg.CreatedAt
		}
		m.Calls = append(m.Calls, ai.SpanCall{
			Name: c.Name, Input: c.InputJSON, Result: c.ResultText, Summary: c.Summary,
			Outcome: outcome, Pictures: c.Pictures, Acts: c.Acts, At: at,
		})
	}
	return m
}

// aiCompact replaces the span by the block and rebuilds the session's
// conversation. why is size, pictures or too_long. tail false keeps no
// tail: everything before the open part is replaced.
//
// The open part is the newest unit: the message just added, or the
// reply whose results are about to be sent (openRound). The tail is
// the units before it that fit the tail budget. The span is the rest;
// when it is empty the error is errAINothingToCompact and nothing was
// changed.
func (a *API) aiCompact(ctx context.Context, sess *aiSession, why string, openRound, tail bool) (ai.Conversation, error) {
	convs := a.Store.AIConversations
	c, err := convs.Get(ctx, sess.id)
	if err != nil {
		return nil, err
	}
	msgs, err := convs.Messages(ctx, c.ID, c.CompactedSeq)
	if err != nil {
		return nil, err
	}
	calls, err := convs.Calls(ctx, c.ID, c.CompactedSeq)
	if err != nil {
		return nil, err
	}
	bySeq := map[int][]*store.AIToolCall{}
	for _, call := range calls {
		bySeq[call.Seq] = append(bySeq[call.Seq], call)
	}
	units := make([]aiUnit, 0, len(msgs))
	for _, m := range msgs {
		units = append(units, aiUnit{msg: m, calls: bySeq[m.Seq]})
	}
	if len(units) < 2 {
		return nil, errAINothingToCompact
	}
	// The newest unit is the open part and is never in the span.
	before := units[:len(units)-1]
	start := len(before)
	if tail {
		sizes := make([]int64, len(before))
		for i := range before {
			sizes[i] = before[i].size()
		}
		budget := a.aiContextLimit(sess) / ai.TailShare
		if budget > ai.TailMaxTokens {
			budget = ai.TailMaxTokens
		}
		start = ai.TailStart(sizes, budget)
	}
	if start == 0 {
		return nil, errAINothingToCompact
	}
	span := make([]ai.SpanMessage, 0, start)
	for i := range before[:start] {
		span = append(span, before[i].span())
	}
	lastSeq := before[start-1].msg.Seq

	var kept ai.Kept
	if c.KeptJSON != "" {
		if err := json.Unmarshal([]byte(c.KeptJSON), &kept); err != nil {
			// What was kept before cannot be read; the block is made
			// from the span alone.
			a.Log(logger.Warn, "assistant: what a conversation kept could not be read (%s): %v", c.ID, err)
			kept = ai.Kept{}
		}
	}
	earlier := kept.Notes
	kept.Add(span, time.Local)

	// The notes. Without them the block still carries what code keeps.
	notes := ""
	for attempt := 0; attempt < aiSummaryAttempts && notes == "" && ctx.Err() == nil; attempt++ {
		text, serr := a.aiSummarise(ctx, sess, earlier, span)
		if serr != nil {
			a.Log(logger.Warn, "assistant: notes on a long conversation could not be written (%s): %v", c.ID, serr)
			continue
		}
		notes = text
	}
	if err := ctx.Err(); err != nil {
		// The turn was stopped: the journal is left as it is.
		return nil, err
	}
	if notes != "" {
		kept.Notes, kept.Trimmed = notes, false
	} else {
		kept.Trimmed = true
	}

	keptJSON, err := json.Marshal(kept)
	if err != nil {
		return nil, err
	}
	block := ai.Block(kept, ai.BlockOptions{
		// The message being answered now is inside the block when the
		// span, or an earlier one of this turn, took it.
		Answering: sess.turnSeq > 0 && sess.turnSeq <= lastSeq,
		Case:      sess.toolbox.caseID != "",
	})
	wctx, cancel := aiJournalCtx(ctx)
	err = convs.SetCompacted(wctx, c.ID, block, lastSeq, string(keptJSON))
	cancel()
	if err != nil {
		return nil, fmt.Errorf("the shortened conversation could not be recorded: %w", err)
	}
	a.auditAISession(auditActionAISessionCompacted, sess, map[string]string{
		"reason":        why,
		"messages":      strconv.Itoa(len(span)),
		"kept_messages": strconv.Itoa(len(units) - len(span)),
		"trimmed":       strconv.FormatBool(kept.Trimmed),
	})
	sess.compactions++
	// What the last reply consumed says nothing about the new, shorter
	// conversation.
	sess.lastUsage = ai.Usage{}
	sess.shortenedAt = sess.replySeq() + 1
	return a.aiRebuild(ctx, sess, openRound)
}

// aiSummarise makes one attempt at the notes that replace a span: a
// call with no tools, on the conversation's own connection, with its
// own model and its own effort, so it works wherever the conversation
// itself works. Pictures are never sent. When the model says the
// record is too long for it, the record is halved from its oldest end,
// up to aiSummaryHalvings times. What the call consumed is added to
// the conversation.
func (a *API) aiSummarise(ctx context.Context, sess *aiSession, notes string, span []ai.SpanMessage) (string, error) {
	conn, err := a.Store.AIConnections.Get(ctx, sess.connectionID)
	if err != nil {
		return "", err
	}
	provider, err := a.aiProviderFor(conn)
	if err != nil {
		return "", err
	}
	model, effort := aiModelFor(aiPurposeSummary, aiSettings{
		ConnectionID: sess.connectionID, Model: sess.model, Effort: sess.effort,
	})
	maxChars := ai.SummaryInputChars
	for halved := 0; ; halved++ {
		conv := provider.NewConversation(ai.ConversationConfig{
			Model: model, System: ai.SummarySystemPrompt, Effort: effort,
		})
		turn, err := conv.SendUser(ctx, ai.RenderSpan(notes, span, maxChars)+ai.SummaryTail, func(string) {})
		if errors.Is(err, ai.ErrContextTooLong) && halved < aiSummaryHalvings {
			maxChars /= 2
			continue
		}
		if err != nil {
			return "", err
		}
		sess.addUsage(turn.Usage)
		a.aiAddTokens(ctx, sess.id, turn.Usage)
		if turn.Stop == ai.StopRefusal {
			return "", errors.New("the provider declined to write the notes")
		}
		text := strings.TrimSpace(turn.Text)
		if err := ai.CheckSummary(text); err != nil {
			return "", err
		}
		if utf8.RuneCountInString(text) > ai.SummaryMaxChars {
			text = string([]rune(text)[:ai.SummaryMaxChars])
		}
		return text, nil
	}
}

// aiRefit is the ai.RunConfig.Refit of a session's turn. emit sends the
// compacted event.
//
// Before a tool round is answered it shortens the conversation only
// when the next request would otherwise be refused: the pictures held
// have reached ai.CompactAtPictureBytes, or the size has reached a
// limit this model refused at before. ai.CompactAtTokens alone never
// shortens a conversation in the middle of a turn: a tool round
// answered after a mid-round compaction goes back without the
// reasoning behind its calls, which the provider's guidance says to
// avoid; that is accepted only when the alternative is a refused
// request.
//
// After a refusal it does the next thing that can still help: shorten
// with a tail, shorten with no tail, leave the pictures out, and then
// nothing, so the turn fails and the conversation is kept.
func (a *API) aiRefit(sess *aiSession, emit func(defs.AIChatEvent)) func(context.Context, *ai.Pending) (ai.Conversation, error) {
	// Until another reply arrives after the conversation was shortened
	// in this turn (here or at the start of the turn), the usage the
	// run reports is of the conversation as it was before, so the size
	// is estimated instead.
	shortened := func() bool { return sess.shortenedAt == sess.replySeq()+1 }
	size := func(p *ai.Pending) int64 {
		last := p.LastUsage
		switch {
		case shortened():
			last = ai.Usage{}
		case aiUsageIsZero(last):
			// The first request of the turn: the last turn's reply says
			// how full the context was.
			last = sess.lastUsage
		}
		return a.aiContextSize(sess, last, p.Results)
	}
	// compact shortens the conversation; nil, nil when there is nothing
	// to shorten.
	compact := func(ctx context.Context, p *ai.Pending, why string, tail bool) (ai.Conversation, error) {
		open := len(p.Calls) > 0
		conv, err := a.aiCompact(ctx, sess, why, open, tail)
		if errors.Is(err, errAINothingToCompact) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		// The rebuilt conversation holds the turn's own pictures; the
		// open round's are sent with it.
		sess.picBytes += aiResultPictureBytes(p.Results)
		emit(aiCompactedEvent())
		return conv, nil
	}
	harness := a.aiHarness()

	return func(ctx context.Context, p *ai.Pending) (ai.Conversation, error) {
		if p.Refused == nil {
			sess.picBytes += aiResultPictureBytes(p.Results)
			why := ""
			if sess.picBytes >= ai.CompactAtPictureBytes {
				why = aiCompactPictures
			} else if learned := harness.learnedLimit(sess.connectionID, sess.model); learned > 0 && size(p) >= learned {
				why = aiCompactSize
			}
			if why == "" || sess.compactions >= aiMaxCompactionsPerTurn {
				return nil, nil
			}
			conv, err := compact(ctx, p, why, true)
			if conv != nil || err != nil || why != aiCompactPictures {
				return conv, err
			}
			// Nothing is old enough to be replaced by notes. The pictures
			// of earlier rounds are held only by the model's own memory,
			// though: one built again from the journal has none of them,
			// and each result says its pictures are not kept.
			earlier := sess.picBytes - aiPictureBytes(sess.turnImages) - aiResultPictureBytes(p.Results)
			if earlier <= 0 {
				return nil, nil
			}
			conv, err = a.aiRebuild(ctx, sess, len(p.Calls) > 0)
			if err != nil {
				return nil, err
			}
			sess.picBytes += aiResultPictureBytes(p.Results)
			return conv, nil
		}

		why := aiCompactPictures
		if errors.Is(p.Refused, ai.ErrContextTooLong) {
			why = aiCompactTooLong
			// Only a refusal for length teaches a limit: one for the
			// size of the request in bytes says nothing about tokens.
			// Right after the conversation was shortened, in this turn
			// or at its start, the size is a guess about a conversation
			// the provider never measured, and teaches nothing.
			if !shortened() {
				measured := !aiUsageIsZero(p.LastUsage) || !aiUsageIsZero(sess.lastUsage)
				if at := size(p); at > 0 {
					if !measured {
						// An estimate counts the stored messages only. The
						// request also carried the prompt and the tool
						// list; a limit learned without them would be far
						// too low for a provider that counts them.
						at += aiFixedSize(sess)
					}
					harness.learn(sess.connectionID, sess.model, at)
				}
			}
		}
		sess.refusals++
		if sess.compactions >= aiMaxCompactionsPerTurn {
			return nil, nil
		}
		// Each step falls to the next when it has nothing to do.
		if sess.refusals <= 1 {
			if conv, err := compact(ctx, p, why, true); conv != nil || err != nil {
				return conv, err
			}
		}
		if sess.refusals <= 2 {
			if conv, err := compact(ctx, p, why, false); conv != nil || err != nil {
				return conv, err
			}
		}
		if sess.refusals <= 3 {
			pictures := len(sess.turnImages)
			for i := range p.Results {
				pictures += len(p.Results[i].Images)
			}
			if pictures > 0 {
				for i := range p.Results {
					if n := len(p.Results[i].Images); n > 0 {
						p.Results[i].Images = nil
						p.Results[i].Text += aiPicturesLeftOut(n)
					}
				}
				// The rebuilt message then says by itself that its
				// pictures are not kept.
				sess.turnImages = nil
				return a.aiRebuild(ctx, sess, len(p.Calls) > 0)
			}
		}
		// Nothing is left to try: the turn fails with the provider's
		// refusal, and the conversation is kept.
		return nil, nil
	}
}
