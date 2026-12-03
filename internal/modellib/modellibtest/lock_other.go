//go:build !unix

package modellibtest

// lockFile does nothing where there is no flock. The catalog has no
// builds for such a machine, so nothing is downloaded there.
func lockFile(string) (func(), error) {
	return func() {}, nil
}
