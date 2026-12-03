package worker

// vadInfer runs the voice-activity model once: input is vadContext +
// vadWindow samples, state its memory. It returns the probability that
// the window holds speech and the new memory. Both slices are only
// read during the call, and the returned memory is copied by the
// caller.
type vadInfer func(input, state []float32) (probability float32, newState []float32, err error)

// vad cuts sound into windows and asks the model about each. It keeps
// what the model needs between windows: the tail of the last window
// and the model's memory.
type vad struct {
	infer vadInfer
	// input is the context followed by the window.
	input [vadContext + vadWindow]float32
	state [vadStateSize]float32
	// filled is how many samples of the next window are in input.
	filled int
}

func newVAD(infer vadInfer) *vad {
	return &vad{infer: infer}
}

// reset forgets everything: the half-filled window, the context and the
// model's memory.
func (v *vad) reset() {
	v.input = [vadContext + vadWindow]float32{}
	v.state = [vadStateSize]float32{}
	v.filled = 0
}

// feed takes samples and calls onWindow for every window that became
// full, with the window's samples (valid during the call) and its
// probability of speech.
func (v *vad) feed(samples []float32, onWindow func(window []float32, probability float32)) error {
	for len(samples) > 0 {
		n := copy(v.input[vadContext+v.filled:], samples)
		samples = samples[n:]
		v.filled += n
		if v.filled < vadWindow {
			break
		}
		p, state, err := v.infer(v.input[:], v.state[:])
		if err != nil {
			return err
		}
		copy(v.state[:], state)
		onWindow(v.input[vadContext:], p)
		// The window's tail is the next window's context.
		copy(v.input[:vadContext], v.input[vadWindow:])
		v.filled = 0
	}
	return nil
}
