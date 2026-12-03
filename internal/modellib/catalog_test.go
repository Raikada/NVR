package modellib

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/labels"
)

// The words a person reads on the Models list. They are pinned so a
// change to them is a decision.
func TestBuiltinNamesAndSummaries(t *testing.T) {
	want := map[string][2]string{
		IDOnnxRuntime: {
			"Detection engine (ONNX Runtime)",
			"The program that runs the object detector on this recorder's processor. It finds nothing by itself: " +
				"local detection needs it and the object detector together.",
		},
		IDDetector: {
			"Object detector (YOLO26n)",
			"Looks at a picture and says what is in it: people, vehicles, animals and about sixty everyday things " +
				"such as bags, bottles and chairs. Local detection uses it on every camera.",
		},
		IDSpeechEngine: {
			"Speech engine (sherpa-onnx)",
			"The program that turns text into speech on this recorder. It needs a voice, below. " +
				"Used when the assistant speaks through a camera.",
		},
		IDVoice: {
			"Voice: Ryan (US English)",
			"The voice the assistant speaks with through a camera's loudspeaker. English. It needs the speech engine.",
		},
		IDFace: {
			"Face recognition (YuNet + SFace)",
			"Finds faces when a person is detected and compares them with the people you added in Memory. " +
				"Runs on this recorder; nothing is sent anywhere.",
		},
		IDSpeech: {
			"Speech understanding (Moonshine base, English)",
			"Lets the assistant hold a short spoken conversation at a doorbell: it hears what a visitor says and " +
				"answers through the camera's loudspeaker. Installing this switches doorbell conversations on, " +
				"and removing it switches them off. It runs on this recorder: the sound never leaves it, and " +
				"only the words go to the AI provider you connected. English only.",
		},
	}
	entries := Builtin()
	if len(entries) != len(want) {
		t.Fatalf("the catalog has %d entries, want %d", len(entries), len(want))
	}
	for _, e := range entries {
		w, ok := want[e.ID]
		if !ok {
			t.Errorf("an entry nobody expects: %s", e.ID)
			continue
		}
		if e.Name != w[0] {
			t.Errorf("%s: name %q, want %q", e.ID, e.Name, w[0])
		}
		if e.Summary != w[1] {
			t.Errorf("%s: summary %q, want %q", e.ID, e.Summary, w[1])
		}
	}
}

// The detector's labels and the recorder's table of what they mean
// (package labels) are the same 80 words in the same order.
func TestDetectorLabelsAreTheLabelsTable(t *testing.T) {
	var detector *Entry
	for _, e := range Builtin() {
		if e.ID == IDDetector {
			e := e
			detector = &e
		}
	}
	if detector == nil {
		t.Fatal("the catalog has no detector")
	}
	all := labels.All()
	if len(detector.Labels) != 80 || len(all) != 80 {
		t.Fatalf("the detector has %d labels and the table %d, want 80 and 80", len(detector.Labels), len(all))
	}
	for i, l := range detector.Labels {
		if all[i].Label != l {
			t.Errorf("label %d: the detector says %q, the table %q", i, l, all[i].Label)
		}
	}
}

// The speech entry is pinned to the two published files it was read
// from: one archive for the speech model and one file for telling
// speech from other sound, both into the same folder.
func TestSpeechEntryPins(t *testing.T) {
	var speech *Entry
	for _, e := range Builtin() {
		if e.ID == IDSpeech {
			e := e
			speech = &e
		}
	}
	if speech == nil {
		t.Fatal("the catalog has no speech entry")
	}
	if IDSpeech != "speech-en" || speech.Kind != defs.ModelKindSpeech || defs.ModelKindSpeech != "speech" {
		t.Errorf("id %q kind %q", speech.ID, speech.Kind)
	}
	if defs.ModelUserConversation != "doorbell_conversation" {
		t.Errorf("the user is called %q", defs.ModelUserConversation)
	}
	if speech.Version != "2026-02-27" || speech.License != "MIT (Moonshine), MIT (Silero VAD)" ||
		speech.Source != "https://github.com/k2-fsa/sherpa-onnx/releases/tag/asr-models" {
		t.Errorf("version %q, license %q, source %q", speech.Version, speech.License, speech.Source)
	}
	if len(speech.Files) != 1 {
		t.Fatalf("it has %d builds, want one for every processor", len(speech.Files))
	}
	f, ok := speech.Files[PlatformAny]
	if !ok {
		t.Fatal("it has no build for every processor")
	}
	hex64 := regexp.MustCompile(`^[0-9a-f]{64}$`)
	for _, part := range f.all() {
		if !strings.HasPrefix(part.URL, "https://") {
			t.Errorf("%s is not fetched over https", part.URL)
		}
		if !hex64.MatchString(part.SHA256) {
			t.Errorf("%s: %q is not a SHA-256", part.URL, part.SHA256)
		}
		if part.Size <= 0 {
			t.Errorf("%s has no size", part.URL)
		}
	}
	if f.URL != "https://github.com/k2-fsa/sherpa-onnx/releases/download/asr-models/"+
		"sherpa-onnx-moonshine-base-en-quantized-2026-02-27.tar.bz2" ||
		f.SHA256 != "43232c1d13013d37317163baec3135bd771a186a4356f28c889bab453bb0e891" ||
		f.Size != 111266225 || f.Unpack != UnpackTarBz2 || f.Strip != 1 {
		t.Errorf("the speech model's download is %+v", f)
	}
	if strings.Join(f.Keep, ",") != "encoder_model.ort,decoder_model_merged.ort,tokens.txt" {
		t.Errorf("it keeps %v", f.Keep)
	}
	if len(f.With) != 1 {
		t.Fatalf("it comes with %d further downloads, want 1", len(f.With))
	}
	vad := f.With[0]
	if vad.URL != "https://huggingface.co/onnx-community/silero-vad/resolve/"+
		"e71cae966052b992a7eca6b17738916ce0eca4ec/onnx/model.onnx" ||
		vad.SHA256 != "a4a068cd6cf1ea8355b84327595838ca748ec29a25bc91fc82e6c299ccdc5808" ||
		vad.Size != 2243022 || vad.Unpack != UnpackNone || vad.As != "silero_vad.onnx" {
		t.Errorf("the voice-activity download is %+v", vad)
	}
	if f.TotalSize() != 111266225+2243022 {
		t.Errorf("the total size is %d", f.TotalSize())
	}
}

func TestSpeechFiles(t *testing.T) {
	names := []string{"encoder_model.ort", "decoder_model_merged.ort", "tokens.txt", "silero_vad.onnx"}
	fill := func(t *testing.T, leaveOut string) string {
		t.Helper()
		dir := t.TempDir()
		for _, n := range names {
			if n == leaveOut {
				continue
			}
			if err := os.WriteFile(filepath.Join(dir, n), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}

	dir := fill(t, "")
	enc, dec, tok, vad, err := SpeechFiles(dir)
	if err != nil {
		t.Fatal(err)
	}
	for i, got := range []string{enc, dec, tok, vad} {
		if got != filepath.Join(dir, names[i]) {
			t.Errorf("file %d is %q, want %s in %s", i, got, names[i], dir)
		}
	}

	want := map[string]string{
		"encoder_model.ort":        "The speech model's encoder (encoder_model.ort) is missing from the installed speech model.",
		"decoder_model_merged.ort": "The speech model's decoder (decoder_model_merged.ort) is missing from the installed speech model.",
		"tokens.txt":               "The speech model's token list (tokens.txt) is missing from the installed speech model.",
		"silero_vad.onnx":          "The voice-activity file (silero_vad.onnx) is missing from the installed speech model.",
	}
	for _, n := range names {
		_, _, _, _, err := SpeechFiles(fill(t, n))
		if err == nil || err.Error() != want[n] {
			t.Errorf("without %s: %v, want %q", n, err, want[n])
		}
	}

	// A folder where a file should be is as good as nothing.
	dir = fill(t, "tokens.txt")
	if err := os.Mkdir(filepath.Join(dir, "tokens.txt"), 0o750); err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, err := SpeechFiles(dir); err == nil || err.Error() != want["tokens.txt"] {
		t.Errorf("with a folder called tokens.txt: %v", err)
	}
}
