package remoteaccess

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

type memMsg struct {
	data []byte
	text bool
}

// memChannel is one end of an in-memory Channel pair.
type memChannel struct {
	in, out chan memMsg
	closed  chan struct{}
	once    *sync.Once
}

func memPair() (*memChannel, *memChannel) {
	a2b := make(chan memMsg, 64)
	b2a := make(chan memMsg, 64)
	closed := make(chan struct{})
	once := &sync.Once{}
	return &memChannel{in: b2a, out: a2b, closed: closed, once: once},
		&memChannel{in: a2b, out: b2a, closed: closed, once: once}
}

func (c *memChannel) ReadMessage() ([]byte, bool, error) {
	select {
	case m := <-c.in:
		return m.data, m.text, nil
	default:
	}
	select {
	case m := <-c.in:
		return m.data, m.text, nil
	case <-c.closed:
		return nil, false, net.ErrClosed
	}
}

func (c *memChannel) WriteMessage(data []byte, text bool) error {
	select {
	case <-c.closed:
		return net.ErrClosed
	default:
	}
	select {
	case c.out <- memMsg{data: bytes.Clone(data), text: text}:
		return nil
	case <-c.closed:
		return net.ErrClosed
	}
}

func (c *memChannel) Close() error {
	c.once.Do(func() { close(c.closed) })
	return nil
}

var testInfo = &TunnelInfo{SessionID: "s1", Claims: &SiteClaims{AccountID: "acct"}}

// tunnelResponse is what a viewer reads back from a request channel.
type tunnelResponse struct {
	status int
	header http.Header
	body   []byte
	chunks int
	err    string
}

// roundTrip plays the viewer's side of one request on ch and closes it.
func roundTrip(t *testing.T, ch Channel, method, path string, headers [][2]string, body []byte) *tunnelResponse {
	t.Helper()
	defer ch.Close()
	require.NoError(t, writeJSON(ch, requestHead{Method: method, Path: path, Headers: headers}))
	for len(body) > 0 {
		n := min(len(body), maxChunk)
		require.NoError(t, ch.WriteMessage(body[:n], false))
		body = body[n:]
	}
	require.NoError(t, writeJSON(ch, trailer{End: true}))
	return readResponse(t, ch)
}

func readResponse(t *testing.T, ch Channel) *tunnelResponse {
	t.Helper()
	data, text, err := ch.ReadMessage()
	require.NoError(t, err)
	require.True(t, text)
	var head responseHead
	require.NoError(t, json.Unmarshal(data, &head))
	res := &tunnelResponse{status: head.Status, header: http.Header{}}
	for _, kv := range head.Headers {
		res.header.Add(kv[0], kv[1])
	}
	for {
		data, text, err = ch.ReadMessage()
		require.NoError(t, err)
		if text {
			var tr trailer
			require.NoError(t, json.Unmarshal(data, &tr))
			res.err = tr.Err
			return res
		}
		require.LessOrEqual(t, len(data), maxChunk)
		res.chunks++
		res.body = append(res.body, data...)
	}
}

func serve(handler http.Handler) Channel {
	viewer, recorder := memPair()
	go serveRequest(context.Background(), recorder, handler, testInfo, nil)
	return viewer
}

func TestTunnelGet(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		info, ok := TunnelFromContext(r.Context())
		require.True(t, ok)
		require.Equal(t, "s1", info.SessionID)
		require.Equal(t, "tunnel:s1", r.RemoteAddr)
		require.Equal(t, "/v1/cameras", r.URL.Path)
		require.Equal(t, "1", r.URL.Query().Get("page"))
		require.Equal(t, "Bearer x", r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"items":[]}`))
	})
	res := roundTrip(t, serve(h), "GET", "/v1/cameras?page=1", [][2]string{{"authorization", "Bearer x"}}, nil)
	require.Equal(t, 200, res.status)
	require.Equal(t, "application/json", res.header.Get("Content-Type"))
	require.Equal(t, `{"items":[]}`, string(res.body))
	require.Empty(t, res.err)
}

func TestTunnelPostBodyAndLargeResponse(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		w.Write(body)
		w.Write(body)
	})
	body := bytes.Repeat([]byte("0123456789abcdef"), 5000) // 80 kB
	res := roundTrip(t, serve(h), "POST", "/v1/echo", nil, body)
	require.Equal(t, 200, res.status)
	require.Equal(t, append(bytes.Clone(body), body...), res.body)
	require.GreaterOrEqual(t, res.chunks, 10)
}

func TestTunnelRefusesOtherPaths(t *testing.T) {
	h := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("handler must not be called")
	})
	for _, p := range []string{"/", "/index.html", "/assets/app.js", "/v1/../index.html", "http://other/v1/x", "v1/x"} {
		res := roundTrip(t, serve(h), "GET", p, nil, nil)
		require.Equal(t, 404, res.status, p)
	}
	res := roundTrip(t, serve(h), "BREW", "/v1/x", nil, nil)
	require.Equal(t, 400, res.status)
}

func TestTunnelAllowsMediaProxies(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(r.URL.Path))
	})
	for _, p := range []string{"/hls/cam/index.m3u8", "/playback/get"} {
		res := roundTrip(t, serve(h), "GET", p, nil, nil)
		require.Equal(t, 200, res.status)
		require.Equal(t, p, string(res.body))
	}
}

func TestTunnelStreamingAndCancel(t *testing.T) {
	cancelled := make(chan struct{})
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.(http.Flusher).Flush()
		for i := 0; ; i++ {
			select {
			case <-r.Context().Done():
				close(cancelled)
				return
			case <-time.After(5 * time.Millisecond):
				fmt.Fprintf(w, "data: %d\n\n", i)
			}
		}
	})
	ch := serve(h)
	require.NoError(t, writeJSON(ch, requestHead{Method: "GET", Path: "/v1/events/stream"}))
	require.NoError(t, writeJSON(ch, trailer{End: true}))

	data, text, err := ch.ReadMessage()
	require.NoError(t, err)
	require.True(t, text)
	var head responseHead
	require.NoError(t, json.Unmarshal(data, &head))
	require.Equal(t, 200, head.Status)

	data, text, err = ch.ReadMessage()
	require.NoError(t, err)
	require.False(t, text)
	require.Equal(t, "data: 0\n\n", string(data))

	// Closing the channel aborts the request.
	ch.Close()
	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("handler was not cancelled")
	}
}

func TestTunnelHandlerPanic(t *testing.T) {
	res := roundTrip(t, serve(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("boom")
	})), "GET", "/v1/x", nil, nil)
	require.Equal(t, 500, res.status)

	res = roundTrip(t, serve(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte("partial"))
		panic("boom")
	})), "GET", "/v1/x", nil, nil)
	require.Equal(t, 200, res.status)
	require.Equal(t, "internal error", res.err)
}

func TestTunnelHead(t *testing.T) {
	res := roundTrip(t, serve(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "5")
		w.Write([]byte("hello"))
	})), "HEAD", "/v1/x", nil, nil)
	require.Equal(t, 200, res.status)
	require.Equal(t, "5", res.header.Get("Content-Length"))
	require.Empty(t, res.body)
}

func TestTunnelWebSocket(t *testing.T) {
	upgrader := websocket.Upgrader{}
	handlerDone := make(chan struct{})
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(handlerDone)
		if r.URL.Query().Get("deny") != "" {
			http.Error(w, "nope", http.StatusForbidden)
			return
		}
		info, ok := TunnelFromContext(r.Context())
		require.True(t, ok)
		require.Equal(t, "s1", info.SessionID)
		require.Equal(t, "tunnel:s1", r.RemoteAddr)
		ws, err := upgrader.Upgrade(w, r, nil)
		require.NoError(t, err)
		defer ws.Close()
		for {
			kind, msg, err := ws.ReadMessage()
			if err != nil {
				return
			}
			require.NoError(t, ws.WriteMessage(kind, append([]byte("echo:"), msg...)))
		}
	})

	upgrade := [][2]string{{"upgrade", "websocket"}, {"connection", "Upgrade"}}

	ch := serve(h)
	require.NoError(t, writeJSON(ch, requestHead{Method: "GET", Path: "/v1/cameras/c1/talk/stream", Headers: upgrade}))
	data, text, err := ch.ReadMessage()
	require.NoError(t, err)
	require.True(t, text)
	var head responseHead
	require.NoError(t, json.Unmarshal(data, &head))
	require.Equal(t, 101, head.Status)

	require.NoError(t, ch.WriteMessage([]byte{1, 2, 3}, false))
	data, text, err = ch.ReadMessage()
	require.NoError(t, err)
	require.False(t, text)
	require.Equal(t, append([]byte("echo:"), 1, 2, 3), data)

	require.NoError(t, ch.WriteMessage([]byte("hi"), true))
	data, text, err = ch.ReadMessage()
	require.NoError(t, err)
	require.True(t, text)
	require.Equal(t, "echo:hi", string(data))

	// Closing the channel closes the handler's socket.
	ch.Close()
	select {
	case <-handlerDone:
	case <-time.After(2 * time.Second):
		t.Fatal("handler did not see the socket close")
	}

	// A refused upgrade comes back as an ordinary response.
	handlerDone = make(chan struct{})
	ch = serve(h)
	require.NoError(t, writeJSON(ch, requestHead{Method: "GET", Path: "/v1/cameras/c1/talk/stream?deny=1", Headers: upgrade}))
	res := readResponse(t, ch)
	ch.Close()
	require.Equal(t, 403, res.status)
	require.Contains(t, string(res.body), "nope")
}
