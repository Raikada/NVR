// Tests of how conversations at the doorbell are wired into the rest of
// the recorder: a press reaches the conversation before the standing
// instructions, an instruction's turn leaves the speaking to it, news of
// a conversation starts nothing, a person who talks takes over, and the
// transcript is on the event. On the bench of voice_env_test.go.
package api //nolint:revive

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/ai"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/elevate"
	"github.com/bluenviron/mediamtx/internal/events"
	"github.com/bluenviron/mediamtx/internal/rbac"
	"github.com/bluenviron/mediamtx/internal/store"
)

// instructionAsks are the requests the provider got for the turns of
// standing instructions.
func (m *voiceModel) instructionAsks() []voiceAsk {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []voiceAsk
	for _, ask := range m.asks {
		if ask.cfg.System == aiInstructionPrompt {
			out = append(out, ask)
		}
	}
	return out
}

func toolDefNames(defs []ai.ToolDef) []string {
	out := []string{}
	for _, d := range defs {
		out = append(out, d.Name)
	}
	return out
}

// watched hands a bus message to watchEvent and waits for what it
// started.
func (e *voiceEnv) watched(ev events.Event, change events.Change) {
	ev.Change = change
	e.api.watchEvent(context.Background(), ev)
	e.api.watch().work.Wait()
}

// A doorbell press is offered to the conversation first, and the turn
// of a standing instruction that runs for the same press finds it going
// on: it has no tool that speaks, and it is told to leave the speaking
// to the conversation.
func TestADoorbellPressStartsTheConversationBeforeItsInstructions(t *testing.T) {
	env := newVoiceEnv(t)
	a := env.api
	in := env.instruction(t, "When the bell rings, switch the light on and say welcome.", defs.AIRepeatEachTime, nil, []string{env.door})

	press := env.press(t, env.door)
	env.watched(press, events.Created)

	require.True(t, a.voiceOnEvent(press.ID), "the press started no conversation")
	env.listening(t, env.door)
	asks := env.talk.instructionAsks()
	require.Len(t, asks, 1, "the instruction still gets its turn: a light is not delayed by the talking")
	require.Equal(t, []string{
		"look_live", "move_camera", "sound_siren", "set_light", "raise_alert", "recall", "remember", "instruction_done",
	}, toolDefNames(asks[0].cfg.Tools), "no speak and no talk_with while the conversation speaks")
	require.Contains(t, asks[0].text, "[instruction:"+in.ID+"]")
	require.Contains(t, asks[0].text, "A spoken conversation with the visitor is going on at this camera, and it was given this instruction too. "+
		"Whatever the instruction asks to be said, the conversation says. "+
		"Do only the parts that need something other than speaking, and call instruction_done only if you did such a part. "+
		"If there is no such part, do nothing.")
	// The instruction's own model is the chosen one; only the
	// conversation uses the quick one.
	require.Equal(t, "chosen-model", asks[0].cfg.Model)

	// Every line of the conversation comes back on the bus as news of
	// the event. It starts nothing: no second conversation, no turn, no
	// look for a face.
	env.watched(press, events.Talked)
	require.Len(t, env.talk.instructionAsks(), 1)
	require.Zero(t, env.faces.looked())
	require.Len(t, env.eventsOf(t, env.door), 1, "one press, one event")

	require.True(t, a.voiceEnd(env.door, defs.ConversationEndedStopped))
	env.over(t, env.door, press.ID)

	// The event being given a higher type is not a new press.
	env.watched(press, events.Upgraded)
	require.False(t, a.voiceLive(env.door))

	// Another press that joins the same event is one: it starts a
	// conversation again. The instructions run when they always did,
	// which is not for a repeat.
	env.watched(press, events.Repeated)
	require.True(t, a.voiceOnEvent(press.ID), "a second press on the same event started no conversation")
	require.Len(t, env.talk.instructionAsks(), 1)
	env.listening(t, env.door)
	require.True(t, a.voiceEnd(env.door, defs.ConversationEndedStopped))
	env.over(t, env.door, press.ID)

	// With no conversation going on, the turn is what it always was.
	env.stopRun()
	env.now.Advance(instructionCooldown + time.Minute)
	later := env.press(t, env.door)
	env.watched(later, events.Created)
	require.False(t, a.voiceOnEvent(later.ID), "nothing starts once the conversations' loop has stopped")
	asks = env.talk.instructionAsks()
	require.Len(t, asks, 2)
	require.Equal(t, []string{
		"look_live", "move_camera", "sound_siren", "set_light", "speak", "talk_with", "raise_alert", "recall", "remember", "instruction_done",
	}, toolDefNames(asks[1].cfg.Tools))
	require.NotContains(t, asks[1].text, "A spoken conversation")
	require.Nil(t, env.stored(t, later.ID).Conversation)
}

// The tools that speak are the only ones taken from an instruction's
// turn while a conversation is going on.
func TestWithoutSpeaking(t *testing.T) {
	all := instructionTools(func(string) {})
	var names []string
	for _, tool := range withoutSpeaking(all) {
		names = append(names, tool.def.Name)
	}
	require.Equal(t, []string{
		"look_live", "move_camera", "sound_siren", "set_light", "raise_alert", "recall", "remember", "instruction_done",
	}, names)
	require.Len(t, all, len(names)+2, "the list it was given is left as it was")
	// A conversation started by talk_with is something done at the
	// camera, as a sentence said with speak is.
	require.True(t, instructionActs["talk_with"])
	require.Contains(t, aiInstructionPrompt, "- talk_with: start a short spoken conversation with whoever is at a camera")
}

// News of a conversation is not a report of anything. Whatever the
// event is, it starts no look for a face, no look at a vehicle and no
// turn of a standing instruction, also when all of them would run for
// a new event of the kind.
func TestConversationNewsStartsNothingInWatch(t *testing.T) {
	env := newWatchEnv(t)
	a := env.api
	env.person(t, "Makayla", unit(1))
	env.vehicle(t, "Makayla's truck", "", "ABC1234", true)
	env.instruction(t, "Switch the light on.", defs.AIRepeatEachTime, nil, nil)
	env.faces.finds(faceLike(0.82))

	for _, typ := range []string{elevate.TypePerson, eventTypeDoorbell, elevate.TypeVehicle} {
		ev := env.event(t, env.door, typ)
		ev.Change = events.Talked
		a.watchEvent(context.Background(), ev)
		a.watch().work.Wait()
	}
	require.Zero(t, env.faces.looked(), "a look for a face")
	require.Zero(t, env.captured(env.door), "a picture was taken")
	looks, turns := env.model.counts()
	require.Zero(t, looks, "a look at a vehicle")
	require.Zero(t, turns, "a turn of a standing instruction")
	require.False(t, a.voiceLive(env.door))

	// The same events as new ones do start all of it: the check above
	// is not passing for want of anything to do.
	ev := env.event(t, env.door, elevate.TypePerson)
	ev.Change = events.Created
	a.watchEvent(context.Background(), ev)
	a.watch().work.Wait()
	require.Positive(t, env.faces.looked())
	_, turns = env.model.counts()
	require.Positive(t, turns)
}

// A person who starts talking through the camera takes over: the
// conversation ends as "operator", and the person's talk starts on the
// loudspeaker the conversation held.
func TestAPersonTalkingTakesOverFromTheConversation(t *testing.T) {
	env := newVoiceEnv(t)
	a := env.api
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set(rbac.ClaimsContextKey, rbac.Claims{UserID: "user-1", Username: "ethan", Role: rbac.RoleAdmin})
		setPrincipalOnContext(c, &Principal{Sub: "user-1", PrincipalKind: defs.AuditActorKindLocalUser})
	})
	a.registerV1Talk(r.Group("/v1"))
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)

	press := env.ring(t)
	env.listening(t, env.door)
	require.False(t, env.free(env.door), "the conversation holds the loudspeaker")

	ws, res, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+"/v1/cameras/"+env.door+"/talk/stream", nil)
	require.NoError(t, err, "the person was turned away")
	res.Body.Close()
	t.Cleanup(func() { ws.Close() })
	var hello struct {
		Type string `json:"type"`
	}
	require.NoError(t, ws.ReadJSON(&hello))
	require.Equal(t, "ready", hello.Type, "the person's talk did not start")

	require.False(t, a.voiceLive(env.door))
	conv := env.stored(t, press.ID).Conversation
	require.NotNil(t, conv)
	require.Equal(t, defs.ConversationEnded, conv.State)
	require.Equal(t, defs.ConversationEndedOperator, conv.Ended)
	require.False(t, env.free(env.door), "the person holds the loudspeaker now")
	ended := auditActions(t)[auditActionAIConversationEnded]
	require.Len(t, ended, 1)
	require.Empty(t, env.voiceRows(t), "the conversation's journal row is gone")

	// What the person says reaches the loudspeaker, and the talk leaves
	// its own event; the doorbell event keeps the transcript.
	before, _, _ := env.session.heard()
	frame := make([]byte, 320)
	for i := range frame {
		frame[i] = byte(i)
	}
	// One second of sound, 20 ms at a time.
	const sent = 16000
	for n := 0; n < sent; n += len(frame) {
		require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, frame))
	}
	require.NoError(t, ws.WriteControl(websocket.CloseMessage,
		websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second)))
	ws.Close()
	require.True(t, waitFor(func() bool { return len(env.talkEvents(t)) == 1 }), "the person's talk left no event")
	after, _, _ := env.session.heard()
	require.Len(t, after, len(before)+sent)
	require.Equal(t, "user", env.talkEvents(t)[0].Source)
	require.True(t, waitFor(func() bool { return env.free(env.door) }), "the loudspeaker was not given back")

	// With no conversation going on a talk starts as it always did.
	ws2, res2, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+"/v1/cameras/"+env.door+"/talk/stream", nil)
	require.NoError(t, err)
	res2.Body.Close()
	require.NoError(t, ws2.ReadJSON(&hello))
	require.Equal(t, "ready", hello.Type)
	ws2.Close()
	require.True(t, waitFor(func() bool { return env.free(env.door) }))
}

// An event that a conversation was held on carries it, on the list and
// by itself; an event nobody was spoken with says nothing about one.
// Each change of the conversation is sent on the stream as "talked".
func TestAConversationIsOnTheEventAndOnTheStream(t *testing.T) {
	_, hc, st, svc := startEventsAPI(t)
	ctx := context.Background()
	require.NoError(t, st.Cameras.Insert(ctx, &store.Camera{
		ID: "cam-door", Name: "door", SourceType: "rtsp", SourceURL: "rtsp://192.0.2.1/s",
	}))

	streamCtx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(streamCtx, http.MethodGet, "http://localhost:9997/v1/events/stream", nil)
	require.NoError(t, err)
	resp, err := hc.Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { resp.Body.Close() })
	require.Equal(t, http.StatusOK, resp.StatusCode)
	lines := make(chan string, 64)
	go func() {
		defer close(lines)
		br := bufio.NewReader(resp.Body)
		for {
			line, rerr := br.ReadString('\n')
			if rerr != nil {
				return
			}
			lines <- strings.TrimRight(line, "\n")
		}
	}()
	type message struct {
		ID           string
		TypeID       string
		Change       string
		Conversation *defs.EventConversation
	}
	// next is the stream's next message; comment lines are passed over.
	next := func() (message, string) {
		t.Helper()
		for {
			select {
			case line, ok := <-lines:
				require.True(t, ok, "the stream ended")
				if line == "" || strings.HasPrefix(line, ":") {
					continue
				}
				require.True(t, strings.HasPrefix(line, "data: "), "unexpected line on the stream: %q", line)
				var m message
				raw := strings.TrimPrefix(line, "data: ")
				require.NoError(t, json.Unmarshal([]byte(raw), &m))
				return m, raw
			case <-time.After(3 * time.Second):
				t.Fatal("no message from the stream")
			}
		}
	}
	// ": ok" is written once the handler has subscribed to the bus.
	for ready := false; !ready; {
		select {
		case line, ok := <-lines:
			require.True(t, ok, "the stream ended before it began")
			ready = line == ": ok"
		case <-time.After(3 * time.Second):
			t.Fatal("no ': ok' from the stream")
		}
	}

	t0 := time.Now().UTC().Truncate(time.Second)
	bell := &events.Event{CameraID: "cam-door", TypeID: "doorbell", Source: "onvif", OccurredAt: t0, ReceivedAt: t0, Severity: "info"}
	require.NoError(t, svc.Insert(ctx, bell))
	quiet := &events.Event{CameraID: "cam-door", TypeID: "tamper", Source: "onvif", OccurredAt: t0, ReceivedAt: t0, Severity: "info"}
	require.NoError(t, svc.Insert(ctx, quiet))
	require.NotEqual(t, bell.ID, quiet.ID)

	talking := defs.EventConversation{
		State: defs.ConversationActive, StartedBy: defs.ConversationByDoorbell, StartedAt: t0, Model: "claude-haiku-5-5",
		Lines: []defs.EventConversationLine{{At: t0, By: defs.ConversationLineAssistant, Text: "Hello. How can I help you?"}},
	}
	_, err = svc.Converse(ctx, bell.ID, talking)
	require.NoError(t, err)
	done := talking
	done.State, done.Ended = defs.ConversationEnded, defs.ConversationEndedGoodbye
	at := t0.Add(20 * time.Second)
	done.EndedAt = &at
	done.Lines = append(append([]defs.EventConversationLine{}, talking.Lines...),
		defs.EventConversationLine{At: t0.Add(5 * time.Second), By: defs.ConversationLineVisitor, Text: "I have a parcel for you"},
		defs.EventConversationLine{At: t0.Add(8 * time.Second), By: defs.ConversationLineToldOwner, Text: "A courier has a parcel."},
		defs.EventConversationLine{At: t0.Add(9 * time.Second), By: defs.ConversationLineAssistant, Text: "Please leave it by the door."},
	)
	_, err = svc.Converse(ctx, bell.ID, done)
	require.NoError(t, err)

	// The stream: the two new events, then each change of the
	// conversation, on the same event.
	first, _ := next()
	require.Equal(t, bell.ID, first.ID)
	require.Empty(t, first.Change)
	require.Nil(t, first.Conversation)
	second, _ := next()
	require.Equal(t, quiet.ID, second.ID)
	third, _ := next()
	require.Equal(t, "talked", third.Change)
	require.Equal(t, bell.ID, third.ID)
	require.Equal(t, "doorbell", third.TypeID)
	require.NotNil(t, third.Conversation)
	require.Equal(t, defs.ConversationActive, third.Conversation.State)
	require.Len(t, third.Conversation.Lines, 1)
	fourth, raw := next()
	require.Equal(t, "talked", fourth.Change)
	require.Equal(t, bell.ID, fourth.ID)
	require.Equal(t, defs.ConversationEnded, fourth.Conversation.State)
	require.Equal(t, defs.ConversationEndedGoodbye, fourth.Conversation.Ended)
	require.Len(t, fourth.Conversation.Lines, 4)
	require.Contains(t, raw, `"by":"told_owner"`)
	cancel()

	// The list.
	type wire struct {
		ID           string                  `json:"id"`
		TypeID       string                  `json:"type_id"`
		Steps        []defs.EventStep        `json:"steps"`
		Conversation *defs.EventConversation `json:"conversation"`
	}
	var list struct {
		Items []json.RawMessage `json:"items"`
	}
	getJSON(t, hc, "/v1/events", &list)
	require.Len(t, list.Items, 2)
	byID := map[string]wire{}
	rawByID := map[string]string{}
	for _, item := range list.Items {
		var w wire
		require.NoError(t, json.Unmarshal(item, &w))
		byID[w.ID], rawByID[w.ID] = w, string(item)
	}
	check := func(w wire) {
		t.Helper()
		require.Equal(t, "doorbell", w.TypeID, "a conversation does not change what the event is")
		c := w.Conversation
		require.NotNil(t, c, "the event carries no conversation")
		require.Equal(t, defs.ConversationEnded, c.State)
		require.Equal(t, defs.ConversationByDoorbell, c.StartedBy)
		require.Equal(t, defs.ConversationEndedGoodbye, c.Ended)
		require.Equal(t, "claude-haiku-5-5", c.Model)
		require.True(t, c.StartedAt.Equal(t0))
		require.NotNil(t, c.EndedAt)
		require.True(t, c.EndedAt.Equal(at))
		require.Equal(t, []string{
			"assistant: Hello. How can I help you?",
			"visitor: I have a parcel for you",
			"told_owner: A courier has a parcel.",
			"assistant: Please leave it by the door.",
		}, voiceLines(c))
		said := 0
		for _, s := range w.Steps {
			if s.Said == defs.EventSaidConversation {
				said++
				require.Equal(t, "Talked with the visitor for 20 s.", s.Text)
			}
		}
		require.Equal(t, 1, said, "one step of the trail for the conversation")
	}
	check(byID[bell.ID])
	require.Contains(t, rawByID[bell.ID], `"conversation":{"state":"ended","started_by":"doorbell"`)
	// Nothing about the provider or a key is on the wire.
	for _, word := range []string{"provider", "api_key", "connection"} {
		require.NotContains(t, rawByID[bell.ID], word)
	}
	// An event nobody was spoken with has no such field at all.
	require.NotEmpty(t, rawByID[quiet.ID])
	require.NotContains(t, rawByID[quiet.ID], "conversation")
	require.Nil(t, byID[quiet.ID].Conversation)

	// The event by itself carries the same.
	var single wire
	body := getJSON(t, hc, "/v1/events/"+bell.ID, &single)
	check(single)
	require.Contains(t, string(body), `"conversation":{`)
	var other wire
	body = getJSON(t, hc, "/v1/events/"+quiet.ID, &other)
	require.Nil(t, other.Conversation)
	require.NotContains(t, string(body), "conversation")
}
