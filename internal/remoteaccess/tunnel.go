package remoteaccess

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bluenviron/mediamtx/internal/logger"
)

const (
	// TunnelProtocol is the tunnel version offered and answered in
	// signalling.
	TunnelProtocol = "raikada-tunnel/1"

	// maxChunk is the largest message either side sends on a request
	// channel.
	maxChunk = 16 * 1024

	// closeWait is how long the recorder waits for the viewer to close
	// a request channel after the response has ended.
	closeWait = 10 * time.Second
)

// Channel is one data channel as the tunnel uses it: whole messages,
// each either text or binary.
type Channel interface {
	// ReadMessage blocks until a message arrives. It returns an error
	// once the channel is closed by either side.
	ReadMessage() (data []byte, text bool, err error)
	// WriteMessage blocks while the channel has too much queued.
	WriteMessage(data []byte, text bool) error
	Close() error
}

// requestHead is the first message of a request.
type requestHead struct {
	Method  string      `json:"m"`
	Path    string      `json:"p"`
	Headers [][2]string `json:"h"`
}

// responseHead is the first message of a response.
type responseHead struct {
	Status  int         `json:"s"`
	Headers [][2]string `json:"h"`
}

// trailer ends a request body or a response.
type trailer struct {
	End bool   `json:"end,omitempty"`
	Err string `json:"err,omitempty"`
}

// TunnelInfo says which remote session a request came through.
type TunnelInfo struct {
	// SessionID is the signalling session id.
	SessionID string
	// Claims are the verified claims of the site-access token the
	// session was opened with.
	Claims *SiteClaims
	// Token is that site-access token, as presented.
	Token string

	exchanged atomic.Bool
}

// ClaimExchange reports whether this is the first time the session's
// token is being exchanged for a recorder session. A token is exchanged
// once.
func (i *TunnelInfo) ClaimExchange() bool {
	return i.exchanged.CompareAndSwap(false, true)
}

// RemoteAddr is what a tunnel request carries as http.Request.RemoteAddr.
func (i *TunnelInfo) RemoteAddr() string {
	return "tunnel:" + i.SessionID
}

type tunnelKey struct{}

// WithTunnel marks a request context as having arrived over the tunnel
// through the session info describes.
func WithTunnel(ctx context.Context, info *TunnelInfo) context.Context {
	return context.WithValue(ctx, tunnelKey{}, info)
}

// TunnelFromContext reports whether a request arrived over the tunnel,
// and through which session.
func TunnelFromContext(ctx context.Context) (*TunnelInfo, bool) {
	info, ok := ctx.Value(tunnelKey{}).(*TunnelInfo)
	return info, ok
}

var errAborted = errors.New("request aborted by the viewer")

// allowedPath reports whether the tunnel serves a path. The console
// itself is not served: app.raikada.com serves it.
func allowedPath(p string) bool {
	if strings.Contains(p, "/../") || strings.HasSuffix(p, "/..") {
		return false
	}
	for _, prefix := range []string{"/v1/", "/hls/", "/playback/"} {
		if strings.HasPrefix(p, prefix) {
			return true
		}
	}
	return false
}

func validMethod(m string) bool {
	switch m {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut,
		http.MethodPatch, http.MethodDelete, http.MethodOptions:
		return true
	}
	return false
}

func headerPairs(h http.Header) [][2]string {
	out := make([][2]string, 0, len(h))
	for k, vs := range h {
		for _, v := range vs {
			out = append(out, [2]string{strings.ToLower(k), v})
		}
	}
	return out
}

func writeJSON(ch Channel, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return ch.WriteMessage(data, true)
}

// respondError answers a request the tunnel itself refuses, in the
// API's own error shape.
func respondError(ch Channel, status int, msg string) {
	body, _ := json.Marshal(map[string]string{"status": "error", "error": msg})
	if writeJSON(ch, responseHead{
		Status:  status,
		Headers: [][2]string{{"content-type", "application/json"}},
	}) != nil {
		return
	}
	if ch.WriteMessage(body, false) != nil {
		return
	}
	writeJSON(ch, trailer{End: true}) //nolint:errcheck
}

// drain reads until the channel closes or the wait runs out, so the
// last messages sent are delivered before the channel is closed.
func drain(ch Channel, wait time.Duration) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			if _, _, err := ch.ReadMessage(); err != nil {
				return
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(wait):
	}
}

// serveRequest answers one request channel by calling handler in this
// process. It returns when the exchange is over and the channel closed.
func serveRequest(ctx context.Context, ch Channel, handler http.Handler, info *TunnelInfo, log logger.Writer) {
	defer ch.Close()

	data, text, err := ch.ReadMessage()
	if err != nil {
		return
	}
	var head requestHead
	if !text || json.Unmarshal(data, &head) != nil || !validMethod(head.Method) {
		respondError(ch, http.StatusBadRequest, "bad request")
		drain(ch, closeWait)
		return
	}
	u, err := url.ParseRequestURI(head.Path)
	if err != nil || u.Host != "" || !allowedPath(u.Path) {
		respondError(ch, http.StatusNotFound, "not found")
		drain(ch, closeWait)
		return
	}

	header := make(http.Header, len(head.Headers))
	for _, kv := range head.Headers {
		header.Add(kv[0], kv[1])
	}

	if strings.EqualFold(header.Get("Upgrade"), "websocket") {
		serveUpgrade(ctx, ch, handler, info, &head, header)
		return
	}

	ctx, cancel := context.WithCancel(WithTunnel(ctx, info))
	defer cancel()

	// The request body is fed from the channel. The same reader notices
	// the viewer closing the channel, which aborts the request.
	pr, pw := io.Pipe()
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		ended := false
		for {
			msg, isText, rerr := ch.ReadMessage()
			if rerr != nil {
				pw.CloseWithError(errAborted)
				cancel()
				return
			}
			if ended {
				continue
			}
			if isText {
				var t trailer
				if json.Unmarshal(msg, &t) == nil && t.End {
					pw.Close()
				} else {
					pw.CloseWithError(errAborted)
				}
				ended = true
				continue
			}
			pw.Write(msg) // fails only once the handler has stopped reading
		}
	}()

	contentLength := int64(-1)
	if cl := header.Get("Content-Length"); cl != "" {
		if n, perr := strconv.ParseInt(cl, 10, 64); perr == nil && n >= 0 {
			contentLength = n
		}
	} else if head.Method != http.MethodPost && head.Method != http.MethodPut && head.Method != http.MethodPatch {
		contentLength = 0
	}
	host := header.Get("Host")
	if host == "" {
		host = "tunnel"
	}
	header.Del("Host")

	req := (&http.Request{
		Method:        head.Method,
		URL:           u,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        header,
		Body:          pr,
		ContentLength: contentLength,
		Host:          host,
		RequestURI:    head.Path,
		RemoteAddr:    info.RemoteAddr(),
	}).WithContext(ctx)

	rw := &responseWriter{ch: ch, ctx: ctx, header: make(http.Header), head: head.Method == http.MethodHead}
	failed := callHandler(handler, rw, req, log)
	pr.Close()

	switch {
	case failed && !rw.wroteHeader:
		respondError(ch, http.StatusInternalServerError, "internal error")
	case failed:
		writeJSON(ch, trailer{Err: "internal error"}) //nolint:errcheck
	default:
		rw.Flush()
		rw.mu.Lock()
		werr := rw.err
		rw.mu.Unlock()
		if werr == nil {
			writeJSON(ch, trailer{End: true}) //nolint:errcheck
		}
	}

	// The viewer closes the channel once it has the whole response.
	select {
	case <-readerDone:
	case <-time.After(closeWait):
	}
}

// callHandler runs the handler and reports whether it panicked.
func callHandler(handler http.Handler, rw http.ResponseWriter, req *http.Request, log logger.Writer) (failed bool) {
	defer func() {
		if r := recover(); r != nil {
			failed = true
			if r != http.ErrAbortHandler && log != nil { //nolint:errorlint
				log.Log(logger.Error, "tunnel request %s %s panicked: %v", req.Method, req.URL.Path, r)
			}
		}
	}()
	handler.ServeHTTP(rw, req)
	return false
}

// responseWriter sends a handler's response down a request channel.
type responseWriter struct {
	ch   Channel
	ctx  context.Context //nolint:containedctx
	head bool

	mu          sync.Mutex
	header      http.Header
	wroteHeader bool
	err         error
}

func (w *responseWriter) Header() http.Header {
	return w.header
}

func (w *responseWriter) WriteHeader(status int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.writeHeader(status)
}

func (w *responseWriter) writeHeader(status int) {
	if w.wroteHeader || (status >= 100 && status < 200) {
		// Informational responses have no meaning on the tunnel.
		return
	}
	w.wroteHeader = true
	w.err = writeJSON(w.ch, responseHead{Status: status, Headers: headerPairs(w.header)})
}

func (w *responseWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.wroteHeader {
		if w.header.Get("Content-Type") == "" && w.header.Get("Content-Encoding") == "" && len(p) > 0 {
			w.header.Set("Content-Type", http.DetectContentType(p))
		}
		w.writeHeader(http.StatusOK)
	}
	if w.err != nil {
		return 0, w.err
	}
	if w.head {
		return len(p), nil
	}
	written := 0
	for len(p) > 0 {
		n := min(len(p), maxChunk)
		if err := w.ch.WriteMessage(p[:n], false); err != nil {
			w.err = err
			return written, err
		}
		written += n
		p = p[n:]
	}
	return written, nil
}

// Flush implements http.Flusher. Body chunks are sent as they are
// written, so only the header can be pending.
func (w *responseWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.writeHeader(http.StatusOK)
}

// CloseNotify implements http.CloseNotifier, which gin's streaming
// helpers ask for.
func (w *responseWriter) CloseNotify() <-chan bool {
	out := make(chan bool, 1)
	go func() {
		<-w.ctx.Done()
		out <- true
	}()
	return out
}
