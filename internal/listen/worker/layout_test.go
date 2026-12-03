package worker

import (
	"fmt"
	"strings"
	"testing"
)

func f32(name string, dims ...int64) tensorInfo { return tensorInfo{name, kindFloat, dims} }
func i64(name string, dims ...int64) tensorInfo { return tensorInfo{name, kindInt64, dims} }
func flag(name string, dims ...int64) tensorInfo {
	return tensorInfo{name, kindBool, dims}
}

// wantSentence checks that err is exactly one sentence with this
// start and this text in it.
func wantSentence(t *testing.T, err error, prefix, part string) {
	t.Helper()
	if err == nil {
		t.Fatalf("no error, want one with %q", part)
	}
	s := err.Error()
	if !strings.HasPrefix(s, prefix) || !strings.Contains(s, part) || !strings.HasSuffix(s, ".") {
		t.Fatalf("got %q, want it to start with %q, hold %q and end with a full stop", s, prefix, part)
	}
}

func goodVAD() (ins, outs []tensorInfo) {
	return []tensorInfo{f32("input", 1, 576), f32("state", 2, 1, 128), i64("sr")},
		[]tensorInfo{f32("output", 1, 1), f32("stateN", 2, 1, 128)}
}

func TestCheckVADAccepts(t *testing.T) {
	ins, outs := goodVAD()
	l, err := checkVAD(ins, outs)
	if err != nil || !l.rateScalar {
		t.Fatalf("the published layout: %v, scalar rate %v", err, l.rateScalar)
	}
	// Open dimensions, the rate as a list of one, and another order.
	ins = []tensorInfo{i64("sr", 1), f32("state", 2, -1, 128), f32("input", -1, -1)}
	outs = []tensorInfo{f32("stateN", 2, -1, 128), f32("output", -1, 1)}
	l, err = checkVAD(ins, outs)
	if err != nil || l.rateScalar {
		t.Fatalf("the open layout: %v, scalar rate %v", err, l.rateScalar)
	}
}

// The new memory is computed by the file, so a published file may
// declare its shape fully open or not at all. Neither is a reason to
// refuse the file.
func TestCheckVADAcceptsAnyDeclaredShapeOfTheNewState(t *testing.T) {
	for name, dims := range map[string][]int64{
		"fully open":   {-1, -1, -1},
		"not declared": nil,
		"empty":        {},
	} {
		t.Run(name, func(t *testing.T) {
			ins, outs := goodVAD()
			outs[1].dims = dims
			if _, err := checkVAD(ins, outs); err != nil {
				t.Fatalf("new state declared as %v: %v", dims, err)
			}
		})
	}
}

func TestCheckVADRefuses(t *testing.T) {
	cases := []struct {
		name   string
		change func(ins, outs []tensorInfo) ([]tensorInfo, []tensorInfo)
		want   string
	}{
		{"no state", func(ins, outs []tensorInfo) ([]tensorInfo, []tensorInfo) {
			ins[1].name = "h"
			return ins, outs
		}, `it has no input called "state" (it has: h, input, sr).`},
		{"no rate", func(ins, outs []tensorInfo) ([]tensorInfo, []tensorInfo) {
			return ins[:2], outs
		}, `it has no input called "sr"`},
		{"sound of the wrong type", func(ins, outs []tensorInfo) ([]tensorInfo, []tensorInfo) {
			ins[0].kind = kindInt64
			return ins, outs
		}, `its input "input" is made of 64-bit whole numbers, not 32-bit floats.`},
		{"rate of the wrong type", func(ins, outs []tensorInfo) ([]tensorInfo, []tensorInfo) {
			ins[2].kind = kindFloat
			return ins, outs
		}, `its input "sr" is made of 32-bit floats, not 64-bit whole numbers.`},
		{"no new state", func(ins, outs []tensorInfo) ([]tensorInfo, []tensorInfo) {
			return ins, outs[:1]
		}, `it has no output called "stateN" (it has: output).`},
		{"output of the wrong type", func(ins, outs []tensorInfo) ([]tensorInfo, []tensorInfo) {
			outs[0].kind = kindOther
			return ins, outs
		}, `its output "output" is made of something else`},
		{"sound of the wrong rank", func(ins, outs []tensorInfo) ([]tensorInfo, []tensorInfo) {
			ins[0].dims = []int64{576}
			return ins, outs
		}, `its input "input" is [576], not [1 576].`},
		{"another window", func(ins, outs []tensorInfo) ([]tensorInfo, []tensorInfo) {
			ins[0].dims = []int64{1, 512}
			return ins, outs
		}, `its input "input" is [1 512], not [1 576].`},
		{"state of the wrong rank", func(ins, outs []tensorInfo) ([]tensorInfo, []tensorInfo) {
			ins[1].dims = []int64{2, 128}
			return ins, outs
		}, `its input "state" is [2 128], not [2 1 128].`},
		{"an older state", func(ins, outs []tensorInfo) ([]tensorInfo, []tensorInfo) {
			ins[1].dims = []int64{2, 1, 64}
			return ins, outs
		}, `its input "state" is [2 1 64], not [2 1 128].`},
		{"new state of the wrong type", func(ins, outs []tensorInfo) ([]tensorInfo, []tensorInfo) {
			outs[1].kind = kindInt64
			return ins, outs
		}, `its output "stateN" is made of 64-bit whole numbers, not 32-bit floats.`},
		{"rate as a table", func(ins, outs []tensorInfo) ([]tensorInfo, []tensorInfo) {
			ins[2].dims = []int64{1, 1}
			return ins, outs
		}, `its input "sr" is [1 1], not a single number.`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ins, outs := goodVAD()
			_, err := checkVAD(c.change(ins, outs))
			wantSentence(t, err, notTheVAD, c.want)
		})
	}
}

func TestCheckEncoder(t *testing.T) {
	out := []tensorInfo{f32("last_hidden_state", 1, -1, 416)}
	l, err := checkEncoder([]tensorInfo{f32("input_values", 1, -1)}, out)
	if err != nil || l.mask {
		t.Fatalf("without a mask: %v, mask %v", err, l.mask)
	}
	l, err = checkEncoder([]tensorInfo{f32("input_values", -1, -1), i64("attention_mask", -1, -1)}, out)
	if err != nil || !l.mask {
		t.Fatalf("with a mask: %v, mask %v", err, l.mask)
	}

	cases := []struct {
		name      string
		ins, outs []tensorInfo
		want      string
	}{
		{"no input", nil, out, "it has 0 inputs where one or two are expected."},
		{"three inputs", []tensorInfo{f32("a", 1, -1), i64("b", 1, -1), i64("c", 1, -1)}, out,
			"it has 3 inputs where one or two are expected."},
		{"sound of the wrong type", []tensorInfo{i64("input_values", 1, -1)}, out,
			`its first input "input_values" is not the sound as a row of 32-bit floats (it is 64-bit whole numbers, [1 -1]).`},
		{"features, not sound", []tensorInfo{f32("input_features", 1, 80, 3000)}, out,
			`its first input "input_features" is not the sound`},
		{"mask of the wrong type", []tensorInfo{f32("input_values", 1, -1), f32("attention_mask", 1, -1)}, out,
			`its second input "attention_mask" is not a mask of 64-bit whole numbers`},
		{"mask of the wrong rank", []tensorInfo{f32("input_values", 1, -1), i64("attention_mask", -1)}, out,
			`its second input "attention_mask" is not a mask`},
		{"no output", []tensorInfo{f32("input_values", 1, -1)}, nil, "it has no output."},
		{"output of the wrong rank", []tensorInfo{f32("input_values", 1, -1)}, []tensorInfo{f32("out", 1, 416)},
			`its first output "out" is not three-dimensional 32-bit floats (it is 32-bit floats, [1 416]).`},
		{"output of the wrong type", []tensorInfo{f32("input_values", 1, -1)}, []tensorInfo{i64("out", 1, -1, 416)},
			`its first output "out" is not three-dimensional 32-bit floats`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := checkEncoder(c.ins, c.outs)
			wantSentence(t, err, notTheEncoder, c.want)
		})
	}
}

// decoderFile is the published decoder's layout with this many layers,
// in the order the file has it.
func decoderFile(layers int, mask bool, vocabulary int64) (ins, outs []tensorInfo) {
	ins = append(ins, i64("input_ids", -1, -1))
	if mask {
		ins = append(ins, i64("encoder_attention_mask", -1, -1))
	}
	ins = append(ins, f32("encoder_hidden_states", -1, -1, 416))
	outs = append(outs, f32("logits", -1, -1, vocabulary))
	for l := 0; l < layers; l++ {
		for _, part := range []string{"decoder.key", "decoder.value", "encoder.key", "encoder.value"} {
			ins = append(ins, f32(fmt.Sprintf("past_key_values.%d.%s", l, part), -1, 8, -1, 52))
			outs = append(outs, f32(fmt.Sprintf("present.%d.%s", l, part), -1, 8, -1, 52))
		}
	}
	ins = append(ins, flag("use_cache_branch", 1))
	return ins, outs
}

func TestCheckDecoderAccepts(t *testing.T) {
	for _, layers := range []int{6, 8} {
		for _, mask := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d layers, mask %v", layers, mask), func(t *testing.T) {
				ins, outs := decoderFile(layers, mask, 32768)
				l, err := checkDecoder(ins, outs, 32768)
				if err != nil {
					t.Fatal(err)
				}
				base := 2
				if mask {
					base = 3
				}
				if l.token != 0 || l.encoded != base-1 || l.useCache != len(ins)-1 {
					t.Errorf("token %d, encoder output %d, flag %d", l.token, l.encoded, l.useCache)
				}
				if mask != (l.mask == 1) || (!mask && l.mask != -1) {
					t.Errorf("mask at %d", l.mask)
				}
				if l.layers() != layers || len(l.cache) != 4*layers || len(l.cacheOut) != 4*layers {
					t.Fatalf("%d layers, %d cache inputs, %d cache outputs", l.layers(), len(l.cache), len(l.cacheOut))
				}
				for k := range l.cache {
					if l.cache[k] != base+k || l.cacheOut[k] != 1+k {
						t.Errorf("cache entry %d is input %d and output %d", k, l.cache[k], l.cacheOut[k])
					}
					if l.heads[k] != 8 || l.headSize[k] != 52 {
						t.Errorf("cache entry %d starts as [1 %d 0 %d]", k, l.heads[k], l.headSize[k])
					}
				}
				if l.logits != 0 || l.vocabulary != 32768 {
					t.Errorf("scores at output %d, vocabulary %d", l.logits, l.vocabulary)
				}
			})
		}
	}

	// A vocabulary the file leaves open is not compared with the list.
	ins, outs := decoderFile(6, false, -1)
	if l, err := checkDecoder(ins, outs, 100); err != nil || l.vocabulary != 0 {
		t.Fatalf("an open vocabulary: %v, %d", err, l.vocabulary)
	}
	// The mask is told from the token by its name wherever it stands.
	ins, outs = decoderFile(6, true, -1)
	ins[0], ins[1] = ins[1], ins[0]
	if l, err := checkDecoder(ins, outs, 100); err != nil || l.mask != 0 || l.token != 1 {
		t.Fatalf("mask first: %v, mask %d, token %d", err, l.mask, l.token)
	}
}

func TestCheckDecoderRefuses(t *testing.T) {
	type change func(ins, outs []tensorInfo) ([]tensorInfo, []tensorInfo)
	cases := []struct {
		name   string
		change change
		tokens int
		want   string
	}{
		{"an input short", func(ins, outs []tensorInfo) ([]tensorInfo, []tensorInfo) {
			// 3 plus 6: the decoder of a model with a layer and a half.
			return ins[len(ins)-9:], outs
		}, 32768, "it has 9 inputs where 3 plus 4 per layer are expected."},
		{"too few inputs", func(ins, outs []tensorInfo) ([]tensorInfo, []tensorInfo) {
			return ins[:3], outs
		}, 32768, "it has 3 inputs where 3 plus 4 per layer are expected."},
		{"an extra input", func(ins, outs []tensorInfo) ([]tensorInfo, []tensorInfo) {
			return append(ins, f32("position_bias", -1, -1)), outs
		}, 32768, `its input "position_bias" (32-bit floats, [-1 -1]) is not one this recorder knows how to fill.`},
		{"an input of a type nobody fills", func(ins, outs []tensorInfo) ([]tensorInfo, []tensorInfo) {
			ins[3].kind = kindOther
			return ins, outs
		}, 32768, `its input "past_key_values.0.decoder.value" (something else, [-1 8 -1 52]) is not one this recorder knows how to fill.`},
		{"no flag", func(ins, outs []tensorInfo) ([]tensorInfo, []tensorInfo) {
			ins[len(ins)-1] = i64("use_cache_branch", -1, -1)
			return ins, outs
		}, 32768, "it has 0 true-or-false inputs where exactly one is expected."},
		{"a flag of the wrong rank", func(ins, outs []tensorInfo) ([]tensorInfo, []tensorInfo) {
			ins[len(ins)-1].dims = []int64{1, 1}
			return ins, outs
		}, 32768, `its input "use_cache_branch" (true-or-false values, [1 1]) is not one this recorder knows how to fill.`},
		{"cache count not 4 per layer", func(ins, outs []tensorInfo) ([]tensorInfo, []tensorInfo) {
			// 28 inputs look like 6 layers with a mask, but there are 25
			// cache inputs and no mask.
			return append(ins, f32("past_key_values.6.decoder.key", -1, 8, -1, 52)), outs
		}, 32768, "it has 25 cache inputs, which is not 4 per layer."},
		{"a head size left open", func(ins, outs []tensorInfo) ([]tensorInfo, []tensorInfo) {
			ins[4].dims = []int64{-1, 8, -1, -1}
			return ins, outs
		}, 32768, `its cache input "past_key_values.0.encoder.key" is [-1 8 -1 -1], which leaves the number of heads or their size open.`},
		{"the number of heads left open", func(ins, outs []tensorInfo) ([]tensorInfo, []tensorInfo) {
			ins[2].dims = []int64{-1, -1, -1, 52}
			return ins, outs
		}, 32768, "which leaves the number of heads or their size open."},
		{"no encoder output", func(ins, outs []tensorInfo) ([]tensorInfo, []tensorInfo) {
			// A mask where the encoder's output should be: nowhere to
			// put what the encoder made.
			ins[1] = i64("encoder_attention_mask", -1, -1)
			return ins, outs
		}, 32768, "it has 0 three-dimensional inputs of 32-bit floats where exactly one, the encoder's output, is expected."},
		{"token of the wrong type", func(ins, outs []tensorInfo) ([]tensorInfo, []tensorInfo) {
			ins[0] = f32("input_ids", -1, -1, 1)
			return ins, outs
		}, 32768, "it has 2 three-dimensional inputs of 32-bit floats where exactly one, the encoder's output, is expected."},
		{"vocabulary differs from the list", func(ins, outs []tensorInfo) ([]tensorInfo, []tensorInfo) {
			return ins, outs
		}, 32000, "it scores 32768 tokens but the token list has 32000."},
		{"no scores", func(ins, outs []tensorInfo) ([]tensorInfo, []tensorInfo) {
			outs[0] = f32("logits", -1, 32768)
			return ins, outs
		}, 32768, "it has no three-dimensional output of 32-bit floats holding the scores of the next token"},
		{"a cache output short", func(ins, outs []tensorInfo) ([]tensorInfo, []tensorInfo) {
			return ins, outs[:len(outs)-1]
		}, 32768, "it has 23 cache outputs for 24 cache inputs."},
		{"cache outputs first", func(ins, outs []tensorInfo) ([]tensorInfo, []tensorInfo) {
			outs = append(outs[1:], outs[0])
			return ins, outs
		}, 32768, "its cache outputs come before the scores of the next token."},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ins, outs := decoderFile(6, false, 32768)
			ins, outs = c.change(ins, outs)
			_, err := checkDecoder(ins, outs, c.tokens)
			wantSentence(t, err, notTheDecoder, c.want)
		})
	}

	// Two inputs of whole numbers that cannot be told apart.
	ins, outs := decoderFile(6, true, 32768)
	ins[1].name = "decoder_input_ids"
	_, err := checkDecoder(ins, outs, 32768)
	wantSentence(t, err, notTheDecoder, `its inputs "input_ids" and "decoder_input_ids" cannot be told apart`)
	ins, outs = decoderFile(6, true, 32768)
	ins[2] = i64("third", -1, -1)
	ins = append(ins, f32("past_key_values.6.decoder.key", -1, 8, -1, 52))
	_, err = checkDecoder(ins, outs, 32768)
	wantSentence(t, err, notTheDecoder, "it has 29 inputs where 3 plus 4 per layer are expected.")
}
