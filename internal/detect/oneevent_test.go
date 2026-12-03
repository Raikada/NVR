package detect

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/detect/proto"
	"github.com/bluenviron/mediamtx/internal/events"
	"github.com/bluenviron/mediamtx/internal/store"
)

// feed is a started service with one camera and a way to send it the
// worker's results, 200 ms of the camera's time apart.
type feed struct {
	e   *env
	w   *fakeWorker
	cam uint16
	at  time.Time
}

func newFeed(t *testing.T) *feed {
	t.Helper()
	e := newEnv(t)
	e.camera("cam-a", "front", true)
	e.mpeg4("front_sub")
	e.svc.Start()
	w := e.spawner.next(t)
	cam := w.nextOpen(t).Cam
	eventually(t, "watched", func() bool { return e.svc.Status().Cameras == 1 })
	return &feed{e: e, w: w, cam: cam, at: t0}
}

func (f *feed) send(t *testing.T, pic []byte, dets ...proto.Detection) {
	t.Helper()
	f.e.setNow(f.at)
	f.w.result(t, proto.Result{
		Cam: f.cam, At: f.at.UnixMicro(), Width: 640, Height: 360,
		Motion: true, Inferred: true, InferMS: 40, Detections: dets,
	}, pic)
	f.at = f.at.Add(200 * time.Millisecond)
}

func (f *feed) events(t *testing.T) []*store.Event {
	t.Helper()
	rows, _, err := f.e.st.Events.List(context.Background(), store.ListEventsFilter{Limit: 50})
	if err != nil {
		t.Fatalf("listing events: %v", err)
	}
	return rows
}

// event waits until the event with this id fits and returns it.
func (f *feed) event(t *testing.T, what, id string, ok func(*store.Event) bool) *store.Event {
	t.Helper()
	var ev *store.Event
	eventually(t, what, func() bool {
		got, err := f.e.st.Events.GetByID(context.Background(), id)
		if err != nil || !ok(got) {
			return false
		}
		ev = got
		return true
	})
	return ev
}

func (f *feed) best(id string) (*store.EventSnapshot, error) {
	return f.e.st.EventSnapshots.Get(context.Background(), id, SnapshotKindBest)
}

func (f *feed) bestPath(id string) string {
	return filepath.Join(f.e.root, "front", "2026-12-02", id+"-best.jpg")
}

func thing(label string, score float32, x, y, w, h float32) proto.Detection {
	return proto.Detection{Label: label, Score: score, Box: [4]float32{x, y, w, h}}
}

func stepsOf(t *testing.T, ev *store.Event) []defs.EventStep {
	t.Helper()
	var steps []defs.EventStep
	mustJSON(t, []byte(ev.StepsJSON), &steps)
	return steps
}

// The camera reports motion, then local detection finds a person: the
// motion event becomes a person event and gets local detection's best
// picture. A second person at the same camera is one more report on
// that event: it stores no picture, its later better picture is
// dropped, and the first file and row stay as they are.
func TestLocalDetectionReportsIntoTheOpenEvent(t *testing.T) {
	f := newFeed(t)
	ctx := context.Background()
	motion := &events.Event{CameraID: "cam-a", TypeID: "motion", Source: "onvif"}
	if err := f.e.evs.Insert(ctx, motion); err != nil {
		t.Fatalf("the camera's motion event: %v", err)
	}

	small, big, huge := picture(t, 32, 24), picture(t, 64, 48), picture(t, 96, 72)
	for i := 0; i < 30; i++ { // 6 s of nothing
		f.send(t, nil)
	}
	first := thing("person", 0.8, 0.10, 0.3, 0.1, 0.4)
	f.send(t, small, first)
	f.send(t, nil, first)
	f.send(t, nil, first)

	ev := f.event(t, "the upgrade", motion.ID, func(ev *store.Event) bool { return ev.TypeID == "person" })
	if ev.Source != EventSource || ev.Label != "person" || ev.Reports != 2 {
		t.Errorf("event = %+v, want a person from local detection standing for 2 reports", ev)
	}
	var payload defs.LocalDetectionPayload
	mustJSON(t, []byte(ev.PayloadJSON), &payload)
	if payload.Model != "yolo26n" || payload.Detection.Label != "person" {
		t.Errorf("payload = %+v", payload)
	}
	steps := stepsOf(t, ev)
	if len(steps) != 2 || steps[0].By != defs.EventByCamera || steps[0].Said != "motion" {
		t.Fatalf("steps = %+v, want the camera's motion then local detection", steps)
	}
	s := steps[1]
	if s.By != defs.EventByLocalDetection || s.Said != "person" || s.Label != "person" || s.Model != "yolo26n" ||
		s.TrackID != payload.Detection.TrackID || s.TrackID == "" || s.Box == nil || *s.Box != payload.Detection.Box ||
		s.Score < 0.79 || s.Score > 0.81 {
		t.Errorf("local detection's step = %+v", s)
	}
	if n := len(f.events(t)); n != 1 {
		t.Fatalf("%d events, want the one", n)
	}

	// Local detection's first report on the event: its picture is kept
	// under the event's id.
	var row *store.EventSnapshot
	eventually(t, "the best row", func() bool {
		r, err := f.best(ev.ID)
		row = r
		return err == nil
	})
	path := f.bestPath(ev.ID)
	if row.Path != path || row.Width != 32 || row.Height != 24 {
		t.Errorf("row = %+v, want %s 32x24", row, path)
	}

	// The first person stays; twelve seconds later a second one walks
	// in. The first is given a lower score from here on, so only the
	// second has a better picture to offer.
	stays := thing("person", 0.7, 0.10, 0.3, 0.1, 0.4)
	for i := 0; i < 60; i++ {
		f.send(t, nil, stays)
	}
	second := thing("person", 0.8, 0.60, 0.3, 0.1, 0.4)
	f.send(t, big, stays, second)
	f.send(t, nil, stays, second)
	f.send(t, nil, stays, second)
	ev = f.event(t, "the second report", motion.ID, func(ev *store.Event) bool { return ev.Reports == 3 })
	if ev.TypeID != "person" || len(f.events(t)) != 1 {
		t.Errorf("after the second person: type %q, %d events", ev.TypeID, len(f.events(t)))
	}
	if steps := stepsOf(t, ev); len(steps) != 2 || steps[1].Count != 2 {
		t.Errorf("steps after the second person = %+v, want local detection's step to stand for 2", steps)
	}

	// A better picture of the second person, then everyone leaves, and
	// a dog walks in. The dog's event is stored after the better
	// picture was dealt with, so once it is there the picture's fate is
	// known.
	f.send(t, huge, stays, thing("person", 0.95, 0.55, 0.2, 0.3, 0.7))
	for i := 0; i < 12; i++ {
		f.send(t, nil)
	}
	for i := 0; i < 3; i++ {
		f.send(t, nil, thing("dog", 0.8, 0.4+0.03*float32(i), 0.6, 0.2, 0.2))
	}
	eventually(t, "the dog's event", func() bool { return len(f.events(t)) == 2 })

	row, err := f.best(ev.ID)
	if err != nil || row.Path != path || row.Width != 32 || row.Height != 24 || row.SizeBytes != int64(len(small)) {
		t.Errorf("the best row changed: %+v (%v)", row, err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != string(small) {
		t.Errorf("the best file is not the first picture any more (%v)", err)
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil || len(entries) != 1 {
		t.Errorf("the folder holds %d files, want only the first picture (%v)", len(entries), err)
	}
	// The later report never got as far as trying to write a picture.
	if f.e.logs.has("already has a best picture") || f.e.logs.has("was not recorded") {
		t.Errorf("a later report on the event tried to store a picture")
	}
}

// The camera itself says "person" first: local detection's person is a
// repeat, but its first report on the event, so its picture is kept.
func TestLocalDetectionFirstReportOnACameraPersonEvent(t *testing.T) {
	f := newFeed(t)
	camera := &events.Event{CameraID: "cam-a", TypeID: "person", Source: "amcrest"}
	if err := f.e.evs.Insert(context.Background(), camera); err != nil {
		t.Fatalf("the camera's person event: %v", err)
	}
	small := picture(t, 32, 24)
	for i := 0; i < 30; i++ {
		f.send(t, nil)
	}
	for i := 0; i < 3; i++ {
		f.send(t, small, thing("person", 0.8, 0.10, 0.3, 0.1, 0.4))
	}
	ev := f.event(t, "the repeat", camera.ID, func(ev *store.Event) bool { return ev.Reports == 2 })
	if ev.TypeID != "person" || ev.Source != "amcrest" || ev.Label != "person" {
		t.Errorf("event = %+v, want the camera's person event with the label filled in", ev)
	}
	eventually(t, "the best row", func() bool {
		_, err := f.best(ev.ID)
		return err == nil
	})
	if got, err := os.ReadFile(f.bestPath(ev.ID)); err != nil || string(got) != string(small) {
		t.Errorf("the best file is not the picture (%v)", err)
	}
	if n := len(f.events(t)); n != 1 {
		t.Errorf("%d events, want one", n)
	}
}

// A best picture that is already on disk for an event is never
// overwritten or removed, whatever local detection reports.
func TestExistingBestFileIsLeftAlone(t *testing.T) {
	f := newFeed(t)
	motion := &events.Event{CameraID: "cam-a", TypeID: "motion", Source: "onvif"}
	if err := f.e.evs.Insert(context.Background(), motion); err != nil {
		t.Fatalf("the camera's motion event: %v", err)
	}
	path := f.bestPath(motion.ID)
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("the picture that was there"), 0o640); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 30; i++ {
		f.send(t, nil)
	}
	for i := 0; i < 3; i++ {
		f.send(t, picture(t, 32, 24), thing("person", 0.8, 0.10, 0.3, 0.1, 0.4))
	}
	f.event(t, "the upgrade", motion.ID, func(ev *store.Event) bool { return ev.TypeID == "person" })
	// A better picture, then the person leaves and a dog comes: by the
	// time the dog's event is stored, both pictures have been dealt with.
	f.send(t, picture(t, 64, 48), thing("person", 0.95, 0.3, 0.2, 0.3, 0.7))
	for i := 0; i < 12; i++ {
		f.send(t, nil)
	}
	for i := 0; i < 3; i++ {
		f.send(t, nil, thing("dog", 0.8, 0.4+0.03*float32(i), 0.6, 0.2, 0.2))
	}
	eventually(t, "the dog's event", func() bool { return len(f.events(t)) == 2 })
	if got, err := os.ReadFile(path); err != nil || string(got) != "the picture that was there" {
		t.Errorf("the file that was there was replaced or removed (%v)", err)
	}
	if _, err := f.best(motion.ID); err == nil {
		t.Errorf("a best row was written for a file local detection did not write")
	}
	if !f.e.logs.has("already has a best picture") {
		t.Errorf("nothing was logged about the picture that was left alone")
	}
}

// A backpack that appears raises an object event that names it, with
// one step by local detection. A chair is followed and listed, raises
// nothing, and is not in the card's count.
func TestBackpackRaisesAnObjectEventAndAChairDoesNot(t *testing.T) {
	f := newFeed(t)
	chair := thing("chair", 0.9, 0.7, 0.6, 0.1, 0.2)
	for i := 0; i < 30; i++ { // 6 s: only the chair
		f.send(t, nil, chair)
	}
	eventually(t, "the chair is followed", func() bool {
		var cur defs.LocalDetections
		raw := f.e.svc.Current("cam-a", f.at)
		if raw == nil {
			return false
		}
		mustJSON(t, raw, &cur)
		return len(cur.Objects) == 1 && cur.Objects[0].Label == "chair" && cur.Objects[0].Kind == "object"
	})
	if n := f.e.svc.Status().Objects; n != 0 {
		t.Errorf("the card counts %d things in view, want 0: a chair is not counted", n)
	}

	// The chair is moved across the room, and a backpack is put down.
	pack := thing("backpack", 0.8, 0.2, 0.6, 0.1, 0.15)
	for i := 0; i < 10; i++ {
		f.send(t, picture(t, 32, 24), thing("chair", 0.9, 0.7-0.04*float32(i), 0.6, 0.1, 0.2), pack)
	}
	var ev *store.Event
	eventually(t, "the event", func() bool {
		rows := f.events(t)
		if len(rows) == 0 {
			return false
		}
		ev = rows[0]
		return true
	})
	if ev.TypeID != "object" || ev.Label != "backpack" || ev.Source != EventSource || ev.CameraID != "cam-a" {
		t.Errorf("event = %+v, want an object event for a backpack", ev)
	}
	steps := stepsOf(t, ev)
	if len(steps) != 1 {
		t.Fatalf("steps = %+v, want one", steps)
	}
	s := steps[0]
	if s.By != defs.EventByLocalDetection || s.Said != "object" || s.Label != "backpack" ||
		s.Model != "yolo26n" || s.TrackID == "" || s.Box == nil || s.Score < 0.79 || s.Score > 0.81 {
		t.Errorf("step = %+v", s)
	}
	var payload defs.LocalDetectionPayload
	mustJSON(t, []byte(ev.PayloadJSON), &payload)
	if payload.Detection.Label != "backpack" || payload.Detection.Kind != "object" ||
		len(payload.Others) != 1 || payload.Others[0].Label != "chair" {
		t.Errorf("payload = %+v, want the backpack with the chair beside it", payload)
	}
	eventually(t, "the best picture", func() bool {
		_, err := f.best(ev.ID)
		return err == nil
	})

	eventually(t, "the count", func() bool { return f.e.svc.Status().Objects == 1 })
	var cur defs.LocalDetections
	mustJSON(t, f.e.svc.Current("cam-a", f.at), &cur)
	if len(cur.Objects) != 2 {
		t.Errorf("current = %+v, want the chair and the backpack", cur.Objects)
	}
	for i := 0; i < 20; i++ { // the chair keeps moving: still nothing more
		f.send(t, nil, thing("chair", 0.9, 0.3+0.02*float32(i), 0.6, 0.1, 0.2), pack)
	}
	f.send(t, nil, pack)
	eventually(t, "the last result", func() bool { return f.e.svc.Current("cam-a", f.at) != nil })
	time.Sleep(100 * time.Millisecond)
	if rows := f.events(t); len(rows) != 1 {
		t.Errorf("%d events, want only the backpack's", len(rows))
	}
}
