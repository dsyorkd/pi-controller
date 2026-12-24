package agent

import (
	"errors"
	"sync"
	"time"
)

// Installers (the K3s and Docker install scripts, which run package managers)
// must not be cut off in the middle of a package. Stopping the agent therefore
// waits for the ones that are running, and the service unit tells systemd to
// leave the rest of the service alone until then (KillMode=mixed).
var installers struct {
	mu       sync.Mutex
	n        int
	stopping bool
}

// errStopping is what a request to start an installer gets once the agent has
// begun to stop: starting one now would only get it cut off.
var errStopping = errors.New("the agent is stopping, so nothing that installs software was started; try again when it is back")

// beginInstaller counts an installer as running, before its goroutine starts, so
// a request that is in flight when the agent begins to stop is either counted
// (and waited for) or refused. Call the result when the installer ends.
func beginInstaller() (done func(), err error) {
	installers.mu.Lock()
	if installers.stopping {
		installers.mu.Unlock()
		return nil, errStopping
	}
	installers.n++
	installers.mu.Unlock()
	// A reboot or shutdown that is about to start would cut this one off. The restart checks the count after it
	// sets the flag, and this checks the flag after it counts, so one of the two always sees the other.
	if powerFlag.Load() {
		installers.mu.Lock()
		installers.n--
		installers.mu.Unlock()
		return nil, errPowerPending
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			installers.mu.Lock()
			installers.n--
			installers.mu.Unlock()
		})
	}, nil
}

// refuseNewInstallers makes beginInstaller fail from now on.
func refuseNewInstallers() {
	installers.mu.Lock()
	installers.stopping = true
	installers.mu.Unlock()
}

func installersRunning() int {
	installers.mu.Lock()
	defer installers.mu.Unlock()
	return installers.n
}

// WaitForInstallers returns once no installer is running, or false after max.
func WaitForInstallers(max time.Duration) bool {
	deadline := time.Now().Add(max)
	for installersRunning() > 0 {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(100 * time.Millisecond)
	}
	return true
}
