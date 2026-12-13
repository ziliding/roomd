//go:build unix

package tools

import (
	"os/exec"
	"syscall"
)

// killGroup makes the command lead its own process group and kills the
// whole group when its context ends, so a timed-out command's children die
// with it.
func killGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
}
