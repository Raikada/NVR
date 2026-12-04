package events

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/elevate"
	"github.com/bluenviron/mediamtx/internal/store"
)

var oneT0 = time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)

// fakeCloud records what the service puts in the cloud outbox.
type fakeCloud struct {
	mu   sync.Mutex
	rows []*store.CloudOutboxRow
}

func (f *fakeCloud) Insert(_ context.Context, row *store.CloudOutboxRow) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rows = append(f.rows, row)
	return nil
}

// oneHarness is a service on a temporary store with two cameras, a bus
// subscription, and a clock the test sets.
type oneHarness struct {
	t     *testing.T
	st    *store.Store
	svc   *Service
	cloud *fakeCloud
	bus   <-chan Event
	now   time.Time
}

func newOneHarness(t *testing.T) *oneHarness {
	t.Helper()
	st := openStore(t) // has cam-1
	if err := st.Cameras.Insert(context.Background(), &store.Camera{
		ID: "cam-2", Name: "cam-2", SourceType: "rtsp", SourceURL: "rtsp://x/z", Enabled: true,
	}); err != nil {
		t.Fatalf("seed second camera: %v", err)
	}
	h := &oneHarness{t: t, st: st, cloud: &fakeCloud{}, now: oneT0}
	h.restart()
	return h
}

// restart replaces the service by a new one on the same store, as a
// restart of the recorder does: what it knew in memory is gone.
func (h *oneHarness) restart() {
	svc := NewService(h.st.Events, h.st.EventRetention, h.cloud, NewBus())
	svc.now = func() time.Time { return h.now }
	ch, unsub := svc.Subscribe()
	h.t.Cleanup(unsub)
	h.svc, h.bus = svc, ch
}

// report inserts a report that arrived sec seconds after oneT0 and
// returns the event it became part of.
func (h *oneHarness) report(camera, typeID, source, label string, sec int) *Event {
	h.t.Helper()
	at := oneT0.Add(time.Duration(sec) * time.Second)
	h.now = at
	ev := &Event{
		CameraID: camera, TypeID: typeID, Source: source, Label: label,
		OccurredAt: at, ReceivedAt: at, Severity: "info",
		PayloadJSON: json.RawMessage(`{"from":"` + source + `"}`),
	}
	if err := h.svc.Insert(context.Background(), ev); err != nil {
		h.t.Fatalf("insert %s from %s at %d s: %v", typeID, source, sec, err)
	}
	return ev
}

// detection inserts a report as local detection makes it: with its own step.
func (h *oneHarness) detection(camera, typeID, label string, sec int) *Event {
	h.t.Helper()
	at := oneT0.Add(time.Duration(sec) * time.Second)
	h.now = at
	box := [4]float64{0.1, 0.2, 0.3, 0.4}
	ev := &Event{
		CameraID: camera, TypeID: typeID, Source: "local_detection", Label: label,
		OccurredAt: at, ReceivedAt: at, Severity: "info",
		PayloadJSON: json.RawMessage(`{"from":"local_detection","label":"` + label + `"}`),
		Steps: []defs.EventStep{{
			By: defs.EventByLocalDetection, Said: typeID, Label: label, Score: 0.87,
			TrackID: "t1", Box: &box, Model: "yolo26n",
		}},
	}
	if err := h.svc.Insert(context.Background(), ev); err != nil {
		h.t.Fatalf("insert detection %s at %d s: %v", label, sec, err)
	}
	return ev
}

// published returns the messages the bus has carried since the last call.
func (h *oneHarness) published() []Event {
	var out []Event
	for {
		select {
		case ev := <-h.bus:
			out = append(out, ev)
		default:
			return out
		}
	}
}

// rows returns every stored event, oldest first.
func (h *oneHarness) rows() []*store.Event {
	h.t.Helper()
	evs, _, err := h.st.Events.List(context.Background(), store.ListEventsFilter{Limit: 500})
	if err != nil {
		h.t.Fatalf("list: %v", err)
	}
	for i, j := 0, len(evs)-1; i < j; i, j = i+1, j-1 {
		evs[i], evs[j] = evs[j], evs[i]
	}
	return evs
}

func changes(evs []Event) string {
	var out []string
	for _, e := range evs {
		c := string(e.Change)
		if c == "" {
			c = "created"
		}
		out = append(out, c)
	}
	return strings.Join(out, " ")
}

// trail writes a trail as "by/said/label xCount", one entry per step.
func trail(steps []defs.EventStep) string {
	var out []string
	for _, s := range steps {
		e := s.By + "/" + s.Said
		if s.Label != "" {
			e += "/" + s.Label
		}
		if s.Count > 1 {
			e += " x" + strconv.Itoa(s.Count)
		}
		out = append(out, e)
	}
	return strings.Join(out, ", ")
}

func itoa(n int) string { return strconv.Itoa(n) }

// The case the owner described: the camera reports motion, and a second
// later local detection says it is a person. One event, improved.
func TestInsert_MotionThenDetectionIsOneEvent(t *testing.T) {
	h := newOneHarness(t)
	motion := h.report("cam-1", "motion", "amcrest", "", 0)
	if motion.Change != Created || motion.Reports != 1 || len(motion.Steps) != 1 {
		t.Fatalf("the motion report: %+v", motion)
	}
	person := h.detection("cam-1", "person", "person", 1)

	if person.ID != motion.ID {
		t.Fatalf("the person report became event %s, not the motion event %s", person.ID, motion.ID)
	}
	if person.Change != Upgraded {
		t.Fatalf("change %q, want upgraded", person.Change)
	}
	rows := h.rows()
	if len(rows) != 1 {
		t.Fatalf("%d rows, want one", len(rows))
	}
	r := rows[0]
	if r.TypeID != "person" || r.Source != "local_detection" || r.Label != "person" || r.Reports != 2 ||
		r.PayloadJSON != `{"from":"local_detection","label":"person"}` {
		t.Fatalf("the row: %+v", r)
	}
	// The first report's times stay; last_at is the second report's.
	if !r.OccurredAt.Equal(oneT0) || !r.ReceivedAt.Equal(oneT0) || !r.LastAt.Equal(oneT0.Add(time.Second)) {
		t.Fatalf("times: occurred %v received %v last %v", r.OccurredAt, r.ReceivedAt, r.LastAt)
	}
	// Motion is kept 90 days and a person 7: nothing is thrown away early.
	if want := oneT0.Add(90 * 24 * time.Hour); !r.ExpiresAt.Equal(want) {
		t.Fatalf("expires %v, want %v", r.ExpiresAt, want)
	}

	if got := trail(person.Steps); got != "camera/motion, local_detection/person/person" {
		t.Fatalf("trail: %s", got)
	}
	first, second := person.Steps[0], person.Steps[1]
	if first.Source != "amcrest" || !first.At.Equal(oneT0) {
		t.Fatalf("the camera's step: %+v", first)
	}
	if second.Source != "" || second.Score != 0.87 || second.TrackID != "t1" || second.Model != "yolo26n" ||
		second.Box == nil || second.Box[3] != 0.4 || !second.At.Equal(oneT0.Add(time.Second)) {
		t.Fatalf("local detection's step: %+v", second)
	}
	if !person.FirstBy(defs.EventByLocalDetection) || !person.FirstBy(defs.EventByCamera) {
		t.Fatalf("each reporter has reported once: %+v", person.Steps)
	}

	msgs := h.published()
	if changes(msgs) != "created upgraded" || msgs[0].ID != msgs[1].ID {
		t.Fatalf("bus: %s (%s, %s)", changes(msgs), msgs[0].ID, msgs[1].ID)
	}
	if msgs[0].TypeID != "motion" || msgs[1].TypeID != "person" || msgs[1].Label != "person" || len(msgs[1].Steps) != 2 {
		t.Fatalf("bus messages: %+v", msgs)
	}
	// The cloud outbox: one row for the new event and one for the upgrade.
	if len(h.cloud.rows) != 2 || !strings.Contains(h.cloud.rows[1].PayloadJSON, `"TypeID":"person"`) ||
		h.cloud.rows[1].Kind != "event" {
		t.Fatalf("cloud outbox: %d rows", len(h.cloud.rows))
	}

	// Every message can be marshalled: the stream sends it as JSON.
	for _, m := range msgs {
		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatalf("a %q message cannot be marshalled: %v", m.Change, err)
		}
		if m.Change == Upgraded && !strings.Contains(string(raw), `"Change":"upgraded"`) {
			t.Fatalf("the upgrade as JSON: %s", raw)
		}
	}

	// Get reads the same event back.
	got, err := h.svc.Get(context.Background(), motion.ID)
	if err != nil || got.TypeID != "person" || got.Reports != 2 || len(got.Steps) != 2 || got.Change != Created {
		t.Fatalf("get: %+v err %v", got, err)
	}
}

// The other order: local detection first, the camera's motion after.
func TestInsert_DetectionThenMotionIsOneEvent(t *testing.T) {
	h := newOneHarness(t)
	person := h.detection("cam-1", "person", "person", 0)
	motion := h.report("cam-1", "motion", "amcrest", "", 1)

	if motion.ID != person.ID || motion.Change != Repeated {
		t.Fatalf("the motion report: id %s change %q", motion.ID, motion.Change)
	}
	rows := h.rows()
	if len(rows) != 1 || rows[0].TypeID != "person" || rows[0].Source != "local_detection" || rows[0].Reports != 2 ||
		rows[0].PayloadJSON != `{"from":"local_detection","label":"person"}` {
		t.Fatalf("rows: %+v", rows)
	}
	// *ev is the event as stored, not the report.
	if motion.TypeID != "person" || motion.Source != "local_detection" || motion.Label != "person" {
		t.Fatalf("Insert handed back: %+v", motion)
	}
	if got := trail(motion.Steps); got != "local_detection/person/person, camera/motion" {
		t.Fatalf("trail: %s", got)
	}
	if msgs := h.published(); changes(msgs) != "created repeated" || msgs[1].ID != person.ID {
		t.Fatalf("bus: %s", changes(msgs))
	}
	// A repeat is not sent to the cloud again.
	if len(h.cloud.rows) != 1 {
		t.Fatalf("cloud outbox: %d rows", len(h.cloud.rows))
	}
}

// The camera itself says person, then local detection agrees.
func TestInsert_CameraPersonThenDetection(t *testing.T) {
	h := newOneHarness(t)
	cam := h.report("cam-1", "person", "amcrest", "", 0)
	if cam.Label != "" {
		t.Fatalf("the camera gave no label: %q", cam.Label)
	}
	det := h.detection("cam-1", "person", "person", 2)
	if det.ID != cam.ID || det.Change != Repeated {
		t.Fatalf("detection: id %s change %q", det.ID, det.Change)
	}
	rows := h.rows()
	if len(rows) != 1 || rows[0].Label != "person" || rows[0].Source != "amcrest" || rows[0].TypeID != "person" ||
		rows[0].PayloadJSON != `{"from":"amcrest"}` {
		t.Fatalf("rows: %+v", rows[0])
	}
	if !det.FirstBy(defs.EventByLocalDetection) {
		t.Fatalf("local detection's first report: FirstBy must be true: %+v", det.Steps)
	}
	again := h.detection("cam-1", "person", "person", 5)
	if again.ID != cam.ID || again.Change != Repeated {
		t.Fatalf("second detection: id %s change %q", again.ID, again.Change)
	}
	if again.FirstBy(defs.EventByLocalDetection) {
		t.Fatalf("local detection's second report: FirstBy must be false: %+v", again.Steps)
	}
	if got := trail(again.Steps); got != "camera/person, local_detection/person/person x2" {
		t.Fatalf("trail: %s", got)
	}
	if last := again.Steps[1].LastAt; last == nil || !last.Equal(oneT0.Add(5*time.Second)) || !again.Steps[1].At.Equal(oneT0.Add(2*time.Second)) {
		t.Fatalf("the merged step's times: %+v", again.Steps[1])
	}
	if changes(h.published()) != "created repeated repeated" {
		t.Fatal("bus")
	}
}

func TestInsert_WhatStaysItsOwnEvent(t *testing.T) {
	h := newOneHarness(t)
	person := h.report("cam-1", "person", "amcrest", "", 0)

	// A doorbell press during a person event.
	bell := h.report("cam-1", "doorbell", "amcrest", "", 5)
	if bell.ID == person.ID || bell.Change != Created || trail(bell.Steps) != "camera/doorbell" {
		t.Fatalf("doorbell: %+v", bell)
	}
	// A second press: every press is its own event.
	if again := h.report("cam-1", "doorbell", "amcrest", "", 6); again.ID == bell.ID || again.Change != Created {
		t.Fatalf("second doorbell press joined the first")
	}
	// A vehicle while the person event is open.
	car := h.detection("cam-1", "vehicle", "car", 7)
	if car.ID == person.ID || car.Change != Created || car.Label != "car" {
		t.Fatalf("vehicle: %+v", car)
	}
	// The same thing at another camera.
	other := h.report("cam-2", "person", "amcrest", "", 8)
	if other.ID == person.ID || other.Change != Created {
		t.Fatalf("the other camera's person joined cam-1's")
	}
	// A truck is the same sort of thing as the car; a knife is not a backpack.
	if truck := h.detection("cam-1", "vehicle", "truck", 9); truck.ID != car.ID || truck.Label != "car" {
		t.Fatalf("truck: id %s label %q", truck.ID, truck.Label)
	}
	pack := h.detection("cam-1", "object", "backpack", 10)
	knife := h.detection("cam-1", "object", "knife", 11)
	if pack.ID == knife.ID || pack.Change != Created || knife.Change != Created {
		t.Fatalf("backpack and knife are one event")
	}
	if again := h.detection("cam-1", "object", "knife", 12); again.ID != knife.ID || again.Change != Repeated {
		t.Fatalf("the second knife report: %+v", again)
	}
	// An event without a camera is never joined.
	a := &Event{TypeID: "motion", Source: "recorder", ReceivedAt: h.now}
	b := &Event{TypeID: "motion", Source: "recorder", ReceivedAt: h.now}
	if err := h.svc.Insert(context.Background(), a); err == nil {
		// events.camera_id is NOT NULL with a foreign key; whatever the
		// store says, the two must not have been joined.
		_ = h.svc.Insert(context.Background(), b)
		if a.ID == b.ID {
			t.Fatal("two reports without a camera were joined")
		}
	}

	// person, 2 doorbells, vehicle, cam-2 person, backpack, knife.
	if rows := h.rows(); len(rows) != 7 {
		t.Fatalf("%d rows, want 7", len(rows))
	}
}

// Who a step is by comes from the source.
func TestInsert_StepReporter(t *testing.T) {
	h := newOneHarness(t)
	for i, c := range []struct{ typeID, source, by, stepSource string }{
		{"bookmark", "user", defs.EventByUser, ""},
		{"talk", "ai", defs.EventByAssistant, ""},
		{"camera_offline", "health", defs.EventByRecorder, ""},
		{"camera_online", "recorder", defs.EventByRecorder, ""},
		{"tamper", "onvif", defs.EventByCamera, "onvif"},
		{"line_cross", "amcrest", defs.EventByCamera, "amcrest"},
		{"motion", "local_detection", defs.EventByLocalDetection, ""},
	} {
		ev := h.report("cam-2", c.typeID, c.source, "", i*1000)
		if len(ev.Steps) != 1 {
			t.Fatalf("%s: %d steps", c.typeID, len(ev.Steps))
		}
		st := ev.Steps[0]
		if st.By != c.by || st.Source != c.stepSource || st.Said != c.typeID || !st.At.Equal(ev.ReceivedAt) {
			t.Errorf("%s from %s: step %+v", c.typeID, c.source, st)
		}
		row, err := h.st.Events.GetByID(context.Background(), ev.ID)
		if err != nil || !strings.Contains(row.StepsJSON, `"by":"`+c.by+`"`) {
			t.Errorf("%s: stored trail %q err %v", c.typeID, row.StepsJSON, err)
		}
	}
}

func TestInsert_UpgradeWindow(t *testing.T) {
	h := newOneHarness(t)
	motion := h.report("cam-1", "motion", "amcrest", "", 0)
	// 29 s after the motion began: still that motion.
	early := h.detection("cam-1", "animal", "dog", 29)
	if early.ID != motion.ID || early.Change != Upgraded || early.TypeID != "animal" || early.Label != "dog" {
		t.Fatalf("29 s: %+v", early)
	}

	m2 := h.report("cam-2", "motion", "amcrest", "", 0)
	// 31 s after: the motion was something else.
	late := h.detection("cam-2", "animal", "dog", 31)
	if late.ID == m2.ID || late.Change != Created {
		t.Fatalf("31 s: %+v", late)
	}
	// Motion after that joins the named event, not the older motion event.
	if m := h.report("cam-2", "motion", "amcrest", "", 40); m.ID != late.ID || m.Change != Repeated || m.TypeID != "animal" {
		t.Fatalf("motion after the dog: %+v", m)
	}
	rows := h.rows()
	if len(rows) != 3 {
		t.Fatalf("%d rows, want 3", len(rows))
	}
	// An upgraded event is never upgraded again: a person is a second event.
	if p := h.detection("cam-1", "person", "person", 30); p.ID == motion.ID || p.Change != Created {
		t.Fatalf("person after the dog: %+v", p)
	}
}

// Ten motion reports in five minutes are one event; the one at ten
// minutes begins a second.
func TestInsert_RepeatsAreCounted(t *testing.T) {
	h := newOneHarness(t)
	first := h.report("cam-1", "motion", "amcrest", "", 0)
	var last *Event
	for i := 1; i < 10; i++ {
		last = h.report("cam-1", "motion", "amcrest", "", i*33) // the tenth at 4:57
		if last.ID != first.ID || last.Change != Repeated {
			t.Fatalf("report %d: id %s change %q", i+1, last.ID, last.Change)
		}
	}
	rows := h.rows()
	if len(rows) != 1 || rows[0].Reports != 10 {
		t.Fatalf("rows: %d, reports %d", len(rows), rows[0].Reports)
	}
	if len(last.Steps) != 1 || last.Steps[0].Count != 10 || last.Reports != 10 {
		t.Fatalf("trail: %+v", last.Steps)
	}
	if at := last.Steps[0].LastAt; at == nil || !at.Equal(oneT0.Add(297*time.Second)) || !last.LastAt.Equal(*at) {
		t.Fatalf("the latest report's time: %+v, event %v", last.Steps[0], last.LastAt)
	}
	if !last.Steps[0].At.Equal(oneT0) {
		t.Fatalf("the step's own time moved: %v", last.Steps[0].At)
	}
	if last.FirstBy(defs.EventByCamera) {
		t.Fatal("ten camera reports: FirstBy must be false")
	}

	// Kept alive every two minutes until the ten-minute cap.
	for _, sec := range []int{400, 500, 599} {
		if ev := h.report("cam-1", "motion", "amcrest", "", sec); ev.ID != first.ID {
			t.Fatalf("report at %d s began a new event", sec)
		}
	}
	eleventh := h.report("cam-1", "motion", "amcrest", "", 600)
	if eleventh.ID == first.ID || eleventh.Change != Created || eleventh.Reports != 1 {
		t.Fatalf("the report at ten minutes: %+v", eleventh)
	}
	if rows := h.rows(); len(rows) != 2 || rows[0].Reports != 13 {
		t.Fatalf("rows: %d", len(rows))
	}
	if int(elevate.Longest/time.Second) != 600 {
		t.Fatalf("this test assumes a ten-minute cap, got %v", elevate.Longest)
	}
}

// Three minutes of quiet ends an event.
func TestInsert_QuietEndsAnEvent(t *testing.T) {
	h := newOneHarness(t)
	first := h.report("cam-1", "person", "amcrest", "", 0)
	if ev := h.report("cam-1", "person", "amcrest", "", 179); ev.ID != first.ID {
		t.Fatal("a report 2:59 later began a new event")
	}
	if ev := h.report("cam-1", "person", "amcrest", "", 179+180); ev.ID == first.ID {
		t.Fatal("a report three minutes after the latest joined the event")
	}
	// A motion report joins a person event but does not keep it alive
	// for the next person report.
	h2 := newOneHarness(t)
	p := h2.report("cam-1", "person", "amcrest", "", 0)
	if m := h2.report("cam-1", "motion", "amcrest", "", 170); m.ID != p.ID {
		t.Fatal("motion at 2:50 did not join the person event")
	}
	if p2 := h2.report("cam-1", "person", "amcrest", "", 190); p2.ID == p.ID || p2.Change != Created {
		t.Fatal("person at 3:10 joined an event whose last person report was at 0:00")
	}
}

// After a restart the service knows nothing in memory; the next report
// still joins the event that is in the store.
func TestInsert_JoinsAcrossARestart(t *testing.T) {
	h := newOneHarness(t)
	motion := h.report("cam-1", "motion", "amcrest", "", 0)
	person := h.report("cam-2", "person", "amcrest", "", 0)
	h.report("cam-2", "person", "amcrest", "", 100) // last_at 1:40

	h.restart()
	up := h.detection("cam-1", "person", "person", 3)
	if up.ID != motion.ID || up.Change != Upgraded {
		t.Fatalf("after a restart the person report: id %s change %q", up.ID, up.Change)
	}
	// By its latest report (1:40), not its first: 4:00 is within three minutes.
	rep := h.report("cam-2", "person", "amcrest", "", 240)
	if rep.ID != person.ID || rep.Change != Repeated || rep.Reports != 3 {
		t.Fatalf("after a restart the repeat: %+v", rep)
	}
	if len(h.rows()) != 2 {
		t.Fatalf("%d rows", len(h.rows()))
	}

	// An event that was over before the restart is not joined.
	h.restart()
	if ev := h.report("cam-1", "person", "amcrest", "", 3+180); ev.ID == motion.ID {
		t.Fatal("after a restart a report joined an event that had gone quiet")
	}
}

// The event a report would join was deleted: the report is a new event.
func TestInsert_DeletedEventIsNotJoined(t *testing.T) {
	h := newOneHarness(t)
	first := h.report("cam-1", "person", "amcrest", "", 0)
	if _, err := h.st.DB.Exec(`DELETE FROM events WHERE id = ?`, first.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	second := h.report("cam-1", "person", "amcrest", "", 5)
	if second.ID == first.ID || second.Change != Created || second.Reports != 1 {
		t.Fatalf("after the delete: %+v", second)
	}
	// And the one after that joins the new event.
	if third := h.report("cam-1", "person", "amcrest", "", 6); third.ID != second.ID || third.Change != Repeated {
		t.Fatalf("the next report: %+v", third)
	}
	if rows := h.rows(); len(rows) != 1 || rows[0].Reports != 2 {
		t.Fatalf("rows: %+v", rows)
	}
}

// A row written before the trail existed is joined like any other; its
// own report becomes the first step.
func TestInsert_JoinsARowFromBefore(t *testing.T) {
	h := newOneHarness(t)
	if err := h.st.Events.Insert(context.Background(), &store.Event{
		ID: "old", CameraID: "cam-1", TypeID: "motion", Source: "onvif",
		OccurredAt: oneT0, ReceivedAt: oneT0, ExpiresAt: oneT0.Add(time.Hour),
	}); err != nil {
		t.Fatalf("insert: %v", err)
	}
	got, err := h.svc.Get(context.Background(), "old")
	if err != nil || len(got.Steps) != 0 || got.Reports != 1 || got.Assistant != nil || !got.LastAt.IsZero() {
		t.Fatalf("a row from before reads as: %+v err %v", got, err)
	}
	up := h.detection("cam-1", "person", "person", 2)
	if up.ID != "old" || up.Change != Upgraded {
		t.Fatalf("upgrade of a row from before: %+v", up)
	}
	if got := trail(up.Steps); got != "camera/motion, local_detection/person/person" || up.Steps[0].Source != "onvif" {
		t.Fatalf("trail: %s", got)
	}
}

// A trail never grows past maxSteps report entries.
func TestInsert_TrailIsBounded(t *testing.T) {
	h := newOneHarness(t)
	first := h.report("cam-1", "vehicle", "src-0", "", 0)
	var last *Event
	for i := 1; i < 20; i++ {
		last = h.report("cam-1", "vehicle", "src-"+itoa(i), "", i)
		if last.ID != first.ID {
			t.Fatalf("report %d began a new event", i)
		}
	}
	if len(last.Steps) != maxSteps || last.Reports != 20 {
		t.Fatalf("%d steps, %d reports", len(last.Steps), last.Reports)
	}
	total := 0
	for _, s := range last.Steps {
		if s.Count > 1 {
			total += s.Count
		} else {
			total++
		}
	}
	if total != 20 || last.Steps[maxSteps-1].Count != 9 {
		t.Fatalf("the steps stand for %d reports; last step %+v", total, last.Steps[maxSteps-1])
	}
}

func TestJudge(t *testing.T) {
	h := newOneHarness(t)
	ctx := context.Background()
	ev := h.report("cam-1", "person", "amcrest", "", 0)
	h.published()

	h.now = oneT0.Add(4 * time.Second)
	got, err := h.svc.Judge(ctx, ev.ID, Judgement{
		Task: defs.EventTaskNotification, Model: "claude-opus-5-5", Title: "Courier at the door",
		Summary: "A courier left a parcel and walked away.", Urgency: "low",
	})
	if err != nil {
		t.Fatalf("judge: %v", err)
	}
	if got.Change != Judged || got.ID != ev.ID || got.Reports != 1 || !got.LastAt.IsZero() {
		t.Fatalf("judged event: %+v", got)
	}
	a := got.Assistant
	if a == nil || a.Task != "notification" || a.Title != "Courier at the door" || a.Urgency != "low" ||
		a.Summary != "A courier left a parcel and walked away." || a.Model != "claude-opus-5-5" ||
		!a.At.Equal(oneT0.Add(4*time.Second)) || a.Score != nil {
		t.Fatalf("assistant: %+v", a)
	}
	if trail(got.Steps) != "camera/person, assistant/notification" {
		t.Fatalf("trail: %s", trail(got.Steps))
	}
	st := got.Steps[1]
	if st.Title != a.Title || st.Text != a.Summary || st.Urgency != "low" || st.Model != a.Model || !st.At.Equal(a.At) {
		t.Fatalf("the assistant's step: %+v", st)
	}
	if got.UpdatedAt.IsZero() {
		t.Fatal("updated_at not set")
	}

	// Triage afterwards adds its step and leaves the judgement about
	// this event alone.
	score := 72
	when := oneT0.Add(time.Minute)
	got, err = h.svc.Judge(ctx, ev.ID, Judgement{
		Task: defs.EventTaskTriage, Model: "claude-opus-5-5", Summary: "Someone at the door at night.",
		Score: &score, Category: "visitor", At: when,
	})
	if err != nil {
		t.Fatalf("judge triage: %v", err)
	}
	if got.Assistant == nil || got.Assistant.Task != "notification" || got.Assistant.Title != "Courier at the door" {
		t.Fatalf("triage replaced the notification's judgement: %+v", got.Assistant)
	}
	if trail(got.Steps) != "camera/person, assistant/notification, assistant/triage" {
		t.Fatalf("trail: %s", trail(got.Steps))
	}
	if st := got.Steps[2]; st.Text != "Scored 72 of 100. Someone at the door at night." || !st.At.Equal(when) {
		t.Fatalf("triage step: %+v", st)
	}

	// A second notification judgement replaces the first, step and all.
	got, err = h.svc.Judge(ctx, ev.ID, Judgement{
		Task: defs.EventTaskNotification, Model: "m", Title: "Second look", Summary: "Still a courier.",
	})
	if err != nil || got.Assistant.Title != "Second look" || len(got.Steps) != 3 || got.Steps[1].Title != "Second look" {
		t.Fatalf("second notification judgement: %+v err %v", got, err)
	}

	msgs := h.published()
	if changes(msgs) != "judged judged judged" || msgs[0].ID != ev.ID || msgs[0].Assistant == nil {
		t.Fatalf("bus: %s", changes(msgs))
	}
	// A judgement is not sent to the cloud and is not a report.
	if len(h.cloud.rows) != 1 {
		t.Fatalf("cloud outbox: %d rows", len(h.cloud.rows))
	}
	// The next report still joins, and keeps the assistant's steps.
	rep := h.report("cam-1", "person", "amcrest", "", 90)
	if rep.ID != ev.ID || rep.Reports != 2 || rep.Assistant == nil ||
		trail(rep.Steps) != "camera/person x2, assistant/notification, assistant/triage" {
		t.Fatalf("a report after the judgement: %s", trail(rep.Steps))
	}
}

// Triage alone fills the judgement, and a later triage replaces it.
func TestJudge_TriageOnly(t *testing.T) {
	h := newOneHarness(t)
	ctx := context.Background()
	ev := h.report("cam-1", "vehicle", "amcrest", "", 0)
	one, two := 10, 90
	got, err := h.svc.Judge(ctx, ev.ID, Judgement{Task: defs.EventTaskTriage, Model: "m", Summary: "A car passing.", Score: &one, Category: "traffic"})
	if err != nil || got.Assistant == nil || got.Assistant.Task != "triage" || *got.Assistant.Score != 10 || got.Assistant.Category != "traffic" {
		t.Fatalf("triage: %+v err %v", got, err)
	}
	got, err = h.svc.Judge(ctx, ev.ID, Judgement{Task: defs.EventTaskTriage, Model: "m", Summary: "A car that stopped.", Score: &two})
	if err != nil || *got.Assistant.Score != 90 || len(got.Steps) != 2 || got.Steps[1].Text != "Scored 90 of 100. A car that stopped." {
		t.Fatalf("second triage: %+v err %v", got, err)
	}
}

// Once the assistant has said an event deserves attention, a later
// judgement does not take that back.
func TestJudge_AlertSticks(t *testing.T) {
	h := newOneHarness(t)
	ctx := context.Background()
	ev := h.report("cam-1", "person", "amcrest", "", 0)
	high, low := 80, 15
	got, err := h.svc.Judge(ctx, ev.ID, Judgement{Task: defs.EventTaskTriage, Model: "m", Summary: "Someone at the window.", Score: &high, Alert: true})
	if err != nil || !got.Assistant.Alert {
		t.Fatalf("flagged: %+v err %v", got.Assistant, err)
	}
	got, err = h.svc.Judge(ctx, ev.ID, Judgement{Task: defs.EventTaskTriage, Model: "m", Summary: "They left.", Score: &low})
	if err != nil || !got.Assistant.Alert || *got.Assistant.Score != 15 {
		t.Fatalf("after a lower score: %+v err %v", got.Assistant, err)
	}
	other := h.report("cam-2", "person", "amcrest", "", 0)
	got, err = h.svc.Judge(ctx, other.ID, Judgement{Task: defs.EventTaskTriage, Model: "m", Summary: "A neighbour.", Score: &low})
	if err != nil || got.Assistant.Alert {
		t.Fatalf("let go: %+v err %v", got.Assistant, err)
	}
}

// The assistant raises an event by its own choice: an event nobody
// judged becomes an alert with the reason, a judged one keeps its
// verdict, and a later triage score does not take the alert back.
func TestJudge_Raise(t *testing.T) {
	h := newOneHarness(t)
	ctx := context.Background()
	ev := h.report("cam-1", "person", "amcrest", "", 0)
	got, err := h.svc.Judge(ctx, ev.ID, Judgement{Task: defs.EventTaskAlert, Model: "m", Summary: "A courier left a parcel."})
	if err != nil || got.Assistant == nil || !got.Assistant.Alert || got.Assistant.Task != "alert" || got.Assistant.Summary != "A courier left a parcel." {
		t.Fatalf("raised: %+v err %v", got.Assistant, err)
	}
	if last := got.Steps[len(got.Steps)-1]; last.Said != "alert" || last.Text != "Raised to an alert. A courier left a parcel." {
		t.Fatalf("step: %+v", last)
	}
	low := 12
	got, err = h.svc.Judge(ctx, ev.ID, Judgement{Task: defs.EventTaskTriage, Model: "m", Summary: "A delivery.", Score: &low})
	if err != nil || !got.Assistant.Alert || got.Assistant.Task != "triage" || *got.Assistant.Score != 12 {
		t.Fatalf("scored after: %+v err %v", got.Assistant, err)
	}

	other := h.report("cam-2", "vehicle", "amcrest", "", 0)
	if _, err = h.svc.Judge(ctx, other.ID, Judgement{Task: defs.EventTaskNotification, Model: "m", Title: "Van", Summary: "A van stopped.", Urgency: "low"}); err != nil {
		t.Fatal(err)
	}
	got, err = h.svc.Judge(ctx, other.ID, Judgement{Task: defs.EventTaskAlert, Model: "m", Summary: "The van the owner asked about."})
	if err != nil || !got.Assistant.Alert || got.Assistant.Task != "notification" || got.Assistant.Title != "Van" {
		t.Fatalf("raised over a decision: %+v err %v", got.Assistant, err)
	}
}

func TestJudge_Errors(t *testing.T) {
	h := newOneHarness(t)
	ctx := context.Background()
	ev := h.report("cam-1", "person", "amcrest", "", 0)
	h.published()

	if _, err := h.svc.Judge(ctx, "no-such-event", Judgement{Task: defs.EventTaskNotification, Summary: "x"}); !errors.Is(err, store.ErrEventNotFound) {
		t.Fatalf("missing id: %v", err)
	}
	if _, err := h.svc.Judge(ctx, ev.ID, Judgement{Task: defs.EventTaskNotification, Summary: "  "}); err == nil {
		t.Fatal("an empty summary must be an error")
	}
	if _, err := h.svc.Judge(ctx, ev.ID, Judgement{Task: "guess", Summary: "x"}); err == nil {
		t.Fatal("an unknown task must be an error")
	}
	if _, err := h.svc.Judge(ctx, "", Judgement{Task: defs.EventTaskTriage, Summary: "x"}); err == nil {
		t.Fatal("an empty id must be an error")
	}
	if msgs := h.published(); len(msgs) != 0 {
		t.Fatalf("a failed judgement was published: %s", changes(msgs))
	}
	got, _ := h.svc.Get(ctx, ev.ID)
	if got.Assistant != nil || len(got.Steps) != 1 {
		t.Fatalf("a failed judgement changed the event: %+v", got)
	}
}

// Bad JSON in a column reads as empty, never as an error.
func TestRowToEvent_BadJSON(t *testing.T) {
	h := newOneHarness(t)
	ev := h.report("cam-1", "person", "amcrest", "", 0)
	if _, err := h.st.DB.Exec(`UPDATE events SET steps_json = '{not json', assistant_json = '[1' WHERE id = ?`, ev.ID); err != nil {
		t.Fatalf("spoil: %v", err)
	}
	got, err := h.svc.Get(context.Background(), ev.ID)
	if err != nil || got.Steps != nil || got.Assistant != nil {
		t.Fatalf("spoiled columns: %+v err %v", got, err)
	}
	page, _, err := h.svc.List(context.Background(), ListFilter{})
	if err != nil || len(page) != 1 {
		t.Fatalf("list with spoiled columns: %d err %v", len(page), err)
	}
	// A report still joins it.
	if rep := h.report("cam-1", "person", "amcrest", "", 1); rep.ID != ev.ID || trail(rep.Steps) != "camera/person x2" {
		t.Fatalf("join on spoiled columns: %s", trail(rep.Steps))
	}
}

func TestList_ByLabel(t *testing.T) {
	h := newOneHarness(t)
	h.detection("cam-1", "animal", "dog", 0)
	h.detection("cam-2", "animal", "cat", 0)
	h.detection("cam-1", "vehicle", "car", 1)
	page, _, err := h.svc.List(context.Background(), ListFilter{Labels: []string{"dog", "car"}})
	if err != nil || len(page) != 2 {
		t.Fatalf("list by label: %d err %v", len(page), err)
	}
	for _, e := range page {
		if e.Label != "dog" && e.Label != "car" {
			t.Fatalf("list by label returned %q", e.Label)
		}
	}
}

// Many reports at once for one camera: deciding and writing are one
// step, so they end in one row. Run with -race.
func TestInsert_ConcurrentReportsAreOneEvent(t *testing.T) {
	h := newOneHarness(t)
	const n = 24
	var wg sync.WaitGroup
	ids := make([]string, n)
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			typeID, source, label := "motion", "amcrest", ""
			if i%2 == 1 {
				typeID, source, label = "person", "local_detection", "person"
			}
			ev := &Event{
				CameraID: "cam-1", TypeID: typeID, Source: source, Label: label,
				ReceivedAt: oneT0.Add(time.Duration(i) * time.Millisecond),
			}
			errs[i] = h.svc.Insert(context.Background(), ev)
			ids[i] = ev.ID
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
		if ids[i] != ids[0] {
			t.Fatalf("report %d became event %s, report 0 became %s", i, ids[i], ids[0])
		}
	}
	rows := h.rows()
	if len(rows) != 1 || rows[0].Reports != n || rows[0].TypeID != "person" {
		t.Fatalf("%d rows; first: %+v", len(rows), rows[0])
	}
	msgs := h.published()
	created, upgraded := 0, 0
	for _, m := range msgs {
		switch m.Change {
		case Created:
			created++
		case Upgraded:
			upgraded++
		}
	}
	// One Created; at most one Upgraded (none when a person report came first).
	if len(msgs) != n || created != 1 || upgraded > 1 {
		t.Fatalf("bus: %d messages, %d created, %d upgraded", len(msgs), created, upgraded)
	}
}

// A join that changed the row but failed before the service's table of
// open events was told leaves the table behind the store. The next
// report must be placed by what the store holds: a vehicle is a second
// event, never a person event turned into a vehicle one.
func TestOneEvent_TableBehindTheStore(t *testing.T) {
	h := newOneHarness(t)
	ctx := context.Background()
	m := h.report("cam-1", "motion", "onvif", "", 0)
	h.published()

	// The upgrade reaches the store, the service never hears of it.
	if _, err := h.st.Events.Join(ctx, store.EventJoin{
		ID: m.ID, At: oneT0.Add(time.Second), StepsJSON: `[]`,
		Label: "person", TypeID: "person", Source: "local_detection",
	}); err != nil {
		t.Fatalf("join behind the service's back: %v", err)
	}

	v := h.detection("cam-1", "vehicle", "car", 5)
	if v.ID == m.ID || v.Change != Created || v.TypeID != "vehicle" {
		t.Fatalf("the vehicle report: id %s (motion event %s) change %q type %s", v.ID, m.ID, v.Change, v.TypeID)
	}
	got, err := h.st.Events.GetByID(ctx, m.ID)
	if err != nil || got.TypeID != "person" || got.Label != "person" || got.Reports != 2 {
		t.Fatalf("the person event after the vehicle report: %+v err %v", got, err)
	}

	// The table now knows both: each kind joins its own event.
	if p := h.detection("cam-1", "person", "person", 6); p.ID != m.ID || p.Change != Repeated {
		t.Fatalf("a person report: id %s change %q, want the person event repeated", p.ID, p.Change)
	}
	if v2 := h.detection("cam-1", "vehicle", "car", 7); v2.ID != v.ID || v2.Change != Repeated {
		t.Fatalf("a second vehicle report: id %s change %q, want the vehicle event repeated", v2.ID, v2.Change)
	}
}

// Local detection's picture time reaches the store when its report joins
// an event received after the picture was taken; a camera's own time,
// which is not on the recorder's clock, does not.
func TestOneEvent_JoinKeepsThePictureTime(t *testing.T) {
	h := newOneHarness(t)
	ctx := context.Background()
	hour := oneT0.Add(time.Hour)
	insert := func(camera, typeID, source string, occurred, received time.Time) *Event {
		t.Helper()
		h.now = received
		ev := &Event{
			CameraID: camera, TypeID: typeID, Source: source,
			OccurredAt: occurred, ReceivedAt: received, Severity: "info",
		}
		if err := h.svc.Insert(ctx, ev); err != nil {
			t.Fatalf("insert %s from %s: %v", typeID, source, err)
		}
		return ev
	}
	inHourBefore := func(camera string) int {
		t.Helper()
		evs, err := h.st.Footage.EventsIn(ctx, camera, oneT0, hour)
		if err != nil {
			t.Fatalf("events in the hour before: %v", err)
		}
		return len(evs)
	}

	received := hour.Add(100 * time.Millisecond)
	m := insert("cam-1", "motion", "onvif", received, received)
	v := insert("cam-1", "vehicle", "local_detection", hour.Add(-400*time.Millisecond), hour.Add(400*time.Millisecond))
	if v.ID != m.ID || v.Change != Upgraded {
		t.Fatalf("the vehicle report: id %s change %q, want the motion event upgraded", v.ID, v.Change)
	}
	if !v.OccurredAt.Equal(received) || !v.ReceivedAt.Equal(received) {
		t.Fatalf("the event's own times moved: occurred %v received %v", v.OccurredAt, v.ReceivedAt)
	}
	if n := inHourBefore("cam-1"); n != 1 {
		t.Fatalf("the hour the picture is from holds %d events, want 1", n)
	}

	// A camera whose clock is behind: its time says nothing.
	m2 := insert("cam-2", "motion", "onvif", received, received)
	p := insert("cam-2", "person", "onvif", hour.Add(-10*time.Minute), hour.Add(400*time.Millisecond))
	if p.ID != m2.ID || p.Change != Upgraded {
		t.Fatalf("the camera's person report: id %s change %q", p.ID, p.Change)
	}
	if n := inHourBefore("cam-2"); n != 0 {
		t.Fatalf("a camera's own clock moved the event into the hour before: %d events", n)
	}
}
