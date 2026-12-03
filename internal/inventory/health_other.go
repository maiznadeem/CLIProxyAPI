//go:build !windows

package inventory

import (
	"os/exec"
	"syscall"
)

// hideWindow starts the child in its own process group so killTree can end
// the whole tree.
func hideWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func killTree(pid int) {
	_ = syscall.Kill(-pid, syscall.SIGKILL)
}
