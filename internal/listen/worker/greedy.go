package worker

import (
	"errors"
)

// cached is one entry of the decoder's memory between steps.
type cached interface {
	// release frees it. It is called exactly once.
	release()
}

// stepper runs the speech model's decoder one token at a time.
type stepper interface {
	// empty returns the memory the first step starts from: 4 entries
	// per layer (decoder key, decoder value, encoder key, encoder
	// value).
	empty() ([]cached, error)
	// step runs the decoder on the last token. useCache is false on
	// the first step only. It returns the score of every token and the
	// new memory, in the order of the old. It does not release what it
	// was given.
	step(token int64, useCache bool, cache []cached) (logits []float32, out []cached, err error)
}

// errStopped is returned by greedy when it was told to stop.
var errStopped = errors.New("the transcription was abandoned")

// greedy writes down what the decoder hears, always taking the most
// likely next token, until the decoder says it has finished or limit
// tokens are written. The start and end marks are not in the result.
// stop is asked before every step; nil never stops.
//
// After the first step the whole memory is replaced by what the step
// returned. After later steps only the decoder's own entries (the
// first two of every four) are: the entries about the sound do not
// change, and what the model returns for them then is empty.
func greedy(s stepper, limit int, stop func() bool) (ids []int64, err error) {
	cache, err := s.empty()
	if err != nil {
		return nil, err
	}
	defer func() {
		for _, c := range cache {
			c.release()
		}
	}()

	token := int64(tokenStart)
	for n := 0; n < limit; n++ {
		if stop != nil && stop() {
			return nil, errStopped
		}
		logits, out, err := s.step(token, n > 0, cache)
		if err != nil {
			return nil, err
		}
		if len(out) != len(cache) {
			for _, c := range out {
				c.release()
			}
			return nil, errors.New("the decoder returned a memory of another size than it was given")
		}
		for k := range cache {
			if n == 0 || k%4 < 2 {
				cache[k].release()
				cache[k] = out[k]
			} else {
				out[k].release()
			}
		}
		if len(logits) == 0 {
			return nil, errors.New("the decoder returned no scores")
		}
		token = argmax(logits)
		if token == tokenEnd {
			break
		}
		ids = append(ids, token)
	}
	return ids, nil
}

// argmax is the position of the largest value.
func argmax(v []float32) int64 {
	best := 0
	for i, x := range v {
		if x > v[best] {
			best = i
		}
	}
	return int64(best)
}
