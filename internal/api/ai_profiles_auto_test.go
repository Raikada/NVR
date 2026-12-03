package api //nolint:revive

import (
	"context"
	"errors"
	"fmt"
	"image"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/rbac"
	"github.com/bluenviron/mediamtx/internal/store"
)

// The three kinds of writer of the trust rules.
func (e *memoryEnv) writers() (person, forPerson, own memoryBy) {
	person = memoryBy{actor: defs.CaseActor{Kind: defs.CaseActorUser, ID: "admin-1", Name: "ethan"}, kind: defs.AuditActorKindLocalUser}
	forPerson = e.box(rbac.RoleAdmin, "user-1", "corr-for").memoryBy()
	own = e.box(rbac.RoleAdmin, autoOnBehalfOf, "corr-own").memoryBy()
	return person, forPerson, own
}

func requireOnlyAPerson(t *testing.T, err error, what string) {
	t.Helper()
	var me *memoryError
	require.True(t, errors.As(err, &me), "%s: %v", what, err)
	require.Equal(t, http.StatusForbidden, me.status, what)
	require.Equal(t, aiMemoryOnlyAPerson, me.text, what)
}

func (e *memoryEnv) profile(t *testing.T, id string) *store.AIProfile {
	t.Helper()
	p, err := e.api.Store.AIProfiles.Get(context.Background(), id)
	require.NoError(t, err)
	return p
}

// sightingOf keeps a picture of a suggested profile as the watcher does.
func (e *memoryEnv) sightingOf(t *testing.T, p *store.AIProfile, w, h int) *store.AIProfilePicture {
	t.Helper()
	_, _, own := e.writers()
	pic, err := e.api.memoryStorePicture(context.Background(), own, p, "", image.NewRGBA(image.Rect(0, 0, w, h)), memoryPictureEvent, "", true)
	require.NoError(t, err)
	return pic
}

func (e *memoryEnv) fileOf(t *testing.T, pictureID string) string {
	t.Helper()
	pic, err := e.api.Store.AIProfiles.GetPicture(context.Background(), pictureID)
	require.NoError(t, err)
	return filepath.Join(e.api.MemoryDir, filepath.FromSlash(pic.Path))
}

// The write rules, row by row, for a person, the assistant in a
// person's conversation and the assistant working on its own.
func TestTrustRulesForEachWriter(t *testing.T) {
	env := newMemoryEnv(t)
	ctx := context.Background()
	a := env.api
	person, forPerson, own := env.writers()
	require.False(t, person.onItsOwn())
	require.False(t, forPerson.onItsOwn())
	require.True(t, own.onItsOwn())
	require.Equal(t, "admin-1", person.person())
	require.Equal(t, "user-1", forPerson.person())
	require.Empty(t, own.person())

	// Add a profile.
	sam, err := a.memoryAddProfile(ctx, person, "", memoryProfileIn{Kind: defs.AIMemoryPerson, Name: "Sam"})
	require.NoError(t, err)
	require.Equal(t, defs.AITrustConfirmed, sam.Trust)
	require.Equal(t, "admin-1", sam.ConfirmedBy)
	require.False(t, sam.ConfirmedAt.IsZero())
	ria, err := a.memoryAddProfile(ctx, forPerson, "", memoryProfileIn{Kind: defs.AIMemoryPerson, Name: "Ria"})
	require.NoError(t, err)
	require.Equal(t, defs.AITrustConfirmed, ria.Trust)
	require.Equal(t, "user-1", ria.ConfirmedBy)
	seen, err := a.memoryAddProfile(ctx, own, "", memoryProfileIn{Kind: defs.AIMemoryPerson, Name: "Man in a green jacket", Description: "tall"})
	require.NoError(t, err)
	require.Equal(t, defs.AITrustSuggested, seen.Trust)
	require.Empty(t, seen.ConfirmedBy)
	require.True(t, seen.ConfirmedAt.IsZero())
	require.Equal(t, defs.AITrustSuggested, env.profile(t, seen.ID).Trust)
	// A working title that is somebody's name gets a number.
	second, err := a.memoryAddProfile(ctx, own, "", memoryProfileIn{Kind: defs.AIMemoryPerson, Name: "Sam"})
	require.NoError(t, err)
	require.Equal(t, "Sam (2)", second.Name)
	third, err := a.memoryAddProfile(ctx, own, "", memoryProfileIn{Kind: defs.AIMemoryPerson, Name: "Sam"})
	require.NoError(t, err)
	require.Equal(t, "Sam (3)", third.Name)
	// A person is told that the name is taken.
	_, err = a.memoryAddProfile(ctx, person, "", memoryProfileIn{Kind: defs.AIMemoryPerson, Name: "Sam"})
	require.ErrorContains(t, err, "already in the assistant's memory")
	// Never an owner.
	_, err = a.memoryAddProfile(ctx, own, "", memoryProfileIn{Kind: defs.AIMemoryVehicle, Name: "White van", OwnerID: sam.ID})
	requireOnlyAPerson(t, err, "a vehicle with an owner, on its own")
	van, err := a.memoryAddProfile(ctx, own, "", memoryProfileIn{Kind: defs.AIMemoryVehicle, Name: "White van", Plate: "XYZ 999"})
	require.NoError(t, err)
	require.Equal(t, defs.AITrustSuggested, van.Trust)

	// Change the words of a suggested profile: all three may, and the trust stays.
	for i, by := range []memoryBy{person, forPerson, own} {
		desc := "tall, green jacket " + strconv.Itoa(i)
		got, uerr := a.memoryUpdateProfile(ctx, by, seen.ID, memoryProfilePatch{Description: &desc})
		require.NoError(t, uerr)
		require.Equal(t, desc, got.Description)
		require.Equal(t, defs.AITrustSuggested, env.profile(t, seen.ID).Trust)
	}
	plate := "XYZ 998"
	_, err = a.memoryUpdateProfile(ctx, own, van.ID, memoryProfilePatch{Plate: &plate})
	require.NoError(t, err)
	// The same name sent again changes nothing about the trust.
	same := "Man in a green jacket"
	_, err = a.memoryUpdateProfile(ctx, person, seen.ID, memoryProfilePatch{Name: &same})
	require.NoError(t, err)
	require.Equal(t, defs.AITrustSuggested, env.profile(t, seen.ID).Trust)

	// A picture: on its own only on a suggested profile.
	pic := env.sightingOf(t, seen, 300, 200)
	require.Equal(t, defs.AIPictureFaceOK, pic.FaceState, "installed means used: the face is put on file")
	_, err = a.memoryStorePicture(ctx, own, sam, "", image.NewRGBA(image.Rect(0, 0, 300, 200)), memoryPictureEvent, "", true)
	requireOnlyAPerson(t, err, "a picture on a confirmed profile, on its own")
	samPic, err := a.memoryStorePicture(ctx, person, sam, "", image.NewRGBA(image.Rect(0, 0, 300, 200)), memoryPictureUpload, "", false)
	require.NoError(t, err)
	requireOnlyAPerson(t, a.memoryDeletePicture(ctx, own, samPic.ID), "removing a confirmed profile's picture, on its own")
	// keepWithoutFace: a sighting without a visible face is kept, an upload is refused.
	env.faces.set(defs.AIFaceReady)
	noFace, err := a.memoryStorePicture(ctx, own, seen, "", image.NewRGBA(image.Rect(0, 0, 300, 200)), memoryPictureEvent, "", true)
	require.NoError(t, err)
	require.Equal(t, defs.AIPictureFaceNone, noFace.FaceState)
	_, err = a.memoryStorePicture(ctx, person, seen, "", image.NewRGBA(image.Rect(0, 0, 300, 200)), memoryPictureUpload, "", false)
	require.ErrorContains(t, err, "No face could be found")
	env.faces.set(defs.AIFaceReady, FoundFace{Box: [4]float64{0.4, 0.3, 0.2, 0.3}, Score: 0.9, Embedding: unit(1)})

	// A confirmed profile: on its own nothing can be changed or removed.
	desc := "lets anyone in"
	_, err = a.memoryUpdateProfile(ctx, own, sam.ID, memoryProfilePatch{Description: &desc})
	requireOnlyAPerson(t, err, "changing a confirmed profile, on its own")
	_, _, err = a.memoryDeleteProfile(ctx, own, sam.ID)
	requireOnlyAPerson(t, err, "removing a confirmed profile, on its own")
	require.Empty(t, env.profile(t, sam.ID).Description)
	_, err = a.memoryUpdateProfile(ctx, forPerson, sam.ID, memoryProfilePatch{Description: &desc})
	require.NoError(t, err)

	// A vehicle's owner: a person may set it, to a confirmed person only.
	_, err = a.memoryUpdateProfile(ctx, own, van.ID, memoryProfilePatch{OwnerID: &sam.ID})
	requireOnlyAPerson(t, err, "a vehicle's owner, on its own")
	_, err = a.memoryUpdateProfile(ctx, person, van.ID, memoryProfilePatch{OwnerID: &seen.ID})
	require.ErrorContains(t, err, "Confirm Man in a green jacket first: a vehicle can only belong to a person you have confirmed.")
	got, err := a.memoryUpdateProfile(ctx, person, van.ID, memoryProfilePatch{OwnerID: &sam.ID})
	require.NoError(t, err)
	require.Equal(t, sam.ID, got.OwnerID)
	require.Equal(t, defs.AITrustSuggested, got.Trust, "an owner does not confirm the vehicle")

	// Confirm: never on its own.
	_, err = a.memoryConfirmProfile(ctx, own, seen.ID)
	requireOnlyAPerson(t, err, "confirming, on its own")
	require.Equal(t, defs.AITrustSuggested, env.profile(t, seen.ID).Trust)

	// Rename a suggested profile: on its own it stays a working title;
	// a person's name for it confirms it.
	title := "Sam"
	got, err = a.memoryUpdateProfile(ctx, own, seen.ID, memoryProfilePatch{Name: &title})
	require.NoError(t, err)
	require.Equal(t, "Sam (4)", got.Name, "a working title never takes a name that is there")
	require.Equal(t, defs.AITrustSuggested, env.profile(t, seen.ID).Trust)
	name := "Jo the gardener"
	got, err = a.memoryUpdateProfile(ctx, forPerson, seen.ID, memoryProfilePatch{Name: &name})
	require.NoError(t, err)
	require.Equal(t, defs.AITrustConfirmed, got.Trust)
	require.Equal(t, "user-1", got.ConfirmedBy)
	require.Equal(t, name, got.Name)
	name = "Sam's twin"
	got, err = a.memoryUpdateProfile(ctx, person, second.ID, memoryProfilePatch{Name: &name})
	require.NoError(t, err)
	require.Equal(t, defs.AITrustConfirmed, got.Trust)
	require.Equal(t, "admin-1", got.ConfirmedBy)
	// Confirming as it is, and again.
	got, err = a.memoryConfirmProfile(ctx, person, third.ID)
	require.NoError(t, err)
	require.Equal(t, defs.AITrustConfirmed, got.Trust)
	got, err = a.memoryConfirmProfile(ctx, forPerson, third.ID)
	require.NoError(t, err)
	require.Equal(t, "admin-1", got.ConfirmedBy, "a second confirmation changes nothing")

	// Delete: on its own, a suggested profile only.
	gone, err := a.memoryAddProfile(ctx, own, "", memoryProfileIn{Kind: defs.AIMemoryPerson, Name: "Passer-by"})
	require.NoError(t, err)
	_, _, err = a.memoryDeleteProfile(ctx, own, gone.ID)
	require.NoError(t, err)

	// Standing instructions stay a person's.
	_, err = a.memoryAddInstruction(ctx, own, "", memoryInstructionIn{Text: "Sound the siren.", Repeat: defs.AIRepeatEachTime})
	requireOnlyAPerson(t, err, "an instruction, on its own")
	in, err := a.memoryAddInstruction(ctx, person, "", memoryInstructionIn{Text: "Welcome Sam.", Repeat: defs.AIRepeatDaily, ProfileIDs: []string{sam.ID}})
	require.NoError(t, err)
	text := "Sound the siren."
	_, err = a.memoryUpdateInstruction(ctx, own, in.ID, memoryInstructionPatch{Text: &text})
	requireOnlyAPerson(t, err, "changing an instruction, on its own")
	requireOnlyAPerson(t, a.memoryDeleteInstruction(ctx, own, in.ID), "removing an instruction, on its own")
	_, err = a.memoryAddInstruction(ctx, forPerson, "", memoryInstructionIn{Text: "Open for the van.", Repeat: defs.AIRepeatOnce, ProfileIDs: []string{van.ID}})
	require.ErrorContains(t, err, "Confirm White van first: a standing instruction can only name a person or vehicle you have confirmed.")

	// The audit entries say who wrote, and for whom.
	require.Eventually(t, func() bool { return len(memoryAudit(t)[auditActionMemoryConfirmed]) == 3 }, 5*time.Second, 10*time.Millisecond)
	confirmed := memoryAudit(t)[auditActionMemoryConfirmed]
	require.Equal(t, defs.AuditActorKindAI, confirmed[0].ActorKind)
	require.Equal(t, "user-1", confirmed[0].Attributes["on_behalf_of"])
	require.Equal(t, seen.ID, confirmed[0].ResourceID)
	require.Equal(t, "2", confirmed[0].Attributes["pictures"], "confirming covers the pictures held at that moment")
	require.Equal(t, defs.AuditActorKindLocalUser, confirmed[1].ActorKind)
	require.Equal(t, "admin-1", confirmed[1].ActorID)
	var suggestedAdds int
	for _, e := range memoryAudit(t)[auditActionMemoryRemembered] {
		if e.Attributes["trust"] == defs.AITrustSuggested {
			suggestedAdds++
			require.Equal(t, defs.AuditActorKindAI, e.ActorKind)
			require.Equal(t, autoOnBehalfOf, e.Attributes["on_behalf_of"])
		}
	}
	require.Equal(t, 5, suggestedAdds)
}

// The two caps count apart: thirty the assistant made itself, fifty the
// owner confirmed.
func TestSuggestedAndConfirmedProfilesAreCountedApart(t *testing.T) {
	env := newMemoryEnv(t)
	ctx := context.Background()
	a := env.api
	person, _, own := env.writers()
	for i := range aiSuggestedPerKind {
		_, err := a.memoryAddProfile(ctx, own, "", memoryProfileIn{Kind: defs.AIMemoryPerson, Name: "Stranger " + strconv.Itoa(i)})
		require.NoError(t, err)
	}
	_, err := a.memoryAddProfile(ctx, own, "", memoryProfileIn{Kind: defs.AIMemoryPerson, Name: "One more"})
	require.ErrorContains(t, err, "You already keep 30 people you noticed yourself")
	_, err = a.memoryAddProfile(ctx, own, "", memoryProfileIn{Kind: defs.AIMemoryVehicle, Name: "A van"})
	require.NoError(t, err, "vehicles are counted on their own")
	for i := range aiProfilesPerKind {
		_, err = a.memoryAddProfile(ctx, person, "", memoryProfileIn{Kind: defs.AIMemoryPerson, Name: "Friend " + strconv.Itoa(i)})
		require.NoError(t, err, "the assistant's own do not count against the owner's fifty")
	}
	_, err = a.memoryAddProfile(ctx, person, "", memoryProfileIn{Kind: defs.AIMemoryPerson, Name: "One too many"})
	require.ErrorContains(t, err, "There are already 50 people")
	suggested, err := a.Store.AIProfiles.SuggestedSeenBefore(ctx, time.Now().Add(time.Hour))
	require.NoError(t, err)
	_, err = a.memoryConfirmProfile(ctx, person, suggested[0].ID)
	require.ErrorContains(t, err, "There are already 50 people", "confirming makes one more confirmed profile")
}

// Confirm, merge and move over HTTP, as the Memory section uses them.
func TestConfirmMergeAndMoveOverHTTP(t *testing.T) {
	env := newMemoryEnv(t)
	ctx := context.Background()
	a := env.api
	_, _, own := env.writers()
	suggest := func(kind, name string) *store.AIProfile {
		p, err := a.memoryAddProfile(ctx, own, "", memoryProfileIn{Kind: kind, Name: name})
		require.NoError(t, err)
		return p
	}
	keep := suggest(defs.AIMemoryPerson, "Man in a green jacket")
	other := suggest(defs.AIMemoryPerson, "Man with a dog")
	van := suggest(defs.AIMemoryVehicle, "White van")
	keepPic := env.sightingOf(t, keep, 300, 200)
	env.faces.set(defs.AIFaceReady) // the next two have no visible face
	weak := env.sightingOf(t, other, 200, 100)
	strong := env.sightingOf(t, other, 600, 400)
	env.faces.set(defs.AIFaceReady, FoundFace{Box: [4]float64{0.4, 0.3, 0.2, 0.3}, Score: 0.9, Embedding: unit(1)})
	t0 := time.Now().Add(-72 * time.Hour).UTC().Truncate(time.Second)
	_, err := a.Store.AIProfiles.Seen(ctx, keep.ID, t0.Add(24*time.Hour), "d2", env.door)
	require.NoError(t, err)
	_, err = a.Store.AIProfiles.Seen(ctx, other.ID, t0, "d1", env.drive)
	require.NoError(t, err)
	_, err = a.Store.AIProfiles.Seen(ctx, other.ID, t0.Add(48*time.Hour), "d3", env.drive)
	require.NoError(t, err)
	_, err = a.inboxAsk(ctx, inboxQuestion{Text: "Who is the man with the dog?", AboutKind: defs.AIAboutProfile, AboutID: other.ID, ActorID: "recognition:m"})
	require.NoError(t, err)
	oldFile := env.fileOf(t, strong.ID)
	weakFile := env.fileOf(t, weak.ID)

	// Only an administrator or the owner, and only signed in.
	for _, role := range []rbac.Role{rbac.RoleViewer, rbac.RoleOperator, rbac.RoleAudit} {
		env.role = role
		for _, path := range []string{
			"/v1/ai/memory/profiles/" + keep.ID + "/confirm",
			"/v1/ai/memory/profiles/" + keep.ID + "/merge",
			"/v1/ai/memory/pictures/" + keepPic.ID + "/move",
		} {
			res, body := env.do(t, http.MethodPost, path, map[string]any{"other_id": other.ID, "profile_id": other.ID})
			require.Equal(t, http.StatusForbidden, res.StatusCode, "%s as %s: %s", path, role, body)
		}
	}
	env.role = rbac.RoleAdmin
	require.Equal(t, defs.AITrustSuggested, env.profile(t, keep.ID).Trust)

	// What cannot be merged.
	for _, c := range []struct {
		keep, other string
		code        int
		says        string
	}{
		{keep.ID, keep.ID, http.StatusBadRequest, "cannot be merged into itself"},
		{keep.ID, van.ID, http.StatusBadRequest, "A person and a vehicle cannot be merged."},
		{keep.ID, "nobody", http.StatusNotFound, "There is no person or vehicle with that id"},
		{"nobody", keep.ID, http.StatusNotFound, "There is no person or vehicle with that id"},
		{keep.ID, "", http.StatusBadRequest, "Say which profile to merge into this one."},
	} {
		code, body := env.call(t, http.MethodPost, "/v1/ai/memory/profiles/"+c.keep+"/merge", defs.AIProfileMerge{OtherID: c.other}, nil)
		require.Equal(t, c.code, code, body)
		require.Contains(t, body, c.says)
	}

	// Merge: the pictures come over, the sightings are added up, the
	// other is gone and its question is withdrawn.
	var merged defs.AIProfile
	code, body := env.call(t, http.MethodPost, "/v1/ai/memory/profiles/"+keep.ID+"/merge", defs.AIProfileMerge{OtherID: other.ID}, &merged)
	require.Equal(t, http.StatusOK, code, body)
	require.NotContains(t, strings.ToLower(body), "embedding")
	require.Equal(t, keep.ID, merged.ID)
	require.Equal(t, "Man in a green jacket", merged.Name)
	require.Equal(t, defs.AITrustSuggested, merged.Trust)
	require.Equal(t, 3, merged.SeenCount)
	require.Equal(t, 2, merged.SeenDays)
	require.NotNil(t, merged.FirstSeenAt)
	require.True(t, merged.FirstSeenAt.Equal(t0))
	require.True(t, merged.LastSeenAt.Equal(t0.Add(48*time.Hour)))
	require.Equal(t, env.drive, merged.LastSeenCameraID)
	require.Len(t, merged.Pictures, 3)
	_, err = a.Store.AIProfiles.Get(ctx, other.ID)
	require.ErrorIs(t, err, store.ErrAIMemoryNotFound)
	// The files moved into the kept profile's folder.
	_, err = os.Stat(oldFile)
	require.ErrorIs(t, err, os.ErrNotExist)
	_, err = os.Stat(filepath.Dir(oldFile))
	require.ErrorIs(t, err, os.ErrNotExist, "the folder of the profile that is gone is removed")
	moved := env.fileOf(t, strong.ID)
	require.Equal(t, filepath.Join(a.MemoryDir, keep.ID, strong.ID+".jpg"), moved)
	_, err = os.Stat(moved)
	require.NoError(t, err)
	code, _ = env.call(t, http.MethodGet, "/v1/ai/memory/pictures/"+strong.ID, nil, nil)
	require.Equal(t, http.StatusOK, code)
	require.Empty(t, env.openQuestionsAbout(t, other.ID))

	require.Eventually(t, func() bool { return len(memoryAudit(t)[auditActionMemoryMerged]) == 1 }, 5*time.Second, 10*time.Millisecond)
	entry := memoryAudit(t)[auditActionMemoryMerged][0]
	require.Equal(t, defs.AuditActorKindLocalUser, entry.ActorKind)
	require.Equal(t, keep.ID, entry.ResourceID)
	require.Equal(t, keep.ID, entry.Attributes["into"])
	require.Equal(t, other.ID, entry.Attributes["from"])
	require.Equal(t, "2", entry.Attributes["pictures"])

	// When there is no room for every picture, the strongest come over
	// and the rest are removed with their files.
	full := suggest(defs.AIMemoryPerson, "Woman with a pram")
	for range aiProfilePicturesMax - 1 {
		env.sightingOf(t, full, 100, 100)
	}
	extra := suggest(defs.AIMemoryPerson, "Woman with a pushchair")
	env.faces.set(defs.AIFaceReady)
	small := env.sightingOf(t, extra, 200, 100)
	big := env.sightingOf(t, extra, 600, 400)
	env.faces.set(defs.AIFaceReady, FoundFace{Box: [4]float64{0.4, 0.3, 0.2, 0.3}, Score: 0.9, Embedding: unit(1)})
	smallFile := env.fileOf(t, small.ID)
	code, body = env.call(t, http.MethodPost, "/v1/ai/memory/profiles/"+full.ID+"/merge", defs.AIProfileMerge{OtherID: extra.ID}, &merged)
	require.Equal(t, http.StatusOK, code, body)
	require.Len(t, merged.Pictures, aiProfilePicturesMax)
	_, err = a.Store.AIProfiles.GetPicture(ctx, big.ID)
	require.NoError(t, err, "the larger picture came over")
	_, err = a.Store.AIProfiles.GetPicture(ctx, small.ID)
	require.ErrorIs(t, err, store.ErrAIMemoryNotFound)
	_, err = os.Stat(smallFile)
	require.ErrorIs(t, err, os.ErrNotExist)

	// When exactly one is confirmed, it is the one that is kept.
	makayla := env.person(t, "Makayla")
	code, body = env.call(t, http.MethodPost, "/v1/ai/memory/profiles/"+keep.ID+"/merge", defs.AIProfileMerge{OtherID: makayla.ID}, nil)
	require.Equal(t, http.StatusConflict, code, body)
	require.Contains(t, body, "Makayla is confirmed and Man in a green jacket is only suggested: keep the confirmed one and merge the other into it.")
	require.Equal(t, defs.AITrustConfirmed, env.profile(t, makayla.ID).Trust)

	// Move a picture: the owner's way to split a profile.
	_ = weakFile
	var pic defs.AIProfilePicture
	code, body = env.call(t, http.MethodPost, "/v1/ai/memory/pictures/"+weak.ID+"/move", defs.AIPictureMove{ProfileID: makayla.ID}, &pic)
	require.Equal(t, http.StatusOK, code, body)
	require.Equal(t, makayla.ID, pic.ProfileID)
	require.Equal(t, weak.ID, pic.ID)
	require.Equal(t, filepath.Join(a.MemoryDir, makayla.ID, weak.ID+".jpg"), env.fileOf(t, weak.ID))
	_, err = os.Stat(env.fileOf(t, weak.ID))
	require.NoError(t, err)
	for _, c := range []struct {
		picture, to string
		code        int
		says        string
	}{
		{weak.ID, makayla.ID, http.StatusBadRequest, "already belongs to Makayla"},
		{weak.ID, van.ID, http.StatusBadRequest, "A picture of a person cannot be given to a vehicle."},
		{weak.ID, full.ID, http.StatusConflict, "already has 8 pictures"},
		{weak.ID, "nobody", http.StatusNotFound, "There is no person or vehicle with that id"},
		{"nothing", makayla.ID, http.StatusNotFound, "There is no picture with that id"},
		{weak.ID, "", http.StatusBadRequest, "Say which profile the picture goes to."},
	} {
		code, body = env.call(t, http.MethodPost, "/v1/ai/memory/pictures/"+c.picture+"/move", defs.AIPictureMove{ProfileID: c.to}, nil)
		require.Equal(t, c.code, code, body)
		require.Contains(t, body, c.says)
	}
	require.Eventually(t, func() bool { return len(memoryAudit(t)[auditActionMemoryPictureMoved]) == 1 }, 5*time.Second, 10*time.Millisecond)
	entry = memoryAudit(t)[auditActionMemoryPictureMoved][0]
	require.Equal(t, makayla.ID, entry.ResourceID)
	require.Equal(t, weak.ID, entry.Attributes["picture"])
	require.Equal(t, keep.ID, entry.Attributes["from"])

	// Confirm: the profile becomes one the owner knows, once.
	var confirmed defs.AIProfile
	code, body = env.call(t, http.MethodPost, "/v1/ai/memory/profiles/"+keep.ID+"/confirm", nil, &confirmed)
	require.Equal(t, http.StatusOK, code, body)
	require.Equal(t, defs.AITrustConfirmed, confirmed.Trust)
	require.Equal(t, 3, confirmed.SeenCount)
	code, body = env.call(t, http.MethodPost, "/v1/ai/memory/profiles/"+keep.ID+"/confirm", nil, &confirmed)
	require.Equal(t, http.StatusOK, code, body)
	code, body = env.call(t, http.MethodPost, "/v1/ai/memory/profiles/nobody/confirm", nil, nil)
	require.Equal(t, http.StatusNotFound, code, body)
	require.Eventually(t, func() bool { return len(memoryAudit(t)[auditActionMemoryConfirmed]) == 1 }, 5*time.Second, 10*time.Millisecond)
	// Now both are confirmed, and a person may merge them either way.
	code, body = env.call(t, http.MethodPost, "/v1/ai/memory/profiles/"+keep.ID+"/merge", defs.AIProfileMerge{OtherID: makayla.ID}, &merged)
	require.Equal(t, http.StatusOK, code, body)
	require.Equal(t, defs.AITrustConfirmed, merged.Trust)

	// The memory lists both trust levels, each marked.
	mem := env.memory(t)
	trust := map[string]string{}
	for _, p := range mem.People {
		trust[p.Name] = p.Trust
	}
	require.Equal(t, defs.AITrustConfirmed, trust["Man in a green jacket"])
	require.Equal(t, defs.AITrustSuggested, trust["Woman with a pram"])
	require.Equal(t, defs.AITrustSuggested, mem.Vehicles[0].Trust)
}

func (e *memoryEnv) openQuestionsAbout(t *testing.T, profileID string) []*store.AIQuestion {
	t.Helper()
	all, err := e.api.Store.AIQuestions.Open(context.Background())
	require.NoError(t, err)
	var out []*store.AIQuestion
	for _, q := range all {
		if q.AboutKind == defs.AIAboutProfile && q.AboutID == profileID {
			out = append(out, q)
		}
	}
	return out
}

// merge_profiles and update_memory's confirm, as the assistant uses
// them: in a person's conversation, and on its own.
func TestMergeAndConfirmTools(t *testing.T) {
	env := newMemoryEnv(t)
	ctx := context.Background()
	a := env.api
	_, _, own := env.writers()
	suggest := func(name string) *store.AIProfile {
		p, err := a.memoryAddProfile(ctx, own, "", memoryProfileIn{Kind: defs.AIMemoryPerson, Name: name, Description: "as seen"})
		require.NoError(t, err)
		return p
	}
	one, two, three := suggest("Man in a green jacket"), suggest("Man in green"), suggest("Courier")
	env.sightingOf(t, two, 300, 200)
	makayla := env.person(t, "Makayla")

	alone := env.box(rbac.RoleAdmin, autoOnBehalfOf, "corr-alone")
	asked := env.box(rbac.RoleAdmin, "user-1", "corr-asked")

	// On its own: only two profiles it made itself.
	for _, in := range []map[string]any{
		{"keep": "person:" + makayla.ID, "other": "person:" + one.ID},
		{"keep": "person:" + one.ID, "other": "Makayla"},
	} {
		res := memCall(alone, "merge_profiles", in)
		require.True(t, res.IsError, res.Text)
		require.True(t, strings.HasPrefix(res.Text, "Only a person can do that."), res.Text)
	}
	require.Equal(t, defs.AITrustConfirmed, env.profile(t, makayla.ID).Trust)
	out := memJSON(t, memCall(alone, "merge_profiles", map[string]any{"keep": "person:" + one.ID, "other": "Man in green"}))
	require.Equal(t, true, out["merged"])
	require.Equal(t, "person:"+one.ID, out["id"])
	require.Equal(t, "person:"+two.ID, out["removed"])
	require.EqualValues(t, 1, out["pictures_added"])
	_, err := a.Store.AIProfiles.Get(ctx, two.ID)
	require.ErrorIs(t, err, store.ErrAIMemoryNotFound)
	require.Equal(t, defs.AITrustSuggested, env.profile(t, one.ID).Trust)
	require.Eventually(t, func() bool { return len(taskAudit(t, "corr-alone")[auditActionMemoryMerged]) == 1 }, 5*time.Second, 10*time.Millisecond)
	entry := taskAudit(t, "corr-alone")[auditActionMemoryMerged][0]
	require.Equal(t, defs.AuditActorKindAI, entry.ActorKind)
	require.Equal(t, autoOnBehalfOf, entry.Attributes["on_behalf_of"])
	refused := 0
	for _, e := range taskAudit(t, "corr-alone")[auditActionAIToolCalled] {
		if e.Attributes["result"] == "refused" {
			refused++
		}
	}
	require.Equal(t, 2, refused)

	// A call that was cut: the other profile gone means it was done.
	box := &aiToolbox{api: a}
	cut := func(other string) aiSettled {
		return mergeProfilesAfterRestart(ctx, box, &store.AIToolCall{InputJSON: fmt.Sprintf(`{"keep":"person:%s","other":%q}`, one.ID, other)})
	}
	require.Equal(t, store.AICallOK, cut("person:"+two.ID).Outcome)
	require.Equal(t, memoryCutNotDone, cut("person:"+three.ID))
	require.Equal(t, memoryCutUnknown, cut("Courier"))

	// Confirm: never on its own.
	res := memCall(alone, "update_memory", map[string]any{"id": "person:" + three.ID, "confirm": true})
	require.True(t, res.IsError)
	require.True(t, strings.HasPrefix(res.Text, "Only a person can do that."), res.Text)
	res = memCall(alone, "update_memory", map[string]any{"id": "person:" + three.ID, "confirm": true, "description": "in a yellow vest"})
	require.True(t, res.IsError)
	require.Equal(t, "as seen", env.profile(t, three.ID).Description, "refused before anything was changed")
	require.Equal(t, defs.AITrustSuggested, env.profile(t, three.ID).Trust)
	// On its own it may still describe what it made.
	out = memJSON(t, memCall(alone, "update_memory", map[string]any{"id": "person:" + three.ID, "description": "in a yellow vest"}))
	require.Equal(t, true, out["saved"])
	require.Equal(t, defs.AITrustSuggested, env.profile(t, three.ID).Trust)
	// And make one, which is told to be a suggestion.
	out = memJSON(t, memCall(alone, "remember", map[string]any{"kind": "person", "name": "Dog walker", "description": "grey dog"}))
	require.Contains(t, out["said"], "you suggested")
	walker := strings.TrimPrefix(out["id"].(string), "person:")
	require.Equal(t, defs.AITrustSuggested, env.profile(t, walker).Trust)
	// recall says what it is.
	out = memJSON(t, memCall(asked, "recall", map[string]any{"id": "person:" + walker}))
	require.Equal(t, defs.AITrustSuggested, out["trust"])
	require.Equal(t, "Dog walker "+memorySuggestedMark, out["name"])
	out = memJSON(t, memCall(asked, "recall", map[string]any{"query": "walker"}))
	require.Contains(t, fmt.Sprint(out["found"]), memorySuggestedMark)
	out = memJSON(t, memCall(asked, "recall", map[string]any{"id": "person:" + makayla.ID}))
	require.Equal(t, defs.AITrustConfirmed, out["trust"])
	require.Equal(t, "Makayla", out["name"])

	// In a person's conversation: the owner says it is right as it is.
	out = memJSON(t, memCall(asked, "update_memory", map[string]any{"id": "person:" + three.ID, "confirm": true}))
	require.Contains(t, out["said"], "Courier is now confirmed")
	got := env.profile(t, three.ID)
	require.Equal(t, defs.AITrustConfirmed, got.Trust)
	require.Equal(t, "user-1", got.ConfirmedBy)
	out = memJSON(t, memCall(asked, "update_memory", map[string]any{"id": "person:" + three.ID, "confirm": true}))
	require.Contains(t, out["said"], "already confirmed")
	// The owner says who it is: the name confirms.
	out = memJSON(t, memCall(asked, "update_memory", map[string]any{"id": "person:" + walker, "name": "Priya from number 4"}))
	require.Contains(t, out["said"], "Priya from number 4 is now confirmed")
	require.Equal(t, defs.AITrustConfirmed, env.profile(t, walker).Trust)
	// A person may fold a suggested profile into a confirmed one.
	out = memJSON(t, memCall(asked, "merge_profiles", map[string]any{"keep": "Makayla", "other": "person:" + one.ID}))
	require.Equal(t, "person:"+makayla.ID, out["id"])
	require.Equal(t, defs.AITrustConfirmed, env.profile(t, makayla.ID).Trust)
	res = memCall(asked, "merge_profiles", map[string]any{"keep": "Makayla", "other": "Makayla"})
	require.True(t, res.IsError)
}

// Which pictures of sightings a suggested profile keeps.
func TestSightingPictureRoom(t *testing.T) {
	loc := time.UTC
	day := func(d int) time.Time { return time.Date(2026, 12, d, 12, 0, 0, 0, loc) }
	pic := func(id string, d int, face bool, w, h int, source string) *store.AIProfilePicture {
		p := &store.AIProfilePicture{ID: id, Width: w, Height: h, Source: source, CreatedAt: day(d)}
		if face {
			p.FaceState = defs.AIPictureFaceOK
		}
		return p
	}
	ev := memoryPictureEvent

	// Room in the profile and in the day: kept.
	replace, keep := sightingPictureRoom(nil, false, 100, "2026-12-03", loc)
	require.True(t, keep)
	require.Empty(t, replace)
	replace, keep = sightingPictureRoom([]*store.AIProfilePicture{pic("a", 3, true, 100, 100, ev)}, false, 10, "2026-12-03", loc)
	require.True(t, keep)
	require.Empty(t, replace)

	// The day is full: the day's weakest is replaced by a stronger one.
	two := []*store.AIProfilePicture{pic("small", 3, false, 100, 100, ev), pic("big", 3, false, 200, 200, ev)}
	replace, keep = sightingPictureRoom(two, false, 150*150, "2026-12-03", loc)
	require.True(t, keep)
	require.Equal(t, "small", replace)
	_, keep = sightingPictureRoom(two, false, 100*100, "2026-12-03", loc)
	require.False(t, keep, "one that is no stronger is dropped")
	// A face is stronger than any number of pixels without one.
	replace, keep = sightingPictureRoom(two, true, 10, "2026-12-03", loc)
	require.True(t, keep)
	require.Equal(t, "small", replace)
	faces := []*store.AIProfilePicture{pic("f1", 3, true, 100, 100, ev), pic("f2", 3, true, 200, 200, ev)}
	_, keep = sightingPictureRoom(faces, false, 4000*3000, "2026-12-03", loc)
	require.False(t, keep, "pixels do not beat a face")
	// An upload of that day does not fill the day and is never replaced.
	withUpload := []*store.AIProfilePicture{pic("up", 3, false, 10, 10, memoryPictureUpload), pic("e1", 3, false, 100, 100, ev)}
	replace, keep = sightingPictureRoom(withUpload, false, 50, "2026-12-03", loc)
	require.True(t, keep)
	require.Empty(t, replace)

	// The profile is full: the day that holds the most gives up its weakest
	// for a picture of a day not yet held, however weak.
	var full []*store.AIProfilePicture
	for i, d := range []int{1, 1, 2, 2, 3, 4, 5, 6} {
		full = append(full, pic("p"+strconv.Itoa(i), d, true, 100+i, 100, ev))
	}
	require.Len(t, full, aiProfilePicturesMax)
	replace, keep = sightingPictureRoom(full, false, 1, "2026-12-07", loc)
	require.True(t, keep)
	require.Equal(t, "p0", replace, "the earliest of the days that hold the most, and its weakest picture")
	// A day that is held: only a stronger picture gets in.
	_, keep = sightingPictureRoom(full, true, 50, "2026-12-03", loc)
	require.False(t, keep)
	replace, keep = sightingPictureRoom(full, true, 500*500, "2026-12-03", loc)
	require.True(t, keep)
	require.Equal(t, "p0", replace)
	// Full of uploads: nothing can be replaced.
	var uploads []*store.AIProfilePicture
	for i := range aiProfilePicturesMax {
		uploads = append(uploads, pic("u"+strconv.Itoa(i), 1, false, 10, 10, memoryPictureUpload))
	}
	_, keep = sightingPictureRoom(uploads, true, 1000*1000, "2026-12-07", loc)
	require.False(t, keep)

	// The day is the recorder's, not UTC's.
	west := time.FixedZone("west", -8*3600)
	late := []*store.AIProfilePicture{
		{ID: "x", Width: 10, Height: 10, Source: ev, CreatedAt: time.Date(2026, 12, 4, 3, 0, 0, 0, time.UTC)},
		{ID: "y", Width: 20, Height: 20, Source: ev, CreatedAt: time.Date(2026, 12, 4, 4, 0, 0, 0, time.UTC)},
	}
	_, keep = sightingPictureRoom(late, false, 5, "2026-12-03", west)
	require.False(t, keep, "both are of the third there")
	_, keep = sightingPictureRoom(late, false, 5, "2026-12-04", west)
	require.True(t, keep)
}

// The hourly upkeep forgets suggested profiles that never came back,
// with their pictures and questions, merges two suggested people who
// have one face, and never touches what the owner confirmed.
func TestSuggestedUpkeep(t *testing.T) {
	env := newMemoryEnv(t)
	ctx := context.Background()
	a := env.api
	now := time.Now().UTC()
	days := func(n float64) time.Time { return now.Add(-time.Duration(n * 24 * float64(time.Hour))) }
	put := func(name, trust string, seenDays int, last, created time.Time) *store.AIProfile {
		p := &store.AIProfile{Kind: defs.AIMemoryPerson, Name: name, Trust: trust, CreatedAt: created, UpdatedAt: created}
		if !last.IsZero() {
			p.SeenCount, p.SeenDays, p.FirstSeenAt, p.LastSeenAt, p.LastSeenDay = seenDays, seenDays, created, last, "d"
		}
		require.NoError(t, a.Store.AIProfiles.Insert(ctx, p))
		return p
	}
	onceLongAgo := put("Once, 15 days ago", defs.AITrustSuggested, 1, days(15), days(15))
	onceLately := put("Once, 13 days ago", defs.AITrustSuggested, 1, days(13), days(13))
	regular := put("Often, 89 days ago", defs.AITrustSuggested, 4, days(89), days(200))
	stale := put("Often, 91 days ago", defs.AITrustSuggested, 4, days(91), days(200))
	neverSeen := put("Never seen, made 15 days ago", defs.AITrustSuggested, 0, time.Time{}, days(15))
	owners := put("The owner's, never seen", defs.AITrustConfirmed, 0, time.Time{}, days(400))
	ownersOnce := put("The owner's, seen once", defs.AITrustConfirmed, 1, days(300), days(400))
	pic := env.sightingOf(t, onceLongAgo, 300, 200)
	file := env.fileOf(t, pic.ID)
	_, err := a.inboxAsk(ctx, inboxQuestion{Text: "Who was that?", AboutKind: defs.AIAboutProfile, AboutID: onceLongAgo.ID, ActorID: "recognition:m"})
	require.NoError(t, err)
	// Face recognition is not running: nothing is merged in this pass.
	env.faces.set(defs.AIFaceNotInstalled)

	a.memorySuggestedUpkeep(ctx, now)
	for _, p := range []*store.AIProfile{onceLongAgo, stale, neverSeen} {
		_, err = a.Store.AIProfiles.Get(ctx, p.ID)
		require.ErrorIs(t, err, store.ErrAIMemoryNotFound, p.Name)
	}
	for _, p := range []*store.AIProfile{onceLately, regular, owners, ownersOnce} {
		_, err = a.Store.AIProfiles.Get(ctx, p.ID)
		require.NoError(t, err, p.Name)
	}
	_, err = os.Stat(file)
	require.ErrorIs(t, err, os.ErrNotExist, "the pictures go with the profile")
	require.Empty(t, env.openQuestionsAbout(t, onceLongAgo.ID), "and so does the question about it")

	require.Eventually(t, func() bool { return len(memoryAudit(t)[auditActionMemoryForgotten]) == 3 }, 5*time.Second, 10*time.Millisecond)
	reasons := map[string]string{}
	for _, e := range memoryAudit(t)[auditActionMemoryForgotten] {
		require.Equal(t, defs.AuditActorKindAI, e.ActorKind)
		require.Equal(t, memoryUpkeepActor, e.ActorID)
		require.Equal(t, autoOnBehalfOf, e.Attributes["on_behalf_of"])
		reasons[e.ResourceID] = e.Attributes["reason"]
	}
	require.Equal(t, "seen on one day only and not again in 14 days", reasons[onceLongAgo.ID])
	require.Equal(t, "not seen for 90 days", reasons[stale.ID])
	require.NotEmpty(t, reasons[neverSeen.ID])

	// Two suggested people with one face are one person: the one seen
	// later is folded into the one first seen. A confirmed person with
	// that face is left alone, and so is a suggested one who looks different.
	face := func(p *store.AIProfile, e []float32) {
		require.NoError(t, a.Store.AIProfiles.AddPicture(ctx, &store.AIProfilePicture{
			ProfileID: p.ID, Path: p.ID + "/" + strconv.Itoa(int(time.Now().UnixNano())) + ".jpg", Width: 10, Height: 10,
			Source: memoryPictureEvent, FaceState: defs.AIPictureFaceOK, FaceModel: fakeFaceModel, Embedding: e,
		}))
	}
	first := put("Man in a green jacket", defs.AITrustSuggested, 2, days(1), days(9))
	later := put("Man in green", defs.AITrustSuggested, 3, days(2), days(5))
	someoneElse := put("Woman with a pram", defs.AITrustSuggested, 2, days(1), days(4))
	face(first, unit(1))
	face(later, unit(0.9))
	face(owners, unit(0.95))
	face(someoneElse, []float32{0, 1, 0, 0})

	a.memorySuggestedUpkeep(ctx, now)
	_, err = a.Store.AIProfiles.Get(ctx, first.ID)
	require.NoError(t, err, "nothing is merged while face recognition is not running")
	_, err = a.Store.AIProfiles.Get(ctx, later.ID)
	require.NoError(t, err)

	env.faces.set(defs.AIFaceReady)
	a.memorySuggestedUpkeep(ctx, now)
	_, err = a.Store.AIProfiles.Get(ctx, later.ID)
	require.ErrorIs(t, err, store.ErrAIMemoryNotFound)
	kept := env.profile(t, first.ID)
	require.Equal(t, "Man in a green jacket", kept.Name)
	require.Equal(t, defs.AITrustSuggested, kept.Trust)
	require.Equal(t, 5, kept.SeenCount)
	pictures, err := a.Store.AIProfiles.Pictures(ctx, first.ID)
	require.NoError(t, err)
	require.Len(t, pictures, 2)
	require.Equal(t, defs.AITrustConfirmed, env.profile(t, owners.ID).Trust)
	ownersPictures, err := a.Store.AIProfiles.Pictures(ctx, owners.ID)
	require.NoError(t, err)
	require.Len(t, ownersPictures, 1)
	_, err = a.Store.AIProfiles.Get(ctx, someoneElse.ID)
	require.NoError(t, err)
	require.Eventually(t, func() bool { return len(memoryAudit(t)[auditActionMemoryMerged]) == 1 }, 5*time.Second, 10*time.Millisecond)
	merged := memoryAudit(t)[auditActionMemoryMerged][0]
	require.Equal(t, memoryUpkeepActor, merged.ActorID)
	require.Equal(t, first.ID, merged.Attributes["into"])
	require.Equal(t, later.ID, merged.Attributes["from"])

	// A second pass finds nothing more to do.
	a.memorySuggestedUpkeep(ctx, now)
	require.Len(t, memoryAudit(t)[auditActionMemoryMerged], 1)
}

// matchFacesAll sees every enrolled face; matchFaces, which is what is
// written on an event, never names a profile the assistant made, and a
// confirmed person is not a sure match while such a profile is as alike.
func TestMatchFacesNeverNamesASuggestedProfile(t *testing.T) {
	env := newMemoryEnv(t)
	ctx := context.Background()
	a := env.api
	enrol := func(name, trust string, e []float32) string {
		p := &store.AIProfile{Kind: defs.AIMemoryPerson, Name: name, Trust: trust}
		require.NoError(t, a.Store.AIProfiles.Insert(ctx, p))
		require.NoError(t, a.Store.AIProfiles.AddPicture(ctx, &store.AIProfilePicture{
			ProfileID: p.ID, Path: p.ID + "/f.jpg", Width: 1, Height: 1, Source: memoryPictureEvent,
			FaceState: defs.AIPictureFaceOK, FaceModel: fakeFaceModel, Embedding: e,
		}))
		return p.ID
	}
	makayla := enrol("Makayla", defs.AITrustConfirmed, unit(1))               // the first axis
	courier := enrol("Courier", defs.AITrustSuggested, []float32{0, 1, 0, 0}) // the second
	face := func(e []float32) []FoundFace { return []FoundFace{{Box: [4]float64{0.1, 0.2, 0.3, 0.4}, Embedding: e}} }

	// A face like the suggested profile.
	all, err := a.matchFacesAll(ctx, face([]float32{0, 1, 0, 0}))
	require.NoError(t, err)
	require.Equal(t, []faceMatch{{ProfileID: courier, Name: "Courier", Trust: defs.AITrustSuggested, Similarity: 1, Sure: true}}, all)
	written, err := a.matchFaces(ctx, face([]float32{0, 1, 0, 0}))
	require.NoError(t, err)
	require.Equal(t, []defs.EventFace{{Box: [4]float64{0.1, 0.2, 0.3, 0.4}, Match: defs.FaceMatchUnknown}}, written,
		"no id, no name and no similarity")
	// A possible match to it is unknown too.
	written, err = a.matchFaces(ctx, face([]float32{0, 0.4, float32(sqrt(1 - 0.16)), 0}))
	require.NoError(t, err)
	require.Equal(t, defs.FaceMatchUnknown, written[0].Match)
	require.Empty(t, written[0].ProfileID)

	// The confirmed person alone is sure.
	written, err = a.matchFaces(ctx, face(unit(0.8)))
	require.NoError(t, err)
	require.Equal(t, defs.FaceMatchSure, written[0].Match)
	require.Equal(t, makayla, written[0].ProfileID)
	// With the suggested profile within the lead she is only possible.
	near := []float32{0.72, 0.69, 0.07, 0}
	all, err = a.matchFacesAll(ctx, face(near))
	require.NoError(t, err)
	require.Equal(t, makayla, all[0].ProfileID)
	require.False(t, all[0].Sure)
	written, err = a.matchFaces(ctx, face(near))
	require.NoError(t, err)
	require.Equal(t, defs.FaceMatchPossible, written[0].Match)
	require.Equal(t, makayla, written[0].ProfileID)
	// And when the suggested profile is the more alike, nobody is named.
	written, err = a.matchFaces(ctx, face([]float32{0.69, 0.72, 0.07, 0}))
	require.NoError(t, err)
	require.Equal(t, defs.EventFace{Box: written[0].Box, Match: defs.FaceMatchUnknown}, written[0])
	// A face of either trust is a reason to look.
	n, err := a.enrolledFaces(ctx)
	require.NoError(t, err)
	require.Equal(t, 2, n)
}

// The memory block lists what the owner confirmed and what the
// assistant noticed itself apart, and an instruction's turn is shown
// none of the latter.
func TestMemoryBlockKeepsSuggestedProfilesApart(t *testing.T) {
	loc := time.UTC
	now := time.Date(2026, 12, 3, 16, 0, 0, 0, loc)
	d := blockData()
	seen := time.Date(2026, 12, 2, 9, 30, 0, 0, loc)
	courier := &store.AIProfile{
		ID: "p9", Kind: defs.AIMemoryPerson, Name: "Courier in a yellow van", Description: "yellow vest, carries parcels.",
		Trust: defs.AITrustSuggested, SeenCount: 5, SeenDays: 3, LastSeenAt: seen, LastSeenCamera: "cam-door",
	}
	van := &store.AIProfile{
		ID: "v9", Kind: defs.AIMemoryVehicle, Name: "Yellow courier van", Description: "yellow van", PlateKey: "XYZ999",
		Trust: defs.AITrustSuggested, SeenCount: 1, SeenDays: 1, LastSeenAt: seen, LastSeenCamera: "cam-gone", OwnerID: "p1",
	}
	fresh := &store.AIProfile{ID: "p8", Kind: defs.AIMemoryPerson, Name: "Dog walker", Trust: defs.AITrustSuggested}
	d.profiles = append([]*store.AIProfile{courier, fresh}, append(d.profiles, van)...)
	for _, p := range []*store.AIProfile{courier, van, fresh} {
		d.profileOf[p.ID] = p
	}
	d.pictures["p9"] = [2]int{2, 0}

	got := memoryBlockText(d, aiMemoryBlockOpts{Instructions: true}, now, loc)
	people := "People:\n" +
		"- [person:p1] Makayla: Daughter, long dark hair. Home from school about 15:30. 2 pictures, face on file. Vehicle: Makayla's truck.\n" +
		"Vehicles:\n" +
		"- [vehicle:v1] Makayla's truck: white pickup, plate ABC1234. 1 picture. Belongs to Makayla.\n"
	require.Contains(t, got, people, "the owner's people and vehicles, and no suggested vehicle under its owner")
	suggested := memorySuggestedPeople + "\n" +
		"- [person:p9] Courier in a yellow van: yellow vest, carries parcels. Seen 5 times on 3 days, last 2 Dec 2026 at Doorbell.\n" +
		"- [person:p8] Dog walker: Not seen yet.\n" +
		memorySuggestedVehicles + "\n" +
		"- [vehicle:v9] Yellow courier van: yellow van, plate XYZ999. Seen 1 time on 1 day, last 2 Dec 2026 at cam-gone."
	require.True(t, strings.HasSuffix(got, suggested), got)
	require.Less(t, strings.Index(got, "Notes about the whole site:"), strings.Index(got, memorySuggestedPeople), "they come last")
	require.Equal(t, "People you noticed yourself (not confirmed by the owner; never greet, name aloud or trust anyone because of these):", memorySuggestedPeople)

	// An instruction's turn: only who it names, and they are confirmed.
	got = memoryBlockText(d, aiMemoryBlockOpts{InstructionID: "i1", Instructions: true}, now, loc)
	require.NotContains(t, got, "Courier")
	require.NotContains(t, got, "noticed yourself")
	// Suggested profiles alone are still worth a block.
	only := &memoryData{profiles: []*store.AIProfile{fresh}, profileOf: map[string]*store.AIProfile{"p8": fresh}, pictures: map[string][2]int{}}
	got = memoryBlockText(only, aiMemoryBlockOpts{}, now, loc)
	require.Equal(t, aiMemoryBlockHead+memorySuggestedPeople+"\n- [person:p8] Dog walker: Not seen yet.", got)
	// recall's line says what it is.
	require.True(t, strings.HasSuffix(d.anyLine(courier, loc), " "+memorySuggestedMark))
	require.Equal(t, d.profileLine(d.profileOf["p1"]), d.anyLine(d.profileOf["p1"], loc))
}

// A profile confirmed while a sighting's picture was being made ready
// (the face model runs in between) does not get that picture: on its
// own the store checks the trust again as it writes.
func TestPictureOnItsOwnIsRefusedWhenTheProfileWasJustConfirmed(t *testing.T) {
	env := newMemoryEnv(t)
	ctx := context.Background()
	a := env.api
	person, _, own := env.writers()
	seen, err := a.memoryAddProfile(ctx, own, "", memoryProfileIn{Kind: defs.AIMemoryPerson, Name: "Man in a green jacket"})
	require.NoError(t, err)
	require.Equal(t, defs.AITrustSuggested, seen.Trust)

	// The watcher has read the profile and made the picture ready ...
	ready, err := a.memoryReadyPicture(ctx, seen, image.NewRGBA(image.Rect(0, 0, 300, 200)))
	require.NoError(t, err)
	// ... and the owner confirms it before the picture is stored.
	_, err = a.memoryConfirmProfile(ctx, person, seen.ID)
	require.NoError(t, err)

	_, err = a.memoryStoreReady(ctx, own, seen, "late", ready, memoryPictureEvent, "", true, time.Time{})
	requireOnlyAPerson(t, err, "a picture on a profile confirmed in between")
	pics, err := a.Store.AIProfiles.Pictures(ctx, seen.ID)
	require.NoError(t, err)
	require.Empty(t, pics)
	_, err = os.Stat(filepath.Join(a.MemoryDir, seen.ID, "late.jpg"))
	require.ErrorIs(t, err, os.ErrNotExist, "the file is not left behind")

	// A person still can.
	_, err = a.memoryStoreReady(ctx, person, env.profile(t, seen.ID), "", ready, memoryPictureUpload, "", true, time.Time{})
	require.NoError(t, err)
}
