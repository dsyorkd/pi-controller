package controller

import (
	"net"
	"path/filepath"
	"testing"

	"github.com/miekg/dns"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/config"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/services"
	"github.com/dsyorkd/pi-controller/internal/storage"
	"github.com/dsyorkd/pi-controller/pkg/discovery"
)

func ptrCount(t *testing.T, addr, domain string) int {
	t.Helper()
	m := new(dns.Msg)
	m.SetQuestion("_pi-controller._tcp."+dns.Fqdn(domain), dns.TypePTR)
	r, _, err := new(dns.Client).Exchange(m, addr)
	require.NoError(t, err)
	if r.Rcode != dns.RcodeSuccess {
		return -1
	}
	return len(r.Answer)
}

func TestReconcilerFollowsSettings(t *testing.T) {
	scfg := storage.DefaultConfig()
	scfg.Path = filepath.Join(t.TempDir(), "t.db")
	db, err := storage.New(scfg, logger.Default())
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	svc := services.NewDNSSDService(db)

	cfg := &config.Config{}
	cfg.Discovery.DNSSD.Serve.Listen = "127.0.0.1:0"
	self := discovery.Instance{Name: "pi-03", Host: "pi-03", IPs: []net.IP{net.ParseIP("192.168.4.12")}, Port: 8080, Scheme: "https"}
	r := &dnssdReconciler{cfg: cfg, svc: svc, self: self, log: logger.Default()}
	t.Cleanup(r.halt)

	r.reconcile()
	assert.False(t, svc.Runtime().Running, "nothing is served until a domain is set")

	_, err = svc.Set(services.DNSSDSettings{Domain: "fleet.home.arpa", Serve: true})
	require.NoError(t, err)
	r.reconcile()
	rt := svc.Runtime()
	require.True(t, rt.Running, rt.Error)
	assert.Equal(t, 1, ptrCount(t, rt.Listening[0], "fleet.home.arpa"))
	assert.Equal(t, -1, ptrCount(t, rt.Listening[0], "other.example"), "other domains are refused")

	_, err = svc.Set(services.DNSSDSettings{Domain: "fleet.home.arpa", Serve: false})
	require.NoError(t, err)
	r.reconcile()
	assert.False(t, svc.Runtime().Running, "turning serving off stops the server")
}
