// Package api: two-way audio (talk to a camera's loudspeaker).
//
//	GET /v1/cameras/:id/talk          (camera.talk)  can this camera be talked to?
//	GET /v1/cameras/:id/talk/stream   (camera.talk)  WebSocket carrying the operator's voice
//
// The stream is a WebSocket because a browser has to send audio
// continuously. Browsers cannot set an Authorization header on a
// WebSocket, so this route (like the SSE one) also takes the bearer
// token as ?access_token=.
//
// Protocol, after the upgrade:
//
//	server -> {"type":"ready","codec":"PCMA","sample_rate":8000}
//	client -> binary frames: signed 16-bit little-endian mono PCM at sample_rate
//	server -> {"type":"error","message":"..."} or {"type":"ended","reason":"..."} before closing
//
// The audio goes to the camera over its ONVIF back channel in a
// session of its own (internal/talk); nothing here touches the
// session that ingests and records the camera.
//
// Every talk leaves a `talk` event on the camera saying who spoke and
// for how long. When the talk_record_audio setting is on, what was
// said is kept beside the event's snapshot as a WAV file and expires
// with the event.
package api

import (
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"

	"github.com/bluenviron/mediamtx/internal/events"
	"github.com/bluenviron/mediamtx/internal/logger"
	"github.com/bluenviron/mediamtx/internal/rbac"
	"github.com/bluenviron/mediamtx/internal/store"
	"github.com/bluenviron/mediamtx/internal/talk"
)

const (
	talkProbeTimeout = 10 * time.Second
	talkOpenTimeout  = 15 * time.Second
	// A camera that can be talked to is remembered for longer than one
	// that cannot: the answer changes when a camera is reconfigured.
	talkYesTTL = 10 * time.Minute
	talkNoTTL  = 2 * time.Minute
	// With no audio for this long the browser is gone or muted.
	talkIdleTimeout = 15 * time.Second
	// One session cannot hold a camera's loudspeaker indefinitely.
	talkMaxDuration = 5 * time.Minute
	// A second of 48 kHz audio; frames are normally a fraction of this.
	talkMaxFrame = 96 * 1024

	talkEventType = "talk"
	// talkAudioKind is the event_snapshots kind of a talk's audio.
	talkAudioKind = "audio"
	// talkRecordSetting turns keeping the audio on; off by default.
	talkRecordSetting = "talk_record_audio"
	// Anything shorter is a slipped click, not a conversation.
	talkMinDuration = 300 * time.Millisecond
)

// TalkSession is the part of talk.Session the API uses; tests inject fakes.
type TalkSession interface {
	Info() talk.Info
	Write(pcm []byte) error
	Close()
}

type talkProbeResult struct {
	info talk.Info
	ok   bool
	at   time.Time
}

// talkState is what the API remembers about talk between requests.
type talkState struct {
	mu     sync.Mutex
	probes map[string]talkProbeResult
	busy   map[string]bool
	// live are the open talk sockets, so shutdown can end them.
	live   map[string]*websocket.Conn
	closed bool
}

func (s *talkState) cached(id string, now time.Time) (talkProbeResult, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, found := s.probes[id]
	if !found {
		return r, false
	}
	ttl := talkNoTTL
	if r.ok {
		ttl = talkYesTTL
	}
	return r, now.Sub(r.at) < ttl
}

func (s *talkState) remember(id string, r talkProbeResult) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.probes == nil {
		s.probes = map[string]talkProbeResult{}
	}
	s.probes[id] = r
}

// claim takes the camera's loudspeaker; false when someone has it.
func (s *talkState) claim(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.busy[id] || s.closed {
		return false
	}
	if s.busy == nil {
		s.busy = map[string]bool{}
	}
	s.busy[id] = true
	return true
}

func (s *talkState) release(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.busy, id)
	delete(s.live, id)
}

func (s *talkState) attach(id string, ws *websocket.Conn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.live == nil {
		s.live = map[string]*websocket.Conn{}
	}
	s.live[id] = ws
	if s.closed {
		ws.Close() //nolint:errcheck
	}
}

// hangUp ends every talk in progress and refuses new ones. A taken-over
// connection is not closed by the HTTP server, and the server waits for
// its handlers, so shutdown has to do this itself.
func (s *talkState) hangUp() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	for _, ws := range s.live {
		ws.Close() //nolint:errcheck
	}
}

// isTalkStreamPath reports whether path is a camera's talk WebSocket.
func isTalkStreamPath(path string) bool {
	return strings.HasPrefix(path, "/v1/cameras/") && strings.HasSuffix(path, "/talk/stream")
}

var talkUpgrader = websocket.Upgrader{
	// The bearer token in the query authenticates the request, not a
	// cookie, so another origin cannot ride on a signed-in browser.
	CheckOrigin: func(*http.Request) bool { return true },
}

func (a *API) registerV1Talk(r gin.IRouter) {
	perm := rbac.RequirePerm(rbac.PermCameraTalk, a.auditEmitter())
	r.GET("/cameras/:id/talk", perm, a.onV1TalkGet)
	r.GET("/cameras/:id/talk/stream", perm, a.onV1TalkStream)
}

// talkSource resolves a camera to its name and its stream URL with
// credentials, or writes the error and returns ok=false. The URL is
// empty for a camera that cannot be talked to, and must never be logged.
func (a *API) talkSource(ctx *gin.Context) (name string, rawURL string, ok bool) {
	if a.CamerasService == nil {
		a.writeError(ctx, http.StatusServiceUnavailable, errors.New("cameras stack not wired"))
		return "", "", false
	}
	id := ctx.Param("id")
	cam, err := a.CamerasService.Get(ctx.Request.Context(), id)
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, store.ErrCameraNotFound) {
		a.writeError(ctx, http.StatusNotFound, errors.New("camera not found"))
		return "", "", false
	}
	if err != nil {
		a.writeError(ctx, http.StatusInternalServerError, err)
		return "", "", false
	}
	if cam.SourceType != "rtsp" && cam.SourceType != "rtsps" && cam.SourceType != "onvif" {
		return cam.Name, "", true
	}
	u, err := a.CamerasService.MaterializeRTSPURL(ctx.Request.Context(), id)
	if err != nil {
		a.writeError(ctx, http.StatusInternalServerError, errors.New("could not read the camera's credentials"))
		return "", "", false
	}
	if !strings.HasPrefix(u, "rtsp://") && !strings.HasPrefix(u, "rtsps://") {
		return cam.Name, "", true
	}
	return cam.Name, u, true
}

func (a *API) talkProbe(ctx context.Context, rawURL string) (talk.Info, error) {
	if a.TalkProbeFn != nil {
		return a.TalkProbeFn(ctx, rawURL)
	}
	return talk.Probe(ctx, rawURL)
}

func (a *API) talkOpen(ctx context.Context, rawURL string) (TalkSession, error) {
	if a.TalkOpenFn != nil {
		return a.TalkOpenFn(ctx, rawURL)
	}
	return talk.Open(ctx, rawURL)
}

type talkWire struct {
	CameraID   string `json:"camera_id"`
	Supported  bool   `json:"supported"`
	Codec      string `json:"codec,omitempty"`
	SampleRate int    `json:"sample_rate,omitempty"`
}

// onV1TalkGet answers whether the camera has a loudspeaker the
// recorder can send to, by asking the camera (and remembering).
func (a *API) onV1TalkGet(ctx *gin.Context) {
	id := ctx.Param("id")
	_, rawURL, ok := a.talkSource(ctx)
	if !ok {
		return
	}
	if rawURL == "" {
		ctx.JSON(http.StatusOK, talkWire{CameraID: id})
		return
	}
	r, fresh := a.talk.cached(id, time.Now())
	if !fresh {
		pctx, cancel := context.WithTimeout(ctx.Request.Context(), talkProbeTimeout)
		info, err := a.talkProbe(pctx, rawURL)
		cancel()
		if err != nil && !errors.Is(err, talk.ErrNoBackChannel) {
			// The camera could not be asked. Do not remember that as "no".
			a.Log(logger.Debug, "talk probe for camera %s failed", id)
			ctx.JSON(http.StatusOK, talkWire{CameraID: id})
			return
		}
		r = talkProbeResult{info: info, ok: err == nil, at: time.Now()}
		a.talk.remember(id, r)
	}
	ctx.JSON(http.StatusOK, talkWire{CameraID: id, Supported: r.ok, Codec: r.info.Codec, SampleRate: r.info.SampleRate})
}

// onV1TalkStream carries one operator's voice to one camera.
func (a *API) onV1TalkStream(ctx *gin.Context) {
	id := ctx.Param("id")
	camName, rawURL, ok := a.talkSource(ctx)
	if !ok {
		return
	}
	if rawURL == "" {
		a.writeError(ctx, http.StatusConflict, errors.New("this camera cannot be talked to"))
		return
	}
	if !a.talk.claim(id) {
		a.writeError(ctx, http.StatusConflict, errors.New("someone else is talking through this camera"))
		return
	}
	defer a.talk.release(id)

	ws, err := talkUpgrader.Upgrade(ctx.Writer, ctx.Request, nil)
	if err != nil {
		// Upgrade has already answered the request.
		return
	}
	defer ws.Close() //nolint:errcheck
	a.talk.attach(id, ws)
	ws.SetReadLimit(talkMaxFrame)

	tell := func(v gin.H) {
		ws.SetWriteDeadline(time.Now().Add(5 * time.Second)) //nolint:errcheck
		ws.WriteJSON(v)                                      //nolint:errcheck
	}
	bye := func(v gin.H) {
		tell(v)
		ws.WriteControl(websocket.CloseMessage, //nolint:errcheck
			websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
	}

	octx, cancel := context.WithTimeout(ctx.Request.Context(), talkOpenTimeout)
	sess, err := a.talkOpen(octx, rawURL)
	cancel()
	if err != nil {
		// Never echo the library's error: it may quote the camera URL.
		msg := "Could not reach the camera's loudspeaker."
		if errors.Is(err, talk.ErrNoBackChannel) {
			msg = "This camera does not offer two-way audio."
			a.talk.remember(id, talkProbeResult{at: time.Now()})
		}
		a.Log(logger.Warn, "talk to camera %s could not start", id)
		bye(gin.H{"type": "error", "message": msg})
		return
	}
	defer sess.Close()

	info := sess.Info()
	a.talk.remember(id, talkProbeResult{info: info, ok: true, at: time.Now()})
	tell(gin.H{"type": "ready", "codec": info.Codec, "sample_rate": info.SampleRate})

	// Whether to keep the audio is decided when the talk starts, so a
	// setting changed mid-sentence does not cut a recording in half.
	keep := a.talkKeepsAudio(ctx.Request.Context())
	started := time.Now()
	rec := talkRecord{cameraID: id, cameraName: camName, started: started, info: info}
	defer func() { a.talkFinished(ctx, &rec) }()
	limit := int(talkMaxDuration/time.Second+1) * info.SampleRate * 2

	deadline := started.Add(talkMaxDuration)
	for {
		if time.Now().After(deadline) {
			bye(gin.H{"type": "ended", "reason": "time_limit"})
			return
		}
		ws.SetReadDeadline(time.Now().Add(talkIdleTimeout)) //nolint:errcheck
		kind, data, err := ws.ReadMessage()
		if err != nil {
			// Closed by the browser, or idle: either way the talk is over.
			return
		}
		if kind != websocket.BinaryMessage {
			continue
		}
		// The length goes on the event either way; the audio itself is
		// only held when it will be kept.
		rec.bytes += len(data)
		if keep && len(rec.pcm)+len(data) <= limit {
			rec.pcm = append(rec.pcm, data...)
		}
		if err = sess.Write(data); err != nil {
			a.Log(logger.Warn, "talk to camera %s stopped: the camera closed the audio channel", id)
			bye(gin.H{"type": "error", "message": "The camera closed the audio channel."})
			return
		}
	}
}

// talkRecord is what one talk leaves behind.
type talkRecord struct {
	cameraID   string
	cameraName string
	started    time.Time
	info       talk.Info
	// bytes of 16-bit mono PCM the operator sent.
	bytes int
	// pcm is that audio, held only when it is being kept.
	pcm []byte
}

// spoken is how long the operator's audio runs.
func (r *talkRecord) spoken() time.Duration {
	if r.info.SampleRate <= 0 {
		return 0
	}
	return time.Duration(r.bytes/2) * time.Second / time.Duration(r.info.SampleRate)
}

func (a *API) talkKeepsAudio(ctx context.Context) bool {
	if a.Store == nil || a.EventMediaRoot == nil {
		return false
	}
	keep, err := a.Store.SystemSettings.GetBool(ctx, talkRecordSetting, false)
	return err == nil && keep
}

// talkFinished records that a talk happened: a `talk` event, the audio
// beside it when it was kept, and an audit entry. The request's context
// is gone by now (the socket is closed), so it uses its own.
func (a *API) talkFinished(gctx *gin.Context, rec *talkRecord) {
	spoken := rec.spoken()
	if spoken < talkMinDuration {
		return
	}
	principal := principalFromContext(gctx)
	attrs := map[string]string{
		"camera_id":   rec.cameraID,
		"duration_ms": strconv.FormatInt(spoken.Milliseconds(), 10),
		"audio_kept":  "false",
	}
	defer func() { a.emitMutationAudit(gctx, "camera.talk", "camera", rec.cameraID, attrs) }()
	if a.EventsService == nil || a.Store == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	payload, _ := json.Marshal(map[string]any{
		"user_id":     principal.Sub,
		"duration_ms": spoken.Milliseconds(),
		"audio":       len(rec.pcm) > 0,
	})
	ev := &events.Event{
		CameraID:    rec.cameraID,
		TypeID:      talkEventType,
		Source:      "user",
		OccurredAt:  rec.started.UTC(),
		Severity:    "info",
		PayloadJSON: payload,
	}
	if err := a.EventsService.Insert(ctx, ev); err != nil {
		a.Log(logger.Warn, "talk to camera %s was not recorded as an event: %v", rec.cameraID, err)
		return
	}
	attrs["event_id"] = ev.ID
	if len(rec.pcm) == 0 {
		return
	}
	path, size, err := writeTalkAudio(a.EventMediaRoot(), rec, ev.ID)
	if err != nil {
		a.Log(logger.Warn, "audio of the talk to camera %s was not kept: %v", rec.cameraID, err)
		return
	}
	err = a.Store.EventSnapshots.Insert(ctx, &store.EventSnapshot{
		EventID: ev.ID, Kind: talkAudioKind, Path: path, SizeBytes: size,
	})
	if err != nil {
		os.Remove(path) //nolint:errcheck
		a.Log(logger.Warn, "audio of the talk to camera %s was not kept: %v", rec.cameraID, err)
		return
	}
	attrs["audio_kept"] = "true"
}

// writeTalkAudio writes the talk as a WAV file where the event's
// snapshots live: <root>/<camera name>/<date>/<event id>-talk.wav.
func writeTalkAudio(root string, rec *talkRecord, eventID string) (string, int64, error) {
	if root == "" {
		return "", 0, errors.New("no event media directory")
	}
	dir := filepath.Join(root, filepath.Base(rec.cameraName), rec.started.UTC().Format("2006-01-02"))
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return "", 0, err
	}
	path := filepath.Join(dir, eventID+"-talk.wav")
	body := wavFile(rec.pcm, rec.info.SampleRate)
	if err := os.WriteFile(path, body, 0o640); err != nil {
		os.Remove(path) //nolint:errcheck
		return "", 0, err
	}
	return path, int64(len(body)), nil
}

// wavFile wraps 16-bit little-endian mono PCM in a WAV header.
func wavFile(pcm []byte, rate int) []byte {
	pcm = pcm[:len(pcm)&^1]
	out := make([]byte, 44, 44+len(pcm))
	copy(out[0:], "RIFF")
	binary.LittleEndian.PutUint32(out[4:], uint32(36+len(pcm)))
	copy(out[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(out[16:], 16)
	binary.LittleEndian.PutUint16(out[20:], 1) // PCM
	binary.LittleEndian.PutUint16(out[22:], 1) // mono
	binary.LittleEndian.PutUint32(out[24:], uint32(rate))
	binary.LittleEndian.PutUint32(out[28:], uint32(rate*2))
	binary.LittleEndian.PutUint16(out[32:], 2)
	binary.LittleEndian.PutUint16(out[34:], 16)
	copy(out[36:], "data")
	binary.LittleEndian.PutUint32(out[40:], uint32(len(pcm)))
	return append(out, pcm...)
}
