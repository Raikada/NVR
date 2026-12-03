package worker

import (
	"errors"
	"fmt"
	"reflect"
	"testing"
)

// fakeEntry is one entry of a fake decoder's memory. made says which
// step made it (-1: the empty start).
type fakeEntry struct {
	s    *fakeStepper
	slot int
	made int
	gone bool
}

func (e *fakeEntry) release() {
	if e.gone {
		e.s.doubleFree = true
	}
	e.gone = true
	e.s.live--
}

// fakeStepper plays a decoder: it says script[n] at step n and
// remembers what each step was given.
type fakeStepper struct {
	layers int
	script []int64
	vocab  int
	failAt int // the step that fails; 0: none

	steps      int
	tokens     []int64
	useCache   []bool
	seen       [][]int // per step, which step made each entry it was given
	live       int     // entries made and not released
	doubleFree bool
}

func (s *fakeStepper) entry(slot, made int) *fakeEntry {
	s.live++
	return &fakeEntry{s: s, slot: slot, made: made}
}

func (s *fakeStepper) empty() ([]cached, error) {
	out := make([]cached, 4*s.layers)
	for k := range out {
		out[k] = s.entry(k, -1)
	}
	return out, nil
}

func (s *fakeStepper) step(token int64, useCache bool, cache []cached) ([]float32, []cached, error) {
	n := s.steps
	s.steps++
	s.tokens = append(s.tokens, token)
	s.useCache = append(s.useCache, useCache)
	made := make([]int, len(cache))
	for k, c := range cache {
		e := c.(*fakeEntry)
		if e.gone {
			return nil, nil, fmt.Errorf("step %d was given entry %d after it was released", n, k)
		}
		made[k] = e.made
	}
	s.seen = append(s.seen, made)
	if s.failAt != 0 && n == s.failAt {
		return nil, nil, errors.New("the decoder broke")
	}
	out := make([]cached, len(cache))
	for k := range out {
		out[k] = s.entry(k, n)
	}
	logits := make([]float32, s.vocab)
	say := int64(tokenEnd)
	if n < len(s.script) {
		say = s.script[n]
	}
	logits[say] = 5
	return logits, out, nil
}

func TestGreedyStopsOnTheEndToken(t *testing.T) {
	s := &fakeStepper{layers: 2, script: []int64{7, 8, 9, tokenEnd, 4}, vocab: 12}
	ids, err := greedy(s, 100, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(ids, []int64{7, 8, 9}) {
		t.Fatalf("heard %v", ids)
	}
	if s.steps != 4 {
		t.Errorf("%d steps, want 4", s.steps)
	}
	// Each step is given the token before it, starting with the start
	// mark; neither mark is in the result.
	if !reflect.DeepEqual(s.tokens, []int64{tokenStart, 7, 8, 9}) {
		t.Errorf("the steps were given %v", s.tokens)
	}
	if !reflect.DeepEqual(s.useCache, []bool{false, true, true, true}) {
		t.Errorf("use cache was %v", s.useCache)
	}
	if s.live != 0 || s.doubleFree {
		t.Errorf("%d entries left, released twice: %v", s.live, s.doubleFree)
	}
}

func TestGreedyStopsAtTheTokenLimit(t *testing.T) {
	s := &fakeStepper{layers: 1, script: []int64{5, 5, 5, 5, 5, 5, 5, 5}, vocab: 8}
	ids, err := greedy(s, 3, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(ids, []int64{5, 5, 5}) || s.steps != 3 {
		t.Fatalf("heard %v in %d steps", ids, s.steps)
	}
	if s.live != 0 || s.doubleFree {
		t.Errorf("%d entries left, released twice: %v", s.live, s.doubleFree)
	}
}

// After the first step every entry is what that step returned. After
// later steps only the decoder's own two of each layer change; the two
// about the sound stay what the first step made.
func TestGreedyCacheReplacement(t *testing.T) {
	s := &fakeStepper{layers: 2, script: []int64{4, 5, 6, tokenEnd}, vocab: 8}
	if _, err := greedy(s, 100, nil); err != nil {
		t.Fatal(err)
	}
	want := [][]int{
		{-1, -1, -1, -1, -1, -1, -1, -1},
		{0, 0, 0, 0, 0, 0, 0, 0},
		{1, 1, 0, 0, 1, 1, 0, 0},
		{2, 2, 0, 0, 2, 2, 0, 0},
	}
	if !reflect.DeepEqual(s.seen, want) {
		t.Fatalf("the steps were given entries made by\n%v, want\n%v", s.seen, want)
	}
	if s.live != 0 || s.doubleFree {
		t.Errorf("%d entries left, released twice: %v", s.live, s.doubleFree)
	}
}

func TestGreedyErrorsAndStopping(t *testing.T) {
	s := &fakeStepper{layers: 1, script: []int64{4, 5, 6, 7}, vocab: 8, failAt: 2}
	if _, err := greedy(s, 100, nil); err == nil || err.Error() != "the decoder broke" {
		t.Fatalf("a failing step: %v", err)
	}
	if s.live != 0 || s.doubleFree {
		t.Errorf("after an error %d entries are left, released twice: %v", s.live, s.doubleFree)
	}

	s = &fakeStepper{layers: 1, script: []int64{4, 5, 6, 7}, vocab: 8}
	asked := 0
	_, err := greedy(s, 100, func() bool { asked++; return asked > 2 })
	if !errors.Is(err, errStopped) || s.steps != 2 {
		t.Fatalf("stopped: %v after %d steps", err, s.steps)
	}
	if s.live != 0 || s.doubleFree {
		t.Errorf("after stopping %d entries are left, released twice: %v", s.live, s.doubleFree)
	}
}

func TestTokenLimit(t *testing.T) {
	for samples, want := range map[int]int{
		0: 1, 1: 1, sampleRate: 15, sampleRate + 1: 16, 2 * sampleRate: 30, sampleRate / 2: 8, 20 * sampleRate: 300,
	} {
		if got := tokenLimit(samples); got != want {
			t.Errorf("tokenLimit(%d) = %d, want %d", samples, got, want)
		}
	}
}
