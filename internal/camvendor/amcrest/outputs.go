package amcrest

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/bluenviron/mediamtx/internal/camvendor"
)

// The siren and the white light of a camera that has them are switched
// with the vendor's "coaxial control" call. The paths and parameters
// below are taken from the vendor's HTTP API document. They have NOT
// been tried on a real camera here: the tests run against a local
// stand-in that answers as the document says a camera does.
const (
	coaxialStatusPath  = "/cgi-bin/coaxialControlIO.cgi?action=getStatus&channel="
	coaxialControlPath = "/cgi-bin/coaxialControlIO.cgi?action=control&channel="

	// info[0].Type values.
	coaxialTypeLight = 1
	coaxialTypeSiren = 2
	// info[0].IO values.
	coaxialOn  = 1
	coaxialOff = 2
	// info[0].TriggerMode 2 is "switched by hand", as opposed to by an
	// alarm rule on the camera.
	coaxialManual = 2
)

// coaxialChannel is the channel the siren and light calls name: the
// one in the camera's stream URL, or 1 for a camera that is alone at
// its address. A camera that shares its address with another and
// whose URL names no channel cannot be told apart from the other, so
// it is treated as having no outputs rather than switching the wrong
// camera's.
func coaxialChannel(cam camvendor.Camera) (string, error) {
	switch {
	case cam.Channel > 0:
		return strconv.Itoa(cam.Channel), nil
	case cam.HostShared:
		return "", camvendor.ErrUnsupported
	}
	return "1", nil
}

// ProbeOutputs implements camvendor.Switcher. It reads the status page
// and switches nothing.
func (d *Driver) ProbeOutputs(ctx context.Context, cam camvendor.Camera) ([]camvendor.Output, error) {
	channel, err := coaxialChannel(cam)
	if err != nil {
		return nil, err
	}
	c, err := client(ctx, cam, nil)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	body, ok, err := get(ctx, c, cam.Host, coaxialStatusPath+channel)
	if err != nil {
		return nil, err
	}
	if !ok {
		// No such page on this model.
		return nil, camvendor.ErrUnsupported
	}
	var out []camvendor.Output
	if hasKey(body, "status.status.Speaker") {
		out = append(out, camvendor.Output{Kind: camvendor.OutputSiren, Via: d.ID()})
	}
	if hasKey(body, "status.status.WhiteLight") {
		out = append(out, camvendor.Output{Kind: camvendor.OutputLight, Via: d.ID()})
	}
	if len(out) == 0 {
		return nil, camvendor.ErrUnsupported
	}
	return out, nil
}

// hasKey reports whether a CGI answer has a line `key=...`.
func hasKey(body, key string) bool {
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), key+"=") {
			return true
		}
	}
	return false
}

// SetOutput implements camvendor.Switcher.
func (d *Driver) SetOutput(ctx context.Context, cam camvendor.Camera, out camvendor.Output, on bool) error {
	var typ int
	var what string
	switch out.Kind {
	case camvendor.OutputSiren:
		typ, what = coaxialTypeSiren, "siren"
	case camvendor.OutputLight:
		typ, what = coaxialTypeLight, "light"
	default:
		return camvendor.ErrUnsupported
	}
	channel, err := coaxialChannel(cam)
	if err != nil {
		return err
	}
	c, err := client(ctx, cam, nil)
	if err != nil {
		return err
	}
	io := coaxialOff
	if on {
		io = coaxialOn
	}
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	// The brackets are part of the parameter names and are sent as they are.
	path := fmt.Sprintf("%s%s&info[0].Type=%d&info[0].IO=%d&info[0].TriggerMode=%d", coaxialControlPath, channel, typ, io, coaxialManual)
	body, ok, err := get(ctx, c, cam.Host, path)
	if errors.Is(err, errCredentials) {
		// A rejected sign-in is an answer too: nothing was switched.
		return &camvendor.RefusedError{Msg: err.Error(), Cause: err}
	}
	if err != nil {
		return err
	}
	if !ok || strings.HasPrefix(strings.ToLower(strings.TrimSpace(body)), "error") {
		// The camera answered and said no: nothing was switched.
		return &camvendor.RefusedError{Msg: "the camera refused to switch its " + what}
	}
	return nil
}
