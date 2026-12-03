package detect

import (
	"os/exec"
	"syscall"
)

// dieWithParent has the kernel kill the worker when the recorder dies,
// however it dies.
func dieWithParent(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
}
