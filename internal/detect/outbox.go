package detect

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/bluenviron/mediamtx/internal/detect/proto"
)

// queueSize is how many units of one camera wait for the worker.
const queueSize = 64

// maxUnit is the largest unit sent: the protocol's limit less the
// unit's own header.
const maxUnit = proto.MaxMessage - 64

// control is a message waiting to be written: JSON, or (faces set) a
// faces request with its picture.
type control struct {
	t     proto.MsgType
	v     any
	faces *facesOut
}

// facesOut is a faces request waiting to be written.
type facesOut struct {
	req  proto.FacesRequest
	jpeg []byte
}

// camQueue is the units of one camera waiting for the worker.
type camQueue struct {
	cam   uint16
	units []proto.Unit
	// dropping: units are left out until the next one that can be
	// decoded on its own. It starts true, because decoding can only
	// start at such a unit.
	dropping bool
	closed   bool
}

// outbox is everything waiting to be written to the worker. Putting
// something in never waits for the worker: one goroutine (run) does
// the writing, and nothing holds the lock while it writes.
type outbox struct {
	mu       sync.Mutex
	controls []control
	cams     []*camQueue
	next     int // the camera whose turn it is
	closed   bool

	wake chan struct{}
	// writing is when the write in progress began (unix nanoseconds),
	// or 0 when none is in progress.
	writing atomic.Int64
	// dropped counts the units left out because a queue was full.
	dropped atomic.Uint64
}

func newOutbox() *outbox {
	return &outbox{wake: make(chan struct{}, 1)}
}

func (o *outbox) signal() {
	select {
	case o.wake <- struct{}{}:
	default:
	}
}

// send queues a JSON message. Messages go out before units, in order.
func (o *outbox) send(t proto.MsgType, v any) {
	o.mu.Lock()
	if !o.closed {
		o.controls = append(o.controls, control{t: t, v: v})
	}
	o.mu.Unlock()
	o.signal()
}

// sendFaces queues a faces request. It goes out in order with the JSON
// messages, before units.
func (o *outbox) sendFaces(req proto.FacesRequest, jpeg []byte) {
	o.mu.Lock()
	if !o.closed {
		o.controls = append(o.controls, control{t: proto.MsgFaces, faces: &facesOut{req, jpeg}})
	}
	o.mu.Unlock()
	o.signal()
}

// open adds a camera's queue.
func (o *outbox) open(cam uint16) *camQueue {
	q := &camQueue{cam: cam, dropping: true}
	o.mu.Lock()
	if o.closed {
		q.closed = true
	} else {
		o.cams = append(o.cams, q)
	}
	o.mu.Unlock()
	return q
}

// remove takes a camera's queue away with whatever it still holds.
func (o *outbox) remove(q *camQueue) {
	o.mu.Lock()
	q.closed = true
	q.units = nil
	for i, c := range o.cams {
		if c == q {
			o.cams = append(o.cams[:i], o.cams[i+1:]...)
			break
		}
	}
	o.mu.Unlock()
}

// wants says what a camera's queue takes at this moment: nothing when
// it is closed, and only a unit that can be decoded on its own while
// it is dropping. The stream callback asks before it copies a unit.
func (o *outbox) wants(q *camQueue) (closed, keysOnly bool) {
	o.mu.Lock()
	closed, keysOnly = q.closed, q.dropping
	o.mu.Unlock()
	return closed, keysOnly
}

// push queues one unit of a camera and returns at once. When the queue
// is full the unit is dropped, and so is everything after it until the
// next unit that can be decoded on its own.
func (o *outbox) push(q *camQueue, u proto.Unit) {
	o.mu.Lock()
	switch {
	case q.closed:
		o.mu.Unlock()
		return
	case q.dropping && !u.Key:
		o.mu.Unlock()
		return
	case len(q.units) >= queueSize || len(u.Data) > maxUnit:
		q.dropping = true
		o.mu.Unlock()
		o.dropped.Add(1)
		return
	}
	q.dropping = false
	q.units = append(q.units, u)
	o.mu.Unlock()
	o.signal()
}

// close empties the outbox and makes it refuse anything more.
func (o *outbox) close() {
	o.mu.Lock()
	o.closed = true
	o.controls = nil
	for _, q := range o.cams {
		q.closed = true
		q.units = nil
	}
	o.cams = nil
	o.mu.Unlock()
	o.signal()
}

// take returns the next thing to write: a waiting message, or else one
// unit of the next camera in turn that has any.
func (o *outbox) take() (c control, u proto.Unit, kind int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.controls) > 0 {
		c = o.controls[0]
		o.controls = o.controls[1:]
		return c, u, takeControl
	}
	for i := 0; i < len(o.cams); i++ {
		q := o.cams[(o.next+i)%len(o.cams)]
		if len(q.units) == 0 {
			continue
		}
		u = q.units[0]
		q.units[0] = proto.Unit{}
		q.units = q.units[1:]
		o.next = (o.next + i + 1) % len(o.cams)
		return c, u, takeUnit
	}
	return c, u, takeNothing
}

const (
	takeNothing = iota
	takeControl
	takeUnit
)

// run writes what is waiting until done is closed or a write fails;
// a failure is returned.
func (o *outbox) run(w *proto.Writer, done <-chan struct{}) error {
	for {
		select {
		case <-done:
			return nil
		case <-o.wake:
		}
		for {
			c, u, kind := o.take()
			if kind == takeNothing {
				break
			}
			o.writing.Store(time.Now().UnixNano())
			var err error
			switch {
			case kind == takeControl && c.faces != nil:
				err = w.Faces(c.faces.req, c.faces.jpeg)
			case kind == takeControl:
				err = w.JSON(c.t, c.v)
			default:
				err = w.Unit(u)
			}
			o.writing.Store(0)
			if err != nil {
				return err
			}
			select {
			case <-done:
				return nil
			default:
			}
		}
	}
}

// stalled says whether one write has been blocked for longer than d.
func (o *outbox) stalled(d time.Duration) bool {
	since := o.writing.Load()
	return since != 0 && time.Since(time.Unix(0, since)) > d
}
