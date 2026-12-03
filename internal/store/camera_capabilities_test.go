package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestCameraCapabilities_UpsertAndGet(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()

	cam := newCamera("cap-cam")
	mustInsertCamera(t, s, cam)

	c := &CameraCapabilities{
		CameraID:               cam.ID,
		ProfilesJSON:           `[{"token":"p1"}]`,
		SelectedProfileToken:   "p1",
		HasAudio:               true,
		HasPTZ:                 true,
		HasMotion:              false,
		HasIO:                  false,
		HasImaging:             true,
		VendorCapabilitiesJSON: `{"vendor":"acme"}`,
		ProbedAt:               time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC),
	}
	if err := s.CameraCapabilities.Upsert(ctx, c); err != nil {
		t.Fatalf("upsert: %v", err)
	}

	got, err := s.CameraCapabilities.Get(ctx, cam.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.ProfilesJSON != c.ProfilesJSON ||
		got.SelectedProfileToken != "p1" ||
		!got.HasAudio || !got.HasPTZ || got.HasMotion || got.HasIO || !got.HasImaging ||
		got.VendorCapabilitiesJSON != c.VendorCapabilitiesJSON {
		t.Errorf("got %+v", got)
	}
	if !got.ProbedAt.Equal(c.ProbedAt) {
		t.Errorf("probed_at: %v", got.ProbedAt)
	}
}

func TestCameraCapabilities_UpsertReplaces(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()

	cam := newCamera("cap-replace")
	mustInsertCamera(t, s, cam)

	first := &CameraCapabilities{CameraID: cam.ID, ProfilesJSON: `[]`, HasAudio: true}
	_ = s.CameraCapabilities.Upsert(ctx, first)
	second := &CameraCapabilities{CameraID: cam.ID, ProfilesJSON: `[{"new":1}]`, HasAudio: false, HasPTZ: true}
	if err := s.CameraCapabilities.Upsert(ctx, second); err != nil {
		t.Fatalf("second upsert: %v", err)
	}
	got, _ := s.CameraCapabilities.Get(ctx, cam.ID)
	if got.ProfilesJSON != `[{"new":1}]` || got.HasAudio || !got.HasPTZ {
		t.Errorf("not replaced: %+v", got)
	}
}

func TestCameraCapabilities_GetMissing(t *testing.T) {
	s := mustOpenStore(t)
	_, err := s.CameraCapabilities.Get(context.Background(), "no-cam")
	if !errors.Is(err, ErrCameraCapabilitiesNotFound) {
		t.Errorf("expected ErrCameraCapabilitiesNotFound; got %v", err)
	}
}

func TestCameraCapabilities_DeleteCascade(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()

	cam := newCamera("cap-cascade")
	mustInsertCamera(t, s, cam)
	_ = s.CameraCapabilities.Upsert(ctx, &CameraCapabilities{CameraID: cam.ID, ProfilesJSON: `[]`})

	if err := s.Cameras.Delete(ctx, cam.ID); err != nil {
		t.Fatalf("delete cam: %v", err)
	}
	_, err := s.CameraCapabilities.Get(ctx, cam.ID)
	if !errors.Is(err, ErrCameraCapabilitiesNotFound) {
		t.Errorf("cascade should have removed row; got %v", err)
	}
}

func TestCameraGuard_Outputs(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	cam := newCamera("guard-out")
	mustInsertCamera(t, s, cam)

	// Never asked.
	got, at, err := s.CameraCapabilities.GetGuardOutputs(ctx, cam.ID)
	if err != nil || got != "" || !at.IsZero() {
		t.Fatalf("never probed: got %q, %v, %v", got, at, err)
	}

	first := time.Date(2026, 12, 2, 8, 0, 0, 0, time.UTC)
	if err = s.CameraCapabilities.SetGuardOutputs(ctx, cam.ID, `[{"kind":"siren","via":"amcrest"}]`, first); err != nil {
		t.Fatalf("set: %v", err)
	}
	got, at, err = s.CameraCapabilities.GetGuardOutputs(ctx, cam.ID)
	if err != nil || got != `[{"kind":"siren","via":"amcrest"}]` || !at.Equal(first) {
		t.Fatalf("after set: got %q, %v, %v", got, at, err)
	}

	// Asked again and found nothing: the empty list replaces the old one.
	second := first.Add(24 * time.Hour)
	if err = s.CameraCapabilities.SetGuardOutputs(ctx, cam.ID, "", second); err != nil {
		t.Fatalf("set empty: %v", err)
	}
	got, at, err = s.CameraCapabilities.GetGuardOutputs(ctx, cam.ID)
	if err != nil || got != "[]" || !at.Equal(second) {
		t.Fatalf("after second set: got %q, %v, %v", got, at, err)
	}

	// A camera that does not exist cannot have outputs.
	if err = s.CameraCapabilities.SetGuardOutputs(ctx, "no-such-camera", "[]", first); err == nil {
		t.Fatalf("expected a foreign key error")
	}
}

func TestCameraGuard_Actions(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	camA, camB := newCamera("guard-a"), newCamera("guard-b")
	mustInsertCamera(t, s, camA)
	mustInsertCamera(t, s, camB)
	repo := s.CameraCapabilities
	base := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)

	// None yet.
	a, err := repo.GetGuardAction(ctx, camA.ID, GuardActionSiren)
	if err != nil || a != nil {
		t.Fatalf("expected nil, nil; got %v, %v", a, err)
	}
	if gone, derr := repo.DeleteGuardAction(ctx, camA.ID, GuardActionSiren); derr != nil || gone {
		t.Fatalf("delete of nothing: %v, %v", gone, derr)
	}

	put := func(cam, kind, detail string, undoAt, createdAt time.Time) {
		t.Helper()
		if perr := repo.PutGuardAction(ctx, &CameraGuardAction{CameraID: cam, Kind: kind, DetailJSON: detail, UndoAt: undoAt, CreatedAt: createdAt}); perr != nil {
			t.Fatalf("put %s/%s: %v", cam, kind, perr)
		}
	}
	put(camA.ID, GuardActionSiren, `{"n":1}`, base.Add(10*time.Second), base)
	put(camA.ID, GuardActionLight, `{"n":2}`, base.Add(60*time.Second), base)
	put(camB.ID, GuardActionPTZReturn, "", base.Add(2*time.Minute), time.Time{})

	a, err = repo.GetGuardAction(ctx, camA.ID, GuardActionSiren)
	if err != nil || a == nil {
		t.Fatalf("get: %v, %v", a, err)
	}
	if a.CameraID != camA.ID || a.Kind != GuardActionSiren || a.DetailJSON != `{"n":1}` ||
		!a.UndoAt.Equal(base.Add(10*time.Second)) || !a.CreatedAt.Equal(base) {
		t.Fatalf("unexpected row: %+v", a)
	}
	// Defaults: an empty detail is an empty object and created_at is set.
	b, err := repo.GetGuardAction(ctx, camB.ID, GuardActionPTZReturn)
	if err != nil || b == nil || b.DetailJSON != "{}" || b.CreatedAt.IsZero() {
		t.Fatalf("defaults: %+v, %v", b, err)
	}

	// A second put of the same camera and kind replaces the time and the
	// detail, and keeps when the action first began.
	put(camA.ID, GuardActionSiren, `{"n":3}`, base.Add(30*time.Second), base.Add(5*time.Second))
	a, _ = repo.GetGuardAction(ctx, camA.ID, GuardActionSiren)
	if a.DetailJSON != `{"n":3}` || !a.UndoAt.Equal(base.Add(30*time.Second)) || !a.CreatedAt.Equal(base) {
		t.Fatalf("after replace: %+v", a)
	}

	due := func(at time.Time) []string {
		t.Helper()
		list, lerr := repo.ListGuardActionsDue(ctx, at)
		if lerr != nil {
			t.Fatalf("list due: %v", lerr)
		}
		var out []string
		for _, x := range list {
			out = append(out, x.CameraID+"/"+x.Kind)
		}
		return out
	}
	if got := due(base.Add(29 * time.Second)); len(got) != 0 {
		t.Fatalf("nothing is due yet: %v", got)
	}
	if got := due(base.Add(30 * time.Second)); len(got) != 1 || got[0] != camA.ID+"/siren" {
		t.Fatalf("due at 30 s: %v", got)
	}
	// The longest overdue comes first.
	got := due(base.Add(time.Hour))
	want := []string{camA.ID + "/siren", camA.ID + "/light", camB.ID + "/ptz_return"}
	if len(got) != len(want) {
		t.Fatalf("due after an hour: %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("due after an hour: %v, want %v", got, want)
		}
	}

	if gone, derr := repo.DeleteGuardAction(ctx, camA.ID, GuardActionSiren); derr != nil || !gone {
		t.Fatalf("delete: %v, %v", gone, derr)
	}
	if got = due(base.Add(time.Hour)); len(got) != 2 {
		t.Fatalf("after delete: %v", got)
	}
}

func TestCameraGuard_DeleteCascade(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	cam := newCamera("guard-cascade")
	mustInsertCamera(t, s, cam)
	now := time.Now().UTC()
	if err := s.CameraCapabilities.SetGuardOutputs(ctx, cam.ID, `[{"kind":"light","via":"onvif","token":"Lamp"}]`, now); err != nil {
		t.Fatalf("set: %v", err)
	}
	if err := s.CameraCapabilities.PutGuardAction(ctx, &CameraGuardAction{CameraID: cam.ID, Kind: GuardActionLight, UndoAt: now}); err != nil {
		t.Fatalf("put: %v", err)
	}
	if err := s.Cameras.Delete(ctx, cam.ID); err != nil {
		t.Fatalf("delete cam: %v", err)
	}
	if got, at, err := s.CameraCapabilities.GetGuardOutputs(ctx, cam.ID); err != nil || got != "" || !at.IsZero() {
		t.Errorf("outputs should be gone with the camera: %q, %v, %v", got, at, err)
	}
	if a, err := s.CameraCapabilities.GetGuardAction(ctx, cam.ID, GuardActionLight); err != nil || a != nil {
		t.Errorf("the action should be gone with the camera: %v, %v", a, err)
	}
	if list, err := s.CameraCapabilities.ListGuardActionsDue(ctx, now.Add(time.Hour)); err != nil || len(list) != 0 {
		t.Errorf("nothing should be due: %v, %v", list, err)
	}
}
