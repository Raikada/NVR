package worker

import (
	"fmt"
	"sort"
	"strings"
)

// What a sentence about a wrong file starts with.
const (
	notTheVAD     = "The voice-activity file is not the model this recorder expects: "
	notTheEncoder = "The speech model's encoder is not the model this recorder expects: "
	notTheDecoder = "The speech model's decoder is not the model this recorder expects: "
)

// elemKind is what a model's input or output is made of.
type elemKind int

const (
	kindOther elemKind = iota // anything the worker does not use
	kindFloat                 // a tensor of float32
	kindInt64                 // a tensor of int64
	kindBool                  // a tensor of true-or-false
)

func (k elemKind) String() string {
	switch k {
	case kindFloat:
		return "32-bit floats"
	case kindInt64:
		return "64-bit whole numbers"
	case kindBool:
		return "true-or-false values"
	}
	return "something else"
}

// tensorInfo is what a model file says about one input or output.
type tensorInfo struct {
	name string
	kind elemKind
	// dims are its dimensions; one that the file leaves open is 0 or
	// less.
	dims []int64
}

func (t tensorInfo) is(kind elemKind, rank int) bool {
	return t.kind == kind && len(t.dims) == rank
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

func byName(list []tensorInfo, name string) (tensorInfo, bool) {
	for _, t := range list {
		if t.name == name {
			return t, true
		}
	}
	return tensorInfo{}, false
}

// openOr reports whether a dimension is left open or equals want.
func openOr(d, want int64) bool { return d <= 0 || d == want }

// The names Silero VAD v5 gives its inputs and outputs.
const (
	vadInputName    = "input"
	vadStateName    = "state"
	vadRateName     = "sr"
	vadOutputName   = "output"
	vadStateOutName = "stateN"
)

// vadLayout is how the voice-activity file is run.
type vadLayout struct {
	// rateScalar: the sample rate is given as a single number without
	// dimensions; otherwise as a list of one.
	rateScalar bool
}

// checkVAD checks that a file is Silero VAD v5: its three inputs and
// two outputs by name, what they are made of, and the shape of its
// memory.
func checkVAD(ins, outs []tensorInfo) (vadLayout, error) {
	var l vadLayout
	wantIn := []struct {
		name string
		kind elemKind
	}{{vadInputName, kindFloat}, {vadStateName, kindFloat}, {vadRateName, kindInt64}}
	for _, w := range wantIn {
		in, ok := byName(ins, w.name)
		if !ok {
			return l, fmt.Errorf("%sit has no input called %q (it has: %s).", notTheVAD, w.name, namesOf(ins)) //nolint:revive,staticcheck
		}
		if in.kind != w.kind {
			return l, fmt.Errorf("%sits input %q is made of %s, not %s.", notTheVAD, w.name, in.kind, w.kind) //nolint:revive,staticcheck
		}
	}
	for _, name := range []string{vadOutputName, vadStateOutName} {
		out, ok := byName(outs, name)
		if !ok {
			return l, fmt.Errorf("%sit has no output called %q (it has: %s).", notTheVAD, name, namesOf(outs)) //nolint:revive,staticcheck
		}
		if out.kind != kindFloat {
			return l, fmt.Errorf("%sits output %q is made of %s, not %s.", notTheVAD, name, out.kind, kindFloat) //nolint:revive,staticcheck
		}
	}

	in, _ := byName(ins, vadInputName)
	if len(in.dims) != 2 || !openOr(in.dims[0], 1) || !openOr(in.dims[1], vadContext+vadWindow) {
		return l, fmt.Errorf("%sits input %q is %v, not [1 %d].", notTheVAD, vadInputName, in.dims, vadContext+vadWindow) //nolint:revive,staticcheck
	}
	// Only the memory going in is checked for shape. The memory coming
	// out is computed by the file, and published files often leave its
	// shape open or undeclared; a file that hands back memory of the
	// wrong size fails plainly when it is first run.
	state, _ := byName(ins, vadStateName)
	if d := state.dims; len(d) != 3 || d[0] != 2 || !openOr(d[1], 1) || d[2] != 128 {
		return l, fmt.Errorf("%sits input %q is %v, not [2 1 128].", notTheVAD, vadStateName, d) //nolint:revive,staticcheck
	}
	rate, _ := byName(ins, vadRateName)
	switch {
	case len(rate.dims) == 0:
		l.rateScalar = true
	case len(rate.dims) == 1 && openOr(rate.dims[0], 1):
	default:
		return l, fmt.Errorf("%sits input %q is %v, not a single number.", notTheVAD, vadRateName, rate.dims) //nolint:revive,staticcheck
	}
	return l, nil
}

// encoderLayout is how the speech model's encoder is run.
type encoderLayout struct {
	// mask: the file takes a second input saying which samples count;
	// it is given ones.
	mask bool
}

// checkEncoder checks that a file is the speech model's encoder: the
// sound in, optionally with a mask, and one block of numbers per
// stretch of sound out.
func checkEncoder(ins, outs []tensorInfo) (encoderLayout, error) {
	var l encoderLayout
	if len(ins) != 1 && len(ins) != 2 {
		return l, fmt.Errorf("%sit has %d inputs where one or two are expected.", notTheEncoder, len(ins)) //nolint:revive,staticcheck
	}
	if !ins[0].is(kindFloat, 2) {
		return l, fmt.Errorf("%sits first input %q is not the sound as a row of 32-bit floats (it is %s, %v).", //nolint:revive,staticcheck
			notTheEncoder, ins[0].name, ins[0].kind, ins[0].dims)
	}
	if len(ins) == 2 {
		if !ins[1].is(kindInt64, 2) {
			return l, fmt.Errorf("%sits second input %q is not a mask of 64-bit whole numbers (it is %s, %v).", //nolint:revive,staticcheck
				notTheEncoder, ins[1].name, ins[1].kind, ins[1].dims)
		}
		l.mask = true
	}
	if len(outs) == 0 {
		return l, fmt.Errorf("%sit has no output.", notTheEncoder) //nolint:revive,staticcheck
	}
	if !outs[0].is(kindFloat, 3) {
		return l, fmt.Errorf("%sits first output %q is not three-dimensional 32-bit floats (it is %s, %v).", //nolint:revive,staticcheck
			notTheEncoder, outs[0].name, outs[0].kind, outs[0].dims)
	}
	return l, nil
}

// decoderLayout is how the speech model's merged decoder is run: which
// of its inputs and outputs is which, by position in the file.
type decoderLayout struct {
	// Inputs.
	useCache int   // the true-or-false flag
	encoded  int   // what the encoder made of the sound
	token    int   // the last token
	mask     int   // the encoder mask; -1 when the file has none
	cache    []int // 4 per layer: decoder key, decoder value, encoder key, encoder value
	// heads and headSize are, per cache input, the fixed dimensions of
	// its empty starting value [1, heads, 0, headSize].
	heads, headSize []int64
	// Outputs.
	logits   int   // the scores of the next token
	cacheOut []int // in the order of cache
	// vocabulary is how many tokens the file scores; 0 when it leaves
	// that open.
	vocabulary int64
}

func (l decoderLayout) layers() int { return len(l.cache) / 4 }

// checkDecoder checks that a file is the speech model's merged decoder
// and works out which input and output is which. Inputs are told apart
// by what they are made of and how many dimensions they have; a name is
// used only to tell the mask from the token. tokens is the number of
// lines in the token list.
func checkDecoder(ins, outs []tensorInfo, tokens int) (decoderLayout, error) {
	l := decoderLayout{useCache: -1, encoded: -1, token: -1, mask: -1, logits: -1}
	fail := func(format string, args ...any) (decoderLayout, error) {
		return decoderLayout{}, fmt.Errorf(notTheDecoder+format, args...)
	}

	// 3 inputs (flag, encoder output, token) or 4 (with a mask), plus 4
	// per layer.
	if n := len(ins); n < 7 || (n%4 != 3 && n%4 != 0) {
		return fail("it has %d inputs where 3 plus 4 per layer are expected.", n)
	}

	var flags, encoded, ints []int
	for i, in := range ins {
		switch {
		case in.is(kindBool, 1):
			flags = append(flags, i)
		case in.is(kindFloat, 4):
			l.cache = append(l.cache, i)
		case in.is(kindFloat, 3):
			encoded = append(encoded, i)
		case in.is(kindInt64, 2):
			ints = append(ints, i)
		default:
			return fail("its input %q (%s, %v) is not one this recorder knows how to fill.", in.name, in.kind, in.dims)
		}
	}
	if len(flags) != 1 {
		return fail("it has %d true-or-false inputs where exactly one is expected.", len(flags))
	}
	l.useCache = flags[0]
	if d := ins[l.useCache].dims[0]; !openOr(d, 1) {
		return fail("its true-or-false input %q holds %d values, not one.", ins[l.useCache].name, d)
	}
	if len(l.cache) == 0 || len(l.cache)%4 != 0 {
		return fail("it has %d cache inputs, which is not 4 per layer.", len(l.cache))
	}
	for _, i := range l.cache {
		d := ins[i].dims
		if d[1] <= 0 || d[3] <= 0 {
			return fail("its cache input %q is %v, which leaves the number of heads or their size open.", ins[i].name, d)
		}
		l.heads = append(l.heads, d[1])
		l.headSize = append(l.headSize, d[3])
	}
	if len(encoded) != 1 {
		return fail("it has %d three-dimensional inputs of 32-bit floats where exactly one, the encoder's output, is expected.", len(encoded))
	}
	l.encoded = encoded[0]
	switch len(ints) {
	case 1:
		l.token = ints[0]
	case 2:
		a, b := ints[0], ints[1]
		aMask := strings.Contains(strings.ToLower(ins[a].name), "mask")
		bMask := strings.Contains(strings.ToLower(ins[b].name), "mask")
		switch {
		case aMask && !bMask:
			l.mask, l.token = a, b
		case bMask && !aMask:
			l.mask, l.token = b, a
		default:
			return fail("its inputs %q and %q cannot be told apart: exactly one of them should have \"mask\" in its name.",
				ins[a].name, ins[b].name)
		}
	default:
		return fail("it has %d inputs of 64-bit whole numbers where one or two are expected.", len(ints))
	}

	for i, out := range outs {
		switch {
		case out.is(kindFloat, 3) && l.logits < 0:
			l.logits = i
		case out.is(kindFloat, 4):
			l.cacheOut = append(l.cacheOut, i)
		}
	}
	if l.logits < 0 {
		return fail("it has no three-dimensional output of 32-bit floats holding the scores of the next token (it has: %s).", namesOf(outs))
	}
	if len(l.cacheOut) != len(l.cache) {
		return fail("it has %d cache outputs for %d cache inputs.", len(l.cacheOut), len(l.cache))
	}
	if l.cacheOut[0] < l.logits {
		return fail("its cache outputs come before the scores of the next token.")
	}
	if v := outs[l.logits].dims[2]; v > 0 {
		if int(v) != tokens {
			return fail("it scores %d tokens but the token list has %d.", v, tokens)
		}
		l.vocabulary = v
	}
	return l, nil
}
