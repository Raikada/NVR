package proto

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"testing"
	"time"
)

// Every message goes through a Writer and comes out of a Reader as it
// went in.
func TestRoundTripOfEveryMessage(t *testing.T) {
	var buf bytes.Buffer
	w := NewWriter(&buf)

	cfg := Config{
		Version: Version, RuntimeLib: "/m/libonnxruntime.so", Encoder: "/m/encoder_model.ort",
		Decoder: "/m/decoder_model_merged.ort", Tokens: "/m/tokens.txt", VAD: "/m/silero_vad.onnx",
		Codec: "aac", SampleRate: 16000, Channels: 1, CodecData: []byte{0x14, 0x08},
	}
	at := time.UnixMicro(1_796_000_000_123_456)
	sound := Audio{At: at, Data: []byte{1, 2, 3, 0xff}}
	mute := Mute{On: true, Turn: 7}
	ready := Ready{Version: Version}
	start := SpeechStart{Turn: 7}
	final := Final{Turn: 7, Text: "I have a parcel for you", Started: at.UnixMicro(), Ended: at.Add(2 * time.Second).UnixMicro()}
	fatal := Fatal{Error: "The camera's sound could not be decoded."}

	steps := []struct {
		t     MsgType
		write func() error
		check func(p []byte)
	}{
		{MsgConfig, func() error { return w.JSON(MsgConfig, cfg) }, func(p []byte) {
			var got Config
			mustJSON(t, p, &got)
			if !reflect.DeepEqual(got, cfg) {
				t.Errorf("config: %+v", got)
			}
		}},
		{MsgAudio, func() error { return w.Audio(sound) }, func(p []byte) {
			got, err := DecodeAudio(p)
			if err != nil {
				t.Fatal(err)
			}
			if !got.At.Equal(at) || !bytes.Equal(got.Data, sound.Data) {
				t.Errorf("sound: %+v", got)
			}
		}},
		{MsgMute, func() error { return w.JSON(MsgMute, mute) }, func(p []byte) {
			var got Mute
			mustJSON(t, p, &got)
			if got != mute {
				t.Errorf("mute: %+v", got)
			}
		}},
		{MsgReady, func() error { return w.JSON(MsgReady, ready) }, func(p []byte) {
			var got Ready
			mustJSON(t, p, &got)
			if got != ready {
				t.Errorf("ready: %+v", got)
			}
		}},
		{MsgSpeechStart, func() error { return w.JSON(MsgSpeechStart, start) }, func(p []byte) {
			var got SpeechStart
			mustJSON(t, p, &got)
			if got != start {
				t.Errorf("speech start: %+v", got)
			}
		}},
		{MsgFinal, func() error { return w.JSON(MsgFinal, final) }, func(p []byte) {
			var got Final
			mustJSON(t, p, &got)
			if got != final {
				t.Errorf("final: %+v", got)
			}
		}},
		{MsgFatal, func() error { return w.JSON(MsgFatal, fatal) }, func(p []byte) {
			var got Fatal
			mustJSON(t, p, &got)
			if got != fatal {
				t.Errorf("fatal: %+v", got)
			}
		}},
	}
	for _, s := range steps {
		if err := s.write(); err != nil {
			t.Fatalf("writing type %d: %v", s.t, err)
		}
	}
	r := NewReader(&buf)
	for _, s := range steps {
		typ, p, err := r.Next()
		if err != nil {
			t.Fatalf("reading type %d: %v", s.t, err)
		}
		if typ != s.t {
			t.Fatalf("type %d came out as %d", s.t, typ)
		}
		s.check(p)
	}
	if _, _, err := r.Next(); !errors.Is(err, io.EOF) {
		t.Fatalf("after the last message: %v, want io.EOF", err)
	}
}

// A message cut anywhere inside it is an error, never a short message
// and never a clean end.
func TestTruncatedFrameIsAnError(t *testing.T) {
	var buf bytes.Buffer
	if err := NewWriter(&buf).Audio(Audio{At: time.Unix(1, 0), Data: []byte{1, 2, 3, 4, 5}}); err != nil {
		t.Fatal(err)
	}
	whole := buf.Bytes()
	for cut := 1; cut < len(whole); cut++ {
		_, _, err := NewReader(bytes.NewReader(whole[:cut])).Next()
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("cut after %d of %d bytes: %v, want io.ErrUnexpectedEOF", cut, len(whole), err)
		}
	}
	if _, _, err := NewReader(bytes.NewReader(nil)).Next(); !errors.Is(err, io.EOF) {
		t.Errorf("nothing at all: %v, want io.EOF", err)
	}
}

func TestBadLengths(t *testing.T) {
	// A length of zero has no room for the type.
	if _, _, err := NewReader(bytes.NewReader([]byte{0, 0, 0, 0, 2})).Next(); err == nil {
		t.Error("a message of length zero was accepted")
	}
	// A length over the limit is refused before anything is allocated.
	hdr := binary.BigEndian.AppendUint32(nil, MaxMessage+1)
	hdr = append(hdr, byte(MsgAudio))
	if _, _, err := NewReader(bytes.NewReader(hdr)).Next(); !errors.Is(err, ErrTooLarge) {
		t.Errorf("an oversized message: %v, want ErrTooLarge", err)
	}
	var buf bytes.Buffer
	if err := NewWriter(&buf).Audio(Audio{Data: make([]byte, MaxMessage)}); !errors.Is(err, ErrTooLarge) {
		t.Errorf("writing an oversized message: %v, want ErrTooLarge", err)
	}
	if buf.Len() != 0 {
		t.Error("part of an oversized message was written")
	}
	if _, err := DecodeAudio([]byte{1, 2, 3}); err == nil {
		t.Error("a sound message shorter than its header was accepted")
	}
}

func mustJSON(t *testing.T, p []byte, v any) {
	t.Helper()
	if err := json.Unmarshal(p, v); err != nil {
		t.Fatalf("%v in %s", err, p)
	}
}
