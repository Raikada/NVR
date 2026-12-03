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
// How the audio reaches the camera is up to the camera's drivers
// (internal/camvendor): its maker's API where the recorder has one,
// else the ONVIF back channel. Nothing here touches the session that
// ingests and records the camera.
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
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"

	"github.com/bluenviron/mediamtx/internal/camvendor"
	"github.com/bluenviron/mediamtx/internal/camvendor/drivers"
	"github.com/bluenviron/mediamtx/internal/defs"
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

// talkProbeResult is what the camera's drivers said about talking to it.
type talkProbeResult struct {
	info talk.Info
	ok   bool
	// via is the ID of the driver that can talk to the camera.
	via string
	// detail says, per driver asked, why not; for people.
	detail string
	at     time.Time
}

// talkState is what the API remembers about talk between requests.
type talkState struct {
	mu     sync.Mutex
	probes map[string]talkProbeResult
	// said is the last answer of each camera that was written to the
	// log, so the hourly probe can keep quiet about one that has not
	// changed.
	said map[string]string
	busy map[string]bool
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

// known reports what the camera last said about being talked to,
// however long ago: ok is whether it can be, found whether it was ever
// asked. It is for listing what a camera can do; a talk asks again.
func (s *talkState) known(id string) (ok, found bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, found := s.probes[id]
	return r.ok, found
}

// changed notes the answer a camera gave and reports whether it is
// another one than the last that was noted.
func (s *talkState) changed(id, answer string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if last, found := s.said[id]; found && last == answer {
		return false
	}
	if s.said == nil {
		s.said = map[string]string{}
	}
	s.said[id] = answer
	return true
}

func (s *talkState) forget(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.probes, id)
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

// talkCamera resolves the request's camera for its drivers, or writes
// the error and returns ok=false.
func (a *API) talkCamera(ctx *gin.Context) (cam camvendor.Camera, name string, ok bool) {
	if a.CamerasService == nil {
		a.writeError(ctx, http.StatusServiceUnavailable, errors.New("cameras stack not wired"))
		return cam, "", false
	}
	id := ctx.Param("id")
	row, err := a.CamerasService.Get(ctx.Request.Context(), id)
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, store.ErrCameraNotFound) {
		a.writeError(ctx, http.StatusNotFound, errors.New("camera not found"))
		return cam, "", false
	}
	if err != nil {
		a.writeError(ctx, http.StatusInternalServerError, err)
		return cam, "", false
	}
	cam = camvendor.Camera{ID: id, Manufacturer: row.Manufacturer, Model: row.Model}
	if row.SourceType != "rtsp" && row.SourceType != "rtsps" && row.SourceType != "onvif" {
		// Not a camera the recorder connects to: no driver can reach it.
		return cam, row.Name, true
	}
	if u, perr := url.Parse(row.SourceURL); perr == nil {
		cam.Host = u.Hostname()
	}
	// The URL carries the camera's password and must never be logged.
	stream := func(c context.Context) (string, error) {
		u, merr := a.CamerasService.MaterializeRTSPURL(c, id)
		if merr != nil {
			return "", merr
		}
		if !strings.HasPrefix(u, "rtsp://") && !strings.HasPrefix(u, "rtsps://") {
			return "", nil
		}
		return u, nil
	}
	cam.StreamURL = stream
	cam.Credentials = func(c context.Context) (string, string, error) {
		raw, serr := stream(c)
		if serr != nil {
			return "", "", serr
		}
		u, perr := url.Parse(raw)
		if perr != nil || u.User == nil {
			return "", "", errors.New("camera has no credentials")
		}
		password, _ := u.User.Password()
		return u.User.Username(), password, nil
	}
	return cam, row.Name, true
}

func (a *API) vendors() *camvendor.Registry {
	a.talk.mu.Lock()
	defer a.talk.mu.Unlock()
	if a.Vendors == nil {
		// Kept: the registry remembers what it learns about cameras.
		a.Vendors = drivers.Default()
	}
	return a.Vendors
}

// talkResolve finds the driver that can talk to the camera, asking the
// camera's drivers in order (its maker's first) unless the answer is
// still fresh. A camera that could not be asked is not remembered.
func (a *API) talkResolve(ctx context.Context, cam camvendor.Camera) talkProbeResult {
	return a.talkAsk(ctx, cam, false)
}

// talkAsk is talkResolve. With onlyChanges, which the hourly probe of
// every camera uses, the answer is written to the log only when it is
// not the one the camera gave last time.
func (a *API) talkAsk(ctx context.Context, cam camvendor.Camera, onlyChanges bool) talkProbeResult {
	if r, fresh := a.talk.cached(cam.ID, time.Now()); fresh {
		return r
	}
	say := func(answer, format string, args ...any) {
		if a.talk.changed(cam.ID, answer) || !onlyChanges {
			a.Log(logger.Info, format, args...)
		}
	}
	// A camera added by its stream URL has no make on record: find out.
	cam = a.vendors().Identified(ctx, cam)
	var notes []string
	certain := true
	for _, d := range a.vendors().For(cam) {
		t, can := d.(camvendor.Talker)
		if !can || (cam.StreamURL == nil && cam.Credentials == nil) {
			continue
		}
		pctx, cancel := context.WithTimeout(ctx, talkProbeTimeout)
		info, err := t.ProbeTalk(pctx, cam)
		cancel()
		switch {
		case err == nil:
			r := talkProbeResult{info: info, ok: true, via: d.ID(), detail: info.Note, at: time.Now()}
			a.talk.remember(cam.ID, r)
			say("yes: "+d.ID(), "camera %s can be talked to through %s", cam.ID, d.Name())
			return r
		case errors.Is(err, camvendor.ErrUnsupported):
			notes = append(notes, d.Name()+": not offered by the camera")
		default:
			certain = false
			// Talker errors are safe to log by contract.
			notes = append(notes, d.Name()+": "+err.Error())
		}
	}
	r := talkProbeResult{detail: strings.Join(notes, "; "), at: time.Now()}
	if r.detail == "" {
		r.detail = "the recorder does not connect to this camera directly"
	}
	if certain {
		a.talk.remember(cam.ID, r)
	}
	say("no: "+r.detail, "camera %s cannot be talked to (%s)", cam.ID, r.detail)
	return r
}

type talkWire struct {
	CameraID   string `json:"camera_id"`
	Supported  bool   `json:"supported"`
	Codec      string `json:"codec,omitempty"`
	SampleRate int    `json:"sample_rate,omitempty"`
	// Via is the driver that reaches the loudspeaker: "amcrest", "onvif".
	Via string `json:"via,omitempty"`
	// Detail says why not, per driver asked; or, when supported, what
	// to know about this camera. For people, not programs.
	Detail string `json:"detail,omitempty"`
}

// onV1TalkGet answers whether the camera has a loudspeaker the
// recorder can send to, by asking the camera (and remembering).
func (a *API) onV1TalkGet(ctx *gin.Context) {
	cam, _, ok := a.talkCamera(ctx)
	if !ok {
		return
	}
	r := a.talkResolve(ctx.Request.Context(), cam)
	ctx.JSON(http.StatusOK, talkWire{
		CameraID: cam.ID, Supported: r.ok, Codec: r.info.Codec, SampleRate: r.info.SampleRate,
		Via: r.via, Detail: r.detail,
	})
}

// onV1TalkStream carries one operator's voice to one camera.
func (a *API) onV1TalkStream(ctx *gin.Context) {
	cam, camName, ok := a.talkCamera(ctx)
	if !ok {
		return
	}
	id := cam.ID
	found := a.talkResolve(ctx.Request.Context(), cam)
	talker, _ := a.vendors().ByID(found.via).(camvendor.Talker)
	if !found.ok || talker == nil {
		a.writeError(ctx, http.StatusConflict, errors.New("this camera cannot be talked to"))
		return
	}
	// A person always wins over the assistant: a spoken conversation
	// going on at this camera is ended, and its loudspeaker handed over.
	if a.voiceLive(id) {
		a.voiceEnd(id, defs.ConversationEndedOperator)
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
	sess, err := talker.OpenTalk(octx, cam)
	cancel()
	if err != nil {
		msg := "Could not reach the camera's loudspeaker."
		if errors.Is(err, camvendor.ErrUnsupported) {
			msg = "This camera does not offer two-way audio."
		}
		// Whatever was believed about this camera was wrong: ask again.
		a.talk.forget(id)
		// Talker errors are safe to log by contract.
		a.Log(logger.Warn, "talk to camera %s through %s could not start: %v", id, found.via, err)
		bye(gin.H{"type": "error", "message": msg})
		return
	}
	defer sess.Close()

	info := sess.Info()
	tell(gin.H{"type": "ready", "codec": info.Codec, "sample_rate": info.SampleRate})

	// Whether to keep the audio is decided when the talk starts, so a
	// setting changed mid-sentence does not cut a recording in half.
	keep := a.talkKeepsAudio(ctx.Request.Context())
	started := time.Now()
	rec := talkRecord{cameraID: id, cameraName: camName, started: started, info: info, via: found.via}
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
	// via is the driver that carried the audio.
	via string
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
		"via":         rec.via,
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
