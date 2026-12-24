package agentcmd

import (
	"net"
	"os"

	"github.com/dsyorkd/pi-controller/internal/config"
	"github.com/dsyorkd/pi-controller/internal/fleet"
	"github.com/dsyorkd/pi-controller/internal/logger"
)

// startAgentGossip makes a node that only runs the agent show up in the fleet's
// membership list, so the nodes that serve the UI see it is online. It gossips
// as a node that does not serve (it never appears as a controller anywhere) and
// is found through the fleet's seeds and the control plane the agent reports to.
// It returns a function that leaves the fleet, and does nothing when the fleet
// is not enabled.
func startAgentGossip(cfg *config.Config, log logger.Interface) (func(), error) {
	if !cfg.Fleet.Enabled {
		return func() {}, nil
	}
	name, err := os.Hostname()
	if err != nil {
		return nil, err
	}
	var seeds []string
	if host := hostOnly(cfg.GRPCClient.ServerAddress); host != "" && host != "localhost" {
		seeds = append(seeds, host)
	}
	f, err := fleet.StartFromConfig(cfg, name, fleet.Meta{Serves: false, Version: version}, seeds, log)
	if err != nil || f == nil {
		return func() {}, err
	}
	return func() {
		if err := f.Leave(); err != nil {
			log.WithError(err).Warn("Could not leave the fleet cleanly")
		}
	}, nil
}

// hostOnly returns the host of an address that may or may not carry a port.
func hostOnly(addr string) string {
	if h, _, err := net.SplitHostPort(addr); err == nil {
		return h
	}
	return addr
}
