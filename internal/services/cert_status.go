package services

import (
	"sync"
	"time"
)

// CertStatus is what the API shows about this node's fleet certificate, so a
// failing renewal is seen long before the certificate lapses (a node whose
// certificate has lapsed cannot reach the fleet to renew it).
type CertStatus struct {
	mu        sync.Mutex
	expires   time.Time
	lastError string
	checked   time.Time
}

// CertStatusView is the JSON the API returns.
type CertStatusView struct {
	Expires   time.Time `json:"expires"`
	DaysLeft  int       `json:"days_left"`
	Checked   time.Time `json:"checked"`
	LastError string    `json:"last_error,omitempty"`
}

// Record notes the certificate's expiry and the outcome of the latest check.
func (c *CertStatus) Record(expires time.Time, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !expires.IsZero() {
		c.expires = expires
	}
	c.checked = time.Now().UTC()
	c.lastError = ""
	if err != nil {
		c.lastError = err.Error()
	}
}

// View returns the current status.
func (c *CertStatus) View() CertStatusView {
	c.mu.Lock()
	defer c.mu.Unlock()
	days := 0
	if !c.expires.IsZero() {
		days = int(time.Until(c.expires).Hours() / 24)
	}
	return CertStatusView{Expires: c.expires, DaysLeft: days, Checked: c.checked, LastError: c.lastError}
}
