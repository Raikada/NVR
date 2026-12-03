package worker

import (
	"errors"
	"testing"
)

// The 64 samples before a window are put in front of it, and the
// model's memory is fed back, across calls of any size.
func TestVADCarriesContextAndState(t *testing.T) {
	type call struct {
		input []float32
		state []float32
	}
	var calls []call
	infer := func(input, state []float32) (float32, []float32, error) {
		calls = append(calls, call{append([]float32(nil), input...), append([]float32(nil), state...)})
		next := make([]float32, vadStateSize)
		for i := range next {
			next[i] = float32(len(calls))
		}
		return float32(len(calls)) / 10, next, nil
	}
	v := newVAD(infer)

	// Sample i has the value i+1, so every sample can be recognised.
	total := 3*vadWindow + 100
	samples := make([]float32, total)
	for i := range samples {
		samples[i] = float32(i + 1)
	}
	var probs []float32
	var windows [][]float32
	onWindow := func(w []float32, p float32) {
		windows = append(windows, append([]float32(nil), w...))
		probs = append(probs, p)
	}
	// Fed in uneven pieces.
	for _, n := range []int{1, 300, 211, 700, 424} {
		if err := v.feed(samples[:n], onWindow); err != nil {
			t.Fatal(err)
		}
		samples = samples[n:]
	}
	if len(samples) != 0 {
		t.Fatalf("the pieces do not add up: %d left", len(samples))
	}

	if len(calls) != 3 || len(windows) != 3 {
		t.Fatalf("%d runs of the model and %d windows, want 3 and 3", len(calls), len(windows))
	}
	for n, c := range calls {
		if len(c.input) != vadContext+vadWindow || len(c.state) != vadStateSize {
			t.Fatalf("run %d was given %d samples and a memory of %d", n, len(c.input), len(c.state))
		}
		for i, got := range c.input {
			// Position i of run n is sample n*512 - 64 + i; before the
			// first sample there is silence.
			want := float32(0)
			if idx := n*vadWindow - vadContext + i; idx >= 0 {
				want = float32(idx + 1)
			}
			if got != want {
				t.Fatalf("run %d, position %d: %v, want %v", n, i, got, want)
			}
		}
		for i, got := range c.state {
			if got != float32(n) {
				t.Fatalf("run %d, memory %d: %v, want what run %d returned", n, i, got, n-1)
			}
		}
		if windows[n][0] != float32(n*vadWindow+1) || len(windows[n]) != vadWindow {
			t.Errorf("window %d starts with %v and has %d samples", n, windows[n][0], len(windows[n]))
		}
		if probs[n] != float32(n+1)/10 {
			t.Errorf("window %d: probability %v", n, probs[n])
		}
	}

	// Reset: silence in front again, an empty memory, and the 100
	// samples that were waiting are gone.
	v.reset()
	calls = nil
	if err := v.feed(make([]float32, vadWindow-1), onWindow); err != nil || len(calls) != 0 {
		t.Fatalf("a window one sample short ran the model %d times (%v)", len(calls), err)
	}
	if err := v.feed([]float32{9}, onWindow); err != nil || len(calls) != 1 {
		t.Fatalf("the last sample of a window ran the model %d times (%v)", len(calls), err)
	}
	for i, got := range calls[0].input[:vadContext+vadWindow-1] {
		if got != 0 {
			t.Fatalf("after a reset position %d is %v", i, got)
		}
	}
	for _, got := range calls[0].state {
		if got != 0 {
			t.Fatalf("after a reset the memory holds %v", got)
		}
	}
}

func TestVADPassesOnAFailure(t *testing.T) {
	boom := errors.New("the model broke")
	v := newVAD(func(_, _ []float32) (float32, []float32, error) { return 0, nil, boom })
	called := false
	err := v.feed(make([]float32, 2*vadWindow), func([]float32, float32) { called = true })
	if !errors.Is(err, boom) || called {
		t.Fatalf("err %v, window delivered %v", err, called)
	}
}
