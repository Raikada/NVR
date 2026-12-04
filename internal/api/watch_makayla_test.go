package api //nolint:revive

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/ai"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/events"
	"github.com/bluenviron/mediamtx/internal/store"
)

// The owner's own example, end to end: "when Makayla comes home,
// welcome her, once a day, at the doorbell".
//
// Makayla is on file with one face, her truck is on file with its
// plate and belongs to her, and the instruction names her. The
// assistant's model, the camera, face recognition and the loudspeaker
// are fakes; the clock only moves when the test moves it, and nothing
// here sleeps.
func TestMakaylaIsWelcomedHomeOnceADay(t *testing.T) {
	env := newWatchEnv(t)
	a := env.api
	ctx := context.Background()
	door, drive := env.door, env.drive // "Gate" has the loudspeaker

	makayla := env.person(t, "Makayla", unit(1))
	truck := env.vehicle(t, "Makayla's truck", makayla.ID, "ABC 1234", true)
	welcome := env.instruction(t, "Welcome Makayla home", defs.AIRepeatDaily, []string{makayla.ID}, []string{door})

	// The model: asked about a vehicle it answers with the truck; given
	// an instruction's turn it speaks, then says it is done.
	env.model.vehicle = func(int, string) (ai.Turn, error) {
		return vehicleAnswer(vehicleReply{
			Vehicle: truck.ID, Confidence: "sure", Plate: "ABC 1234", PlateReadable: true, Description: "white pickup",
		})
	}
	speakThenDone := func(_, step int, _ []ai.ToolResult) ai.Turn {
		switch step {
		case 0:
			return ai.Turn{Stop: ai.StopToolUse, ToolCalls: []ai.ToolCall{
				{ID: "t1", Name: "speak", Input: toolInput(map[string]any{"camera": door, "text": "Welcome home, Makayla."})},
			}}
		case 1:
			return ai.Turn{Stop: ai.StopToolUse, ToolCalls: []ai.ToolCall{
				{ID: "t2", Name: "instruction_done", Input: toolInput(map[string]any{
					"id": "instruction:" + welcome.ID, "note": "Welcomed Makayla at the door.",
				})},
			}}
		}
		return ai.Turn{Text: "Makayla was at the door; I welcomed her home."}
	}
	env.model.set(speakThenDone)
	turns := func() int {
		_, n := env.model.counts()
		return n
	}
	spoken := func() int { return len(env.voice.heard()) }
	done := func() *store.AIInstruction { return env.instructionNow(t, welcome.ID) }

	// 1. Her truck pulls into the drive. The event carries the vehicle,
	// with a step and a picture. Nobody is greeted: a vehicle tells who
	// may have arrived, never who is standing there.
	arrival := env.event(t, drive, "vehicle")
	a.watchVehicle(ctx, arrival)
	got := env.stored(t, arrival.ID)
	require.NotNil(t, got.Recognised)
	require.Equal(t, defs.VehicleMatchSure, got.Recognised.Vehicle.Match)
	require.Equal(t, truck.ID, got.Recognised.Vehicle.ProfileID)
	require.Equal(t, makayla.ID, got.Recognised.Vehicle.OwnerID)
	require.Equal(t, "ABC1234", got.Recognised.Vehicle.Plate)
	require.Len(t, stepsBy(got, defs.EventByAssistant, defs.EventSaidVehicle), 1)
	require.NotNil(t, env.picture(t, arrival.ID, vehicleSnapshotKind))
	require.Zero(t, turns(), "a vehicle starts no turn for an instruction that names a person")
	require.Zero(t, spoken())
	require.Nil(t, done().LastDoneAt)

	// 2. A minute later she is at the door and the finder sees her
	// face. The same event carries the face; one turn runs; the model
	// speaks and says it is done.
	env.now.Advance(time.Minute)
	env.faces.finds(faceLike(0.82))
	first := env.event(t, door, "person")
	a.watchFaces(ctx, first)
	got = env.stored(t, first.ID)
	require.NotNil(t, got.Recognised)
	require.Len(t, got.Recognised.Faces, 1)
	require.Equal(t, defs.FaceMatchSure, got.Recognised.Faces[0].Match)
	require.Equal(t, makayla.ID, got.Recognised.Faces[0].ProfileID)
	require.InDelta(t, 0.82, got.Recognised.Faces[0].Similarity, 1e-9)
	faceSteps := stepsBy(got, defs.EventByFaceRecognition, defs.EventSaidFace)
	require.Len(t, faceSteps, 1)
	require.Equal(t, "Makayla (face match)", faceSteps[0].Text)
	require.NotNil(t, env.picture(t, first.ID, faceSnapshotKind))

	require.Equal(t, 1, turns())
	require.Equal(t, []string{"Welcome home, Makayla."}, env.voice.heard())
	pcm, _, _ := env.session.heard()
	require.NotEmpty(t, pcm, "the loudspeaker at the door was sent the sentence")
	in := done()
	require.NotNil(t, in.LastDoneAt)
	require.WithinDuration(t, time.Now(), *in.LastDoneAt, 13*time.Hour, "done today")
	require.Equal(t, first.ID, in.LastEventID)
	require.Equal(t, "Welcomed Makayla at the door.", in.LastNote)
	require.False(t, instructionDue(in, env.now.Now(), time.Local))

	// The turn was the instruction's own: the fixed prompt, the guard
	// tools with recall, remember and instruction_done, and a brief that
	// says what applies and why, with the event's picture.
	env.model.mu.Lock()
	cfg, brief, images := env.model.turnConfig[0], env.model.briefs[0], env.model.turnImages[0]
	env.model.mu.Unlock()
	require.Equal(t, aiInstructionPrompt, cfg.System)
	require.Equal(t, "claude-opus-5-5", cfg.Model)
	var names []string
	for _, d := range cfg.Tools {
		names = append(names, d.Name)
	}
	require.Equal(t, []string{
		"look_live", "move_camera", "sound_siren", "set_light", "speak", "talk_with", "raise_alert", "recall", "remember", "instruction_done",
	}, names)
	require.Equal(t, 1, images, "the event's face picture")
	require.Contains(t, brief, "[instruction:"+welcome.ID+"]")
	require.Contains(t, brief, `"Welcome Makayla home"`)
	require.Contains(t, brief, "The recorder recognised Makayla by face (a sure match).")
	require.Contains(t, brief, `Camera: "Gate", camera id `+door)
	require.Contains(t, brief, "event id "+first.ID)
	require.Contains(t, brief, "Recognised: Makayla, by face.")
	require.Contains(t, brief, "Standing instruction that applies now:")
	require.Contains(t, brief, "- [person:"+makayla.ID+"] Makayla:")

	// It is in the audit log: done, by the assistant, for this event.
	doneAudit := taskAudit(t, first.ID)[auditActionMemoryInstructionDone]
	require.NotEmpty(t, doneAudit)
	for _, e := range doneAudit {
		require.Equal(t, defs.AuditActorKindAI, e.ActorKind)
		require.Equal(t, "instruction:claude-opus-5-5", e.ActorID)
		require.Equal(t, first.ID, e.Attributes["event_id"])
	}
	spoke := oneAudit(t, first.ID, auditActionAICameraSpoke)
	require.Equal(t, "instruction:claude-opus-5-5", spoke.ActorID)
	// The job's conversation is not kept.
	convs, err := a.Store.AIConversations.List(ctx)
	require.NoError(t, err)
	require.Empty(t, convs)

	// 3. She comes to the door again an hour later, the same day. She is
	// recognised, and nothing more is said: once a day is kept by code.
	env.now.Advance(time.Hour)
	again := env.event(t, door, "person")
	require.NotEqual(t, first.ID, again.ID)
	a.watchFaces(ctx, again)
	require.Equal(t, defs.FaceMatchSure, env.stored(t, again.ID).Recognised.Faces[0].Match)
	require.Equal(t, 1, turns(), "no second turn the same day")
	require.Equal(t, 1, spoken())

	// 4. The next day she is welcomed again.
	env.now.Advance(24 * time.Hour)
	nextDay := env.event(t, door, "person")
	a.watchFaces(ctx, nextDay)
	require.Equal(t, 2, turns())
	require.Equal(t, 2, spoken())
	require.Equal(t, nextDay.ID, done().LastEventID)

	// 5. A day later the finder is not sure: a face that may be hers.
	// On its own that is not enough.
	env.now.Advance(24 * time.Hour)
	env.faces.finds(faceLike(0.40))
	maybe := env.event(t, door, "person")
	a.watchFaces(ctx, maybe)
	got = env.stored(t, maybe.ID)
	require.Equal(t, defs.FaceMatchPossible, got.Recognised.Faces[0].Match)
	require.Equal(t, "Possibly Makayla", stepsBy(got, defs.EventByFaceRecognition, defs.EventSaidFace)[0].Text)
	require.Equal(t, 2, turns(), "a possible face alone starts no turn; her truck was last seen days ago")
	require.True(t, instructionDue(done(), env.now.Now(), time.Local), "it was due: only the face held it back")

	// With her truck recognised in the drive a moment before, the same
	// uncertain face is enough.
	env.now.Advance(11 * time.Minute)
	a.watchVehicle(ctx, env.event(t, drive, "vehicle"))
	require.Equal(t, 2, turns())
	env.now.Advance(time.Minute)
	env.faces.finds(faceLike(0.40))
	maybeAfterTruck := env.event(t, door, "person")
	require.NotEqual(t, maybe.ID, maybeAfterTruck.ID)
	a.watchFaces(ctx, maybeAfterTruck)
	require.Equal(t, 3, turns())
	require.Equal(t, 3, spoken())
	require.Contains(t, env.model.brief(2), "a face that may be Makayla")
	require.Contains(t, env.model.brief(2), "a vehicle of theirs was recognised in the last 15 minutes")
	require.Equal(t, maybeAfterTruck.ID, done().LastEventID)

	// 6. The next day the truck is recognised at the door camera itself
	// and no face is seen. A vehicle alone never greets: not with the
	// instruction as it is, and not when it lists the truck beside her.
	env.now.Advance(24 * time.Hour)
	require.True(t, instructionDue(done(), env.now.Now(), time.Local))
	atDoor := env.event(t, door, "vehicle")
	a.watchVehicle(ctx, atDoor)
	require.Equal(t, truck.ID, env.stored(t, atDoor.ID).Recognised.Vehicle.ProfileID)
	require.Equal(t, 3, turns(), "the truck at the door starts no turn")

	both := done()
	both.ProfileIDs = []string{makayla.ID, truck.ID}
	require.NoError(t, a.Store.AIInstructions.Update(ctx, both))
	env.now.Advance(11 * time.Minute)
	atDoorAgain := env.event(t, door, "vehicle")
	require.NotEqual(t, atDoor.ID, atDoorAgain.ID)
	a.watchVehicle(ctx, atDoorAgain)
	require.Equal(t, truck.ID, env.stored(t, atDoorAgain.ID).Recognised.Vehicle.ProfileID)
	require.Equal(t, 3, turns(), "nor when the instruction lists the truck beside Makayla")
	require.Equal(t, 3, spoken())
	// The truck having just been seen does not stand in for a face
	// either, when the event is one a face could be on.
	env.faces.finds(nil)
	env.now.Advance(time.Minute)
	a.watchFaces(ctx, env.event(t, door, "doorbell"))
	require.Equal(t, 3, turns())

	// 7. Two events arrive at the same moment, both with her face. One
	// turn runs: the second finds the instruction already done.
	env.faces.finds(faceLike(0.9))
	env.now.Advance(time.Minute)
	pair := []events.Event{env.event(t, door, "doorbell"), env.event(t, door, "doorbell")}
	require.NotEqual(t, pair[0].ID, pair[1].ID)
	var wg sync.WaitGroup
	for _, ev := range pair {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a.watchFaces(ctx, ev)
		}()
	}
	wg.Wait()
	for _, ev := range pair {
		require.Equal(t, defs.FaceMatchSure, env.stored(t, ev.ID).Recognised.Faces[0].Match)
	}
	require.Equal(t, 4, turns(), "two events together make one turn")
	require.Equal(t, 4, spoken())

	// 8. The next day the turn only looks and ends. The instruction is
	// not done, and it rests for five minutes: nothing runs for an event
	// in that time. After it, a new event gets a turn.
	env.now.Advance(24 * time.Hour)
	env.model.set(func(_, step int, _ []ai.ToolResult) ai.Turn {
		if step == 0 {
			return ai.Turn{Stop: ai.StopToolUse, ToolCalls: []ai.ToolCall{
				{ID: "t1", Name: "look_live", Input: toolInput(map[string]any{"camera": door})},
			}}
		}
		return ai.Turn{Text: "Nobody is at the door any more, so I said nothing."}
	})
	before := done()
	a.watchFaces(ctx, env.event(t, door, "doorbell"))
	require.Equal(t, 5, turns())
	require.Equal(t, 4, spoken(), "it only looked")
	after := done()
	require.Equal(t, before.LastDoneAt, after.LastDoneAt, "a turn that did nothing leaves the instruction not done")
	require.Equal(t, before.LastEventID, after.LastEventID)
	require.True(t, instructionDue(after, env.now.Now(), time.Local))

	env.model.set(speakThenDone)
	env.now.Advance(2 * time.Minute)
	a.watchFaces(ctx, env.event(t, door, "doorbell"))
	env.now.Advance(instructionCooldown - 2*time.Minute - time.Second)
	a.watchFaces(ctx, env.event(t, door, "doorbell"))
	require.Equal(t, 5, turns(), "nothing for the five minutes after a turn")
	require.Equal(t, 4, spoken())

	env.now.Advance(time.Second)
	last := env.event(t, door, "doorbell")
	a.watchFaces(ctx, last)
	require.Equal(t, 6, turns(), "after the rest, a new event gets its turn")
	require.Equal(t, 5, spoken())
	require.Equal(t, last.ID, done().LastEventID)

	// Through all of it the provider was only asked about vehicles and
	// given turns: face recognition never left the recorder.
	looks, _ := env.model.counts()
	require.Equal(t, 4, looks)
}

// set changes the script of an instruction's turn.
func (m *watchModel) set(turn func(n, step int, results []ai.ToolResult) ai.Turn) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.turn = turn
}

// An instruction that names nobody is looked at when an event comes
// in, and a camera without the ability leaves it not done.
func TestStandingInstructionWithoutProfiles(t *testing.T) {
	env := newWatchEnv(t)
	a := env.api
	ctx := context.Background()
	light := env.instruction(t, "Switch the light on when someone rings", defs.AIRepeatEachTime, nil, []string{env.door})
	elsewhere := env.instruction(t, "Say hello", defs.AIRepeatEachTime, nil, []string{env.drive})
	env.model.set(func(n, step int, _ []ai.ToolResult) ai.Turn {
		if step == 0 {
			camera := env.door
			if n == 1 {
				// The shed camera has no light.
				camera = env.drive
			}
			return ai.Turn{Stop: ai.StopToolUse, ToolCalls: []ai.ToolCall{
				{ID: "t1", Name: "set_light", Input: toolInput(map[string]any{"camera": camera, "on": true, "seconds": 30})},
			}}
		}
		return ai.Turn{Text: "Done."}
	})

	ring := env.event(t, env.door, "doorbell")
	a.watchInstructions(ctx, &ring, false)
	_, turns := env.model.counts()
	require.Equal(t, 1, turns, "only the instruction of this camera")
	in := env.instructionNow(t, light.ID)
	require.NotNil(t, in.LastDoneAt, "done the moment the light was switched on, without instruction_done")
	require.Equal(t, env.now.Now().UTC(), in.LastDoneAt.UTC())
	require.Equal(t, ring.ID, in.LastEventID)
	require.Contains(t, in.LastNote, "light")
	require.Nil(t, env.instructionNow(t, elsewhere.ID).LastDoneAt)
	require.Contains(t, env.model.brief(0), "It applies to every event at this camera")
	require.Contains(t, env.model.brief(0), "No picture of the event is attached.")

	// After a recognition only the instructions that name someone are
	// looked at, so this one does not run a second time for the event.
	a.watchInstructions(ctx, &ring, true)
	a.watchInstructions(ctx, &ring, false)
	_, turns = env.model.counts()
	require.Equal(t, 1, turns, "one turn per instruction for an event")

	// A camera that cannot do it: the tool says so, and the instruction
	// is not done.
	env.now.Advance(time.Hour)
	car := env.event(t, env.drive, "line_cross")
	a.watchInstructions(ctx, &car, false)
	_, turns = env.model.counts()
	require.Equal(t, 2, turns)
	require.Nil(t, env.instructionNow(t, elsewhere.ID).LastDoneAt)

	// Nothing runs while the assistant is off.
	off := false
	_, _, err := a.Extensions.Update(ctx, aiExtensionID, defs.ExtensionUpdate{Enabled: &off})
	require.NoError(t, err)
	env.now.Advance(time.Hour)
	late := env.event(t, env.door, "doorbell")
	a.watchInstructions(ctx, &late, false)
	_, turns = env.model.counts()
	require.Equal(t, 2, turns)
}

// An event gets at most three turns, the oldest instructions first.
func TestStandingInstructionsAreLimitedPerEvent(t *testing.T) {
	env := newWatchEnv(t)
	ctx := context.Background()
	var ids []string
	for _, text := range []string{"First", "Second", "Third", "Fourth"} {
		in := &store.AIInstruction{Text: text, Repeat: defs.AIRepeatEachTime, CreatedAt: env.now.Advance(time.Second)}
		require.NoError(t, env.api.Store.AIInstructions.Insert(ctx, in))
		ids = append(ids, in.ID)
	}
	ev := env.event(t, env.door, "doorbell")
	env.api.watchInstructions(ctx, &ev, false)
	_, turns := env.model.counts()
	require.Equal(t, instructionTurnsPerEvent, turns)
	for i := 0; i < instructionTurnsPerEvent; i++ {
		require.Contains(t, env.model.brief(i), "[instruction:"+ids[i]+"]")
	}
}

// Asking a camera where it can turn to moves nothing, so it does not
// make an instruction done; the move does.
func TestListingPresetsDoesNotMakeAnInstructionDone(t *testing.T) {
	env := newWatchEnv(t)
	ctx := context.Background()
	turn := env.instruction(t, "Turn the camera to the gate when someone rings", defs.AIRepeatDaily, nil, []string{env.door})
	move := false
	env.model.set(func(_, step int, _ []ai.ToolResult) ai.Turn {
		switch {
		case step == 0:
			return ai.Turn{Stop: ai.StopToolUse, ToolCalls: []ai.ToolCall{
				{ID: "t1", Name: "move_camera", Input: toolInput(map[string]any{"camera": env.door})},
			}}
		case step == 1 && move:
			return ai.Turn{Stop: ai.StopToolUse, ToolCalls: []ai.ToolCall{
				{ID: "t2", Name: "move_camera", Input: toolInput(map[string]any{"camera": env.door, "preset": "Gate"})},
			}}
		}
		return ai.Turn{Text: "Nobody is there."}
	})

	ring := env.event(t, env.door, "doorbell")
	env.api.watchInstructions(ctx, &ring, false)
	_, turns := env.model.counts()
	require.Equal(t, 1, turns)
	require.Nil(t, env.instructionNow(t, turn.ID).LastDoneAt, "the presets were only listed")

	move = true
	env.now.Advance(time.Hour)
	next := env.event(t, env.door, "doorbell")
	env.api.watchInstructions(ctx, &next, false)
	_, turns = env.model.counts()
	require.Equal(t, 2, turns, "it was still due")
	in := env.instructionNow(t, turn.ID)
	require.NotNil(t, in.LastDoneAt)
	require.Equal(t, next.ID, in.LastEventID)
	require.NotContains(t, in.LastNote, "Listed")
}
