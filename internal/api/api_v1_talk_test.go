package api //nolint:revive

import (
	ctxpkg "context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/cameracred"
	"github.com/bluenviron/mediamtx/internal/cameras"
	"github.com/bluenviron/mediamtx/internal/camvendor"
	"github.com/bluenviron/mediamtx/internal/conf"
	"github.com/bluenviron/mediamtx/internal/events"
	"github.com/bluenviron/mediamtx/internal/store"
	"github.com/bluenviron/mediamtx/internal/talk"
	"github.com/bluenviron/mediamtx/internal/test"
)

// fakeSpeaker stands in for a camera's loudspeaker.
type fakeSpeaker struct {
	mu     sync.Mutex
	pcm    []byte
	closed bool
}

func (f *fakeSpeaker) Info() talk.Info { return talk.Info{Codec: "PCMA", SampleRate: 8000} }
func (f *fakeSpeaker) Write(pcm []byte) error {
	f.mu.Lock()
	f.pcm = append(f.pcm, pcm...)
	f.mu.Unlock()
	return nil
}

func (f *fakeSpeaker) Close() {
	f.mu.Lock()
	f.closed = true
	f.mu.Unlock()
}

func (f *fakeSpeaker) heard() (int, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.pcm), f.closed
}

// fakeDriver is a camera driver that can talk to the cameras whose
// address contains `speaks`.
type fakeDriver struct {
	id, name string
	makes    string // manufacturer it applies to; "" = every camera
	speaks   string
	speaker  *fakeSpeaker
	down     bool // the camera cannot be asked
	probes   int
	t        *testing.T
}

func (d *fakeDriver) ID() string   { return d.id }
func (d *fakeDriver) Name() string { return d.name }
func (d *fakeDriver) Matches(manufacturer, _ string) bool {
	return d.makes == "" || strings.EqualFold(d.makes, manufacturer)
}

func (d *fakeDriver) ProbeTalk(ctx ctxpkg.Context, cam camvendor.Camera) (talk.Info, error) {
	d.probes++
	if d.down {
		return talk.Info{}, errors.New("the camera did not answer")
	}
	u, p, err := cam.Credentials(ctx)
	require.NoError(d.t, err)
	require.Equal(d.t, "admin:pw", u+":"+p, "the camera's credentials are used")
	if d.speaks != "" && strings.Contains(cam.Host, d.speaks) {
		return talk.Info{Codec: "PCMA", SampleRate: 8000}, nil
	}
	return talk.Info{}, camvendor.ErrUnsupported
}

func (d *fakeDriver) OpenTalk(_ ctxpkg.Context, cam camvendor.Camera) (camvendor.TalkSession, error) {
	if d.speaks != "" && strings.Contains(cam.Host, d.speaks) {
		return d.speaker, nil
	}
	return nil, camvendor.ErrUnsupported
}

type talkHarness struct {
	srv     *httptestServerShim
	st      *store.Store
	speaker *fakeSpeaker
	root    string
	// onvif applies to every camera; acme only to cameras made by Acme.
	onvif, acme *fakeDriver
	api         *API
	// closeAPI closes the API once, however often it is called.
	closeAPI func()
}

func newTalkHarness(t *testing.T) *talkHarness {
	t.Helper()
	gin.SetMode(gin.TestMode)
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "recorder.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	vault, err := cameracred.Open(dir)
	require.NoError(t, err)
	svc := cameras.NewService(st, vault, cameras.NewBus(), nil)

	// A doorbell with a loudspeaker, a camera without, and one that is
	// not an RTSP camera at all.
	require.NoError(t, svc.Insert(ctxpkg.Background(), &store.Camera{
		ID: "cam-bell", Name: "doorbell", SourceType: "rtsp",
		SourceURL: "rtsp://192.0.2.1/cam/realmonitor?channel=1&subtype=0", Enabled: true,
	}, "admin", "pw"))
	require.NoError(t, svc.Insert(ctxpkg.Background(), &store.Camera{
		ID: "cam-mute", Name: "mute", SourceType: "rtsp",
		SourceURL: "rtsp://192.0.2.2/s", Enabled: true,
	}, "admin", "pw"))

	// An Acme camera whose loudspeaker only Acme's own API reaches.
	require.NoError(t, svc.Insert(ctxpkg.Background(), &store.Camera{
		ID: "cam-acme", Name: "acme", SourceType: "rtsp", Manufacturer: "Acme",
		SourceURL: "rtsp://192.0.2.3/s", Enabled: true,
	}, "admin", "pw"))

	h := &talkHarness{speaker: &fakeSpeaker{}, st: st, root: filepath.Join(dir, "snapshots")}
	h.onvif = &fakeDriver{id: "onvif", name: "ONVIF", speaks: "192.0.2.1", speaker: h.speaker, t: t}
	h.acme = &fakeDriver{id: "acme", name: "Acme API", makes: "Acme", speaks: "192.0.2.3", speaker: h.speaker, t: t}
	a := &API{
		Address:        "localhost:9997",
		ReadTimeout:    conf.Duration(10 * time.Second),
		WriteTimeout:   conf.Duration(10 * time.Second),
		Conf:           tempConf(t, "api: yes\n"),
		AuthManager:    test.NilAuthManager,
		Store:          st,
		CamerasService: svc,
		Vault:          vault,
		EventsService:  events.NewService(st.Events, st.EventRetention, nil, events.NewBus()),
		Parent:         &testParent{},
		EventMediaRoot: func() string { return h.root },
		Vendors:        camvendor.NewRegistry(h.onvif, h.acme),
	}
	require.NoError(t, a.Initialize())
	h.api = a
	var once sync.Once
	h.closeAPI = func() { once.Do(a.Close) }
	t.Cleanup(h.closeAPI)
	tr := &http.Transport{}
	t.Cleanup(tr.CloseIdleConnections)
	h.srv = &httptestServerShim{hc: &http.Client{Transport: tr}}
	return h
}

// speak opens the talk socket, sends seconds of audio and hangs up.
func (h *talkHarness) speak(t *testing.T, camID string, seconds float64) {
	t.Helper()
	ws, res, err := websocket.DefaultDialer.Dial("ws://localhost:9997/v1/cameras/"+camID+"/talk/stream", nil)
	require.NoError(t, err)
	res.Body.Close()
	var hello struct {
		Type       string `json:"type"`
		Codec      string `json:"codec"`
		SampleRate int    `json:"sample_rate"`
	}
	require.NoError(t, ws.ReadJSON(&hello))
	require.Equal(t, "ready", hello.Type)
	require.Equal(t, "PCMA", hello.Codec)
	require.Equal(t, 8000, hello.SampleRate)

	frame := make([]byte, 320) // 20 ms
	for i := range frame {
		frame[i] = byte(i)
	}
	for sent := 0; sent < int(seconds*16000); sent += len(frame) {
		require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, frame))
	}
	require.NoError(t, ws.WriteControl(websocket.CloseMessage,
		websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second)))
	ws.Close()
}

func (h *talkHarness) talkEvents(t *testing.T) []*store.Event {
	t.Helper()
	evs, _, err := h.st.Events.List(ctxpkg.Background(), store.ListEventsFilter{TypeIDs: []string{"talk"}, Limit: 10})
	require.NoError(t, err)
	return evs
}

func TestTalkSupport(t *testing.T) {
	h := newTalkHarness(t)

	res, body := h.srv.do(t, http.MethodGet, "/v1/cameras/cam-bell/talk", "")
	require.Equal(t, http.StatusOK, res.StatusCode, "%s", body)
	require.JSONEq(t, `{"camera_id":"cam-bell","supported":true,"codec":"PCMA","sample_rate":8000,"via":"onvif"}`, string(body))

	res, body = h.srv.do(t, http.MethodGet, "/v1/cameras/cam-mute/talk", "")
	require.Equal(t, http.StatusOK, res.StatusCode)
	require.JSONEq(t, `{"camera_id":"cam-mute","supported":false,"detail":"ONVIF: not offered by the camera"}`, string(body))

	// Answers are remembered: asking again does not go to the cameras.
	asked := h.onvif.probes
	h.srv.do(t, http.MethodGet, "/v1/cameras/cam-bell/talk", "")
	h.srv.do(t, http.MethodGet, "/v1/cameras/cam-mute/talk", "")
	require.Equal(t, asked, h.onvif.probes)

	res, _ = h.srv.do(t, http.MethodGet, "/v1/cameras/nope/talk", "")
	require.Equal(t, http.StatusNotFound, res.StatusCode)
}

// A camera is asked through its maker's API before the standard one,
// and talked to through whichever said yes.
func TestTalkPrefersTheCamerasOwnDriver(t *testing.T) {
	h := newTalkHarness(t)

	res, body := h.srv.do(t, http.MethodGet, "/v1/cameras/cam-acme/talk", "")
	require.Equal(t, http.StatusOK, res.StatusCode, "%s", body)
	require.JSONEq(t, `{"camera_id":"cam-acme","supported":true,"codec":"PCMA","sample_rate":8000,"via":"acme"}`, string(body))
	require.Zero(t, h.onvif.probes, "the standard is not tried once the maker's API said yes")

	h.speak(t, "cam-acme", 0.5)
	require.Eventually(t, func() bool { n, _ := h.speaker.heard(); return n == 8000 }, 3*time.Second, 20*time.Millisecond)

	// Other makes never see Acme's driver.
	h.srv.do(t, http.MethodGet, "/v1/cameras/cam-bell/talk", "")
	require.Equal(t, 1, h.acme.probes)
}

// When the maker's API has no loudspeaker to offer, the standard gets
// its turn; when a driver cannot ask the camera, that is said and not
// remembered as a no.
func TestTalkFallsBackAndExplains(t *testing.T) {
	h := newTalkHarness(t)
	h.acme.speaks = ""
	res, body := h.srv.do(t, http.MethodGet, "/v1/cameras/cam-acme/talk", "")
	require.Equal(t, http.StatusOK, res.StatusCode)
	require.JSONEq(t, `{"camera_id":"cam-acme","supported":false,"detail":"Acme API: not offered by the camera; ONVIF: not offered by the camera"}`, string(body))
}

func TestTalkDoesNotRememberACameraItCouldNotAsk(t *testing.T) {
	h2 := newTalkHarness(t)
	h2.onvif.down = true
	_, body := h2.srv.do(t, http.MethodGet, "/v1/cameras/cam-mute/talk", "")
	require.JSONEq(t, `{"camera_id":"cam-mute","supported":false,"detail":"ONVIF: the camera did not answer"}`, string(body))
	h2.onvif.down = false
	h2.onvif.speaks = "192.0.2.2"
	_, body = h2.srv.do(t, http.MethodGet, "/v1/cameras/cam-mute/talk", "")
	require.Contains(t, string(body), `"supported":true`, "asked again, because the first answer was not a no")
}

func TestTalkReachesTheSpeakerAndLeavesAnEvent(t *testing.T) {
	h := newTalkHarness(t)
	h.speak(t, "cam-bell", 1)

	require.Eventually(t, func() bool {
		n, closed := h.speaker.heard()
		return n == 16000 && closed
	}, 3*time.Second, 20*time.Millisecond, "one second of audio reaches the camera, then the session closes")

	var evs []*store.Event
	require.Eventually(t, func() bool {
		evs = h.talkEvents(t)
		return len(evs) == 1
	}, 3*time.Second, 20*time.Millisecond)
	require.Equal(t, "cam-bell", evs[0].CameraID)
	require.Equal(t, "user", evs[0].Source)
	var payload struct {
		DurationMS int64 `json:"duration_ms"`
		Audio      bool  `json:"audio"`
	}
	require.NoError(t, json.Unmarshal([]byte(evs[0].PayloadJSON), &payload))
	require.Equal(t, int64(1000), payload.DurationMS)
	require.False(t, payload.Audio)

	// Keeping the audio is off unless asked for.
	snaps, err := h.st.EventSnapshots.ListByEvent(ctxpkg.Background(), evs[0].ID)
	require.NoError(t, err)
	require.Empty(t, snaps)
	_, err = os.Stat(h.root)
	require.True(t, os.IsNotExist(err), "nothing is written when the audio is not kept")

	// The camera is free again once the talk is over.
	h.speak(t, "cam-bell", 0.5)
	require.Eventually(t, func() bool { return len(h.talkEvents(t)) == 2 }, 3*time.Second, 20*time.Millisecond)
}

func TestTalkKeepsAudioWhenAskedTo(t *testing.T) {
	h := newTalkHarness(t)
	res, body := h.srv.do(t, http.MethodPatch, "/v1/system/settings", `{"talk_record_audio":"true"}`)
	require.Equal(t, http.StatusOK, res.StatusCode, "%s", body)

	h.speak(t, "cam-bell", 1)
	var snaps []*store.EventSnapshot
	require.Eventually(t, func() bool {
		evs := h.talkEvents(t)
		if len(evs) != 1 {
			return false
		}
		var err error
		snaps, err = h.st.EventSnapshots.ListByEvent(ctxpkg.Background(), evs[0].ID)
		return err == nil && len(snaps) == 1
	}, 3*time.Second, 20*time.Millisecond)

	require.Equal(t, "audio", snaps[0].Kind)
	require.True(t, strings.HasPrefix(snaps[0].Path, filepath.Join(h.root, "doorbell")+string(filepath.Separator)))
	wav, err := os.ReadFile(snaps[0].Path)
	require.NoError(t, err)
	require.Len(t, wav, 44+16000)
	require.Equal(t, "RIFF", string(wav[0:4]))
	require.Equal(t, "WAVE", string(wav[8:12]))
	require.Equal(t, []byte{0x40, 0x1f, 0, 0}, wav[24:28], "8000 Hz")
	require.Equal(t, byte(5), wav[44+5], "the audio is what was sent")
	require.Equal(t, int64(len(wav)), snaps[0].SizeBytes)
}

func TestTalkRefusals(t *testing.T) {
	h := newTalkHarness(t)

	// A camera with no loudspeaker is refused before any socket opens.
	_, res, err := websocket.DefaultDialer.Dial("ws://localhost:9997/v1/cameras/cam-mute/talk/stream", nil)
	require.Error(t, err)
	require.Equal(t, http.StatusConflict, res.StatusCode)
	res.Body.Close()
	var msg struct{ Type, Message string }

	// One talker at a time.
	first, res, err := websocket.DefaultDialer.Dial("ws://localhost:9997/v1/cameras/cam-bell/talk/stream", nil)
	require.NoError(t, err)
	res.Body.Close()
	defer first.Close()
	require.NoError(t, first.ReadJSON(&msg))
	_, res, err = websocket.DefaultDialer.Dial("ws://localhost:9997/v1/cameras/cam-bell/talk/stream", nil)
	require.Error(t, err)
	require.Equal(t, http.StatusConflict, res.StatusCode)
	res.Body.Close()

	// A click that sent no audio leaves no event.
	first.Close()
	time.Sleep(200 * time.Millisecond)
	require.Empty(t, h.talkEvents(t))
}

// A talk in progress must not hold up the recorder shutting down.
func TestTalkEndsWhenTheAPICloses(t *testing.T) {
	h := newTalkHarness(t)
	ws, res, err := websocket.DefaultDialer.Dial("ws://localhost:9997/v1/cameras/cam-bell/talk/stream", nil)
	require.NoError(t, err)
	res.Body.Close()
	defer ws.Close()
	var msg struct{ Type string }
	require.NoError(t, ws.ReadJSON(&msg))

	done := make(chan struct{})
	go func() { h.closeAPI(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("closing the API waited on an open talk")
	}
}
