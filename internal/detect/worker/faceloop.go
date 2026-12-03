package worker

import (
	"fmt"

	"github.com/bluenviron/mediamtx/internal/detect/proto"
)

// faceQueue is how many faces requests may wait. The recorder sends
// one at a time; the room is for a request the recorder gave up
// waiting for while the next arrives.
const faceQueue = 4

// faceJob is one faces request waiting for the face models.
type faceJob struct {
	req  proto.FacesRequest
	jpeg []byte
}

// closer is what face models that hold something to free have.
type closer interface{ close() }

// startFaces gives the engine its face models (nil: none) and starts
// the one goroutine that runs them. Faces are looked for beside
// detection, never in its way: the goroutine that reads the recorder's
// messages only hands a request over.
func (e *engine) startFaces(m faceModels) {
	e.faceModels = m
	if m == nil {
		return
	}
	e.faceJobs = make(chan faceJob, faceQueue)
	e.faceWG.Add(1)
	go func() {
		defer e.faceWG.Done()
		input := make([]float32, 3*faceFinderSize*faceFinderSize)
		for job := range e.faceJobs {
			e.faceAnswer(findFaces(m, input, job.req, job.jpeg))
		}
	}()
}

// stopFaces lets the requests already taken finish and frees the face
// models. It must run before the detector
// unloads the runtime.
func (e *engine) stopFaces() {
	if e.faceJobs != nil {
		close(e.faceJobs)
		e.faceWG.Wait()
		e.faceJobs = nil
	}
	if c, ok := e.faceModels.(closer); ok {
		c.close()
	}
	e.faceModels = nil
}

// faces takes one faces request. It never waits: the request is
// queued, or answered at once with a sentence when it cannot be.
func (e *engine) faces(req proto.FacesRequest, jpeg []byte) {
	if e.faceJobs == nil {
		e.faceAnswer(proto.FaceResult{
			ID: req.ID, Faces: []proto.Face{},
			Error: "Face recognition is not running in the detection worker.",
		})
		return
	}
	// The message's bytes are only valid until the next message.
	job := faceJob{req: req, jpeg: append([]byte(nil), jpeg...)}
	select {
	case e.faceJobs <- job:
	default:
		e.faceAnswer(proto.FaceResult{
			ID: req.ID, Faces: []proto.Face{},
			Error: "Face recognition is busy with other pictures.",
		})
	}
}

// faceAnswer writes the answer to a faces request.
func (e *engine) faceAnswer(res proto.FaceResult) {
	if res.Error != "" {
		fmt.Fprintf(e.errw, "detection worker: faces request %d: %s\n", res.ID, res.Error)
	}
	if err := e.w.JSON(proto.MsgFaceResult, res); err != nil {
		e.mu.Lock()
		if e.writeErr == nil {
			e.writeErr = err
		}
		e.mu.Unlock()
	}
}
