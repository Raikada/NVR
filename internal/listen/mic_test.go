package listen

import (
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/mpeg4audio"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/unit"
	"github.com/bluenviron/mediamtx/internal/voice"
)

func aacFormat() *format.MPEG4Audio {
	return &format.MPEG4Audio{
		PayloadTyp: 96,
		Config: &mpeg4audio.AudioSpecificConfig{
			Type: mpeg4audio.ObjectTypeAACLC, SampleRate: 16000, ChannelConfig: 1, ChannelCount: 1,
		},
		SizeLength: 13, IndexLength: 3, IndexDeltaLength: 3,
	}
}

func session(medias ...*description.Media) *description.Session {
	return &description.Session{Medias: medias}
}

func TestPickAudio(t *testing.T) {
	ulaw := &format.G711{PayloadTyp: 0, MULaw: true, SampleRate: 8000, ChannelCount: 1}
	alaw := &format.G711{PayloadTyp: 8, MULaw: false, SampleRate: 8000, ChannelCount: 1}
	aac := aacFormat()
	opusF := &format.Opus{PayloadTyp: 111, ChannelCount: 2}
	lpcm16 := &format.LPCM{PayloadTyp: 97, BitDepth: 16, SampleRate: 44100, ChannelCount: 2}
	lpcm24 := &format.LPCM{PayloadTyp: 98, BitDepth: 24, SampleRate: 48000, ChannelCount: 2}
	latm := &format.MPEG4AudioLATM{PayloadTyp: 96, ProfileLevelID: 1}
	g726 := &format.G726{PayloadTyp: 97, BitRate: 32}

	accepted := []struct {
		name  string
		desc  *description.Session
		forma format.Format
		want  voice.AudioFormat
	}{
		{"G.711 mu-law", session(videoMedia(), audioMedia(ulaw)), ulaw,
			voice.AudioFormat{Codec: voice.CodecPCMU, SampleRate: 8000, Channels: 1}},
		{"G.711 A-law", session(audioMedia(alaw)), alaw,
			voice.AudioFormat{Codec: voice.CodecPCMA, SampleRate: 8000, Channels: 1}},
		{"G.711 before AAC, whichever comes first", session(videoMedia(), audioMedia(aac), audioMedia(ulaw)), ulaw,
			voice.AudioFormat{Codec: voice.CodecPCMU, SampleRate: 8000, Channels: 1}},
		{"G.711 before AAC in one track", session(audioMedia(aac, alaw)), alaw,
			voice.AudioFormat{Codec: voice.CodecPCMA, SampleRate: 8000, Channels: 1}},
		{"AAC", session(videoMedia(), audioMedia(aac)), aac,
			voice.AudioFormat{Codec: voice.CodecAAC, SampleRate: 16000, Channels: 1, Config: []byte{0x14, 0x08}}},
		{"AAC before Opus", session(audioMedia(opusF), audioMedia(aac)), aac,
			voice.AudioFormat{Codec: voice.CodecAAC, SampleRate: 16000, Channels: 1, Config: []byte{0x14, 0x08}}},
		{"Opus before LPCM", session(audioMedia(lpcm16), audioMedia(opusF)), opusF,
			voice.AudioFormat{Codec: voice.CodecOpus, SampleRate: 48000, Channels: 2}},
		{"LPCM of 16 bits", session(audioMedia(lpcm24), audioMedia(lpcm16)), lpcm16,
			voice.AudioFormat{Codec: voice.CodecLPCM, SampleRate: 44100, Channels: 2}},
		{"the back channel is not the microphone", session(backChannel(ulaw), videoMedia(), audioMedia(aac)), aac,
			voice.AudioFormat{Codec: voice.CodecAAC, SampleRate: 16000, Channels: 1, Config: []byte{0x14, 0x08}}},
		{"a format it cannot use beside one it can", session(audioMedia(latm), audioMedia(g726, alaw)), alaw,
			voice.AudioFormat{Codec: voice.CodecPCMA, SampleRate: 8000, Channels: 1}},
	}
	for _, c := range accepted {
		t.Run(c.name, func(t *testing.T) {
			medi, forma, af, split, err := pickAudio(c.desc)
			if err != nil {
				t.Fatal(err)
			}
			if forma != c.forma || split == nil {
				t.Fatalf("picked %T", forma)
			}
			if medi.IsBackChannel || medi.Type != description.MediaTypeAudio {
				t.Fatalf("picked the track %+v", medi)
			}
			found := false
			for _, f := range medi.Formats {
				found = found || f == forma
			}
			if !found {
				t.Fatal("the format is not one of the track it came with")
			}
			if !reflect.DeepEqual(af, c.want) {
				t.Fatalf("format %+v, want %+v", af, c.want)
			}
			if err := Supports(af); err != nil {
				t.Fatalf("Supports refuses what was picked: %v", err)
			}
		})
	}

	none := []struct {
		name string
		desc *description.Session
	}{
		{"no description", nil},
		{"no tracks", session()},
		{"video only", session(videoMedia())},
		{"only a back channel", session(videoMedia(), backChannel(ulaw))},
	}
	for _, c := range none {
		if _, _, _, _, err := pickAudio(c.desc); !errors.Is(err, ErrNoAudio) {
			t.Errorf("%s: %v, want ErrNoAudio", c.name, err)
		}
	}
	if ErrNoAudio.Error() != "this camera sends no sound" {
		t.Errorf("ErrNoAudio says %q", ErrNoAudio)
	}

	refused := []struct {
		name string
		desc *description.Session
		want string
	}{
		{"LATM", session(videoMedia(), audioMedia(latm)),
			"This camera's sound is in a format the recorder cannot listen to (MPEG-4 Audio LATM)."},
		{"G.726", session(audioMedia(g726)),
			"This camera's sound is in a format the recorder cannot listen to (G726)."},
		{"LPCM of 24 bits", session(audioMedia(lpcm24)),
			"This camera's sound is in a format the recorder cannot listen to (LPCM)."},
		{"AAC that does not say how it is coded", session(audioMedia(&format.MPEG4Audio{PayloadTyp: 96})),
			"This camera's sound is in a format the recorder cannot listen to (MPEG-4 Audio)."},
		{"LATM with a usable back channel", session(backChannel(ulaw), audioMedia(latm)),
			"This camera's sound is in a format the recorder cannot listen to (MPEG-4 Audio LATM)."},
	}
	for _, c := range refused {
		_, _, _, _, err := pickAudio(c.desc)
		if err == nil || err.Error() != c.want || errors.Is(err, ErrNoAudio) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
}

// One call per access unit or packet, each with its own time; a G.711
// or LPCM payload is one frame.
func TestSplitters(t *testing.T) {
	type got struct {
		frame string
		after time.Duration
	}
	collect := func(s splitter, p unit.Payload) []got {
		var out []got
		s(p, func(frame []byte, after time.Duration) { out = append(out, got{string(frame), after}) })
		return out
	}
	pick := func(f format.Format) splitter {
		_, _, _, s, err := pickAudio(session(audioMedia(f)))
		if err != nil {
			t.Fatal(err)
		}
		return s
	}

	g711 := pick(&format.G711{PayloadTyp: 0, MULaw: true, SampleRate: 8000, ChannelCount: 1})
	if out := collect(g711, unit.PayloadG711("abcd")); !reflect.DeepEqual(out, []got{{"abcd", 0}}) {
		t.Errorf("G.711: %v", out)
	}
	if out := collect(g711, unit.PayloadG711(nil)); len(out) != 0 {
		t.Errorf("an empty G.711 payload: %v", out)
	}
	if out := collect(g711, unit.PayloadOpus{[]byte("x")}); len(out) != 0 {
		t.Errorf("a payload of another kind: %v", out)
	}

	lpcm := pick(&format.LPCM{PayloadTyp: 97, BitDepth: 16, SampleRate: 44100, ChannelCount: 2})
	if out := collect(lpcm, unit.PayloadLPCM("abcdefgh")); !reflect.DeepEqual(out, []got{{"abcdefgh", 0}}) {
		t.Errorf("LPCM: %v", out)
	}

	// Access units of 1024 samples at 16 kHz are 64 ms apart.
	aac := pick(aacFormat())
	out := collect(aac, unit.PayloadMPEG4Audio{[]byte("one"), nil, []byte("three")})
	if !reflect.DeepEqual(out, []got{{"one", 0}, {"three", 128 * time.Millisecond}}) {
		t.Errorf("AAC: %v", out)
	}

	// Opus packets say themselves how long they are: 0x08 starts a
	// 20 ms packet, 0x00 a 10 ms one.
	op := pick(&format.Opus{PayloadTyp: 111, ChannelCount: 1})
	out = collect(op, unit.PayloadOpus{{0x08, 1}, {0x00, 2}, {0x08, 3}})
	want := []got{{"\x08\x01", 0}, {"\x00\x02", 20 * time.Millisecond}, {"\x08\x03", 30 * time.Millisecond}}
	if !reflect.DeepEqual(out, want) {
		t.Errorf("Opus: %v, want %v", out, want)
	}
}

func TestOpenMic(t *testing.T) {
	ulaw := &format.G711{PayloadTyp: 0, MULaw: true, SampleRate: 8000, ChannelCount: 1}
	paths := newFakePaths()
	video := videoMedia()
	sound := audioMedia(ulaw)
	ts := newTestStream(t, video, sound)
	paths.streams["door"] = ts
	paths.streams["silent"] = newTestStream(t, videoMedia())
	paths.streams["latm"] = newTestStream(t, videoMedia(), audioMedia(&format.MPEG4AudioLATM{
		PayloadTyp: 96, ProfileLevelID: 1, CPresent: true,
	}))

	// A stream that is not running.
	if _, err := OpenMic(paths, "gone", nopLog{}); err == nil || err.Error() != "This camera's stream is not running." {
		t.Fatalf("a path without a stream: %v", err)
	}
	// No sound, and sound it cannot listen to: the reader is given
	// back at once.
	if _, err := OpenMic(paths, "silent", nopLog{}); !errors.Is(err, ErrNoAudio) {
		t.Fatalf("a stream without sound: %v", err)
	}
	if _, err := OpenMic(paths, "latm", nopLog{}); err == nil ||
		err.Error() != "This camera's sound is in a format the recorder cannot listen to (MPEG-4 Audio LATM)." {
		t.Fatalf("a stream with LATM: %v", err)
	}
	if paths.open("silent") != 0 || paths.open("latm") != 0 {
		t.Fatalf("readers were left on the refused streams: %d and %d", paths.open("silent"), paths.open("latm"))
	}

	mic, err := OpenMic(paths, "door", nopLog{})
	if err != nil {
		t.Fatal(err)
	}
	if got := mic.Format(); !reflect.DeepEqual(got, voice.AudioFormat{Codec: voice.CodecPCMU, SampleRate: 8000, Channels: 1}) {
		t.Fatalf("format %+v", got)
	}
	if paths.open("door") != 1 {
		t.Fatalf("the path has %d readers, want 1", paths.open("door"))
	}
	// It reads without logging in, and is not shown as a viewer.
	paths.mu.Lock()
	last := paths.asked[len(paths.asked)-1]
	author := paths.readers["door"][0]
	paths.mu.Unlock()
	if !last.AccessRequest.SkipAuth || last.AccessRequest.Name != "door" {
		t.Errorf("it asked for the path with %+v", last.AccessRequest)
	}
	if d := author.APIReaderDescribe(); d.Type != defs.APIPathReaderTypeHidden {
		t.Errorf("it shows up as a reader of type %q", d.Type)
	}

	type frame struct {
		data string
		at   time.Time
	}
	var mu sync.Mutex
	var frames []frame
	mic.Start(func(data []byte, at time.Time) {
		mu.Lock()
		frames = append(frames, frame{string(data), at})
		mu.Unlock()
	})
	mic.Start(func([]byte, time.Time) { t.Error("a second Start was listened to") })

	at := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	before := time.Now()
	ts.write(sound, at, unit.PayloadG711("first"))
	ts.write(sound, time.Time{}, unit.PayloadG711("second")) // no time of its own
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		n := len(frames)
		mu.Unlock()
		if n == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d frames arrived, want 2", n)
		}
		time.Sleep(time.Millisecond)
	}
	mu.Lock()
	if frames[0].data != "first" || !frames[0].at.Equal(at) {
		t.Errorf("the first frame is %q at %v", frames[0].data, frames[0].at)
	}
	if frames[1].data != "second" || frames[1].at.Before(before) || frames[1].at.After(time.Now()) {
		t.Errorf("the second frame is %q at %v, want the recorder's clock", frames[1].data, frames[1].at)
	}
	mu.Unlock()

	// Close leaves the stream and the path; twice is fine, and nothing
	// arrives afterwards.
	mic.Close()
	if paths.open("door") != 0 {
		t.Fatalf("after Close the path has %d readers", paths.open("door"))
	}
	mic.Close()
	paths.mu.Lock()
	removed := paths.removed
	paths.mu.Unlock()
	if removed != 3 { // silent, latm and door, each once
		t.Errorf("readers were removed %d times, want 3", removed)
	}
	ts.write(sound, at, unit.PayloadG711("late"))
	time.Sleep(30 * time.Millisecond)
	mu.Lock()
	if len(frames) != 2 {
		t.Errorf("%d frames after Close, want 2", len(frames))
	}
	mu.Unlock()

	// Closed before it was started: Start then does nothing.
	mic, err = OpenMic(paths, "door", nopLog{})
	if err != nil {
		t.Fatal(err)
	}
	mic.Close()
	mic.Start(func([]byte, time.Time) { t.Error("a closed microphone was started") })
	ts.write(sound, at, unit.PayloadG711("later"))
	time.Sleep(30 * time.Millisecond)
	if paths.open("door") != 0 {
		t.Fatalf("the path has %d readers", paths.open("door"))
	}
}
