package controller

import (
	"net"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/miekg/dns"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/config"
	"github.com/dsyorkd/pi-controller/internal/fleet"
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

// heldPort is a UDP and TCP port that nothing else can use until it is released.
type heldPort struct {
	addr string
	pc   net.PacketConn
	ln   net.Listener
}

func (h *heldPort) release() {
	_ = h.pc.Close()
	_ = h.ln.Close()
}

// holdPort holds the same port number on UDP and TCP. The DNS server needs
// both, so holding only one would leave the other to whatever else in the
// test run happens to pick that number.
func holdPort(t *testing.T) *heldPort {
	t.Helper()
	for i := 0; i < 20; i++ {
		pc, err := net.ListenPacket("udp", "127.0.0.1:0")
		require.NoError(t, err)
		ln, err := net.Listen("tcp", pc.LocalAddr().String())
		if err != nil {
			_ = pc.Close()
			continue
		}
		h := &heldPort{addr: pc.LocalAddr().String(), pc: pc, ln: ln}
		t.Cleanup(h.release)
		return h
	}
	t.Fatal("no port free on both UDP and TCP")
	return nil
}

// A start that fails is tried again after a while, not only when settings change.
func TestReconcilerRetriesAFailedStart(t *testing.T) {
	scfg := storage.DefaultConfig()
	scfg.Path = filepath.Join(t.TempDir(), "t.db")
	db, err := storage.New(scfg, logger.Default())
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	svc := services.NewDNSSDService(db)

	taken := holdPort(t) // the port is busy for now
	cfg := &config.Config{}
	cfg.Discovery.DNSSD.Serve.Listen = taken.addr
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	self := discovery.Instance{Name: "pi-03", Host: "pi-03", IPs: []net.IP{net.ParseIP("192.168.4.12")}, Port: 8080, Scheme: "https"}
	r := &dnssdReconciler{cfg: cfg, svc: svc, self: self, log: logger.Default(), now: func() time.Time { return now }}
	t.Cleanup(r.halt)
	_, err = svc.Set(services.DNSSDSettings{Domain: "fleet.home.arpa", Serve: true})
	require.NoError(t, err)

	r.reconcile()
	require.False(t, svc.Runtime().Running)
	assert.NotEmpty(t, svc.Runtime().Error, "the failure is reported")

	taken.release() // the port frees up
	now = now.Add(10 * time.Second)
	r.reconcile()
	assert.False(t, svc.Runtime().Running, "not tried on every poll")

	now = now.Add(dnssdRetryEvery)
	r.reconcile()
	assert.True(t, svc.Runtime().Running, "tried again after the wait, with no settings change")
}

// Gossip with no secret lets anyone on the network add themselves to the member
// list, so such members are never published to DNS as controllers.
func TestUnauthenticatedGossipIsNotPublished(t *testing.T) {
	self := discovery.Instance{Name: "pi-03", Host: "pi-03", IPs: []net.IP{net.ParseIP("10.0.0.3")}, Port: 8080, Scheme: "https"}
	start := func(name string, port int, key []byte) *fleet.Fleet {
		f, err := fleet.Start(fleet.Config{Name: name, BindAddr: "127.0.0.1", Port: port, SecretKey: key, Meta: fleet.Meta{Serves: true, APIPort: 8080, Version: "t"}})
		require.NoError(t, err)
		t.Cleanup(func() { _ = f.Leave() })
		return f
	}
	for name, key := range map[string][]byte{"open": nil, "secret": []byte("0123456789abcdef")} {
		t.Run(name, func(t *testing.T) {
			base := 17960
			if key != nil {
				base = 17970
			}
			a := start("pi-03", base, key)
			b := start("pi-04", base+1, key)
			_, err := b.Join([]string{net.JoinHostPort("127.0.0.1", strconv.Itoa(base))})
			require.NoError(t, err)
			require.Eventually(t, func() bool { return len(a.Members()) == 2 }, 5*time.Second, 50*time.Millisecond)

			got := fleetInstances(self, a)
			if key == nil {
				assert.False(t, a.Authenticated())
				assert.Len(t, got, 1, "an unauthenticated member list publishes only this node")
			} else {
				assert.True(t, a.Authenticated())
				assert.Len(t, got, 2)
			}
		})
	}
}
