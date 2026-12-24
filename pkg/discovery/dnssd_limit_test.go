package discovery

import (
	"net"
	"testing"
	"time"

	"github.com/miekg/dns"
	"github.com/stretchr/testify/assert"
)

func TestUDPQueriesAreRateLimitedPerSource(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	s := NewServer("fleet.home.arpa", func() []Instance { return nil }, 60)
	s.now = func() time.Time { return now }
	a := &net.UDPAddr{IP: net.ParseIP("192.168.4.50"), Port: 5353}
	b := &net.UDPAddr{IP: net.ParseIP("192.168.4.51"), Port: 5353}

	allowed := 0
	for i := 0; i < 200; i++ {
		if s.allow(a) {
			allowed++
		}
	}
	assert.Equal(t, udpQueryBurst, allowed, "a flood from one source gets only the burst")
	assert.True(t, s.allow(b), "another source is not affected")
	assert.False(t, s.allow(&net.UDPAddr{IP: a.IP, Port: 9999}), "the port is not part of the identity")
	now = now.Add(time.Second)
	assert.True(t, s.allow(a), "tokens come back with time")
}

func TestSourceTableStaysBounded(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	s := NewServer("fleet.home.arpa", func() []Instance { return nil }, 60)
	s.now = func() time.Time { return now }
	for i := 0; i < maxTrackedSources*3; i++ {
		s.allow(&net.UDPAddr{IP: net.IPv4(10, byte(i>>16), byte(i>>8), byte(i)), Port: 1})
	}
	assert.LessOrEqual(t, len(s.sources), maxTrackedSources)
}

func TestAnswerSizeIgnoresALargeEDNSRequest(t *testing.T) {
	r := new(dns.Msg)
	r.SetQuestion("x.fleet.home.arpa.", dns.TypePTR)
	r.SetEdns0(65000, false)
	w := udpWriter{}
	assert.Equal(t, maxUDPAnswer, dnsSize(r, w))
	r.SetEdns0(300, false)
	assert.Equal(t, dns.MinMsgSize, dnsSize(r, w), "small asks are held to the classic minimum")
	r2 := new(dns.Msg)
	r2.SetQuestion("x.fleet.home.arpa.", dns.TypePTR)
	assert.Equal(t, dns.MinMsgSize, dnsSize(r2, w))
}

type udpWriter struct{ dns.ResponseWriter }

func (udpWriter) RemoteAddr() net.Addr { return &net.UDPAddr{IP: net.ParseIP("192.168.4.50"), Port: 1} }
