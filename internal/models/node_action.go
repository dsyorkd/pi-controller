package models

import "time"

// Results of a node action.
const (
	NodeActionStarted = "started"
	NodeActionOK      = "ok"
	NodeActionFailed  = "failed"
	// NodeActionInterrupted: the controller stopped while the action was in flight.
	NodeActionInterrupted = "interrupted"
	// NodeActionUnknown: no answer came in time; the action may have run.
	NodeActionUnknown = "unknown"
	// NodeActionRefused: a read that the node did not allow (a hidden or unreadable file); nothing was shown.
	NodeActionRefused = "refused"
)

// NodeAction is the audit record of one change an admin made to a node's
// operating system (a service restarted, a package installed...). It is
// written before the action runs and updated with the outcome, so an attempt
// that never finished is still on record. It lives on the node that served
// the request and is not replicated.
type NodeAction struct {
	ID        uint      `json:"id" gorm:"primarykey"`
	CreatedAt time.Time `json:"created_at"`
	Actor     string    `json:"actor"`
	NodeID    uint      `json:"node_id" gorm:"index;not null"`
	NodeName  string    `json:"node_name"`
	Area      string    `json:"area"`   // services, packages, time, network, ...
	Action    string    `json:"action"` // restart, install, ...
	Target    string    `json:"target"` // the unit, package or interface it was applied to
	Result    string    `json:"result" gorm:"not null;default:started"`
	Detail    string    `json:"detail,omitempty"`
}
