package detect

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/bluenviron/mediamtx/internal/detect/proto"
	"github.com/bluenviron/mediamtx/internal/logger"
	"github.com/bluenviron/mediamtx/internal/modellib"
)

// Face recognition runs in the detection worker, beside the detector,
// with two models from the model library's "face" entry. It is on when
// that entry is installed and local detection is running, and off
// otherwise: there is no setting.

const (
	// FaceEmbeddingSize is how many numbers describe one face.
	FaceEmbeddingSize = proto.FaceEmbeddingSize
	// FaceModelName names the model the numbers come from. Numbers of
	// different models cannot be compared, so what is stored with a
	// face carries this name.
	FaceModelName = "sface_2021dec"
	// faceMaxPicture is the largest JPEG Faces takes.
	faceMaxPicture = 6 << 20
	// faceWait is how long Faces waits when its context sets no limit.
	faceWait = 10 * time.Second
)

// The states of FaceStatus.
const (
	FaceStateReady        = "ready"
	FaceStateNotInstalled = "not_installed"
	FaceStateDetectionOff = "detection_off"
	FaceStateStarting     = "starting"
	FaceStateError        = "error"
)

// Face is one face found in a picture.
type Face struct {
	Box   [4]float64 // x, y, width, height as fractions of the picture
	Score float64
	// Landmarks are the right eye, the left eye, the tip of the nose
	// and the right and left corners of the mouth, as fractions of the
	// picture.
	Landmarks [5][2]float64
	Embedding []float32 // FaceEmbeddingSize numbers, unit length
}

// FaceStatus says where face recognition stands.
type FaceStatus struct {
	// State is ready, not_installed, detection_off, starting or error.
	State string
	// Detail is a sentence for a person; empty when ready.
	Detail string
	// Model is FaceModelName when ready.
	Model string
}

// ErrFacesUnavailable is returned by Faces while face recognition is
// not ready; FaceStatus says why.
var ErrFacesUnavailable = errors.New("face recognition is not running")

// faceState is where face recognition stands with the worker that is
// running now. It is part of run and guarded by run.mu.
type faceState struct {
	// out is the ready worker's outbox; nil while no worker is ready.
	out *outbox
	// configured: the worker was started with the face models.
	configured bool
	// ok: the worker opened them. err: why it could not.
	ok  bool
	err string
	// seq numbers the requests; call is the one being waited for.
	seq  uint64
	call *faceCall
}

// faceCall is one request waiting for its answer.
type faceCall struct {
	id uint64
	ch chan faceAnswer // room for one
}

type faceAnswer struct {
	res proto.FaceResult
	err error
}

// faceFiles returns the paths of the two face model files when the
// face entry is installed, and two empty strings otherwise.
func (s *Service) faceFiles() (finder, embedder string) {
	if s.d.Models == nil {
		return "", ""
	}
	dir, ok := s.d.Models.Path(modellib.IDFace)
	if !ok {
		return "", ""
	}
	return modellib.FaceFinderModel(dir), modellib.FaceEmbedderModel(dir)
}

// FaceStatus reports where face recognition stands. It never blocks.
func (s *Service) FaceStatus() FaceStatus {
	r := s.current()
	if r == nil {
		return FaceStatus{State: FaceStateDetectionOff, Detail: "Face recognition needs local detection to be on."}
	}
	if finder, _ := s.faceFiles(); finder == "" {
		return FaceStatus{
			State:  FaceStateNotInstalled,
			Detail: "The face recognition model is not installed. Install it under Models to switch face recognition on.",
		}
	}
	r.mu.Lock()
	f := r.faces
	r.mu.Unlock()
	switch {
	case f.out == nil || !f.configured:
		// No worker is ready, or the one that is was started before
		// the model was installed and is about to be replaced.
		return FaceStatus{State: FaceStateStarting, Detail: "Face recognition is starting."}
	case f.err != "":
		return FaceStatus{State: FaceStateError, Detail: f.err}
	case !f.ok:
		return FaceStatus{State: FaceStateError, Detail: "The detection worker did not start face recognition."}
	}
	return FaceStatus{State: FaceStateReady, Model: FaceModelName}
}

// Faces finds the faces in a JPEG and describes each. regions are x,
// y, width, height as fractions of the picture; none means the whole
// picture. The largest faces come first, at most eight.
//
// One picture is examined at a time; a second call waits its turn. The
// call ends with the context, or after 10 s when the context sets no
// limit. It returns ErrFacesUnavailable unless FaceStatus is ready.
func (s *Service) Faces(ctx context.Context, jpeg []byte, regions [][4]float64) ([]Face, error) {
	if len(jpeg) == 0 {
		return nil, errors.New("there is no picture to look for faces in")
	}
	if len(jpeg) > faceMaxPicture {
		return nil, fmt.Errorf("the picture is too large to look for faces in (%.1f MB; the limit is %d MB)",
			float64(len(jpeg))/(1<<20), faceMaxPicture>>20)
	}
	if _, has := ctx.Deadline(); !has {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, faceWait)
		defer cancel()
	}
	if s.FaceStatus().State != FaceStateReady {
		return nil, ErrFacesUnavailable
	}

	select {
	case s.faceTurn <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-s.faceTurn }()

	r := s.current()
	if r == nil {
		return nil, ErrFacesUnavailable
	}
	r.mu.Lock()
	f := &r.faces
	if f.out == nil || !f.ok {
		r.mu.Unlock()
		return nil, ErrFacesUnavailable
	}
	f.seq++
	call := &faceCall{id: f.seq, ch: make(chan faceAnswer, 1)}
	f.call = call
	out := f.out
	r.mu.Unlock()

	out.sendFaces(proto.FacesRequest{ID: call.id, Regions: regions}, jpeg)

	select {
	case a := <-call.ch:
		if a.err != nil {
			return nil, a.err
		}
		return facesOf(a.res)
	case <-ctx.Done():
		// The answer, if it still comes, is for nobody: it is dropped
		// because its id is no longer the one waited for.
		r.mu.Lock()
		if r.faces.call == call {
			r.faces.call = nil
		}
		r.mu.Unlock()
		return nil, ctx.Err()
	}
}

// facesOf checks the worker's answer and turns it into Faces.
func facesOf(res proto.FaceResult) ([]Face, error) {
	if res.Error != "" {
		return nil, errors.New(res.Error)
	}
	faces := make([]Face, 0, len(res.Faces))
	for _, f := range res.Faces {
		if len(f.Embedding) != FaceEmbeddingSize {
			return nil, fmt.Errorf("the detection worker described a face with %d numbers, not the %d expected",
				len(f.Embedding), FaceEmbeddingSize)
		}
		var sum float64
		for _, v := range f.Embedding {
			sum += float64(v) * float64(v)
		}
		norm := math.Sqrt(sum)
		if math.IsNaN(norm) || math.IsInf(norm, 0) || norm < 1e-6 {
			return nil, errors.New("the detection worker gave a description of a face that cannot be used")
		}
		emb := make([]float32, FaceEmbeddingSize)
		for i, v := range f.Embedding {
			emb[i] = float32(float64(v) / norm)
		}
		faces = append(faces, Face{Box: f.Box, Score: f.Score, Landmarks: f.Landmarks, Embedding: emb})
	}
	return faces, nil
}

// facesReady notes what the worker said about face recognition when it
// became ready.
func (se *session) facesReady(ready proto.Ready) {
	s := se.s
	configured := se.cfg.FaceFinder != ""
	se.r.mu.Lock()
	se.r.faces.out = se.out
	se.r.faces.configured = configured
	se.r.faces.ok = configured && ready.Faces
	se.r.faces.err = ""
	if configured && !ready.Faces {
		se.r.faces.err = ready.FaceError
	}
	se.r.mu.Unlock()
	switch {
	case !configured:
	case ready.Faces:
		s.logf(logger.Info, "face recognition is ready (%s)", FaceModelName)
	default:
		s.logf(logger.Warn, "face recognition could not start: %s", ready.FaceError)
	}
}

// facesGone ends face recognition with this session's worker: a
// request that is waiting fails.
func (se *session) facesGone() {
	se.r.mu.Lock()
	f := &se.r.faces
	if f.out != se.out {
		// This session's worker never became ready.
		se.r.mu.Unlock()
		return
	}
	call := f.call
	*f = faceState{seq: f.seq}
	se.r.mu.Unlock()
	if call != nil {
		call.ch <- faceAnswer{err: errors.New("the detection worker stopped while it was looking for faces")}
	}
}

// faceResult takes the worker's answer to a faces request to the call
// that waits for it. An answer nobody waits for is dropped.
func (se *session) faceResult(p []byte) {
	var res proto.FaceResult
	err := json.Unmarshal(p, &res)
	se.r.mu.Lock()
	call := se.r.faces.call
	if call == nil || (err == nil && res.ID != call.id) {
		se.r.mu.Unlock()
		return
	}
	se.r.faces.call = nil
	se.r.mu.Unlock()
	if err != nil {
		call.ch <- faceAnswer{err: errors.New("the detection worker's answer about faces could not be read")}
		return
	}
	call.ch <- faceAnswer{res: res}
}

// faceFilesChanged says whether the face models were installed or
// removed since this session's worker was started. The worker is then
// replaced by one started with what is there now.
func (se *session) faceFilesChanged() (string, bool) {
	finder, embedder := se.s.faceFiles()
	if finder == se.cfg.FaceFinder && embedder == se.cfg.FaceEmbedder {
		return "", false
	}
	if finder == "" {
		return "the face recognition model was removed", true
	}
	return "the face recognition model was installed", true
}
