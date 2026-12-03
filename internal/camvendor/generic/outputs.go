package generic

import (
	"context"
	"errors"
	"strings"

	"github.com/bluenviron/mediamtx/internal/camvendor"
	"github.com/bluenviron/mediamtx/internal/onvif"
)

// errONVIFUnreachable is what a failed ONVIF exchange is reported as.
// The cause is left out: the HTTP library's errors quote the address.
var (
	errONVIFUnreachable = errors.New("the camera did not answer over ONVIF")
	// A rejected sign-in is an answer too: nothing was switched.
	errONVIFCredentials error = &camvendor.RefusedError{Msg: "the camera rejected the recorder's username or password over ONVIF"}
)

func relayClient(ctx context.Context, cam camvendor.Camera) (*onvif.RelayClient, error) {
	if cam.OnvifXAddr == "" {
		return nil, camvendor.ErrUnsupported
	}
	rc := &onvif.RelayClient{XAddr: cam.OnvifXAddr}
	if cam.Credentials != nil {
		username, password, err := cam.Credentials(ctx)
		if err != nil {
			return nil, errors.New("the camera's credentials could not be read")
		}
		rc.Username, rc.Password = username, password
	}
	return rc, nil
}

// safeRelay makes a relay failure fit to show and log.
func safeRelay(err error) error {
	var fault *onvif.SOAPFault
	switch {
	case errors.Is(err, onvif.ErrRelayNotSupported):
		return camvendor.ErrUnsupported
	case errors.As(err, &fault):
		// What the camera itself said; it holds no address or password.
		// It is an answer, so nothing was switched.
		if fault.Reason != "" {
			return &camvendor.RefusedError{Msg: "the camera refused the request over ONVIF (" + fault.Reason + ")"}
		}
		return &camvendor.RefusedError{Msg: "the camera refused the request over ONVIF"}
	case strings.Contains(err.Error(), "authentication required"):
		return errONVIFCredentials
	}
	return errONVIFUnreachable
}

// relayIsLight reports whether a relay's token says it drives a light.
func relayIsLight(token string) bool {
	low := strings.ToLower(token)
	return strings.Contains(low, "light") || strings.Contains(low, "lamp") || strings.Contains(low, "led")
}

// ProbeOutputs implements camvendor.Switcher over ONVIF relay outputs.
//
// ONVIF does not say what a relay is wired to. The rule here is a best
// guess: a relay whose token contains "light", "lamp" or "led" is the
// light, and the first other relay is the siren or alarm output.
func (d *Driver) ProbeOutputs(ctx context.Context, cam camvendor.Camera) ([]camvendor.Output, error) {
	rc, err := relayClient(ctx, cam)
	if err != nil {
		return nil, err
	}
	relays, err := rc.GetRelayOutputs(ctx)
	if err != nil {
		return nil, safeRelay(err)
	}
	var siren, light *camvendor.Output
	for _, r := range relays {
		switch {
		case relayIsLight(r.Token):
			if light == nil {
				light = &camvendor.Output{Kind: camvendor.OutputLight, Via: d.ID(), Token: r.Token}
			}
		case siren == nil:
			siren = &camvendor.Output{Kind: camvendor.OutputSiren, Via: d.ID(), Token: r.Token}
		}
	}
	var out []camvendor.Output
	if siren != nil {
		out = append(out, *siren)
	}
	if light != nil {
		out = append(out, *light)
	}
	if len(out) == 0 {
		return nil, camvendor.ErrUnsupported
	}
	return out, nil
}

// SetOutput implements camvendor.Switcher.
func (d *Driver) SetOutput(ctx context.Context, cam camvendor.Camera, out camvendor.Output, on bool) error {
	if out.Token == "" {
		return camvendor.ErrUnsupported
	}
	rc, err := relayClient(ctx, cam)
	if err != nil {
		return err
	}
	if err := rc.SetRelayOutputState(ctx, out.Token, on); err != nil {
		return safeRelay(err)
	}
	return nil
}
