package agent

import (
	"fmt"
	"sync"
)

// diskWork is the one lock that everything which writes to disks or to the node's settings takes before it
// starts: formatting a disk, a partition change, and a settings change. A format and a partition change on the
// same disk must never overlap (a failed partition write puts the saved table back, which would overwrite a disk
// that was formatted in between), and a settings change that waits to be confirmed may roll back mounts and
// network, so none of them starts while another is running or waiting.
var diskWork struct {
	mu   sync.Mutex
	what string
}

// diskWorkStart takes the lock for what, or says what holds it. The lock is not waited for.
func diskWorkStart(what string) (release func(), busy string) {
	diskWork.mu.Lock()
	defer diskWork.mu.Unlock()
	if diskWork.what != "" {
		return nil, diskWork.what
	}
	diskWork.what = what
	return func() {
		diskWork.mu.Lock()
		diskWork.what = ""
		diskWork.mu.Unlock()
	}, ""
}

// diskWorkBusy says what is holding the lock right now, or "".
func diskWorkBusy() string {
	diskWork.mu.Lock()
	defer diskWork.mu.Unlock()
	return diskWork.what
}

// settingsChangeBusy is the refusal for a disk change while a settings change is applied, waits to be confirmed
// or is rolled back, or "".
func settingsChangeBusy() string {
	if msg := changeInFlight(); msg != "" {
		return fmt.Sprintf("%s; a disk is not changed until that is confirmed or rolled back", msg)
	}
	return ""
}
