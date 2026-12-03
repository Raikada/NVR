// Package api: keeping the profiles in order.
//
// The assistant makes profiles of people and vehicles by itself
// (watch_people.go). This file is what keeps them from piling up and
// what lets the owner put them right: confirming one, folding two into
// one, giving a picture to another profile, and the hourly upkeep that
// forgets the ones that never came back.
//
// The trust rules are the ones of ai_memory.go: working on its own the
// assistant merges and removes only profiles it suggested, and can
// never confirm one.
package api //nolint:revive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/bluenviron/mediamtx/internal/ai"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/logger"
	"github.com/bluenviron/mediamtx/internal/store"
)

const (
	// aiSuggestedSingleFor: a suggested profile seen on one day only is
	// forgotten when it was not seen again in this long.
	aiSuggestedSingleFor = 14 * 24 * time.Hour
	// aiSuggestedForgetAfter: any suggested profile not seen in this
	// long is forgotten.
	aiSuggestedForgetAfter = 90 * 24 * time.Hour
	// aiSightingPerDay is how many pictures of one calendar day a
	// suggested profile keeps.
	aiSightingPerDay = 2

	// memoryUpkeepActor is the AI actor of the hourly upkeep.
	memoryUpkeepActor = "memory:upkeep"
)

// memoryUpkeepBy is the recorder's own upkeep as a writer.
func memoryUpkeepBy() memoryBy {
	return memoryBy{
		actor: defs.CaseActor{Kind: defs.CaseActorAI, ID: memoryUpkeepActor, Name: aiCaseActorName, OnBehalfOf: autoOnBehalfOf},
		kind:  defs.AuditActorKindAI,
	}
}

// profileLastSeen is when a profile was last seen, or made when it
// never was.
func profileLastSeen(p *store.AIProfile) time.Time {
	if !p.LastSeenAt.IsZero() {
		return p.LastSeenAt
	}
	return p.CreatedAt
}

// profileFirstSeen is when a profile was first seen, or made when it
// never was.
func profileFirstSeen(p *store.AIProfile) time.Time {
	if !p.FirstSeenAt.IsZero() {
		return p.FirstSeenAt
	}
	return p.CreatedAt
}

// memorySuggest makes a suggested profile of someone or something a
// look did not know. When the assistant already keeps
// aiSuggestedPerKind of that kind, the one seen on one day only with
// the oldest last sighting is removed first; when there is none such,
// no profile is made.
func (a *API) memorySuggest(ctx context.Context, by memoryBy, in newProfile) (*store.AIProfile, error) {
	if a.Store == nil {
		return nil, errMemoryUnavailable
	}
	have, err := a.Store.AIProfiles.List(ctx, in.Kind)
	if err != nil {
		return nil, err
	}
	n := 0
	var oldest *store.AIProfile
	for _, p := range have {
		if p.Trust != defs.AITrustSuggested {
			continue
		}
		n++
		if p.SeenDays <= 1 && (oldest == nil || profileLastSeen(p).Before(profileLastSeen(oldest))) {
			oldest = p
		}
	}
	if n >= aiSuggestedPerKind {
		if oldest == nil {
			return nil, memErrf(http.StatusConflict, "You already keep %d %s you noticed yourself, and each has been seen on more than one day.",
				aiSuggestedPerKind, memoryKindWords(in.Kind))
		}
		if _, _, err := a.memoryRemoveProfile(ctx, by, oldest.ID, "made room for someone seen since"); err != nil {
			return nil, err
		}
	}
	return a.memoryAddProfile(ctx, by, "", memoryProfileIn{
		Kind: in.Kind, Name: in.Title, Description: in.Description, Plate: in.Plate,
	})
}

// ---- confirm, merge, move ------------------------------------------------------

// memoryConfirmProfile confirms a suggested profile: from then on it is
// a person or vehicle the owner knows, with every picture it holds at
// that moment. Only a person can, or the assistant when a person asks
// it to in their conversation. A profile that is already confirmed
// stays as it is.
func (a *API) memoryConfirmProfile(ctx context.Context, by memoryBy, id string) (*store.AIProfile, error) {
	if a.Store == nil {
		return nil, errMemoryUnavailable
	}
	if by.onItsOwn() {
		return nil, errMemoryOnlyAPerson
	}
	p, err := a.Store.AIProfiles.Get(ctx, id)
	if err != nil {
		return nil, memoryNotFound(err, "profile")
	}
	if p.Trust != defs.AITrustSuggested {
		return p, nil
	}
	have, err := a.Store.AIProfiles.List(ctx, p.Kind)
	if err != nil {
		return nil, err
	}
	n := 0
	for _, h := range have {
		if h.Trust != defs.AITrustSuggested {
			n++
		}
	}
	if n >= aiProfilesPerKind {
		return nil, memErrf(http.StatusConflict, "There are already %d %s in the assistant's memory. Remove one first.",
			aiProfilesPerKind, memoryKindWords(p.Kind))
	}
	ok, err := a.Store.AIProfiles.Confirm(ctx, id, by.person(), time.Now())
	if err != nil {
		return nil, memoryNotFound(err, "profile")
	}
	if ok {
		pictures, _ := a.Store.AIProfiles.Pictures(ctx, id)
		a.auditMemory(by, auditActionMemoryConfirmed, p.Kind, p.ID, p.Name, map[string]string{"pictures": fmt.Sprint(len(pictures))})
		memoryWithdrawAbout(a, ctx, defs.AIAboutProfile, p.ID, memoryWhyConfirmed)
	}
	out, err := a.Store.AIProfiles.Get(ctx, id)
	if err != nil {
		return nil, memoryNotFound(err, "profile")
	}
	return out, nil
}

// pictureStronger says whether one picture tells more than another: one
// with a face on file is stronger than one without; then more pixels
// is stronger.
func pictureStronger(face bool, pixels int, thanFace bool, thanPixels int) bool {
	if face != thanFace {
		return face
	}
	return pixels > thanPixels
}

func pictureStrength(p *store.AIProfilePicture) (face bool, pixels int) {
	return p.FaceState == defs.AIPictureFaceOK, p.Width * p.Height
}

// memoryMoveFile moves a stored picture's file to another place under
// the memory folder. A file that is not there is not an error: the row
// is what counts, and a row without a file is shown as such.
func (a *API) memoryMoveFile(fromRel, toRel string) error {
	from, to := a.memoryFile(fromRel), a.memoryFile(toRel)
	if from == "" || to == "" {
		return errMemoryNoFolder
	}
	if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
		return err
	}
	if err := os.Rename(from, to); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// memoryMergeProfiles folds other into keep: two profiles that are the
// same person or the same vehicle.
//
// A person, or the assistant in a person's conversation, may merge any
// two of one kind; when exactly one of them is confirmed it must be the
// one kept. Working on its own the assistant merges only two profiles
// it suggested.
//
// Pictures: keep's stay; other's are added, the strongest first, while
// there is room (aiProfilePicturesMax); the rest are removed. Their
// files are moved to keep's folder. Keep's name, words and trust stay;
// the sightings are added up, other's vehicles and standing
// instructions become keep's, and other is removed.
func (a *API) memoryMergeProfiles(ctx context.Context, by memoryBy, keepID, otherID string) (*store.AIProfile, error) {
	if a.Store == nil {
		return nil, errMemoryUnavailable
	}
	if keepID == otherID {
		return nil, memErrf(http.StatusBadRequest, "A profile cannot be merged into itself.")
	}
	keep, err := a.Store.AIProfiles.Get(ctx, keepID)
	if err != nil {
		return nil, memoryNotFound(err, "profile")
	}
	other, err := a.Store.AIProfiles.Get(ctx, otherID)
	if err != nil {
		return nil, memoryNotFound(err, "profile")
	}
	if keep.Kind != other.Kind {
		return nil, memErrf(http.StatusBadRequest, "A person and a vehicle cannot be merged.")
	}
	keepSuggested, otherSuggested := keep.Trust == defs.AITrustSuggested, other.Trust == defs.AITrustSuggested
	switch {
	case by.onItsOwn() && !(keepSuggested && otherSuggested):
		return nil, errMemoryOnlyAPerson
	case keepSuggested && !otherSuggested:
		return nil, memErrf(http.StatusConflict,
			"%s is confirmed and %s is only suggested: keep the confirmed one and merge the other into it.",
			oneLine(other.Name), oneLine(keep.Name))
	}

	keepPics, err := a.Store.AIProfiles.Pictures(ctx, keepID)
	if err != nil {
		return nil, err
	}
	otherPics, err := a.Store.AIProfiles.Pictures(ctx, otherID)
	if err != nil {
		return nil, err
	}
	sort.SliceStable(otherPics, func(i, j int) bool {
		fi, pi := pictureStrength(otherPics[i])
		fj, pj := pictureStrength(otherPics[j])
		return pictureStronger(fi, pi, fj, pj)
	})
	room := max(aiProfilePicturesMax-len(keepPics), 0)
	moved := map[string]string{}
	type move struct{ from, to string }
	var done []move
	undo := func() {
		for _, m := range done {
			_ = a.memoryMoveFile(m.to, m.from)
		}
	}
	for _, pic := range otherPics[:min(room, len(otherPics))] {
		to := keepID + "/" + pic.ID + ".jpg"
		if a.MemoryDir != "" {
			if err := a.memoryMoveFile(pic.Path, to); err != nil {
				undo()
				return nil, err
			}
			done = append(done, move{pic.Path, to})
		}
		moved[pic.ID] = to
	}
	// On its own the store checks both trusts again inside the merge:
	// either profile may have been confirmed since they were read.
	merge := a.Store.AIProfiles.Merge
	if by.onItsOwn() {
		merge = a.Store.AIProfiles.MergeSuggested
	}
	removed, err := merge(ctx, keepID, otherID, moved)
	if err != nil {
		undo()
		if errors.Is(err, store.ErrAIProfileNotSuggested) {
			return nil, errMemoryOnlyAPerson
		}
		if errors.Is(err, store.ErrAIProfileMerge) {
			return nil, memErrf(http.StatusBadRequest, "These two profiles cannot be merged.")
		}
		return nil, memoryNotFound(err, "profile")
	}
	for _, path := range removed {
		a.memoryRemoveFile(path)
	}
	a.memoryRemoveFolder(otherID)
	a.auditMemory(by, auditActionMemoryMerged, keep.Kind, keep.ID, keep.Name, map[string]string{
		"into": keep.ID, "from": other.ID, "pictures": fmt.Sprint(len(moved)), "from_name": cutRunes(oneLine(other.Name), aiMemoryAuditText),
	})
	memoryWithdrawAbout(a, ctx, defs.AIAboutProfile, other.ID, memoryWhyMerged)
	out, err := a.Store.AIProfiles.Get(ctx, keepID)
	if err != nil {
		return nil, memoryNotFound(err, "profile")
	}
	return out, nil
}

// memoryMovePicture gives one picture to another profile of the same
// kind: how the owner splits a profile that mixed two people up. Only a
// person can, or the assistant when a person asks it to.
func (a *API) memoryMovePicture(ctx context.Context, by memoryBy, pictureID, toProfileID string) (*store.AIProfilePicture, error) {
	if a.Store == nil {
		return nil, errMemoryUnavailable
	}
	if by.onItsOwn() {
		return nil, errMemoryOnlyAPerson
	}
	pic, err := a.Store.AIProfiles.GetPicture(ctx, pictureID)
	if err != nil {
		return nil, memoryNotFound(err, "picture")
	}
	from, err := a.Store.AIProfiles.Get(ctx, pic.ProfileID)
	if err != nil {
		return nil, memoryNotFound(err, "profile")
	}
	to, err := a.Store.AIProfiles.Get(ctx, toProfileID)
	if err != nil {
		return nil, memoryNotFound(err, "profile")
	}
	switch {
	case to.ID == from.ID:
		return nil, memErrf(http.StatusBadRequest, "The picture already belongs to %s.", oneLine(to.Name))
	case to.Kind != from.Kind:
		return nil, memErrf(http.StatusBadRequest, "A picture of a %s cannot be given to a %s.", from.Kind, to.Kind)
	}
	have, err := a.Store.AIProfiles.Pictures(ctx, to.ID)
	if err != nil {
		return nil, err
	}
	if len(have) >= aiProfilePicturesMax {
		return nil, memErrf(http.StatusConflict, "%s already has %d pictures. Remove one first.", to.Name, aiProfilePicturesMax)
	}
	newPath := to.ID + "/" + pic.ID + ".jpg"
	if a.MemoryDir != "" {
		if err := a.memoryMoveFile(pic.Path, newPath); err != nil {
			return nil, err
		}
	}
	if err := a.Store.AIProfiles.MovePicture(ctx, pic.ID, to.ID, newPath); err != nil {
		if a.MemoryDir != "" {
			_ = a.memoryMoveFile(newPath, pic.Path)
		}
		return nil, memoryNotFound(err, "picture")
	}
	a.memoryRemoveFolder(from.ID)
	a.auditMemory(by, auditActionMemoryPictureMoved, to.Kind, to.ID, to.Name, map[string]string{
		"picture": pic.ID, "from": from.ID,
	})
	out, err := a.Store.AIProfiles.GetPicture(ctx, pic.ID)
	if err != nil {
		return nil, memoryNotFound(err, "picture")
	}
	out.Embedding = nil
	return out, nil
}

// ---- which sighting pictures stay ----------------------------------------------

// sightingPictureRoom decides what becomes of a new picture of a
// sighting, so that a suggested profile keeps its clearest pictures and
// ones from different days. It is pure. keep says whether the picture
// is kept; replaceID is the picture it takes the place of, if any.
//
// A picture with a face on file is stronger than one without; then more
// pixels is stronger. At most aiSightingPerDay sighting pictures are
// kept from one calendar day. With room in the profile and in the day,
// the picture is kept. When the day is full it replaces that day's
// weakest if it is stronger, and is dropped otherwise. When the profile
// is full (aiProfilePicturesMax) it replaces the weakest picture of the
// day that holds the most, if it is stronger or is from a day not yet
// held, and is dropped otherwise. Only a picture of a sighting (source
// "event") is ever replaced; an upload never is.
func sightingPictureRoom(
	have []*store.AIProfilePicture, newFace bool, newPixels int, newDay string, loc *time.Location,
) (replaceID string, keep bool) {
	if loc == nil {
		loc = time.Local
	}
	byDay := map[string][]*store.AIProfilePicture{}
	var days []string
	for _, p := range have {
		if p.Source != memoryPictureEvent {
			continue
		}
		day := p.CreatedAt.In(loc).Format("2006-01-02")
		if byDay[day] == nil {
			days = append(days, day)
		}
		byDay[day] = append(byDay[day], p)
	}
	weakest := func(list []*store.AIProfilePicture) *store.AIProfilePicture {
		var w *store.AIProfilePicture
		for _, p := range list {
			if w == nil {
				w = p
				continue
			}
			pf, pp := pictureStrength(p)
			wf, wp := pictureStrength(w)
			if pictureStronger(wf, wp, pf, pp) {
				w = p
			}
		}
		return w
	}
	stronger := func(than *store.AIProfilePicture) bool {
		f, px := pictureStrength(than)
		return pictureStronger(newFace, newPixels, f, px)
	}

	today := byDay[newDay]
	if len(today) >= aiSightingPerDay {
		if w := weakest(today); stronger(w) {
			return w.ID, true
		}
		return "", false
	}
	if len(have) < aiProfilePicturesMax {
		return "", true
	}
	// The profile is full: the day that holds the most gives one up.
	sort.Strings(days)
	most := ""
	for _, day := range days {
		if most == "" || len(byDay[day]) > len(byDay[most]) {
			most = day
		}
	}
	if most == "" {
		return "", false
	}
	if w := weakest(byDay[most]); len(today) == 0 || stronger(w) {
		return w.ID, true
	}
	return "", false
}

// ---- upkeep --------------------------------------------------------------------

// memorySuggestedUpkeep tidies the profiles the assistant made itself.
// RunMemoryUpkeep runs it at start and every hour. It never touches a
// profile the owner confirmed.
//
//  1. A suggested profile seen on one day only and not since
//     aiSuggestedSingleFor is removed with its pictures, and so is any
//     suggested profile not seen for aiSuggestedForgetAfter.
//  2. While the face model is ready, two suggested people whose faces
//     on file are a sure match are one person: the one seen later is
//     folded into the one first seen.
func (a *API) memorySuggestedUpkeep(ctx context.Context, now time.Time) {
	if a.Store == nil {
		return
	}
	by := memoryUpkeepBy()
	old, err := a.Store.AIProfiles.SuggestedSeenBefore(ctx, now.Add(-aiSuggestedSingleFor))
	if err != nil {
		a.Log(logger.Warn, "assistant memory: the profiles the assistant made could not be read for upkeep: %v", err)
		return
	}
	for _, p := range old {
		if ctx.Err() != nil {
			return
		}
		reason := ""
		switch {
		case now.Sub(profileLastSeen(p)) > aiSuggestedForgetAfter:
			reason = "not seen for 90 days"
		case p.SeenDays <= 1:
			reason = "seen on one day only and not again in 14 days"
		default:
			continue
		}
		if _, _, err := a.memoryRemoveProfile(ctx, by, p.ID, reason); err != nil {
			a.Log(logger.Warn, "assistant memory: a profile the assistant made could not be removed: %v", err)
		}
	}

	st := a.faceStatus()
	if st.State != defs.AIFaceReady || st.Model == "" {
		return
	}
	// One merge changes who is alike whom, so the faces are read again
	// after each; there can be no more merges than profiles.
	for range aiSuggestedPerKind {
		if ctx.Err() != nil {
			return
		}
		keepID, otherID, ok := a.suggestedSameFace(ctx, st.Model)
		if !ok {
			return
		}
		if _, err := a.memoryMergeProfiles(ctx, by, keepID, otherID); err != nil {
			a.Log(logger.Warn, "assistant memory: two profiles of one person could not be merged: %v", err)
			return
		}
	}
}

// suggestedSameFace finds two suggested people whose faces on file are
// a sure match: keep is the one first seen, other the one seen later.
func (a *API) suggestedSameFace(ctx context.Context, model string) (keepID, otherID string, ok bool) {
	enrolled, err := a.Store.AIProfiles.FaceEmbeddings(ctx, model)
	if err != nil {
		return "", "", false
	}
	faces := map[string][][]float32{}
	var ids []string
	for _, e := range enrolled {
		if e.Trust != defs.AITrustSuggested {
			continue
		}
		if faces[e.ProfileID] == nil {
			ids = append(ids, e.ProfileID)
		}
		faces[e.ProfileID] = append(faces[e.ProfileID], e.Embedding)
	}
	sort.Strings(ids)
	for i, x := range ids {
		for _, y := range ids[i+1:] {
			best := 0.0
			for _, fx := range faces[x] {
				for _, fy := range faces[y] {
					best = max(best, faceSimilarity(fx, fy))
				}
			}
			if best < faceMatchSure {
				continue
			}
			px, err := a.Store.AIProfiles.Get(ctx, x)
			if err != nil {
				continue
			}
			py, err := a.Store.AIProfiles.Get(ctx, y)
			if err != nil {
				continue
			}
			if profileFirstSeen(py).Before(profileFirstSeen(px)) {
				return y, x, true
			}
			return x, y, true
		}
	}
	return "", "", false
}

// ---- the merge_profiles tool ---------------------------------------------------

func toolMergeProfiles(ctx context.Context, t *aiToolbox, in json.RawMessage) (ai.ToolResult, map[string]string, error) {
	var args struct {
		Keep  string `json:"keep"`
		Other string `json:"other"`
	}
	if err := decodeToolInput(in, &args); err != nil {
		return ai.ToolResult{}, nil, err
	}
	attrs := map[string]string{"keep": args.Keep, "other": args.Other}
	a := t.api
	if a.Store == nil {
		return ai.ToolResult{}, attrs, errMemoryUnavailable
	}
	keep, err := t.memoryProfileNamed(ctx, args.Keep)
	if err != nil {
		return ai.ToolResult{}, attrs, err
	}
	other, err := t.memoryProfileNamed(ctx, args.Other)
	if err != nil {
		return ai.ToolResult{}, attrs, err
	}
	attrs["kind"] = keep.Kind
	before, _ := a.Store.AIProfiles.Pictures(ctx, keep.ID)
	merged, err := a.memoryMergeProfiles(ctx, t.memoryBy(), keep.ID, other.ID)
	if err != nil {
		var me *memoryError
		if errors.As(err, &me) && me == errMemoryOnlyAPerson {
			attrs["result"] = "refused"
		}
		return ai.ToolResult{}, attrs, err
	}
	after, _ := a.Store.AIProfiles.Pictures(ctx, merged.ID)
	return ai.ToolResult{
		Text: toJSONText(map[string]any{
			"id": merged.Kind + ":" + merged.ID, "merged": true, "removed": other.Kind + ":" + other.ID,
			"pictures_added": max(len(after)-len(before), 0), "pictures": len(after),
			"said": oneLine(other.Name) + " is now part of " + oneLine(merged.Name) + ".",
		}),
		Summary: "Merged " + oneLine(other.Name) + " into " + oneLine(merged.Name),
	}, attrs, nil
}

// mergeProfilesAfterRestart: other gone means done.
func mergeProfilesAfterRestart(ctx context.Context, t *aiToolbox, c *store.AIToolCall) aiSettled {
	var args struct {
		Keep  string `json:"keep"`
		Other string `json:"other"`
	}
	if t.api.Store == nil || decodeToolInput(json.RawMessage(c.InputJSON), &args) != nil {
		return memoryCutNotDone
	}
	kind, id, err := memoryParseID(args.Other)
	if err != nil || (kind != defs.AIMemoryPerson && kind != defs.AIMemoryVehicle) {
		// Given by name: whether it is gone cannot be told from a name.
		return memoryCutUnknown
	}
	_, err = t.api.Store.AIProfiles.Get(ctx, id)
	switch {
	case errors.Is(err, store.ErrAIMemoryNotFound):
		return aiSettled{Text: "Done: the two profiles are one now.", Outcome: store.AICallOK}
	case err == nil:
		return memoryCutNotDone
	}
	return memoryCutUnknown
}
