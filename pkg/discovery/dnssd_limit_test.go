package discovery

import (
	"net"
	"testing"
	"time"

	"github.com/miekg/dns"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func limitedServer(now *time.Time) *Server {
	s := NewServer("fleet.home.arpa", func() []Instance { return nil }, 60)
	s.now = func() time.Time { return *now }
	return s
}

func TestUDPQueriesAreRateLimitedPerSource(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	s := limitedServer(&now)
	a := &net.UDPAddr{IP: net.ParseIP("192.168.4.50"), Port: 5353}
	b := &net.UDPAddr{IP: net.ParseIP("192.168.4.51"), Port: 5353}

	answered := 0
	for i := 0; i < 200; i++ {
		if s.check(a) == answer {
			answered++
		}
	}
	assert.Equal(t, udpQueryBurst, answered, "a flood from one source gets only the burst")
	assert.Equal(t, answer, s.check(b), "another source is not affected")
	assert.NotEqual(t, answer, s.check(&net.UDPAddr{IP: a.IP, Port: 9999}), "the port is not part of the identity")
	now = now.Add(time.Second)
	assert.Equal(t, answer, s.check(a), "tokens come back with time")
}

// A flooder forging someone's address must not silence that address for good:
// one refused query in a few gets a tiny truncated reply, so a real client goes
// to TCP, which has no limit.
func TestOverLimitSourceGetsAnOccasionalSlip(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	s := limitedServer(&now)
	a := &net.UDPAddr{IP: net.ParseIP("192.168.4.50"), Port: 5353}
	for i := 0; i < udpQueryBurst; i++ {
		require.Equal(t, answer, s.check(a))
	}
	slips, drops := 0, 0
	for i := 0; i < 100; i++ {
		switch s.check(a) {
		case slip:
			slips++
		case drop:
			drops++
		default:
			t.Fatal("answered over the limit")
		}
	}
	assert.Equal(t, 100/slipEvery, slips)
	assert.Equal(t, 100-100/slipEvery, drops)
}

type recordingWriter struct {
	dns.ResponseWriter
	addr net.Addr
	got  []*dns.Msg
}

func (w *recordingWriter) RemoteAddr() net.Addr { return w.addr }
func (w *recordingWriter) WriteMsg(m *dns.Msg) error {
	w.got = append(w.got, m)
	return nil
}

func TestSlipIsATruncatedEmptyReplyAndTCPIsNeverLimited(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	s := limitedServer(&now)
	q := new(dns.Msg)
	q.SetQuestion("_services._dns-sd._udp.fleet.home.arpa.", dns.TypePTR)

	udp := &recordingWriter{addr: &net.UDPAddr{IP: net.ParseIP("192.168.4.50"), Port: 1}}
	for i := 0; i < udpQueryBurst+100; i++ {
		s.handle(udp, q)
	}
	var truncated *dns.Msg
	for _, m := range udp.got[udpQueryBurst:] {
		truncated = m
		break
	}
	require.NotNil(t, truncated, "an over-limit query is sometimes answered")
	assert.True(t, truncated.Truncated, "with the truncated bit, so the client retries over TCP")
	assert.Empty(t, truncated.Answer)
	assert.Equal(t, 100/slipEvery, len(udp.got)-udpQueryBurst, "one in %d, the rest get nothing", slipEvery)

	tcp := &recordingWriter{addr: &net.TCPAddr{IP: net.ParseIP("192.168.4.50"), Port: 1}}
	for i := 0; i < 500; i++ {
		s.handle(tcp, q)
	}
	assert.Len(t, tcp.got, 500, "TCP is not limited")
}

// With the table full, a new source does not reset anyone: sources already
// tracked keep their own limit, and the ones that do not fit share one.
func TestFullSourceTableResetsNothing(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	s := limitedServer(&now)
	known := &net.UDPAddr{IP: net.ParseIP("10.9.9.9"), Port: 1}
	for i := 0; i < udpQueryBurst; i++ {
		require.Equal(t, answer, s.check(known))
	}
	require.NotEqual(t, answer, s.check(known), "the known source is out of budget")

	for i := 0; len(s.sources) < maxTrackedSources; i++ {
		s.check(&net.UDPAddr{IP: net.IPv4(10, byte(i>>16), byte(i>>8), byte(i)), Port: 1})
	}
	require.Len(t, s.sources, maxTrackedSources)

	// Many more new sources: none of them can lift the known source's limit,
	// the table does not grow, and together they share one budget.
	answered := 0
	for i := 0; i < 5000; i++ {
		if s.check(&net.UDPAddr{IP: net.IPv4(172, 16, byte(i>>8), byte(i)), Port: 1}) == answer {
			answered++
		}
	}
	assert.Len(t, s.sources, maxTrackedSources, "the table stays bounded")
	assert.LessOrEqual(t, answered, sharedQueryBurst, "sources that do not fit share one limiter")
	assert.NotEqual(t, answer, s.check(known), "the known source did not get a fresh budget")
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
