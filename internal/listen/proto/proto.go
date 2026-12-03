// Package proto is the protocol between the recorder and its speech
// worker (`raikada worker listen`), spoken over the worker's standard
// input and output.
//
// It is private to the two halves of one binary and is not a public
// wire shape, which is why it lives here and not in internal/defs.
//
// One message is
//
//	uint32 big-endian length | uint8 type | payload
//
// where the length covers the type and the payload and is at most
// MaxMessage.
package proto

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"
)

// Version is the protocol version. The recorder sends it in Config and
// the worker refuses any other.
const Version = 1

// MaxMessage is the largest length a message may carry. A frame of a
// camera's sound is a few hundred bytes.
const MaxMessage = 1 << 20

// MsgType says what a message holds.
type MsgType uint8

// Message types.
const (
	// recorder -> worker
	MsgConfig MsgType = 1 // JSON Config; must be first
	MsgAudio  MsgType = 2 // binary Audio
	MsgMute   MsgType = 3 // JSON Mute
	// worker -> recorder
	MsgReady       MsgType = 65 // JSON Ready; answers MsgConfig once the models are loaded
	MsgSpeechStart MsgType = 66 // JSON SpeechStart
	MsgFinal       MsgType = 67 // JSON Final
	MsgFatal       MsgType = 68 // JSON Fatal; the worker then exits with status 2
)

// Config is the first message: the files the worker loads and the
// sound it will be sent.
type Config struct {
	Version    int    `json:"version"`
	RuntimeLib string `json:"runtime_lib"` // absolute path of libonnxruntime.so
	Encoder    string `json:"encoder"`     // the speech model's encoder file
	Decoder    string `json:"decoder"`     // the speech model's decoder file
	Tokens     string `json:"tokens"`      // the speech model's token list
	VAD        string `json:"vad"`         // the voice-activity file
	// The coded sound, as voice.AudioFormat says it.
	Codec      string `json:"codec"`
	SampleRate int    `json:"sample_rate"`
	Channels   int    `json:"channels"`
	CodecData  []byte `json:"codec_data,omitempty"`
}

// Ready answers Config once the worker can hear.
type Ready struct {
	Version int `json:"version"`
}

// Mute switches listening off or on. A worker starts muted.
//
// Turn counts the Mute messages of a hearing, from 1. The worker puts
// the Turn of the last Mute it took into everything it reports, so the
// recorder can tell a report about sound from before a mute from one
// about sound after it.
type Mute struct {
	On   bool   `json:"on"`
	Turn uint32 `json:"turn"`
}

// SpeechStart says someone started to speak.
type SpeechStart struct {
	Turn uint32 `json:"turn"`
}

// Final says someone stopped speaking and what they said.
type Final struct {
	Turn uint32 `json:"turn"`
	// Text is "" when no words were made out.
	Text string `json:"text"`
	// Started and Ended are unix microseconds on the clock the frames
	// carried.
	Started int64 `json:"started"`
	Ended   int64 `json:"ended"`
}

// Fatal is the worker's last message before it exits with status 2.
// Error is one sentence for a person.
type Fatal struct {
	Error string `json:"error"`
}

// Audio is one coded frame of the camera's sound: one access unit,
// packet or payload.
//
// Wire: at int64 (unix microseconds) | data.
type Audio struct {
	At   time.Time
	Data []byte
}

const audioHeader = 8

// ErrTooLarge is returned for a message longer than MaxMessage, read
// or written.
var ErrTooLarge = errors.New("the message is larger than the protocol allows")

// Writer writes messages. It is safe for concurrent use: a message is
// always written whole.
type Writer struct {
	mu  sync.Mutex
	w   io.Writer
	buf []byte
}

// NewWriter returns a Writer on w.
func NewWriter(w io.Writer) *Writer {
	return &Writer{w: w}
}

// start begins a message of the given type and payload size in the
// buffer. The caller holds the lock.
func (w *Writer) start(t MsgType, payload int) error {
	if payload < 0 || payload+1 > MaxMessage {
		return fmt.Errorf("%w (%d bytes)", ErrTooLarge, payload+1)
	}
	w.buf = w.buf[:0]
	w.buf = binary.BigEndian.AppendUint32(w.buf, uint32(payload+1))
	w.buf = append(w.buf, byte(t))
	return nil
}

// JSON writes v as the JSON payload of a message of type t.
func (w *Writer) JSON(t MsgType, v any) error {
	p, err := json.Marshal(v)
	if err != nil {
		return err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.start(t, len(p)); err != nil {
		return err
	}
	w.buf = append(w.buf, p...)
	_, err = w.w.Write(w.buf)
	return err
}

// Audio writes one coded frame.
func (w *Writer) Audio(a Audio) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.start(MsgAudio, audioHeader+len(a.Data)); err != nil {
		return err
	}
	w.buf = binary.BigEndian.AppendUint64(w.buf, uint64(a.At.UnixMicro()))
	w.buf = append(w.buf, a.Data...)
	_, err := w.w.Write(w.buf)
	return err
}

// Reader reads messages. It is for one goroutine.
type Reader struct {
	r   io.Reader
	hdr [5]byte
	buf []byte
}

// NewReader returns a Reader on r.
func NewReader(r io.Reader) *Reader {
	return &Reader{r: r}
}

// Next returns the next message. The payload is valid until the next
// call. A length over MaxMessage or a short read is an error; the end
// of the input at a message boundary is io.EOF.
func (r *Reader) Next() (MsgType, []byte, error) {
	if _, err := io.ReadFull(r.r, r.hdr[:1]); err != nil {
		// Nothing of a message was read: a clean end.
		return 0, nil, err
	}
	if _, err := io.ReadFull(r.r, r.hdr[1:]); err != nil {
		return 0, nil, short(err)
	}
	n := binary.BigEndian.Uint32(r.hdr[:4])
	if n == 0 {
		return 0, nil, errors.New("a message with no type was received")
	}
	if n > MaxMessage {
		return 0, nil, fmt.Errorf("%w (%d bytes)", ErrTooLarge, n)
	}
	size := int(n) - 1
	if cap(r.buf) < size {
		r.buf = make([]byte, size)
	}
	r.buf = r.buf[:size]
	if _, err := io.ReadFull(r.r, r.buf); err != nil {
		return 0, nil, short(err)
	}
	return MsgType(r.hdr[4]), r.buf, nil
}

// short turns the end of the input in the middle of a message into
// io.ErrUnexpectedEOF.
func short(err error) error {
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}

// DecodeAudio reads the payload of a MsgAudio. Data points into p.
func DecodeAudio(p []byte) (Audio, error) {
	if len(p) < audioHeader {
		return Audio{}, errors.New("a sound message is too short")
	}
	return Audio{
		At:   time.UnixMicro(int64(binary.BigEndian.Uint64(p[:8]))),
		Data: p[audioHeader:],
	}, nil
}
