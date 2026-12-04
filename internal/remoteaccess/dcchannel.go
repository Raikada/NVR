package remoteaccess

import (
	"net"
	"sync"
	"time"

	"github.com/pion/datachannel"
	"github.com/pion/webrtc/v4"
)

const (
	// bufferHigh is the queued amount above which a sender waits.
	bufferHigh = 1 << 20
	// bufferLow is the queued amount at which it resumes.
	bufferLow = 256 * 1024
	// readBuffer is the largest message accepted from the other side.
	// Senders keep to maxChunk; WebSocket messages may be larger.
	readBuffer = 64 * 1024
)

// dcChannel is a detached pion data channel as a tunnel Channel.
type dcChannel struct {
	dc  *webrtc.DataChannel
	raw datachannel.ReadWriteCloserDeadliner
	buf []byte

	low    chan struct{}
	closed chan struct{}
	once   sync.Once
}

// newDCChannel detaches an open data channel. Call it from the
// channel's OnOpen callback.
func newDCChannel(dc *webrtc.DataChannel) (*dcChannel, error) {
	raw, err := dc.DetachWithDeadline()
	if err != nil {
		return nil, err
	}
	c := &dcChannel{
		dc:     dc,
		raw:    raw,
		buf:    make([]byte, readBuffer),
		low:    make(chan struct{}, 1),
		closed: make(chan struct{}),
	}
	dc.SetBufferedAmountLowThreshold(bufferLow)
	dc.OnBufferedAmountLow(func() {
		select {
		case c.low <- struct{}{}:
		default:
		}
	})
	return c, nil
}

// ReadMessage implements Channel. One reader at a time.
func (c *dcChannel) ReadMessage() ([]byte, bool, error) {
	n, text, err := c.raw.ReadDataChannel(c.buf)
	if err != nil {
		return nil, false, err
	}
	out := make([]byte, n)
	copy(out, c.buf[:n])
	return out, text, nil
}

// WriteMessage implements Channel.
func (c *dcChannel) WriteMessage(data []byte, text bool) error {
	for c.dc.BufferedAmount() > bufferHigh {
		select {
		case <-c.low:
		case <-c.closed:
			return net.ErrClosed
		case <-time.After(time.Second):
			// Look again, in case the low-water signal was missed.
		}
	}
	select {
	case <-c.closed:
		return net.ErrClosed
	default:
	}
	_, err := c.raw.WriteDataChannel(data, text)
	return err
}

// Close implements Channel.
func (c *dcChannel) Close() error {
	var err error
	c.once.Do(func() {
		close(c.closed)
		// Release a reader blocked on a peer that has gone away.
		c.raw.SetReadDeadline(time.Now()) //nolint:errcheck
		err = c.dc.Close()
	})
	return err
}
