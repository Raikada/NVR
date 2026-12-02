// Package generic is the driver for what cameras do through standards
// (ONVIF, RTSP) rather than a maker's own API. It applies to every
// camera and is tried after any vendor driver.
package generic

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/bluenviron/mediamtx/internal/camvendor"
	"github.com/bluenviron/mediamtx/internal/talk"
)

// Driver is the standards driver.
type Driver struct {
	// Test seams; nil means the real thing.
	Probe func(ctx context.Context, rawURL string) (talk.Info, error)
	Open  func(ctx context.Context, rawURL string) (*talk.Session, error)
}

// ID implements camvendor.Driver.
func (*Driver) ID() string { return "onvif" }

// Name implements camvendor.Driver.
func (*Driver) Name() string { return "ONVIF" }

// Matches implements camvendor.Driver: every camera.
func (*Driver) Matches(string, string) bool { return true }

// errUnreachable is what a failed RTSP exchange is reported as.
var errUnreachable = errors.New("the camera did not answer over RTSP")

func streamURL(ctx context.Context, cam camvendor.Camera) (string, error) {
	if cam.StreamURL == nil {
		return "", camvendor.ErrUnsupported
	}
	u, err := cam.StreamURL(ctx)
	if err != nil {
		return "", errors.New("the camera's credentials could not be read")
	}
	if u == "" {
		return "", camvendor.ErrUnsupported
	}
	return u, nil
}

// safe makes an RTSP failure fit to show and log. The RTSP library's
// errors can quote the camera URL, password and all, so the cause is
// kept only with every form of the credentials struck out.
func safe(err error, rawURL string) error {
	if errors.Is(err, talk.ErrNoBackChannel) {
		return camvendor.ErrUnsupported
	}
	cause := err.Error()
	if u, perr := url.Parse(rawURL); perr == nil && u.User != nil {
		secrets := []string{u.User.String()}
		if pw, ok := u.User.Password(); ok && pw != "" {
			secrets = append(secrets, pw, url.QueryEscape(pw), url.PathEscape(pw))
		}
		for _, secret := range secrets {
			cause = strings.ReplaceAll(cause, secret, "***")
		}
	} else if perr != nil {
		return errUnreachable
	}
	return fmt.Errorf("%w (%s)", errUnreachable, cause)
}

// ProbeTalk implements camvendor.Talker over the ONVIF audio back channel.
func (d *Driver) ProbeTalk(ctx context.Context, cam camvendor.Camera) (talk.Info, error) {
	u, err := streamURL(ctx, cam)
	if err != nil {
		return talk.Info{}, err
	}
	probe := d.Probe
	if probe == nil {
		probe = talk.Probe
	}
	info, err := probe(ctx, u)
	if err != nil {
		return talk.Info{}, safe(err, u)
	}
	return info, nil
}

// OpenTalk implements camvendor.Talker.
func (d *Driver) OpenTalk(ctx context.Context, cam camvendor.Camera) (camvendor.TalkSession, error) {
	u, err := streamURL(ctx, cam)
	if err != nil {
		return nil, err
	}
	open := d.Open
	if open == nil {
		open = talk.Open
	}
	s, err := open(ctx, u)
	if err != nil {
		return nil, safe(err, u)
	}
	return s, nil
}
