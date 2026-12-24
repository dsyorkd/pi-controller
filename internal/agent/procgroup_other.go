//go:build !unix

package agent

import (
	"context"
	"os/exec"
	"time"
)

func withStopGrace(ctx context.Context, _ time.Duration) context.Context { return ctx }

// processGroupKill only bounds the wait for the output pipe where process
// groups are not available.
func processGroupKill(_ context.Context, cmd *exec.Cmd) (stop func()) {
	cmd.WaitDelay = 2 * time.Second
	return func() {}
}
