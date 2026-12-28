package handlers

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/dsyorkd/pi-controller/internal/bootcfg"
	"github.com/dsyorkd/pi-controller/internal/enroll"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/services"
)

// InstallOptions says how new nodes reach this control plane.
type InstallOptions struct {
	// PublicURL is the configured address; empty means use the request's.
	PublicURL string
	// TLSCertFile is the certificate this server presents; empty when it
	// does not serve TLS itself.
	TLSCertFile string
	// ServedPin, when set, returns the pin of the CA certificate the server is
	// serving instead of the configured one, or "" when it serves the configured one.
	ServedPin func() string
}

// JoinHandler issues join tokens and enrolls nodes.
type JoinHandler struct {
	service *services.JoinService
	install InstallOptions
	logger  logger.Interface
}

// NewJoinHandler creates a join handler.
func NewJoinHandler(service *services.JoinService, install InstallOptions, logger logger.Interface) *JoinHandler {
	return &JoinHandler{service: service, install: install, logger: logger.WithField("handler", "join")}
}

// CreateJoinTokenRequest is the body for POST /join-tokens.
type CreateJoinTokenRequest struct {
	Description string `json:"description"`
	// TTL is a Go duration such as "30m". Defaults to 1h, at most 24h.
	TTL string `json:"ttl"`
	// Insecure asks for an install command even though the control plane is
	// reached over plain http.
	Insecure bool `json:"insecure"`
	// NodeName names the node in boot_files (optional; default is its hostname).
	NodeName string `json:"node_name"`
	// AllowReplace lets the node that uses this token take over the record of a
	// registered node with the same MAC address (a re-flashed Pi).
	AllowReplace bool `json:"allow_replace"`
}

// CreateToken issues a single-use join token (admin only).
func (h *JoinHandler) CreateToken(c *gin.Context) {
	var req CreateJoinTokenRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Bad Request", "message": err.Error()})
		return
	}
	var ttl time.Duration
	if req.TTL != "" {
		d, err := time.ParseDuration(req.TTL)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Bad Request", "message": "ttl must be a duration such as 30m"})
			return
		}
		ttl = d
	}

	plain, jt, err := h.service.CreateTokenFor(req.Description, ttl, req.AllowReplace)
	if err != nil {
		respondServiceError(c, h.logger, err, "Join token", "Failed to create join token")
		return
	}
	resp := gin.H{
		"id":         jt.ID,
		"token":      plain,
		"expires_at": jt.ExpiresAt,
	}
	// The token is already issued, so a command that cannot be built is
	// reported next to it rather than failing the request.
	command, warning, err := h.installCommand(c.Request, plain, req.Insecure)
	if err != nil {
		h.logger.WithError(err).Warn("Could not build the install command")
		resp["install_warning"] = err.Error()
	} else {
		resp["install_command"] = command
		resp["boot_files"] = h.bootFiles(c.Request, plain, req.NodeName, req.Insecure)
		if warning != "" {
			resp["install_warning"] = warning
		}
	}
	c.JSON(http.StatusCreated, resp)
}

// target works out the address and key pin a new node should use.
func (h *JoinHandler) target(r *http.Request, insecure bool) (server, pin, warning string, err error) {
	raw := h.install.PublicURL
	derived := raw == ""
	if derived {
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		raw = scheme + "://" + r.Host
	}
	server, err = enroll.ServerURL(raw)
	if err != nil {
		return "", "", "", err
	}
	// Over plain http the token and the binary that runs as root can be read or
	// replaced on the way, so the admin has to ask for that.
	if strings.HasPrefix(server, "http://") && !insecure {
		return "", "", "", errors.New(`no install command: the control plane is not using TLS; enable TLS, or send "insecure": true on a network you trust`)
	}
	if h.install.TLSCertFile != "" && strings.HasPrefix(server, "https://") {
		// Pin the key the server really presents, not the configured file's.
		if h.install.ServedPin != nil {
			pin = h.install.ServedPin()
		}
		if pin == "" {
			if pin, err = enroll.PinFromFile(h.install.TLSCertFile); err != nil {
				return "", "", "", err
			}
		}
	}
	switch {
	case enroll.IsLoopback(server):
		warning = "this command points at localhost and only works on the control plane itself; set api.public_url"
	case strings.HasPrefix(server, "http://"):
		warning = "the control plane is not using TLS, so the join token, agent token and binary are sent unprotected"
	case derived:
		warning = "no public address is set, so this command uses the address you opened this page with; set api.public_url"
	}
	return server, pin, warning, nil
}

func (h *JoinHandler) installCommand(r *http.Request, token string, insecure bool) (command, warning string, err error) {
	server, pin, warning, err := h.target(r, insecure)
	if err != nil {
		return "", "", err
	}
	return enroll.InstallCommand(server, pin, token), warning, nil
}

// bootFiles returns the files for a Raspberry Pi OS boot partition, keyed by
// file name. Nil when the target cannot be worked out; the install command
// reports why.
func (h *JoinHandler) bootFiles(r *http.Request, token, name string, insecure bool) map[string]string {
	server, pin, _, err := h.target(r, insecure)
	if err != nil {
		return nil
	}
	conf, err := (&bootcfg.Config{Server: server, Token: token, Pin: pin, Name: name, Insecure: insecure}).ConfFile()
	if err != nil {
		return nil
	}
	return map[string]string{bootcfg.ConfName: conf, bootcfg.RunnerName: string(bootcfg.Runner)}
}

// JoinRequest is the body for POST /join.
type JoinRequest struct {
	JoinToken     string `json:"join_token" binding:"required"`
	Name          string `json:"name" binding:"required"`
	IPAddress     string `json:"ip_address"`
	MACAddress    string `json:"mac_address" binding:"required"`
	Architecture  string `json:"architecture"`
	Model         string `json:"model"`
	SerialNumber  string `json:"serial_number"`
	CPUCores      int    `json:"cpu_cores"`
	Memory        int64  `json:"memory"`
	OSVersion     string `json:"os_version"`
	KernelVersion string `json:"kernel_version"`
	// AgentCertFingerprint is the SHA-256 of the agent's TLS certificate (optional).
	AgentCertFingerprint string `json:"agent_cert_fingerprint"`
}

// Join enrolls a node. It is public: the join token is the credential.
func (h *JoinHandler) Join(c *gin.Context) {
	var req JoinRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Bad Request", "message": err.Error()})
		return
	}
	if req.IPAddress == "" {
		req.IPAddress = c.ClientIP()
	}

	res, err := h.service.Join(services.JoinRequest{
		Token: req.JoinToken, Name: req.Name, IPAddress: req.IPAddress, MACAddress: req.MACAddress,
		Architecture: req.Architecture, Model: req.Model, SerialNumber: req.SerialNumber,
		CPUCores: req.CPUCores, Memory: req.Memory, OSVersion: req.OSVersion, KernelVersion: req.KernelVersion,
		AgentCertFingerprint: req.AgentCertFingerprint,
	})
	if err != nil {
		respondServiceError(c, h.logger, err, "Node", "Failed to join node")
		return
	}
	resp := gin.H{"node": res.Node, "agent_token": res.AgentToken}
	if res.PinCleared {
		resp["pin_cleared"] = true
	}
	c.JSON(http.StatusCreated, resp)
}
