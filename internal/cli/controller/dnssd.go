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
	"github.com/dsyorkd/pi-controller/internal/services"
	"github.com/dsyorkd/pi-controller/pkg/discovery"
)

// dnssdPollEvery is how often the node re-reads the shared DNS-SD settings.
const dnssdPollEvery = 10 * time.Second

// startDNSSD runs the DNS-SD pieces that are switched on and returns a stop
// function. Failures are returned so the caller can warn: DNS-SD is optional
// and must never keep the node from starting.
//
// Serving follows the fleet-wide settings (changed from the UI, no restart) as
// well as the config file; publishing to an existing DNS server is config only.
func startDNSSD(cfg *config.Config, fl *fleet.Fleet, svc *services.DNSSDService, version string, log logger.Interface) (func(), error) {
	d := cfg.Discovery.DNSSD
	scheme := "http"
	if cfg.API.IsTLSEnabled() {
		scheme = "https"
	}
	self, err := discovery.LocalInstance(d.Instance, cfg.API.Port, scheme, version, nil)
	if err != nil {
		return nil, err
	}
	var stops []func()
	stop := func() {
		for i := len(stops) - 1; i >= 0; i-- {
			stops[i]()
		}
	}

	rec := &dnssdReconciler{cfg: cfg, fl: fl, svc: svc, self: self, log: log, quit: make(chan struct{}), done: make(chan struct{})}
	rec.reconcile()
	go rec.run()
	stops = append(stops, rec.stop)

	if d.Domain != "" && d.Publish.Server != "" {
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

// dnssdReconciler keeps this node's DNS answers in line with the settings.
type dnssdReconciler struct {
	cfg  *config.Config
	fl   *fleet.Fleet
	svc  *services.DNSSDService
	self discovery.Instance
	log  logger.Interface
	quit chan struct{}
	done chan struct{}

	srv     *discovery.Server
	current string // what srv was started for, to spot changes

	// A start that failed (a port taken for a moment, an address not up yet) is
	// tried again after dnssdRetryEvery without waiting for a settings change.
	failedKey string
	retryAt   time.Time
	now       func() time.Time // time.Now unless a test sets it
}

// dnssdRetryEvery is how long to wait before starting again after a failed start.
const dnssdRetryEvery = time.Minute

func (r *dnssdReconciler) clock() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

func (r *dnssdReconciler) run() {
	defer close(r.done)
	t := time.NewTicker(dnssdPollEvery)
	defer t.Stop()
	for {
		select {
		case <-r.quit:
			return
		case <-t.C:
			r.reconcile()
		}
	}
}

func (r *dnssdReconciler) stop() {
	close(r.quit)
	<-r.done
	r.halt()
}

func (r *dnssdReconciler) halt() {
	if r.srv != nil {
		_ = r.srv.Close()
		r.srv, r.current = nil, ""
	}
}

// want is the domain and listen addresses this node should answer on, or an
// empty domain when it should not serve.
func (r *dnssdReconciler) want() (string, []string) {
	cd := r.cfg.Discovery.DNSSD
	domain, serve := cd.Domain, cd.Serve.Enabled
	if st, err := r.svc.Get(); err == nil && st.Domain != "" {
		domain, serve = st.Domain, serve || st.Serve
	}
	if domain == "" || !serve {
		return "", nil
	}
	if cd.Serve.Listen != "" {
		return domain, []string{cd.Serve.Listen}
	}
	var addrs []string
	if ips, err := discovery.LocalIPs(); err == nil {
		for _, ip := range ips {
			addrs = append(addrs, net.JoinHostPort(ip.String(), "53"))
		}
	}
	return domain, addrs
}

func (r *dnssdReconciler) reconcile() {
	domain, addrs := r.want()
	key := domain + "|" + strings.Join(addrs, ",")
	if domain == "" {
		key = ""
	}
	if key == r.current {
		return
	}
	if key == r.failedKey && r.clock().Before(r.retryAt) {
		return // it failed a moment ago; not every poll
	}
	r.halt()
	if key == "" {
		r.svc.SetRuntime(services.DNSSDRuntime{})
		r.current = ""
		return
	}
	srv := discovery.NewServer(domain, func() []discovery.Instance { return fleetInstances(r.self, r.fl) }, uint32(r.cfg.Discovery.DNSSD.TTL))
	if err := srv.Start(addrs...); err != nil {
		r.log.WithError(err).Warn("Could not answer DNS-SD for the fleet domain")
		r.svc.SetRuntime(services.DNSSDRuntime{Error: err.Error()})
		r.current = ""
		r.failedKey, r.retryAt = key, r.clock().Add(dnssdRetryEvery)
		return
	}
	r.srv, r.current, r.failedKey = srv, key, ""
	r.svc.SetRuntime(services.DNSSDRuntime{Running: true, Listening: srv.Addrs()})
	r.log.WithField("domain", domain).WithField("listen", strings.Join(srv.Addrs(), ",")).Info("Answering DNS-SD for the fleet domain")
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
	// Anyone on the network can add themselves to gossip that has no secret, so
	// their addresses are never published as controllers.
	if !fl.Authenticated() {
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
