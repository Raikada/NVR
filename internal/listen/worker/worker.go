// Package worker is the speech worker: the part of the local hearing
// that runs in its own process (`raikada worker listen`), so that a
// fault in native code ends the worker and not recording.
//
// The recorder sends one camera's coded sound down the worker's
// standard input. The worker decodes it with the libav already in the
// binary, tells speech from other sound with Silero VAD, decides when
// the person has finished their turn, and writes down what they said
// with Moonshine, both through ONNX Runtime. It answers on its standard
// output. The protocol is in internal/listen/proto. Standard output
// carries the protocol and nothing else; everything for people goes to
// standard error.
//
// Sound is held in memory only, for as long as an utterance lasts. It
// is never written anywhere.
package worker

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/asticode/go-astiav"

	"github.com/bluenviron/mediamtx/internal/listen/proto"
	"github.com/bluenviron/mediamtx/internal/voice"
)

// Exit statuses of Main.
const (
	exitOK    = 0
	exitLost  = 1 // the recorder stopped reading
	exitFatal = 2 // after MsgFatal
)

// Main runs the speech worker until its input ends and returns the
// process's exit status: 0 when the input ended, 2 after a fatal error
// (reported with MsgFatal first), 1 when the output could not be
// written.
//
// The worker runs at normal priority: someone is waiting for an answer.
func Main(in io.Reader, out io.Writer, errw io.Writer) int {
	// libav's own messages would only bury ours.
	astiav.SetLogLevel(astiav.LogLevelFatal)

	w := proto.NewWriter(out)
	r := proto.NewReader(bufio.NewReaderSize(in, 64<<10))
	fatal := func(sentence string) int {
		fmt.Fprintln(errw, "speech worker:", sentence)
		_ = w.JSON(proto.MsgFatal, proto.Fatal{Error: sentence})
		return exitFatal
	}

	typ, p, err := r.Next()
	if errors.Is(err, io.EOF) {
		return exitOK
	}
	if err != nil {
		return fatal("The speech worker could not read what the recorder sent.")
	}
	if typ != proto.MsgConfig {
		return fatal("The recorder did not start the speech worker the way it expects.")
	}
	var cfg proto.Config
	if err := json.Unmarshal(p, &cfg); err != nil {
		return fatal("The speech worker could not read its configuration.")
	}
	if cfg.Version != proto.Version {
		return fatal(fmt.Sprintf(
			"The recorder and its speech worker do not speak the same version (recorder %d, worker %d).",
			cfg.Version, proto.Version))
	}

	dec, err := newSoundDecoder(voice.AudioFormat{
		Codec: cfg.Codec, SampleRate: cfg.SampleRate, Channels: cfg.Channels, Config: cfg.CodecData,
	})
	if err != nil {
		return fatal(err.Error())
	}
	defer dec.free()

	m, err := openModels(cfg)
	if err != nil {
		return fatal(err.Error())
	}
	h := newHearer(w, errw, m.inferVAD, m.transcribe)
	defer func() {
		// Transcription has stopped before the models go.
		h.shutdown()
		m.close()
	}()

	if err := w.JSON(proto.MsgReady, proto.Ready{Version: proto.Version}); err != nil {
		return exitLost
	}
	return serve(r, h, dec.decode, errw)
}

// serve takes the recorder's messages until the input ends.
func serve(r *proto.Reader, h *hearer, decode func([]byte) ([]float32, error), errw io.Writer) int {
	failures := 0
	for !h.over() {
		typ, p, err := r.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			h.fatal("The speech worker could not read what the recorder sent.")
			break
		}
		switch typ {
		case proto.MsgMute:
			var m proto.Mute
			if err := json.Unmarshal(p, &m); err != nil {
				h.fatal("The speech worker could not read what the recorder sent.")
				continue
			}
			h.mute(m)
		case proto.MsgAudio:
			if h.muted {
				continue
			}
			a, err := proto.DecodeAudio(p)
			if err != nil {
				fmt.Fprintln(errw, "speech worker:", err)
				continue
			}
			samples, err := decode(a.Data)
			if err != nil {
				// One bad frame is skipped; a run of them means the
				// sound is not what the camera said it is.
				failures++
				if failures == 1 {
					fmt.Fprintln(errw, "speech worker: a frame of sound was skipped:", err)
				}
				if failures >= maxDecodeFailures {
					h.fatal("The camera's sound could not be decoded.")
				}
				continue
			}
			failures = 0
			h.sound(samples, a.At)
		default:
			fmt.Fprintf(errw, "speech worker: message of unknown type %d ignored\n", typ)
		}
	}
	switch {
	case h.failed.Load():
		return exitFatal
	case h.lost.Load():
		return exitLost
	}
	return exitOK
}
