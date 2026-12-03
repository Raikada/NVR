package worker

import (
	"errors"
	"fmt"
	"os"

	ort "github.com/yalue/onnxruntime_go"

	"github.com/bluenviron/mediamtx/internal/listen/proto"
)

// models is the three model files open in ONNX Runtime: the
// voice-activity model, and the speech model's encoder and decoder.
// The voice-activity model is used by one goroutine and the speech
// model by another.
type models struct {
	tokens [][]byte

	vad       *ort.DynamicAdvancedSession
	vadInput  *ort.Tensor[float32]
	vadState  *ort.Tensor[float32]
	vadRate   ort.Value
	encoder   *ort.DynamicAdvancedSession
	encLayout encoderLayout
	decoder   *ort.DynamicAdvancedSession
	decLayout decoderLayout
	decInputs int
}

func tensorInfos(list []ort.InputOutputInfo) []tensorInfo {
	out := make([]tensorInfo, len(list))
	for i, io := range list {
		kind := kindOther
		if io.OrtValueType == ort.ONNXTypeTensor {
			switch io.DataType {
			case ort.TensorElementDataTypeFloat:
				kind = kindFloat
			case ort.TensorElementDataTypeInt64:
				kind = kindInt64
			case ort.TensorElementDataTypeBool:
				kind = kindBool
			}
		}
		out[i] = tensorInfo{name: io.Name, kind: kind, dims: []int64(io.Dimensions)}
	}
	return out
}

func names(list []ort.InputOutputInfo, which []int) []string {
	out := make([]string, len(which))
	for i, k := range which {
		out[i] = list[k].Name
	}
	return out
}

// sessionOptions are the options every model is opened with. The
// caller destroys them.
func sessionOptions() (*ort.SessionOptions, error) {
	opts, err := ort.NewSessionOptions()
	if err != nil {
		return nil, err
	}
	if err = opts.SetIntraOpNumThreads(threads); err == nil {
		err = opts.SetInterOpNumThreads(1)
	}
	if err == nil {
		// Between utterances the runtime's threads sleep instead of
		// spinning.
		err = opts.AddSessionConfigEntry("session.intra_op.allow_spinning", "0")
	}
	if err != nil {
		_ = opts.Destroy()
		return nil, err
	}
	return opts, nil
}

// openModels loads ONNX Runtime and the three model files, checking
// each against what the worker expects before it is used. Every error
// is a sentence a person can read.
func openModels(cfg proto.Config) (_ *models, err error) {
	for _, f := range []struct{ path, what string }{
		{cfg.RuntimeLib, "The detection engine (ONNX Runtime), which the speech model runs on,"},
		{cfg.VAD, "The voice-activity file"},
		{cfg.Encoder, "The speech model's encoder"},
		{cfg.Decoder, "The speech model's decoder"},
		{cfg.Tokens, "The speech model's token list"},
	} {
		if _, serr := os.Stat(f.path); f.path == "" || serr != nil {
			return nil, fmt.Errorf("%s is missing.", f.what) //nolint:revive,staticcheck
		}
	}
	raw, rerr := os.ReadFile(cfg.Tokens)
	if rerr != nil {
		return nil, errors.New("The speech model's token list could not be read.") //nolint:revive,staticcheck
	}
	m := &models{}
	if m.tokens, err = parseTokens(raw); err != nil {
		return nil, err
	}

	if ort.IsInitialized() {
		return nil, errors.New("The speech worker's engine is already in use in this process.") //nolint:revive,staticcheck
	}
	ort.SetSharedLibraryPath(cfg.RuntimeLib)
	if ierr := ort.InitializeEnvironment(ort.WithLogLevelError()); ierr != nil {
		return nil, fmt.Errorf("The engine the speech model runs on could not be loaded: %v.", ierr) //nolint:revive,staticcheck
	}
	defer func() {
		if err != nil {
			m.close()
		}
	}()
	// Nothing leaves this process.
	_ = ort.DisableTelemetry()

	opts, oerr := sessionOptions()
	if oerr != nil {
		return nil, fmt.Errorf("The engine the speech model runs on could not be set up: %v.", oerr) //nolint:revive,staticcheck
	}
	defer opts.Destroy() //nolint:errcheck

	// The voice-activity model.
	ins, outs, ierr := ort.GetInputOutputInfoWithOptions(cfg.VAD, opts)
	if ierr != nil {
		return nil, fmt.Errorf("The voice-activity file could not be opened: %v.", ierr) //nolint:revive,staticcheck
	}
	vl, err := checkVAD(tensorInfos(ins), tensorInfos(outs))
	if err != nil {
		return nil, err
	}
	m.vad, err = ort.NewDynamicAdvancedSession(cfg.VAD,
		[]string{vadInputName, vadStateName, vadRateName}, []string{vadOutputName, vadStateOutName}, opts)
	if err != nil {
		return nil, fmt.Errorf("The voice-activity file could not be opened: %v.", err) //nolint:revive,staticcheck
	}
	if m.vadInput, err = ort.NewEmptyTensor[float32](ort.NewShape(1, vadContext+vadWindow)); err == nil {
		m.vadState, err = ort.NewEmptyTensor[float32](ort.NewShape(2, 1, 128))
	}
	if err == nil {
		if vl.rateScalar {
			m.vadRate, err = ort.NewScalar[int64](sampleRate)
		} else {
			m.vadRate, err = ort.NewTensor(ort.NewShape(1), []int64{sampleRate})
		}
	}
	if err != nil {
		return nil, fmt.Errorf("The engine the speech model runs on could not be set up: %v.", err) //nolint:revive,staticcheck
	}

	// The speech model's encoder.
	ins, outs, ierr = ort.GetInputOutputInfoWithOptions(cfg.Encoder, opts)
	if ierr != nil {
		return nil, fmt.Errorf("The speech model's encoder could not be opened: %v.", ierr) //nolint:revive,staticcheck
	}
	if m.encLayout, err = checkEncoder(tensorInfos(ins), tensorInfos(outs)); err != nil {
		return nil, err
	}
	encIn := []int{0}
	if m.encLayout.mask {
		encIn = []int{0, 1}
	}
	m.encoder, err = ort.NewDynamicAdvancedSession(cfg.Encoder, names(ins, encIn), names(outs, []int{0}), opts)
	if err != nil {
		return nil, fmt.Errorf("The speech model's encoder could not be opened: %v.", err) //nolint:revive,staticcheck
	}

	// The speech model's decoder.
	ins, outs, ierr = ort.GetInputOutputInfoWithOptions(cfg.Decoder, opts)
	if ierr != nil {
		return nil, fmt.Errorf("The speech model's decoder could not be opened: %v.", ierr) //nolint:revive,staticcheck
	}
	if m.decLayout, err = checkDecoder(tensorInfos(ins), tensorInfos(outs), len(m.tokens)); err != nil {
		return nil, err
	}
	m.decInputs = len(ins)
	all := make([]int, len(ins))
	for i := range all {
		all[i] = i
	}
	m.decoder, err = ort.NewDynamicAdvancedSession(cfg.Decoder, names(ins, all),
		names(outs, append([]int{m.decLayout.logits}, m.decLayout.cacheOut...)), opts)
	if err != nil {
		return nil, fmt.Errorf("The speech model's decoder could not be opened: %v.", err) //nolint:revive,staticcheck
	}
	return m, nil
}

// close frees the models and unloads the runtime.
func (m *models) close() {
	for _, v := range []ort.Value{m.vadRate} {
		if v != nil {
			_ = v.Destroy()
		}
	}
	for _, t := range []*ort.Tensor[float32]{m.vadInput, m.vadState} {
		if t != nil {
			_ = t.Destroy()
		}
	}
	for _, s := range []*ort.DynamicAdvancedSession{m.vad, m.encoder, m.decoder} {
		if s != nil {
			_ = s.Destroy()
		}
	}
	*m = models{}
	_ = ort.DestroyEnvironment()
}

func destroyAll(vals []ort.Value) {
	for _, v := range vals {
		if v != nil {
			_ = v.Destroy()
		}
	}
}

// inferVAD is the vadInfer of the open voice-activity model.
func (m *models) inferVAD(input, state []float32) (float32, []float32, error) {
	if copy(m.vadInput.GetData(), input) != vadContext+vadWindow || copy(m.vadState.GetData(), state) != vadStateSize {
		return 0, nil, errors.New("the voice-activity model was given the wrong amount of sound")
	}
	outs := make([]ort.Value, 2)
	if err := m.vad.Run([]ort.Value{m.vadInput, m.vadState, m.vadRate}, outs); err != nil {
		destroyAll(outs)
		return 0, nil, err
	}
	defer destroyAll(outs)
	prob, ok1 := outs[0].(*ort.Tensor[float32])
	next, ok2 := outs[1].(*ort.Tensor[float32])
	if !ok1 || !ok2 || len(prob.GetData()) < 1 || len(next.GetData()) != vadStateSize {
		return 0, nil, errors.New("the voice-activity model answered in a shape the worker does not read")
	}
	// The caller copies the memory before the tensors are freed.
	return prob.GetData()[0], append([]float32(nil), next.GetData()...), nil
}

// transcribe writes down what is said in samples (16 kHz, one channel).
// stop is asked between the decoder's steps; when it says yes the
// result is errStopped.
func (m *models) transcribe(samples []float32, stop func() bool) (string, error) {
	limit := tokenLimit(len(samples))
	if len(samples) < minEncoderSamples {
		padded := make([]float32, minEncoderSamples)
		copy(padded, samples)
		samples = padded
	}
	n := int64(len(samples))

	sound, err := ort.NewTensor(ort.NewShape(1, n), samples)
	if err != nil {
		return "", err
	}
	defer sound.Destroy() //nolint:errcheck
	ins := []ort.Value{sound}
	if m.encLayout.mask {
		mask, err := ort.NewTensor(ort.NewShape(1, n), ones(n))
		if err != nil {
			return "", err
		}
		defer mask.Destroy() //nolint:errcheck
		ins = append(ins, mask)
	}
	outs := make([]ort.Value, 1)
	if err := m.encoder.Run(ins, outs); err != nil {
		destroyAll(outs)
		return "", fmt.Errorf("the encoder: %w", err)
	}
	defer destroyAll(outs)
	encoded, ok := outs[0].(*ort.Tensor[float32])
	if !ok || len(encoded.GetShape()) != 3 {
		return "", errors.New("the encoder answered in a shape the worker does not read")
	}
	if stop != nil && stop() {
		return "", errStopped
	}

	s := &ortStepper{m: m, encoded: encoded}
	defer s.close()
	if err := s.open(encoded.GetShape()[1]); err != nil {
		return "", err
	}
	ids, err := greedy(s, limit, stop)
	if err != nil {
		return "", err
	}
	return detokenise(m.tokens, ids), nil
}

func ones(n int64) []int64 {
	out := make([]int64, n)
	for i := range out {
		out[i] = 1
	}
	return out
}

// ortCached is one entry of the decoder's memory, held by the runtime.
type ortCached struct{ v ort.Value }

func (c ortCached) release() { _ = c.v.Destroy() }

// ortStepper is the stepper of the open decoder for one utterance.
type ortStepper struct {
	m       *models
	encoded *ort.Tensor[float32]
	token   *ort.Tensor[int64]
	flag    *ort.Tensor[bool]
	mask    *ort.Tensor[int64]
}

// open makes the small inputs that are reused by every step. frames is
// how many stretches of sound the encoder returned.
func (s *ortStepper) open(frames int64) (err error) {
	if s.token, err = ort.NewEmptyTensor[int64](ort.NewShape(1, 1)); err != nil {
		return err
	}
	if s.flag, err = ort.NewEmptyTensor[bool](ort.NewShape(1)); err != nil {
		return err
	}
	if s.m.decLayout.mask >= 0 {
		s.mask, err = ort.NewTensor(ort.NewShape(1, frames), ones(frames))
	}
	return err
}

func (s *ortStepper) close() {
	if s.token != nil {
		_ = s.token.Destroy()
	}
	if s.flag != nil {
		_ = s.flag.Destroy()
	}
	if s.mask != nil {
		_ = s.mask.Destroy()
	}
}

// empty implements stepper: every entry starts as no numbers at all,
// in the shape [1, heads, 0, head size].
func (s *ortStepper) empty() ([]cached, error) {
	l := s.m.decLayout
	out := make([]cached, 0, len(l.cache))
	for k := range l.cache {
		t, err := ort.NewEmptyTensor[float32](ort.NewShape(1, l.heads[k], 0, l.headSize[k]))
		if err != nil {
			for _, c := range out {
				c.release()
			}
			return nil, err
		}
		out = append(out, ortCached{t})
	}
	return out, nil
}

// step implements stepper.
func (s *ortStepper) step(token int64, useCache bool, cache []cached) ([]float32, []cached, error) {
	l := s.m.decLayout
	if len(cache) != len(l.cache) {
		return nil, nil, errors.New("the decoder was given a memory of the wrong size")
	}
	s.token.GetData()[0] = token
	s.flag.GetData()[0] = useCache

	ins := make([]ort.Value, s.m.decInputs)
	ins[l.useCache] = s.flag
	ins[l.encoded] = s.encoded
	ins[l.token] = s.token
	if l.mask >= 0 {
		ins[l.mask] = s.mask
	}
	for k, i := range l.cache {
		ins[i] = cache[k].(ortCached).v
	}
	outs := make([]ort.Value, 1+len(l.cacheOut))
	if err := s.m.decoder.Run(ins, outs); err != nil {
		destroyAll(outs)
		return nil, nil, fmt.Errorf("the decoder: %w", err)
	}
	scores, ok := outs[0].(*ort.Tensor[float32])
	if !ok || len(scores.GetShape()) != 3 || scores.GetShape()[2] <= 0 ||
		int64(len(scores.GetData())) < scores.GetShape()[2] {
		destroyAll(outs)
		return nil, nil, errors.New("the decoder answered in a shape the worker does not read")
	}
	// The scores of the last position: one number per token.
	v := int(scores.GetShape()[2])
	data := scores.GetData()
	logits := append([]float32(nil), data[len(data)-v:]...)
	_ = scores.Destroy()

	out := make([]cached, len(l.cacheOut))
	for k := range out {
		out[k] = ortCached{outs[1+k]}
	}
	return logits, out, nil
}
