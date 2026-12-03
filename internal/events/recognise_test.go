package events

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/store"
)

func eventIDs(evs []*Event) string {
	var out []string
	for _, e := range evs {
		out = append(out, e.ID)
	}
	return strings.Join(out, " ")
}

// Faces and then a vehicle are recognised on one event: both end up on
// it, each with its own step, and nothing else about the event changes.
func TestRecognise(t *testing.T) {
	h := newOneHarness(t)
	ctx := context.Background()
	ev := h.detection("cam-1", "person", "person", 0)
	if _, err := h.svc.Judge(ctx, ev.ID, Judgement{
		Task: defs.EventTaskNotification, Model: "claude-opus-5-5", Title: "Someone at the door",
		Summary: "A woman walks up to the door.", Urgency: "normal", At: oneT0.Add(time.Second),
	}); err != nil {
		t.Fatalf("judge: %v", err)
	}
	before, err := h.svc.Get(ctx, ev.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if before.Recognised != nil {
		t.Fatalf("a new event has a recognition: %+v", before.Recognised)
	}
	h.published()
	cloudBefore := len(h.cloud.rows)

	// Face recognition: Makayla for sure, somebody possibly Ann, a stranger.
	h.now = oneT0.Add(3 * time.Second)
	faces := []defs.EventFace{
		{Box: [4]float64{0.4, 0.1, 0.1, 0.2}, Match: defs.FaceMatchSure, ProfileID: "p-mak", Name: "Makayla", Similarity: 0.61},
		{Box: [4]float64{0.6, 0.1, 0.1, 0.2}, Match: defs.FaceMatchPossible, ProfileID: "p-ann", Name: "Ann", Similarity: 0.4},
		{Box: [4]float64{0.1, 0.1, 0.1, 0.2}, Match: defs.FaceMatchUnknown},
	}
	got, err := h.svc.Recognise(ctx, ev.ID, Recognition{
		Faces: faces,
		Step: defs.EventStep{
			By: defs.EventByFaceRecognition, Said: defs.EventSaidFace, Label: "Makayla", Score: 0.61,
			Model: "sface_2021dec", Text: "Face match: Makayla.",
		},
	})
	if err != nil {
		t.Fatalf("recognise faces: %v", err)
	}
	if got.Change != Recognised || got.ID != ev.ID {
		t.Fatalf("change %q id %s", got.Change, got.ID)
	}
	if got.Recognised == nil || !reflect.DeepEqual(got.Recognised.Faces, faces) || got.Recognised.Vehicle != nil {
		t.Fatalf("recognised: %+v", got.Recognised)
	}
	if trail(got.Steps) != "local_detection/person/person, assistant/notification, face_recognition/face/Makayla" {
		t.Fatalf("trail: %s", trail(got.Steps))
	}
	if st := got.Steps[2]; !st.At.Equal(oneT0.Add(3*time.Second)) || st.Score != 0.61 || st.Model != "sface_2021dec" || st.Text != "Face match: Makayla." {
		t.Fatalf("face step: %+v", st)
	}
	row, _ := h.st.Events.GetByID(ctx, ev.ID)
	// Only a sure face is searchable; a possible one and a stranger are not.
	if row.Known != " p-mak " || row.Plate != "" {
		t.Fatalf("known %q plate %q", row.Known, row.Plate)
	}
	// A stranger is a box and nothing more.
	var stored defs.EventRecognition
	if err := json.Unmarshal([]byte(row.RecognisedJSON), &stored); err != nil {
		t.Fatalf("stored recognition: %v", err)
	}
	if raw, _ := json.Marshal(stored.Faces[2]); string(raw) != `{"box":[0.1,0.1,0.1,0.2],"match":"unknown"}` {
		t.Fatalf("a stranger's face is stored as %s", raw)
	}

	// The assistant then recognises her truck by its look and plate.
	truck := &defs.EventVehicle{
		Match: defs.VehicleMatchSure, How: defs.VehicleHowLookAndPlate, ProfileID: "v-truck", Name: "Makayla's truck",
		OwnerID: "p-mak", OwnerName: "Makayla", Plate: "ABC1234", PlateReadable: true,
		Description: "white pickup", Model: "claude-opus-5-5",
	}
	when := oneT0.Add(6 * time.Second)
	got, err = h.svc.Recognise(ctx, ev.ID, Recognition{
		Vehicle: truck,
		Step: defs.EventStep{
			At: when, By: defs.EventByAssistant, Said: defs.EventSaidVehicle, Label: "Makayla's truck",
			Model: "claude-opus-5-5", Text: "Vehicle: Makayla's truck, plate ABC1234.",
		},
	})
	if err != nil {
		t.Fatalf("recognise vehicle: %v", err)
	}
	if !reflect.DeepEqual(got.Recognised.Faces, faces) {
		t.Fatalf("the vehicle replaced the faces: %+v", got.Recognised.Faces)
	}
	if !reflect.DeepEqual(got.Recognised.Vehicle, truck) {
		t.Fatalf("vehicle: %+v", got.Recognised.Vehicle)
	}
	wantTrail := "local_detection/person/person, assistant/notification, face_recognition/face/Makayla, assistant/vehicle/Makayla's truck"
	if trail(got.Steps) != wantTrail {
		t.Fatalf("trail: %s", trail(got.Steps))
	}
	if !got.Steps[3].At.Equal(when) {
		t.Fatalf("vehicle step time: %v", got.Steps[3].At)
	}
	row, _ = h.st.Events.GetByID(ctx, ev.ID)
	if row.Known != " p-mak v-truck " || row.Plate != "ABC1234" {
		t.Fatalf("known %q plate %q", row.Known, row.Plate)
	}

	// A better later look replaces the faces and their step; the vehicle stays.
	better := []defs.EventFace{{Box: [4]float64{0.4, 0.1, 0.2, 0.3}, Match: defs.FaceMatchSure, ProfileID: "p-mak", Name: "Makayla", Similarity: 0.72}}
	got, err = h.svc.Recognise(ctx, ev.ID, Recognition{
		Faces: better,
		Step:  defs.EventStep{By: defs.EventByFaceRecognition, Said: defs.EventSaidFace, Label: "Makayla", Score: 0.72, Model: "sface_2021dec"},
	})
	if err != nil {
		t.Fatalf("second look: %v", err)
	}
	if !reflect.DeepEqual(got.Recognised.Faces, better) || !reflect.DeepEqual(got.Recognised.Vehicle, truck) {
		t.Fatalf("after the second look: %+v", got.Recognised)
	}
	if trail(got.Steps) != wantTrail || got.Steps[2].Score != 0.72 {
		t.Fatalf("the face step was not replaced in place: %s (%v)", trail(got.Steps), got.Steps[2].Score)
	}
	// The assistant's judgement step and its vehicle step are two steps.
	if got.Steps[1].Said != defs.EventTaskNotification || got.Steps[1].Title != "Someone at the door" {
		t.Fatalf("the judgement's step was touched: %+v", got.Steps[1])
	}

	// Nothing about the event itself changed.
	if got.TypeID != before.TypeID || got.Severity != before.Severity || got.Label != before.Label ||
		got.Source != before.Source || got.Reports != before.Reports || !got.LastAt.Equal(before.LastAt) ||
		!got.OccurredAt.Equal(before.OccurredAt) || !got.ReceivedAt.Equal(before.ReceivedAt) ||
		!got.ExpiresAt.Equal(before.ExpiresAt) || string(got.PayloadJSON) != string(before.PayloadJSON) {
		t.Fatalf("the event changed:\n got  %+v\n was  %+v", got, before)
	}
	if !reflect.DeepEqual(got.Assistant, before.Assistant) {
		t.Fatalf("the judgement changed: %+v", got.Assistant)
	}
	if got.UpdatedAt.IsZero() {
		t.Fatal("updated_at not set")
	}

	msgs := h.published()
	if changes(msgs) != "recognised recognised recognised" {
		t.Fatalf("bus: %s", changes(msgs))
	}
	if msgs[0].ID != ev.ID || msgs[0].Recognised == nil || len(msgs[0].Recognised.Faces) != 3 || msgs[1].Recognised.Vehicle == nil {
		t.Fatalf("published: %+v", msgs[0].Recognised)
	}
	// A recognition is not a report and is not sent to the cloud.
	if len(h.cloud.rows) != cloudBefore {
		t.Fatalf("cloud outbox grew by %d", len(h.cloud.rows)-cloudBefore)
	}

	// Get and List carry it.
	read, err := h.svc.Get(ctx, ev.ID)
	if err != nil || !reflect.DeepEqual(read.Recognised, got.Recognised) {
		t.Fatalf("get: %+v err %v", read.Recognised, err)
	}
	page, _, err := h.svc.List(ctx, ListFilter{})
	if err != nil || len(page) != 1 || !reflect.DeepEqual(page[0].Recognised, got.Recognised) {
		t.Fatalf("list: err %v", err)
	}

	// The next report still joins the event and keeps all of it.
	rep := h.detection("cam-1", "person", "person", 20)
	if rep.ID != ev.ID || rep.Change != Repeated || rep.Reports != 2 || !reflect.DeepEqual(rep.Recognised, got.Recognised) {
		t.Fatalf("a report after the recognition: %+v", rep)
	}
	if trail(rep.Steps) != "local_detection/person/person x2, assistant/notification, face_recognition/face/Makayla, assistant/vehicle/Makayla's truck" {
		t.Fatalf("trail after a report: %s", trail(rep.Steps))
	}
	row, _ = h.st.Events.GetByID(ctx, ev.ID)
	if row.Known != " p-mak v-truck " || row.Plate != "ABC1234" {
		t.Fatalf("a report changed known %q or plate %q", row.Known, row.Plate)
	}
	// And a judgement afterwards keeps the recognition.
	judged, err := h.svc.Judge(ctx, ev.ID, Judgement{Task: defs.EventTaskTriage, Model: "m", Summary: "Makayla came home."})
	if err != nil || !reflect.DeepEqual(judged.Recognised, got.Recognised) {
		t.Fatalf("a judgement after the recognition: err %v", err)
	}
}

func TestRecognise_KnownAndPlate(t *testing.T) {
	for _, c := range []struct {
		name         string
		faces        []defs.EventFace
		vehicle      *defs.EventVehicle
		known, plate string
	}{
		{name: "an empty look", faces: []defs.EventFace{}},
		{name: "strangers only", faces: []defs.EventFace{{Match: defs.FaceMatchUnknown}, {Match: defs.FaceMatchUnknown}}},
		{name: "possible only", faces: []defs.EventFace{{Match: defs.FaceMatchPossible, ProfileID: "p1"}}},
		{
			name:  "one person twice",
			faces: []defs.EventFace{{Match: defs.FaceMatchSure, ProfileID: "p1"}, {Match: defs.FaceMatchSure, ProfileID: "p1"}, {Match: defs.FaceMatchSure, ProfileID: "p2"}},
			known: " p1 p2 ",
		},
		{
			name:    "likely vehicle by look, plate not readable",
			vehicle: &defs.EventVehicle{Match: defs.VehicleMatchLikely, How: defs.VehicleHowLook, ProfileID: "v1", Plate: "JUNK", PlateReadable: false},
			known:   " v1 ",
		},
		{
			name:    "a vehicle nobody knows, with a plate",
			vehicle: &defs.EventVehicle{Match: defs.VehicleMatchNone, ProfileID: "v1", Plate: "XYZ99", PlateReadable: true},
			plate:   "XYZ99",
		},
		{
			name:    "sure by plate, with a face",
			faces:   []defs.EventFace{{Match: defs.FaceMatchSure, ProfileID: "p1"}},
			vehicle: &defs.EventVehicle{Match: defs.VehicleMatchSure, How: defs.VehicleHowPlate, ProfileID: "v1", Plate: "ABC1234", PlateReadable: true},
			known:   " p1 v1 ", plate: "ABC1234",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newOneHarness(t)
			ctx := context.Background()
			ev := h.report("cam-1", "vehicle", "amcrest", "", 0)
			step := defs.EventStep{By: defs.EventByAssistant, Said: defs.EventSaidVehicle}
			if c.vehicle == nil {
				step = defs.EventStep{By: defs.EventByFaceRecognition, Said: defs.EventSaidFace}
			}
			got, err := h.svc.Recognise(ctx, ev.ID, Recognition{Faces: c.faces, Vehicle: c.vehicle, Step: step})
			if err != nil {
				t.Fatalf("recognise: %v", err)
			}
			row, _ := h.st.Events.GetByID(ctx, ev.ID)
			if row.Known != c.known || row.Plate != c.plate {
				t.Fatalf("known %q plate %q, want %q %q", row.Known, row.Plate, c.known, c.plate)
			}
			if empty := len(c.faces) == 0 && c.vehicle == nil; (got.Recognised == nil) != empty || (row.RecognisedJSON == "") != empty {
				t.Fatalf("recognised %+v stored %q", got.Recognised, row.RecognisedJSON)
			}
		})
	}
}

// An empty, non-nil list of faces takes the faces away; nil leaves them.
func TestRecognise_ReplaceAndLeave(t *testing.T) {
	h := newOneHarness(t)
	ctx := context.Background()
	ev := h.report("cam-1", "person", "amcrest", "", 0)
	face := defs.EventStep{By: defs.EventByFaceRecognition, Said: defs.EventSaidFace}
	if _, err := h.svc.Recognise(ctx, ev.ID, Recognition{
		Faces: []defs.EventFace{{Match: defs.FaceMatchSure, ProfileID: "p1", Name: "Makayla", Similarity: 0.6}}, Step: face,
	}); err != nil {
		t.Fatalf("recognise: %v", err)
	}
	// nil faces: only the step is renewed.
	face.Text = "looked again"
	got, err := h.svc.Recognise(ctx, ev.ID, Recognition{Step: face})
	if err != nil || got.Recognised == nil || len(got.Recognised.Faces) != 1 || len(got.Steps) != 2 || got.Steps[1].Text != "looked again" {
		t.Fatalf("nil faces: %+v err %v", got, err)
	}
	got, err = h.svc.Recognise(ctx, ev.ID, Recognition{Faces: []defs.EventFace{}, Step: face})
	if err != nil || got.Recognised != nil {
		t.Fatalf("empty faces: %+v err %v", got.Recognised, err)
	}
	row, _ := h.st.Events.GetByID(ctx, ev.ID)
	if row.RecognisedJSON != "" || row.Known != "" {
		t.Fatalf("stored after the faces were taken away: %q %q", row.RecognisedJSON, row.Known)
	}
}

func TestRecognise_Errors(t *testing.T) {
	h := newOneHarness(t)
	ctx := context.Background()
	ev := h.report("cam-1", "person", "amcrest", "", 0)
	h.published()
	good := defs.EventStep{By: defs.EventByFaceRecognition, Said: defs.EventSaidFace}

	if _, err := h.svc.Recognise(ctx, "no-such-event", Recognition{Faces: []defs.EventFace{{Match: defs.FaceMatchUnknown}}, Step: good}); !errors.Is(err, store.ErrEventNotFound) {
		t.Fatalf("a missing event: %v", err)
	}
	if _, err := h.svc.Recognise(ctx, "", Recognition{Step: good}); err == nil {
		t.Fatal("no event id was accepted")
	}
	for _, step := range []defs.EventStep{
		{},
		{By: defs.EventByFaceRecognition},
		{Said: defs.EventSaidFace},
		{By: defs.EventByCamera, Said: defs.EventSaidFace},
		{By: defs.EventByLocalDetection, Said: defs.EventSaidVehicle},
		{By: defs.EventByUser, Said: defs.EventSaidFace},
		{By: defs.EventByAssistant, Said: defs.EventTaskNotification},
		{By: defs.EventByFaceRecognition, Said: "person"},
	} {
		if _, err := h.svc.Recognise(ctx, ev.ID, Recognition{Faces: []defs.EventFace{{Match: defs.FaceMatchUnknown}}, Step: step}); err == nil {
			t.Fatalf("a step by %q saying %q was accepted", step.By, step.Said)
		}
	}
	row, _ := h.st.Events.GetByID(ctx, ev.ID)
	if row.RecognisedJSON != "" || !row.UpdatedAt.IsZero() {
		t.Fatalf("a refused recognition changed the event: %+v", row)
	}
	if msgs := h.published(); len(msgs) != 0 {
		t.Fatalf("a refused recognition was published: %s", changes(msgs))
	}
}

// A recognition step is added to a trail that is already full, and later
// reports are never counted into it.
func TestRecognise_FullTrail(t *testing.T) {
	h := newOneHarness(t)
	ctx := context.Background()
	ev := h.report("cam-1", "object", "local_detection", "label0", 0)
	for i := 1; i < maxSteps; i++ {
		h.report("cam-1", "object", "local_detection", "label0", i)
	}
	// Fill the trail with steps that differ, straight in the store.
	row, _ := h.st.Events.GetByID(ctx, ev.ID)
	var steps []defs.EventStep
	for i := 0; i < maxSteps; i++ {
		steps = append(steps, defs.EventStep{At: oneT0, By: defs.EventByCamera, Source: "amcrest", Said: "object", Label: "label" + itoa(i)})
	}
	raw, _ := json.Marshal(steps)
	if _, err := h.st.Events.SetAssistant(ctx, row.ID, "", string(raw)); err != nil {
		t.Fatalf("fill the trail: %v", err)
	}

	got, err := h.svc.Recognise(ctx, ev.ID, Recognition{
		Faces: []defs.EventFace{{Match: defs.FaceMatchUnknown}},
		Step:  defs.EventStep{By: defs.EventByFaceRecognition, Said: defs.EventSaidFace},
	})
	if err != nil || len(got.Steps) != maxSteps+1 || got.Steps[maxSteps].By != defs.EventByFaceRecognition {
		t.Fatalf("face step on a full trail: %d steps, err %v", len(got.Steps), err)
	}
	got, err = h.svc.Recognise(ctx, ev.ID, Recognition{
		Vehicle: &defs.EventVehicle{Match: defs.VehicleMatchNone},
		Step:    defs.EventStep{By: defs.EventByAssistant, Said: defs.EventSaidVehicle},
	})
	if err != nil || len(got.Steps) != maxSteps+2 {
		t.Fatalf("vehicle step on a full trail: %d steps, err %v", len(got.Steps), err)
	}

	// A report by somebody the trail does not have yet goes into the last
	// report's step, not into a recognition step.
	rep := &Event{CameraID: "cam-1", TypeID: "object", Source: "user", Label: "label0", OccurredAt: oneT0.Add(30 * time.Second), ReceivedAt: oneT0.Add(30 * time.Second)}
	h.now = rep.ReceivedAt
	if err := h.svc.Insert(ctx, rep); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if rep.ID != ev.ID || len(rep.Steps) != maxSteps+2 {
		t.Fatalf("the report did not join: %s, %d steps", rep.ID, len(rep.Steps))
	}
	if rep.Steps[maxSteps].Count != 0 || rep.Steps[maxSteps+1].Count != 0 || rep.Steps[maxSteps-1].Count != 2 {
		t.Fatalf("where the report was counted: %s", trail(rep.Steps))
	}
}

func TestList_ByKnownAndPlate(t *testing.T) {
	h := newOneHarness(t)
	ctx := context.Background()
	person := h.report("cam-1", "person", "amcrest", "", 0)
	vehicle := h.report("cam-2", "vehicle", "amcrest", "", 1)
	other := h.report("cam-1", "doorbell", "amcrest", "", 2)
	plain := h.report("cam-2", "doorbell", "amcrest", "", 3)

	rec := func(id string, r Recognition) {
		t.Helper()
		if _, err := h.svc.Recognise(ctx, id, r); err != nil {
			t.Fatalf("recognise %s: %v", id, err)
		}
	}
	faceStep := defs.EventStep{By: defs.EventByFaceRecognition, Said: defs.EventSaidFace}
	vehicleStep := defs.EventStep{By: defs.EventByAssistant, Said: defs.EventSaidVehicle}
	rec(person.ID, Recognition{Faces: []defs.EventFace{{Match: defs.FaceMatchSure, ProfileID: "p-mak"}}, Step: faceStep})
	rec(vehicle.ID, Recognition{
		Vehicle: &defs.EventVehicle{Match: defs.VehicleMatchSure, How: defs.VehicleHowPlate, ProfileID: "v-truck", Plate: "ABC1234", PlateReadable: true},
		Step:    vehicleStep,
	})
	rec(other.ID, Recognition{
		Faces:   []defs.EventFace{{Match: defs.FaceMatchPossible, ProfileID: "p-mak"}},
		Vehicle: &defs.EventVehicle{Match: defs.VehicleMatchNone, Plate: "QRS777", PlateReadable: true},
		Step:    vehicleStep,
	})

	for _, c := range []struct {
		f    ListFilter
		want string
	}{
		{ListFilter{Known: "p-mak"}, person.ID},
		{ListFilter{Known: "v-truck"}, vehicle.ID},
		{ListFilter{Known: "p-ann"}, ""},
		{ListFilter{Plate: "ABC1234"}, vehicle.ID},
		{ListFilter{Plate: "777"}, other.ID},
		{ListFilter{Plate: "ABC1234", Known: "p-mak"}, ""},
		{ListFilter{Known: "p-mak", CameraIDs: []string{"cam-2"}}, ""},
		{ListFilter{}, plain.ID + " " + other.ID + " " + vehicle.ID + " " + person.ID},
	} {
		page, _, err := h.svc.List(ctx, c.f)
		if err != nil || eventIDs(page) != c.want {
			t.Fatalf("known %q plate %q: %q, want %q (err %v)", c.f.Known, c.f.Plate, eventIDs(page), c.want, err)
		}
	}
}

// A recognition that cannot be read is no recognition, never an error.
func TestRowToEvent_BadRecognition(t *testing.T) {
	for _, raw := range []string{"{not json", `{}`, `{"faces":[]}`, `[]`} {
		ev := rowToEvent(&store.Event{ID: "x", RecognisedJSON: raw})
		if ev.Recognised != nil {
			t.Fatalf("%s read as %+v", raw, ev.Recognised)
		}
	}
}

// The assistant's look at a person is stored beside the faces and the
// vehicle, with its own step; a later look replaces the earlier one.
func TestRecognise_Person(t *testing.T) {
	h := newOneHarness(t)
	ctx := context.Background()
	ev := h.detection("cam-1", "person", "person", 0)
	h.published()
	look := defs.EventStep{By: defs.EventByAssistant, Said: defs.EventSaidPersonLook, Model: "claude-opus-5-5"}

	// Face recognition first: a stranger's face.
	if _, err := h.svc.Recognise(ctx, ev.ID, Recognition{
		Faces: []defs.EventFace{{Box: [4]float64{0.1, 0.1, 0.2, 0.2}, Match: defs.FaceMatchUnknown}},
		Step:  defs.EventStep{By: defs.EventByFaceRecognition, Said: defs.EventSaidFace},
	}); err != nil {
		t.Fatalf("faces: %v", err)
	}

	// The look: probably the man seen twice before.
	h.now = oneT0.Add(5 * time.Second)
	first := look
	first.Label, first.Text = "Man in a green jacket", "Looks like the man in a green jacket seen here before."
	got, err := h.svc.Recognise(ctx, ev.ID, Recognition{
		Person: &defs.EventPerson{
			Match: defs.PersonMatchLikely, How: defs.PersonHowLook, ProfileID: "p-green", Name: "Man in a green jacket",
			Trust: defs.AITrustSuggested, Description: "tall, green jacket, grey cap", Model: "claude-opus-5-5",
		},
		Step: first,
	})
	if err != nil {
		t.Fatalf("person: %v", err)
	}
	if got.Change != Recognised || got.Recognised == nil || got.Recognised.Person == nil || len(got.Recognised.Faces) != 1 {
		t.Fatalf("after the look: change %q recognised %+v", got.Change, got.Recognised)
	}
	p := got.Recognised.Person
	if p.Match != defs.PersonMatchLikely || p.How != defs.PersonHowLook || p.ProfileID != "p-green" || p.Trust != defs.AITrustSuggested ||
		p.Description != "tall, green jacket, grey cap" || p.Model != "claude-opus-5-5" {
		t.Fatalf("person: %+v", p)
	}
	if len(got.Steps) != 3 || got.Steps[2].Said != defs.EventSaidPersonLook || got.Steps[2].By != defs.EventByAssistant ||
		!got.Steps[2].At.Equal(h.now) || got.Steps[2].Label != "Man in a green jacket" {
		t.Fatalf("trail: %s", trail(got.Steps))
	}
	if got.TypeID != "person" || got.Reports != 1 || got.Assistant != nil {
		t.Fatalf("the look changed the event itself: %+v", got)
	}
	row, _ := h.st.Events.GetByID(ctx, ev.ID)
	if row.Known != " p-green " || !strings.Contains(row.RecognisedJSON, `"person":{"match":"likely","how":"look","profile_id":"p-green"`) {
		t.Fatalf("stored: known %q json %s", row.Known, row.RecognisedJSON)
	}
	if msgs := h.published(); len(msgs) != 2 || msgs[1].Change != Recognised || msgs[1].Recognised.Person == nil {
		t.Fatalf("published: %s", changes(msgs))
	}
	// It reads back the same.
	read, err := h.svc.Get(ctx, ev.ID)
	if err != nil || read.Recognised == nil || !reflect.DeepEqual(read.Recognised.Person, p) {
		t.Fatalf("read back: %+v err %v", read.Recognised, err)
	}

	// A second look replaces the person and the step; it does not add one.
	h.now = oneT0.Add(9 * time.Second)
	second := look
	second.Text = "Nobody the assistant has seen before."
	got, err = h.svc.Recognise(ctx, ev.ID, Recognition{
		Person: &defs.EventPerson{Match: defs.PersonMatchNone, Description: "short, red coat"}, Step: second,
	})
	if err != nil {
		t.Fatalf("second look: %v", err)
	}
	if len(got.Steps) != 3 || got.Steps[2].Text != "Nobody the assistant has seen before." || !got.Steps[2].At.Equal(h.now) || got.Steps[2].Label != "" {
		t.Fatalf("trail after the second look: %s", trail(got.Steps))
	}
	if got.Recognised.Person.Match != defs.PersonMatchNone || got.Recognised.Person.ProfileID != "" || len(got.Recognised.Faces) != 1 {
		t.Fatalf("after the second look: %+v", got.Recognised)
	}
	if row, _ := h.st.Events.GetByID(ctx, ev.ID); row.Known != "" {
		t.Fatalf("known after a look that matched nobody: %q", row.Known)
	}

	// A vehicle look and a face look leave the person as it is.
	got, err = h.svc.Recognise(ctx, ev.ID, Recognition{
		Vehicle: &defs.EventVehicle{Match: defs.VehicleMatchLikely, ProfileID: "v1", Trust: defs.AITrustSuggested},
		Step:    defs.EventStep{By: defs.EventByAssistant, Said: defs.EventSaidVehicle},
	})
	if err != nil || got.Recognised.Person == nil || got.Recognised.Person.Description != "short, red coat" || len(got.Steps) != 4 {
		t.Fatalf("a vehicle after the person: %+v err %v", got.Recognised, err)
	}
	if got.Recognised.Vehicle.Trust != defs.AITrustSuggested {
		t.Fatalf("the vehicle's trust was not kept: %+v", got.Recognised.Vehicle)
	}
	// The faces go; the person alone keeps the recognition there.
	got, err = h.svc.Recognise(ctx, ev.ID, Recognition{
		Faces: []defs.EventFace{}, Step: defs.EventStep{By: defs.EventByFaceRecognition, Said: defs.EventSaidFace},
	})
	if err != nil || got.Recognised == nil || got.Recognised.Person == nil || len(got.Recognised.Faces) != 0 || len(got.Steps) != 4 {
		t.Fatalf("after the faces were taken away: %+v err %v", got.Recognised, err)
	}
}

// A person alone is a recognition: it is stored and read back.
func TestRecognise_PersonAlone(t *testing.T) {
	h := newOneHarness(t)
	ctx := context.Background()
	ev := h.report("cam-1", "person", "amcrest", "", 0)
	got, err := h.svc.Recognise(ctx, ev.ID, Recognition{
		Person: &defs.EventPerson{Match: defs.PersonMatchUnsure, How: defs.PersonHowLook, ProfileID: "p1", Name: "Sam"},
		Step:   defs.EventStep{By: defs.EventByAssistant, Said: defs.EventSaidPersonLook},
	})
	if err != nil || got.Recognised == nil || got.Recognised.Person == nil {
		t.Fatalf("recognise: %+v err %v", got, err)
	}
	row, _ := h.st.Events.GetByID(ctx, ev.ID)
	if row.RecognisedJSON == "" || row.Known != "" || row.Plate != "" {
		t.Fatalf("stored: %q known %q plate %q", row.RecognisedJSON, row.Known, row.Plate)
	}
	read, err := h.svc.Get(ctx, ev.ID)
	if err != nil || read.Recognised == nil || read.Recognised.Person == nil || read.Recognised.Person.Name != "Sam" {
		t.Fatalf("read back: %+v err %v", read.Recognised, err)
	}
	// Nothing given and nothing there: no recognition is stored.
	other := h.report("cam-2", "person", "amcrest", "", 1)
	got, err = h.svc.Recognise(ctx, other.ID, Recognition{Step: defs.EventStep{By: defs.EventByAssistant, Said: defs.EventSaidPersonLook}})
	if err != nil || got.Recognised != nil {
		t.Fatalf("a look with no result: %+v err %v", got.Recognised, err)
	}
}

// The person's profile can be searched by when the match is sure or
// likely, and only then.
func TestRecognise_PersonKnown(t *testing.T) {
	for _, c := range []struct {
		match, known string
		face         bool
	}{
		{defs.PersonMatchSure, " p1 ", false},
		{defs.PersonMatchLikely, " p1 ", false},
		{defs.PersonMatchUnsure, "", false},
		{defs.PersonMatchNone, "", false},
		// The same profile by face and by look is listed once; another one is added.
		{defs.PersonMatchSure, " p1 ", true},
		{defs.PersonMatchUnsure, " p1 ", true},
	} {
		h := newOneHarness(t)
		ctx := context.Background()
		ev := h.report("cam-1", "person", "amcrest", "", 0)
		if c.face {
			if _, err := h.svc.Recognise(ctx, ev.ID, Recognition{
				Faces: []defs.EventFace{{Match: defs.FaceMatchSure, ProfileID: "p1"}},
				Step:  defs.EventStep{By: defs.EventByFaceRecognition, Said: defs.EventSaidFace},
			}); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := h.svc.Recognise(ctx, ev.ID, Recognition{
			Person: &defs.EventPerson{Match: c.match, ProfileID: "p1"},
			Step:   defs.EventStep{By: defs.EventByAssistant, Said: defs.EventSaidPersonLook},
		}); err != nil {
			t.Fatalf("%s: %v", c.match, err)
		}
		row, _ := h.st.Events.GetByID(ctx, ev.ID)
		if row.Known != c.known {
			t.Fatalf("match %s (face %v): known %q, want %q", c.match, c.face, row.Known, c.known)
		}
		found, _, err := h.svc.List(ctx, ListFilter{Known: "p1"})
		if err != nil || (len(found) == 1) != (c.known != "") {
			t.Fatalf("match %s (face %v): searching by the profile found %d (err %v)", c.match, c.face, len(found), err)
		}
	}

	// A face and a different person by look: both are known.
	h := newOneHarness(t)
	ctx := context.Background()
	ev := h.report("cam-1", "person", "amcrest", "", 0)
	if _, err := h.svc.Recognise(ctx, ev.ID, Recognition{
		Faces:  []defs.EventFace{{Match: defs.FaceMatchSure, ProfileID: "p1"}},
		Person: &defs.EventPerson{Match: defs.PersonMatchLikely, ProfileID: "p2"},
		Step:   defs.EventStep{By: defs.EventByAssistant, Said: defs.EventSaidPersonLook},
	}); err != nil {
		t.Fatal(err)
	}
	if row, _ := h.st.Events.GetByID(ctx, ev.ID); row.Known != " p1 p2 " {
		t.Fatalf("a face and another person: known %q", row.Known)
	}
}

// Only the assistant looks at a person, and a step that says anything
// else is still refused, whatever the recognition carries.
func TestRecognise_PersonRefusals(t *testing.T) {
	h := newOneHarness(t)
	ctx := context.Background()
	ev := h.report("cam-1", "person", "amcrest", "", 0)
	h.published()
	person := &defs.EventPerson{Match: defs.PersonMatchLikely, ProfileID: "p1"}
	for _, step := range []defs.EventStep{
		{By: defs.EventByFaceRecognition, Said: defs.EventSaidPersonLook},
		{By: defs.EventByUser, Said: defs.EventSaidPersonLook},
		{By: defs.EventByCamera, Said: defs.EventSaidPersonLook},
		{Said: defs.EventSaidPersonLook},
		{By: defs.EventByAssistant, Said: "person"},
		{By: defs.EventByAssistant, Said: defs.EventTaskTriage},
		{By: defs.EventByAssistant, Said: defs.EventSaidConversation},
		{By: defs.EventByAssistant},
	} {
		if _, err := h.svc.Recognise(ctx, ev.ID, Recognition{Person: person, Step: step}); err == nil {
			t.Fatalf("a step by %q saying %q was accepted", step.By, step.Said)
		}
	}
	row, _ := h.st.Events.GetByID(ctx, ev.ID)
	if row.RecognisedJSON != "" || row.Known != "" || !row.UpdatedAt.IsZero() {
		t.Fatalf("a refused look changed the event: %+v", row)
	}
	if msgs := h.published(); len(msgs) != 0 {
		t.Fatalf("a refused look was published: %s", changes(msgs))
	}
}

// The person step is added to a full trail too, and reports are never
// counted into it.
func TestRecognise_PersonOnAFullTrail(t *testing.T) {
	h := newOneHarness(t)
	ctx := context.Background()
	ev := h.report("cam-1", "object", "local_detection", "label0", 0)
	var steps []defs.EventStep
	for i := 0; i < maxSteps; i++ {
		steps = append(steps, defs.EventStep{At: oneT0, By: defs.EventByCamera, Source: "amcrest", Said: "object", Label: "label" + itoa(i)})
	}
	raw, _ := json.Marshal(steps)
	if _, err := h.st.Events.SetAssistant(ctx, ev.ID, "", string(raw)); err != nil {
		t.Fatalf("fill the trail: %v", err)
	}
	for i, r := range []Recognition{
		{Faces: []defs.EventFace{{Match: defs.FaceMatchUnknown}}, Step: defs.EventStep{By: defs.EventByFaceRecognition, Said: defs.EventSaidFace}},
		{Vehicle: &defs.EventVehicle{Match: defs.VehicleMatchNone}, Step: defs.EventStep{By: defs.EventByAssistant, Said: defs.EventSaidVehicle}},
		{Person: &defs.EventPerson{Match: defs.PersonMatchNone}, Step: defs.EventStep{By: defs.EventByAssistant, Said: defs.EventSaidPersonLook}},
	} {
		got, err := h.svc.Recognise(ctx, ev.ID, r)
		if err != nil || len(got.Steps) != maxSteps+i+1 {
			t.Fatalf("recognition %d on a full trail: %d steps, err %v", i, len(got.Steps), err)
		}
	}
	rep := &Event{CameraID: "cam-1", TypeID: "object", Source: "user", Label: "label0", OccurredAt: oneT0.Add(30 * time.Second), ReceivedAt: oneT0.Add(30 * time.Second)}
	h.now = rep.ReceivedAt
	if err := h.svc.Insert(ctx, rep); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if rep.ID != ev.ID || len(rep.Steps) != maxSteps+3 {
		t.Fatalf("the report did not join: %s, %d steps", rep.ID, len(rep.Steps))
	}
	if rep.Steps[maxSteps+2].Said != defs.EventSaidPersonLook || rep.Steps[maxSteps+2].Count != 0 || rep.Steps[maxSteps-1].Count != 2 {
		t.Fatalf("where the report was counted: %s", trail(rep.Steps))
	}
	if rep.Recognised == nil || rep.Recognised.Person == nil {
		t.Fatalf("a report took the person away: %+v", rep.Recognised)
	}
}
