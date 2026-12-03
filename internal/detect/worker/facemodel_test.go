package worker

import (
	"encoding/json"
	"image/color"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bluenviron/mediamtx/internal/detect/detecttest"
	"github.com/bluenviron/mediamtx/internal/detect/proto"
)

// These tests run the real ONNX Runtime on small face model files
// written on the spot. They skip where there is no runtime library, as
// the other tests of the worker do. No real face model is ever used.

// theFace is the face the test finder finds in every picture, in
// pixels of its 640x640 input.
var theFace = detecttest.FinderFace{X: 200, Y: 120, W: 96, H: 120, Score: 0.9}

// faceConfig is testConfig with the two face model files, written by
// write into dir.
func faceConfig(t *testing.T, write func(finder, embedder string)) proto.Config {
	t.Helper()
	cfg := testConfig(t)
	dir := t.TempDir()
	cfg.FaceFinder = filepath.Join(dir, "face_detection_yunet_2023mar.onnx")
	cfg.FaceEmbedder = filepath.Join(dir, "face_recognition_sface_2021dec.onnx")
	write(cfg.FaceFinder, cfg.FaceEmbedder)
	return cfg
}

func goodFaceFiles(t *testing.T) func(finder, embedder string) {
	return func(finder, embedder string) {
		detecttest.WriteFaceFinder(t, finder, theFace)
		detecttest.WriteFaceEmbedder(t, embedder, detecttest.FaceEmbeddingSize)
	}
}

// start starts a worker with cfg and returns it with its Ready.
func start(t *testing.T, cfg proto.Config) (*run, proto.Ready) {
	t.Helper()
	r := startWorker(t)
	if err := r.w.JSON(proto.MsgConfig, cfg); err != nil {
		t.Fatal(err)
	}
	m := r.next()
	if m.typ != proto.MsgReady {
		t.Fatalf("first message has type %d (%s), want ready", m.typ, m.p)
	}
	var rd proto.Ready
	if err := json.Unmarshal(m.p, &rd); err != nil {
		t.Fatal(err)
	}
	return r, rd
}

// faces sends a faces request and returns the answer.
func (r *run) faces(req proto.FacesRequest, jpeg []byte) proto.FaceResult {
	r.t.Helper()
	if err := r.w.Faces(req, jpeg); err != nil {
		r.t.Fatal(err)
	}
	for {
		m := r.next()
		if m.typ != proto.MsgFaceResult {
			continue
		}
		var res proto.FaceResult
		if err := json.Unmarshal(m.p, &res); err != nil {
			r.t.Fatalf("%v in %s", err, m.p)
		}
		return res
	}
}

func TestOpenFacesChecksTheFiles(t *testing.T) {
	cfg := faceConfig(t, goodFaceFiles(t))
	det, err := openDetector(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer det.close()

	// The right shapes load and run.
	fs, err := openFaces(cfg)
	if err != nil {
		t.Fatalf("the right shapes: %v", err)
	}
	out, err := fs.find(faceInput())
	if err != nil {
		t.Fatal(err)
	}
	if err := checkYuNet(out, faceFinderSize, faceFinderSize); err != nil {
		t.Fatal(err)
	}
	if faces := decodeYuNet(out, faceFinderSize, faceFinderSize, faceMinScore, faceNMSIoU); len(faces) != 1 ||
		!within(faces[0].box[0], theFace.X, 0.01) || !within(faces[0].box[3], theFace.H, 0.01) {
		t.Errorf("the finder's outputs decode to %+v, want the one face written into the file", faces)
	}
	emb, err := fs.embed(make([]float32, 3*faceAlignedSize*faceAlignedSize))
	if err != nil || len(emb) != 128 || emb[0] != 1 || emb[127] != 128 {
		t.Errorf("embed = %v numbers, %v", len(emb), err)
	}
	fs.close()
	fs.close() // twice is harmless

	dir := t.TempDir()
	path := func(name string) string { return filepath.Join(dir, name) }
	// A finder without cls_8.
	var noCls []detecttest.ConstOutput
	for _, o := range detecttest.FaceFinderOutputs() {
		if o.Name != "cls_8" {
			noCls = append(noCls, o)
		}
	}
	detecttest.WriteConstModel(t, path("no-cls.onnx"), "input", []int64{1, 3, 640, 640}, noCls)
	// A finder for pictures of 320x320.
	detecttest.WriteConstModel(t, path("small.onnx"), "input", []int64{1, 3, 320, 320}, detecttest.FaceFinderOutputs())
	// Some other model altogether.
	detecttest.WriteConstModel(t, path("other.onnx"), "images", []int64{1, 3, 640, 640}, []detecttest.ConstOutput{
		{Name: "scores", Dims: []int64{1, 100}}, {Name: "boxes", Dims: []int64{1, 100, 4}},
	})
	// An embedder that gives 64 numbers, and one for larger pictures.
	detecttest.WriteFaceEmbedder(t, path("64.onnx"), 64)
	detecttest.WriteConstModel(t, path("160.onnx"), "data", []int64{1, 3, 160, 160},
		[]detecttest.ConstOutput{{Name: "fc1", Dims: []int64{1, 128}}})
	if err := os.WriteFile(path("broken.onnx"), []byte("this is not a model"), 0o640); err != nil {
		t.Fatal(err)
	}

	const notFinder = "The face finder file is not the model this recorder expects: "
	const notEmbedder = "The face recognition file is not the model this recorder expects: "
	cases := []struct {
		name   string
		change func(c *proto.Config)
		want   string
		prefix bool
	}{
		{"no cls_8", func(c *proto.Config) { c.FaceFinder = path("no-cls.onnx") },
			notFinder + "it has no output named cls_8 (it has: bbox_16, bbox_32, bbox_8, cls_16, cls_32, kps_16, kps_32, kps_8, obj_16, obj_32, obj_8).", false},
		{"another model", func(c *proto.Config) { c.FaceFinder = path("other.onnx") },
			notFinder + "it has no output named cls_8 (it has: boxes, scores).", false},
		{"wrong input size", func(c *proto.Config) { c.FaceFinder = path("small.onnx") },
			notFinder + "its input is [1 3 320 320], not [1 3 640 640].", false},
		{"64 numbers", func(c *proto.Config) { c.FaceEmbedder = path("64.onnx") },
			notEmbedder + "its output is [1 64], which is 64 numbers and not the 128 expected.", false},
		{"embedder input", func(c *proto.Config) { c.FaceEmbedder = path("160.onnx") },
			notEmbedder + "its input is [1 3 160 160], not [1 3 112 112].", false},
		{"the files swapped", func(c *proto.Config) { c.FaceFinder, c.FaceEmbedder = c.FaceEmbedder, c.FaceFinder },
			notFinder + "its input is [1 3 112 112], not [1 3 640 640].", false},
		{"broken finder", func(c *proto.Config) { c.FaceFinder = path("broken.onnx") },
			"The face finder file could not be opened: ", true},
		{"broken embedder", func(c *proto.Config) { c.FaceEmbedder = path("broken.onnx") },
			"The face recognition file could not be opened: ", true},
		{"missing finder", func(c *proto.Config) { c.FaceFinder = path("nowhere.onnx") },
			"The face finder file is missing (", true},
		{"missing embedder", func(c *proto.Config) { c.FaceEmbedder = path("nowhere.onnx") },
			"The face recognition file is missing (", true},
		{"only one file named", func(c *proto.Config) { c.FaceEmbedder = "" },
			"Face recognition needs both of its model files.", false},
	}
	for _, c := range cases {
		bad := cfg
		c.change(&bad)
		fs, err := openFaces(bad)
		if err == nil {
			fs.close()
			t.Errorf("%s: it loaded", c.name)
			continue
		}
		if got := err.Error(); (c.prefix && !strings.HasPrefix(got, c.want)) || (!c.prefix && got != c.want) {
			t.Errorf("%s: %q\nwant %q", c.name, got, c.want)
		}
	}

	// After all those refusals the right files still load: nothing of
	// a failed try is left in the runtime.
	fs, err = openFaces(cfg)
	if err != nil {
		t.Fatalf("the right shapes, afterwards: %v", err)
	}
	fs.close()
}

func TestWorkerAnswersAFacesRequest(t *testing.T) {
	r, rd := start(t, faceConfig(t, goodFaceFiles(t)))
	if !rd.Faces || rd.FaceError != "" || rd.Version != proto.Version || rd.Layout != "rows6" {
		t.Fatalf("ready = %+v, want faces on", rd)
	}

	// 1280x960 is seen by the finder at half its size.
	pic := jpegOf(t, uniform(1280, 960, color.RGBA{120, 90, 60, 255}))
	res := r.faces(proto.FacesRequest{ID: 9}, pic)
	if res.ID != 9 || res.Error != "" || res.Width != 1280 || res.Height != 960 || len(res.Faces) != 1 {
		t.Fatalf("result = %+v", res)
	}
	f := res.Faces[0]
	want := [4]float64{theFace.X * 2 / 1280, theFace.Y * 2 / 960, theFace.W * 2 / 1280, theFace.H * 2 / 960}
	for i := range want {
		if !within(f.Box[i], want[i], 1e-3) {
			t.Errorf("box = %v, want %v", f.Box, want)
			break
		}
	}
	if !within(f.Score, 0.9, 1e-4) {
		t.Errorf("score = %v, want 0.9", f.Score)
	}
	for k, p := range theFace.Landmarks() {
		if !within(f.Landmarks[k][0], p[0]*2/1280, 1e-3) || !within(f.Landmarks[k][1], p[1]*2/960, 1e-3) {
			t.Errorf("landmark %d = %v", k, f.Landmarks[k])
		}
	}
	// The embedder's 1, 2 ... 128, scaled to length one.
	raw := detecttest.FaceEmbedding(128)
	norm := length(raw)
	if len(f.Embedding) != 128 || !within(length(f.Embedding), 1, 1e-5) {
		t.Fatalf("the embedding has %d numbers of length %v", len(f.Embedding), length(f.Embedding))
	}
	for i, v := range f.Embedding {
		if !within(float64(v), float64(raw[i])/norm, 1e-6) {
			t.Fatalf("embedding[%d] = %v, want %v", i, v, float64(raw[i])/norm)
		}
	}

	// A region: the finder sees that part alone, at its own size.
	res = r.faces(proto.FacesRequest{ID: 10, Regions: [][4]float64{{0.5, 0.25, 0.5, 0.5}}}, pic)
	if res.ID != 10 || res.Error != "" || len(res.Faces) != 1 {
		t.Fatalf("result with a region = %+v", res)
	}
	if b := res.Faces[0].Box; !within(b[0], (640+theFace.X)/1280, 1e-3) || !within(b[1], (240+theFace.Y)/960, 1e-3) ||
		!within(b[2], theFace.W/1280, 1e-3) {
		t.Errorf("box in a region = %v", b)
	}

	// A picture that is none is an error in the answer, and the worker
	// goes on.
	res = r.faces(proto.FacesRequest{ID: 11}, []byte("not a picture"))
	if res.ID != 11 || res.Error != "The picture could not be read: it is not a JPEG the recorder can open." || len(res.Faces) != 0 {
		t.Errorf("not a picture: %+v", res)
	}
	res = r.faces(proto.FacesRequest{ID: 12}, pic)
	if res.ID != 12 || res.Error != "" || len(res.Faces) != 1 {
		t.Errorf("after a bad picture: %+v", res)
	}

	// Detection goes on beside it.
	r.open(1, "mpeg4", false)
	r.send(detecttest.Video(t, 1, t0, 10, 20, "blue")...)
	msgs, code := r.end()
	if code != 0 {
		t.Fatalf("exit status %d; the worker said: %s", code, r.stderr.String())
	}
	results, _ := split(t, msgs)
	cars := 0
	for _, res := range results {
		if _, ok := find(res.Detections, "car"); ok {
			cars++
		}
	}
	if cars == 0 {
		t.Error("detection found nothing while face recognition was on")
	}
}

// A face file that cannot be used never stops detection: the worker
// says so in Ready and carries on.
func TestBrokenFaceFileLeavesDetectionWorking(t *testing.T) {
	cases := []struct {
		name  string
		write func(t *testing.T) func(finder, embedder string)
		want  string
	}{
		{"not a model", func(t *testing.T) func(string, string) {
			return func(finder, embedder string) {
				if err := os.WriteFile(finder, []byte("this is not a model"), 0o640); err != nil {
					t.Fatal(err)
				}
				detecttest.WriteFaceEmbedder(t, embedder, detecttest.FaceEmbeddingSize)
			}
		}, "The face finder file could not be opened: "},
		{"the wrong model", func(t *testing.T) func(string, string) {
			return func(finder, embedder string) {
				detecttest.WriteFaceFinder(t, finder, theFace)
				detecttest.WriteFaceEmbedder(t, embedder, 64)
			}
		}, "The face recognition file is not the model this recorder expects: its output is [1 64], which is 64 numbers and not the 128 expected."},
		{"missing", func(t *testing.T) func(string, string) {
			return func(_, embedder string) {
				detecttest.WriteFaceEmbedder(t, embedder, detecttest.FaceEmbeddingSize)
			}
		}, "The face finder file is missing ("},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r, rd := start(t, faceConfig(t, c.write(t)))
			if rd.Faces || !strings.HasPrefix(rd.FaceError, c.want) {
				t.Fatalf("ready = %+v, want faces off with %q", rd, c.want)
			}
			if rd.Version != proto.Version || rd.Input != [2]int{320, 320} || rd.Layout != "rows6" {
				t.Fatalf("ready = %+v: detection is not as it is without face files", rd)
			}
			// A faces request is answered, with a sentence.
			res := r.faces(proto.FacesRequest{ID: 3}, jpegOf(t, uniform(64, 64, color.RGBA{1, 2, 3, 255})))
			if res.ID != 3 || res.Error != "Face recognition is not running in the detection worker." || len(res.Faces) != 0 {
				t.Errorf("faces request = %+v", res)
			}
			// And detection works.
			r.open(1, "mpeg4", false)
			r.send(detecttest.Video(t, 1, t0, 10, 20, "blue")...)
			msgs, code := r.end()
			if code != 0 {
				t.Fatalf("exit status %d; the worker said: %s", code, r.stderr.String())
			}
			results, _ := split(t, msgs)
			cars := 0
			for _, res := range results {
				if _, ok := find(res.Detections, "car"); ok {
					cars++
				}
			}
			if cars == 0 {
				t.Error("detection found nothing with a face file that cannot be used")
			}
		})
	}
}

// Without face files in the configuration the worker is as it was:
// faces off, no error, and a faces request is answered with a sentence.
func TestNoFaceFilesConfigured(t *testing.T) {
	r, rd := start(t, testConfig(t))
	if rd.Faces || rd.FaceError != "" {
		t.Fatalf("ready = %+v, want faces off without an error", rd)
	}
	res := r.faces(proto.FacesRequest{ID: 1}, []byte{0xff, 0xd8})
	if res.Error != "Face recognition is not running in the detection worker." {
		t.Errorf("faces request = %+v", res)
	}
	if _, code := r.end(); code != 0 {
		t.Errorf("exit status %d", code)
	}
}
