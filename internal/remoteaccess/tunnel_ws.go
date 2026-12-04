package remoteaccess

import (
	"context"
	"io"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// wsReadLimit bounds one WebSocket message from the handler.
const wsReadLimit = 1 << 20

// tunnelAddr is the peer address of a tunnelled connection.
type tunnelAddr string

func (a tunnelAddr) Network() string { return "tunnel" }
func (a tunnelAddr) String() string  { return string(a) }

// tunnelConn is the server end of the in-memory connection an upgrade
// request is served on.
type tunnelConn struct {
	net.Conn
	remote tunnelAddr
}

func (c tunnelConn) RemoteAddr() net.Addr { return c.remote }

// oneConnListener hands one connection to an http.Server.
type oneConnListener struct {
	conn   net.Conn
	once   sync.Once
	closed chan struct{}
	given  bool
	mu     sync.Mutex
}

func (l *oneConnListener) Accept() (net.Conn, error) {
	l.mu.Lock()
	if !l.given {
		l.given = true
		l.mu.Unlock()
		return l.conn, nil
	}
	l.mu.Unlock()
	<-l.closed
	return nil, net.ErrClosed
}

func (l *oneConnListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *oneConnListener) Addr() net.Addr { return tunnelAddr("tunnel") }

// serveUpgrade answers a WebSocket upgrade. The handler is served on an
// in-memory connection, so it upgrades exactly as it does on the LAN;
// this side is the WebSocket client, and passes each WebSocket message
// as one channel message in both directions.
func serveUpgrade(
	ctx context.Context,
	ch Channel,
	handler http.Handler,
	info *TunnelInfo,
	head *requestHead,
	header http.Header,
) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()

	ln := &oneConnListener{conn: tunnelConn{Conn: server, remote: tunnelAddr(info.RemoteAddr())}, closed: make(chan struct{})}
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ConnContext: func(c context.Context, _ net.Conn) context.Context {
			return WithTunnel(c, info)
		},
	}
	go srv.Serve(ln) //nolint:errcheck
	defer srv.Close()

	host := header.Get("Host")
	if host == "" {
		host = "tunnel"
	}
	dialer := websocket.Dialer{
		NetDialContext: func(context.Context, string, string) (net.Conn, error) {
			return client, nil
		},
		HandshakeTimeout: 15 * time.Second,
		Subprotocols:     websocket.Subprotocols(&http.Request{Header: header}),
	}
	// The dialer writes the handshake headers itself and refuses them
	// in the request header.
	for _, k := range []string{
		"Host", "Upgrade", "Connection", "Sec-Websocket-Key", "Sec-Websocket-Version",
		"Sec-Websocket-Extensions", "Sec-Websocket-Protocol", "Content-Length",
	} {
		header.Del(k)
	}

	ws, resp, err := dialer.DialContext(ctx, "ws://"+host+head.Path, header)
	if err != nil {
		if resp == nil {
			respondError(ch, http.StatusBadGateway, "upgrade failed")
			drain(ch, closeWait)
			return
		}
		// The handler refused the upgrade: pass its answer on.
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if writeJSON(ch, responseHead{Status: resp.StatusCode, Headers: headerPairs(resp.Header)}) == nil {
			if len(body) > 0 {
				ch.WriteMessage(body, false) //nolint:errcheck
			}
			writeJSON(ch, trailer{End: true}) //nolint:errcheck
		}
		drain(ch, closeWait)
		return
	}
	resp.Body.Close()
	defer ws.Close()
	ws.SetReadLimit(wsReadLimit)

	if writeJSON(ch, responseHead{Status: http.StatusSwitchingProtocols, Headers: headerPairs(resp.Header)}) != nil {
		return
	}

	go func() {
		// Handler to viewer. When the handler closes the socket, close
		// the channel, which also ends the loop below.
		defer ch.Close()
		for {
			kind, msg, rerr := ws.ReadMessage()
			if rerr != nil {
				return
			}
			if ch.WriteMessage(msg, kind == websocket.TextMessage) != nil {
				return
			}
		}
	}()

	for {
		msg, text, rerr := ch.ReadMessage()
		if rerr != nil {
			break
		}
		kind := websocket.BinaryMessage
		if text {
			kind = websocket.TextMessage
		}
		if ws.WriteMessage(kind, msg) != nil {
			break
		}
	}
	ws.WriteControl(websocket.CloseMessage, //nolint:errcheck
		websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
}
