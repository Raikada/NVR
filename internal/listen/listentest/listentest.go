// Package listentest gives tests of the local hearing real inputs made
// on the spot: three small ONNX models shaped like the ones the speech
// worker runs, a token list, and sound. It is imported by tests only.
//
// The models are not speech models. The "voice-activity" one answers
// with the loudest sample of its window, so a loud tone counts as
// speech and silence does not. The "decoder" always writes the same
// sentence, Sentence, whatever it is given. That is enough to run the
// worker's whole path (decoding, windows, end of turn, the decoder's
// loop with its memory) in the real ONNX Runtime without downloading
// anything.
package listentest

import (
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
)

// Sentence is what the test decoder writes for every utterance.
const Sentence = "I have a parcel"

// Words are the test token list from number 3 on; 0, 1 and 2 are the
// marks every list starts with.
var words = []string{"▁I", "▁have", "▁a", "▁parcel", "▁never", "▁said"}

// Layers, Heads and HeadSize are the shape of the test decoder's
// memory.
const (
	Layers   = 2
	Heads    = 2
	HeadSize = 3
)

// ONNX enum values used below.
const (
	onnxFloat = 1 // TensorProto.FLOAT
	onnxInt64 = 7 // TensorProto.INT64
	onnxBool  = 9 // TensorProto.BOOL
	attrInt   = 2 // AttributeProto.INT
	attrInts  = 7 // AttributeProto.INTS
)

// msg builds one protobuf message field by field.
type msg struct{ b []byte }

func (m *msg) varint(field protowire.Number, v uint64) *msg {
	m.b = protowire.AppendTag(m.b, field, protowire.VarintType)
	m.b = protowire.AppendVarint(m.b, v)
	return m
}

func (m *msg) bytes(field protowire.Number, v []byte) *msg {
	m.b = protowire.AppendTag(m.b, field, protowire.BytesType)
	m.b = protowire.AppendBytes(m.b, v)
	return m
}

func (m *msg) str(field protowire.Number, v string) *msg { return m.bytes(field, []byte(v)) }

func (m *msg) sub(field protowire.Number, v *msg) *msg { return m.bytes(field, v.b) }

// tensor is a TensorProto with raw data.
func tensor(name string, elem uint64, dims []int64, raw []byte) *msg {
	t := &msg{}
	for _, d := range dims {
		t.varint(1, uint64(d))
	}
	return t.varint(2, elem).str(8, name).bytes(9, raw)
}

func floatTensor(name string, dims []int64, values []float32) *msg {
	raw := make([]byte, 0, 4*len(values))
	for _, v := range values {
		raw = binary.LittleEndian.AppendUint32(raw, math.Float32bits(v))
	}
	return tensor(name, onnxFloat, dims, raw)
}

func intTensor(name string, dims []int64, values []int64) *msg {
	raw := make([]byte, 0, 8*len(values))
	for _, v := range values {
		raw = binary.LittleEndian.AppendUint64(raw, uint64(v))
	}
	return tensor(name, onnxInt64, dims, raw)
}

func attrI(name string, v int64) *msg {
	return (&msg{}).str(1, name).varint(3, uint64(v)).varint(20, attrInt)
}

func attrIs(name string, vs ...int64) *msg {
	a := (&msg{}).str(1, name)
	for _, v := range vs {
		a.varint(8, uint64(v))
	}
	return a.varint(20, attrInts)
}

func node(op string, inputs []string, output string, attrs ...*msg) *msg {
	n := &msg{}
	for _, in := range inputs {
		n.str(1, in)
	}
	n.str(2, output).str(3, output+"_node").str(4, op)
	for _, a := range attrs {
		n.sub(5, a)
	}
	return n
}

// value is a ValueInfoProto: a named tensor of elem with these
// dimensions. A dimension of 0 or less is left open. No dimensions is
// a single number.
func value(name string, elem uint64, dims ...int64) *msg {
	shape := &msg{}
	for i, d := range dims {
		dim := &msg{}
		if d > 0 {
			dim.varint(1, uint64(d))
		} else {
			dim.str(2, fmt.Sprintf("%s_dim%d", strings.ReplaceAll(name, ".", "_"), i))
		}
		shape.sub(1, dim)
	}
	tensorType := (&msg{}).varint(1, elem).sub(2, shape)
	return (&msg{}).str(1, name).sub(2, (&msg{}).sub(1, tensorType))
}

// model wraps a graph into a ModelProto of opset 13.
func model(graph *msg) []byte {
	opset := (&msg{}).str(1, "").varint(2, 13)
	return (&msg{}).varint(1, 8).sub(8, opset).sub(7, graph).b
}

// vadModel: output is the loudest sample of the window, and stateN is
// state with one added to every number, so that a test can see the
// memory being fed back.
func vadModel(rateScalar bool) []byte {
	g := &msg{}
	g.sub(1, node("ReduceMax", []string{"input"}, "output", attrIs("axes", 1), attrI("keepdims", 1)))
	g.sub(1, node("Add", []string{"state", "one"}, "stateN"))
	g.str(2, "test-vad")
	g.sub(5, floatTensor("one", nil, []float32{1}))
	g.sub(11, value("input", onnxFloat, 0, 0))
	g.sub(11, value("state", onnxFloat, 2, 0, 128))
	if rateScalar {
		g.sub(11, value("sr", onnxInt64))
	} else {
		g.sub(11, value("sr", onnxInt64, 1))
	}
	g.sub(12, value("output", onnxFloat, 0, 1))
	g.sub(12, value("stateN", onnxFloat, 2, 0, 128))
	return model(g)
}

// encoderModel: the sound as [1, N, 1], with or without a mask input.
func encoderModel(mask bool) []byte {
	g := &msg{}
	g.sub(1, node("Reshape", []string{"input_values", "shape"}, "last_hidden_state"))
	g.str(2, "test-encoder")
	g.sub(5, intTensor("shape", []int64{3}, []int64{1, -1, 1}))
	g.sub(11, value("input_values", onnxFloat, 0, 0))
	if mask {
		g.sub(11, value("attention_mask", onnxInt64, 0, 0))
	}
	g.sub(12, value("last_hidden_state", onnxFloat, 0, 0, 1))
	return model(g)
}

// cacheNames are the decoder's memory inputs and outputs, in file
// order.
func cacheNames() (ins, outs []string) {
	for l := 0; l < Layers; l++ {
		for _, part := range []string{"decoder.key", "decoder.value", "encoder.key", "encoder.value"} {
			ins = append(ins, fmt.Sprintf("past_key_values.%d.%s", l, part))
			outs = append(outs, fmt.Sprintf("present.%d.%s", l, part))
		}
	}
	return ins, outs
}

// decoderModel: the scores of the next token come from a table indexed
// by the last token, which spells Sentence and then ends. Every memory
// output is its input with one more entry along the open dimension.
func decoderModel(mask bool) []byte {
	v := int64(3 + len(words))
	// After the start mark (1) come tokens 3, 4, 5, 6 and then the end
	// mark (2).
	next := map[int64]int64{1: 3, 3: 4, 4: 5, 5: 6, 6: 2}
	table := make([]float32, v*v)
	for from := int64(0); from < v; from++ {
		to, ok := next[from]
		if !ok {
			to = 2
		}
		table[from*v+to] = 10
	}

	g := &msg{}
	g.sub(1, node("Gather", []string{"table", "input_ids"}, "logits", attrI("axis", 0)))
	ins, outs := cacheNames()
	for k := range ins {
		g.sub(1, node("Concat", []string{ins[k], "more"}, outs[k], attrI("axis", 2)))
	}
	g.str(2, "test-decoder")
	g.sub(5, floatTensor("table", []int64{v, v}, table))
	g.sub(5, floatTensor("more", []int64{1, Heads, 1, HeadSize}, make([]float32, Heads*HeadSize)))
	g.sub(11, value("input_ids", onnxInt64, 0, 0))
	if mask {
		g.sub(11, value("encoder_attention_mask", onnxInt64, 0, 0))
	}
	g.sub(11, value("encoder_hidden_states", onnxFloat, 0, 0, 1))
	for _, name := range ins {
		g.sub(11, value(name, onnxFloat, 0, Heads, 0, HeadSize))
	}
	g.sub(11, value("use_cache_branch", onnxBool, 1))
	g.sub(12, value("logits", onnxFloat, 0, 0, v))
	for _, name := range outs {
		g.sub(12, value(name, onnxFloat, 0, Heads, 0, HeadSize))
	}
	return model(g)
}

// Tokens is the test token list as tokens.txt holds it.
func Tokens() []byte {
	all := append([]string{"<unk>", "<s>", "</s>"}, words...)
	var b strings.Builder
	for i, w := range all {
		fmt.Fprintf(&b, "%s %d\n", base64.StdEncoding.EncodeToString([]byte(w)), i)
	}
	return []byte(b.String())
}

// Models are the paths of a set of test model files.
type Models struct{ Encoder, Decoder, Tokens, VAD string }

// Variant chooses between the two forms each file may have.
type Variant struct {
	// Mask: the encoder and the decoder take a mask.
	Mask bool
	// RateList: the voice-activity file takes its sample rate as a
	// list of one instead of a single number.
	RateList bool
}

// WriteModels writes a set of test model files into dir.
func WriteModels(t testing.TB, dir string, v Variant) Models {
	t.Helper()
	m := Models{
		Encoder: filepath.Join(dir, "encoder_model.onnx"),
		Decoder: filepath.Join(dir, "decoder_model_merged.onnx"),
		Tokens:  filepath.Join(dir, "tokens.txt"),
		VAD:     filepath.Join(dir, "silero_vad.onnx"),
	}
	for path, data := range map[string][]byte{
		m.Encoder: encoderModel(v.Mask),
		m.Decoder: decoderModel(v.Mask),
		m.Tokens:  Tokens(),
		m.VAD:     vadModel(!v.RateList),
	} {
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatalf("listentest: %v", err)
		}
	}
	return m
}

// Tone is seconds of a 440 Hz tone at the given rate, with samples
// between -amplitude and amplitude (1 is full scale).
func Tone(rate int, seconds, amplitude float64) []int16 {
	out := make([]int16, int(float64(rate)*seconds))
	for i := range out {
		out[i] = int16(amplitude * 32767 * math.Sin(2*math.Pi*440*float64(i)/float64(rate)))
	}
	return out
}

// MuLaw codes 16-bit samples as G.711 mu-law, one byte a sample.
func MuLaw(pcm []int16) []byte {
	out := make([]byte, len(pcm))
	for i, s := range pcm {
		out[i] = muLawOf(s)
	}
	return out
}

func muLawOf(s int16) byte {
	const bias, clip = 0x84, 32635
	v := int(s)
	sign := 0
	if v < 0 {
		v, sign = -v, 0x80
	}
	if v > clip {
		v = clip
	}
	v += bias
	exp := 7
	for mask := 0x4000; exp > 0 && v&mask == 0; mask >>= 1 {
		exp--
	}
	mantissa := (v >> (exp + 3)) & 0x0f
	return byte(^(sign | exp<<4 | mantissa))
}

// Frames cuts coded sound into frames of this many bytes; the last may
// be shorter.
func Frames(coded []byte, size int) [][]byte {
	var out [][]byte
	for len(coded) > 0 {
		n := size
		if n > len(coded) {
			n = len(coded)
		}
		out = append(out, coded[:n])
		coded = coded[n:]
	}
	return out
}
