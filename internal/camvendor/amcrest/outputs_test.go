package amcrest

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/camvendor"
)

// outputCamera answers the coaxial control pages the way the vendor's
// API document describes. It is a stand-in, not a recording of a camera.
type outputCamera struct {
	siren, light bool
	// noPage: the model has no coaxial control page at all.
	noPage bool
	// refuse: the control call is answered with an error.
	refuse bool
	// rejectAll: the camera accepts no username or password.
	rejectAll bool

	mu       sync.Mutex
	controls []string
	// asked are the channels the status page was asked for.
	asked []string
}

func (f *outputCamera) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	auth := r.Header.Get("Authorization")
	if f.rejectAll || !strings.HasPrefix(auth, `Digest username="admin"`) || !strings.Contains(auth, `response="`) {
		w.Header().Set("WWW-Authenticate", `Digest realm="Login to cam", qop="auth", nonce="abc123", opaque="x"`)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if r.URL.Path != "/cgi-bin/coaxialControlIO.cgi" || f.noPage {
		http.Error(w, "Error\r\nBad Request!", http.StatusBadRequest)
		return
	}
	q := r.URL.Query()
	switch q.Get("action") {
	case "getStatus":
		if q.Get("channel") == "" {
			http.Error(w, "Error", http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.asked = append(f.asked, q.Get("channel"))
		f.mu.Unlock()
		if f.light {
			io.WriteString(w, "status.status.WhiteLight=Off\r\n") //nolint:errcheck
		}
		if f.siren {
			io.WriteString(w, "status.status.Speaker=Off\r\n") //nolint:errcheck
		}
		if !f.light && !f.siren {
			io.WriteString(w, "status.status=\r\n") //nolint:errcheck
		}
	case "control":
		if f.refuse {
			io.WriteString(w, "Error\r\n") //nolint:errcheck
			return
		}
		f.mu.Lock()
		f.controls = append(f.controls, r.URL.RawQuery)
		f.mu.Unlock()
		io.WriteString(w, "OK\r\n") //nolint:errcheck
	default:
		http.Error(w, "Error", http.StatusBadRequest)
	}
}

func outputCam(t *testing.T, f *outputCamera) camvendor.Camera {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return camvendor.Camera{
		ID: "cam-1", Manufacturer: "Amcrest", Host: strings.TrimPrefix(srv.URL, "http://"),
		Credentials: func(context.Context) (string, string, error) { return "admin", "pw", nil },
	}
}

func TestProbeOutputs(t *testing.T) {
	siren := camvendor.Output{Kind: camvendor.OutputSiren, Via: "amcrest"}
	light := camvendor.Output{Kind: camvendor.OutputLight, Via: "amcrest"}
	cases := []struct {
		name string
		cam  *outputCamera
		want []camvendor.Output
	}{
		{"siren only", &outputCamera{siren: true}, []camvendor.Output{siren}},
		{"light only", &outputCamera{light: true}, []camvendor.Output{light}},
		{"both", &outputCamera{siren: true, light: true}, []camvendor.Output{siren, light}},
	}
	for _, tc := range cases {
		got, err := (&Driver{}).ProbeOutputs(context.Background(), outputCam(t, tc.cam))
		require.NoError(t, err, tc.name)
		require.Equal(t, tc.want, got, tc.name)
		require.Empty(t, tc.cam.controls, "asking switches nothing")
	}

	// Neither, in both ways a camera can say so.
	for _, f := range []*outputCamera{{}, {noPage: true}} {
		_, err := (&Driver{}).ProbeOutputs(context.Background(), outputCam(t, f))
		require.ErrorIs(t, err, camvendor.ErrUnsupported)
	}

	// Bad credentials are an error, not "has none".
	_, err := (&Driver{}).ProbeOutputs(context.Background(), outputCam(t, &outputCamera{siren: true, rejectAll: true}))
	require.ErrorIs(t, err, errCredentials)
	require.NotErrorIs(t, err, camvendor.ErrUnsupported)

	// A camera the recorder has no address or credentials for.
	_, err = (&Driver{}).ProbeOutputs(context.Background(), camvendor.Camera{ID: "x"})
	require.ErrorIs(t, err, camvendor.ErrUnsupported)
}

func TestSetOutput(t *testing.T) {
	f := &outputCamera{siren: true, light: true}
	cam := outputCam(t, f)
	d := &Driver{}
	ctx := context.Background()
	siren := camvendor.Output{Kind: camvendor.OutputSiren, Via: "amcrest"}
	light := camvendor.Output{Kind: camvendor.OutputLight, Via: "amcrest"}

	require.NoError(t, d.SetOutput(ctx, cam, siren, true))
	require.NoError(t, d.SetOutput(ctx, cam, siren, false))
	require.NoError(t, d.SetOutput(ctx, cam, light, true))
	require.NoError(t, d.SetOutput(ctx, cam, light, false))
	require.Equal(t, []string{
		"action=control&channel=1&info[0].Type=2&info[0].IO=1&info[0].TriggerMode=2",
		"action=control&channel=1&info[0].Type=2&info[0].IO=2&info[0].TriggerMode=2",
		"action=control&channel=1&info[0].Type=1&info[0].IO=1&info[0].TriggerMode=2",
		"action=control&channel=1&info[0].Type=1&info[0].IO=2&info[0].TriggerMode=2",
	}, f.controls)

	// Something that is neither.
	require.ErrorIs(t, d.SetOutput(ctx, cam, camvendor.Output{Kind: "door"}, true), camvendor.ErrUnsupported)

	// The camera refuses, in both ways it can.
	for _, bad := range []*outputCamera{{refuse: true}, {noPage: true}} {
		err := d.SetOutput(ctx, outputCam(t, bad), siren, true)
		require.EqualError(t, err, "the camera refused to switch its siren")
		require.True(t, camvendor.NotDone(err), "a refusal says nothing was switched")
	}

	// Bad credentials; the error is safe to show.
	bad := outputCam(t, &outputCamera{rejectAll: true})
	err := d.SetOutput(ctx, bad, light, true)
	require.ErrorIs(t, err, errCredentials)
	require.NotContains(t, err.Error(), bad.Host)
	require.True(t, camvendor.NotDone(err), "a rejected sign-in switched nothing")

	// A camera that is not there.
	gone := httptest.NewServer(http.NotFoundHandler())
	host := strings.TrimPrefix(gone.URL, "http://")
	gone.Close()
	err = d.SetOutput(ctx, camvendor.Camera{Host: host, Credentials: cam.Credentials}, siren, true)
	require.ErrorIs(t, err, errUnreachable)
	require.NotContains(t, err.Error(), host)
	require.False(t, camvendor.NotDone(err), "no answer leaves open that it switched")
}

// A device with several channels: the calls name the channel in the
// camera's stream URL, never another camera's.
func TestOutputsUseTheCamerasChannel(t *testing.T) {
	f := &outputCamera{siren: true, light: true}
	cam := outputCam(t, f)
	d := &Driver{}
	ctx := context.Background()
	siren := camvendor.Output{Kind: camvendor.OutputSiren, Via: "amcrest"}

	cam.Channel, cam.HostShared = 2, true
	got, err := d.ProbeOutputs(ctx, cam)
	require.NoError(t, err)
	require.Len(t, got, 2)
	require.Equal(t, []string{"2"}, f.asked)
	require.NoError(t, d.SetOutput(ctx, cam, siren, true))
	require.Equal(t, []string{"action=control&channel=2&info[0].Type=2&info[0].IO=1&info[0].TriggerMode=2"}, f.controls)

	// The address is shared and the URL names no channel: which camera
	// this is cannot be told, so it has no outputs and nothing is sent.
	cam.Channel = 0
	_, err = d.ProbeOutputs(ctx, cam)
	require.ErrorIs(t, err, camvendor.ErrUnsupported)
	require.ErrorIs(t, d.SetOutput(ctx, cam, siren, true), camvendor.ErrUnsupported)
	require.Len(t, f.asked, 1)
	require.Len(t, f.controls, 1)

	// Alone at its address, it is channel 1.
	cam.HostShared = false
	_, err = d.ProbeOutputs(ctx, cam)
	require.NoError(t, err)
	require.Equal(t, []string{"2", "1"}, f.asked)
}
