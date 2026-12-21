package controller

import (
	"context"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"github.com/dsyorkd/pi-controller/internal/config"
	"github.com/dsyorkd/pi-controller/internal/fleet"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/pkg/discovery"
)

// startDNSSD runs the DNS-SD pieces that are switched on and returns a stop
// function. Failures are returned so the caller can warn: DNS-SD is optional
// and must never keep the node from starting.
func startDNSSD(cfg *config.Config, fl *fleet.Fleet, version string, log logger.Interface) (func(), error) {
	d := cfg.Discovery.DNSSD
	if d.Domain == "" || (!d.Serve.Enabled && d.Publish.Server == "") {
		return noop, nil
	}
	scheme := "http"
	if cfg.API.IsTLSEnabled() {
		scheme = "https"
	}
	self, err := discovery.LocalInstance(d.Instance, cfg.API.Port, scheme, version, nil)
	if err != nil {
		return nil, err
	}
	ttl := uint32(d.TTL)
	var stops []func()
	stop := func() {
		for i := len(stops) - 1; i >= 0; i-- {
			stops[i]()
		}
	}

	if d.Serve.Enabled {
		listen := d.Serve.Listen
		if listen == "" {
			listen = ":53"
		}
		srv := discovery.NewServer(d.Domain, func() []discovery.Instance { return fleetInstances(self, fl) }, ttl)
		if err := srv.Start(listen); err != nil {
			return nil, err
		}
		stops = append(stops, func() { _ = srv.Close() })
		log.WithField("domain", d.Domain).WithField("listen", listen).Info("Answering DNS-SD for the fleet domain")
	}

	if d.Publish.Server != "" {
		p, err := publisherFrom(d)
		if err != nil {
			stop()
			return nil, err
		}
		interval := 5 * time.Minute
		if v, err := time.ParseDuration(d.Publish.Interval); err == nil && v > 0 {
			interval = v
		}
		quit, done := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(done)
			publishLoop(quit, p, self, interval, log)
		}()
		stops = append(stops, func() {
			close(quit)
			<-done
			wctx, wcancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer wcancel()
			if err := p.Withdraw(wctx, self); err != nil {
				log.WithError(err).Warn("Could not remove this node's DNS-SD records")
			}
		})
	}
	return stop, nil
}

// noop is the stop function for when there is nothing to stop.
func noop() {
	// nothing was started, so there is nothing to stop
}

func publisherFrom(d config.DNSSDConfig) (*discovery.Publisher, error) {
	server := d.Publish.Server
	if _, _, err := net.SplitHostPort(server); err != nil {
		server = net.JoinHostPort(server, "53")
	}
	p := &discovery.Publisher{Server: server, Domain: d.Domain, TTL: uint32(d.TTL), TSIGKey: d.Publish.TSIGKey, TSIGAlgorithm: d.Publish.TSIGAlgorithm}
	if p.TSIGKey != "" {
		if d.Publish.TSIGSecretFile == "" {
			return nil, fmt.Errorf("dns_sd.publish.tsig_key is set but tsig_secret_file is not")
		}
		b, err := os.ReadFile(d.Publish.TSIGSecretFile)
		if err != nil {
			return nil, fmt.Errorf("read TSIG secret: %w", err)
		}
		p.TSIGSecret = strings.TrimSpace(string(b))
	}
	return p, nil
}

// publishLoop writes this node's records now and again every interval, so a
// restarted DNS server or a changed address is put right.
func publishLoop(quit <-chan struct{}, p *discovery.Publisher, self discovery.Instance, every time.Duration, log logger.Interface) {
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err := p.Publish(ctx, self)
		cancel()
		if err != nil {
			log.WithError(err).Warn("Could not publish this node to DNS")
		}
		select {
		case <-quit:
			return
		case <-time.After(every):
		}
	}
}

// fleetInstances is this node plus every online node gossip says serves the
// API. Remote nodes are assumed to use the same scheme as this one.
func fleetInstances(self discovery.Instance, fl *fleet.Fleet) []discovery.Instance {
	out := []discovery.Instance{self}
	if fl == nil {
		return out
	}
	for _, m := range fl.Members() {
		ip := net.ParseIP(m.Address)
		if m.Self || !m.Online || !m.Serves || m.APIPort == 0 || ip == nil || m.Name == self.Host {
			continue
		}
		name, _, _ := strings.Cut(m.Name, ".")
		out = append(out, discovery.Instance{Name: name, Host: name, IPs: []net.IP{ip}, Port: m.APIPort, Scheme: self.Scheme, Version: m.Version})
	}
	return out
}
