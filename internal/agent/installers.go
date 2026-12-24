package agent

import (
	"sync"
	"time"
)

// Installers (the K3s and Docker install scripts, which run package managers)
// must not be cut off in the middle of a package. Stopping the agent therefore
// waits for the ones that are running, and the service unit tells systemd to
// leave the rest of the service alone until then (KillMode=mixed).
var installers struct {
	mu sync.Mutex
	n  int
}

// trackInstaller marks an installer as running; call the result when it ends.
func trackInstaller() (done func()) {
	installers.mu.Lock()
	installers.n++
	installers.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			installers.mu.Lock()
			installers.n--
			installers.mu.Unlock()
		})
	}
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
