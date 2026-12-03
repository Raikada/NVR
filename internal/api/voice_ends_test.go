package api

import (
	"context"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/events"
	"github.com/bluenviron/mediamtx/internal/store"
)

// Ended just after the start, before the hearing was begun: the reason
// given is the one recorded, not "failed".
func TestVoiceEndedBeforeTheHearingStarted(t *testing.T) {
	for _, why := range []string{defs.ConversationEndedStopped, defs.ConversationEndedOperator} {
		t.Run(why, func(t *testing.T) {
			env := newVoiceEnv(t)
			env.listener.before = func() { env.api.voiceAt(env.door).end(why) }
			ev := env.press(t, env.door)
			require.True(t, env.api.voiceDoorbell(context.Background(), &ev))
			conv := env.over(t, env.door, ev.ID)
			require.Equal(t, why, conv.Ended)
			require.Empty(t, conv.Lines)
			require.Zero(t, len(env.talk.seen()))
		})
	}
}

// A line longer than the event may keep is cut in memory as well, so
// the conversation read while it goes on is the one the event carries.
func TestVoiceLiveLinesAreCutAsTheStoredOnes(t *testing.T) {
	env := newVoiceEnv(t)
	ev := env.ring(t)
	env.listening(t, env.door)
	c := env.api.voiceAt(env.door)
	c.addLine(defs.ConversationLineAssistant, strings.Repeat("längere Wörter ", 80))
	live := c.snapshot()
	last := live.Lines[len(live.Lines)-1].Text
	require.LessOrEqual(t, utf8.RuneCountInString(last), defs.EventConversationMaxLineText)
	require.Greater(t, utf8.RuneCountInString(last), defs.EventConversationMaxLineText-20)
	stored := env.stored(t, ev.ID).Conversation
	require.NotNil(t, stored)
	require.Equal(t, voiceLines(&live), voiceLines(stored))

	// No more lines than the event keeps; the newest stay.
	for i := 0; i < defs.EventConversationMaxLines+5; i++ {
		c.addLine(defs.ConversationLineVisitor, "again")
	}
	c.addLine(defs.ConversationLineVisitor, "the last one")
	live = c.snapshot()
	require.Len(t, live.Lines, defs.EventConversationMaxLines)
	require.Equal(t, "the last one", live.Lines[len(live.Lines)-1].Text)
	require.Equal(t, voiceLines(&live), voiceLines(env.stored(t, ev.ID).Conversation))

	require.True(t, env.api.voiceEnd(env.door, defs.ConversationEndedStopped))
	env.over(t, env.door, ev.ID)
}

// A conversation the recorder opens leaves one `talk` event, and that
// event is never seen without its conversation.
func TestVoiceTalkEventIsBornWithItsConversation(t *testing.T) {
	env := newVoiceEnv(t)
	a := env.api
	ctx := context.Background()
	bus, unsub := a.EventsService.Subscribe()
	defer unsub()
	row, err := a.Store.Cameras.GetByID(ctx, env.door)
	require.NoError(t, err)
	c, no := a.voiceBegin(ctx, voiceStart{camera: row, startedBy: defs.ConversationByOperator, opening: "Hello."})
	require.Nil(t, no)

	var first events.Event
	select {
	case first = <-bus:
	case <-time.After(10 * time.Second):
		require.Fail(t, "the talk event was never published")
	}
	require.Equal(t, c.eventID, first.ID)
	require.Equal(t, events.Created, first.Change)
	require.NotNil(t, first.Conversation, "the talk event was published without its conversation")
	require.Equal(t, defs.ConversationActive, first.Conversation.State)

	env.listening(t, env.door)
	require.True(t, a.voiceEnd(env.door, defs.ConversationEndedStopped))
	env.over(t, env.door, c.eventID)
	require.Len(t, env.talkEvents(t), 1)
}

// A start that cannot write its conversation leaves no `talk` event.
func TestVoiceStartThatCannotBeRecordedLeavesNoEvent(t *testing.T) {
	env := newVoiceEnv(t)
	a := env.api
	ctx := context.Background()
	row, err := a.Store.Cameras.GetByID(ctx, env.door)
	require.NoError(t, err)
	// The start's time runs out once everything was checked and the
	// microphone is open.
	gone, cancel := context.WithCancel(ctx)
	old := openCameraMic
	openCameraMic = func(api *API, cam *store.Camera) (cameraMic, error) {
		mic, err := old(api, cam)
		cancel()
		return mic, err
	}
	defer func() { openCameraMic = old }()
	c, no := a.voiceBegin(gone, voiceStart{camera: row, startedBy: defs.ConversationByOperator, opening: "Hello."})
	require.Nil(t, c)
	require.NotNil(t, no)
	require.Equal(t, "The conversation could not be recorded, so it was not started.", no.sentence)
	require.Empty(t, env.talkEvents(t))
	require.False(t, a.voiceLive(env.door))
	require.True(t, env.free(env.door), "the loudspeaker is still taken")
}

// The camera's stream breaks off while the recorder listens: that is a
// fault, not a visitor who stopped answering.
func TestVoiceMicrophoneStopsMidConversation(t *testing.T) {
	old := voiceMicGone
	voiceMicGone = 40 * time.Millisecond
	defer func() { voiceMicGone = old }()

	env := newVoiceEnv(t)
	ev := env.ring(t)
	env.listening(t, env.door)
	env.mic(env.door).drop()
	time.Sleep(4 * voiceMicGone)
	env.elapse(voiceSilenceEnds)
	conv := env.over(t, env.door, ev.ID)
	require.Equal(t, defs.ConversationEndedFailed, conv.Ended)
}
