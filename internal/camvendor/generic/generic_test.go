package generic

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/camvendor"
	"github.com/bluenviron/mediamtx/internal/talk"
)

func camAt(u string) camvendor.Camera {
	return camvendor.Camera{StreamURL: func(context.Context) (string, error) { return u, nil }}
}

func TestProbeSaysWhyWithoutThePassword(t *testing.T) {
	const u = "rtsp://admin:s3cr%40t@192.0.2.1:554/cam"
	d := &Driver{Probe: func(_ context.Context, raw string) (talk.Info, error) {
		return talk.Info{}, errors.New("dial " + raw + " (admin / s3cr@t): connection refused")
	}}
	_, err := d.ProbeTalk(context.Background(), camAt(u))
	require.Error(t, err)
	require.Contains(t, err.Error(), "did not answer over RTSP")
	require.Contains(t, err.Error(), "connection refused")
	require.NotContains(t, err.Error(), "s3cr")
}

func TestNoBackChannelIsUnsupported(t *testing.T) {
	d := &Driver{Probe: func(context.Context, string) (talk.Info, error) {
		return talk.Info{}, talk.ErrNoBackChannel
	}}
	_, err := d.ProbeTalk(context.Background(), camAt("rtsp://192.0.2.1/cam"))
	require.ErrorIs(t, err, camvendor.ErrUnsupported)
	_, err = (&Driver{}).ProbeTalk(context.Background(), camvendor.Camera{})
	require.ErrorIs(t, err, camvendor.ErrUnsupported)
}
