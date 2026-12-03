package detect

import (
	"bytes"
	"context"
	"image/jpeg"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/detect/detecttest"
	"github.com/bluenviron/mediamtx/internal/detect/worker"
	"github.com/bluenviron/mediamtx/internal/modellib"
	"github.com/bluenviron/mediamtx/internal/store"
	"github.com/bluenviron/mediamtx/internal/unit"
)

// envAsWorker makes the test binary run as the detection worker, so
// the end-to-end test has a real worker process without building the
// recorder.
const envAsWorker = "RAIKADA_DETECT_TEST_AS_WORKER"

func TestMain(m *testing.M) {
	if os.Getenv(envAsWorker) == "1" {
		worker.LowerPriority()
		os.Exit(worker.Main(os.Stdin, os.Stdout, os.Stderr))
	}
	os.Exit(m.Run())
}

// The whole way with the real worker: video from a path, through the
// worker process (real decoding, the real ONNX Runtime, a small real
// model), the tracker, and into the store as one person event with its
// best picture.
//
// The test model's box does not follow the block, so the track never
// moves. The event comes from the block appearing more than 5 s (by
// the pictures' times) after the camera's first result, which is what
// tells a new arrival from what was there when detection started.
func TestEndToEndWithTheRealWorker(t *testing.T) {
	lib := detecttest.RuntimeLibrary(t)

	// The runtime and the model where the model library would have
	// put them.
	dir := t.TempDir()
	rtDir, modelDir := filepath.Join(dir, "onnxruntime"), filepath.Join(dir, "detector")
	for _, d := range []string{rtDir, modelDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(lib, modellib.RuntimeLib(rtDir)); err != nil {
		t.Fatal(err)
	}
	labels := detecttest.WriteModel(t, modellib.DetectorModel(modelDir))

	e := newEnv(t)
	e.svc.t = defaultTiming()
	e.models.dirs = map[string]string{modellib.IDOnnxRuntime: rtDir, modellib.IDDetector: modelDir}
	e.models.labels = labels
	e.models.input = detecttest.ModelInput
	e.svc.d.Spawn = func() (*Process, error) {
		return Command(os.Args[0], nil, []string{envAsWorker + "=1"})
	}
	e.camera("cam-a", "front", true)
	ts := e.mpeg4("front_sub")

	e.svc.Start()
	eventually(t, "the worker ready and the camera watched", func() bool {
		st := e.svc.Status()
		if st.State == StateError {
			t.Fatalf("the service is in the error state: %s", st.Detail)
		}
		return st.State == StateRunning && st.Cameras == 1
	})

	// 7 s of a still scene, then 3 s of a red block moving through it.
	// Fed a little slower than it could be, so the worker examines
	// enough pictures instead of skipping them.
	units := detecttest.Video(t, 0, t0, 70, 30, "red")
	for _, u := range units {
		e.setNow(u.At)
		ts.write(u.At, unit.PayloadMPEG4Video(u.Data))
		time.Sleep(20 * time.Millisecond)
	}
	last := units[len(units)-1].At

	var ev *store.Event
	eventually(t, "the person event", func() bool {
		rows, _, err := e.st.Events.List(context.Background(), store.ListEventsFilter{Limit: 10})
		if err != nil || len(rows) == 0 {
			return false
		}
		ev = rows[0]
		return true
	})
	if ev.CameraID != "cam-a" || ev.TypeID != "person" || ev.Source != EventSource {
		t.Errorf("event = %+v", ev)
	}
	appeared := t0.Add(7 * time.Second)
	if ev.OccurredAt.Before(appeared) || ev.OccurredAt.After(last) {
		t.Errorf("the event is from %s, want between %s and %s", ev.OccurredAt, appeared, last)
	}
	var payload defs.LocalDetectionPayload
	mustJSON(t, []byte(ev.PayloadJSON), &payload)
	d := payload.Detection
	if d.Label != "person" || d.Kind != "person" || d.Score < 0.55 || payload.Model != modellib.IDDetector {
		t.Errorf("payload = %+v", payload)
	}
	// The box the letterbox maths gives for the model's first row.
	for i, want := range [4]float64{0.1, 0.2333, 0.4, 0.5333} {
		if d.Box[i] < want-0.01 || d.Box[i] > want+0.01 {
			t.Errorf("box = %v, want about [0.1 0.2333 0.4 0.5333]", d.Box)
			break
		}
	}

	// Its best picture: a row and a JPEG of the worker's scaled picture.
	var row *store.EventSnapshot
	eventually(t, "the best picture", func() bool {
		r, err := e.st.EventSnapshots.Get(context.Background(), ev.ID, SnapshotKindBest)
		row = r
		return err == nil
	})
	data, err := os.ReadFile(row.Path)
	if err != nil {
		t.Fatalf("the best picture's file: %v", err)
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("the best picture is not a JPEG: %v", err)
	}
	if cfg.Width != 320 || cfg.Height != 240 || row.Width != 320 || row.Height != 240 || row.SizeBytes != int64(len(data)) {
		t.Errorf("picture %dx%d, row %+v; want 320x240", cfg.Width, cfg.Height, row)
	}
	if want := filepath.Join(e.root, "front", "2026-12-02", ev.ID+"-best.jpg"); row.Path != want {
		t.Errorf("path = %s, want %s", row.Path, want)
	}

	// What detection sees now.
	var cur defs.LocalDetections
	eventually(t, "the object in Current", func() bool {
		raw := e.svc.Current("cam-a", last)
		if raw == nil {
			return false
		}
		mustJSON(t, raw, &cur)
		return len(cur.Objects) == 1
	})
	if o := cur.Objects[0]; o.TrackID != d.TrackID || o.Label != "person" || o.Kind != "person" {
		t.Errorf("current = %+v", cur)
	}
	st := e.svc.Status()
	if st.Objects != 1 || st.PictureMS <= 0 {
		t.Errorf("status = %+v, want one object and a measured speed", st)
	}

	// Only one event: the object is the same one all along.
	rows, _, _ := e.st.Events.List(context.Background(), store.ListEventsFilter{Limit: 10})
	if len(rows) != 1 {
		t.Errorf("%d events, want one", len(rows))
	}

	// Stop ends the real process.
	began := time.Now()
	e.svc.Stop()
	if took := time.Since(began); took > 4*time.Second {
		t.Errorf("Stop took %s", took)
	}
}
