package api

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"runtime"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/detect"
	"github.com/bluenviron/mediamtx/internal/extensions"
	"github.com/bluenviron/mediamtx/internal/modellib"
)

// localDetectionExtensionID is the id of the Local detection card. It
// is also the name models are "used by" (defs.ModelUserLocalDetection).
const localDetectionExtensionID = defs.ModelUserLocalDetection

const localDetectionSummary = "Looks at every camera's video on this recorder, with no cloud service, and says what is " +
	"in it. It raises an event when a person, a vehicle or an animal appears or starts moving, and when " +
	"a bag (backpack, handbag, suitcase), a knife or a baseball bat appears. It also recognises more " +
	"than fifty everyday things such as chairs, bottles, TVs and plants. Those never raise an event; " +
	"when one is moved it is noted on the recorded footage, so you can search for it. When a camera has " +
	"already reported motion, what local detection finds is added to that same event instead of making " +
	"a second one. The first time it is switched on it downloads a detection model (about 34 MB). It " +
	"watches each camera's low-resolution stream where there is one, runs at low priority and skips " +
	"pictures rather than slow recording down."

// localDetector is the part of detect.Service the card uses.
type localDetector interface {
	Start()
	Stop()
	Status() detect.Status
}

// LocalDetectionExtension is the Local detection card on the
// Extensions page: a switch and no settings.
type LocalDetectionExtension struct {
	api *API
	// svc is nil when the recorder could not build the service (it
	// has no model library).
	svc localDetector
	// supported says whether there are builds of the runtime for this
	// machine. A seam for tests; modellib.Supported otherwise.
	supported func() bool
}

// NewLocalDetectionExtension returns the extension for registering
// with the extension registry. svc may be nil when the recorder has no
// model library; the card then says so and cannot be switched on.
func NewLocalDetectionExtension(a *API, svc *detect.Service) *LocalDetectionExtension {
	e := &LocalDetectionExtension{api: a, supported: modellib.Supported}
	if svc != nil {
		e.svc = svc
	}
	return e
}

// Info implements extensions.Extension.
func (e *LocalDetectionExtension) Info() extensions.Info {
	return extensions.Info{
		ID:      localDetectionExtensionID,
		Section: defs.ExtensionSectionDetection,
		Name:    "Local detection",
		Summary: localDetectionSummary,
		// On or off; there is nothing to set.
		Schema: json.RawMessage(`{"type":"object","properties":{}}`),
	}
}

func (e *LocalDetectionExtension) hasLibrary() bool {
	return e.api.Models != nil && e.svc != nil
}

// Requirements implements extensions.Extension.
func (e *LocalDetectionExtension) Requirements(context.Context) []defs.ExtensionRequirement {
	reqs := []defs.ExtensionRequirement{{
		Label: "A 64-bit Linux recorder (Intel/AMD or ARM)",
		Met:   e.supported(),
		Detail: fmt.Sprintf("This recorder: %s, %d processor threads",
			modellib.Platform(), runtime.NumCPU()),
	}}
	library := defs.ExtensionRequirement{Label: "The model library", Met: e.hasLibrary()}
	if !library.Met {
		library.Detail = "The recorder has no data directory."
	}
	return append(reqs, library)
}

// Apply implements extensions.Extension: on starts the service, off
// stops it. Starting returns at once; the download and the worker
// follow in the background.
func (e *LocalDetectionExtension) Apply(_ context.Context, enabled bool, _ map[string]any) error {
	if e.svc == nil {
		return nil
	}
	if enabled && e.hasLibrary() && e.supported() {
		e.svc.Start()
	} else {
		e.svc.Stop()
	}
	return nil
}

// Status implements extensions.Extension.
func (e *LocalDetectionExtension) Status(context.Context) defs.ExtensionStatus {
	switch {
	case !e.hasLibrary():
		return defs.ExtensionStatus{State: defs.ExtensionStateError, Detail: "The recorder has no data directory."}
	case !e.supported():
		return defs.ExtensionStatus{
			State:  defs.ExtensionStateError,
			Detail: "There is no build of the detector for this recorder's processor (" + modellib.Platform() + ").",
		}
	}
	st := e.svc.Status()
	switch st.State {
	case detect.StateRunning:
		speed := "Not measured yet"
		if st.PictureMS > 0 {
			speed = fmt.Sprintf("%d ms a picture", int(math.Round(st.PictureMS)))
		}
		out := defs.ExtensionStatus{
			State: defs.ExtensionStateRunning,
			Metrics: []defs.ExtensionMetric{
				{Label: "Cameras watched", Value: fmt.Sprint(st.Cameras)},
				{Label: "In view now", Value: fmt.Sprint(st.Objects)},
				{Label: "Speed", Value: speed},
			},
		}
		if st.Behind {
			out.Detail = "This recorder's processor cannot keep up with every camera, so some pictures are skipped."
		}
		return out
	case detect.StateSettingUp:
		detail := st.Detail
		if st.Downloading && st.TotalBytes > 0 {
			detail = fmt.Sprintf("Downloading what detection needs (%d of %d MB).",
				megabytes(st.DoneBytes), megabytes(st.TotalBytes))
		}
		return defs.ExtensionStatus{State: defs.ExtensionStateNeedsSetup, Detail: detail}
	case detect.StateError:
		return defs.ExtensionStatus{State: defs.ExtensionStateError, Detail: st.Detail}
	}
	return defs.ExtensionStatus{State: defs.ExtensionStateError, Detail: "The detection service is not running."}
}

// faceFinder is local face recognition as the assistant's memory uses
// it: the detection worker, when the face model is installed.
type faceFinder struct {
	svc *detect.Service
}

// NewFaceFinder returns the detection service as a FaceFinder; nil
// when the recorder has no detection service.
func NewFaceFinder(s *detect.Service) FaceFinder {
	if s == nil {
		return nil
	}
	return faceFinder{svc: s}
}

// Faces implements FaceFinder.
func (f faceFinder) Faces(ctx context.Context, jpeg []byte, regions [][4]float64) ([]FoundFace, error) {
	found, err := f.svc.Faces(ctx, jpeg, regions)
	if err != nil {
		return nil, err
	}
	out := make([]FoundFace, 0, len(found))
	for _, face := range found {
		out = append(out, FoundFace{Box: face.Box, Score: face.Score, Embedding: face.Embedding})
	}
	return out, nil
}

// FaceStatus implements FaceFinder. The states have the same names in
// both packages.
func (f faceFinder) FaceStatus() defs.AIFaceStatus {
	st := f.svc.FaceStatus()
	return defs.AIFaceStatus{State: st.State, Detail: st.Detail, Model: st.Model}
}
