package detecttest

import (
	"fmt"
	"math"
	"os"
	"testing"
)

// The shapes of the two face models (YuNet 2023mar, SFace 2021dec).
const (
	// FaceFinderInput is the width and height of the finder's input.
	FaceFinderInput = 640
	// FaceEmbedderInput is the width and height of the embedder's.
	FaceEmbedderInput = 112
	// FaceEmbeddingSize is how many numbers the embedder gives.
	FaceEmbeddingSize = 128
)

// faceTemplate is where the five landmarks lie in a 112x112 picture
// of one face.
var faceTemplate = [5][2]float64{
	{38.2946, 51.6963}, {73.5318, 51.5014}, {56.0252, 71.7366}, {41.5493, 92.3655}, {70.7299, 92.2041},
}

// ConstOutput is one output of a model written by WriteConstModel: a
// float tensor that always holds the same numbers.
type ConstOutput struct {
	Name string
	Dims []int64
	// Values are the numbers by position; those not named are zero.
	Values map[int]float32
}

// constModelBytes builds a model with one float input and outputs
// that do not depend on it: each is a constant passed through an
// Identity node.
func constModelBytes(input string, inputDims []int64, outputs []ConstOutput) []byte {
	g := &msg{}
	for _, o := range outputs {
		g.sub(1, node("Identity", "pass_"+o.Name, []string{"const_" + o.Name}, o.Name))
	}
	g.str(2, "raikada-detecttest-const")
	for _, o := range outputs {
		n := 1
		for _, d := range o.Dims {
			n *= int(d)
		}
		values := make([]float32, n)
		for i, v := range o.Values {
			if i >= 0 && i < n {
				values[i] = v
			}
		}
		g.sub(5, floatTensor("const_"+o.Name, o.Dims, values...))
	}
	g.sub(11, valueInfo(input, inputDims...))
	for _, o := range outputs {
		g.sub(12, valueInfo(o.Name, o.Dims...))
	}

	m := &msg{}
	m.varint(1, 7)                              // ir_version
	m.sub(8, (&msg{}).str(1, "").varint(2, 13)) // opset_import: the default domain, version 13
	m.sub(7, g)                                 // graph
	return m.b
}

// WriteConstModel writes a small real ONNX model with one float32
// input of the given name and shape and the given outputs, each a
// float32 tensor of fixed numbers. It is for testing what the worker
// makes of a model file's inputs and outputs: any names and shapes
// can be written.
func WriteConstModel(t testing.TB, path, input string, inputDims []int64, outputs []ConstOutput) {
	t.Helper()
	if err := os.WriteFile(path, constModelBytes(input, inputDims, outputs), 0o640); err != nil {
		t.Fatalf("detecttest: writing the model: %v", err)
	}
}

// FinderFace is a face the model written by WriteFaceFinder always
// "finds": a box in pixels of the finder's 640x640 input, with the
// five landmarks where they lie in a face of that box.
type FinderFace struct {
	X, Y, W, H float64
	Score      float32
}

// Landmarks returns the face's five landmarks in pixels of the
// finder's input.
func (f FinderFace) Landmarks() [5][2]float64 {
	var out [5][2]float64
	for i, p := range faceTemplate {
		out[i] = [2]float64{f.X + p[0]/FaceEmbedderInput*f.W, f.Y + p[1]/FaceEmbedderInput*f.H}
	}
	return out
}

// FaceFinderOutputs returns the twelve outputs of the face finder, in
// the real model's names and shapes, holding the given faces and
// nothing else. Each face is put in the cell of the middle scale
// (stride 16) its centre lies in.
func FaceFinderOutputs(faces ...FinderFace) []ConstOutput {
	var outs []ConstOutput
	byName := map[string]*ConstOutput{}
	for _, kind := range []struct {
		name string
		per  int64
	}{{"cls", 1}, {"obj", 1}, {"bbox", 4}, {"kps", 10}} {
		for _, s := range []int64{8, 16, 32} {
			n := (FaceFinderInput / s) * (FaceFinderInput / s)
			outs = append(outs, ConstOutput{
				Name:   fmt.Sprintf("%s_%d", kind.name, s),
				Dims:   []int64{1, n, kind.per},
				Values: map[int]float32{},
			})
		}
	}
	for i := range outs {
		byName[outs[i].Name] = &outs[i]
	}
	const s = 16
	cols := FaceFinderInput / s
	for _, f := range faces {
		cx, cy := f.X+f.W/2, f.Y+f.H/2
		c, r := int(cx/s), int(cy/s)
		idx := r*cols + c
		// The finder's score is the square root of cls times obj.
		byName["cls_16"].Values[idx] = f.Score
		byName["obj_16"].Values[idx] = f.Score
		bbox := byName["bbox_16"].Values
		bbox[idx*4] = float32(cx/s - float64(c))
		bbox[idx*4+1] = float32(cy/s - float64(r))
		bbox[idx*4+2] = float32(math.Log(f.W / s))
		bbox[idx*4+3] = float32(math.Log(f.H / s))
		kps := byName["kps_16"].Values
		for k, p := range f.Landmarks() {
			kps[idx*10+2*k] = float32(p[0]/s - float64(c))
			kps[idx*10+2*k+1] = float32(p[1]/s - float64(r))
		}
	}
	return outs
}

// WriteFaceFinder writes a model with the face finder's input and
// outputs (input "input" float32 [1,3,640,640]; cls_8 ... kps_32) that
// finds the given faces in every picture.
func WriteFaceFinder(t testing.TB, path string, faces ...FinderFace) {
	t.Helper()
	WriteConstModel(t, path, "input", []int64{1, 3, FaceFinderInput, FaceFinderInput}, FaceFinderOutputs(faces...))
}

// FaceEmbedding returns the numbers the model written by
// WriteFaceEmbedder gives for every face: 1, 2, 3 ... size.
func FaceEmbedding(size int) []float32 {
	out := make([]float32, size)
	for i := range out {
		out[i] = float32(i + 1)
	}
	return out
}

// WriteFaceEmbedder writes a model with the face embedder's input
// (input "data" float32 [1,3,112,112]) and one output "fc1" of
// [1,size] holding FaceEmbedding(size). The real model's size is
// FaceEmbeddingSize; another size makes a file the worker must refuse.
func WriteFaceEmbedder(t testing.TB, path string, size int) {
	t.Helper()
	values := map[int]float32{}
	for i, v := range FaceEmbedding(size) {
		values[i] = v
	}
	WriteConstModel(t, path, "data", []int64{1, 3, FaceEmbedderInput, FaceEmbedderInput},
		[]ConstOutput{{Name: "fc1", Dims: []int64{1, int64(size)}, Values: values}})
}
