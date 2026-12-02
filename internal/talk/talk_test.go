package talk

import (
	"context"
	"encoding/binary"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/pion/rtp"
	"github.com/stretchr/testify/require"
)

// camera is a stand-in RTSP camera that records what it is sent on
// its back channel.
type camera struct {
	stream *gortsplib.ServerStream

	mu       sync.Mutex
	payload  []byte
	stamps   []uint32
	sizes    []int
	setups   int
	sessions int
}

func (c *camera) OnSessionOpen(*gortsplib.ServerHandlerOnSessionOpenCtx) {
	c.mu.Lock()
	c.sessions++
	c.mu.Unlock()
}

func (c *camera) OnDescribe(*gortsplib.ServerHandlerOnDescribeCtx) (*base.Response, *gortsplib.ServerStream, error) {
	return &base.Response{StatusCode: base.StatusOK}, c.stream, nil
}

func (c *camera) OnSetup(*gortsplib.ServerHandlerOnSetupCtx) (*base.Response, *gortsplib.ServerStream, error) {
	c.mu.Lock()
	c.setups++
	c.mu.Unlock()
	return &base.Response{StatusCode: base.StatusOK}, c.stream, nil
}

func (c *camera) OnPlay(ctx *gortsplib.ServerHandlerOnPlayCtx) (*base.Response, error) {
	ctx.Session.OnPacketRTPAny(func(_ *description.Media, _ format.Format, pkt *rtp.Packet) {
		c.mu.Lock()
		c.payload = append(c.payload, pkt.Payload...)
		c.stamps = append(c.stamps, pkt.Timestamp)
		c.sizes = append(c.sizes, len(pkt.Payload))
		c.mu.Unlock()
	})
	return &base.Response{StatusCode: base.StatusOK}, nil
}

func freePort(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer l.Close() //nolint:errcheck
	return l.Addr().String()
}

// startCamera serves a stream with a video-less forward audio channel
// and, when backChannel is set, a G.711 back channel.
func startCamera(t *testing.T, backChannel bool, mulaw bool) (*camera, string) {
	t.Helper()
	cam := &camera{}
	addr := freePort(t)
	srv := &gortsplib.Server{Handler: cam, RTSPAddress: addr}
	require.NoError(t, srv.Start())
	t.Cleanup(srv.Close)

	pt := uint8(8)
	if mulaw {
		pt = 0
	}
	g711 := func() format.Format {
		return &format.G711{PayloadTyp: pt, MULaw: mulaw, SampleRate: 8000, ChannelCount: 1}
	}
	medias := []*description.Media{{Type: description.MediaTypeAudio, Formats: []format.Format{g711()}}}
	if backChannel {
		medias = append(medias, &description.Media{Type: description.MediaTypeAudio, IsBackChannel: true, Formats: []format.Format{g711()}})
	}
	cam.stream = &gortsplib.ServerStream{Server: srv, Desc: &description.Session{Medias: medias}}
	require.NoError(t, cam.stream.Initialize())
	t.Cleanup(cam.stream.Close)
	return cam, "rtsp://" + addr + "/stream"
}

func TestProbeFindsBackChannel(t *testing.T) {
	cam, url := startCamera(t, true, false)
	info, err := Probe(context.Background(), url)
	require.NoError(t, err)
	require.Equal(t, Info{Codec: "PCMA", SampleRate: 8000}, info)
	// Asking must not set anything up on the camera.
	cam.mu.Lock()
	defer cam.mu.Unlock()
	require.Zero(t, cam.setups)
}

func TestProbeWithoutBackChannel(t *testing.T) {
	_, url := startCamera(t, false, false)
	_, err := Probe(context.Background(), url)
	require.ErrorIs(t, err, ErrNoBackChannel)
}

func TestSessionSendsAudio(t *testing.T) {
	for _, mulaw := range []bool{false, true} {
		cam, url := startCamera(t, true, mulaw)
		s, err := Open(context.Background(), url)
		require.NoError(t, err)
		if mulaw {
			require.Equal(t, "PCMU", s.Info().Codec)
		}

		// Two 20 ms frames of a constant level, little-endian.
		frame := make([]byte, 160*2)
		for i := 0; i < 160; i++ {
			binary.LittleEndian.PutUint16(frame[2*i:], uint16(8000))
		}
		require.NoError(t, s.Write(frame))
		require.NoError(t, s.Write(frame))
		// An odd trailing byte and an empty write are harmless.
		require.NoError(t, s.Write(nil))

		require.Eventually(t, func() bool {
			cam.mu.Lock()
			defer cam.mu.Unlock()
			return len(cam.payload) == 320
		}, 3*time.Second, 20*time.Millisecond)

		cam.mu.Lock()
		// Only the back channel was set up, and one G.711 byte per sample
		// arrived with timestamps that run on from one write to the next.
		require.Equal(t, 1, cam.setups)
		first := cam.payload[0]
		for _, b := range cam.payload {
			require.Equal(t, first, b)
		}
		sent := uint32(0)
		for i, stamp := range cam.stamps {
			require.Equal(t, cam.stamps[0]+sent, stamp)
			sent += uint32(cam.sizes[i])
		}
		cam.mu.Unlock()

		s.Close()
		require.Error(t, s.Write(frame))
		s.Close()
	}
}

func TestCandidatesAddOnvifProtoForDahuaURLs(t *testing.T) {
	require.Equal(t,
		[]string{"rtsp://h/cam/realmonitor?channel=1&subtype=0", "rtsp://h/cam/realmonitor?channel=1&subtype=0&proto=Onvif"},
		candidates("rtsp://h/cam/realmonitor?channel=1&subtype=0"))
	require.Len(t, candidates("rtsp://h/cam/realmonitor?channel=1&proto=Onvif"), 1)
	require.Len(t, candidates("rtsp://h/Streaming/Channels/101"), 1)
}
