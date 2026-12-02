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
	"sync"
	"time"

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

// Identifier is implemented by a vendor driver that can recognise its
// own cameras by asking them, for cameras whose make was never
// recorded (added by stream URL rather than found through ONVIF).
type Identifier interface {
	// Identify returns the make and model the camera reports, or
	// ErrUnsupported when the camera is not one of this driver's.
	Identify(ctx context.Context, cam Camera) (manufacturer, model string, err error)
}

const (
	identifyTimeout = 6 * time.Second
	// How long "none of our vendors" is believed before asking again.
	unknownFor = 10 * time.Minute
)

type identity struct {
	manufacturer, model string
	at                  time.Time
}

// Registry holds the drivers the recorder knows.
type Registry struct {
	vendors []Driver
	generic Driver

	mu     sync.Mutex
	learnt map[string]identity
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

// Identified returns cam with its make filled in when the camera's
// record does not name a vendor the recorder has a driver for: each
// vendor driver that can is asked whether the camera is one of its own.
// What is learnt is remembered for as long as the recorder runs; a
// camera that could not be asked is asked again next time.
func (r *Registry) Identified(ctx context.Context, cam Camera) Camera {
	for _, d := range r.vendors {
		if d.Matches(cam.Manufacturer, cam.Model) {
			return cam
		}
	}
	if cam.ID == "" || cam.Host == "" || cam.Credentials == nil {
		return cam
	}
	r.mu.Lock()
	known, found := r.learnt[cam.ID]
	r.mu.Unlock()
	if found && (known.manufacturer != "" || time.Since(known.at) < unknownFor) {
		if known.manufacturer != "" {
			cam.Manufacturer, cam.Model = known.manufacturer, known.model
		}
		return cam
	}

	certain := true
	var got identity
	for _, d := range r.vendors {
		id, can := d.(Identifier)
		if !can {
			continue
		}
		ictx, cancel := context.WithTimeout(ctx, identifyTimeout)
		manufacturer, model, err := id.Identify(ictx, cam)
		cancel()
		if err == nil && manufacturer != "" {
			got = identity{manufacturer: manufacturer, model: model}
			break
		}
		if err != nil && !errors.Is(err, ErrUnsupported) {
			certain = false
		}
	}
	if got.manufacturer == "" && !certain {
		return cam
	}
	got.at = time.Now()
	r.mu.Lock()
	if r.learnt == nil {
		r.learnt = map[string]identity{}
	}
	r.learnt[cam.ID] = got
	r.mu.Unlock()
	if got.manufacturer != "" {
		cam.Manufacturer, cam.Model = got.manufacturer, got.model
	}
	return cam
}

// LearntMake returns the make Identified found for a camera whose
// record has none, or "" when it has not been found (yet). It does not
// ask the camera.
func (r *Registry) LearntMake(cameraID string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.learnt[cameraID].manufacturer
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
