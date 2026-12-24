package agent

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// Stopping the agent waits for a running installer instead of leaving it to be
// killed with the process.
func TestStopWaitsForARunningInstaller(t *testing.T) {
	assert.True(t, WaitForInstallers(time.Second), "nothing running: no wait")

	end := trackInstaller()
	assert.False(t, WaitForInstallers(300*time.Millisecond), "an installer is running")

	go func() {
		time.Sleep(200 * time.Millisecond)
		end()
		end() // ending twice is harmless
	}()
	start := time.Now()
	assert.True(t, WaitForInstallers(5*time.Second), "returns when the installer ends")
	assert.GreaterOrEqual(t, time.Since(start), 150*time.Millisecond)
	assert.Zero(t, installersRunning())
}
