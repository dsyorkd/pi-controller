//go:build unix

package agent

import (
	"context"
	"os/exec"
	"syscall"
	"time"
)

type stopGraceKey struct{}

// withStopGrace tells the command runner how to end a command whose context is
// over. With no grace (the default) the whole process group is killed at once,
// which suits short commands. With a grace, for installers such as apt or dpkg
// that must not be cut off in the middle of a package, the group gets SIGTERM
// and is left to finish its step; only after grace is it killed.
func withStopGrace(ctx context.Context, grace time.Duration) context.Context {
	return context.WithValue(ctx, stopGraceKey{}, grace)
}

func stopGraceOf(ctx context.Context) time.Duration {
	g, _ := ctx.Value(stopGraceKey{}).(time.Duration)
	return g
}

// processGroupKill runs the command in its own process group, so that ending it
// ends its children too (a child such as curl or apt otherwise keeps the output
// pipe open and the call blocked). It returns a stop function to call once the
// command has returned.
func processGroupKill(ctx context.Context, cmd *exec.Cmd) (stop func()) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	grace := stopGraceOf(ctx)
	var killer *time.Timer
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		pid := cmd.Process.Pid
		if grace <= 0 {
			return syscall.Kill(-pid, syscall.SIGKILL)
		}
		// Go kills only the leader when WaitDelay ends, so WaitDelay (below)
		// is longer than grace; the group's SIGKILL has its own timer.
		killer = time.AfterFunc(grace, func() { _ = syscall.Kill(-pid, syscall.SIGKILL) })
		return syscall.Kill(-pid, syscall.SIGTERM)
	}
	cmd.WaitDelay = 2 * time.Second
	if grace > 0 {
		cmd.WaitDelay = grace + 10*time.Second
	}
	return func() {
		if killer != nil {
			killer.Stop()
		}
	}
}
