package store

import (
	"context"
	"errors"
	"math"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/pressly/goose/v3"
)

func memT(sec int) time.Time {
	return time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC).Add(time.Duration(sec) * time.Second)
}

func noteTexts(notes []*AINote) string {
	var out []string
	for _, n := range notes {
		out = append(out, n.Text)
	}
	return strings.Join(out, " | ")
}

func TestAINotes(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	cam := newCamera("mem-cam")
	mustInsertCamera(t, s, cam)

	site := &AINote{
		ID: "n-site", Text: "The gate is locked at night.", Source: "person",
		WrittenBy: `{"kind":"user","id":"u1","name":"Ethan"}`, CreatedAt: memT(0), UpdatedAt: memT(0),
	}
	camNote := &AINote{ID: "n-cam", CameraID: cam.ID, Text: "The courier comes around ten.", Source: "person", CreatedAt: memT(1), UpdatedAt: memT(1)}
	learned := &AINote{ID: "n-learned", CameraID: cam.ID, Text: "A grey cat crosses most mornings.", Source: "assistant", CreatedAt: memT(2), UpdatedAt: memT(2)}
	for _, n := range []*AINote{site, camNote, learned} {
		if err := s.AINotes.Insert(ctx, n); err != nil {
			t.Fatalf("insert %s: %v", n.ID, err)
		}
	}
	// An id and the times are made up when left out.
	auto := &AINote{Text: "made up", Source: "person"}
	if err := s.AINotes.Insert(ctx, auto); err != nil || auto.ID == "" || auto.CreatedAt.IsZero() || !auto.UpdatedAt.Equal(auto.CreatedAt) {
		t.Fatalf("insert without id: %+v err %v", auto, err)
	}
	if err := s.AINotes.Delete(ctx, auto.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	// A note must be about a camera that exists, and from a known source.
	if err := s.AINotes.Insert(ctx, &AINote{ID: "bad-cam", CameraID: "nope", Text: "x", Source: "person"}); err == nil {
		t.Fatal("a note about a camera that does not exist was stored")
	}
	if err := s.AINotes.Insert(ctx, &AINote{ID: "bad-src", Text: "x", Source: "robot"}); err == nil {
		t.Fatal("a note from an unknown source was stored")
	}

	got, err := s.AINotes.Get(ctx, "n-site")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.CameraID != "" || got.Text != site.Text || got.Source != "person" || got.WrittenBy != site.WrittenBy ||
		!got.CreatedAt.Equal(memT(0)) || !got.UpdatedAt.Equal(memT(0)) {
		t.Fatalf("got %+v", got)
	}
	if got, _ := s.AINotes.Get(ctx, "n-cam"); got == nil || got.CameraID != cam.ID || got.WrittenBy != "{}" {
		t.Fatalf("camera note: %+v", got)
	}
	if _, err := s.AINotes.Get(ctx, "missing"); !errors.Is(err, ErrAIMemoryNotFound) {
		t.Fatalf("get missing: %v", err)
	}

	all, err := s.AINotes.List(ctx)
	if err != nil || noteTexts(all) != learned.Text+" | "+camNote.Text+" | "+site.Text {
		t.Fatalf("list, newest updated first: %q err %v", noteTexts(all), err)
	}
	for _, c := range []struct{ camera, source, want string }{
		{"", "person", site.Text},
		{"", "assistant", ""},
		{"", "", site.Text},
		{cam.ID, "person", camNote.Text},
		{cam.ID, "assistant", learned.Text},
		{cam.ID, "", camNote.Text + " | " + learned.Text},
	} {
		list, err := s.AINotes.ListScope(ctx, c.camera, c.source)
		if err != nil || noteTexts(list) != c.want {
			t.Fatalf("scope %q/%q: %q, want %q (err %v)", c.camera, c.source, noteTexts(list), c.want, err)
		}
		if list == nil {
			t.Fatalf("scope %q/%q: the list is nil", c.camera, c.source)
		}
	}

	// Update moves a note to the whole site and changes its text.
	camNote.Text, camNote.CameraID = "The courier comes around eleven.", ""
	if err := s.AINotes.Update(ctx, camNote); err != nil {
		t.Fatalf("update: %v", err)
	}
	got, _ = s.AINotes.Get(ctx, "n-cam")
	if got.Text != camNote.Text || got.CameraID != "" || !got.UpdatedAt.After(memT(1)) || !got.CreatedAt.Equal(memT(1)) || got.Source != "person" {
		t.Fatalf("after update: %+v", got)
	}
	if err := s.AINotes.Update(ctx, &AINote{ID: "missing", Text: "x"}); !errors.Is(err, ErrAIMemoryNotFound) {
		t.Fatalf("update missing: %v", err)
	}

	// Consolidation: the learned notes of one scope are swapped, and
	// nothing else is touched.
	if err := s.AINotes.Insert(ctx, &AINote{ID: "n-learned-2", CameraID: cam.ID, Text: "second learned", Source: "assistant", CreatedAt: memT(3), UpdatedAt: memT(3)}); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if err := s.AINotes.Insert(ctx, &AINote{ID: "n-site-learned", Text: "site learned", Source: "assistant", CreatedAt: memT(4), UpdatedAt: memT(4)}); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if err := s.AINotes.Insert(ctx, &AINote{ID: "n-cam-told", CameraID: cam.ID, Text: "told about the camera", Source: "person", CreatedAt: memT(5), UpdatedAt: memT(5)}); err != nil {
		t.Fatalf("insert: %v", err)
	}
	merged := []*AINote{{Text: "A grey cat and a fox pass in the mornings.", Source: "person", CameraID: "other", CreatedAt: memT(6), UpdatedAt: memT(6)}}
	if err := s.AINotes.ReplaceLearned(ctx, cam.ID, merged); err != nil {
		t.Fatalf("replace learned: %v", err)
	}
	list, _ := s.AINotes.ListScope(ctx, cam.ID, "assistant")
	if len(list) != 1 || list[0].Text != merged[0].Text || list[0].Source != "assistant" || list[0].CameraID != cam.ID || list[0].ID == "" {
		t.Fatalf("learned notes of the camera after consolidation: %q", noteTexts(list))
	}
	if list, _ := s.AINotes.ListScope(ctx, cam.ID, "person"); noteTexts(list) != "told about the camera" {
		t.Fatalf("told notes of the camera: %q", noteTexts(list))
	}
	if list, _ := s.AINotes.ListScope(ctx, "", "assistant"); noteTexts(list) != "site learned" {
		t.Fatalf("learned notes of the site: %q", noteTexts(list))
	}
	// A replacement that cannot be stored changes nothing.
	bad := []*AINote{{ID: "dup", Text: "one"}, {ID: "dup", Text: "two"}}
	if err := s.AINotes.ReplaceLearned(ctx, cam.ID, bad); err == nil {
		t.Fatal("two notes with one id were stored")
	}
	if list, _ := s.AINotes.ListScope(ctx, cam.ID, "assistant"); noteTexts(list) != merged[0].Text {
		t.Fatalf("a failed consolidation changed the notes: %q", noteTexts(list))
	}
	// Replacing with nothing empties the scope.
	if err := s.AINotes.ReplaceLearned(ctx, "", nil); err != nil {
		t.Fatalf("replace with nothing: %v", err)
	}
	if list, _ := s.AINotes.ListScope(ctx, "", "assistant"); len(list) != 0 {
		t.Fatalf("site learned notes: %q", noteTexts(list))
	}

	if err := s.AINotes.Delete(ctx, "n-site"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if err := s.AINotes.Delete(ctx, "n-site"); !errors.Is(err, ErrAIMemoryNotFound) {
		t.Fatalf("delete twice: %v", err)
	}
	// A camera's notes go with the camera.
	if err := s.Cameras.Delete(ctx, cam.ID); err != nil {
		t.Fatalf("delete camera: %v", err)
	}
	all, _ = s.AINotes.List(ctx)
	if noteTexts(all) != camNote.Text {
		t.Fatalf("after the camera was removed: %q", noteTexts(all))
	}
}

func unit(n int, hot int) []float32 {
	v := make([]float32, n)
	v[hot] = 1
	return v
}

func TestAIProfiles(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()

	mak := &AIProfile{
		ID: "p-mak", Kind: "person", Name: "Makayla", Description: "Tall, dark hair.", Notes: "Lives here.",
		WrittenBy: `{"kind":"user","id":"u1","name":"Ethan"}`, CreatedAt: memT(0), UpdatedAt: memT(0),
	}
	truck := &AIProfile{
		ID: "v-truck", Kind: "vehicle", Name: "Makayla's truck", Description: "White pickup.",
		OwnerID: "p-mak", Plate: "abc 1234", PlateKey: "ABC1234", CreatedAt: memT(1), UpdatedAt: memT(1),
	}
	ann := &AIProfile{ID: "p-ann", Kind: "person", Name: "Ann", CreatedAt: memT(2), UpdatedAt: memT(2)}
	for _, p := range []*AIProfile{mak, truck, ann} {
		if err := s.AIProfiles.Insert(ctx, p); err != nil {
			t.Fatalf("insert %s: %v", p.ID, err)
		}
	}
	// A name is taken per kind, whatever the case.
	if err := s.AIProfiles.Insert(ctx, &AIProfile{ID: "p-mak2", Kind: "person", Name: "MAKAYLA"}); !errors.Is(err, ErrAIProfileExists) {
		t.Fatalf("same name in another case: %v", err)
	}
	sameName := &AIProfile{Kind: "vehicle", Name: "Makayla"}
	if err := s.AIProfiles.Insert(ctx, sameName); err != nil || sameName.ID == "" {
		t.Fatalf("a vehicle may have a person's name: %v", err)
	}
	// An owner that does not exist and an unknown kind are refused, and
	// not as "the name is taken".
	if err := s.AIProfiles.Insert(ctx, &AIProfile{ID: "v-x", Kind: "vehicle", Name: "X", OwnerID: "nobody"}); err == nil || errors.Is(err, ErrAIProfileExists) {
		t.Fatalf("owner that does not exist: %v", err)
	}
	if err := s.AIProfiles.Insert(ctx, &AIProfile{ID: "b-x", Kind: "boat", Name: "X"}); err == nil || errors.Is(err, ErrAIProfileExists) {
		t.Fatalf("unknown kind: %v", err)
	}

	got, err := s.AIProfiles.Get(ctx, "v-truck")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	want := *truck
	want.WrittenBy = "{}"
	if !reflect.DeepEqual(*got, want) {
		t.Fatalf("got  %+v\nwant %+v", *got, want)
	}
	if _, err := s.AIProfiles.Get(ctx, "missing"); !errors.Is(err, ErrAIMemoryNotFound) {
		t.Fatalf("get missing: %v", err)
	}

	names := func(kind string) string {
		list, err := s.AIProfiles.List(ctx, kind)
		if err != nil {
			t.Fatalf("list %q: %v", kind, err)
		}
		var out []string
		for _, p := range list {
			out = append(out, p.Name)
		}
		return strings.Join(out, ", ")
	}
	if got := names("person"); got != "Ann, Makayla" {
		t.Fatalf("people: %s", got)
	}
	if got := names("vehicle"); got != "Makayla, Makayla's truck" {
		t.Fatalf("vehicles: %s", got)
	}
	if got := names(""); got != "Ann, Makayla, Makayla, Makayla's truck" {
		t.Fatalf("all: %s", got)
	}

	ann.Name, ann.Description, ann.Notes = "makayla", "d", "n"
	if err := s.AIProfiles.Update(ctx, ann); !errors.Is(err, ErrAIProfileExists) {
		t.Fatalf("rename onto a taken name: %v", err)
	}
	ann.Name = "Anna"
	if err := s.AIProfiles.Update(ctx, ann); err != nil {
		t.Fatalf("update: %v", err)
	}
	truck.OwnerID, truck.Plate, truck.PlateKey, truck.Kind = "p-ann", "XYZ-9", "XYZ9", "person"
	if err := s.AIProfiles.Update(ctx, truck); err != nil {
		t.Fatalf("update truck: %v", err)
	}
	got, _ = s.AIProfiles.Get(ctx, "v-truck")
	if got.OwnerID != "p-ann" || got.Plate != "XYZ-9" || got.PlateKey != "XYZ9" || got.Kind != "vehicle" ||
		!got.UpdatedAt.After(memT(1)) || !got.CreatedAt.Equal(memT(1)) {
		t.Fatalf("truck after update: %+v", got)
	}
	if err := s.AIProfiles.Update(ctx, &AIProfile{ID: "missing", Name: "x"}); !errors.Is(err, ErrAIMemoryNotFound) {
		t.Fatalf("update missing: %v", err)
	}
	// Renaming to its own name in another case is not a clash.
	ann.Name = "ANNA"
	if err := s.AIProfiles.Update(ctx, ann); err != nil {
		t.Fatalf("change the case of its own name: %v", err)
	}
}

func TestAIProfilePictures(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	for _, p := range []*AIProfile{
		{ID: "p-mak", Kind: "person", Name: "Makayla"},
		{ID: "p-ann", Kind: "person", Name: "Ann"},
		{ID: "v-truck", Kind: "vehicle", Name: "Truck", OwnerID: "p-mak"},
	} {
		if err := s.AIProfiles.Insert(ctx, p); err != nil {
			t.Fatalf("insert %s: %v", p.ID, err)
		}
	}
	e0, e1 := unit(128, 0), unit(128, 1)
	pics := []*AIProfilePicture{
		{ID: "pic-ok", ProfileID: "p-mak", Path: "p-mak/pic-ok.jpg", Width: 800, Height: 600, SizeBytes: 12345, Source: "upload", FaceState: "ok", FaceModel: "sface_2021dec", Embedding: e0, CreatedAt: memT(0)},
		{ID: "pic-pending", ProfileID: "p-mak", Path: "p-mak/pic-pending.jpg", Width: 10, Height: 20, SizeBytes: 5, Source: "event", EventID: "ev-1", FaceState: "pending", Embedding: e1, CreatedAt: memT(1)},
		{ID: "pic-none", ProfileID: "p-ann", Path: "p-ann/pic-none.jpg", Width: 1, Height: 1, SizeBytes: 1, Source: "upload", FaceState: "no_face", FaceModel: "sface_2021dec", CreatedAt: memT(2)},
		{ID: "pic-old", ProfileID: "p-ann", Path: "p-ann/pic-old.jpg", Width: 1, Height: 1, SizeBytes: 1, Source: "upload", FaceState: "ok", FaceModel: "older_model", Embedding: e1, CreatedAt: memT(3)},
		{ID: "pic-truck", ProfileID: "v-truck", Path: "v-truck/pic-truck.jpg", Width: 1280, Height: 720, SizeBytes: 99, Source: "upload", CreatedAt: memT(4)},
	}
	for _, p := range pics {
		if err := s.AIProfiles.AddPicture(ctx, p); err != nil {
			t.Fatalf("add %s: %v", p.ID, err)
		}
	}
	if err := s.AIProfiles.AddPicture(ctx, &AIProfilePicture{ProfileID: "nobody", Path: "x", Source: "upload"}); !errors.Is(err, ErrAIMemoryNotFound) {
		t.Fatalf("a picture of a profile that does not exist: %v", err)
	}
	if err := s.AIProfiles.AddPicture(ctx, &AIProfilePicture{ProfileID: "p-mak", Path: "x", Source: "upload", FaceState: "maybe"}); err == nil {
		t.Fatal("an unknown face state was stored")
	}

	got, err := s.AIProfiles.GetPicture(ctx, "pic-ok")
	if err != nil {
		t.Fatalf("get picture: %v", err)
	}
	if !reflect.DeepEqual(got, pics[0]) {
		t.Fatalf("got  %+v\nwant %+v", got, pics[0])
	}
	// An embedding is kept only for a face that is on file.
	if got, _ := s.AIProfiles.GetPicture(ctx, "pic-pending"); got == nil || got.Embedding != nil || got.EventID != "ev-1" || got.Source != "event" {
		t.Fatalf("pending picture: %+v", got)
	}
	if _, err := s.AIProfiles.GetPicture(ctx, "missing"); !errors.Is(err, ErrAIMemoryNotFound) {
		t.Fatalf("get missing picture: %v", err)
	}

	ids := func(list []*AIProfilePicture) string {
		var out []string
		for _, p := range list {
			out = append(out, p.ID)
		}
		return strings.Join(out, " ")
	}
	list, err := s.AIProfiles.Pictures(ctx, "p-mak")
	if err != nil || ids(list) != "pic-ok pic-pending" || list[0].Embedding == nil {
		t.Fatalf("pictures of Makayla: %s err %v", ids(list), err)
	}
	if list, _ := s.AIProfiles.Pictures(ctx, "nobody"); list == nil || len(list) != 0 {
		t.Fatalf("pictures of nobody: %v", list)
	}
	all, err := s.AIProfiles.AllPictures(ctx)
	if err != nil || ids(all) != "pic-ok pic-pending pic-none pic-old pic-truck" {
		t.Fatalf("all pictures: %s err %v", ids(all), err)
	}
	for _, p := range all {
		if p.Embedding != nil {
			t.Fatalf("AllPictures gave an embedding for %s", p.ID)
		}
	}

	faces, err := s.AIProfiles.FaceEmbeddings(ctx, "sface_2021dec")
	if err != nil || len(faces) != 1 {
		t.Fatalf("faces on file: %d err %v", len(faces), err)
	}
	if f := faces[0]; f.ProfileID != "p-mak" || f.ProfileName != "Makayla" || f.PictureID != "pic-ok" || !reflect.DeepEqual(f.Embedding, e0) {
		t.Fatalf("face on file: %+v", f)
	}
	if faces, err := s.AIProfiles.FaceEmbeddings(ctx, "no_such_model"); err != nil || faces == nil || len(faces) != 0 {
		t.Fatalf("faces under another model: %v err %v", faces, err)
	}

	// Still to look at: the pending one, and those another model looked
	// at. Never a vehicle's picture.
	pending, err := s.AIProfiles.PendingFacePictures(ctx, "sface_2021dec")
	if err != nil || ids(pending) != "pic-pending pic-old" {
		t.Fatalf("pending: %s err %v", ids(pending), err)
	}
	if pending, _ := s.AIProfiles.PendingFacePictures(ctx, "newer_model"); ids(pending) != "pic-ok pic-pending pic-none pic-old" {
		t.Fatalf("pending under a newer model: %s", ids(pending))
	}

	if err := s.AIProfiles.SetPictureFace(ctx, "pic-pending", "ok", "sface_2021dec", e1); err != nil {
		t.Fatalf("set face: %v", err)
	}
	if err := s.AIProfiles.SetPictureFace(ctx, "pic-old", "no_face", "sface_2021dec", e1); err != nil {
		t.Fatalf("set no face: %v", err)
	}
	if got, _ := s.AIProfiles.GetPicture(ctx, "pic-old"); got.FaceState != "no_face" || got.FaceModel != "sface_2021dec" || got.Embedding != nil {
		t.Fatalf("a picture without a face keeps no embedding: %+v", got)
	}
	var blobs int
	if err := s.DB.QueryRow(`SELECT COUNT(*) FROM ai_profile_pictures WHERE embedding IS NOT NULL`).Scan(&blobs); err != nil || blobs != 2 {
		t.Fatalf("stored embeddings: %d err %v", blobs, err)
	}
	if err := s.AIProfiles.SetPictureFace(ctx, "missing", "ok", "m", e0); !errors.Is(err, ErrAIMemoryNotFound) {
		t.Fatalf("set face of a missing picture: %v", err)
	}
	if pending, _ := s.AIProfiles.PendingFacePictures(ctx, "sface_2021dec"); len(pending) != 0 {
		t.Fatalf("nothing should be pending: %s", ids(pending))
	}
	faces, _ = s.AIProfiles.FaceEmbeddings(ctx, "sface_2021dec")
	if len(faces) != 2 || faces[0].PictureID != "pic-ok" || faces[1].PictureID != "pic-pending" || !reflect.DeepEqual(faces[1].Embedding, e1) {
		t.Fatalf("faces on file after the second: %+v", faces)
	}

	path, err := s.AIProfiles.DeletePicture(ctx, "pic-ok")
	if err != nil || path != "p-mak/pic-ok.jpg" {
		t.Fatalf("delete picture: %q err %v", path, err)
	}
	if _, err := s.AIProfiles.DeletePicture(ctx, "pic-ok"); !errors.Is(err, ErrAIMemoryNotFound) {
		t.Fatalf("delete picture twice: %v", err)
	}
	if faces, _ := s.AIProfiles.FaceEmbeddings(ctx, "sface_2021dec"); len(faces) != 1 {
		t.Fatalf("faces on file after a picture was removed: %d", len(faces))
	}
}

// Deleting a profile removes its pictures and exactly the instructions
// that name it.
func TestAIProfiles_Delete(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	for _, p := range []*AIProfile{
		{ID: "p-mak", Kind: "person", Name: "Makayla"},
		{ID: "p-ann", Kind: "person", Name: "Ann"},
		{ID: "v-truck", Kind: "vehicle", Name: "Truck", OwnerID: "p-mak"},
	} {
		if err := s.AIProfiles.Insert(ctx, p); err != nil {
			t.Fatalf("insert %s: %v", p.ID, err)
		}
	}
	for i, p := range []*AIProfilePicture{
		{ID: "m1", ProfileID: "p-mak", Path: "p-mak/m1.jpg", Source: "upload", FaceState: "ok", FaceModel: "m", Embedding: unit(128, 3)},
		{ID: "m2", ProfileID: "p-mak", Path: "p-mak/m2.jpg", Source: "upload", FaceState: "pending"},
		{ID: "a1", ProfileID: "p-ann", Path: "p-ann/a1.jpg", Source: "upload", FaceState: "pending"},
		{ID: "t1", ProfileID: "v-truck", Path: "v-truck/t1.jpg", Source: "upload"},
	} {
		p.CreatedAt = memT(i)
		if err := s.AIProfiles.AddPicture(ctx, p); err != nil {
			t.Fatalf("add %s: %v", p.ID, err)
		}
	}
	for i, in := range []*AIInstruction{
		{ID: "i-mak", Text: "Welcome Makayla home", Repeat: "daily", ProfileIDs: []string{"p-mak"}},
		{ID: "i-both", Text: "Say hello", Repeat: "each_time", ProfileIDs: []string{"p-ann", "p-mak"}},
		{ID: "i-ann", Text: "Tell Ann the gate is open", Repeat: "once", ProfileIDs: []string{"p-ann"}},
		{ID: "i-truck", Text: "Light on for the truck", Repeat: "hourly", ProfileIDs: []string{"v-truck"}},
		{ID: "i-none", Text: "Greet whoever rings", Repeat: "each_time"},
		// An id that only contains the deleted one is another profile.
		{ID: "i-near", Text: "near", Repeat: "once", ProfileIDs: []string{"p-mak-2", "xp-mak"}},
	} {
		in.CreatedAt = memT(i)
		if err := s.AIInstructions.Insert(ctx, in); err != nil {
			t.Fatalf("insert %s: %v", in.ID, err)
		}
	}

	paths, gone, err := s.AIProfiles.Delete(ctx, "p-mak")
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if !reflect.DeepEqual(paths, []string{"p-mak/m1.jpg", "p-mak/m2.jpg"}) {
		t.Fatalf("paths: %v", paths)
	}
	if !reflect.DeepEqual(gone, []string{"i-mak", "i-both"}) {
		t.Fatalf("instructions removed: %v", gone)
	}
	if _, err := s.AIProfiles.Get(ctx, "p-mak"); !errors.Is(err, ErrAIMemoryNotFound) {
		t.Fatalf("the profile is still there: %v", err)
	}
	left, _ := s.AIInstructions.List(ctx)
	var ids []string
	for _, in := range left {
		ids = append(ids, in.ID)
	}
	if strings.Join(ids, " ") != "i-ann i-truck i-none i-near" {
		t.Fatalf("instructions left: %v", ids)
	}
	all, _ := s.AIProfiles.AllPictures(ctx)
	if len(all) != 2 || all[0].ID != "a1" || all[1].ID != "t1" {
		t.Fatalf("pictures left: %+v", all)
	}
	// Her truck stays, without an owner.
	if tr, err := s.AIProfiles.Get(ctx, "v-truck"); err != nil || tr.OwnerID != "" {
		t.Fatalf("truck after its owner was removed: %+v err %v", tr, err)
	}

	if _, _, err := s.AIProfiles.Delete(ctx, "p-mak"); !errors.Is(err, ErrAIMemoryNotFound) {
		t.Fatalf("delete twice: %v", err)
	}
	// A failed delete removes no instruction.
	if _, _, err := s.AIProfiles.Delete(ctx, "p-mak-2"); !errors.Is(err, ErrAIMemoryNotFound) {
		t.Fatalf("delete of a profile that never was: %v", err)
	}
	if in, err := s.AIInstructions.Get(ctx, "i-near"); err != nil || in == nil {
		t.Fatalf("an instruction went with a profile that does not exist: %v", err)
	}
	// A profile with nothing gives empty lists, not nil.
	paths, gone, err = s.AIProfiles.Delete(ctx, "p-ann")
	if err != nil || len(paths) != 1 || len(gone) != 1 {
		t.Fatalf("delete Ann: %v %v err %v", paths, gone, err)
	}
	paths, gone, err = s.AIProfiles.Delete(ctx, "v-truck")
	if err != nil || len(paths) != 1 || len(gone) != 1 {
		t.Fatalf("delete the truck: %v %v err %v", paths, gone, err)
	}
	if err := s.AIProfiles.Insert(ctx, &AIProfile{ID: "p-bare", Kind: "person", Name: "Bare"}); err != nil {
		t.Fatalf("insert: %v", err)
	}
	paths, gone, err = s.AIProfiles.Delete(ctx, "p-bare")
	if err != nil || paths == nil || gone == nil || len(paths)+len(gone) != 0 {
		t.Fatalf("delete a bare profile: %v %v err %v", paths, gone, err)
	}
}

func TestEmbeddingRoundTrip(t *testing.T) {
	v := make([]float32, 128)
	for i := range v {
		v[i] = float32(math.Sin(float64(i))) / 7
	}
	v[5], v[6], v[7] = 0, -1, math.SmallestNonzeroFloat32
	b := EncodeEmbedding(v)
	if len(b) != 4*128 {
		t.Fatalf("encoded length: %d", len(b))
	}
	got, err := DecodeEmbedding(b)
	if err != nil || !reflect.DeepEqual(got, v) {
		t.Fatalf("round trip: err %v", err)
	}
	// Little endian: 1.0 is 00 00 80 3f.
	if one := EncodeEmbedding([]float32{1}); !reflect.DeepEqual(one, []byte{0, 0, 0x80, 0x3f}) {
		t.Fatalf("1.0 encodes as % x", one)
	}
	for _, bad := range [][]byte{nil, {}, {1}, {1, 2, 3}, {1, 2, 3, 4, 5}} {
		if _, err := DecodeEmbedding(bad); err == nil {
			t.Fatalf("%d bytes were read as an embedding", len(bad))
		}
	}
}

func TestAIInstructions(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()

	welcome := &AIInstruction{
		ID: "i-1", Text: "Welcome Makayla home", Repeat: "daily",
		ProfileIDs: []string{"p-mak"}, CameraIDs: []string{"cam-door"},
		WrittenBy: `{"kind":"user","id":"u1","name":"Ethan"}`, CreatedAt: memT(0), UpdatedAt: memT(0),
	}
	open := &AIInstruction{ID: "i-2", Text: "Greet whoever rings", Repeat: "each_time", CreatedAt: memT(1), UpdatedAt: memT(1)}
	for _, in := range []*AIInstruction{welcome, open} {
		if err := s.AIInstructions.Insert(ctx, in); err != nil {
			t.Fatalf("insert %s: %v", in.ID, err)
		}
	}
	if err := s.AIInstructions.Insert(ctx, &AIInstruction{ID: "i-bad", Text: "x", Repeat: "weekly"}); err == nil {
		t.Fatal("an unknown repeat was stored")
	}

	got, err := s.AIInstructions.Get(ctx, "i-1")
	if err != nil || !reflect.DeepEqual(got, welcome) {
		t.Fatalf("got  %+v\nwant %+v (err %v)", got, welcome, err)
	}
	// No ids read as empty lists, never nil.
	got, _ = s.AIInstructions.Get(ctx, "i-2")
	if got.ProfileIDs == nil || got.CameraIDs == nil || len(got.ProfileIDs)+len(got.CameraIDs) != 0 || got.LastDoneAt != nil || got.WrittenBy != "{}" {
		t.Fatalf("open instruction: %+v", got)
	}
	if _, err := s.AIInstructions.Get(ctx, "missing"); !errors.Is(err, ErrAIMemoryNotFound) {
		t.Fatalf("get missing: %v", err)
	}
	list, err := s.AIInstructions.List(ctx)
	if err != nil || len(list) != 2 || list[0].ID != "i-1" || list[1].ID != "i-2" {
		t.Fatalf("list, oldest first: %+v err %v", list, err)
	}

	done := memT(600)
	if err := s.AIInstructions.MarkDone(ctx, "i-1", done, "ev-9", "Said welcome home at the doorbell."); err != nil {
		t.Fatalf("mark done: %v", err)
	}
	got, _ = s.AIInstructions.Get(ctx, "i-1")
	if got.LastDoneAt == nil || !got.LastDoneAt.Equal(done) || got.LastEventID != "ev-9" ||
		got.LastNote != "Said welcome home at the doorbell." || !got.UpdatedAt.Equal(memT(0)) {
		t.Fatalf("after done: %+v", got)
	}

	// An edit never touches "last done", even when the caller's copy has none.
	edit := &AIInstruction{ID: "i-1", Text: "Welcome Makayla home, warmly", Repeat: "hourly", ProfileIDs: []string{"p-mak", "v-truck"}}
	if err := s.AIInstructions.Update(ctx, edit); err != nil {
		t.Fatalf("update: %v", err)
	}
	got, _ = s.AIInstructions.Get(ctx, "i-1")
	if got.Text != edit.Text || got.Repeat != "hourly" || !reflect.DeepEqual(got.ProfileIDs, edit.ProfileIDs) ||
		len(got.CameraIDs) != 0 || !got.UpdatedAt.After(memT(0)) || !got.CreatedAt.Equal(memT(0)) {
		t.Fatalf("after update: %+v", got)
	}
	if got.LastDoneAt == nil || !got.LastDoneAt.Equal(done) || got.LastEventID != "ev-9" || got.LastNote == "" {
		t.Fatalf("the edit changed last done: %+v", got)
	}
	if got.WrittenBy != welcome.WrittenBy {
		t.Fatalf("the edit changed who wrote it: %s", got.WrittenBy)
	}

	if err := s.AIInstructions.ClearDone(ctx, "i-1"); err != nil {
		t.Fatalf("clear done: %v", err)
	}
	got, _ = s.AIInstructions.Get(ctx, "i-1")
	if got.LastDoneAt != nil || got.LastEventID != "" || got.LastNote != "" {
		t.Fatalf("after clear: %+v", got)
	}

	for name, err := range map[string]error{
		"update":     s.AIInstructions.Update(ctx, &AIInstruction{ID: "missing", Text: "x", Repeat: "once"}),
		"mark done":  s.AIInstructions.MarkDone(ctx, "missing", done, "", ""),
		"clear done": s.AIInstructions.ClearDone(ctx, "missing"),
		"delete":     s.AIInstructions.Delete(ctx, "missing"),
	} {
		if !errors.Is(err, ErrAIMemoryNotFound) {
			t.Fatalf("%s of a missing instruction: %v", name, err)
		}
	}
	if err := s.AIInstructions.Delete(ctx, "i-2"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if list, _ := s.AIInstructions.List(ctx); len(list) != 1 {
		t.Fatalf("after delete: %d", len(list))
	}
}

// Migration 0041 on a recorder at 0040 that already has events: they
// survive Up, Down and Up again, and the new columns and tables come and go.
func TestMigrations_AIMemoryUpAndDown(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "recorder.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer s.Close()
	ctx := context.Background()

	memoryTables := []string{"ai_notes", "ai_profiles", "ai_profile_pictures", "ai_instructions"}
	memoryIndexes := []string{"ai_notes_scope", "ai_profile_pictures_profile", "events_plate"}
	memoryColumns := []string{"recognised_json", "known", "plate"}
	check := func(stage string, there bool) {
		t.Helper()
		want := 0
		if there {
			want = 1
		}
		for _, name := range append(append([]string{}, memoryTables...), memoryIndexes...) {
			var n int
			if err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE name = ?`, name).Scan(&n); err != nil || n != want {
				t.Fatalf("%s: %s is there %d times, want %d (err %v)", stage, name, n, want, err)
			}
		}
		cols := eventColumns(t, s)
		for _, c := range memoryColumns {
			if cols[c] != there {
				t.Fatalf("%s: events.%s present = %v", stage, c, cols[c])
			}
		}
		// What 0039 and 0040 made stays either way.
		for _, c := range oneEventColumns {
			if !cols[c] {
				t.Fatalf("%s: events.%s of 0039 is gone", stage, c)
			}
		}
		var n int
		if err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM ai_conversations`).Scan(&n); err != nil {
			t.Fatalf("%s: ai_conversations of 0040: %v", stage, err)
		}
		if err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM events`).Scan(&n); err != nil || n != 2 {
			t.Fatalf("%s: %d events, want 2 (err %v)", stage, n, err)
		}
	}

	if err := goose.DownTo(s.DB, "migrations", 40); err != nil {
		t.Fatalf("down to 0040: %v", err)
	}
	// The recorder as 0040 left it.
	cam := newCamera("mig41-cam")
	mustInsertCamera(t, s, cam)
	when := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	for _, id := range []string{"ev-a", "ev-b"} {
		if _, err := s.DB.ExecContext(ctx, `
			INSERT INTO events (id, camera_id, type_id, source, occurred_at, received_at, severity, payload_json,
				expires_at, label, reports, steps_json, assistant_json)
			VALUES (?, ?, 'person', 'local_detection', ?, ?, 'info', '{"x":1}', ?, 'person', 3,
				'[{"by":"local_detection","said":"person"}]', '{"task":"triage","summary":"s","model":"m"}')`,
			id, cam.ID, FormatTime(when), FormatTime(when), FormatTime(when.Add(24*time.Hour))); err != nil {
			t.Fatalf("insert %s as 0040 has it: %v", id, err)
		}
	}
	check("at 0040", false)
	triggersAndFTS := func() int {
		t.Helper()
		var n int
		if err := s.DB.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM sqlite_master WHERE type = 'trigger' OR sql LIKE '%fts5%'`).Scan(&n); err != nil {
			t.Fatalf("count triggers: %v", err)
		}
		return n
	}
	extras := triggersAndFTS()

	if err := goose.Up(s.DB, "migrations"); err != nil {
		t.Fatalf("apply 0041: %v", err)
	}
	check("after 0041", true)
	for _, id := range []string{"ev-a", "ev-b"} {
		e, err := s.Events.GetByID(ctx, id)
		if err != nil {
			t.Fatalf("get %s: %v", id, err)
		}
		if e.RecognisedJSON != "" || e.Known != "" || e.Plate != "" {
			t.Fatalf("%s reads with a recognition: %+v", id, e)
		}
		if e.Label != "person" || e.Reports != 3 || e.StepsJSON == "" || e.AssistantJSON == "" || e.PayloadJSON != `{"x":1}` {
			t.Fatalf("%s lost what it had: %+v", id, e)
		}
	}
	// The new columns and tables work on what was there before.
	if _, err := s.Events.SetRecognised(ctx, "ev-a", `{"faces":[{"box":[0,0,1,1],"match":"sure","profile_id":"p1"}]}`, " p1 ", "ABC1234", `[{"by":"face_recognition","said":"face"}]`); err != nil {
		t.Fatalf("set recognised on a row from before: %v", err)
	}
	if err := s.AIProfiles.Insert(ctx, &AIProfile{ID: "p1", Kind: "person", Name: "Makayla"}); err != nil {
		t.Fatalf("insert profile: %v", err)
	}
	if err := s.AIProfiles.AddPicture(ctx, &AIProfilePicture{ID: "pic", ProfileID: "p1", Path: "p1/pic.jpg", Source: "upload", FaceState: "ok", FaceModel: "m", Embedding: unit(128, 0)}); err != nil {
		t.Fatalf("add picture: %v", err)
	}
	if err := s.AINotes.Insert(ctx, &AINote{CameraID: cam.ID, Text: "n", Source: "person"}); err != nil {
		t.Fatalf("insert note: %v", err)
	}
	if err := s.AIInstructions.Insert(ctx, &AIInstruction{Text: "t", Repeat: "daily", ProfileIDs: []string{"p1"}}); err != nil {
		t.Fatalf("insert instruction: %v", err)
	}
	// 0041 adds no trigger and no full-text table.
	if after := triggersAndFTS(); after != extras {
		t.Fatalf("triggers and full-text tables: %d before 0041, %d after", extras, after)
	}

	if err := goose.DownTo(s.DB, "migrations", 40); err != nil {
		t.Fatalf("down to 0040 again: %v", err)
	}
	check("after going back", false)
	var label string
	var reports int
	if err := s.DB.QueryRowContext(ctx, `SELECT label, reports FROM events WHERE id = 'ev-a'`).Scan(&label, &reports); err != nil || label != "person" || reports != 3 {
		t.Fatalf("ev-a after going back: %q %d (err %v)", label, reports, err)
	}

	if err := goose.Up(s.DB, "migrations"); err != nil {
		t.Fatalf("apply 0041 a second time: %v", err)
	}
	check("after 0041 a second time", true)
	e, err := s.Events.GetByID(ctx, "ev-a")
	if err != nil || e.RecognisedJSON != "" || e.Known != "" || e.Plate != "" {
		t.Fatalf("ev-a after the second up: %+v err %v", e, err)
	}
	if list, err := s.AIProfiles.List(ctx, ""); err != nil || len(list) != 0 {
		t.Fatalf("profiles after the second up: %d err %v", len(list), err)
	}
}

func TestEvents_SetRecognised(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	cam := newCamera("rec-cam")
	mustInsertCamera(t, s, cam)
	when := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	e := newEvent(cam.ID, "person", when)
	e.Severity, e.Label, e.PayloadJSON = "info", "person", `{"x":1}`
	e.StepsJSON = `[{"by":"local_detection","said":"person"}]`
	mustInsertEvent(t, s, e)
	if _, err := s.Events.Join(ctx, EventJoin{ID: e.ID, At: when.Add(5 * time.Second), StepsJSON: e.StepsJSON}); err != nil {
		t.Fatalf("join: %v", err)
	}
	if _, err := s.Events.SetAssistant(ctx, e.ID, `{"task":"triage","summary":"s","model":"m"}`, e.StepsJSON); err != nil {
		t.Fatalf("set assistant: %v", err)
	}
	before, _ := s.Events.GetByID(ctx, e.ID)
	if before.RecognisedJSON != "" || before.Known != "" || before.Plate != "" {
		t.Fatalf("a new event has a recognition: %+v", before)
	}

	rec := `{"faces":[{"box":[0.1,0.2,0.3,0.4],"match":"sure","profile_id":"p-mak","name":"Makayla","similarity":0.61}]}`
	steps := `[{"by":"local_detection","said":"person"},{"by":"face_recognition","said":"face"}]`
	got, err := s.Events.SetRecognised(ctx, e.ID, rec, " p-mak v-truck ", "ABC1234", steps)
	if err != nil {
		t.Fatalf("set recognised: %v", err)
	}
	if got.RecognisedJSON != rec || got.Known != " p-mak v-truck " || got.Plate != "ABC1234" || got.StepsJSON != steps {
		t.Fatalf("stored: %+v", got)
	}
	if got.UpdatedAt.IsZero() {
		t.Fatal("updated_at not set")
	}
	// Nothing else moved.
	got.RecognisedJSON, got.Known, got.Plate, got.StepsJSON, got.UpdatedAt = "", "", "", before.StepsJSON, before.UpdatedAt
	if !reflect.DeepEqual(got, before) {
		t.Fatalf("SetRecognised changed more than its own columns:\n got  %+v\n want %+v", got, before)
	}
	read, _ := s.Events.GetByID(ctx, e.ID)
	if read.RecognisedJSON != rec || read.Plate != "ABC1234" {
		t.Fatalf("read back: %+v", read)
	}

	// Empty values clear.
	got, err = s.Events.SetRecognised(ctx, e.ID, "", "", "", steps)
	if err != nil || got.RecognisedJSON != "" || got.Known != "" || got.Plate != "" {
		t.Fatalf("cleared: %+v err %v", got, err)
	}
	if _, err := s.Events.SetRecognised(ctx, "missing", rec, "", "", steps); !errors.Is(err, ErrEventNotFound) {
		t.Fatalf("missing event: %v", err)
	}
}

func TestEvents_ListByKnownAndPlate(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	cam := newCamera("known-cam")
	mustInsertCamera(t, s, cam)
	when := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	add := func(id, known, plate string, sec int) {
		t.Helper()
		e := newEvent(cam.ID, "person", when.Add(time.Duration(sec)*time.Second))
		e.ID = id
		mustInsertEvent(t, s, e)
		if known != "" || plate != "" {
			if _, err := s.Events.SetRecognised(ctx, id, `{"vehicle":{"match":"none","plate_readable":false}}`, known, plate, ""); err != nil {
				t.Fatalf("set recognised %s: %v", id, err)
			}
		}
	}
	add("e-mak", " p-mak ", "", 0)
	add("e-both", " p-mak v-truck ", "ABC1234", 1)
	add("e-truck", " v-truck ", "ABC1234", 2)
	add("e-other", " p-mak-2 ", "XABC12", 3)
	add("e-plate", "", "ZZZ999", 4)
	add("e-none", "", "", 5)

	list := func(f ListEventsFilter) string {
		t.Helper()
		evs, _, err := s.Events.List(ctx, f)
		if err != nil {
			t.Fatalf("list %+v: %v", f, err)
		}
		var out []string
		for _, e := range evs {
			out = append(out, e.ID)
		}
		return strings.Join(out, " ")
	}
	for _, c := range []struct {
		f    ListEventsFilter
		want string
	}{
		{ListEventsFilter{Known: "p-mak"}, "e-both e-mak"}, // not p-mak-2
		{ListEventsFilter{Known: "v-truck"}, "e-truck e-both"},
		{ListEventsFilter{Known: "p-mak-2"}, "e-other"},
		{ListEventsFilter{Known: "mak"}, ""}, // a whole id only
		{ListEventsFilter{Known: "nobody"}, ""},
		{ListEventsFilter{Plate: "ABC1234"}, "e-truck e-both"},
		{ListEventsFilter{Plate: "ABC12"}, "e-other e-truck e-both"}, // part of a plate
		{ListEventsFilter{Plate: "999"}, "e-plate"},
		{ListEventsFilter{Plate: "NOPE"}, ""},
		{ListEventsFilter{Known: "p-mak", Plate: "ABC1234"}, "e-both"},
		{ListEventsFilter{Known: "p-mak", CameraIDs: []string{"another"}}, ""},
		{ListEventsFilter{}, "e-none e-plate e-other e-truck e-both e-mak"},
	} {
		if got := list(c.f); got != c.want {
			t.Fatalf("known %q plate %q: %q, want %q", c.f.Known, c.f.Plate, got, c.want)
		}
	}
}
