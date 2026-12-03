// Package modellib is the recorder's model library: a fixed list of
// downloads (a detection runtime, a detector, a speech engine, a voice,
// the face models and the speech understanding models), each fetched from where its makers publish it, checked
// against a pinned SHA-256 and unpacked under the data directory.
package modellib

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/bluenviron/mediamtx/internal/defs"
)

// Well-known ids.
const (
	IDOnnxRuntime  = "onnxruntime"
	IDDetector     = "yolo26n"
	IDSpeechEngine = "sherpa-tts"
	IDVoice        = "voice-en-us-ryan"
	IDFace         = "face"
	IDSpeech       = "speech-en"
)

// Errors of the library.
var (
	ErrUnknown     = errors.New("there is no such model")
	ErrUnsupported = errors.New("there is no build of this for this recorder's processor")
	ErrBusy        = errors.New("it is still downloading")
	// ErrStopped is an install cut short because the library was
	// closed. It is not an outcome: the install starts again when it is
	// next asked for.
	ErrStopped  = errors.New("the recorder is shutting down")
	ErrChecksum = errors.New("the downloaded file is not the one this recorder expects")
)

// Unpack says how a download becomes files.
type Unpack string

// Ways to unpack a download.
const (
	UnpackNone   Unpack = ""
	UnpackZip    Unpack = "zip"
	UnpackTarBz2 Unpack = "tar.bz2"
)

// PlatformAny is the key of a file that fits every processor.
const PlatformAny = "any"

// File is one download of an entry.
type File struct {
	URL, SHA256 string
	Size        int64
	Unpack      Unpack
	// Member is, for a zip, the one member taken.
	Member string
	// As is, for none and zip, the file name written.
	As string
	// Strip is, for a tar, the number of leading path parts dropped.
	Strip int
	// Keep is, for a tar: after stripping, a member is kept if it
	// equals an item or lies under an item ending in "/". Empty keeps
	// all.
	Keep []string
	// With holds further downloads of the same entry. Each is fetched
	// and checked against its own SHA-256 and unpacked into the same
	// folder; the entry is installed only when all of them are. A
	// file listed here has no With of its own.
	With []File
}

// all returns the file and the ones that come with it, in order.
func (f File) all() []File {
	return append([]File{f}, f.With...)
}

// TotalSize is the size of the download and of the ones that come with
// it.
func (f File) TotalSize() int64 {
	n := f.Size
	for _, w := range f.With {
		n += w.Size
	}
	return n
}

// Entry is one thing the library can install.
type Entry struct {
	ID, Name, Summary, Version, Source, License string
	Kind                                        defs.ModelKind
	// Files is keyed by "linux/amd64", "linux/arm64" or "any".
	Files map[string]File
	// Labels and InputSize describe a detector.
	Labels    []string
	InputSize int
}

// cocoLabels are the 80 classes of the COCO data set, index 0 to 79.
var cocoLabels = []string{
	"person", "bicycle", "car", "motorcycle", "airplane", "bus", "train", "truck", "boat",
	"traffic light", "fire hydrant", "stop sign", "parking meter", "bench", "bird", "cat", "dog",
	"horse", "sheep", "cow", "elephant", "bear", "zebra", "giraffe", "backpack", "umbrella",
	"handbag", "tie", "suitcase", "frisbee", "skis", "snowboard", "sports ball", "kite",
	"baseball bat", "baseball glove", "skateboard", "surfboard", "tennis racket", "bottle",
	"wine glass", "cup", "fork", "knife", "spoon", "bowl", "banana", "apple", "sandwich", "orange",
	"broccoli", "carrot", "hot dog", "pizza", "donut", "cake", "chair", "couch", "potted plant",
	"bed", "dining table", "toilet", "tv", "laptop", "mouse", "remote", "keyboard", "cell phone",
	"microwave", "oven", "toaster", "sink", "refrigerator", "book", "clock", "vase", "scissors",
	"teddy bear", "hair drier", "toothbrush",
}

// Builtin returns the catalog compiled into the recorder. The values
// were read from the hosts' own metadata on 2026-12-02 (the face
// models' and the speech understanding models' on 2026-12-03).
func Builtin() []Entry {
	const ortMember = "onnxruntime/capi/libonnxruntime.so.1.31.0"
	sherpaKeep := []string{"bin/sherpa-onnx-offline-tts", "lib/"}
	return []Entry{
		{
			ID:   IDOnnxRuntime,
			Kind: defs.ModelKindRuntime,
			Name: "Detection engine (ONNX Runtime)",
			Summary: "The program that runs the object detector on this recorder's processor. It finds " +
				"nothing by itself: local detection needs it and the object detector together.",
			Version: "1.31.0",
			License: "MIT",
			Source:  "https://pypi.org/project/onnxruntime/1.31.0/",
			Files: map[string]File{
				"linux/amd64": {
					URL: "https://files.pythonhosted.org/packages/a6/72/" +
						"6c57163b63b5343853d7f0619c4f424a6e53ee762d7263667ff004bfede1/" +
						"onnxruntime-1.31.0-cp311-cp311-manylinux_2_28_x86_64.whl",
					SHA256: "d4092b78fc5bab77ce6522393098cdb2535423045ecdcff15cc0d022162d6b66",
					Size:   23753636,
					Unpack: UnpackZip,
					Member: ortMember,
					As:     runtimeLibName,
				},
				"linux/arm64": {
					URL: "https://files.pythonhosted.org/packages/44/86/" +
						"e57025ab9c1eb83b6e686c92507fa6b7156d9d375e197a6c3a2afc05a1e2/" +
						"onnxruntime-1.31.0-cp311-cp311-manylinux_2_28_aarch64.whl",
					SHA256: "37c7dfe398550afdf9670a29315dbb88e49d8afc473ffaf1f410376efbb9c80a",
					Size:   21413529,
					Unpack: UnpackZip,
					Member: ortMember,
					As:     runtimeLibName,
				},
			},
		},
		{
			ID:   IDDetector,
			Kind: defs.ModelKindDetector,
			Name: "Object detector (YOLO26n)",
			Summary: "Looks at a picture and says what is in it: people, vehicles, animals and about " +
				"sixty everyday things such as bags, bottles and chairs. Local detection uses it on every camera.",
			Version: "a8dc7e1",
			License: "AGPL-3.0",
			Source:  "https://huggingface.co/onnx-community/yolo26n-ONNX",
			Files: map[string]File{
				PlatformAny: {
					URL: "https://huggingface.co/onnx-community/yolo26n-ONNX/resolve/" +
						"a8dc7e14743e1cea8ccd493bd99b4c2827de1acf/onnx/model.onnx",
					SHA256: "cda08d9440217e243e075ee839f40383c59b3f973e493f9f6c7452922a69436e",
					Size:   9890454,
					Unpack: UnpackNone,
					As:     detectorModelName,
				},
			},
			Labels:    append([]string(nil), cocoLabels...),
			InputSize: 640,
		},
		{
			ID:   IDSpeechEngine,
			Kind: defs.ModelKindRuntime,
			Name: "Speech engine (sherpa-onnx)",
			Summary: "The program that turns text into speech on this recorder. It needs a voice, below. " +
				"Used when the assistant speaks through a camera.",
			Version: "1.13.8",
			License: "Apache-2.0",
			Source:  "https://github.com/k2-fsa/sherpa-onnx/releases/tag/v1.13.8",
			Files: map[string]File{
				"linux/amd64": {
					URL: "https://github.com/k2-fsa/sherpa-onnx/releases/download/v1.13.8/" +
						"sherpa-onnx-v1.13.8-linux-x64-shared.tar.bz2",
					SHA256: "c0bdb7907d3a74bba1d55d22bf4d9fa75586cf1530614ebe88a27b9118e015c4",
					Size:   28156791,
					Unpack: UnpackTarBz2,
					Strip:  1,
					Keep:   sherpaKeep,
				},
				"linux/arm64": {
					URL: "https://github.com/k2-fsa/sherpa-onnx/releases/download/v1.13.8/" +
						"sherpa-onnx-v1.13.8-linux-aarch64-shared-cpu.tar.bz2",
					SHA256: "4e3734f82bc1379fd91f219f5869c7e9d03b7a4f7561907d8abca4849c51a789",
					Size:   28091778,
					Unpack: UnpackTarBz2,
					Strip:  1,
					Keep:   sherpaKeep,
				},
			},
		},
		{
			ID:   IDVoice,
			Kind: defs.ModelKindVoice,
			Name: "Voice: Ryan (US English)",
			Summary: "The voice the assistant speaks with through a camera's loudspeaker. English. " +
				"It needs the speech engine.",
			Version: "2025-12-02",
			License: "MIT (Piper voice)",
			Source:  "https://github.com/k2-fsa/sherpa-onnx/releases/tag/tts-models",
			Files: map[string]File{
				PlatformAny: {
					URL: "https://github.com/k2-fsa/sherpa-onnx/releases/download/tts-models/" +
						"vits-piper-en_US-ryan-medium.tar.bz2",
					SHA256: "c546af78b6395b4e7c4ce1ed899438b64426a362f5d4ec5fecd090ded9ad7505",
					Size:   67213100,
					Unpack: UnpackTarBz2,
					Strip:  1,
				},
			},
		},
		{
			ID:   IDFace,
			Kind: defs.ModelKindFace,
			Name: "Face recognition (YuNet + SFace)",
			Summary: "Finds faces when a person is detected and compares them with the people you added in " +
				"Memory. Runs on this recorder; nothing is sent anywhere.",
			Version: "2023mar-2021dec",
			License: "MIT (YuNet), Apache-2.0 (SFace)",
			Source:  "https://huggingface.co/opencv",
			Files: map[string]File{
				PlatformAny: {
					URL: "https://huggingface.co/opencv/face_detection_yunet/resolve/" +
						"3cc26e7f1014a5ee5d74a42acee58bafc9d0a310/face_detection_yunet_2023mar.onnx",
					SHA256: "8f2383e4dd3cfbb4553ea8718107fc0423210dc964f9f4280604804ed2552fa4",
					Size:   232589,
					Unpack: UnpackNone,
					As:     faceFinderName,
					With: []File{{
						URL: "https://huggingface.co/opencv/face_recognition_sface/resolve/" +
							"3d7082438a6e4551e840c9b2bb60b71e8da4b524/face_recognition_sface_2021dec.onnx",
						SHA256: "0ba9fbfa01b5270c96627c4ef784da859931e02f04419c829e83484087c34e79",
						Size:   38696353,
						Unpack: UnpackNone,
						As:     faceEmbedderName,
					}},
				},
			},
		},
		{
			ID:   IDSpeech,
			Kind: defs.ModelKindSpeech,
			Name: "Speech understanding (Moonshine base, English)",
			Summary: "Lets the assistant hold a short spoken conversation at a doorbell: it hears what a " +
				"visitor says and answers through the camera's loudspeaker. Installing this switches " +
				"doorbell conversations on, and removing it switches them off. It runs on this recorder: " +
				"the sound never leaves it, and only the words go to the AI provider you connected. English only.",
			Version: "2026-02-27",
			License: "MIT (Moonshine), MIT (Silero VAD)",
			Source:  "https://github.com/k2-fsa/sherpa-onnx/releases/tag/asr-models",
			Files: map[string]File{
				PlatformAny: {
					URL: "https://github.com/k2-fsa/sherpa-onnx/releases/download/asr-models/" +
						"sherpa-onnx-moonshine-base-en-quantized-2026-02-27.tar.bz2",
					SHA256: "43232c1d13013d37317163baec3135bd771a186a4356f28c889bab453bb0e891",
					Size:   111266225,
					Unpack: UnpackTarBz2,
					Strip:  1,
					Keep:   []string{speechEncoderName, speechDecoderName, speechTokensName},
					With: []File{{
						URL: "https://huggingface.co/onnx-community/silero-vad/resolve/" +
							"e71cae966052b992a7eca6b17738916ce0eca4ec/onnx/model.onnx",
						SHA256: "a4a068cd6cf1ea8355b84327595838ca748ec29a25bc91fc82e6c299ccdc5808",
						Size:   2243022,
						Unpack: UnpackNone,
						As:     speechVADName,
					}},
				},
			},
		},
	}
}

// Platform is runtime.GOOS + "/" + runtime.GOARCH.
func Platform() string {
	return runtime.GOOS + "/" + runtime.GOARCH
}

// Supported reports whether this machine is one the catalog has builds
// for (linux/amd64, linux/arm64).
func Supported() bool {
	switch Platform() {
	case "linux/amd64", "linux/arm64":
		return true
	}
	return false
}

// Names inside installed folders.
const (
	runtimeLibName    = "libonnxruntime.so"
	detectorModelName = "model.onnx"
	faceFinderName    = "face_detection_yunet_2023mar.onnx"
	faceEmbedderName  = "face_recognition_sface_2021dec.onnx"
	speechEngineName  = "sherpa-onnx-offline-tts"
	voiceTokensName   = "tokens.txt"
	voiceDataName     = "espeak-ng-data"
	speechEncoderName = "encoder_model.ort"
	speechDecoderName = "decoder_model_merged.ort"
	speechTokensName  = "tokens.txt"
	speechVADName     = "silero_vad.onnx"
	manifestName      = "manifest.json"
)

// searchDepth is how many levels under an installed folder the speech
// files are looked for.
const searchDepth = 3

// RuntimeLib is where the ONNX Runtime library is inside its installed
// folder.
func RuntimeLib(dir string) string {
	return filepath.Join(dir, runtimeLibName)
}

// DetectorModel is where the detector's model file is inside its
// installed folder.
func DetectorModel(dir string) string {
	return filepath.Join(dir, detectorModelName)
}

// FaceFinderModel is where the face finder's model file (YuNet) is
// inside the face entry's installed folder.
func FaceFinderModel(dir string) string {
	return filepath.Join(dir, faceFinderName)
}

// FaceEmbedderModel is where the model that describes a face (SFace)
// is inside the face entry's installed folder.
func FaceEmbedderModel(dir string) string {
	return filepath.Join(dir, faceEmbedderName)
}

// found is one file or folder met while searching an installed folder.
type found struct {
	path  string
	isDir bool
}

// search lists what lies under dir, at most searchDepth levels deep, in
// a fixed order. It does not look inside the voice's data folder, which
// holds hundreds of files and nothing that is searched for.
func search(dir string) ([]found, error) {
	var out []found
	var walk func(d string, depth int) error
	walk = func(d string, depth int) error {
		entries, err := os.ReadDir(d)
		if err != nil {
			return err
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		for _, e := range entries {
			p := filepath.Join(d, e.Name())
			isDir := e.IsDir()
			if e.Type()&fs.ModeSymlink != 0 {
				st, err := os.Stat(p)
				if err != nil {
					continue
				}
				isDir = st.IsDir()
			}
			out = append(out, found{path: p, isDir: isDir})
			if isDir && depth < searchDepth && e.Name() != voiceDataName {
				if err := walk(p, depth+1); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := walk(dir, 1); err != nil {
		return nil, err
	}
	return out, nil
}

// SpeechEngine finds the speech program and the folder of its shared
// libraries inside the engine's installed folder.
func SpeechEngine(dir string) (bin, libDir string, err error) {
	all, err := search(dir)
	if err != nil {
		return "", "", fmt.Errorf("the speech engine's folder cannot be read: %w", err)
	}
	for _, f := range all {
		if !f.isDir && filepath.Base(f.path) == speechEngineName {
			bin = f.path
			break
		}
	}
	if bin == "" {
		return "", "", fmt.Errorf("the speech engine's program %s is missing from %s", speechEngineName, dir)
	}
	// The libraries sit beside the program's folder (bin/ and lib/).
	beside := filepath.Join(filepath.Dir(filepath.Dir(bin)), "lib")
	if st, statErr := os.Stat(beside); statErr == nil && st.IsDir() {
		return bin, beside, nil
	}
	for _, f := range all {
		if f.isDir && filepath.Base(f.path) == "lib" {
			return bin, f.path, nil
		}
	}
	return "", "", fmt.Errorf("the speech engine's lib folder is missing from %s", dir)
}

// VoiceFiles finds the voice's model (the one *.onnx file), its
// tokens.txt and its espeak-ng-data folder inside the voice's installed
// folder.
func VoiceFiles(dir string) (model, tokens, dataDir string, err error) {
	all, err := search(dir)
	if err != nil {
		return "", "", "", fmt.Errorf("the voice's folder cannot be read: %w", err)
	}
	for _, f := range all {
		name := filepath.Base(f.path)
		switch {
		case !f.isDir && model == "" && strings.HasSuffix(name, ".onnx"):
			model = f.path
		case !f.isDir && tokens == "" && name == voiceTokensName:
			tokens = f.path
		case f.isDir && dataDir == "" && name == voiceDataName:
			dataDir = f.path
		}
	}
	switch {
	case model == "":
		return "", "", "", fmt.Errorf("the voice's model file (*.onnx) is missing from %s", dir)
	case tokens == "":
		return "", "", "", fmt.Errorf("the voice's %s is missing from %s", voiceTokensName, dir)
	case dataDir == "":
		return "", "", "", fmt.Errorf("the voice's %s folder is missing from %s", voiceDataName, dir)
	}
	return model, tokens, dataDir, nil
}

// SpeechFiles finds the files of an installed speech entry. The error is
// one plain sentence naming what is missing.
func SpeechFiles(dir string) (encoder, decoder, tokens, vad string, err error) {
	parts := []struct {
		name, what string
		path       *string
	}{
		{speechEncoderName, "The speech model's encoder", &encoder},
		{speechDecoderName, "The speech model's decoder", &decoder},
		{speechTokensName, "The speech model's token list", &tokens},
		{speechVADName, "The voice-activity file", &vad},
	}
	for _, p := range parts {
		path := filepath.Join(dir, p.name)
		st, statErr := os.Stat(path)
		if statErr != nil || !st.Mode().IsRegular() {
			return "", "", "", "", fmt.Errorf("%s (%s) is missing from the installed speech model.", p.what, p.name) //nolint:revive,staticcheck
		}
		*p.path = path
	}
	return encoder, decoder, tokens, vad, nil
}
