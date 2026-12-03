package proto

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"testing"
	"time"
)

func TestRoundTrips(t *testing.T) {
	var buf bytes.Buffer
	w := NewWriter(&buf)

	cfg := Config{Version: Version, RuntimeLib: "/m/libonnxruntime.so", Model: "/m/model.onnx",
		Labels: []string{"person", "car"}, InputSize: 640, Threads: 2}
	open := Open{Cam: 7, Codec: "h265", Sparse: true}
	at := time.UnixMicro(1_780_000_000_123_456)
	unit := Unit{Cam: 7, Key: true, At: at, Data: []byte{0, 0, 0, 1, 0x67, 0x42}}
	plain := Unit{Cam: 65535, At: at.Add(time.Second)}
	res := Result{Cam: 7, At: at.UnixMicro(), Width: 1920, Height: 1080, Motion: true, Inferred: true,
		Skipped: 3, InferMS: 41.5,
		Detections: []Detection{{Label: "person", Score: 0.9, Box: [4]float32{0.1, 0.2, 0.3, 0.4}}}}
	pic := []byte{0xff, 0xd8, 0xff, 0xd9}

	steps := []func() error{
		func() error { return w.JSON(MsgConfig, cfg) },
		func() error { return w.JSON(MsgOpen, open) },
		func() error { return w.Unit(unit) },
		func() error { return w.Unit(plain) },
		func() error { return w.Result(res, pic) },
		func() error { return w.Result(Result{Cam: 1}, nil) },
		func() error { return w.JSON(MsgClose, Close{Cam: 7}) },
		func() error { return w.JSON(MsgCamError, CamError{Cam: 7, Error: "bad"}) },
		func() error { return w.JSON(MsgFatal, Fatal{Error: "worse"}) },
		func() error { return w.JSON(MsgReady, Ready{Version: 1, Input: [2]int{640, 480}, Layout: "rows6"}) },
	}
	for i, s := range steps {
		if err := s(); err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
	}

	r := NewReader(&buf)
	next := func(want MsgType) []byte {
		t.Helper()
		typ, p, err := r.Next()
		if err != nil {
			t.Fatal(err)
		}
		if typ != want {
			t.Fatalf("type %d, want %d", typ, want)
		}
		return p
	}

	var gotCfg Config
	mustJSON(t, next(MsgConfig), &gotCfg)
	if gotCfg.Model != cfg.Model || gotCfg.Threads != 2 || len(gotCfg.Labels) != 2 || gotCfg.InputSize != 640 {
		t.Fatalf("config: %+v", gotCfg)
	}
	var gotOpen Open
	mustJSON(t, next(MsgOpen), &gotOpen)
	if gotOpen != open {
		t.Fatalf("open: %+v", gotOpen)
	}

	u, err := DecodeUnit(next(MsgUnit))
	if err != nil {
		t.Fatal(err)
	}
	if u.Cam != 7 || !u.Key || !u.At.Equal(at) || !bytes.Equal(u.Data, unit.Data) {
		t.Fatalf("unit: %+v", u)
	}
	u, err = DecodeUnit(next(MsgUnit))
	if err != nil {
		t.Fatal(err)
	}
	if u.Cam != 65535 || u.Key || !u.At.Equal(at.Add(time.Second)) || len(u.Data) != 0 {
		t.Fatalf("plain unit: %+v", u)
	}

	gotRes, gotPic, err := DecodeResult(next(MsgResult))
	if err != nil {
		t.Fatal(err)
	}
	if gotRes.Cam != 7 || gotRes.At != at.UnixMicro() || gotRes.Width != 1920 || gotRes.Height != 1080 ||
		!gotRes.Motion || !gotRes.Inferred || gotRes.Skipped != 3 || gotRes.InferMS != 41.5 ||
		len(gotRes.Detections) != 1 || gotRes.Detections[0] != res.Detections[0] {
		t.Fatalf("result: %+v", gotRes)
	}
	if !bytes.Equal(gotPic, pic) {
		t.Fatalf("picture: %x", gotPic)
	}
	gotRes, gotPic, err = DecodeResult(next(MsgResult))
	if err != nil {
		t.Fatal(err)
	}
	if gotRes.Cam != 1 || len(gotPic) != 0 {
		t.Fatalf("empty result: %+v, %d picture bytes", gotRes, len(gotPic))
	}

	var c Close
	mustJSON(t, next(MsgClose), &c)
	var ce CamError
	mustJSON(t, next(MsgCamError), &ce)
	var f Fatal
	mustJSON(t, next(MsgFatal), &f)
	var rd Ready
	mustJSON(t, next(MsgReady), &rd)
	if c.Cam != 7 || ce.Error != "bad" || f.Error != "worse" || rd.Input != [2]int{640, 480} || rd.Layout != "rows6" {
		t.Fatalf("got %+v %+v %+v %+v", c, ce, f, rd)
	}

	if _, _, err := r.Next(); err != io.EOF {
		t.Fatalf("at the end: %v, want io.EOF", err)
	}
}

func mustJSON(t *testing.T, p []byte, v any) {
	t.Helper()
	if err := json.Unmarshal(p, v); err != nil {
		t.Fatal(err)
	}
}

func TestOversizeRefused(t *testing.T) {
	// Writing.
	var buf bytes.Buffer
	w := NewWriter(&buf)
	err := w.Unit(Unit{Data: make([]byte, MaxMessage)})
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("writing an oversize unit: %v", err)
	}
	if buf.Len() != 0 {
		t.Fatalf("%d bytes of a refused message were written", buf.Len())
	}
	if err := w.Result(Result{}, make([]byte, MaxMessage)); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("writing an oversize result: %v", err)
	}
	// The largest unit that fits does go through.
	if err := w.Unit(Unit{Data: make([]byte, MaxMessage-1-unitHeader)}); err != nil {
		t.Fatal(err)
	}
	if _, p, err := NewReader(&buf).Next(); err != nil || len(p) != MaxMessage-1 {
		t.Fatalf("largest message: %d bytes, %v", len(p), err)
	}

	// Reading: the length is refused before anything is allocated for it.
	var hdr [5]byte
	binary.BigEndian.PutUint32(hdr[:4], MaxMessage+1)
	hdr[4] = byte(MsgUnit)
	if _, _, err := NewReader(bytes.NewReader(hdr[:])).Next(); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("reading an oversize length: %v", err)
	}
	binary.BigEndian.PutUint32(hdr[:4], 0)
	if _, _, err := NewReader(bytes.NewReader(hdr[:])).Next(); err == nil {
		t.Fatal("a zero length was accepted")
	}
}

func TestTruncatedInput(t *testing.T) {
	var buf bytes.Buffer
	if err := NewWriter(&buf).Unit(Unit{Cam: 1, Data: []byte("abcdefgh")}); err != nil {
		t.Fatal(err)
	}
	whole := buf.Bytes()
	for cut := 1; cut < len(whole); cut++ {
		_, _, err := NewReader(bytes.NewReader(whole[:cut])).Next()
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("cut at %d: %v, want unexpected EOF", cut, err)
		}
	}
	if _, _, err := NewReader(bytes.NewReader(nil)).Next(); err != io.EOF {
		t.Fatalf("empty input: %v, want io.EOF", err)
	}

	if _, err := DecodeUnit(make([]byte, unitHeader-1)); err == nil {
		t.Fatal("a short unit was decoded")
	}
	if _, _, err := DecodeResult([]byte{0, 0}); err == nil {
		t.Fatal("a short result was decoded")
	}
	if _, _, err := DecodeResult([]byte{0, 0, 0, 9, '{', '}'}); err == nil {
		t.Fatal("a result with a header longer than the message was decoded")
	}
	if _, _, err := DecodeResult([]byte{0, 0, 0, 2, '{', 'x'}); err == nil {
		t.Fatal("a result with a broken header was decoded")
	}
}

// chunkWriter hands every Write to the underlying buffer a few bytes
// at a time, yielding in between, so that writers which did not hold a
// lock around a whole message would interleave.
type chunkWriter struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *chunkWriter) Write(p []byte) (int, error) {
	for i := 0; i < len(p); i += 7 {
		end := min(i+7, len(p))
		c.mu.Lock()
		c.buf.Write(p[i:end])
		c.mu.Unlock()
		time.Sleep(0)
	}
	return len(p), nil
}

func TestConcurrentWritersDoNotInterleave(t *testing.T) {
	const writers, each = 8, 200
	cw := &chunkWriter{}
	w := NewWriter(cw)
	var wg sync.WaitGroup
	for g := 0; g < writers; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < each; i++ {
				var err error
				switch i % 3 {
				case 0:
					err = w.Unit(Unit{Cam: uint16(g), Data: bytes.Repeat([]byte{byte(g)}, 10+i)})
				case 1:
					err = w.Result(Result{Cam: uint16(g), Width: i}, bytes.Repeat([]byte{byte(g)}, i))
				default:
					err = w.JSON(MsgCamError, CamError{Cam: uint16(g), Error: "x"})
				}
				if err != nil {
					t.Error(err)
					return
				}
			}
		}(g)
	}
	wg.Wait()

	r := NewReader(&cw.buf)
	count := 0
	for {
		typ, p, err := r.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("message %d: %v", count, err)
		}
		count++
		switch typ {
		case MsgUnit:
			u, err := DecodeUnit(p)
			if err != nil {
				t.Fatal(err)
			}
			for _, b := range u.Data {
				if b != byte(u.Cam) {
					t.Fatalf("unit of writer %d holds a byte of writer %d", u.Cam, b)
				}
			}
		case MsgResult:
			res, pic, err := DecodeResult(p)
			if err != nil {
				t.Fatal(err)
			}
			if len(pic) != res.Width {
				t.Fatalf("picture of %d bytes, want %d", len(pic), res.Width)
			}
			for _, b := range pic {
				if b != byte(res.Cam) {
					t.Fatalf("result of writer %d holds a byte of writer %d", res.Cam, b)
				}
			}
		case MsgCamError:
			var ce CamError
			mustJSON(t, p, &ce)
		default:
			t.Fatalf("unexpected type %d", typ)
		}
	}
	if count != writers*each {
		t.Fatalf("%d messages read, want %d", count, writers*each)
	}
}
