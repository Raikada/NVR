//go:build !linux

package detect

import "os/exec"

// dieWithParent does nothing here: only Linux can tie a child's life
// to its parent's. The worker still ends when its input closes.
func dieWithParent(*exec.Cmd) {}
