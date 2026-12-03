package detect

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/bluenviron/mediamtx/internal/detect/proto"
	"github.com/bluenviron/mediamtx/internal/modellib"
)

// embedding is n numbers that are not of unit length.
func embedding(n int) []float32 {
	out := make([]float32, n)
	for i := range out {
		out[i] = float32(i%7) + 1
	}
	return out
}

func oneFace() proto.Face {
	return proto.Face{
		Box:       [4]float64{0.25, 0.2, 0.1, 0.15},
		Score:     0.93,
		Landmarks: [5][2]float64{{0.27, 0.25}, {0.32, 0.25}, {0.3, 0.28}, {0.28, 0.31}, {0.32, 0.31}},
		Embedding: embedding(FaceEmbeddingSize),
	}
}

// nextFaces returns the next faces request the worker got.
func (w *fakeWorker) nextFaces(t testing.TB) (proto.FacesRequest, []byte) {
	t.Helper()
	req, pic, err := proto.DecodeFaces(w.next(t, proto.MsgFaces))
	if err != nil {
		t.Fatal(err)
	}
	return req, pic
}

func (w *fakeWorker) faceResult(t testing.TB, res proto.FaceResult) {
	t.Helper()
	if err := w.w.JSON(proto.MsgFaceResult, res); err != nil {
		t.Fatalf("sending a face result: %v", err)
	}
}

// facesEnv is an environment with the face models installed and the
// worker ready.
func facesEnv(t *testing.T) (*env, *fakeWorker) {
	t.Helper()
	e := newEnv(t)
	e.models.installFace()
	e.svc.Start()
	w := e.spawner.next(t)
	eventually(t, "face recognition ready", func() bool { return e.svc.FaceStatus().State == FaceStateReady })
	return e, w
}

type facesCall struct {
	faces []Face
	err   error
}

// ask calls Faces on its own goroutine.
func ask(e *env, ctx context.Context, jpeg []byte, regions [][4]float64) <-chan facesCall {
	ch := make(chan facesCall, 1)
	go func() {
		faces, err := e.svc.Faces(ctx, jpeg, regions)
		ch <- facesCall{faces, err}
	}()
	return ch
}

func answerOf(t testing.TB, ch <-chan facesCall) facesCall {
	t.Helper()
	select {
	case c := <-ch:
		return c
	case <-time.After(5 * time.Second):
		t.Fatal("Faces did not return within 5 s")
		return facesCall{}
	}
}

func TestFacesRoundTrip(t *testing.T) {
	e := newEnv(t)
	e.models.installFace()
	e.svc.Start()
	w := e.spawner.next(t)

	// The worker is started with the two files of the installed entry.
	var cfg proto.Config
	mustJSON(t, w.next(t, proto.MsgConfig), &cfg)
	if cfg.Version != 2 ||
		cfg.FaceFinder != "/models/face/1/face_detection_yunet_2023mar.onnx" ||
		cfg.FaceEmbedder != "/models/face/1/face_recognition_sface_2021dec.onnx" {
		t.Fatalf("config = %+v", cfg)
	}
	eventually(t, "ready", func() bool { return e.svc.FaceStatus().State == FaceStateReady })
	if st := e.svc.FaceStatus(); st != (FaceStatus{State: "ready", Model: "sface_2021dec"}) {
		t.Errorf("status = %+v", st)
	}
	if !e.logs.has("face recognition is ready (sface_2021dec)") {
		t.Errorf("the log does not say face recognition is ready")
	}

	pic := picture(t, 320, 240)
	regions := [][4]float64{{0.1, 0.2, 0.3, 0.4}}
	ch := ask(e, context.Background(), pic, regions)
	req, got := w.nextFaces(t)
	if string(got) != string(pic) || len(req.Regions) != 1 || req.Regions[0] != regions[0] || req.ID == 0 {
		t.Fatalf("the worker got request %+v with %d bytes of picture", req, len(got))
	}
	w.faceResult(t, proto.FaceResult{ID: req.ID, Width: 320, Height: 240, Faces: []proto.Face{oneFace()}})
	c := answerOf(t, ch)
	if c.err != nil || len(c.faces) != 1 {
		t.Fatalf("Faces = %+v, %v", c.faces, c.err)
	}
	f, want := c.faces[0], oneFace()
	if f.Box != want.Box || f.Score != want.Score || f.Landmarks != want.Landmarks {
		t.Errorf("face = %+v", f)
	}
	// The numbers are of unit length, whatever the worker sent.
	if len(f.Embedding) != FaceEmbeddingSize {
		t.Fatalf("%d numbers", len(f.Embedding))
	}
	var sum float64
	for _, v := range f.Embedding {
		sum += float64(v) * float64(v)
	}
	if math.Abs(sum-1) > 1e-5 {
		t.Errorf("the embedding's length squared is %v, want 1", sum)
	}
	if ratio := f.Embedding[1] / f.Embedding[0]; math.Abs(float64(ratio)-2) > 1e-5 {
		t.Errorf("the embedding was not only scaled: %v", f.Embedding[:3])
	}

	// No regions: the whole picture; no faces: an empty answer, no error.
	ch = ask(e, context.Background(), pic, nil)
	req2, _ := w.nextFaces(t)
	if len(req2.Regions) != 0 || req2.ID == req.ID {
		t.Errorf("second request = %+v", req2)
	}
	w.faceResult(t, proto.FaceResult{ID: req2.ID, Width: 320, Height: 240})
	if c := answerOf(t, ch); c.err != nil || len(c.faces) != 0 {
		t.Errorf("Faces with no face = %+v, %v", c.faces, c.err)
	}

	// The face models are never downloaded by detection.
	for _, id := range e.models.calls() {
		if id == modellib.IDFace {
			t.Errorf("detection asked the library to install the face models")
		}
	}
	if e.spawner.count() != 1 {
		t.Errorf("%d workers were started, want 1", e.spawner.count())
	}
}

func TestFaceStatusInEachState(t *testing.T) {
	e := newEnv(t)
	// Off.
	want := FaceStatus{State: "detection_off", Detail: "Face recognition needs local detection to be on."}
	if st := e.svc.FaceStatus(); st != want {
		t.Errorf("off: %+v", st)
	}
	if _, err := e.svc.Faces(context.Background(), picture(t, 32, 32), nil); !errors.Is(err, ErrFacesUnavailable) {
		t.Errorf("Faces while off: %v", err)
	}
	// Installed changes nothing while detection is off.
	e.models.installFace()
	if st := e.svc.FaceStatus(); st.State != FaceStateDetectionOff {
		t.Errorf("off, installed: %+v", st)
	}
	e.models.removeFace()

	// On, not installed.
	e.svc.Start()
	first := e.spawner.next(t)
	eventually(t, "running", func() bool { return e.svc.Status().State == StateRunning })
	st := e.svc.FaceStatus()
	if st.State != FaceStateNotInstalled || st.Model != "" ||
		st.Detail != "The face recognition model is not installed. Install it under Models to switch face recognition on." {
		t.Errorf("not installed: %+v", st)
	}
	if _, err := e.svc.Faces(context.Background(), picture(t, 32, 32), nil); !errors.Is(err, ErrFacesUnavailable) {
		t.Errorf("Faces while not installed: %v", err)
	}
	var cfg proto.Config
	mustJSON(t, first.next(t, proto.MsgConfig), &cfg)
	if cfg.FaceFinder != "" || cfg.FaceEmbedder != "" {
		t.Errorf("the worker was given face files that are not installed: %+v", cfg)
	}
	e.svc.Stop()

	// Installed, the worker not ready yet: starting.
	e.models.installFace()
	e.spawner.prepare = func(_ int, w *fakeWorker) { w.answer = false }
	e.svc.Start()
	second := e.spawner.next(t)
	second.next(t, proto.MsgConfig)
	if st := e.svc.FaceStatus(); st != (FaceStatus{State: "starting", Detail: "Face recognition is starting."}) {
		t.Errorf("starting: %+v", st)
	}
	if _, err := e.svc.Faces(context.Background(), picture(t, 32, 32), nil); !errors.Is(err, ErrFacesUnavailable) {
		t.Errorf("Faces while starting: %v", err)
	}

	// The worker could not load the face models: error, with its
	// sentence, and detection runs.
	const sentence = "The face finder file is not the model this recorder expects: it has no output named cls_8 (it has: boxes, scores)."
	_ = second.w.JSON(proto.MsgReady, proto.Ready{
		Version: proto.Version, Input: [2]int{640, 640}, Layout: "rows6", Faces: false, FaceError: sentence,
	})
	eventually(t, "the error", func() bool { return e.svc.FaceStatus().State == FaceStateError })
	if st := e.svc.FaceStatus(); st != (FaceStatus{State: "error", Detail: sentence}) {
		t.Errorf("error: %+v", st)
	}
	if st := e.svc.Status(); st.State != StateRunning || st.Detail != "" {
		t.Errorf("detection with a face model that did not load: %+v", st)
	}
	if _, err := e.svc.Faces(context.Background(), picture(t, 32, 32), nil); !errors.Is(err, ErrFacesUnavailable) {
		t.Errorf("Faces while in error: %v", err)
	}
	if !e.logs.has("face recognition could not start: " + sentence) {
		t.Errorf("the log does not say why face recognition could not start")
	}
	// It stays that way: the worker is not started again and again for
	// a file that will not load.
	time.Sleep(4 * e.svc.t.reconcile)
	if n := e.spawner.count(); n != 2 {
		t.Errorf("%d workers were started, want 2", n)
	}
	e.svc.Stop()

	// Ready.
	e.spawner.prepare = nil
	e.svc.Start()
	e.spawner.next(t)
	eventually(t, "ready", func() bool { return e.svc.FaceStatus().State == FaceStateReady })
	if st := e.svc.FaceStatus(); st != (FaceStatus{State: "ready", Model: FaceModelName}) {
		t.Errorf("ready: %+v", st)
	}
	e.svc.Stop()
	if st := e.svc.FaceStatus(); st.State != FaceStateDetectionOff {
		t.Errorf("after Stop: %+v", st)
	}
}

// A service made with nothing (as a test of the card does) answers
// without a model library.
func TestFaceStatusWithoutModels(t *testing.T) {
	s := New(Deps{})
	if st := s.FaceStatus(); st.State != FaceStateDetectionOff {
		t.Errorf("status = %+v", st)
	}
	if _, err := s.Faces(context.Background(), []byte{1}, nil); !errors.Is(err, ErrFacesUnavailable) {
		t.Errorf("Faces = %v", err)
	}
}

// Installing the face models starts the worker again with them, and
// removing them starts it again without. Neither is a failure: however
// often it happens, the card never says the worker keeps stopping.
func TestWorkerIsStartedAgainWhenTheFaceModelsComeAndGo(t *testing.T) {
	e := newEnv(t)
	e.camera("cam-a", "front", true)
	e.mpeg4("front_sub")
	// A failure would be waited out for a long time; a planned restart
	// is not.
	e.svc.t.restart = time.Hour
	e.svc.t.restartMax = time.Hour
	e.svc.Start()
	w := e.spawner.next(t)
	var cfg proto.Config
	mustJSON(t, w.next(t, proto.MsgConfig), &cfg)
	if cfg.FaceFinder != "" {
		t.Fatalf("the first worker has face files: %+v", cfg)
	}
	w.nextOpen(t)
	eventually(t, "running", func() bool { return e.svc.Status().State == StateRunning })

	workers := 1
	// More often than failLimit, which would be the error state.
	for round := 0; round < 4; round++ {
		e.models.installFace()
		next := e.spawner.next(t)
		workers++
		cfg = proto.Config{}
		mustJSON(t, next.next(t, proto.MsgConfig), &cfg)
		if cfg.FaceFinder == "" || cfg.FaceEmbedder == "" {
			t.Fatalf("round %d: the worker started after the install has no face files: %+v", round, cfg)
		}
		eventually(t, "the old worker gone", w.gone)
		if w.killed.Load() {
			t.Errorf("round %d: the old worker was killed, not asked to leave", round)
		}
		next.nextOpen(t) // the camera is opened again
		eventually(t, "ready", func() bool { return e.svc.FaceStatus().State == FaceStateReady })
		if st := e.svc.Status(); st.State != StateRunning {
			t.Fatalf("round %d: detection is %+v after the install", round, st)
		}
		w = next

		e.models.removeFace()
		if st := e.svc.FaceStatus(); st.State != FaceStateNotInstalled {
			t.Errorf("round %d: status right after the removal = %+v", round, st)
		}
		next = e.spawner.next(t)
		workers++
		cfg = proto.Config{}
		mustJSON(t, next.next(t, proto.MsgConfig), &cfg)
		if cfg.FaceFinder != "" || cfg.FaceEmbedder != "" {
			t.Fatalf("round %d: the worker started after the removal has face files: %+v", round, cfg)
		}
		next.nextOpen(t)
		eventually(t, "running", func() bool { return e.svc.Status().State == StateRunning })
		w = next
	}
	if n := e.spawner.count(); n != workers {
		t.Errorf("%d workers were started, want %d", n, workers)
	}
	if e.logs.has("the detection worker stopped") || e.logs.has("keeps stopping") {
		e.logs.mu.Lock()
		defer e.logs.mu.Unlock()
		t.Errorf("a planned restart was taken for a failure:\n%s", strings.Join(e.logs.lines, "\n"))
	}
	if !e.logs.has("the detection worker is being started again: the face recognition model was installed") ||
		!e.logs.has("the detection worker is being started again: the face recognition model was removed") {
		t.Errorf("the log does not say why the worker was started again")
	}
	if st := e.svc.Status(); st.State != StateRunning || st.Detail != "" {
		t.Errorf("status at the end = %+v", st)
	}
}

// While the worker has just been started with the models that were
// installed a moment ago, status is "starting", not an error.
func TestFaceStatusBetweenInstallAndRestart(t *testing.T) {
	e := newEnv(t)
	e.svc.t.reconcile = time.Hour // the restart never comes in this test
	e.svc.Start()
	e.spawner.next(t)
	eventually(t, "running", func() bool { return e.svc.Status().State == StateRunning })
	e.models.installFace()
	if st := e.svc.FaceStatus(); st.State != FaceStateStarting {
		t.Errorf("status = %+v, want starting", st)
	}
	if _, err := e.svc.Faces(context.Background(), picture(t, 32, 32), nil); !errors.Is(err, ErrFacesUnavailable) {
		t.Errorf("Faces = %v", err)
	}
}

func TestFacesWorkerDiesDuringARequest(t *testing.T) {
	e, w := facesEnv(t)
	ch := ask(e, context.Background(), picture(t, 64, 64), nil)
	w.nextFaces(t)
	w.exit(errors.New("exit status 139"))
	c := answerOf(t, ch)
	if c.err == nil || c.err.Error() != "the detection worker stopped while it was looking for faces" {
		t.Fatalf("Faces = %+v, %v", c.faces, c.err)
	}
	// The usual restart follows, and face recognition is back.
	second := e.spawner.next(t)
	eventually(t, "ready again", func() bool { return e.svc.FaceStatus().State == FaceStateReady })
	if !e.logs.has("the detection worker stopped: it ended (exit status 139)") {
		t.Errorf("the worker's death was not logged as a failure")
	}
	ch = ask(e, context.Background(), picture(t, 64, 64), nil)
	req, _ := second.nextFaces(t)
	second.faceResult(t, proto.FaceResult{ID: req.ID, Faces: []proto.Face{oneFace()}})
	if c := answerOf(t, ch); c.err != nil || len(c.faces) != 1 {
		t.Errorf("Faces after the restart = %+v, %v", c.faces, c.err)
	}
}

func TestFacesStopDuringARequest(t *testing.T) {
	e, w := facesEnv(t)
	ch := ask(e, context.Background(), picture(t, 64, 64), nil)
	w.nextFaces(t)
	e.svc.Stop()
	if c := answerOf(t, ch); c.err == nil {
		t.Fatalf("Faces returned %+v after Stop", c.faces)
	}
}

func TestFacesRefusals(t *testing.T) {
	e, w := facesEnv(t)

	// Too large: refused here, never sent.
	_, err := e.svc.Faces(context.Background(), make([]byte, 6<<20+1), nil)
	if err == nil || err.Error() != "the picture is too large to look for faces in (6.0 MB; the limit is 6 MB)" {
		t.Errorf("an oversize picture: %v", err)
	}
	if _, err := e.svc.Faces(context.Background(), nil, nil); err == nil {
		t.Errorf("no picture at all was accepted")
	}
	select {
	case m := <-w.got:
		if m.t == proto.MsgFaces {
			t.Fatalf("a refused picture was sent to the worker")
		}
	case <-time.After(50 * time.Millisecond):
	}

	// Exactly the limit is taken.
	ch := ask(e, context.Background(), make([]byte, 6<<20), nil)
	req, pic := w.nextFaces(t)
	if len(pic) != 6<<20 {
		t.Fatalf("the worker got %d bytes", len(pic))
	}
	// The worker's own sentence is the error.
	w.faceResult(t, proto.FaceResult{ID: req.ID, Error: "The picture could not be read: it is not a JPEG the recorder can open."})
	if c := answerOf(t, ch); c.err == nil || c.err.Error() != "The picture could not be read: it is not a JPEG the recorder can open." {
		t.Errorf("the worker's error: %v", c.err)
	}

	// An embedding that is not 128 numbers is an error.
	ch = ask(e, context.Background(), picture(t, 64, 64), nil)
	req, _ = w.nextFaces(t)
	short := oneFace()
	short.Embedding = embedding(64)
	w.faceResult(t, proto.FaceResult{ID: req.ID, Faces: []proto.Face{oneFace(), short}})
	if c := answerOf(t, ch); c.err == nil || c.faces != nil ||
		c.err.Error() != "the detection worker described a face with 64 numbers, not the 128 expected" {
		t.Errorf("a short embedding: %+v, %v", c.faces, c.err)
	}
	// And so is one of zeros.
	ch = ask(e, context.Background(), picture(t, 64, 64), nil)
	req, _ = w.nextFaces(t)
	zero := oneFace()
	zero.Embedding = make([]float32, FaceEmbeddingSize)
	w.faceResult(t, proto.FaceResult{ID: req.ID, Faces: []proto.Face{zero}})
	if c := answerOf(t, ch); c.err == nil {
		t.Errorf("an embedding of zeros was accepted")
	}
	// An answer that cannot be read fails the request.
	ch = ask(e, context.Background(), picture(t, 64, 64), nil)
	w.nextFaces(t)
	if err := w.w.JSON(proto.MsgFaceResult, "not a result"); err != nil {
		t.Fatal(err)
	}
	if c := answerOf(t, ch); c.err == nil {
		t.Errorf("an unreadable answer was accepted")
	}
	// None of this ended the worker.
	if e.spawner.count() != 1 || e.svc.FaceStatus().State != FaceStateReady {
		t.Errorf("workers = %d, status = %+v", e.spawner.count(), e.svc.FaceStatus())
	}
}

// An answer whose id is not the one waited for is dropped: it belongs
// to a request nobody waits for any more.
func TestFacesAnswerWithAnotherIDIsDropped(t *testing.T) {
	e, w := facesEnv(t)

	// A request that is given up on.
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	ch := ask(e, ctx, picture(t, 64, 64), nil)
	old, _ := w.nextFaces(t)
	if c := answerOf(t, ch); !errors.Is(c.err, context.DeadlineExceeded) {
		t.Fatalf("Faces after its deadline = %+v, %v", c.faces, c.err)
	}

	// The next one. The late answer to the old one arrives first, with
	// two faces; then one with an id that was never asked; then its own.
	ch = ask(e, context.Background(), picture(t, 64, 64), nil)
	req, _ := w.nextFaces(t)
	if req.ID == old.ID {
		t.Fatalf("two requests share the id %d", req.ID)
	}
	w.faceResult(t, proto.FaceResult{ID: old.ID, Faces: []proto.Face{oneFace(), oneFace()}})
	w.faceResult(t, proto.FaceResult{ID: req.ID + 1000, Error: "not yours"})
	select {
	case c := <-ch:
		t.Fatalf("Faces took an answer that was not its own: %+v, %v", c.faces, c.err)
	case <-time.After(80 * time.Millisecond):
	}
	w.faceResult(t, proto.FaceResult{ID: req.ID, Faces: []proto.Face{oneFace()}})
	if c := answerOf(t, ch); c.err != nil || len(c.faces) != 1 {
		t.Errorf("Faces = %+v, %v", c.faces, c.err)
	}
	// An answer when nobody waits at all is dropped too.
	w.faceResult(t, proto.FaceResult{ID: req.ID, Faces: []proto.Face{oneFace()}})
	ch = ask(e, context.Background(), picture(t, 64, 64), nil)
	req, _ = w.nextFaces(t)
	w.faceResult(t, proto.FaceResult{ID: req.ID})
	if c := answerOf(t, ch); c.err != nil || len(c.faces) != 0 {
		t.Errorf("Faces = %+v, %v", c.faces, c.err)
	}
}

// One picture at a time: a second call is sent to the worker only when
// the first has its answer, and a call that waits for its turn ends
// with its context.
func TestFacesOneAtATime(t *testing.T) {
	e, w := facesEnv(t)
	first := ask(e, context.Background(), picture(t, 64, 64), nil)
	req1, _ := w.nextFaces(t)

	second := ask(e, context.Background(), picture(t, 48, 48), [][4]float64{{0, 0, 0.5, 0.5}})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := e.svc.Faces(ctx, picture(t, 32, 32), nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a call waiting for its turn past its deadline: %v", err)
	}
	select {
	case m := <-w.got:
		if m.t == proto.MsgFaces {
			t.Fatalf("a second request was sent while the first had no answer")
		}
	case <-time.After(50 * time.Millisecond):
	}

	w.faceResult(t, proto.FaceResult{ID: req1.ID, Faces: []proto.Face{oneFace()}})
	if c := answerOf(t, first); c.err != nil || len(c.faces) != 1 {
		t.Fatalf("first = %+v, %v", c.faces, c.err)
	}
	req2, _ := w.nextFaces(t)
	if len(req2.Regions) != 1 || req2.ID == req1.ID {
		t.Fatalf("second request = %+v", req2)
	}
	w.faceResult(t, proto.FaceResult{ID: req2.ID})
	if c := answerOf(t, second); c.err != nil || len(c.faces) != 0 {
		t.Fatalf("second = %+v, %v", c.faces, c.err)
	}
}

// A context without a deadline waits 10 s and no longer. The constant
// is checked rather than waited out.
func TestFacesFixedValues(t *testing.T) {
	if faceWait != 10*time.Second || faceMaxPicture != 6<<20 || FaceEmbeddingSize != 128 || FaceModelName != "sface_2021dec" {
		t.Errorf("fixed values changed: wait %s, picture %d, size %d, model %s",
			faceWait, faceMaxPicture, FaceEmbeddingSize, FaceModelName)
	}
	if faceMaxPicture+1024 > proto.MaxMessage {
		t.Errorf("the largest picture does not fit a message")
	}
}

// A worker of another protocol version is still refused as before.
func TestVersionMismatchIsStillReported(t *testing.T) {
	e := newEnv(t)
	e.models.installFace()
	e.spawner.prepare = func(n int, w *fakeWorker) {
		if n == 0 {
			w.answer = false
			go func() {
				w.next(t, proto.MsgConfig)
				_ = w.w.JSON(proto.MsgReady, proto.Ready{Version: 1, Input: [2]int{640, 640}, Layout: "rows6", Faces: true})
			}()
		}
	}
	e.svc.Start()
	e.spawner.next(t)
	eventually(t, "the mismatch logged", func() bool {
		return e.logs.has("the detection worker stopped: it speaks another version of the protocol than the recorder")
	})
	// The next worker speaks this version and all is well.
	eventually(t, "ready", func() bool { return e.svc.FaceStatus().State == FaceStateReady })
	if e.spawner.count() != 2 {
		t.Errorf("%d workers were started, want 2", e.spawner.count())
	}
}
