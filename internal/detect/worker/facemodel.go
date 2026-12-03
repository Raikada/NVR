package worker

import (
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

	ort "github.com/yalue/onnxruntime_go"

	"github.com/bluenviron/mediamtx/internal/detect/proto"
)

// The two face models, exactly as OpenCV's own face_detect.cpp and
// face_recognize.cpp use them.
//
// Finder (YuNet 2023mar): one float32 input [1,3,640,640], NCHW, BGR,
// values 0..255; twelve outputs read by name (faceFinderOutputs).
//
// Embedder (SFace 2021dec): one float32 input [1,3,112,112], NCHW,
// RGB, values 0..255; one float32 output of 128 numbers. Two faces are
// compared by the cosine of their outputs scaled to length one.

// What a sentence about a wrong file starts with.
const (
	notTheFinder   = "The face finder file is not the model this recorder expects: "
	notTheEmbedder = "The face recognition file is not the model this recorder expects: "
)

// tensorInfo is what a model file says about one input or output.
type tensorInfo struct {
	name string
	// floats: it is a tensor of float32.
	floats bool
	// dims are its dimensions; one that the file leaves open is 0 or
	// less.
	dims []int64
}

func tensorInfos(list []ort.InputOutputInfo) []tensorInfo {
	out := make([]tensorInfo, len(list))
	for i, io := range list {
		out[i] = tensorInfo{
			name:   io.Name,
			floats: io.OrtValueType == ort.ONNXTypeTensor && io.DataType == ort.TensorElementDataTypeFloat,
			dims:   []int64(io.Dimensions),
		}
	}
	return out
}

func namesOf(list []tensorInfo) string {
	if len(list) == 0 {
		return "none"
	}
	names := make([]string, len(list))
	for i, t := range list {
		names[i] = t.name
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

// checkPictureInput checks that a model has exactly one input and that
// it is a float32 picture [1,3,side,side]. A dimension the file leaves
// open is accepted: the worker always gives exactly this shape.
func checkPictureInput(prefix string, ins []tensorInfo, side int64) error {
	if len(ins) != 1 {
		return fmt.Errorf("%sit has %d inputs, not one.", prefix, len(ins)) //nolint:revive,staticcheck
	}
	in := ins[0]
	want := []int64{1, 3, side, side}
	if !in.floats {
		return fmt.Errorf("%sits input %s is not a tensor of 32-bit floats.", prefix, in.name) //nolint:revive,staticcheck
	}
	ok := len(in.dims) == len(want)
	for i := 0; ok && i < len(want); i++ {
		ok = in.dims[i] <= 0 || in.dims[i] == want[i]
	}
	if !ok {
		return fmt.Errorf("%sits input is %v, not %v.", prefix, in.dims, want) //nolint:revive,staticcheck
	}
	return nil
}

// knownSize returns how many numbers a tensor of these dimensions
// holds, and false when the file leaves one of them open.
func knownSize(dims []int64) (int, bool) {
	n := 1
	for _, d := range dims {
		if d <= 0 {
			return 0, false
		}
		n *= int(d)
	}
	return n, true
}

// checkFinderInfo checks that a file is the face finder: its input,
// and its twelve outputs by name, each a tensor of floats of the size
// its stride gives. An output with an open dimension is checked on
// every run instead (checkYuNet).
func checkFinderInfo(ins, outs []tensorInfo) error {
	if err := checkPictureInput(notTheFinder, ins, faceFinderSize); err != nil {
		return err
	}
	byName := make(map[string]tensorInfo, len(outs))
	for _, o := range outs {
		byName[o.name] = o
	}
	for _, name := range faceFinderOutputs {
		o, ok := byName[name]
		if !ok {
			return fmt.Errorf("%sit has no output named %s (it has: %s).", notTheFinder, name, namesOf(outs)) //nolint:revive,staticcheck
		}
		if !o.floats {
			return fmt.Errorf("%sits output %s is not a tensor of 32-bit floats.", notTheFinder, name) //nolint:revive,staticcheck
		}
		want, _ := yuNetOutputSize(name, faceFinderSize, faceFinderSize)
		if got, known := knownSize(o.dims); known && got != want {
			return fmt.Errorf("%sits output %s is %v, which is %d numbers and not the %d expected.", //nolint:revive,staticcheck
				notTheFinder, name, o.dims, got, want)
		}
	}
	return nil
}

// checkEmbedderInfo checks that a file is the model that describes a
// face: its input, and one output of floats holding 128 numbers.
func checkEmbedderInfo(ins, outs []tensorInfo) error {
	if err := checkPictureInput(notTheEmbedder, ins, faceAlignedSize); err != nil {
		return err
	}
	if len(outs) != 1 {
		return fmt.Errorf("%sit has %d outputs, not one (it has: %s).", notTheEmbedder, len(outs), namesOf(outs)) //nolint:revive,staticcheck
	}
	o := outs[0]
	if !o.floats {
		return fmt.Errorf("%sits output %s is not a tensor of 32-bit floats.", notTheEmbedder, o.name) //nolint:revive,staticcheck
	}
	if got, known := knownSize(o.dims); known && got != proto.FaceEmbeddingSize {
		return fmt.Errorf("%sits output is %v, which is %d numbers and not the %d expected.", //nolint:revive,staticcheck
			notTheEmbedder, o.dims, got, proto.FaceEmbeddingSize)
	}
	return nil
}

// faceSessions is the two face models open in ONNX Runtime. It is used
// by one goroutine at a time.
type faceSessions struct {
	finder      *ort.DynamicAdvancedSession
	finderIn    *ort.Tensor[float32]
	embedder    *ort.DynamicAdvancedSession
	embedderIn  *ort.Tensor[float32]
	finderNames []string
}

// openFaces opens the two face models in the runtime openDetector has
// loaded. Every error is a sentence a person can read: it is shown
// where face recognition is set up. A failure here never stops
// detection.
func openFaces(cfg proto.Config) (_ *faceSessions, err error) {
	if cfg.FaceFinder == "" || cfg.FaceEmbedder == "" {
		return nil, errors.New("Face recognition needs both of its model files.") //nolint:revive,staticcheck
	}
	if _, serr := os.Stat(cfg.FaceFinder); serr != nil {
		return nil, fmt.Errorf("The face finder file is missing (%s).", cfg.FaceFinder) //nolint:revive,staticcheck
	}
	if _, serr := os.Stat(cfg.FaceEmbedder); serr != nil {
		return nil, fmt.Errorf("The face recognition file is missing (%s).", cfg.FaceEmbedder) //nolint:revive,staticcheck
	}
	if !ort.IsInitialized() {
		return nil, errors.New("The detection runtime is not loaded.") //nolint:revive,staticcheck
	}
	opts, oerr := sessionOptions(cfg.Threads)
	if oerr != nil {
		return nil, fmt.Errorf("The detection runtime could not be set up for faces: %v.", oerr) //nolint:revive,staticcheck
	}
	defer opts.Destroy() //nolint:errcheck

	fs := &faceSessions{finderNames: faceFinderOutputs}
	defer func() {
		if err != nil {
			fs.close()
		}
	}()

	ins, outs, ierr := ort.GetInputOutputInfoWithOptions(cfg.FaceFinder, opts)
	if ierr != nil {
		return nil, fmt.Errorf("The face finder file could not be opened: %v.", ierr) //nolint:revive,staticcheck
	}
	if err = checkFinderInfo(tensorInfos(ins), tensorInfos(outs)); err != nil {
		return nil, err
	}
	fs.finder, err = ort.NewDynamicAdvancedSession(cfg.FaceFinder, []string{ins[0].Name}, fs.finderNames, opts)
	if err != nil {
		return nil, fmt.Errorf("The face finder file could not be opened: %v.", err) //nolint:revive,staticcheck
	}
	fs.finderIn, err = ort.NewEmptyTensor[float32](ort.NewShape(1, 3, faceFinderSize, faceFinderSize))
	if err != nil {
		return nil, fmt.Errorf("The detection runtime could not be set up for faces: %v.", err) //nolint:revive,staticcheck
	}

	ins, outs, ierr = ort.GetInputOutputInfoWithOptions(cfg.FaceEmbedder, opts)
	if ierr != nil {
		return nil, fmt.Errorf("The face recognition file could not be opened: %v.", ierr) //nolint:revive,staticcheck
	}
	if err = checkEmbedderInfo(tensorInfos(ins), tensorInfos(outs)); err != nil {
		return nil, err
	}
	fs.embedder, err = ort.NewDynamicAdvancedSession(cfg.FaceEmbedder, []string{ins[0].Name}, []string{outs[0].Name}, opts)
	if err != nil {
		return nil, fmt.Errorf("The face recognition file could not be opened: %v.", err) //nolint:revive,staticcheck
	}
	fs.embedderIn, err = ort.NewEmptyTensor[float32](ort.NewShape(1, 3, faceAlignedSize, faceAlignedSize))
	if err != nil {
		return nil, fmt.Errorf("The detection runtime could not be set up for faces: %v.", err) //nolint:revive,staticcheck
	}
	return fs, nil
}

// close frees the two models. The runtime itself belongs to the
// detector and is unloaded by it afterwards.
func (fs *faceSessions) close() {
	if fs == nil {
		return
	}
	for _, t := range []*ort.Tensor[float32]{fs.finderIn, fs.embedderIn} {
		if t != nil {
			_ = t.Destroy()
		}
	}
	for _, s := range []*ort.DynamicAdvancedSession{fs.finder, fs.embedder} {
		if s != nil {
			_ = s.Destroy()
		}
	}
	fs.finderIn, fs.embedderIn, fs.finder, fs.embedder = nil, nil, nil, nil
}

// runFloats runs a session on its one input and returns a copy of each
// output's numbers, in the order the session was opened with.
func runFloats(s *ort.DynamicAdvancedSession, in *ort.Tensor[float32], outputs int) ([][]float32, error) {
	vals := make([]ort.Value, outputs)
	if err := s.Run([]ort.Value{in}, vals); err != nil {
		return nil, err
	}
	defer func() {
		for _, v := range vals {
			if v != nil {
				_ = v.Destroy()
			}
		}
	}()
	out := make([][]float32, outputs)
	for i, v := range vals {
		t, ok := v.(*ort.Tensor[float32])
		if !ok {
			return nil, errors.New("an output is not a tensor of floats")
		}
		out[i] = append([]float32(nil), t.GetData()...)
	}
	return out, nil
}

// find implements faceModels.
func (fs *faceSessions) find(input []float32) (map[string][]float32, error) {
	if copy(fs.finderIn.GetData(), input) != 3*faceFinderSize*faceFinderSize {
		return nil, errors.New("The face finder was given a picture of the wrong size.") //nolint:revive,staticcheck
	}
	outs, err := runFloats(fs.finder, fs.finderIn, len(fs.finderNames))
	if err != nil {
		return nil, fmt.Errorf("The face finder failed on a picture: %v.", err) //nolint:revive,staticcheck
	}
	byName := make(map[string][]float32, len(outs))
	for i, name := range fs.finderNames {
		byName[name] = outs[i]
	}
	return byName, nil
}

// embed implements faceModels.
func (fs *faceSessions) embed(input []float32) ([]float32, error) {
	if copy(fs.embedderIn.GetData(), input) != 3*faceAlignedSize*faceAlignedSize {
		return nil, errors.New("The face model was given a picture of the wrong size.") //nolint:revive,staticcheck
	}
	outs, err := runFloats(fs.embedder, fs.embedderIn, 1)
	if err != nil {
		return nil, fmt.Errorf("The face model failed on a face: %v.", err) //nolint:revive,staticcheck
	}
	return outs[0], nil
}
