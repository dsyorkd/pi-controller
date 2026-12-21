package handlers

import (
	"errors"
	"net"
	"net/http"
	"sort"

	"github.com/gin-gonic/gin"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/services"
	"github.com/dsyorkd/pi-controller/pkg/discovery"
)

// maxRouterForwards caps how many nodes are offered to a router as DNS
// forwarders. A few are enough for redundancy, and routers have small tables.
const maxRouterForwards = 3

// DNSSDHandler sets up DNS-SD for the fleet domain and, where it can, the
// router's forwarding for it.
type DNSSDHandler struct {
	settings *services.DNSSDService
	unifi    *services.UnifiService
	members  FleetMembers
	logger   logger.Interface
}

// NewDNSSDHandler creates the handler. unifi and members may be nil.
func NewDNSSDHandler(settings *services.DNSSDService, unifi *services.UnifiService, members FleetMembers, log logger.Interface) *DNSSDHandler {
	return &DNSSDHandler{settings: settings, unifi: unifi, members: members, logger: log.WithField("handler", "dnssd")}
}

func (h *DNSSDHandler) ready(c *gin.Context) bool {
	if h.settings == nil {
		c.JSON(http.StatusNotImplemented, gin.H{"error": "Not Implemented", "message": "DNS-SD is unavailable"})
		return false
	}
	return true
}

func (h *DNSSDHandler) haveUnifi(c *gin.Context) bool {
	if h.unifi == nil {
		c.JSON(http.StatusNotImplemented, gin.H{"error": "Not Implemented", "message": "UniFi integration is unavailable"})
		return false
	}
	return true
}

// forwarders are the addresses a router should forward the fleet domain to:
// this node plus the other online serving nodes gossip knows, a few at most.
func (h *DNSSDHandler) forwarders() []string {
	var ips []string
	if self, err := discovery.LocalIPs(); err == nil {
		for _, ip := range self {
			ips = append(ips, ip.String())
		}
	}
	if len(ips) > 1 {
		ips = ips[:1] // a node with several addresses is still one forwarder
	}
	if h.members != nil {
		var others []string
		for _, m := range h.members.Members() {
			if !m.Self && m.Online && m.Serves && net.ParseIP(m.Address) != nil {
				others = append(others, m.Address)
			}
		}
		sort.Strings(others)
		ips = append(ips, others...)
	}
	if len(ips) > maxRouterForwards {
		ips = ips[:maxRouterForwards]
	}
	return ips
}

type routerState struct {
	Configured   bool                    `json:"configured"`
	AllowChanges bool                    `json:"allow_changes"`
	Forwards     []services.UnifiForward `json:"forwards"`
	Missing      []string                `json:"missing"`
	Error        string                  `json:"error,omitempty"`
}

func (h *DNSSDHandler) unifiState(c *gin.Context, domain string, want []string) routerState {
	st := routerState{Forwards: []services.UnifiForward{}, Missing: []string{}}
	if h.unifi == nil {
		return st
	}
	us, err := h.unifi.Status()
	if err != nil || !us.Configured {
		return st
	}
	st.Configured, st.AllowChanges = true, us.AllowChanges
	if domain == "" {
		return st
	}
	fw, err := h.unifi.DNSForwards(c.Request.Context(), domain)
	if err != nil {
		st.Error = "Could not read DNS forwarding from UniFi: " + err.Error()
		return st
	}
	have := map[string]bool{}
	for _, f := range fw {
		have[f.IP] = true
	}
	st.Forwards = append(st.Forwards, fw...)
	for _, ip := range want {
		if !have[ip] {
			st.Missing = append(st.Missing, ip)
		}
	}
	return st
}

// Status returns the settings, what this node is doing, the forwarders to give a
// router, and the state of the UniFi forwarding when UniFi is connected.
func (h *DNSSDHandler) Status(c *gin.Context) {
	if !h.ready(c) {
		return
	}
	st, err := h.settings.Get()
	if err != nil {
		respondServiceError(c, h.logger, err, "DNS-SD settings", "Failed to read DNS-SD settings")
		return
	}
	want := h.forwarders()
	c.JSON(http.StatusOK, gin.H{
		"domain":     st.Domain,
		"serve":      st.Serve,
		"runtime":    h.settings.Runtime(),
		"forwarders": want,
		"unifi":      h.unifiState(c, st.Domain, want),
	})
}

// Save sets the fleet domain and whether serving nodes answer for it.
func (h *DNSSDHandler) Save(c *gin.Context) {
	if !h.ready(c) {
		return
	}
	var in services.DNSSDSettings
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Bad Request", "message": "Send {\"domain\": \"fleet.home.arpa\", \"serve\": true}"})
		return
	}
	out, err := h.settings.Set(in)
	if err != nil {
		respondServiceError(c, h.logger, err, "DNS-SD settings", "Failed to save DNS-SD settings")
		return
	}
	c.JSON(http.StatusOK, out)
}

func (h *DNSSDHandler) routerError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, services.ErrUnifiChangesOff):
		c.JSON(http.StatusConflict, gin.H{"error": "Conflict", "message": "UniFi changes are turned off. Turn on \"Allow Pi Controller to change UniFi\" first, or add the forwarding rule by hand."})
	case errors.Is(err, services.ErrUnifiRejected):
		c.JSON(http.StatusBadGateway, gin.H{"error": "Bad Gateway", "message": "UniFi rejected the API key, or the key can't make changes."})
	case errors.Is(err, services.ErrUnifiUnreachable):
		c.JSON(http.StatusBadGateway, gin.H{"error": "Bad Gateway", "message": "Could not reach the UniFi console: " + err.Error()})
	default:
		respondServiceError(c, h.logger, err, "UniFi", "UniFi request failed")
	}
}

// ApplyUnifi makes UniFi forward the fleet domain to the serving nodes.
func (h *DNSSDHandler) ApplyUnifi(c *gin.Context) {
	if !h.ready(c) || !h.haveUnifi(c) {
		return
	}
	st, err := h.settings.Get()
	if err != nil || st.Domain == "" {
		c.JSON(http.StatusConflict, gin.H{"error": "Conflict", "message": "Set the fleet domain first."})
		return
	}
	added, err := h.unifi.EnsureDNSForwards(c.Request.Context(), st.Domain, h.forwarders())
	if err != nil {
		h.routerError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"added": added})
}

// RemoveUnifi removes the fleet domain's forwarding from UniFi.
func (h *DNSSDHandler) RemoveUnifi(c *gin.Context) {
	if !h.ready(c) || !h.haveUnifi(c) {
		return
	}
	st, err := h.settings.Get()
	if err != nil || st.Domain == "" {
		c.Status(http.StatusNoContent)
		return
	}
	if _, err := h.unifi.RemoveDNSForwards(c.Request.Context(), st.Domain); err != nil {
		h.routerError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}
