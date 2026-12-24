//go:build unix

package agent

import (
	"os/exec"
	"syscall"
	"time"
)

// killProcessGroupOnCancel runs the command in its own process group and, when
// its context ends, kills the whole group. Killing only the shell would leave a
// child such as curl or apt holding the output pipe, and the call would stay
// blocked until that child exited. WaitDelay bounds the wait for the pipe in
// any case.
func killProcessGroupOnCancel(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 2 * time.Second
}
