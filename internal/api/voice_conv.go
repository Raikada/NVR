// Package api: one spoken conversation at a camera, from the greeting
// to its end.
//
// It is half-duplex: while the assistant thinks or speaks the
// microphone is ignored, and it is listened to again a moment after the
// loudspeaker stops. One turn runs at a time. Every way a conversation
// ends goes through finish, which frees the loudspeaker, also after a
// panic.
package api //nolint:revive

import (
	"context"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bluenviron/mediamtx/internal/ai"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/detect"
	"github.com/bluenviron/mediamtx/internal/events"
	"github.com/bluenviron/mediamtx/internal/logger"
	"github.com/bluenviron/mediamtx/internal/notifications"
	"github.com/bluenviron/mediamtx/internal/store"
	"github.com/bluenviron/mediamtx/internal/voice"
)

// voiceWriteTimeout bounds a write that must happen even though the
// conversation, or the recorder, is stopping.
const voiceWriteTimeout = 10 * time.Second

// voiceConv is one conversation.
type voiceConv struct {
	a *API
	// ctx ends when the conversation is asked to end or the recorder
	// stops; cancel ends it.
	ctx    context.Context
	cancel context.CancelFunc
	// done is closed when everything is over and the loudspeaker is free.
	done chan struct{}

	cameraID, cameraName string
	startedBy            string
	// opening is said first when the conversation was not started by a press.
	opening string
	// event is the doorbell event of the press; nil otherwise.
	event   *events.Event
	eventID string
	actor   voiceActor
	means   *voiceMeans

	mu sync.Mutex
	// conv is the transcript as it stands; prior is how many of its
	// lines are from an earlier conversation on the same event.
	conv  defs.EventConversation
	prior int
	// endWhy is why someone asked for the end; empty when nobody did.
	endWhy string
	// toldOwner counts the tell_owner calls.
	toldOwner int

	// What follows belongs to the conversation's own goroutine.

	hearing voice.Hearing
	sess    *aiSession
	// sessEnded: the session was ended inside a turn (a refusal).
	sessEnded bool
	// known: the person at the door was recognised by face, for sure.
	known bool
	// instructions are the standing instructions the brief listed.
	instructions map[string]bool
	// lead goes in front of the next message to the model: the brief of
	// a conversation that began with words of the recorder's own.
	lead         string
	visitorTurns int
	// synthFails counts sentences in a row that could not be made into speech.
	synthFails int
	// frames counts what the microphone sent since it was last listened to.
	frames atomic.Int64
	// lastFrame is when the microphone last sent something, on the
	// recorder's own running clock (nanoseconds since voiceEpoch).
	lastFrame atomic.Int64
}

// voiceEpoch is where lastFrame counts from. Times taken from it are
// not moved by a change of the wall clock.
var voiceEpoch = time.Now()

// voiceMicGone is how long a microphone may send nothing before its
// stream counts as ended. A camera sends sound many times a second,
// also when it is quiet at the door. Tests shorten it.
var voiceMicGone = 3 * time.Second

// micGone says whether the microphone stopped sending: nothing came
// since it was last listened to, or nothing for voiceMicGone.
func (c *voiceConv) micGone() bool {
	if c.frames.Load() == 0 {
		return true
	}
	return time.Since(voiceEpoch)-time.Duration(c.lastFrame.Load()) > voiceMicGone
}

// end asks the conversation to end for a reason. The first reason given
// is the one that is kept.
func (c *voiceConv) end(why string) {
	c.mu.Lock()
	if c.endWhy == "" {
		c.endWhy = why
	}
	c.mu.Unlock()
	c.cancel()
}

// stopped is why a conversation whose context ended is over: the reason
// someone gave, or the recorder going down.
func (c *voiceConv) stopped() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.endWhy != "" {
		return c.endWhy
	}
	return defs.ConversationEndedRestart
}

// snapshot is the conversation as it stands, safe to hand out.
func (c *voiceConv) snapshot() defs.EventConversation {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := c.conv
	out.Lines = append([]defs.EventConversationLine{}, c.conv.Lines...)
	if c.conv.EndedAt != nil {
		at := *c.conv.EndedAt
		out.EndedAt = &at
	}
	return out
}

// store writes the conversation onto its event.
func (c *voiceConv) store() {
	conv := c.snapshot()
	ctx, cancel := context.WithTimeout(context.Background(), voiceWriteTimeout)
	defer cancel()
	if _, err := c.a.EventsService.Converse(ctx, c.eventID, conv); err != nil {
		c.a.Log(logger.Warn, "conversation: what was said at camera %s could not be stored: %v", c.cameraID, err)
	}
}

// addLine adds one line to the transcript and stores it.
func (c *voiceConv) addLine(by, text string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	// The same caps as the stored copy, so that what the endpoint reads
	// from memory is what the event will say.
	text = strings.TrimSpace(cutRunes(text, defs.EventConversationMaxLineText))
	c.mu.Lock()
	c.conv.Lines = append(c.conv.Lines, defs.EventConversationLine{At: c.a.guard().clock().UTC(), By: by, Text: text})
	if over := len(c.conv.Lines) - defs.EventConversationMaxLines; over > 0 {
		c.conv.Lines = append([]defs.EventConversationLine{}, c.conv.Lines[over:]...)
		c.prior = max(c.prior-over, 0)
	}
	c.mu.Unlock()
	c.store()
}

// after is the recorder's way of waiting, which tests replace.
func (c *voiceConv) after(d time.Duration) <-chan time.Time {
	g := c.a.guard()
	g.mu.Lock()
	after := g.after
	g.mu.Unlock()
	return after(d)
}

// run is the conversation's goroutine.
func (c *voiceConv) run() {
	why := defs.ConversationEndedFailed
	defer func() {
		if r := recover(); r != nil {
			c.a.Log(logger.Error, "conversation: the one at camera %s broke off: %v", c.cameraID, r)
			why = defs.ConversationEndedFailed
		}
		c.finish(why)
	}()
	why = c.talk()
}

// finish ends the conversation, whatever state it is in: it closes the
// hearing and the microphone, frees the loudspeaker, writes the end
// onto the event, ends the journal's row and writes the audit entry.
func (c *voiceConv) finish(why string) {
	a := c.a
	c.cancel()
	if c.hearing != nil {
		c.hearing.Close()
	}
	c.means.mic.Close()
	a.talk.release(c.cameraID)

	now := a.guard().clock().UTC()
	c.mu.Lock()
	c.conv.State, c.conv.Ended, c.conv.EndedAt = defs.ConversationEnded, why, &now
	started := c.conv.StartedAt
	c.mu.Unlock()
	c.store()

	actorID := aiTaskVoice + ":" + c.means.settings.Model
	if c.sess != nil {
		actorID = c.sess.toolbox.actorID
		if !c.sessEnded {
			a.endAISession(c.sess, why)
		}
	}
	a.emitAudit(defs.AuditLogEntryInput{
		ActorKind:     defs.AuditActorKindAI,
		ActorID:       actorID,
		Action:        auditActionAIConversationEnded,
		Outcome:       defs.AuditOutcomeSuccess,
		ResourceKind:  "camera",
		ResourceID:    c.cameraID,
		CorrelationID: c.eventID,
		Attributes: map[string]string{
			"camera": c.cameraID, "event": c.eventID, "ended": why,
			"seconds":       strconv.Itoa(int(now.Sub(started).Round(time.Second) / time.Second)),
			"visitor_turns": strconv.Itoa(c.visitorTurns),
			"on_behalf_of":  autoOnBehalfOf,
		},
	})
	c.unregister()
}

// talk holds the conversation and returns why it ended.
func (c *voiceConv) talk() string {
	a, ctx := c.a, c.ctx
	failed := defs.ConversationEndedFailed
	maxLength := c.after(voiceMaxLength)

	// The hearing loads while the greeting is worked out. It starts muted.
	hearing, err := c.means.listener.Listen(ctx, c.means.mic.Format())
	if err != nil {
		// Ended before it began (End, or a person took over): that is why.
		if ctx.Err() != nil {
			return c.stopped()
		}
		a.Log(logger.Warn, "conversation: the hearing at camera %s could not start: %v", c.cameraID, err)
		return failed
	}
	c.hearing = hearing
	c.means.mic.Start(func(frame []byte, at time.Time) {
		c.lastFrame.Store(int64(time.Since(voiceEpoch)))
		c.frames.Add(1)
		_ = hearing.Write(frame, at)
	})

	// Who is at the door is decided once, before the greeting.
	ev := c.event
	if ev != nil {
		a.awaitRecognition(ctx, c.eventID, voiceRecogniseWait)
		if stored, gerr := a.EventsService.Get(ctx, c.eventID); gerr == nil && stored != nil {
			ev = stored
		}
		c.known = voiceKnown(ev)
	}
	if ctx.Err() != nil {
		return c.stopped()
	}
	var images [][]byte
	var press, live bool
	if ev != nil {
		images, press, live = c.pictures(ev)
	}
	brief := c.brief(ev, press, live)

	sess, err := a.openAISession(ctx, c.means.settings, autoOnBehalfOf, aiServiceRole, aiSessionSpec{
		system: aiVoicePrompt, tools: c.tools(),
		extraAudit:    map[string]string{"camera": c.cameraID, "event": c.eventID, "started_by": c.startedBy},
		task:          aiTaskVoice,
		correlationID: c.eventID,
		kind:          store.AIConvVoice,
		jobKey:        "voice:" + c.eventID,
		subjects:      c.cameraID + "," + c.eventID,
	})
	if err != nil {
		if ctx.Err() != nil {
			return c.stopped()
		}
		a.Log(logger.Warn, "conversation: the assistant could not be reached for camera %s: %v", c.cameraID, err)
		c.sorry()
		return failed
	}
	c.sess = sess

	if ev != nil {
		// A press: the model's first turn is the greeting.
		if why, over := c.turn(brief, images); over {
			return why
		}
	} else {
		// The opening is said as it was given; the model is told so with
		// the first thing it hears.
		if !c.say(c.opening) {
			if ctx.Err() != nil {
				return c.stopped()
			}
			return failed
		}
		c.lead = brief + "\n\n"
	}

	ready := false
	var silence <-chan time.Time
	arm := func(d time.Duration) {
		if ready {
			silence = c.after(d)
		}
	}
	if !c.listen() {
		return c.stopped()
	}
	for {
		select {
		case <-ctx.Done():
			return c.stopped()
		case <-maxLength:
			hearing.Mute(true)
			c.say(voiceGoodbye)
			if ctx.Err() != nil {
				return c.stopped()
			}
			return defs.ConversationEndedTime
		case <-silence:
			// Silence is only "nobody answered" while the recorder could
			// hear: a stream that stopped is a fault.
			if c.micGone() {
				a.Log(logger.Warn, "conversation: the microphone of camera %s stopped sending sound", c.cameraID)
				return failed
			}
			return defs.ConversationEndedSilence
		case h, ok := <-hearing.Heard():
			if !ok {
				if ctx.Err() != nil {
					return c.stopped()
				}
				a.Log(logger.Warn, "conversation: the hearing at camera %s ended", c.cameraID)
				return failed
			}
			switch h.Kind {
			case voice.HeardReady:
				ready = true
				arm(voiceSilenceEnds)
			case voice.HeardSpeechStart:
				// Someone is speaking: the silence clock waits for what
				// they said, but not for ever.
				arm(voiceSpeechHold)
			case voice.HeardFailed:
				a.Log(logger.Warn, "conversation: the hearing at camera %s failed: %s", c.cameraID, oneLine(h.Text))
				return failed
			case voice.HeardFinal:
				text := voiceHeardText(h.Text)
				if text == "" {
					arm(voiceSilenceEnds)
					continue
				}
				// One turn at a time: nothing is heard while it runs.
				hearing.Mute(true)
				c.addLine(defs.ConversationLineVisitor, text)
				c.visitorTurns++
				if c.visitorTurns > voiceMaxTurns {
					c.say(voiceGoodbye)
					if ctx.Err() != nil {
						return c.stopped()
					}
					return defs.ConversationEndedTime
				}
				if why, over := c.turn(voiceHeardMessage(text), nil); over {
					return why
				}
				if !c.listen() {
					return c.stopped()
				}
				arm(voiceSilenceEnds)
			}
		}
	}
}

// listen waits out the echo of the loudspeaker and then listens to the
// microphone again. false: the conversation was ended meanwhile.
func (c *voiceConv) listen() bool {
	select {
	case <-c.after(voiceEchoGuard):
	case <-c.ctx.Done():
		return false
	}
	c.frames.Store(0)
	c.hearing.Mute(false)
	return true
}

// voiceHeardText is what a visitor said, as it is kept and passed on:
// one line, cut to voiceHeardMaxChars.
func voiceHeardText(text string) string {
	return cutRunes(oneLine(text), voiceHeardMaxChars)
}

// voiceHeardMessage is the user message for something a visitor said.
// The words are data inside a fixed frame; a quotation mark in them
// cannot close the frame.
func voiceHeardMessage(text string) string {
	return `The visitor said: "` + strings.ReplaceAll(text, `"`, "'") + `"` +
		"\n(Heard through the microphone; words may be wrong.)"
}

// turn runs one model turn and says its reply while it arrives. over
// is true when the conversation ends with it; why then says how.
func (c *voiceConv) turn(question string, images [][]byte) (why string, over bool) {
	a, ctx := c.a, c.ctx
	c.hearing.Mute(true)
	reply := c.startReply(ctx)
	split := &voiceSplitter{emit: reply.say}
	lead := c.lead
	c.lead = ""

	// Whatever happens in the turn, the reply's goroutines are let go
	// and the session is not left locked.
	finished := false
	defer func() {
		if !finished {
			_, _, _ = reply.finish()
		}
	}()
	out := func() *aiTurnOutcome {
		c.sess.mu.Lock()
		defer c.sess.mu.Unlock()
		return a.runAITurnCore(ctx, aiTurn{
			sess: c.sess,
			call: &aiChatCall{userID: autoOnBehalfOf, role: aiServiceRole, settings: c.means.settings},
			lead: lead, question: question, images: images,
			timeout: voiceTurnTimeout, maxRounds: voiceMaxRounds, endNow: true,
			onEvent: func(e defs.AIChatEvent) {
				switch e.Type {
				case defs.AIChatEventText:
					split.write(e.Text)
				case defs.AIChatEventTool:
					// What was written before a tool call is a sentence of
					// its own.
					split.flush()
				}
			},
		}, nil)
	}()
	if out.sessionEnded {
		c.sessEnded = true
	}
	broke := out.err != nil || out.ended == ai.EndedRefused
	if !broke {
		split.flush()
	}
	finished = true
	said, played, sayErr := reply.finish()
	c.spoke(said, played, sayErr)

	switch {
	case ctx.Err() != nil:
		return c.stopped(), true
	case sayErr != nil:
		a.Log(logger.Warn, "conversation: speaking through camera %s failed: %v", c.cameraID, sayErr)
		return defs.ConversationEndedFailed, true
	case broke:
		reason := out.message
		if out.err != nil {
			reason = out.err.Error()
		}
		a.Log(logger.Warn, "conversation: the assistant's turn for camera %s did not finish: %s", c.cameraID, oneLine(reason))
		c.sorry()
		return defs.ConversationEndedFailed, true
	case split.ended:
		return defs.ConversationEndedGoodbye, true
	}
	return "", false
}

// say says one fixed sentence. false when nothing of it was said.
func (c *voiceConv) say(text string) bool {
	reply := c.startReply(c.ctx)
	reply.say(text)
	said, played, err := reply.finish()
	c.spoke(said, played, err)
	if err != nil && c.ctx.Err() == nil {
		c.a.Log(logger.Warn, "conversation: speaking through camera %s failed: %v", c.cameraID, err)
	}
	return len(said) > 0 && err == nil
}

// sorry is what happens when the provider fails or refuses: the visitor
// is told, and so is the owner, once, unless the conversation already
// told them something itself.
func (c *voiceConv) sorry() {
	a := c.a
	if c.hearing != nil {
		c.hearing.Mute(true)
	}
	if c.ctx.Err() == nil {
		c.say(voiceSorry)
	}
	c.mu.Lock()
	told := c.toldOwner > 0
	c.mu.Unlock()
	if told || a.NotifDispatcher == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), voiceWriteTimeout)
	defer cancel()
	_, _, err := a.NotifDispatcher.NotifyMessage(ctx, notifications.MessageNotice{
		Title:   "Visitor at " + c.cameraName,
		Summary: "The assistant could not finish talking with a visitor. What was said is on the event.",
		EventID: c.eventID,
	})
	if err != nil {
		a.Log(logger.Warn, "conversation: the owner could not be told about the one at camera %s: %v", c.cameraID, err)
	}
}

// spoke records one reply: a line of the transcript and an audit entry.
func (c *voiceConv) spoke(said []string, played time.Duration, sayErr error) {
	if len(said) == 0 {
		return
	}
	text := strings.Join(said, " ")
	c.addLine(defs.ConversationLineAssistant, text)
	detail := guardActionDetail{
		ActorID: aiTaskVoice + ":" + c.means.settings.Model, CorrelationID: c.eventID, OnBehalfOf: autoOnBehalfOf,
	}
	if c.sess != nil {
		detail = c.sess.toolbox.guardDetail()
	}
	outcome := defs.AuditOutcomeSuccess
	attrs := map[string]string{
		"text":         text,
		"chars":        strconv.Itoa(len([]rune(text))),
		"duration_ms":  strconv.FormatInt(played.Milliseconds(), 10),
		"via":          c.means.via,
		"voice":        c.means.speaker.Name(),
		"conversation": c.eventID,
	}
	if sayErr != nil {
		outcome = defs.AuditOutcomeFailure
		attrs["error"] = sayErr.Error()
	}
	c.a.guardAudit(detail, "", auditActionAICameraSpoke, c.cameraID, outcome, attrs)
}

// voiceKnown reports whether the event shows someone the recorder
// recognised by face for sure and has a name for. A possible match is
// not known.
func voiceKnown(ev *events.Event) bool {
	return len(voiceKnownFaces(ev)) > 0
}

func voiceKnownFaces(ev *events.Event) []defs.EventFace {
	if ev == nil || ev.Recognised == nil {
		return nil
	}
	var out []defs.EventFace
	for _, f := range ev.Recognised.Faces {
		if f.Match == defs.FaceMatchSure && oneLine(f.Name) != "" && f.ProfileID != "" {
			out = append(out, f)
		}
	}
	return out
}

// pictures are what the greeting is shown: the event's picture and the
// camera as it is now. Either may be missing.
func (c *voiceConv) pictures(ev *events.Event) (out [][]byte, press, live bool) {
	a := c.a
	box := &aiToolbox{
		api: a, actorID: aiTaskVoice + ":" + c.means.settings.Model, onBehalfOf: autoOnBehalfOf, correlationID: c.eventID,
	}
	if jpg := c.eventPicture(); jpg != nil {
		out, press = append(out, jpg), true
		box.observeFrames("ai_event_snapshot", c.cameraID, ev.OccurredAt, ev.OccurredAt, 1)
	}
	if raw, err := a.watchPicture(c.ctx, c.cameraID); err == nil {
		if jpg, serr := scaleDownJPEG(raw, aiFrameWidth); serr == nil {
			out = append(out, jpg)
			now := a.guard().clock()
			box.observeFrames("ai_live", c.cameraID, now, now, 1)
			live = true
		}
	}
	return out, press, live
}

// eventPicture reads the best picture kept of the event, scaled for the
// assistant; nil when there is none.
func (c *voiceConv) eventPicture() []byte {
	a := c.a
	rows, err := a.Store.EventSnapshots.ListByEvent(c.ctx, c.eventID)
	if err != nil {
		return nil
	}
	for _, kind := range []string{faceSnapshotKind, detect.SnapshotKindBest, "full", "thumb"} {
		for _, row := range rows {
			if row.Kind != kind {
				continue
			}
			data, rerr := os.ReadFile(row.Path)
			if rerr != nil {
				continue
			}
			if out, serr := scaleDownJPEG(data, aiFrameWidth); serr == nil {
				return out
			}
		}
	}
	return nil
}
