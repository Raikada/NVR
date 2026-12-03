// Package amcrest is the driver for Amcrest cameras and the Dahua
// cameras they are built from, which share one HTTP API ("CGI").
//
// Capabilities: recognising its own cameras (magicBox.cgi), two-way
// audio, and switching the siren and the white light (outputs.go).
// Audio goes over the camera's RTSP back channel when it has one,
// which plays as it arrives; the HTTP audio request
// (audio.cgi?action=postAudio) is for models without. An AD410 was
// found to play an HTTP request only once all of it had arrived, so
// the open-ended one a live talk needs stays silent on it.
package amcrest

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/g711"

	"github.com/bluenviron/mediamtx/internal/camvendor"
	"github.com/bluenviron/mediamtx/internal/camvendor/generic"
	"github.com/bluenviron/mediamtx/internal/talk"
	"github.com/bluenviron/mediamtx/internal/vendorevents/amcrestchannel"
)

const (
	probeTimeout = 8 * time.Second
	// The camera says nothing while it is happy to receive audio; an
	// objection (401, 400, busy) comes at once.
	answerWait   = 1200 * time.Millisecond
	writeTimeout = 5 * time.Second
	// The API wants a length up front for a stream with no known end.
	// This is twenty minutes of G.711, four times the longest talk.
	streamLength = 9999999
	// Frames waiting for a slow camera before audio is dropped: ~2 s.
	backlog = 100
)

// format is the audio a camera is sent.
type format struct {
	info  talk.Info
	mime  string
	mulaw bool
}

// What the API documents and every model with a loudspeaker takes.
var defaultFormat = format{info: talk.Info{Codec: "PCMA", SampleRate: 8000}, mime: "Audio/G.711A"}

// talkFormat picks the audio to send. The camera plays what it is sent
// as if it were in its own audio encoding, so that setting is followed
// when it is a G.711 the recorder can produce. When it is something
// else (AAC is the usual one) the documented default is sent and the
// operator is told which setting to change if nothing is heard.
func talkFormat(ctx context.Context, c *http.Client, host string) (format, error) {
	body, ok, err := get(ctx, c, host, "/cgi-bin/configManager.cgi?action=getConfig&name=Encode")
	if err != nil {
		return format{}, err
	}
	if !ok {
		return defaultFormat, nil
	}
	compression := value(body, "table.Encode[0].MainFormat[0].Audio.Compression")
	rate, _ := strconv.Atoi(value(body, "table.Encode[0].MainFormat[0].Audio.Frequency"))
	if rate != 16000 {
		rate = 8000
	}
	switch strings.ToUpper(strings.ReplaceAll(compression, " ", "")) {
	case "G.711A":
		return format{info: talk.Info{Codec: "PCMA", SampleRate: rate}, mime: "Audio/G.711A"}, nil
	case "G.711MU":
		return format{info: talk.Info{Codec: "PCMU", SampleRate: rate}, mime: "Audio/G.711Mu", mulaw: true}, nil
	case "":
		return defaultFormat, nil
	}
	f := defaultFormat
	f.info.Note = "The camera's audio encoding is set to " + compression +
		". If nothing is heard at the camera, set it to G.711A in the camera's own settings."
	return f, nil
}

// Driver is the Amcrest / Dahua driver.
type Driver struct {
	// BackChannel talks over the camera's RTSP back channel; nil means
	// the standards driver.
	BackChannel camvendor.Talker
}

func (d *Driver) backChannel() camvendor.Talker {
	if d.BackChannel != nil {
		return d.BackChannel
	}
	return &generic.Driver{}
}

// ID implements camvendor.Driver.
func (*Driver) ID() string { return "amcrest" }

// Name implements camvendor.Driver.
func (*Driver) Name() string { return "Amcrest API" }

// Matches implements camvendor.Driver.
func (*Driver) Matches(manufacturer, _ string) bool {
	return camvendor.MakeIs(manufacturer, "amcrest", "dahua")
}

var (
	errUnreachable = errors.New("the camera's web service did not answer")
	errCredentials = errors.New("the camera rejected the recorder's username or password")
)

// client is an HTTP client that signs in to the camera (digest).
func client(ctx context.Context, cam camvendor.Camera, base http.RoundTripper) (*http.Client, error) {
	if cam.Host == "" || cam.Credentials == nil {
		return nil, camvendor.ErrUnsupported
	}
	username, password, err := cam.Credentials(ctx)
	if err != nil {
		return nil, errors.New("the camera's credentials could not be read")
	}
	return &http.Client{Transport: amcrestchannel.NewDigestTransport(username, password, base)}, nil
}

// get fetches one CGI page as text. ok is false when the camera has no
// such page or refuses it, which on this API means "not on this model".
func get(ctx context.Context, c *http.Client, host, pathAndQuery string) (body string, ok bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+host+pathAndQuery, nil)
	if err != nil {
		return "", false, errUnreachable
	}
	res, err := c.Do(req)
	if err != nil {
		return "", false, errUnreachable
	}
	defer res.Body.Close()
	byts, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	switch {
	case res.StatusCode == http.StatusUnauthorized:
		return "", false, errCredentials
	case res.StatusCode != http.StatusOK:
		return "", false, nil
	}
	return string(byts), true, nil
}

// value finds `key=value` in a CGI answer.
func value(body, key string) string {
	for _, line := range strings.Split(body, "\n") {
		if v, found := strings.CutPrefix(strings.TrimSpace(line), key+"="); found {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// Identify implements camvendor.Identifier. Only this family of
// cameras answers magicBox.cgi with a device type.
func (*Driver) Identify(ctx context.Context, cam camvendor.Camera) (string, string, error) {
	c, err := client(ctx, cam, nil)
	if err != nil {
		return "", "", err
	}
	body, ok, err := get(ctx, c, cam.Host, "/cgi-bin/magicBox.cgi?action=getDeviceType")
	if err != nil {
		return "", "", err
	}
	model := value(body, "type")
	if !ok || model == "" {
		return "", "", camvendor.ErrUnsupported
	}
	// The brand on the box, when the camera says; it is a Dahua inside
	// either way.
	manufacturer := "Dahua"
	if body, ok, err = get(ctx, c, cam.Host, "/cgi-bin/magicBox.cgi?action=getVendor"); err == nil && ok {
		if v := value(body, "vendor"); camvendor.MakeIs(v, "amcrest", "dahua") {
			manufacturer = v
		}
	}
	return manufacturer, model, nil
}

// hasSpeaker asks the camera whether it has an audio output. Two pages
// can say so; models differ in which they implement.
func hasSpeaker(ctx context.Context, c *http.Client, host string) (bool, error) {
	body, ok, err := get(ctx, c, host, "/cgi-bin/devAudioOutput.cgi?action=getCollect")
	if err != nil {
		return false, err
	}
	if ok {
		for _, line := range strings.Split(body, "\n") {
			if v, found := strings.CutPrefix(strings.TrimSpace(line), "result="); found {
				if n, convErr := strconv.Atoi(strings.TrimSpace(v)); convErr == nil && n > 0 {
					return true, nil
				}
			}
		}
	}
	body, ok, err = get(ctx, c, host, "/cgi-bin/configManager.cgi?action=getConfig&name=AudioOutputVolume")
	if err != nil {
		return false, err
	}
	return ok && strings.Contains(body, "AudioOutputVolume["), nil
}

// ProbeTalk implements camvendor.Talker.
func (d *Driver) ProbeTalk(ctx context.Context, cam camvendor.Camera) (talk.Info, error) {
	// A camera that offers a back channel is talked to through it. One
	// that could not be asked is an error, not a reason to fall back:
	// the HTTP request cannot be heard failing.
	info, err := d.backChannel().ProbeTalk(ctx, cam)
	if err == nil || !errors.Is(err, camvendor.ErrUnsupported) {
		return info, err
	}
	c, err := client(ctx, cam, nil)
	if err != nil {
		return talk.Info{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	yes, err := hasSpeaker(ctx, c, cam.Host)
	if err != nil {
		return talk.Info{}, err
	}
	if !yes {
		return talk.Info{}, camvendor.ErrUnsupported
	}
	f, err := talkFormat(ctx, c, cam.Host)
	if err != nil {
		return talk.Info{}, err
	}
	return f.info, nil
}

// OpenTalk implements camvendor.Talker: the back channel when the
// camera has one, otherwise one long POST of G.711 audio.
func (d *Driver) OpenTalk(ctx context.Context, cam camvendor.Camera) (camvendor.TalkSession, error) {
	live, err := d.backChannel().OpenTalk(ctx, cam)
	if err == nil || !errors.Is(err, camvendor.ErrUnsupported) {
		return live, err
	}
	s := &session{frames: make(chan []byte, backlog), done: make(chan struct{})}
	// The digest transport signs the requests; the session puts the
	// audio request on a connection of its own, because the audio has
	// to keep flowing with no response in sight.
	c, err := client(ctx, cam, s)
	if err != nil {
		return nil, err
	}
	// Asking for the format first also signs the client in. The audio
	// request then goes out already signed: a camera that waits for
	// the audio before objecting to an unsigned request would
	// otherwise look like one that is listening.
	pctx, cancel := context.WithTimeout(ctx, probeTimeout)
	s.format, err = talkFormat(pctx, c, cam.Host)
	cancel()
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		"http://"+cam.Host+"/cgi-bin/audio.cgi?action=postAudio&httptype=singlepart&channel=1", nil)
	if err != nil {
		return nil, errUnreachable
	}
	req.Header.Set("Content-Type", s.format.mime)
	res, err := c.Do(req)
	if err != nil {
		s.Close()
		return nil, errUnreachable
	}
	res.Body.Close()
	switch {
	case res.StatusCode == http.StatusUnauthorized:
		s.Close()
		return nil, errCredentials
	case res.StatusCode != http.StatusOK:
		s.Close()
		return nil, fmt.Errorf("the camera refused the audio (HTTP %d)", res.StatusCode)
	}
	return s, nil
}

// session is one talk. It is also the http.RoundTripper that puts the
// signed request on the wire.
type session struct {
	format format
	frames chan []byte

	mu     sync.Mutex
	conn   net.Conn
	closed bool
	done   chan struct{}
}

// RoundTrip sends the request head and waits a moment for the camera to
// object. An objection is returned as the response (the digest
// transport answers a 401 and comes back here). Silence means the
// camera is listening: audio starts flowing and a 200 is reported.
func (s *session) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodPost {
		// Ordinary questions to the camera go the ordinary way.
		return http.DefaultTransport.RoundTrip(req)
	}
	host := req.URL.Host
	if req.URL.Port() == "" {
		host = net.JoinHostPort(req.URL.Hostname(), "80")
	}
	conn, err := (&net.Dialer{Timeout: writeTimeout}).DialContext(req.Context(), "tcp", host)
	if err != nil {
		return nil, err
	}
	var head strings.Builder
	fmt.Fprintf(&head, "POST %s HTTP/1.1\r\nHost: %s\r\nUser-Agent: raikada-recorder\r\n", req.URL.RequestURI(), req.URL.Host)
	for _, k := range []string{"Authorization", "Content-Type"} {
		if v := req.Header.Get(k); v != "" {
			fmt.Fprintf(&head, "%s: %s\r\n", k, v)
		}
	}
	fmt.Fprintf(&head, "Content-Length: %d\r\n\r\n", streamLength)
	conn.SetWriteDeadline(time.Now().Add(writeTimeout)) //nolint:errcheck
	if _, err = io.WriteString(conn, head.String()); err != nil {
		conn.Close()
		return nil, err
	}

	conn.SetReadDeadline(time.Now().Add(answerWait)) //nolint:errcheck
	br := bufio.NewReader(conn)
	if _, err = br.Peek(1); err == nil {
		// The camera answered instead of listening.
		conn.SetReadDeadline(time.Now().Add(writeTimeout)) //nolint:errcheck
		res, readErr := http.ReadResponse(br, req)
		if readErr != nil {
			conn.Close()
			return nil, readErr
		}
		io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10)) //nolint:errcheck
		res.Body.Close()
		conn.Close()
		res.Body = http.NoBody
		return res, nil
	}
	var timeout net.Error
	if !errors.As(err, &timeout) || !timeout.Timeout() {
		conn.Close()
		return nil, errors.New("the camera hung up")
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		conn.Close()
		return nil, errors.New("closed")
	}
	s.conn = conn
	s.mu.Unlock()
	conn.SetReadDeadline(time.Time{}) //nolint:errcheck
	go s.pump(conn)
	go s.watch(conn, br)
	return &http.Response{
		StatusCode: http.StatusOK, Status: "200 OK",
		Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: http.Header{}, Body: http.NoBody, Request: req,
	}, nil
}

// pump writes queued audio to the camera until the talk ends.
func (s *session) pump(conn net.Conn) {
	for {
		select {
		case <-s.done:
			return
		case frame := <-s.frames:
			conn.SetWriteDeadline(time.Now().Add(writeTimeout)) //nolint:errcheck
			if _, err := conn.Write(frame); err != nil {
				s.Close()
				return
			}
		}
	}
}

// watch ends the talk when the camera hangs up or answers after all.
func (s *session) watch(conn net.Conn, br *bufio.Reader) {
	br.Peek(1) //nolint:errcheck
	s.Close()
}

// Info implements camvendor.TalkSession.
func (s *session) Info() talk.Info { return s.format.info }

// Write implements camvendor.TalkSession.
func (s *session) Write(pcm []byte) error {
	n := len(pcm) / 2
	if n == 0 {
		return nil
	}
	// The G.711 encoder takes big-endian samples.
	be := make([]byte, n*2)
	for i := 0; i < n; i++ {
		be[2*i], be[2*i+1] = pcm[2*i+1], pcm[2*i]
	}
	var encoded []byte
	var err error
	if s.format.mulaw {
		encoded, err = g711.Mulaw(be).Marshal()
	} else {
		encoded, err = g711.Alaw(be).Marshal()
	}
	if err != nil {
		return err
	}
	select {
	case <-s.done:
		return errors.New("the camera closed the audio channel")
	case s.frames <- encoded:
	default:
		// The camera is not keeping up: drop audio rather than let it
		// arrive late.
	}
	return nil
}

// Close implements camvendor.TalkSession.
func (s *session) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.closed = true
	close(s.done)
	if s.conn != nil {
		s.conn.Close()
	}
}
