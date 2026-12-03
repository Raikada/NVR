package modellib

import (
	"testing"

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
