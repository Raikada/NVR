package worker

import (
	"errors"
	"fmt"
	"os"
	"time"

	ort "github.com/yalue/onnxruntime_go"

	"github.com/bluenviron/mediamtx/internal/detect/proto"
)

// detector is an open model in ONNX Runtime. It is used by one
// goroutine at a time.
type detector struct {
	session *ort.DynamicAdvancedSession
	input   *ort.Tensor[float32]
	// outputs is how many of the model's outputs are asked for.
	outputs int
	labels  []string
	inW     int
	inH     int
	layout  layout
}

// openDetector loads ONNX Runtime from cfg.RuntimeLib and opens the
// model. Every error is a sentence a person can read: it is shown on
// the Local detection card.
func openDetector(cfg proto.Config) (_ *detector, err error) {
	if _, serr := os.Stat(cfg.RuntimeLib); serr != nil {
		return nil, fmt.Errorf("The detection runtime is missing (%s).", cfg.RuntimeLib) //nolint:revive,staticcheck
	}
	if _, serr := os.Stat(cfg.Model); serr != nil {
		return nil, fmt.Errorf("The detection model is missing (%s).", cfg.Model) //nolint:revive,staticcheck
	}
	if len(cfg.Labels) == 0 {
		return nil, errors.New("The detection model has no list of what it finds.") //nolint:revive,staticcheck
	}

	if ort.IsInitialized() {
		return nil, errors.New("The detection runtime is already in use in this process.") //nolint:revive,staticcheck
	}
	ort.SetSharedLibraryPath(cfg.RuntimeLib)
	if ierr := ort.InitializeEnvironment(ort.WithLogLevelError()); ierr != nil {
		return nil, fmt.Errorf("The detection runtime could not be loaded: %v.", ierr) //nolint:revive,staticcheck
	}
	defer func() {
		if err != nil {
			_ = ort.DestroyEnvironment()
		}
	}()
	// Nothing leaves this process.
	_ = ort.DisableTelemetry()

	opts, oerr := sessionOptions(cfg.Threads)
	if oerr != nil {
		return nil, fmt.Errorf("The detection runtime could not be set up: %v.", oerr) //nolint:revive,staticcheck
	}
	defer opts.Destroy() //nolint:errcheck

	ins, outs, ierr := ort.GetInputOutputInfoWithOptions(cfg.Model, opts)
	if ierr != nil {
		return nil, fmt.Errorf("The detection model could not be opened: %v.", ierr) //nolint:revive,staticcheck
	}
	if len(ins) == 0 || len(outs) == 0 {
		return nil, errors.New("The detection model has no input or no output.") //nolint:revive,staticcheck
	}
	in := ins[0]

	d := &detector{labels: cfg.Labels}
	// Input: float32 [1,3,H,W]. H and W come from the model when it
	// fixes them, otherwise from the configuration.
	dims := []int64(in.Dimensions)
	if in.OrtValueType != ort.ONNXTypeTensor || in.DataType != ort.TensorElementDataTypeFloat ||
		len(dims) != 4 || dims[0] > 1 || dims[1] != 3 {
		return nil, fmt.Errorf("This model's input (%v) is not a picture the recorder can give it.", dims) //nolint:revive,staticcheck
	}
	d.inH, d.inW = int(dims[2]), int(dims[3])
	if d.inH <= 0 {
		d.inH = cfg.InputSize
	}
	if d.inW <= 0 {
		d.inW = cfg.InputSize
	}
	if d.inW < 32 || d.inH < 32 || d.inW > 4096 || d.inH > 4096 {
		return nil, fmt.Errorf("This model's input size (%dx%d) is not one the recorder can use.", d.inW, d.inH) //nolint:revive,staticcheck
	}

	// Outputs that are not tensors of floats are not read; their
	// places are kept so the layout's numbers still name them.
	shapes := make([][]int64, len(outs))
	for i, o := range outs {
		if o.OrtValueType == ort.ONNXTypeTensor && o.DataType == ort.TensorElementDataTypeFloat {
			shapes[i] = []int64(o.Dimensions)
		}
	}
	if shapes[0] == nil {
		return nil, fmt.Errorf("This model's output (%v) is not a layout the recorder reads.", []int64(outs[0].Dimensions)) //nolint:revive,staticcheck
	}
	d.layout, err = layoutOfOutputs(shapes, len(cfg.Labels))
	if err != nil {
		return nil, err
	}
	var names []string
	for _, i := range d.layout.outputs() {
		names = append(names, outs[i].Name)
	}
	d.outputs = len(names)

	d.session, err = ort.NewDynamicAdvancedSession(cfg.Model, []string{in.Name}, names, opts)
	if err != nil {
		return nil, fmt.Errorf("The detection model could not be opened: %v.", err) //nolint:revive,staticcheck
	}
	d.input, err = ort.NewEmptyTensor[float32](ort.NewShape(1, 3, int64(d.inH), int64(d.inW)))
	if err != nil {
		_ = d.session.Destroy()
		return nil, fmt.Errorf("The detection runtime could not be set up: %v.", err) //nolint:revive,staticcheck
	}
	return d, nil
}

// sessionOptions are the options every model of the worker is opened
// with. The caller destroys them.
func sessionOptions(threads int) (*ort.SessionOptions, error) {
	if threads < 1 {
		threads = 1
	}
	opts, err := ort.NewSessionOptions()
	if err != nil {
		return nil, err
	}
	if err = opts.SetIntraOpNumThreads(threads); err == nil {
		err = opts.SetInterOpNumThreads(1)
	}
	if err == nil {
		// Between pictures the runtime's threads sleep instead of
		// spinning, so an idle worker costs the recorder nothing.
		err = opts.AddSessionConfigEntry("session.intra_op.allow_spinning", "0")
	}
	if err != nil {
		_ = opts.Destroy()
		return nil, err
	}
	return opts, nil
}

// close frees the model and unloads the runtime.
func (d *detector) close() {
	if d.input != nil {
		_ = d.input.Destroy()
	}
	if d.session != nil {
		_ = d.session.Destroy()
	}
	_ = ort.DestroyEnvironment()
}

// run examines one scaled picture (packed RGB of lb.w x lb.h) and
// returns what the model found and how long the model took.
func (d *detector) run(rgb []byte, stride int, lb letterbox) ([]proto.Detection, time.Duration, error) {
	lb.fill(d.input.GetData(), rgb, stride)

	outputs := make([]ort.Value, d.outputs)
	start := time.Now()
	if err := d.session.Run([]ort.Value{d.input}, outputs); err != nil {
		return nil, 0, fmt.Errorf("running the model: %w", err)
	}
	took := time.Since(start)
	defer func() {
		for _, o := range outputs {
			if o != nil {
				_ = o.Destroy()
			}
		}
	}()

	ts := make([]*ort.Tensor[float32], len(outputs))
	for i, o := range outputs {
		t, ok := o.(*ort.Tensor[float32])
		if !ok {
			return nil, took, errors.New("the model's output is not a tensor of floats")
		}
		ts[i] = t
	}
	if d.layout.name == layoutScoresBoxes {
		dets, err := decodeScoresBoxes(ts[0].GetData(), []int64(ts[0].GetShape()),
			ts[1].GetData(), []int64(ts[1].GetShape()), d.labels, lb)
		return dets, took, err
	}
	dets, err := decode(d.layout, ts[0].GetData(), []int64(ts[0].GetShape()), d.labels, lb)
	return dets, took, err
}
