// Package worker is the detection worker: the part of local detection
// that runs in its own process (`raikada worker detect`), so that a
// fault in native code ends the worker and not recording.
//
// The recorder sends each camera's compressed video down the worker's
// standard input. The worker decodes it with the libav already in the
// binary, looks for motion, runs the detector on the processor through
// ONNX Runtime, and answers with what it found on its standard output.
// The protocol is in internal/detect/proto. Standard output carries
// the protocol and nothing else; everything for people goes to
// standard error.
//
// Tracking and events are the recorder's work, not the worker's.
package worker

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"sync"
	"time"

	"github.com/asticode/go-astiav"

	"github.com/bluenviron/mediamtx/internal/detect/motion"
	"github.com/bluenviron/mediamtx/internal/detect/proto"
)

// Fixed values. They are not settings.
const (
	// examineEvery is how often a camera's picture is examined. A
	// camera that sends keyframes only has every picture examined.
	examineEvery = 200 * time.Millisecond
	// reorderSlack is how much older than the last examined picture a
	// picture may be and still count as the same stretch of video.
	reorderSlack = time.Second
	// recheckEvery: with no motion the detector still runs this often
	// while its last run on that camera found something.
	recheckEvery = 10 * time.Second
	// camErrorEvery is the least time between two error reports for
	// one camera.
	camErrorEvery = 30 * time.Second
	// pictureScore is the score from which a picture is attached to a
	// result, and pictureEvery the least time between two of a camera.
	pictureScore = 0.5
	pictureEvery = 500 * time.Millisecond
	// pictureQuality is the JPEG quality of an attached picture.
	pictureQuality = 80
)

// Exit statuses of Main.
const (
	exitOK    = 0
	exitLost  = 1 // the recorder stopped reading
	exitFatal = 2 // after MsgFatal
)

// Main runs the detection worker until its input ends and returns the
// process's exit status: 0 when the input ended, 2 after a fatal error
// (reported with MsgFatal first), 1 when the output could not be
// written.
//
// The process that runs it calls LowerPriority first.
func Main(in io.Reader, out io.Writer, errw io.Writer) int {
	// libav's own messages would only bury ours: a camera whose video
	// does not decode is reported with MsgCamError.
	astiav.SetLogLevel(astiav.LogLevelFatal)

	w := proto.NewWriter(out)
	r := proto.NewReader(bufio.NewReaderSize(in, 256<<10))
	fatal := func(sentence string) int {
		fmt.Fprintln(errw, "detection worker:", sentence)
		_ = w.JSON(proto.MsgFatal, proto.Fatal{Error: sentence})
		return exitFatal
	}

	typ, p, err := r.Next()
	if errors.Is(err, io.EOF) {
		return exitOK
	}
	if err != nil {
		return fatal(fmt.Sprintf("The worker could not read what the recorder sent: %v.", err))
	}
	if typ != proto.MsgConfig {
		return fatal("The recorder did not start the detection worker the way it expects.")
	}
	var cfg proto.Config
	if err := json.Unmarshal(p, &cfg); err != nil {
		return fatal(fmt.Sprintf("The worker could not read its configuration: %v.", err))
	}
	if cfg.Version != proto.Version {
		return fatal(fmt.Sprintf(
			"The recorder and its detection worker do not speak the same version (recorder %d, worker %d).",
			cfg.Version, proto.Version))
	}

	det, err := openDetector(cfg)
	if err != nil {
		return fatal(err.Error())
	}
	// Face recognition is extra. Its models failing to load is said
	// in Ready and never stops detection.
	var faces faceModels
	faceError := ""
	if cfg.FaceFinder != "" || cfg.FaceEmbedder != "" {
		fs, ferr := openFaces(cfg)
		if ferr != nil {
			faceError = ferr.Error()
			fmt.Fprintln(errw, "detection worker: face recognition is off:", faceError)
		} else {
			faces = fs
		}
	}
	e := newEngine(w, errw, det)
	e.startFaces(faces)
	defer e.shutdown()

	if err := w.JSON(proto.MsgReady, proto.Ready{
		Version:   proto.Version,
		Input:     [2]int{det.inW, det.inH},
		Layout:    det.layout.name,
		Faces:     faces != nil,
		FaceError: faceError,
	}); err != nil {
		return exitLost
	}

	for {
		typ, p, err := r.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			e.drain()
			if e.fatalSent() {
				return exitFatal
			}
			return fatal(fmt.Sprintf("The worker could not read what the recorder sent: %v.", err))
		}
		switch typ {
		case proto.MsgOpen:
			var o proto.Open
			if err := json.Unmarshal(p, &o); err != nil {
				fmt.Fprintln(errw, "detection worker: unreadable open message:", err)
				continue
			}
			e.open(o)
		case proto.MsgClose:
			var c proto.Close
			if err := json.Unmarshal(p, &c); err != nil {
				fmt.Fprintln(errw, "detection worker: unreadable close message:", err)
				continue
			}
			e.close(c.Cam)
		case proto.MsgUnit:
			u, err := proto.DecodeUnit(p)
			if err != nil {
				fmt.Fprintln(errw, "detection worker:", err)
				continue
			}
			e.unit(u)
		case proto.MsgFaces:
			req, pic, err := proto.DecodeFaces(p)
			if err != nil {
				fmt.Fprintln(errw, "detection worker:", err)
				continue
			}
			e.faces(req, pic)
		default:
			fmt.Fprintf(errw, "detection worker: message of unknown type %d ignored\n", typ)
		}
		if e.lost() {
			return exitLost
		}
	}

	// The input ended: finish the pictures that are waiting, then go.
	e.drain()
	switch {
	case e.fatalSent():
		return exitFatal
	case e.lost():
		return exitLost
	}
	return exitOK
}

// item is one examined picture on its way out.
type item struct {
	res  proto.Result
	jpeg []byte
	// What the detector needs; nil once it has run or when it is not
	// to run on this picture.
	rgb []byte
	lb  letterbox
	at  time.Time
	// state is itemReady, itemWaiting or itemRunning.
	state int
}

const (
	itemReady   = iota // the result can be written
	itemWaiting        // in the camera's waiting place
	itemRunning        // the detector is on it
)

// camQueue is the part of a camera both goroutines use, under the
// engine's lock. Results leave in the order of their pictures: a
// result behind a picture the detector has not finished waits for it.
type camQueue struct {
	items []*item
	// skipped counts pictures with motion that were replaced in the
	// waiting place since the last result.
	skipped int
	// found: the detector's last run on this camera found something.
	found bool
	// closed: the camera was closed; what is still running is dropped.
	closed bool
	// lastPicture is the time of the last picture attached to a
	// result. Only the detector's goroutine uses it.
	lastPicture time.Time
	hasPicture  bool
}

// engine holds the cameras and runs the detector.
type engine struct {
	w    *proto.Writer
	errw io.Writer
	det  *detector

	// cams belongs to the goroutine that reads messages.
	cams map[uint16]*camera

	mu   sync.Mutex
	cond *sync.Cond
	// order is the cameras' queues in the order they are taken in
	// turn; next is where the next turn starts.
	order []*camQueue
	next  int
	// ending: no more pictures will come; the detector's goroutine
	// leaves when nothing waits.
	ending bool
	// writeErr: a result could not be written. fatal: MsgFatal was sent.
	writeErr error
	fatal    bool

	wg   sync.WaitGroup
	done bool

	// Face recognition; see faceloop.go. faceModels is nil when the
	// face models are not open.
	faceModels faceModels
	faceJobs   chan faceJob
	faceWG     sync.WaitGroup
}

func newEngine(w *proto.Writer, errw io.Writer, det *detector) *engine {
	e := &engine{w: w, errw: errw, det: det, cams: map[uint16]*camera{}}
	e.cond = sync.NewCond(&e.mu)
	e.wg.Add(1)
	go e.detectLoop()
	return e
}

func (e *engine) lost() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.writeErr != nil
}

func (e *engine) fatalSent() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.fatal
}

// drain lets the detector finish what waits and stops its goroutine.
func (e *engine) drain() {
	e.mu.Lock()
	e.ending = true
	e.cond.Broadcast()
	e.mu.Unlock()
	e.wg.Wait()
}

// shutdown stops the detector's goroutine and frees every decoder,
// the model and the runtime. Nothing of the worker runs after it.
func (e *engine) shutdown() {
	if e.done {
		return
	}
	e.done = true
	e.stopFaces()
	e.drain()
	for id, c := range e.cams {
		c.free()
		delete(e.cams, id)
	}
	e.det.close()
}

func (e *engine) open(o proto.Open) {
	e.close(o.Cam)
	c, err := newCamera(o)
	if err != nil {
		e.camError(o.Cam, nil, err)
		return
	}
	e.cams[o.Cam] = c
	e.mu.Lock()
	e.order = append(e.order, c.q)
	e.mu.Unlock()
}

func (e *engine) close(id uint16) {
	c := e.cams[id]
	if c == nil {
		return
	}
	delete(e.cams, id)
	e.mu.Lock()
	c.q.closed = true
	c.q.items = nil
	for i, q := range e.order {
		if q == c.q {
			e.order = append(e.order[:i], e.order[i+1:]...)
			if e.next > i {
				e.next--
			}
			break
		}
	}
	e.mu.Unlock()
	c.free()
}

// camError reports a camera's trouble to the recorder, at most once
// in camErrorEvery for a camera that is open.
func (e *engine) camError(id uint16, c *camera, err error) {
	now := time.Now()
	if c != nil {
		if !c.lastErr.IsZero() && now.Sub(c.lastErr) < camErrorEvery {
			return
		}
		c.lastErr = now
	}
	if werr := e.w.JSON(proto.MsgCamError, proto.CamError{Cam: id, Error: err.Error()}); werr != nil {
		e.mu.Lock()
		e.writeErr = werr
		e.mu.Unlock()
	}
}

// unit decodes one unit of a camera and examines the pictures that
// are due.
func (e *engine) unit(u proto.Unit) {
	c := e.cams[u.Cam]
	if c == nil {
		return
	}
	var perr error
	err := c.decode(u, func(f *astiav.Frame, at time.Time) {
		if perr == nil {
			perr = e.picture(c, f, at)
		}
	})
	if err == nil {
		err = perr
	}
	if err != nil {
		e.camError(c.id, c, err)
		c.failed()
	}
}

// picture examines a decoded picture when one is due: the motion gate
// first, and the detector when the gate passes, on the camera's first
// picture, or every recheckEvery while something was last found.
func (e *engine) picture(c *camera, f *astiav.Frame, at time.Time) error {
	if !c.sparse && c.examined {
		// A picture a little older than the last one examined is a
		// picture shown out of order (video with B-frames), not a
		// clock set back.
		if since := at.Sub(c.lastExam); since > -reorderSlack && since < examineEvery {
			return nil
		}
	}
	rgb, lb, err := c.scale(f, e.det.inW, e.det.inH)
	if err != nil {
		return err
	}
	var gw, gh int
	c.grey, gw, gh = motion.GreyFromRGB(c.grey, rgb, lb.w, lb.h, lb.w*3)
	moved := c.gate.Feed(c.grey, gw, gh)
	first := !c.examined
	c.examined = true
	c.lastExam = at

	it := &item{
		res: proto.Result{
			Cam:    c.id,
			At:     at.UnixMicro(),
			Width:  f.Width(),
			Height: f.Height(),
			Motion: moved,
		},
		at: at,
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	if e.fatal {
		return nil
	}
	q := c.q
	recheck := q.found && (at.Sub(c.lastInfer) >= recheckEvery || at.Before(c.lastInfer))
	if !moved && !first && !recheck {
		q.items = append(q.items, it)
		e.flush(q)
		return nil
	}

	c.lastInfer = at
	it.rgb, it.lb, it.state = rgb, lb, itemWaiting
	// The waiting place holds one picture: a newer one replaces an
	// older one the detector has not started on.
	for i, old := range q.items {
		if old.state == itemWaiting {
			q.items = append(q.items[:i], q.items[i+1:]...)
			q.skipped++
			break
		}
	}
	q.items = append(q.items, it)
	e.flush(q)
	e.cond.Signal()
	return nil
}

// flush writes the results at the head of a camera's queue that are
// ready. The caller holds the lock.
func (e *engine) flush(q *camQueue) {
	for len(q.items) > 0 && q.items[0].state == itemReady {
		it := q.items[0]
		q.items[0] = nil
		q.items = q.items[1:]
		if e.writeErr != nil {
			continue
		}
		it.res.Skipped = q.skipped
		q.skipped = 0
		if err := e.w.Result(it.res, it.jpeg); err != nil {
			e.writeErr = err
		}
	}
	if len(q.items) == 0 {
		q.items = nil
	}
}

// take returns the next waiting picture, taking the cameras in turn.
// The caller holds the lock.
func (e *engine) take() (*camQueue, *item) {
	n := len(e.order)
	for k := 0; k < n; k++ {
		i := (e.next + k) % n
		q := e.order[i]
		for _, it := range q.items {
			if it.state == itemWaiting {
				it.state = itemRunning
				e.next = (i + 1) % n
				return q, it
			}
		}
	}
	return nil, nil
}

// detectLoop is the one goroutine that runs the detector.
func (e *engine) detectLoop() {
	defer e.wg.Done()
	for {
		e.mu.Lock()
		var q *camQueue
		var it *item
		for {
			if e.fatal || e.writeErr != nil {
				e.mu.Unlock()
				return
			}
			if q, it = e.take(); it != nil {
				break
			}
			if e.ending {
				e.mu.Unlock()
				return
			}
			e.cond.Wait()
		}
		e.mu.Unlock()

		dets, took, err := e.det.run(it.rgb, it.lb.w*3, it.lb)
		var pic []byte
		if err == nil && e.wantPicture(q, it, dets) {
			pic = encodeJPEG(it.rgb, it.lb.w, it.lb.h)
		}

		e.mu.Lock()
		if err != nil {
			// A model that fails on a picture will fail on the next:
			// say so and let the recorder start a new worker.
			sentence := fmt.Sprintf("The detection model failed on a picture: %v.", err)
			fmt.Fprintln(e.errw, "detection worker:", sentence)
			_ = e.w.JSON(proto.MsgFatal, proto.Fatal{Error: sentence})
			e.fatal = true
			e.mu.Unlock()
			return
		}
		it.rgb = nil
		it.jpeg = pic
		it.res.Inferred = true
		it.res.InferMS = float64(took.Microseconds()) / 1000
		it.res.Detections = dets
		it.state = itemReady
		q.found = len(dets) > 0
		if !q.closed {
			e.flush(q)
		}
		e.mu.Unlock()
	}
}

// wantPicture reports whether this result carries its picture: a
// detection scores pictureScore or more, and the camera's last
// picture is at least pictureEvery older.
func (e *engine) wantPicture(q *camQueue, it *item, dets []proto.Detection) bool {
	good := false
	for _, d := range dets {
		if d.Score >= pictureScore {
			good = true
			break
		}
	}
	if !good {
		return false
	}
	if q.hasPicture {
		if since := it.at.Sub(q.lastPicture); since >= 0 && since < pictureEvery {
			return false
		}
	}
	q.hasPicture = true
	q.lastPicture = it.at
	return true
}

// encodeJPEG encodes packed RGB of w x h. It returns nil when the
// picture cannot be encoded; the result then goes without one.
func encodeJPEG(rgb []byte, w, h int) []byte {
	if w <= 0 || h <= 0 || len(rgb) < w*h*3 {
		return nil
	}
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for i, o := 0, 0; i < w*h*3; i, o = i+3, o+4 {
		img.Pix[o] = rgb[i]
		img.Pix[o+1] = rgb[i+1]
		img.Pix[o+2] = rgb[i+2]
		img.Pix[o+3] = 0xff
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: pictureQuality}); err != nil {
		return nil
	}
	return buf.Bytes()
}
