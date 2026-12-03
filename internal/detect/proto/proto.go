// Package proto is the protocol between the recorder and its detection
// worker (`raikada worker detect`), spoken over the worker's standard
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
// the worker refuses any other. Version 2 added face recognition.
const Version = 2

// MaxMessage is the largest length a message may carry.
const MaxMessage = 8 << 20

// MsgType says what a message holds.
type MsgType uint8

// Message types.
const (
	// recorder -> worker
	MsgConfig MsgType = 1 // JSON Config; must be first
	MsgOpen   MsgType = 2 // JSON Open
	MsgUnit   MsgType = 3 // binary Unit
	MsgClose  MsgType = 4 // JSON Close
	MsgFaces  MsgType = 5 // binary FacesRequest
	// worker -> recorder
	MsgReady      MsgType = 65 // JSON Ready; answers MsgConfig
	MsgResult     MsgType = 66 // binary Result
	MsgCamError   MsgType = 67 // JSON CamError
	MsgFatal      MsgType = 68 // JSON Fatal; the worker then exits with status 2
	MsgFaceResult MsgType = 69 // JSON FaceResult; answers MsgFaces
)

// Config is the first message: what the worker runs.
type Config struct {
	Version    int      `json:"version"`
	RuntimeLib string   `json:"runtime_lib"` // absolute path of libonnxruntime.so
	Model      string   `json:"model"`       // absolute path of the .onnx file
	Labels     []string `json:"labels"`
	InputSize  int      `json:"input_size"` // used when the model does not fix its own
	Threads    int      `json:"threads"`
	// FaceFinder and FaceEmbedder are the absolute paths of the two
	// face model files; both empty means no face recognition.
	FaceFinder   string `json:"face_finder,omitempty"`
	FaceEmbedder string `json:"face_embedder,omitempty"`
}

// Ready answers Config once the model is open.
type Ready struct {
	Version int    `json:"version"`
	Input   [2]int `json:"input"`  // width, height the model is run at
	Layout  string `json:"layout"` // "rows6", "yolo" or "scores_boxes"
	// Faces is true when the face models are open. A face model that
	// cannot be loaded never stops detection: Faces is then false and
	// FaceError says why, in a sentence for a person.
	Faces     bool   `json:"faces"`
	FaceError string `json:"face_error,omitempty"`
}

// Open starts a camera.
type Open struct {
	Cam    uint16 `json:"cam"`
	Codec  string `json:"codec"`  // "h264", "h265" or "mpeg4"
	Sparse bool   `json:"sparse"` // true: only keyframes are sent; every one is examined
}

// Close ends a camera.
type Close struct {
	Cam uint16 `json:"cam"`
}

// CamError reports that a camera's video could not be decoded.
type CamError struct {
	Cam   uint16 `json:"cam"`
	Error string `json:"error"`
}

// Fatal is the worker's last message before it exits with status 2.
type Fatal struct {
	Error string `json:"error"`
}

// Unit is one access unit of compressed video.
//
// Wire: cam uint16 | flags uint8 (bit 0: can be decoded on its own) |
// at int64 (unix microseconds) | data.
//
// Data is Annex B for h264/h265 (4-byte start codes), with parameter
// sets in front of every unit that can be decoded on its own; for
// mpeg4 the frame, with the configuration in front of every keyframe.
type Unit struct {
	Cam  uint16
	Key  bool
	At   time.Time
	Data []byte
}

// Result is what the worker found in one examined picture.
//
// Wire: uint32 header length | header JSON | picture bytes (JPEG, may
// be empty).
type Result struct {
	Cam        uint16      `json:"cam"`
	At         int64       `json:"at"`    // unix microseconds, the Unit's
	Width      int         `json:"width"` // of the camera's picture
	Height     int         `json:"height"`
	Motion     bool        `json:"motion"`
	Inferred   bool        `json:"inferred"`          // the detector ran on this picture
	Skipped    int         `json:"skipped,omitempty"` // pictures with motion left unexamined since the last result
	InferMS    float64     `json:"infer_ms,omitempty"`
	Detections []Detection `json:"detections,omitempty"`
}

// Detection is one object the detector found.
type Detection struct {
	Label string     `json:"label"`
	Score float32    `json:"score"`
	Box   [4]float32 `json:"box"` // x, y, width, height as fractions of the picture, origin top left
}

// FaceEmbeddingSize is how many numbers describe one face.
const FaceEmbeddingSize = 128

// FacesRequest asks the worker for the faces in one picture.
//
// Wire: uint32 header length | header JSON | picture bytes (JPEG).
type FacesRequest struct {
	ID uint64 `json:"id"`
	// Regions are x, y, width, height as fractions of the picture;
	// none means the whole picture.
	Regions [][4]float64 `json:"regions,omitempty"`
}

// FaceResult answers one FacesRequest.
type FaceResult struct {
	ID     uint64 `json:"id"`
	Width  int    `json:"width"` // of the picture
	Height int    `json:"height"`
	Faces  []Face `json:"faces"`
	// Error is a sentence for a person when the picture could not be
	// examined; there are then no faces.
	Error string `json:"error"`
}

// Face is one face found in a picture.
type Face struct {
	Box   [4]float64 `json:"box"` // x, y, width, height as fractions of the whole picture
	Score float64    `json:"score"`
	// Landmarks are the right eye, the left eye, the tip of the nose
	// and the right and left corners of the mouth, as fractions of the
	// whole picture.
	Landmarks [5][2]float64 `json:"landmarks"`
	// Embedding is FaceEmbeddingSize numbers of unit length.
	Embedding []float32 `json:"embedding"`
}

const (
	unitHeader   = 2 + 1 + 8
	resultHeader = 4
	facesHeader  = 4
)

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

func (w *Writer) flush() error {
	_, err := w.w.Write(w.buf)
	// A very large message is not kept around for the next small one.
	if cap(w.buf) > 1<<20 {
		w.buf = nil
	}
	return err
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
	return w.flush()
}

// Unit writes one access unit.
func (w *Writer) Unit(u Unit) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.start(MsgUnit, unitHeader+len(u.Data)); err != nil {
		return err
	}
	w.buf = binary.BigEndian.AppendUint16(w.buf, u.Cam)
	var flags byte
	if u.Key {
		flags |= 1
	}
	w.buf = append(w.buf, flags)
	w.buf = binary.BigEndian.AppendUint64(w.buf, uint64(u.At.UnixMicro()))
	w.buf = append(w.buf, u.Data...)
	return w.flush()
}

// Result writes one result with its picture (which may be empty).
func (w *Writer) Result(r Result, picture []byte) error {
	h, err := json.Marshal(r)
	if err != nil {
		return err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.start(MsgResult, resultHeader+len(h)+len(picture)); err != nil {
		return err
	}
	w.buf = binary.BigEndian.AppendUint32(w.buf, uint32(len(h)))
	w.buf = append(w.buf, h...)
	w.buf = append(w.buf, picture...)
	return w.flush()
}

// Faces writes one faces request with its picture.
func (w *Writer) Faces(r FacesRequest, jpeg []byte) error {
	h, err := json.Marshal(r)
	if err != nil {
		return err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.start(MsgFaces, facesHeader+len(h)+len(jpeg)); err != nil {
		return err
	}
	w.buf = binary.BigEndian.AppendUint32(w.buf, uint32(len(h)))
	w.buf = append(w.buf, h...)
	w.buf = append(w.buf, jpeg...)
	return w.flush()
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
	if cap(r.buf) < size || cap(r.buf) > 1<<20 && size < 1<<16 {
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

// DecodeUnit reads the payload of a MsgUnit. Data points into p.
func DecodeUnit(p []byte) (Unit, error) {
	if len(p) < unitHeader {
		return Unit{}, errors.New("a video unit message is too short")
	}
	return Unit{
		Cam:  binary.BigEndian.Uint16(p[0:2]),
		Key:  p[2]&1 != 0,
		At:   time.UnixMicro(int64(binary.BigEndian.Uint64(p[3:11]))),
		Data: p[unitHeader:],
	}, nil
}

// DecodeResult reads the payload of a MsgResult. The picture points
// into p and is empty when none was attached.
func DecodeResult(p []byte) (Result, []byte, error) {
	if len(p) < resultHeader {
		return Result{}, nil, errors.New("a result message is too short")
	}
	n := int(binary.BigEndian.Uint32(p[:4]))
	if n > len(p)-resultHeader {
		return Result{}, nil, errors.New("a result message is cut short")
	}
	var r Result
	if err := json.Unmarshal(p[resultHeader:resultHeader+n], &r); err != nil {
		return Result{}, nil, fmt.Errorf("reading a result: %w", err)
	}
	return r, p[resultHeader+n:], nil
}

// DecodeFaces reads the payload of a MsgFaces. The picture points into
// p.
func DecodeFaces(p []byte) (FacesRequest, []byte, error) {
	if len(p) < facesHeader {
		return FacesRequest{}, nil, errors.New("a faces message is too short")
	}
	n := int(binary.BigEndian.Uint32(p[:4]))
	if n > len(p)-facesHeader {
		return FacesRequest{}, nil, errors.New("a faces message is cut short")
	}
	var r FacesRequest
	if err := json.Unmarshal(p[facesHeader:facesHeader+n], &r); err != nil {
		return FacesRequest{}, nil, fmt.Errorf("reading a faces message: %w", err)
	}
	return r, p[facesHeader+n:], nil
}
