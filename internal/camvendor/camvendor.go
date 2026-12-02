// Package camvendor is where camera-make-specific behaviour plugs in.
//
// A Driver knows one family of cameras (or, for the generic driver,
// the standards every camera is supposed to speak). What a driver can
// do is expressed as small capability interfaces (Talker, …) that it
// may or may not implement. Callers ask the Registry for the drivers
// that apply to a camera, most specific first, and use the first one
// that has the capability and says the camera supports it. So a camera
// gets its maker's API where we have one and the standard otherwise,
// and adding a vendor or a capability does not touch the callers.
//
// To add a vendor: a package under internal/camvendor implementing Driver
// and the capabilities it has, listed in drivers.Default.
// To add a capability: an interface here, implemented by the drivers
// that can do it.
package camvendor

import (
	"context"
	"errors"
	"strings"

	"github.com/bluenviron/mediamtx/internal/talk"
)

// ErrUnsupported is returned by a capability when this camera does not
// offer it through this driver. The caller moves on to the next driver.
var ErrUnsupported = errors.New("not offered by this camera")

// Camera is what a driver is told about a camera. Secrets are reached
// through closures so they are never held in a struct field.
type Camera struct {
	ID           string
	Manufacturer string
	Model        string
	// Host is the camera's address without a port. Vendor HTTP services
	// are on their default port, not the RTSP one.
	Host string
	// StreamURL is the camera's RTSP URL including credentials.
	StreamURL func(ctx context.Context) (string, error)
	// Credentials are the camera's own username and password.
	Credentials func(ctx context.Context) (username, password string, err error)
}

// Driver is one family of cameras.
type Driver interface {
	// ID is stable and machine-readable: "amcrest", "onvif".
	ID() string
	// Name is for people: "Amcrest API", "ONVIF".
	Name() string
	// Matches reports whether the driver applies to a camera of this
	// make and model, as the camera itself reports them.
	Matches(manufacturer, model string) bool
}

// TalkSession carries speech to a camera's loudspeaker.
type TalkSession interface {
	Info() talk.Info
	// Write takes signed 16-bit little-endian mono PCM at Info().SampleRate.
	Write(pcm []byte) error
	Close()
}

// Talker is the two-way audio capability.
//
// Errors other than ErrUnsupported mean the camera could not be asked.
// They must be safe to log and to show: no URLs, no credentials.
type Talker interface {
	// ProbeTalk asks the camera whether it can be talked to, without
	// making a sound.
	ProbeTalk(ctx context.Context, cam Camera) (talk.Info, error)
	OpenTalk(ctx context.Context, cam Camera) (TalkSession, error)
}

// Registry holds the drivers the recorder knows.
type Registry struct {
	vendors []Driver
	generic Driver
}

// NewRegistry builds a registry. generic applies to every camera and is
// tried after any vendor driver that matches; it may be nil.
func NewRegistry(generic Driver, vendors ...Driver) *Registry {
	return &Registry{vendors: vendors, generic: generic}
}

// For returns the drivers that apply to a camera, most specific first.
func (r *Registry) For(cam Camera) []Driver {
	var out []Driver
	for _, d := range r.vendors {
		if d.Matches(cam.Manufacturer, cam.Model) {
			out = append(out, d)
		}
	}
	if r.generic != nil {
		out = append(out, r.generic)
	}
	return out
}

// ByID finds a driver by its ID, or returns nil.
func (r *Registry) ByID(id string) Driver {
	for _, d := range r.vendors {
		if d.ID() == id {
			return d
		}
	}
	if r.generic != nil && r.generic.ID() == id {
		return r.generic
	}
	return nil
}

// MakeIs reports whether a camera's reported manufacturer is one of
// names, ignoring case and surrounding text ("Amcrest Technologies").
func MakeIs(manufacturer string, names ...string) bool {
	m := strings.ToLower(manufacturer)
	for _, n := range names {
		if strings.Contains(m, strings.ToLower(n)) {
			return true
		}
	}
	return false
}
