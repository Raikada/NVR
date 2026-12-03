// Package api: recognising the faces of people on file.
//
// When a person or a doorbell event comes in, the recorder takes the
// camera's full-resolution picture, has the local face model find the
// faces in it and compares them with the faces on file. Everything
// happens on the recorder: no picture and no face leaves it. A face
// nobody matches is kept on the event as a box and nothing else, and so
// is a face that matches a profile the assistant made itself: only a
// person the owner confirmed is named on an event by their face. Who
// such a face is most like is remembered for the look at the person
// (watch_people.go), which may count a sighting from it.
package api //nolint:revive

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/elevate"
	"github.com/bluenviron/mediamtx/internal/events"
	"github.com/bluenviron/mediamtx/internal/logger"
	"github.com/bluenviron/mediamtx/internal/store"
)

// facesWanted says whether there is any point in looking for faces:
// face recognition is running and at least one face is on file, of a
// person the owner confirmed or of one the assistant noticed itself.
// With nobody on file nothing is looked at.
func (a *API) facesWanted(ctx context.Context) bool {
	if a.Faces == nil || a.Store == nil || a.Faces.FaceStatus().State != defs.AIFaceReady {
		return false
	}
	n, err := a.enrolledFaces(ctx)
	return err == nil && n > 0
}

// faceFacts is what a set of faces amounts to: whether one is a sure
// match, and the highest similarity among them.
func faceFacts(faces []defs.EventFace) (sure bool, best float64) {
	for _, f := range faces {
		if f.Match == defs.FaceMatchSure {
			sure = true
		}
		best = max(best, f.Similarity)
	}
	return sure, best
}

// watchFaces looks for the faces of people on file at a person or
// doorbell event, and returns when it is done.
//
// A new event, and one that was just given this type, gets up to
// watchFaceTries looks, and stops as soon as every face found is a sure
// match. A repeat of an event that has no sure face yet gets one more
// look when the last was more than watchFaceAgainAfter ago: someone
// seen far away who then walks up to the door is one event, and the
// later reports are when the face shows. An event never gets more than
// watchFaceTriesMax looks.
func (a *API) watchFaces(ctx context.Context, ev events.Event) {
	if ev.TypeID != elevate.TypePerson && ev.TypeID != eventTypeDoorbell {
		return
	}
	w := a.watch()
	look := w.looksOf(ev.ID)
	if !a.facesWanted(ctx) {
		// No look is due.
		look.firstOver()
		return
	}

	now := w.clock()
	w.mu.Lock()
	if !look.wrote && ev.Recognised != nil && len(ev.Recognised.Faces) > 0 {
		// Looks of before a restart count.
		look.wrote = true
		look.sure, look.best = faceFacts(ev.Recognised.Faces)
	}
	tries := 0
	switch ev.Change {
	case events.Created, events.Upgraded:
		tries = watchFaceTries
	case events.Repeated:
		switch {
		case look.sure:
		case look.tries == 0 && !look.running && !look.wrote:
			// The report of the new event has not been here yet: two
			// reports of one occurrence come moments apart and in any
			// order. The event gets its looks whichever is first.
			tries = watchFaceTries
		case look.last.IsZero() || now.Sub(look.last) > watchFaceAgainAfter:
			tries = 1
		}
	}
	if look.running {
		// The call that is looking honours what this one asked for,
		// and says when the first look is over.
		look.wanted = max(look.wanted, tries)
		w.mu.Unlock()
		return
	}
	if tries == 0 || look.tries >= watchFaceTriesMax {
		w.mu.Unlock()
		// No look is due.
		look.firstOver()
		return
	}
	look.running, look.wanted = true, 0
	w.mu.Unlock()
	defer func() {
		w.mu.Lock()
		look.running = false
		w.mu.Unlock()
		// However the looks ended, nobody waits for the first any longer.
		look.firstOver()
	}()

	for i := 0; ; i++ {
		w.mu.Lock()
		// A new event's report that came while a repeat's look was
		// under way: the event gets its looks all the same.
		if look.wanted > tries {
			tries = look.wanted
		}
		w.mu.Unlock()
		if i >= tries {
			return
		}
		if i > 0 && !watchPause(ctx, w) {
			return
		}
		w.mu.Lock()
		if look.tries >= watchFaceTriesMax {
			w.mu.Unlock()
			return
		}
		look.tries++
		w.mu.Unlock()

		found, allSure := a.faceLook(ctx, &ev, look)
		at := w.clock()
		w.mu.Lock()
		look.last, look.touched = at, at
		w.mu.Unlock()
		look.firstOver()
		if ctx.Err() != nil || (found && allSure) {
			return
		}
	}
}

// watchPause waits the time between two looks; false when ctx ended.
func watchPause(ctx context.Context, w *watchState) bool {
	w.mu.Lock()
	d := w.faceEvery
	w.mu.Unlock()
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// faceTurn takes a camera for one look and returns the release: one
// look at a time per camera, and watchFacesAtOnce cameras at once.
func (w *watchState) faceTurn(ctx context.Context, cameraID string) (release func(), ok bool) {
	w.mu.Lock()
	m := w.cameras[cameraID]
	if m == nil {
		m = &sync.Mutex{}
		w.cameras[cameraID] = m
	}
	w.mu.Unlock()
	m.Lock()
	select {
	case w.slots <- struct{}{}:
	case <-ctx.Done():
		m.Unlock()
		return nil, false
	}
	return func() {
		<-w.slots
		m.Unlock()
	}, true
}

// faceLook is one look at an event's camera. found says whether a face
// was in the picture, allSure whether every face in it is a sure match.
// When the result is better than what the event carries (the first
// one, a sure match where there was none, a higher similarity that
// does not lose a sure match), the
// picture is kept as the event's "face" snapshot, the faces are written
// onto the event, and the standing instructions are looked at.
func (a *API) faceLook(ctx context.Context, ev *events.Event, look *watchLooks) (found, allSure bool) {
	w := a.watch()
	release, ok := w.faceTurn(ctx, ev.CameraID)
	if !ok {
		return false, false
	}
	stored, wrote := func() (*events.Event, bool) {
		defer release()
		raw, err := a.watchPicture(ctx, ev.CameraID)
		if err == nil {
			raw, err = watchFitBytes(raw)
		}
		if err != nil {
			if ctx.Err() == nil {
				a.watchLog(logger.Debug, "no picture of camera %s to look for faces in: %v", ev.CameraID, err)
			}
			return nil, false
		}
		// Where detection sees a person is where a face can be. Its
		// boxes are fractions of the picture, so they fit this one too.
		var regions [][4]float64
		for _, o := range a.watchObjects(ev.CameraID, time.Now(), elevate.TypePerson) {
			if len(regions) == watchFaceRegions {
				break
			}
			regions = append(regions, growBox(o.Box, 0.10))
		}
		faces, err := a.Faces.Faces(ctx, raw, regions)
		if err != nil {
			if ctx.Err() == nil {
				a.watchLog(logger.Debug, "faces could not be looked for at camera %s: %v", ev.CameraID, err)
			}
			return nil, false
		}
		if len(faces) == 0 {
			return nil, false
		}
		all, err := a.matchFacesAll(ctx, faces)
		if err != nil {
			a.watchLog(logger.Warn, "the faces on file could not be read: %v", err)
			return nil, false
		}
		// What goes on the event never names a profile the assistant
		// made itself.
		matched := eventFaces(faces, all)
		found, allSure = true, true
		for _, m := range all {
			if !m.Sure {
				allSure = false
			}
		}
		sure, best := faceFacts(matched)
		w.mu.Lock()
		if faceMatchesBetter(all, look.all) {
			look.all = all
		}
		// A sure match is never given up for a look that has none,
		// however alike that one's best face is.
		better := !look.wrote || (sure && !look.sure) || (sure == look.sure && best > look.best)
		w.mu.Unlock()
		if !better {
			return nil, false
		}

		wctx, cancel := watchWriteCtx(ctx)
		defer cancel()
		// The boxes are fractions of the picture, so they hold for the
		// scaled copy that is kept.
		if kept, kerr := scaleDownJPEG(raw, watchFaceFrameWidth); kerr != nil {
			a.watchLog(logger.Warn, "the picture a face was found in could not be kept for event %s: %v", ev.ID, kerr)
		} else if kerr := a.watchKeepPicture(wctx, ev, faceSnapshotKind, kept); kerr != nil {
			a.watchLog(logger.Warn, "the picture a face was found in could not be kept for event %s: %v", ev.ID, kerr)
		}
		label, score, text := faceStepWords(matched)
		out, err := a.EventsService.Recognise(wctx, ev.ID, events.Recognition{
			Faces: matched,
			Step: defs.EventStep{
				By: defs.EventByFaceRecognition, Said: defs.EventSaidFace,
				Label: label, Score: score, Model: a.Faces.FaceStatus().Model, Text: text,
			},
		})
		if err != nil {
			if !errors.Is(err, store.ErrEventNotFound) {
				a.watchLog(logger.Warn, "a recognised face could not be written onto event %s: %v", ev.ID, err)
			}
			return nil, false
		}
		w.mu.Lock()
		look.wrote = true
		look.sure = look.sure || sure
		look.best = max(look.best, best)
		w.mu.Unlock()
		return out, true
	}()
	if wrote {
		// The first look is over as far as anyone waiting for a name is
		// concerned; an instruction's turn may take much longer.
		look.firstOver()
		a.watchInstructions(ctx, stored, true)
	}
	return found, allSure
}

// bestFaceMatch is the strongest of a look's matches: a sure one before
// a possible one, then the higher similarity. ok is false when no face
// is like anybody.
func bestFaceMatch(all []faceMatch) (best faceMatch, ok bool) {
	for _, m := range all {
		if m.ProfileID == "" {
			continue
		}
		if !ok || (m.Sure && !best.Sure) || (m.Sure == best.Sure && m.Similarity > best.Similarity) {
			best, ok = m, true
		}
	}
	return best, ok
}

// faceMatchesBetter says whether a look's matches tell more than the
// ones kept so far.
func faceMatchesBetter(all, kept []faceMatch) bool {
	a, aok := bestFaceMatch(all)
	b, bok := bestFaceMatch(kept)
	switch {
	case !aok:
		return kept == nil
	case !bok:
		return true
	}
	return (a.Sure && !b.Sure) || (a.Sure == b.Sure && a.Similarity > b.Similarity)
}

// faceStepWords is the trail step of a face look: the name and the
// similarity of the best match, and a plain sentence about every face.
func faceStepWords(faces []defs.EventFace) (label string, score float64, text string) {
	var sure, possible []string
	unknown := 0
	seen := map[string]bool{}
	bestRank := 0
	for _, f := range faces {
		rank := 0
		switch f.Match {
		case defs.FaceMatchSure:
			rank = 2
			if !seen["s"+f.ProfileID] {
				seen["s"+f.ProfileID] = true
				sure = append(sure, oneLine(f.Name)+" (face match)")
			}
		case defs.FaceMatchPossible:
			rank = 1
			if !seen["p"+f.ProfileID] {
				seen["p"+f.ProfileID] = true
				possible = append(possible, "possibly "+oneLine(f.Name))
			}
		default:
			unknown++
		}
		if rank > bestRank || (rank == bestRank && rank > 0 && f.Similarity > score) {
			bestRank, label, score = rank, oneLine(f.Name), f.Similarity
		}
	}
	parts := append(sure, possible...)
	switch {
	case unknown == 1:
		parts = append(parts, "a face that is not on file")
	case unknown > 1:
		parts = append(parts, plural(unknown, "face", "faces")+" that are not on file")
	}
	text = strings.Join(parts, "; ")
	if text != "" {
		text = strings.ToUpper(text[:1]) + text[1:]
	}
	return label, score, text
}

// awaitRecognition returns when the first look for faces at an event
// is over: at once when none is due, and after wait at the latest.
// Smart notifications call it before they read a person or doorbell
// event, so that the decision can say who it is.
func (a *API) awaitRecognition(ctx context.Context, eventID string, wait time.Duration) {
	if eventID == "" || wait <= 0 || !a.facesWanted(ctx) {
		return
	}
	look := a.watch().looksOf(eventID)
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-look.first:
	case <-ctx.Done():
	case <-t.C:
	}
}
