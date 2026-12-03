package api //nolint:revive

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/ai"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/events"
	"github.com/bluenviron/mediamtx/internal/store"
)

// What the code makes of the model's answer about a person. A look is
// never a sure match, only someone who was shown can be chosen, and a
// new profile needs someone worth keeping in a clear picture.
func TestPersonDecision(t *testing.T) {
	sam := &store.AIProfile{ID: "p-sam", Kind: defs.AIMemoryPerson, Name: "Sam", Trust: defs.AITrustConfirmed}
	courier := &store.AIProfile{ID: "p-courier", Kind: defs.AIMemoryPerson, Name: "Courier in a yellow van", Trust: defs.AITrustSuggested}
	shown := []*store.AIProfile{sam, courier}
	const model = "claude-opus-5-5"

	for _, c := range []struct {
		name  string
		reply personReply
		want  defs.EventPerson
		fresh *newProfile
		text  string
	}{
		{
			name:  "likely one of the owner's people",
			reply: personReply{Person: "p-sam", Confidence: "likely", Description: "tall, green jacket", Keep: true, Clear: true, Title: "ignored"},
			want: defs.EventPerson{
				Match: defs.PersonMatchLikely, How: defs.PersonHowLook, ProfileID: "p-sam", Name: "Sam",
				Trust: defs.AITrustConfirmed, Description: "tall, green jacket",
			},
			text: "Looks like Sam",
		},
		{
			name:  "likely one the assistant made, with the id as the memory shows it",
			reply: personReply{Person: "person:p-courier", Confidence: "likely", Description: "yellow vest"},
			want: defs.EventPerson{
				Match: defs.PersonMatchLikely, How: defs.PersonHowLook, ProfileID: "p-courier", Name: "Courier in a yellow van",
				Trust: defs.AITrustSuggested, Description: "yellow vest",
			},
			text: `Looks like "Courier in a yellow van" (a profile the assistant made)`,
		},
		{
			name:  "not sure writes it on the event and makes nothing",
			reply: personReply{Person: "p-sam", Confidence: "not_sure", Description: "dark coat", Keep: true, Clear: true, Title: "Man in a dark coat"},
			want: defs.EventPerson{
				Match: defs.PersonMatchUnsure, How: defs.PersonHowLook, ProfileID: "p-sam", Name: "Sam",
				Trust: defs.AITrustConfirmed, Description: "dark coat",
			},
			text: "May be Sam; not sure",
		},
		{
			name:  "the model cannot claim more than likely",
			reply: personReply{Person: "p-sam", Confidence: "sure", Description: "dark coat"},
			want:  defs.EventPerson{Match: defs.PersonMatchNone, Description: "dark coat"},
			text:  "Nobody on file: dark coat",
		},
		{
			name:  "someone who was not shown cannot be chosen",
			reply: personReply{Person: "p-other", Confidence: "likely", Description: "red cap"},
			want:  defs.EventPerson{Match: defs.PersonMatchNone, Description: "red cap"},
			text:  "Nobody on file: red cap",
		},
		{
			name:  "nobody shown, not worth keeping",
			reply: personReply{Confidence: "no", Description: "someone on the pavement", Clear: true, Title: "Passer-by"},
			want:  defs.EventPerson{Match: defs.PersonMatchNone, Description: "someone on the pavement"},
			text:  "Nobody on file: someone on the pavement",
		},
		{
			name:  "worth keeping but not clear",
			reply: personReply{Confidence: "no", Description: "a figure in the dark", Keep: true, Title: "Figure at night"},
			want:  defs.EventPerson{Match: defs.PersonMatchNone, Description: "a figure in the dark"},
			text:  "Nobody on file: a figure in the dark",
		},
		{
			name: "worth keeping and clear: a new profile",
			reply: personReply{
				Confidence: "no", Description: "tall, grey coat,\ncarries a ladder", Keep: true, Clear: true, Title: "  Person with\na ladder ",
			},
			want:  defs.EventPerson{Match: defs.PersonMatchNone, Description: "tall, grey coat, carries a ladder"},
			fresh: &newProfile{Kind: defs.AIMemoryPerson, Title: "Person with a ladder", Description: "tall, grey coat,\ncarries a ladder"},
			text:  "Nobody on file: tall, grey coat, carries a ladder",
		},
		{
			name:  "a new profile without a title leaves the title to the caller",
			reply: personReply{Confidence: "no", Keep: true, Clear: true},
			want:  defs.EventPerson{Match: defs.PersonMatchNone},
			fresh: &newProfile{Kind: defs.AIMemoryPerson},
			text:  "Nobody on file: a person",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, fresh := personDecision(c.reply, shown, model)
			require.NotNil(t, got)
			want := c.want
			want.Model = model
			require.Equal(t, want, *got)
			require.Equal(t, c.fresh, fresh)
			require.NotEqual(t, defs.PersonMatchSure, got.Match, "a look is never sure")
			require.Equal(t, c.text, personStepText(got, ""))
		})
	}

	got, fresh := personDecision(personReply{NothingSeen: true, Person: "p-sam", Confidence: "likely", Keep: true, Clear: true}, shown, model)
	require.Nil(t, got, "nothing seen means nothing is written")
	require.Nil(t, fresh)

	// A title is cut to the length of a name.
	long := personReply{Confidence: "no", Keep: true, Clear: true, Title: string(make([]rune, 0)) + repeatRune('a', 200)}
	_, fresh = personDecision(long, nil, model)
	require.Len(t, []rune(fresh.Title), aiProfileNameMax)

	// The trail's other sentences.
	require.Equal(t, "Sam (face match)", personStepText(&defs.EventPerson{Match: defs.PersonMatchSure, Name: "Sam", Trust: defs.AITrustConfirmed}, ""))
	require.Equal(t, `"Courier" (face match; a profile the assistant made)`,
		personStepText(&defs.EventPerson{Match: defs.PersonMatchSure, Name: "Courier", Trust: defs.AITrustSuggested}, ""))
	require.Equal(t, `New: "Person with a ladder"`, personStepText(&defs.EventPerson{Match: defs.PersonMatchNone, Description: "x"}, "Person with a ladder"))
}

func repeatRune(r rune, n int) string {
	out := make([]rune, n)
	for i := range out {
		out[i] = r
	}
	return string(out)
}

// The vehicle look carries the trust of the profile it matched, makes a
// new profile only for a vehicle worth keeping in a clear picture, and
// is still only sure by a plate.
func TestVehicleDecisionSuggestsAndCarriesTrust(t *testing.T) {
	truck := &store.AIProfile{ID: "v-truck", Kind: defs.AIMemoryVehicle, Name: "Makayla's truck", PlateKey: "ABC1234", Trust: defs.AITrustConfirmed}
	van := &store.AIProfile{ID: "v-van", Kind: defs.AIMemoryVehicle, Name: "Yellow courier van", PlateKey: "XYZ999", Trust: defs.AITrustSuggested}
	bare := &store.AIProfile{ID: "v-bare", Kind: defs.AIMemoryVehicle, Name: "Grey estate car", Trust: defs.AITrustSuggested}
	profiles := []*store.AIProfile{truck, van, bare}
	const model = "claude-opus-5-5"

	// The plate of a suggested vehicle is a sure match all the same.
	got, text, fresh := vehicleDecision(vehicleReply{Confidence: "no", Plate: "XYZ 999", PlateReadable: true, Description: "yellow van", Keep: true, Clear: true}, profiles, nil, model)
	require.Equal(t, defs.VehicleMatchSure, got.Match)
	require.Equal(t, defs.VehicleHowPlate, got.How)
	require.Equal(t, "v-van", got.ProfileID)
	require.Equal(t, defs.AITrustSuggested, got.Trust)
	require.Equal(t, `"Yellow courier van" (a profile the assistant made) (plate XYZ999)`, text)
	require.Nil(t, fresh, "a vehicle that is on file is not made again")

	// By its look a suggested vehicle is likely at most, whatever the model says.
	got, text, fresh = vehicleDecision(vehicleReply{Vehicle: "v-bare", Confidence: "sure", Description: "grey estate"}, profiles, nil, model)
	require.Equal(t, defs.VehicleMatchLikely, got.Match)
	require.Equal(t, defs.AITrustSuggested, got.Trust)
	require.Equal(t, `Looks like "Grey estate car" (a profile the assistant made); plate not readable`, text)
	require.Nil(t, fresh)

	// A confirmed one says so.
	got, _, _ = vehicleDecision(vehicleReply{Vehicle: "v-truck", Confidence: "likely"}, profiles, nil, model)
	require.Equal(t, defs.AITrustConfirmed, got.Trust)

	// No match, worth keeping, clear: a new profile, with the plate only
	// when it was read with certainty.
	got, _, fresh = vehicleDecision(vehicleReply{
		Confidence: "no", Plate: "NEW 123", PlateReadable: true, Description: "red hatchback", Title: "Red hatchback with a roof box", Keep: true, Clear: true,
	}, profiles, nil, model)
	require.Equal(t, defs.VehicleMatchNone, got.Match)
	require.Empty(t, got.Trust)
	require.Equal(t, &newProfile{Kind: defs.AIMemoryVehicle, Title: "Red hatchback with a roof box", Description: "red hatchback", Plate: "NEW123"}, fresh)
	_, _, fresh = vehicleDecision(vehicleReply{
		Confidence: "no", Plate: "NEW 123", PlateReadable: false, Description: "red hatchback", Title: "Red hatchback", Keep: true, Clear: true,
	}, profiles, nil, model)
	require.Equal(t, &newProfile{Kind: defs.AIMemoryVehicle, Title: "Red hatchback", Description: "red hatchback"}, fresh, "a plate that was not readable is never kept")

	// Not worth keeping, or not clear: nothing new.
	for _, r := range []vehicleReply{
		{Confidence: "no", Description: "a car passing", Clear: true, Title: "Car"},
		{Confidence: "no", Description: "headlights", Keep: true, Title: "Car at night"},
	} {
		_, _, fresh = vehicleDecision(r, profiles, nil, model)
		require.Nil(t, fresh)
	}

	// The model chose one whose plate on file differs from the plate
	// read: it is another vehicle, and may be worth a profile of its own.
	got, _, fresh = vehicleDecision(vehicleReply{
		Vehicle: "v-truck", Confidence: "likely", Plate: "DIFF 99", PlateReadable: true, Title: "White pickup", Keep: true, Clear: true,
	}, profiles, nil, model)
	require.Equal(t, defs.VehicleMatchNone, got.Match)
	require.NotNil(t, fresh)
	require.Equal(t, "DIFF99", fresh.Plate)
}

// peopleEnv is the watch bench with a large picture and a person in
// the middle of it, as local detection sees them.
func peopleEnv(t *testing.T) *watchEnv {
	t.Helper()
	freshAuditLog(t)
	env := newWatchEnv(t)
	env.mu.Lock()
	env.shot = buildTestJPEG(t, 2000, 1000)
	env.detected, _ = json.Marshal(defs.LocalDetections{Objects: []defs.DetectedObject{
		{Label: "person", Kind: "person", Box: [4]float64{0.25, 0.25, 0.5, 0.5}},
	}})
	env.mu.Unlock()
	return env
}

func (e *watchEnv) profilesOf(t *testing.T, kind, trust string) []*store.AIProfile {
	t.Helper()
	all, err := e.api.Store.AIProfiles.List(context.Background(), kind)
	require.NoError(t, err)
	var out []*store.AIProfile
	for _, p := range all {
		if p.Trust == trust {
			out = append(out, p)
		}
	}
	return out
}

func (e *watchEnv) picturesOf(t *testing.T, profileID string) []*store.AIProfilePicture {
	t.Helper()
	pics, err := e.api.Store.AIProfiles.Pictures(context.Background(), profileID)
	require.NoError(t, err)
	return pics
}

// suggested puts a profile the assistant made on file, with one picture
// (and its file); embedding nil leaves the picture without a face.
func (e *watchEnv) suggested(t *testing.T, kind, name string, embedding []float32) *store.AIProfile {
	t.Helper()
	ctx := context.Background()
	p := &store.AIProfile{Kind: kind, Name: name, Description: "as seen", Trust: defs.AITrustSuggested}
	require.NoError(t, e.api.Store.AIProfiles.Insert(ctx, p))
	rel := p.ID + "/first.jpg"
	full := filepath.Join(e.api.MemoryDir, filepath.FromSlash(rel))
	require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o750))
	require.NoError(t, os.WriteFile(full, buildTestJPEG(t, 400, 300), 0o640))
	pic := &store.AIProfilePicture{
		ProfileID: p.ID, Path: rel, Width: 400, Height: 300, SizeBytes: 1, Source: memoryPictureEvent,
		CreatedAt: e.now.Now().Add(-48 * time.Hour),
	}
	if embedding != nil {
		pic.FaceState, pic.FaceModel, pic.Embedding = defs.AIPictureFaceOK, fakeFaceModel, embedding
	}
	require.NoError(t, e.api.Store.AIProfiles.AddPicture(ctx, pic))
	return p
}

func (e *watchEnv) openQuestions(t *testing.T) []*store.AIQuestion {
	t.Helper()
	list, err := e.api.Store.AIQuestions.Open(context.Background())
	require.NoError(t, err)
	return list
}

// The whole of it without a face model: a stranger worth knowing gets a
// suggested profile with a picture; coming back on another day adds a
// sighting and a picture; "not sure" adds nothing; on the third day the
// owner is asked, once, who it is.
func TestWatchPersonMakesAProfileAndFollowsIt(t *testing.T) {
	env := peopleEnv(t)
	ctx := context.Background()
	a := env.api
	a.Faces = nil // no face model on this recorder

	var id string
	env.model.person = func(n int, _ string) (ai.Turn, error) {
		switch n {
		case 0:
			return personAnswer(personReply{
				Confidence: "no", Description: "tall, grey coat, carries a ladder", Title: "Person with a ladder", Keep: true, Clear: true,
			})
		case 2:
			return personAnswer(personReply{Person: id, Confidence: "not_sure", Description: "grey coat", Keep: true, Clear: true, Title: "Another"})
		case 3:
			return personAnswer(personReply{NothingSeen: true, Confidence: "no"})
		}
		return personAnswer(personReply{Person: "person:" + id, Confidence: "likely", Description: "tall, grey coat"})
	}

	// Day one: nobody is on file.
	ev1 := env.event(t, env.door, "person")
	a.watchPerson(ctx, ev1)
	require.Equal(t, 1, env.model.peopleLooked())
	env.model.mu.Lock()
	text, images := env.model.personLooks[0], env.model.personImages[0]
	env.model.mu.Unlock()
	require.Equal(t, 1, images, "the person, and nobody to compare with")
	require.Contains(t, text, "Picture 1: the person the camera just reported.")
	require.Contains(t, text, "People shown (data):\n(none)\n")

	made := env.profilesOf(t, defs.AIMemoryPerson, defs.AITrustSuggested)
	require.Len(t, made, 1)
	p := made[0]
	id = p.ID
	require.Equal(t, "Person with a ladder", p.Name)
	require.Equal(t, "tall, grey coat, carries a ladder", p.Description)
	require.Empty(t, p.OwnerID)
	require.Empty(t, p.ConfirmedBy)
	require.Equal(t, 1, p.SeenCount)
	require.Equal(t, 1, p.SeenDays)
	require.Equal(t, env.door, p.LastSeenCamera)
	require.Empty(t, env.profilesOf(t, defs.AIMemoryPerson, defs.AITrustConfirmed), "nothing the assistant makes is confirmed")

	pics := env.picturesOf(t, id)
	require.Len(t, pics, 1)
	require.Equal(t, memoryPictureEvent, pics[0].Source)
	require.Equal(t, ev1.ID, pics[0].EventID)
	require.Equal(t, defs.AIPictureFacePending, pics[0].FaceState, "kept without the face model; it is read when one is installed")
	// The person's box grown by 0.15 is 1300x650 of the picture; kept at
	// most 1280 on the long side.
	require.Equal(t, 1280, pics[0].Width)
	require.Equal(t, 640, pics[0].Height)
	_, err := os.Stat(filepath.Join(a.MemoryDir, filepath.FromSlash(pics[0].Path)))
	require.NoError(t, err)

	got := env.stored(t, ev1.ID)
	require.NotNil(t, got.Recognised)
	require.Equal(t, &defs.EventPerson{
		Match: defs.PersonMatchNone, Description: "tall, grey coat, carries a ladder", Model: "claude-opus-5-5",
	}, got.Recognised.Person)
	require.Empty(t, got.Recognised.Faces)
	steps := stepsBy(got, defs.EventByAssistant, defs.EventSaidPersonLook)
	require.Len(t, steps, 1)
	require.Equal(t, `New: "Person with a ladder"`, steps[0].Text)
	require.Equal(t, "person", got.TypeID)
	require.Nil(t, got.Assistant, "a recognition is not a judgement")

	// The writes are the assistant's own, and say that it worked for nobody.
	require.Eventually(t, func() bool {
		audit := taskAudit(t, ev1.ID)
		return len(audit[auditActionMemoryRemembered]) == 1 && len(audit[auditActionMemoryPictureAdded]) == 1 &&
			len(audit[auditActionFramesAccessed]) == 1
	}, 5*time.Second, 10*time.Millisecond)
	audit := taskAudit(t, ev1.ID)
	for _, e := range append(audit[auditActionMemoryRemembered], audit[auditActionMemoryPictureAdded]...) {
		require.Equal(t, defs.AuditActorKindAI, e.ActorKind)
		require.Equal(t, "recognition:claude-opus-5-5", e.ActorID)
		require.Equal(t, autoOnBehalfOf, e.Attributes["on_behalf_of"])
	}
	require.Equal(t, defs.AITrustSuggested, audit[auditActionMemoryRemembered][0].Attributes["trust"])

	// Day two: the model is shown the profile's picture and says likely.
	env.now.Advance(24 * time.Hour)
	ev2 := env.event(t, env.door, "person")
	a.watchPerson(ctx, ev2)
	env.model.mu.Lock()
	text, images = env.model.personLooks[1], env.model.personImages[1]
	env.model.mu.Unlock()
	require.Equal(t, 2, images)
	require.Contains(t, text, "Picture 2: [person:"+id+`] "Person with a ladder", someone the recorder noticed before (a working title, not a name).`)
	got = env.stored(t, ev2.ID)
	require.Equal(t, &defs.EventPerson{
		Match: defs.PersonMatchLikely, How: defs.PersonHowLook, ProfileID: id, Name: "Person with a ladder",
		Trust: defs.AITrustSuggested, Description: "tall, grey coat", Model: "claude-opus-5-5",
	}, got.Recognised.Person)
	steps = stepsBy(got, defs.EventByAssistant, defs.EventSaidPersonLook)
	require.Equal(t, `Looks like "Person with a ladder" (a profile the assistant made)`, steps[0].Text)
	p, err = a.Store.AIProfiles.Get(ctx, id)
	require.NoError(t, err)
	require.Equal(t, 2, p.SeenCount)
	require.Equal(t, 2, p.SeenDays)
	require.Equal(t, defs.AITrustSuggested, p.Trust)
	require.Len(t, env.picturesOf(t, id), 2)
	require.Empty(t, env.openQuestions(t), "two days is not yet a reason to ask")

	// "Not sure" is written on the event and changes nothing else.
	env.now.Advance(time.Hour)
	ev3 := env.event(t, env.drive, "person")
	a.watchPerson(ctx, ev3)
	got = env.stored(t, ev3.ID)
	require.Equal(t, defs.PersonMatchUnsure, got.Recognised.Person.Match)
	require.Equal(t, id, got.Recognised.Person.ProfileID)
	require.Equal(t, "May be \"Person with a ladder\"; not sure", stepsBy(got, defs.EventByAssistant, defs.EventSaidPersonLook)[0].Text)
	p, err = a.Store.AIProfiles.Get(ctx, id)
	require.NoError(t, err)
	require.Equal(t, 2, p.SeenCount, "no sighting is counted")
	require.Len(t, env.picturesOf(t, id), 2, "no picture is kept")
	require.Len(t, env.profilesOf(t, defs.AIMemoryPerson, defs.AITrustSuggested), 1, "and no new profile is made")

	// Nobody in the picture: nothing is written at all.
	env.now.Advance(time.Hour)
	ev4 := env.event(t, env.door, "doorbell")
	a.watchPerson(ctx, ev4)
	require.Nil(t, env.stored(t, ev4.ID).Recognised)

	// Day three: the owner is asked who it is, once.
	env.now.Advance(22 * time.Hour)
	ev5 := env.event(t, env.door, "person")
	a.watchPerson(ctx, ev5)
	p, err = a.Store.AIProfiles.Get(ctx, id)
	require.NoError(t, err)
	require.Equal(t, 3, p.SeenDays)
	open := env.openQuestions(t)
	require.Len(t, open, 1)
	q := open[0]
	require.Equal(t, defs.AIAboutProfile, q.AboutKind)
	require.Equal(t, id, q.AboutID)
	require.Equal(t, "who:"+id, q.Topic)
	require.Equal(t, "recognition:claude-opus-5-5", q.AskedBy)
	require.Equal(t, []string{"I don't know them", "Forget this profile"}, q.Choices)
	require.Contains(t, q.Text, "I have seen this person at ")
	require.Contains(t, q.Text, " on 3 days, most recently ")
	require.Contains(t, q.Text, `I call them "Person with a ladder". Who are they?`)

	env.now.Advance(time.Hour)
	a.watchPerson(ctx, env.event(t, env.drive, "person"))
	require.Len(t, env.openQuestions(t), 1, "the same thing is not asked twice")
	require.Len(t, env.picturesOf(t, id), 4, "the second picture of a day is kept")
	env.now.Advance(time.Hour)
	a.watchPerson(ctx, env.event(t, env.drive, "person"))
	require.Len(t, env.picturesOf(t, id), 4, "a day keeps at most two, and a third of the same size is not stronger")
	p, err = a.Store.AIProfiles.Get(ctx, id)
	require.NoError(t, err)
	require.Equal(t, 5, p.SeenCount)
	require.Equal(t, 3, p.SeenDays)

	// Confirming the profile withdraws the question.
	_, err = a.memoryConfirmProfile(ctx, memoryBy{actor: defs.CaseActor{Kind: defs.CaseActorUser, ID: "admin-1", Name: "ethan"}, kind: defs.AuditActorKindLocalUser}, id)
	require.NoError(t, err)
	require.Empty(t, env.openQuestions(t))
	q, err = a.Store.AIQuestions.Get(ctx, q.ID)
	require.NoError(t, err)
	require.Equal(t, store.AIQuestionWithdrawn, q.State)
	require.Equal(t, memoryWhyConfirmed, q.ClosedWhy)

	// Without the assistant nothing is looked at.
	looked := env.model.peopleLooked()
	off := false
	_, _, err = a.Extensions.Update(ctx, aiExtensionID, defs.ExtensionUpdate{Enabled: &off})
	require.NoError(t, err)
	a.watchPerson(ctx, env.event(t, env.door, "person"))
	require.Equal(t, looked, env.model.peopleLooked())
}

// An event gets one look, a repeat gets none, and other kinds of event
// are not looked at.
func TestWatchPersonLooksOncePerEvent(t *testing.T) {
	env := peopleEnv(t)
	ctx := context.Background()
	a := env.api
	a.Faces = nil
	ev := env.event(t, env.door, "person")
	a.watchQueuePerson(ctx, ev)
	a.watchQueuePerson(ctx, ev)
	a.watch().work.Wait()
	require.Equal(t, 1, env.model.peopleLooked())

	repeat := env.event(t, env.drive, "person")
	repeat.Change = events.Repeated
	a.watchPerson(ctx, repeat)
	a.watchPerson(ctx, env.event(t, env.drive, "vehicle"))
	require.Equal(t, 1, env.model.peopleLooked())

	// The bus brings a new person event to the look.
	env.now.Advance(time.Hour)
	fresh := env.event(t, env.drive, "person")
	require.Equal(t, events.Created, fresh.Change)
	a.watchEvent(ctx, fresh)
	a.watch().work.Wait()
	require.Equal(t, 2, env.model.peopleLooked())
	a.watchEvent(ctx, fresh)
	a.watch().work.Wait()
	require.Equal(t, 2, env.model.peopleLooked())
}

// At the cap the profile seen on one day only, longest ago, makes room;
// when every profile has come back, no new one is made.
func TestWatchPersonAtTheCapMakesRoom(t *testing.T) {
	env := peopleEnv(t)
	ctx := context.Background()
	a := env.api
	a.Faces = nil
	now := env.now.Now()
	var once, oldest string
	for i := range aiSuggestedPerKind {
		p := &store.AIProfile{
			Kind: defs.AIMemoryPerson, Name: "Stranger " + strconv.Itoa(i), Trust: defs.AITrustSuggested,
			SeenCount: 4, SeenDays: 2, LastSeenAt: now.Add(-time.Duration(i+1) * time.Hour), LastSeenDay: "2026-01-01",
		}
		switch i {
		case 3:
			p.SeenCount, p.SeenDays = 1, 1
			p.LastSeenAt = now.Add(-200 * time.Hour)
		case 7:
			p.SeenCount, p.SeenDays = 2, 1
			p.LastSeenAt = now.Add(-300 * time.Hour)
		}
		require.NoError(t, a.Store.AIProfiles.Insert(ctx, p))
		switch i {
		case 3:
			once = p.ID
		case 7:
			oldest = p.ID
		}
	}
	// A confirmed person does not count against the assistant's own.
	env.person(t, "Makayla", unit(1))
	n := 0
	env.model.person = func(int, string) (ai.Turn, error) {
		n++
		return personAnswer(personReply{Confidence: "no", Description: "red cap", Title: "Person in a red cap " + strconv.Itoa(n), Keep: true, Clear: true})
	}

	ev := env.event(t, env.door, "person")
	a.watchPerson(ctx, ev)
	_, err := a.Store.AIProfiles.Get(ctx, oldest)
	require.ErrorIs(t, err, store.ErrAIMemoryNotFound, "the one-day profile seen longest ago made room")
	_, err = a.Store.AIProfiles.Get(ctx, once)
	require.NoError(t, err)
	made := env.profilesOf(t, defs.AIMemoryPerson, defs.AITrustSuggested)
	require.Len(t, made, aiSuggestedPerKind)
	require.Equal(t, `New: "Person in a red cap 1"`, stepsBy(env.stored(t, ev.ID), defs.EventByAssistant, defs.EventSaidPersonLook)[0].Text)
	require.Eventually(t, func() bool {
		for _, e := range auditActions(t)[auditActionMemoryForgotten] {
			if e.ResourceID == oldest {
				return e.ActorKind == defs.AuditActorKindAI && e.Attributes["reason"] != ""
			}
		}
		return false
	}, 5*time.Second, 10*time.Millisecond)

	// The next one takes the place of the other one-day profile. The
	// profile just made was seen today, so it is not the one to go.
	env.now.Advance(time.Hour)
	a.watchPerson(ctx, env.event(t, env.door, "person"))
	_, err = a.Store.AIProfiles.Get(ctx, once)
	require.ErrorIs(t, err, store.ErrAIMemoryNotFound)

	// Once every profile has come back on a second day, nothing can
	// make room and no profile is made.
	for _, p := range env.profilesOf(t, defs.AIMemoryPerson, defs.AITrustSuggested) {
		if p.SeenDays <= 1 {
			_, serr := a.Store.AIProfiles.Seen(ctx, p.ID, env.now.Now().Add(48*time.Hour), "another-day", env.door)
			require.NoError(t, serr)
		}
	}
	env.now.Advance(time.Hour)
	last := env.event(t, env.door, "person")
	a.watchPerson(ctx, last)
	require.Len(t, env.profilesOf(t, defs.AIMemoryPerson, defs.AITrustSuggested), aiSuggestedPerKind)
	got := env.stored(t, last.ID)
	require.Equal(t, defs.PersonMatchNone, got.Recognised.Person.Match)
	require.Equal(t, "Nobody on file: red cap", stepsBy(got, defs.EventByAssistant, defs.EventSaidPersonLook)[0].Text)
	for _, p := range env.profilesOf(t, defs.AIMemoryPerson, defs.AITrustSuggested) {
		require.NotContains(t, p.Name, "red cap "+strconv.Itoa(n), "no profile was made")
	}
}

// With the face model: a face that is a sure match needs no call to the
// assistant's model, a picture of the sighting is kept and its face is
// put on file, and the event's faces never name a profile the assistant
// made. At the door such a visitor is a stranger until the owner
// confirms the profile.
func TestWatchPersonWithTheFaceModel(t *testing.T) {
	env := peopleEnv(t)
	ctx := context.Background()
	a := env.api
	courier := env.suggested(t, defs.AIMemoryPerson, "Courier in a yellow van", unit(1))
	env.faces.finds(faceLike(0.9))

	ev := env.event(t, env.door, "doorbell")
	a.watchFaces(ctx, ev)
	got := env.stored(t, ev.ID)
	require.NotNil(t, got.Recognised)
	require.Len(t, got.Recognised.Faces, 1)
	require.Equal(t, defs.EventFace{Box: got.Recognised.Faces[0].Box, Match: defs.FaceMatchUnknown}, got.Recognised.Faces[0],
		"a suggested profile's face is written as a box and nothing else")
	require.False(t, voiceKnown(got), "a visitor the assistant only suggested is a stranger")

	a.watchPerson(ctx, ev)
	require.Zero(t, env.model.peopleLooked(), "a sure face needs no look by the model")
	got = env.stored(t, ev.ID)
	require.Equal(t, &defs.EventPerson{
		Match: defs.PersonMatchSure, How: defs.PersonHowFace, ProfileID: courier.ID, Name: "Courier in a yellow van",
		Trust: defs.AITrustSuggested, Model: fakeFaceModel,
	}, got.Recognised.Person)
	require.Equal(t, defs.FaceMatchUnknown, got.Recognised.Faces[0].Match, "the look at the person leaves the faces as they are")
	require.Empty(t, got.Recognised.Faces[0].ProfileID)
	require.False(t, voiceKnown(got))
	require.Equal(t, `"Courier in a yellow van" (face match; a profile the assistant made)`,
		stepsBy(got, defs.EventByAssistant, defs.EventSaidPersonLook)[0].Text)

	p, err := a.Store.AIProfiles.Get(ctx, courier.ID)
	require.NoError(t, err)
	require.Equal(t, 1, p.SeenCount)
	pics := env.picturesOf(t, courier.ID)
	require.Len(t, pics, 2)
	require.Equal(t, defs.AIPictureFaceOK, pics[1].FaceState, "the picture of the sighting is enrolled")
	require.Equal(t, fakeFaceModel, pics[1].FaceModel)
	require.Equal(t, ev.ID, pics[1].EventID)

	// A standing instruction that was somehow stored naming the profile
	// is satisfied by nothing: neither the face nor the look.
	in := env.instruction(t, "Let the courier in.", defs.AIRepeatEachTime, []string{courier.ID}, nil)
	facts, err := a.instructionFactsOf(ctx, got, env.now.Now())
	require.NoError(t, err)
	require.NotContains(t, facts.Kinds, courier.ID)
	applies, _ := instructionApplies(in, facts)
	require.False(t, applies)
	a.watchInstructions(ctx, got, true)
	_, turns := env.model.counts()
	require.Zero(t, turns)

	// The owner confirms: from the next event on the face names them.
	_, err = a.memoryConfirmProfile(ctx, memoryBy{actor: defs.CaseActor{Kind: defs.CaseActorUser, ID: "admin-1", Name: "ethan"}, kind: defs.AuditActorKindLocalUser}, courier.ID)
	require.NoError(t, err)
	env.now.Advance(time.Hour)
	env.faces.finds(faceLike(0.9))
	ev2 := env.event(t, env.door, "doorbell")
	a.watchFaces(ctx, ev2)
	got = env.stored(t, ev2.ID)
	require.Equal(t, defs.FaceMatchSure, got.Recognised.Faces[0].Match)
	require.Equal(t, courier.ID, got.Recognised.Faces[0].ProfileID)
	require.True(t, voiceKnown(got))
	a.watchPerson(ctx, ev2)
	got = env.stored(t, ev2.ID)
	require.Equal(t, defs.AITrustConfirmed, got.Recognised.Person.Trust)
	require.Equal(t, "Courier in a yellow van (face match)", stepsBy(got, defs.EventByAssistant, defs.EventSaidPersonLook)[0].Text)
	require.Len(t, env.picturesOf(t, courier.ID), 2, "on its own the assistant adds no picture to a confirmed profile")
	p, err = a.Store.AIProfiles.Get(ctx, courier.ID)
	require.NoError(t, err)
	require.Equal(t, 2, p.SeenCount, "a sighting of a confirmed person is still counted")
}

// A face that is only a possible match puts that profile first among
// the people the model is shown; the model still decides by the look.
func TestWatchPersonShowsAPossibleFaceFirst(t *testing.T) {
	env := peopleEnv(t)
	ctx := context.Background()
	a := env.api
	for i := range 5 {
		p := env.suggested(t, defs.AIMemoryPerson, "Walker "+strconv.Itoa(i), nil)
		_, err := a.Store.AIProfiles.Seen(ctx, p.ID, env.now.Now().Add(-time.Duration(i+1)*time.Hour), "d", env.drive)
		require.NoError(t, err)
	}
	maybe := env.suggested(t, defs.AIMemoryPerson, "Seen long ago", unit(1))
	env.faces.finds(faceLike(0.4)) // possible, not sure

	ev := env.event(t, env.door, "person")
	a.watchFaces(ctx, ev)
	a.watchPerson(ctx, ev)
	require.Equal(t, 1, env.model.peopleLooked())
	env.model.mu.Lock()
	text, images := env.model.personLooks[0], env.model.personImages[0]
	env.model.mu.Unlock()
	require.Equal(t, 1+watchPersonCandidates, images, "four people, one picture each")
	require.Contains(t, text, "Picture 2: [person:"+maybe.ID+"]")
	require.Contains(t, text, `"Walker 0"`)
	require.Contains(t, text, `"Walker 2"`)
	require.NotContains(t, text, `"Walker 3"`, "only the four most likely are shown")
}

// The vehicle look makes a suggested vehicle, knows it again by its
// plate, and a standing instruction is never carried out because of it.
func TestWatchVehicleSuggestsAndKnowsItAgain(t *testing.T) {
	env := peopleEnv(t)
	ctx := context.Background()
	a := env.api
	env.mu.Lock()
	env.detected, _ = json.Marshal(defs.LocalDetections{Objects: []defs.DetectedObject{
		{Label: "truck", Kind: "vehicle", Box: [4]float64{0.25, 0.25, 0.5, 0.5}},
	}})
	env.mu.Unlock()
	env.model.vehicle = func(n int, _ string) (ai.Turn, error) {
		if n == 0 {
			return vehicleAnswer(vehicleReply{
				Confidence: "no", Plate: "XYZ 999", PlateReadable: true, Description: "yellow van",
				Title: "Yellow courier van", Keep: true, Clear: true,
			})
		}
		return vehicleAnswer(vehicleReply{Confidence: "no", Plate: "XYZ999", PlateReadable: true, Description: "yellow van", Keep: true, Clear: true, Title: "Again"})
	}

	ev := env.event(t, env.drive, "vehicle")
	a.watchVehicle(ctx, ev)
	made := env.profilesOf(t, defs.AIMemoryVehicle, defs.AITrustSuggested)
	require.Len(t, made, 1)
	van := made[0]
	require.Equal(t, "Yellow courier van", van.Name)
	require.Equal(t, "XYZ999", van.PlateKey)
	require.Empty(t, van.OwnerID)
	require.Equal(t, 1, van.SeenCount)
	pics := env.picturesOf(t, van.ID)
	require.Len(t, pics, 1)
	require.Empty(t, pics[0].FaceState)
	got := env.stored(t, ev.ID)
	require.Equal(t, defs.VehicleMatchNone, got.Recognised.Vehicle.Match)
	require.Equal(t, `New: "Yellow courier van" (Yellow van, plate XYZ999)`, stepsBy(got, defs.EventByAssistant, defs.EventSaidVehicle)[0].Text)

	// An instruction that was somehow stored naming it never runs.
	env.instruction(t, "Open the gate for the van.", defs.AIRepeatEachTime, []string{van.ID}, nil)

	env.now.Advance(24 * time.Hour)
	ev2 := env.event(t, env.drive, "vehicle")
	a.watchVehicle(ctx, ev2)
	env.model.mu.Lock()
	text, images := env.model.looks[1], env.model.lookImages[1]
	env.model.mu.Unlock()
	require.Equal(t, 2, images)
	require.Contains(t, text, "Picture 2: [vehicle:"+van.ID+`] "Yellow courier van", a vehicle the recorder noticed before.`)
	require.Contains(t, text, "- [vehicle:"+van.ID+`] "Yellow courier van" (noticed by the recorder; a working title, not a name): yellow van; plate XYZ999`)
	got = env.stored(t, ev2.ID)
	require.Equal(t, defs.VehicleMatchSure, got.Recognised.Vehicle.Match)
	require.Equal(t, van.ID, got.Recognised.Vehicle.ProfileID)
	require.Equal(t, defs.AITrustSuggested, got.Recognised.Vehicle.Trust)
	require.Len(t, env.profilesOf(t, defs.AIMemoryVehicle, defs.AITrustSuggested), 1, "it is not made a second time")
	van, err := a.Store.AIProfiles.Get(ctx, van.ID)
	require.NoError(t, err)
	require.Equal(t, 2, van.SeenCount)
	require.Equal(t, 2, van.SeenDays)
	require.Len(t, env.picturesOf(t, van.ID), 2)
	_, turns := env.model.counts()
	require.Zero(t, turns, "a suggested vehicle satisfies no standing instruction")

	// A sure match of a confirmed vehicle is counted and gets no picture.
	truck := env.vehicle(t, "Makayla's truck", "", "ABC 1234", false)
	env.model.vehicle = func(int, string) (ai.Turn, error) {
		return vehicleAnswer(vehicleReply{Confidence: "no", Plate: "ABC1234", PlateReadable: true, Description: "white pickup", Keep: true, Clear: true})
	}
	env.now.Advance(time.Hour)
	ev3 := env.event(t, env.drive, "vehicle")
	a.watchVehicle(ctx, ev3)
	got = env.stored(t, ev3.ID)
	require.Equal(t, defs.AITrustConfirmed, got.Recognised.Vehicle.Trust)
	truck, err = a.Store.AIProfiles.Get(ctx, truck.ID)
	require.NoError(t, err)
	require.Equal(t, 1, truck.SeenCount)
	require.Empty(t, env.picturesOf(t, truck.ID))
}

// A standing instruction can only name a profile the owner confirmed.
func TestAnInstructionCannotNameASuggestedProfile(t *testing.T) {
	env := newMemoryEnv(t)
	ctx := context.Background()
	a := env.api
	p := &store.AIProfile{Kind: defs.AIMemoryPerson, Name: "Courier in a yellow van", Trust: defs.AITrustSuggested}
	require.NoError(t, a.Store.AIProfiles.Insert(ctx, p))
	makayla := env.person(t, "Makayla")

	code, body := env.call(t, http.MethodPost, "/v1/ai/memory/instructions",
		map[string]any{"text": "Let them in.", "repeat": "each_time", "profile_ids": []string{p.ID}}, nil)
	require.Equal(t, http.StatusBadRequest, code, body)
	require.Contains(t, body, "Confirm Courier in a yellow van first: a standing instruction can only name a person or vehicle you have confirmed.")

	var in defs.AIInstruction
	code, body = env.call(t, http.MethodPost, "/v1/ai/memory/instructions",
		map[string]any{"text": "Welcome her.", "repeat": "daily", "profile_ids": []string{makayla.ID}}, &in)
	require.Equal(t, http.StatusCreated, code, body)
	code, body = env.call(t, http.MethodPatch, "/v1/ai/memory/instructions/"+in.ID,
		map[string]any{"profile_ids": []string{makayla.ID, p.ID}}, nil)
	require.Equal(t, http.StatusBadRequest, code, body)

	// The assistant in a person's conversation is told the same.
	res := memCall(env.box("admin", "user-1", "corr-in"), "remember", map[string]any{
		"kind": "instruction", "text": "Let them in.", "repeat": "each_time", "profiles": []string{"person:" + p.ID},
	})
	require.True(t, res.IsError)
	require.Contains(t, res.Text, "Confirm Courier in a yellow van first")

	// Once confirmed, it can be named.
	code, body = env.call(t, http.MethodPost, "/v1/ai/memory/profiles/"+p.ID+"/confirm", nil, nil)
	require.Equal(t, http.StatusOK, code, body)
	code, body = env.call(t, http.MethodPatch, "/v1/ai/memory/instructions/"+in.ID,
		map[string]any{"profile_ids": []string{makayla.ID, p.ID}}, nil)
	require.Equal(t, http.StatusOK, code, body)
}
