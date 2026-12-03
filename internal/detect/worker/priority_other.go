//go:build !linux

package worker

// LowerPriority does nothing off Linux, where the recorder is not
// deployed.
func LowerPriority() {}
