package handlers

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/dsyorkd/pi-controller/internal/ca"
	"github.com/dsyorkd/pi-controller/internal/services"
)

const hoursPerDay = 24

// IssueBody is the body for POST /ca/issue.
type IssueBody struct {
	Label   string   `json:"label"`
	Names   []string `json:"names"`
	IPs     []string `json:"ips"`
	TTLDays int      `json:"ttl_days"`
	// CSR is optional. With one, the key stays with whoever made it and only the certificate comes back.
	CSR string `json:"csr"`
}

// issuedResponse is what the admin sees once. key is empty when a CSR was given.
type issuedResponse struct {
	ID        string    `json:"id"`
	Label     string    `json:"label"`
	Names     []string  `json:"names"`
	IPs       []string  `json:"ips"`
	NotAfter  time.Time `json:"not_after"`
	Cert      string    `json:"cert"`
	FullChain string    `json:"full_chain"`
	Key       string    `json:"key,omitempty"`
}

// Issue makes a certificate for a service outside the fleet (admin). The caller
// approves by asking. The private key, when the controller made it, is in this
// response only: it is not stored and not logged.
func (h *CAHandler) Issue(c *gin.Context) {
	if !h.ready(c) {
		return
	}
	var body IssueBody
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Bad Request", "message": err.Error()})
		return
	}
	if body.TTLDays < 0 || body.TTLDays > int(ca.MaxLeafTTL/(hoursPerDay*time.Hour)) {
		badRequest(c, "ttl_days must be between 1 and 825")
		return
	}
	out, err := h.svc.IssueForService(body.Label, body.Names, body.IPs, time.Duration(body.TTLDays)*hoursPerDay*time.Hour, []byte(body.CSR), decider(c))
	if err != nil {
		respondServiceError(c, h.logger, err, caRequestName, "Failed to issue the certificate")
		return
	}
	issued, _ := h.svc.IssuedCerts(time.Now())
	resp := issuedResponse{ID: out.Request.ID, Label: out.Request.Label, Names: out.Request.Names, IPs: out.Request.IPs,
		Cert: out.CertPEM, FullChain: out.ChainPEM, Key: out.KeyPEM}
	for _, ic := range issued {
		if ic.ID == out.Request.ID {
			resp.NotAfter = ic.NotAfter
		}
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusCreated, resp)
}

// Issued lists the signed certificates with their expiry, soonest first (admin).
func (h *CAHandler) Issued(c *gin.Context) {
	if !h.ready(c) {
		return
	}
	list, err := h.svc.IssuedCerts(time.Now())
	if err != nil {
		respondServiceError(c, h.logger, err, caRequestName, "Failed to list certificates")
		return
	}
	c.JSON(http.StatusOK, gin.H{"certificates": list, "warn_days": services.ExpiryWarningDays})
}
