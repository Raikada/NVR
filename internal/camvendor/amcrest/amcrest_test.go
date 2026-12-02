package amcrest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/camvendor"
	"github.com/bluenviron/mediamtx/internal/talk"
)

// fakeCamera speaks enough of the Amcrest HTTP API to be talked to.
type fakeCamera struct {
	speaker bool
	// volumeOnly: the model answers the volume page but not getCollect.
	volumeOnly bool
	// encoding is the camera's own audio setting; "" = G.711A at 8 kHz.
	encoding  string
	frequency int
	// patient: like some cameras, read the whole upload before
	// objecting to a request that is not signed.
	unsignedPosts int

	mu    sync.Mutex
	heard []byte
	posts int
	ctype string
}

func (f *fakeCamera) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Digest: challenge once, then accept the signed request.
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, `Digest username="admin"`) || !strings.Contains(auth, `response="`) {
		if r.Method == http.MethodPost {
			f.mu.Lock()
			f.unsignedPosts++
			f.mu.Unlock()
		}
		w.Header().Set("WWW-Authenticate", `Digest realm="Login to cam", qop="auth", nonce="abc123", opaque="x"`)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch {
	case r.URL.Path == "/cgi-bin/magicBox.cgi" && r.URL.Query().Get("action") == "getDeviceType":
		io.WriteString(w, "type=AD410\r\n") //nolint:errcheck
	case r.URL.Path == "/cgi-bin/magicBox.cgi" && r.URL.Query().Get("action") == "getVendor":
		io.WriteString(w, "vendor=Amcrest\r\n") //nolint:errcheck
	case r.URL.Path == "/cgi-bin/devAudioOutput.cgi":
		if f.volumeOnly {
			http.Error(w, "Error\r\nBad Request!", http.StatusBadRequest)
			return
		}
		if f.speaker {
			io.WriteString(w, "result=1\r\n") //nolint:errcheck
		} else {
			io.WriteString(w, "result=0\r\n") //nolint:errcheck
		}
	case r.URL.Path == "/cgi-bin/configManager.cgi" && r.URL.Query().Get("name") == "Encode":
		enc, freq := f.encoding, f.frequency
		if enc == "" {
			enc = "G.711A"
		}
		if freq == 0 {
			freq = 8000
		}
		fmt.Fprintf(w, "table.Encode[0].MainFormat[0].Audio.Compression=%s\r\ntable.Encode[0].MainFormat[0].Audio.Frequency=%d\r\ntable.Encode[0].MainFormat[0].AudioEnable=true\r\n", enc, freq)
	case r.URL.Path == "/cgi-bin/configManager.cgi":
		if f.speaker {
			io.WriteString(w, "table.AudioOutputVolume[0]=80\r\n") //nolint:errcheck
		} else {
			http.Error(w, "Error", http.StatusBadRequest)
		}
	case r.URL.Path == "/cgi-bin/audio.cgi" && r.URL.Query().Get("action") == "postAudio":
		f.mu.Lock()
		f.posts++
		f.ctype = r.Header.Get("Content-Type")
		f.mu.Unlock()
		// Like the camera: play what arrives, say nothing meanwhile.
		buf := make([]byte, 1024)
		for {
			n, err := r.Body.Read(buf)
			f.mu.Lock()
			f.heard = append(f.heard, buf[:n]...)
			f.mu.Unlock()
			if err != nil {
				return
			}
		}
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeCamera) heardBytes() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.heard)
}

func camFor(t *testing.T, f *fakeCamera, password string) camvendor.Camera {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return camvendor.Camera{
		ID: "cam", Manufacturer: "Amcrest", Model: "AD410",
		Host: strings.TrimPrefix(srv.URL, "http://"),
		Credentials: func(context.Context) (string, string, error) {
			return "admin", password, nil
		},
	}
}

func TestMatchesAmcrestAndDahua(t *testing.T) {
	d := &Driver{}
	require.True(t, d.Matches("Amcrest", "AD410"))
	require.True(t, d.Matches("Dahua Technology", "IPC-HDW5442"))
	require.True(t, d.Matches("AMCREST", ""))
	require.False(t, d.Matches("Hikvision", "DS-2CD"))
	require.False(t, d.Matches("", ""))
}

func TestProbeTalk(t *testing.T) {
	d := &Driver{}
	ctx := context.Background()

	info, err := d.ProbeTalk(ctx, camFor(t, &fakeCamera{speaker: true}, "pw"))
	require.NoError(t, err)
	require.Equal(t, "PCMA", info.Codec)
	require.Equal(t, 8000, info.SampleRate)

	// A model that only shows its loudspeaker on the volume page.
	_, err = d.ProbeTalk(ctx, camFor(t, &fakeCamera{speaker: true, volumeOnly: true}, "pw"))
	require.NoError(t, err)

	_, err = d.ProbeTalk(ctx, camFor(t, &fakeCamera{}, "pw"))
	require.ErrorIs(t, err, camvendor.ErrUnsupported)

	// A camera that is not there is "could not ask", not "no".
	gone := camFor(t, &fakeCamera{speaker: true}, "pw")
	gone.Host = "127.0.0.1:1"
	_, err = d.ProbeTalk(ctx, gone)
	require.Error(t, err)
	require.NotErrorIs(t, err, camvendor.ErrUnsupported)
	require.NotContains(t, err.Error(), "127.0.0.1", "errors are safe to show")
}

func TestTalkStreamsALawToTheCamera(t *testing.T) {
	f := &fakeCamera{speaker: true}
	s, err := (&Driver{}).OpenTalk(context.Background(), camFor(t, f, "pw"))
	require.NoError(t, err)
	defer s.Close()
	require.Equal(t, 8000, s.Info().SampleRate)

	// Half a second of audio in 20 ms frames: silence, then a loud sample.
	frame := make([]byte, 320)
	for i := 0; i < 24; i++ {
		require.NoError(t, s.Write(frame))
		time.Sleep(time.Millisecond)
	}
	loud := make([]byte, 320)
	for i := 0; i < len(loud); i += 2 {
		loud[i], loud[i+1] = 0xff, 0x7f // 32767, little-endian
	}
	require.NoError(t, s.Write(loud))

	require.Eventually(t, func() bool { return f.heardBytes() == 25*160 }, 3*time.Second, 10*time.Millisecond,
		"one A-law byte per sample reaches the camera")
	f.mu.Lock()
	defer f.mu.Unlock()
	require.Equal(t, 1, f.posts, "the audio request is sent once")
	require.Zero(t, f.unsignedPosts, "and never unsigned: a camera may swallow that in silence")
	require.Equal(t, "Audio/G.711A", f.ctype)
	require.Equal(t, byte(0xd5), f.heard[0], "A-law silence")
	require.Equal(t, byte(0xaa), f.heard[len(f.heard)-1], "A-law full scale")
}

func TestTalkEndsWhenTheCameraHangsUp(t *testing.T) {
	f := &fakeCamera{speaker: true}
	srv := httptest.NewServer(f)
	cam := camvendor.Camera{
		Manufacturer: "Amcrest", Host: strings.TrimPrefix(srv.URL, "http://"),
		Credentials: func(context.Context) (string, string, error) { return "admin", "pw", nil },
	}
	s, err := (&Driver{}).OpenTalk(context.Background(), cam)
	require.NoError(t, err)
	defer s.Close()

	srv.CloseClientConnections()
	require.Eventually(t, func() bool { return s.Write(make([]byte, 320)) != nil }, 3*time.Second, 20*time.Millisecond)
	srv.Close()
}

func TestTalkRefusedByTheCamera(t *testing.T) {
	// The fake only accepts the user "admin"; anyone else is challenged
	// again, which is how a wrong password looks.
	f := &fakeCamera{speaker: true}
	cam := camFor(t, f, "pw")
	cam.Credentials = func(context.Context) (string, string, error) { return "guest", "pw", nil }
	_, err := (&Driver{}).OpenTalk(context.Background(), cam)
	require.Error(t, err)
	require.Contains(t, err.Error(), "username or password")
	require.Zero(t, f.heardBytes())
}

func TestIdentify(t *testing.T) {
	d := &Driver{}
	make_, model, err := d.Identify(context.Background(), camFor(t, &fakeCamera{}, "pw"))
	require.NoError(t, err)
	require.Equal(t, "Amcrest", make_)
	require.Equal(t, "AD410", model)

	// Some other make's web server: it has no such page.
	other := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(other.Close)
	cam := camFor(t, &fakeCamera{}, "pw")
	cam.Host = strings.TrimPrefix(other.URL, "http://")
	_, _, err = d.Identify(context.Background(), cam)
	require.ErrorIs(t, err, camvendor.ErrUnsupported)
}

// A camera with no make on record is asked what it is, once, and then
// gets its maker's driver.
func TestRegistryIdentifiesUnknownCameras(t *testing.T) {
	f := &fakeCamera{speaker: true}
	cam := camFor(t, f, "pw")
	cam.Manufacturer, cam.Model = "", ""
	reg := camvendor.NewRegistry(nil, &Driver{})
	require.Empty(t, reg.For(cam), "not matched by what is on record")

	cam = reg.Identified(context.Background(), cam)
	require.Equal(t, "Amcrest", cam.Manufacturer)
	require.Len(t, reg.For(cam), 1)

	// Remembered: the camera can go away and the answer stands.
	again := camFor(t, f, "pw")
	again.Manufacturer, again.Host = "", "127.0.0.1:1"
	require.Equal(t, "Amcrest", reg.Identified(context.Background(), again).Manufacturer)

	// A camera that could not be asked stays unknown and is not remembered.
	gone := camFor(t, f, "pw")
	gone.ID, gone.Manufacturer, gone.Host = "other", "", "127.0.0.1:1"
	require.Empty(t, reg.Identified(context.Background(), gone).Manufacturer)
}

// The camera plays what it is sent as its own audio encoding, so the
// driver follows that setting where it can and says so where it cannot.
func TestTalkFollowsTheCamerasAudioSetting(t *testing.T) {
	d := &Driver{}
	ctx := context.Background()

	mu := &fakeCamera{speaker: true, encoding: "G.711Mu", frequency: 16000}
	cam := camFor(t, mu, "pw")
	info, err := d.ProbeTalk(ctx, cam)
	require.NoError(t, err)
	require.Equal(t, "PCMU", info.Codec)
	require.Equal(t, 16000, info.SampleRate)
	require.Empty(t, info.Note)
	s, err := d.OpenTalk(ctx, cam)
	require.NoError(t, err)
	defer s.Close()
	require.NoError(t, s.Write(make([]byte, 320)))
	require.Eventually(t, func() bool { return mu.heardBytes() == 160 }, 3*time.Second, 10*time.Millisecond)
	mu.mu.Lock()
	require.Equal(t, "Audio/G.711Mu", mu.ctype)
	require.Equal(t, byte(0xff), mu.heard[0], "mu-law silence")
	mu.mu.Unlock()

	info, err = d.ProbeTalk(ctx, camFor(t, &fakeCamera{speaker: true, encoding: "AAC", frequency: 16000}, "pw"))
	require.NoError(t, err)
	require.Equal(t, "PCMA", info.Codec)
	require.Equal(t, 8000, info.SampleRate)
	require.Contains(t, info.Note, "AAC")
	require.Contains(t, info.Note, "G.711A")
}

// backChannel stands in for the camera's RTSP back channel.
type backChannel struct {
	err    error
	opened int
}

func (b *backChannel) ProbeTalk(context.Context, camvendor.Camera) (talk.Info, error) {
	return talk.Info{Codec: "PCMA", SampleRate: 8000}, b.err
}

func (b *backChannel) OpenTalk(context.Context, camvendor.Camera) (camvendor.TalkSession, error) {
	if b.err != nil {
		return nil, b.err
	}
	b.opened++
	return &session{done: make(chan struct{})}, nil
}

// A camera with a back channel is talked to through it: the AD410 plays
// an HTTP audio request only when all of it has arrived.
func TestTalkPrefersTheBackChannel(t *testing.T) {
	f := &fakeCamera{speaker: true}
	live := &backChannel{}
	d := &Driver{BackChannel: live}
	cam := camFor(t, f, "pw")
	info, err := d.ProbeTalk(context.Background(), cam)
	require.NoError(t, err)
	require.Equal(t, "PCMA", info.Codec)
	s, err := d.OpenTalk(context.Background(), cam)
	require.NoError(t, err)
	s.Close()
	require.Equal(t, 1, live.opened)
	require.Zero(t, f.posts, "nothing is sent over HTTP")

	// A back channel that could not be asked about is reported, not
	// papered over with a request that may play nothing.
	broken := errors.New("the camera did not answer over RTSP")
	d = &Driver{BackChannel: &backChannel{err: broken}}
	_, err = d.ProbeTalk(context.Background(), cam)
	require.ErrorIs(t, err, broken)
	_, err = d.OpenTalk(context.Background(), cam)
	require.ErrorIs(t, err, broken)
	require.Zero(t, f.posts)
}
