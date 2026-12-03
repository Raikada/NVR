// Package detecttest gives tests of local detection real inputs made
// on the spot: a small ONNX model, an ONNX Runtime library to run it
// with, and compressed video. It is imported by tests only.
package detecttest

import (
	"encoding/binary"
	"math"
	"os"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
)

// The model's fixed shape.
const (
	// ModelInput is the width and height of the model's input.
	ModelInput = 320
)

// ONNX enum values used below.
const (
	onnxFloat = 1 // TensorProto.FLOAT
	onnxInt64 = 7 // TensorProto.INT64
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

func (m *msg) str(field protowire.Number, v string) *msg {
	return m.bytes(field, []byte(v))
}

func (m *msg) sub(field protowire.Number, v *msg) *msg {
	return m.bytes(field, v.b)
}

// floatTensor is a TensorProto of float32 values. No dims is a scalar.
func floatTensor(name string, dims []int64, values ...float32) *msg {
	raw := make([]byte, 0, 4*len(values))
	for _, v := range values {
		raw = binary.LittleEndian.AppendUint32(raw, math.Float32bits(v))
	}
	return tensor(name, onnxFloat, dims, raw)
}

// intTensor is a TensorProto of int64 values.
func intTensor(name string, dims []int64, values ...int64) *msg {
	raw := make([]byte, 0, 8*len(values))
	for _, v := range values {
		raw = binary.LittleEndian.AppendUint64(raw, uint64(v))
	}
	return tensor(name, onnxInt64, dims, raw)
}

func tensor(name string, elem uint64, dims []int64, raw []byte) *msg {
	m := &msg{}
	for _, d := range dims {
		m.varint(1, uint64(d)) // dims
	}
	m.varint(2, elem) // data_type
	m.str(8, name)    // name
	m.bytes(9, raw)   // raw_data
	return m
}

// attrI is an AttributeProto holding one integer.
func attrI(name string, v int64) *msg {
	m := &msg{}
	m.str(1, name)
	m.varint(3, uint64(v)) // i
	m.varint(20, attrInt)  // type
	return m
}

// attrIs is an AttributeProto holding a list of integers.
func attrIs(name string, vs ...int64) *msg {
	m := &msg{}
	m.str(1, name)
	for _, v := range vs {
		m.varint(8, uint64(v)) // ints
	}
	m.varint(20, attrInts) // type
	return m
}

// node is a NodeProto.
func node(op, name string, inputs []string, output string, attrs ...*msg) *msg {
	m := &msg{}
	for _, in := range inputs {
		m.str(1, in)
	}
	m.str(2, output)
	m.str(3, name)
	m.str(4, op)
	for _, a := range attrs {
		m.sub(5, a)
	}
	return m
}

// valueInfo is a ValueInfoProto for a float tensor of a fixed shape.
func valueInfo(name string, dims ...int64) *msg {
	shape := &msg{}
	for _, d := range dims {
		shape.sub(1, (&msg{}).varint(1, uint64(d))) // dim { dim_value }
	}
	tt := (&msg{}).varint(1, onnxFloat).sub(2, shape) // elem_type, shape
	typ := (&msg{}).sub(1, tt)                        // tensor_type
	return (&msg{}).str(1, name).sub(2, typ)
}

// modelBytes builds the model described at WriteModel.
func modelBytes() []byte {
	g := &msg{}
	add := func(n *msg) { g.sub(1, n) }

	// The mean of each colour over the whole input: [1,3].
	add(node("ReduceMean", "mean", []string{"images"}, "mean", attrIs("axes", 2, 3), attrI("keepdims", 0)))
	// One colour each: [1,1].
	add(node("Gather", "red", []string{"mean", "i0"}, "red", attrI("axis", 1)))
	add(node("Gather", "green", []string{"mean", "i1"}, "green", attrI("axis", 1)))
	add(node("Gather", "blue", []string{"mean", "i2"}, "blue", attrI("axis", 1)))
	// How much redder, and how much bluer, than green; times 8, kept in 0..1.
	add(node("Sub", "redder", []string{"red", "green"}, "redder"))
	add(node("Sub", "bluer", []string{"blue", "green"}, "bluer"))
	add(node("Mul", "red8", []string{"redder", "eight"}, "red8"))
	add(node("Mul", "blue8", []string{"bluer", "eight"}, "blue8"))
	add(node("Clip", "score0", []string{"red8", "zero", "one"}, "score0"))
	add(node("Clip", "score1", []string{"blue8", "zero", "one"}, "score1"))
	// Rows x1,y1,x2,y2,score,class: [1,6] each, then [2,6], then [1,2,6].
	add(node("Concat", "row0", []string{"box0", "score0", "class0"}, "row0", attrI("axis", 1)))
	add(node("Concat", "row1", []string{"box1", "score1", "class1"}, "row1", attrI("axis", 1)))
	add(node("Concat", "rows", []string{"row0", "row1"}, "rows", attrI("axis", 0)))
	add(node("Reshape", "output", []string{"rows", "shape"}, "output0"))

	g.str(2, "raikada-detecttest")

	for _, init := range []*msg{
		intTensor("i0", []int64{1}, 0),
		intTensor("i1", []int64{1}, 1),
		intTensor("i2", []int64{1}, 2),
		floatTensor("eight", []int64{1}, 8),
		floatTensor("zero", nil, 0),
		floatTensor("one", nil, 1),
		floatTensor("box0", []int64{1, 4}, 32, 96, 160, 224),
		floatTensor("box1", []int64{1, 4}, 160, 96, 288, 224),
		floatTensor("class0", []int64{1, 1}, 0),
		floatTensor("class1", []int64{1, 1}, 1),
		intTensor("shape", []int64{3}, 1, 2, 6),
	} {
		g.sub(5, init)
	}

	g.sub(11, valueInfo("images", 1, 3, ModelInput, ModelInput))
	g.sub(12, valueInfo("output0", 1, 2, 6))

	m := &msg{}
	m.varint(1, 7)                              // ir_version
	m.sub(8, (&msg{}).str(1, "").varint(2, 13)) // opset_import: the default domain, version 13
	m.sub(7, g)                                 // graph
	return m.b
}

// WriteModel writes a small real ONNX model and returns its labels.
//
// Input "images" float32 [1,3,320,320]; output "output0" float32
// [1,2,6] (layout rows6):
//
//	row 0 = 32,96,160,224, clip((meanR-meanG)*8, 0, 1), 0
//	row 1 = 160,96,288,224, clip((meanB-meanG)*8, 0, 1), 1
//
// so a red area gives class 0 ("person") and a blue one class 1
// ("car"). The model is built by hand, field by field; the proof that
// it is right is that the real runtime loads and runs it.
func WriteModel(t testing.TB, path string) (labels []string) {
	t.Helper()
	if err := os.WriteFile(path, modelBytes(), 0o640); err != nil {
		t.Fatalf("detecttest: writing the model: %v", err)
	}
	return []string{"person", "car"}
}
