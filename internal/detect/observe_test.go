package detect

import (
	"sync"
	"testing"
	"time"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/detect/proto"
)

type observed struct {
	camera  string
	at      time.Time
	motion  bool
	objects []defs.DetectedObject
}

// Every picture the worker examined reaches Observe with the store's
// camera id, the picture's time, its motion flag and the objects being
// followed after it.
func TestObserveIsToldAboutEveryPicture(t *testing.T) {
	e := newEnv(t)
	var (
		mu  sync.Mutex
		got []observed
	)
	e.svc.d.Observe = func(cameraID string, at time.Time, motion bool, objects []defs.DetectedObject) {
		mu.Lock()
		got = append(got, observed{cameraID, at, motion, objects})
		mu.Unlock()
	}
	e.camera("cam-a", "front", true)
	e.mpeg4("front_sub")
	e.svc.Start()
	w := e.spawner.next(t)
	cam := w.nextOpen(t).Cam
	eventually(t, "watched", func() bool { return e.svc.Status().Cameras == 1 })

	at := t0
	send := func(motion bool, dets []proto.Detection) {
		e.setNow(at)
		w.result(t, proto.Result{
			Cam: cam, At: at.UnixMicro(), Width: 640, Height: 360,
			Motion: motion, Inferred: motion, Detections: dets,
		}, nil)
		at = at.Add(200 * time.Millisecond)
	}
	send(false, nil) // a picture with nothing in it is reported too
	send(true, personAt(0.10, 0.8))
	send(true, personAt(0.14, 0.8))
	send(true, personAt(0.18, 0.8))

	eventually(t, "four pictures observed", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(got) == 4
	})
	mu.Lock()
	defer mu.Unlock()
	for i, o := range got {
		want := t0.Add(time.Duration(i) * 200 * time.Millisecond)
		if o.camera != "cam-a" || !o.at.Equal(want) {
			t.Errorf("picture %d: camera %q at %s, want cam-a at %s", i, o.camera, o.at, want)
		}
		if o.motion != (i > 0) {
			t.Errorf("picture %d: motion = %v", i, o.motion)
		}
	}
	if len(got[0].objects) != 0 {
		t.Errorf("objects after an empty picture = %+v", got[0].objects)
	}
	last := got[3].objects
	if len(last) != 1 {
		t.Fatalf("objects after the person was followed = %+v, want one", last)
	}
	if p := last[0]; p.Label != "person" || p.Kind != "person" || p.TrackID == "" || p.Stationary {
		t.Errorf("object = %+v, want a moving person with a track id", p)
	}
}

// With no Observe set, results are handled as before.
func TestNoObserveChangesNothing(t *testing.T) {
	e := newEnv(t)
	if e.svc.d.Observe != nil {
		t.Fatal("the test service has an Observe")
	}
	e.camera("cam-a", "front", true)
	e.mpeg4("front_sub")
	e.svc.Start()
	w := e.spawner.next(t)
	cam := w.nextOpen(t).Cam
	eventually(t, "watched", func() bool { return e.svc.Status().Cameras == 1 })
	at := t0
	for _, x := range []float64{0.10, 0.14, 0.18} {
		e.setNow(at)
		w.result(t, proto.Result{
			Cam: cam, At: at.UnixMicro(), Width: 640, Height: 360,
			Motion: true, Inferred: true, Detections: personAt(x, 0.8),
		}, nil)
		at = at.Add(200 * time.Millisecond)
	}
	eventually(t, "the person is followed", func() bool { return e.svc.Status().Objects == 1 })
}
