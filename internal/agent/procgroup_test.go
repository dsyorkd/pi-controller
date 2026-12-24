//go:build unix

package agent

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// A command that leaves a child holding the output pipe must still end when its
// time is up: the whole process group is killed, not only the shell.
func TestExecRunnerTimeoutKillsChildren(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := execRunner{}.Run(ctx, nil, "sh", "-c", "sleep 30 & sleep 30")
	assert.Error(t, err)
	assert.Less(t, time.Since(start), 5*time.Second, "the call must not wait for the child")
}

// An installer that traps SIGTERM and finishes its step within the grace is not
// killed; one that ignores SIGTERM is killed only after the grace.
func TestExecRunnerGraceLetsAnInstallerFinish(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	ctx = withStopGrace(ctx, 10*time.Second)
	out, err := execRunner{}.Run(ctx, nil, "sh", "-c", `trap 'echo term-seen; sleep 1; echo finished-cleanly; exit 0' TERM; sleep 30 & wait`)
	assert.Contains(t, string(out), "term-seen")
	assert.Contains(t, string(out), "finished-cleanly", "the step was allowed to finish")
	_ = err
}

func TestExecRunnerGraceEndsInKillForACommandThatIgnoresSIGTERM(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	ctx = withStopGrace(ctx, 700*time.Millisecond)
	start := time.Now()
	_, err := execRunner{}.Run(ctx, nil, "sh", "-c", `trap '' TERM; sleep 30 & sleep 30`)
	assert.Error(t, err)
	assert.GreaterOrEqual(t, time.Since(start), 600*time.Millisecond, "not killed before the grace")
	assert.Less(t, time.Since(start), 8*time.Second)
}
