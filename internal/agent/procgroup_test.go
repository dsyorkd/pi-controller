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
