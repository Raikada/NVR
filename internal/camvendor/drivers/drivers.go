// Package drivers lists the vendor drivers the recorder ships with.
package drivers

import (
	"github.com/bluenviron/mediamtx/internal/camvendor"
	"github.com/bluenviron/mediamtx/internal/camvendor/amcrest"
	"github.com/bluenviron/mediamtx/internal/camvendor/generic"
)

// Default is every driver the recorder knows: makers' own APIs first,
// then the standards every camera is meant to speak.
func Default() *camvendor.Registry {
	return camvendor.NewRegistry(
		&generic.Driver{},
		&amcrest.Driver{},
	)
}
