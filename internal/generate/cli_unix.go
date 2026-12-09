//go:build !windows

package generate

import (
	"os/exec"
	"syscall"
)

// killTree starts cmd in its own process group and, on cancel/timeout, kills the
// whole group so no grandchild keeps the output pipes open.
func killTree(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
}
