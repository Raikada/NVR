package detect

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/detect/proto"
	"github.com/bluenviron/mediamtx/internal/detect/track"
	"github.com/bluenviron/mediamtx/internal/logger"
	"github.com/bluenviron/mediamtx/internal/store"
	"github.com/bluenviron/mediamtx/internal/stream"
	"github.com/bluenviron/mediamtx/internal/unit"
)

// session is the life of one worker process.
type session struct {
	s    *Service
	r    *run
	proc *Process
	cfg  proto.Config // what the worker was started with
	out  *outbox
	jobs chan<- job

	done       chan struct{} // closed when the session ends
	readerDone chan struct{} // closed when the worker's output has been read to its end
	readErr    error         // why reading ended; set before readerDone closes
	wg         sync.WaitGroup

	// The rest belongs to the goroutine that runs serve.
	ready         bool
	watches       map[string]*watch // by camera id
	byNum         map[uint16]*watch
	nextNum       uint16
	opened        chan openResult
	nextReconcile time.Time
	// planned: the recorder ends this worker itself, to start another
	// with or without the face models.
	planned bool
}

// watch is one camera in a session.
type watch struct {
	cam *camera
	// reader is the open attempt in progress or the open reader; nil
	// while waiting for retryAt.
	reader  *camReader
	open    bool
	num     uint16
	retryAt time.Time
}

// camReader is detection as a reader of one camera's path.
type camReader struct {
	// lost is set by the path when the stream has gone.
	lost atomic.Bool

	path   defs.Path
	stream *stream.Stream
	rdr    *stream.Reader
	out    *outbox
	queue  *camQueue
	// callback is what the stream calls with every unit.
	callback stream.OnDataFunc
}

// Close implements defs.Reader. The path calls it when the stream
// ends; it must not wait for anything.
func (c *camReader) Close() { c.lost.Store(true) }

// APIReaderDescribe implements defs.Reader. Detection is not a viewer,
// so it is not listed among a path's readers.
func (c *camReader) APIReaderDescribe() *defs.APIPathReader {
	return &defs.APIPathReader{Type: defs.APIPathReaderTypeHidden, ID: ""}
}

type openResult struct {
	cameraID string
	reader   *camReader
	res      *defs.PathAddReaderRes
	err      error
}

type message struct {
	t proto.MsgType
	p []byte
}

// readerLog is what a stream reader logs through.
type readerLog struct {
	s    *Service
	name string
}

func (l readerLog) Log(level logger.Level, format string, args ...any) {
	l.s.logf(level, "camera "+l.name+": "+format, args...)
}

// session starts one worker and serves it until it ends or the run is
// stopped. It returns why the worker ended, for a person to read, and
// whether the recorder ended it on purpose to start another (planned).
func (s *Service) session(ctx context.Context, r *run, cfg proto.Config, jobs chan<- job) (string, bool) {
	proc, err := s.d.Spawn()
	if err != nil {
		return "it could not be started: " + err.Error(), false
	}
	se := &session{
		s: s, r: r, proc: proc, cfg: cfg, out: newOutbox(), jobs: jobs,
		done:       make(chan struct{}),
		readerDone: make(chan struct{}),
		watches:    map[string]*watch{},
		byNum:      map[uint16]*watch{},
		opened:     make(chan openResult),
	}

	msgs := make(chan message, 16)
	go func() {
		defer close(se.readerDone)
		defer close(msgs)
		rd := proto.NewReader(bufio.NewReaderSize(proc.Out, 64<<10))
		for {
			t, p, err := rd.Next()
			if err != nil {
				se.readErr = err
				return
			}
			m := message{t, append([]byte(nil), p...)}
			select {
			case msgs <- m:
			case <-se.done:
				// Keep reading to the end so the worker is never
				// blocked on its output while it is being stopped.
			}
		}
	}()

	writeErr := make(chan error, 1)
	se.wg.Add(1)
	go func() {
		defer se.wg.Done()
		if err := se.out.run(proto.NewWriter(proc.In), se.done); err != nil {
			writeErr <- err
		}
	}()

	se.out.send(proto.MsgConfig, cfg)
	reason := se.serve(ctx, msgs, writeErr)
	ended := se.shutdown()
	if reason == "" {
		reason = ended
	}
	return reason, se.planned
}

// serve is the session's loop. It returns why the session must end, or
// "" when the worker ended by itself (shutdown then says how).
func (se *session) serve(ctx context.Context, msgs <-chan message, writeErr <-chan error) string {
	s := se.s
	readyTimer := time.NewTimer(s.t.ready)
	defer readyTimer.Stop()
	tick := time.NewTicker(s.t.tick)
	defer tick.Stop()

	for {
		select {
		case <-ctx.Done():
			return "the recorder switched it off"

		case m, ok := <-msgs:
			if !ok {
				if se.readErr != nil && !errors.Is(se.readErr, io.EOF) {
					return "it sent something the recorder could not read: " + se.readErr.Error()
				}
				return ""
			}
			switch m.t {
			case proto.MsgReady:
				var ready proto.Ready
				if err := json.Unmarshal(m.p, &ready); err != nil || ready.Version != proto.Version {
					return "it speaks another version of the protocol than the recorder"
				}
				if !se.ready {
					se.ready = true
					readyTimer.Stop()
					s.logf(logger.Info, "the detection worker is ready (model input %dx%d, layout %s)",
						ready.Input[0], ready.Input[1], ready.Layout)
					se.r.set(StateRunning, "")
					se.facesReady(ready)
					se.reconcile(ctx)
				}
			case proto.MsgResult:
				if se.ready {
					se.result(m.p)
				}
			case proto.MsgFaceResult:
				se.faceResult(m.p)
			case proto.MsgCamError:
				var ce proto.CamError
				if err := json.Unmarshal(m.p, &ce); err == nil {
					if w := se.byNum[ce.Cam]; w != nil {
						s.logf(logger.Warn, "camera %s: the detection worker could not use its video: %s", w.cam.name, ce.Error)
					}
				}
			case proto.MsgFatal:
				var f proto.Fatal
				if err := json.Unmarshal(m.p, &f); err != nil || f.Error == "" {
					return "it gave up without saying why"
				}
				return f.Error
			}

		case <-writeErr:
			// The worker no longer takes input: it has ended or is
			// about to. How it ended says more than the write error.
			return ""

		case <-readyTimer.C:
			if !se.ready {
				return fmt.Sprintf("it did not answer within %s", waitText(s.t.ready))
			}

		case res := <-se.opened:
			se.onOpened(res)

		case <-tick.C:
			if se.out.stalled(s.t.writeStall) {
				return fmt.Sprintf("it took no video for %s", waitText(s.t.writeStall))
			}
			se.tickTrackers()
			if !se.ready {
				continue
			}
			se.dropLost()
			if !time.Now().Before(se.nextReconcile) {
				// The face models were installed or removed: this
				// worker is replaced by one started with what is
				// there now.
				if reason, changed := se.faceFilesChanged(); changed {
					se.planned = true
					return reason
				}
				se.reconcile(ctx)
			}
			se.openDue()
		}
	}
}

// shutdown ends the worker and everything of the session, and says how
// the worker ended.
func (se *session) shutdown() string {
	s := se.s
	close(se.done)
	se.facesGone()
	for id, w := range se.watches {
		se.closeWatch(w)
		delete(se.watches, id)
	}
	se.out.close()
	se.proc.In.Close() //nolint:errcheck

	// Closing its input is how the worker is asked to leave. One that
	// does not is killed.
	grace := time.NewTimer(s.t.stopGrace)
	select {
	case <-se.readerDone:
	case <-grace.C:
		se.proc.Kill()
		<-se.readerDone
	}
	grace.Stop()
	err := se.proc.Wait()
	se.proc.Kill()
	se.wg.Wait()

	se.r.mu.Lock()
	se.r.watched = 0
	se.r.mu.Unlock()

	said := strings.TrimSpace(se.proc.Stderr())
	if said != "" {
		s.logf(logger.Info, "the detection worker said: %s", said)
	}
	ended := "it ended"
	if err != nil {
		ended = "it ended (" + err.Error() + ")"
	}
	if i := strings.LastIndexByte(said, '\n'); i >= 0 {
		said = strings.TrimSpace(said[i+1:])
	}
	if said != "" && err != nil {
		ended += ": " + said
	}
	return ended
}

func newPrefix() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:]) + "-"
}

// reconcile compares the cameras with what is watched: new ones are
// added, and removed, renamed or changed ones are closed.
func (se *session) reconcile(ctx context.Context) {
	s := se.s
	se.nextReconcile = time.Now().Add(s.t.reconcile)
	defer se.openDue()

	lctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	list, err := s.d.Cameras.List(lctx, store.ListCamerasFilter{})
	if err != nil {
		s.logf(logger.Warn, "the cameras could not be listed: %v", err)
		return
	}
	type want struct {
		name, path string
		sparse     bool
	}
	wanted := map[string]want{}
	for _, c := range list {
		if !c.Enabled || c.Name == "" {
			continue
		}
		sub, err := s.d.Cameras.SubStreamURL(lctx, c.ID)
		if err != nil {
			// Not knowing is not the same as having none: leave the
			// camera as it is until the question can be answered.
			if w := se.watches[c.ID]; w != nil && w.cam.name == c.Name {
				wanted[c.ID] = want{w.cam.name, w.cam.path, w.cam.sparse}
			}
			continue
		}
		if sub != "" {
			wanted[c.ID] = want{c.Name, c.Name + "_sub", false}
		} else {
			wanted[c.ID] = want{c.Name, c.Name, true}
		}
	}

	for id, w := range se.watches {
		if n, ok := wanted[id]; ok && n.path == w.cam.path && n.sparse == w.cam.sparse {
			continue
		}
		se.closeWatch(w)
		delete(se.watches, id)
	}
	se.r.mu.Lock()
	for id, c := range se.r.cams {
		if n, ok := wanted[id]; !ok || n.path != c.path || n.sparse != c.sparse {
			delete(se.r.cams, id)
		}
	}
	for id, n := range wanted {
		if se.watches[id] != nil {
			continue
		}
		c := se.r.cams[id]
		if c == nil {
			c = &camera{id: id, name: n.name, path: n.path, sparse: n.sparse, tracker: track.New(newPrefix(), n.sparse)}
			se.r.cams[id] = c
		}
		se.watches[id] = &watch{cam: c}
	}
	se.r.mu.Unlock()
}

// openDue starts opening every camera whose time to be tried has come.
func (se *session) openDue() {
	now := time.Now()
	for _, w := range se.watches {
		if w.reader != nil || now.Before(w.retryAt) {
			continue
		}
		reader := &camReader{}
		w.reader = reader
		id, path := w.cam.id, w.cam.path
		se.wg.Add(1)
		go func() {
			defer se.wg.Done()
			// This can take a while (a path that starts on demand),
			// which is why it is not done on the session's loop.
			res, err := se.s.d.Paths.AddReader(defs.PathAddReaderReq{
				Author:        reader,
				AccessRequest: defs.PathAccessRequest{Name: path, SkipAuth: true},
			})
			select {
			case se.opened <- openResult{id, reader, res, err}:
			case <-se.done:
				if err == nil {
					res.Path.RemoveReader(defs.PathRemoveReaderReq{Author: reader})
				}
			}
		}()
	}
}

// onOpened takes the answer to an open attempt.
func (se *session) onOpened(o openResult) {
	s := se.s
	w := se.watches[o.cameraID]
	if w == nil || w.reader != o.reader {
		// The camera was removed or changed meanwhile.
		if o.err == nil {
			se.release(o.reader, o.res.Path, nil, nil)
		}
		return
	}
	retry := func() {
		w.reader = nil
		w.retryAt = time.Now().Add(s.t.reopen)
	}
	if o.err != nil {
		// Usually the camera is not connected yet. Not worth a log
		// line every 15 s.
		retry()
		return
	}
	medi, forma, codec, conv, ok := pickVideo(o.res.Stream.Desc)
	if !ok {
		se.release(o.reader, o.res.Path, nil, nil)
		retry()
		return
	}
	num, ok := se.freeNum()
	if !ok {
		se.release(o.reader, o.res.Path, nil, nil)
		retry()
		return
	}

	r := o.reader
	r.path = o.res.Path
	r.stream = o.res.Stream
	r.queue = se.out.open(num)
	se.out.send(proto.MsgOpen, proto.Open{Cam: num, Codec: codec, Sparse: w.cam.sparse})

	r.out = se.out
	out, queue, sparse, now := se.out, r.queue, w.cam.sparse, s.d.Now
	r.callback = func(u *unit.Unit) error {
		// This runs for every unit of the camera. It copies the unit
		// and returns; it never waits for the worker.
		if u.NilPayload() {
			return nil
		}
		// Only what will be queued is copied: a unit the worker
		// cannot start from is not built at all when the camera
		// sends keyframes only or its queue is waiting for one.
		closed, keysOnly := out.wants(queue)
		if closed {
			return nil
		}
		data, key := conv(u.Payload, sparse || keysOnly)
		if len(data) == 0 || (sparse && !key) {
			return nil
		}
		out.push(queue, proto.Unit{Cam: num, Key: key, At: unitTime(u.NTP, now()), Data: data})
		return nil
	}
	r.rdr = &stream.Reader{Parent: readerLog{s, w.cam.name}}
	r.rdr.OnData(medi, forma, r.callback)
	o.res.Stream.AddReader(r.rdr)

	w.open = true
	w.num = num
	se.byNum[num] = w
	se.r.mu.Lock()
	se.r.watched++
	se.r.mu.Unlock()
	mode := "every picture"
	if sparse {
		mode = "keyframes only"
	}
	s.logf(logger.Info, "watching camera %s on path %s (%s, %s)", w.cam.name, w.cam.path, codec, mode)
}

// clockSlack is how far a unit's own time may be from the recorder's
// clock and still be used.
const clockSlack = 2 * time.Second

// unitTime is the time a unit's picture counts as taken. A stream
// normally carries the recorder's own clock; one that carries the
// camera's may be hours off, and tracking compares these times with
// the recorder's clock, so such a time is replaced by now.
func unitTime(ntp, now time.Time) time.Time {
	if ntp.IsZero() {
		return now
	}
	if d := ntp.Sub(now); d > clockSlack || d < -clockSlack {
		return now
	}
	return ntp
}

// freeNum returns a camera number no open camera of this session has.
func (se *session) freeNum() (uint16, bool) {
	for i := 0; i < 1<<16; i++ {
		se.nextNum++
		if _, used := se.byNum[se.nextNum]; !used {
			return se.nextNum, true
		}
	}
	return 0, false
}

// release gives a reader back to its stream and path, off the
// session's loop.
func (se *session) release(reader *camReader, path defs.Path, strm *stream.Stream, rdr *stream.Reader) {
	se.wg.Add(1)
	go func() {
		defer se.wg.Done()
		if strm != nil && rdr != nil {
			strm.RemoveReader(rdr)
		}
		if path != nil {
			path.RemoveReader(defs.PathRemoveReaderReq{Author: reader})
		}
	}()
}

// closeWatch stops watching a camera. The watch can be opened again.
func (se *session) closeWatch(w *watch) {
	r := w.reader
	w.reader = nil
	if !w.open {
		// An open attempt in progress, if any, finds that the watch
		// no longer has its reader and releases it.
		return
	}
	w.open = false
	delete(se.byNum, w.num)
	se.out.remove(r.queue)
	se.out.send(proto.MsgClose, proto.Close{Cam: w.num})
	se.release(r, r.path, r.stream, r.rdr)
	se.r.mu.Lock()
	if se.r.watched > 0 {
		se.r.watched--
	}
	se.r.mu.Unlock()
}

// dropLost closes the cameras whose stream has gone; they are tried
// again a little later.
func (se *session) dropLost() {
	for _, w := range se.watches {
		if w.open && w.reader.lost.Load() {
			se.closeWatch(w)
			w.retryAt = time.Now().Add(se.s.t.reopen)
		}
	}
}

// result takes one result of the worker to its camera's tracker.
func (se *session) result(p []byte) {
	s := se.s
	res, picture, err := proto.DecodeResult(p)
	if err != nil {
		s.logf(logger.Warn, "a result of the detection worker could not be read: %v", err)
		return
	}
	w := se.byNum[res.Cam]
	if w == nil {
		return // a camera closed meanwhile
	}
	pic := track.Picture{
		At:       time.UnixMicro(res.At),
		Motion:   res.Motion,
		Inferred: res.Inferred,
		JPEG:     picture,
	}
	for _, d := range res.Detections {
		pic.Detections = append(pic.Detections, track.Detection{
			Label: d.Label,
			Score: float64(d.Score),
			Box:   [4]float64{float64(d.Box[0]), float64(d.Box[1]), float64(d.Box[2]), float64(d.Box[3])},
		})
	}
	se.r.mu.Lock()
	se.r.stats.add(s.d.Now(), res)
	out := w.cam.tracker.Feed(pic)
	var seen []defs.DetectedObject
	if s.d.Observe != nil {
		seen = w.cam.tracker.Objects() // a copy, made while the lock is held
	}
	se.r.mu.Unlock()
	if s.d.Observe != nil {
		s.d.Observe(w.cam.id, pic.At, pic.Motion, seen)
	}
	s.emit(se.jobs, w.cam, out)
}

// tickTrackers tells every tracker the time, so that tracks end when a
// camera falls silent.
func (se *session) tickTrackers() {
	s := se.s
	now := s.d.Now()
	type produced struct {
		c   *camera
		out track.Out
	}
	var all []produced
	se.r.mu.Lock()
	for _, c := range se.r.cams {
		if out := c.tracker.Tick(now); len(out.Events) > 0 || len(out.Better) > 0 {
			all = append(all, produced{c, out})
		}
	}
	se.r.mu.Unlock()
	for _, p := range all {
		s.emit(se.jobs, p.c, p.out)
	}
}
