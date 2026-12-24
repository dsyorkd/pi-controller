//go:build !unix

package agent

import (
	"os/exec"
	"time"
)

// killProcessGroupOnCancel only bounds the wait for the output pipe where
// process groups are not available.
func killProcessGroupOnCancel(cmd *exec.Cmd) {
	cmd.WaitDelay = 2 * time.Second
}
