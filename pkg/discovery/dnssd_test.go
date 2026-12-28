package discovery

import (
	"context"
	"net"
	"strings"
	"sync"
	"testing"

	"github.com/miekg/dns"
)

const testSecret = "c2VjcmV0LXNlY3JldC1zZWNyZXQtMzItYnl0ZXM="

// fakeZone is a tiny DNS server: it answers queries from a record set and
// applies RFC 2136 updates, checking the TSIG signature. It is enough to run
// publish and browse against each other over real DNS messages.
type fakeZone struct {
	mu   sync.Mutex
	rrs  []dns.RR
	addr string
}

func startFakeZone(t *testing.T) *fakeZone {
	t.Helper()
	z := &fakeZone{}
	mux := dns.NewServeMux()
	mux.HandleFunc(".", z.serve)
	pc, ln := listenSamePort(t)
	z.addr = pc.LocalAddr().String()
	secrets := map[string]string{"pi-key.": testSecret}
	accept := func(dns.Header) dns.MsgAcceptAction { return dns.MsgAccept }
	udp := &dns.Server{PacketConn: pc, Handler: mux, TsigSecret: secrets, MsgAcceptFunc: accept}
	tcp := &dns.Server{Listener: ln, Handler: mux, TsigSecret: secrets, MsgAcceptFunc: accept}
	go func() { _ = udp.ActivateAndServe() }()
	go func() { _ = tcp.ActivateAndServe() }()
	t.Cleanup(func() { _ = udp.Shutdown(); _ = tcp.Shutdown() })
	return z
}

// listenSamePort opens a UDP and a TCP socket on one port. The kernel picks a
// free UDP port, but another process may already hold that number for TCP, so
// ports that are taken are skipped and the next one is tried.
func listenSamePort(t *testing.T) (net.PacketConn, net.Listener) {
	t.Helper()
	var lastErr error
	for i := 0; i < 50; i++ {
		pc, err := net.ListenPacket("udp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		ln, err := net.Listen("tcp", pc.LocalAddr().String())
		if err == nil {
			return pc, ln
		}
		lastErr = err
		_ = pc.Close()
	}
	t.Fatalf("no port was free for both UDP and TCP: %v", lastErr)
	return nil, nil
}

func (z *fakeZone) serve(w dns.ResponseWriter, r *dns.Msg) {
	z.mu.Lock()
	defer z.mu.Unlock()
	m := new(dns.Msg)
	m.SetReply(r)
	if r.Opcode == dns.OpcodeUpdate {
		z.serveUpdate(w, r, m)
	} else {
		z.serveQuery(r, m)
	}
	_ = w.WriteMsg(m)
}

func (z *fakeZone) serveUpdate(w dns.ResponseWriter, r, m *dns.Msg) {
	if r.IsTsig() == nil || w.TsigStatus() != nil {
		m.Rcode = dns.RcodeNotAuth
		return
	}
	for _, rr := range r.Ns {
		z.apply(rr)
	}
	m.SetTsig("pi-key.", dns.HmacSHA256, 300, int64(r.IsTsig().TimeSigned))
}

func (z *fakeZone) serveQuery(r, m *dns.Msg) {
	q := r.Question[0]
	for _, rr := range z.rrs {
		if strings.EqualFold(rr.Header().Name, q.Name) && rr.Header().Rrtype == q.Qtype {
			m.Answer = append(m.Answer, rr)
		}
	}
	if q.Qtype != dns.TypeSRV { // like a real server, add the target's address
		return
	}
	for _, a := range m.Answer {
		m.Extra = append(m.Extra, followUp(z.rrs, a.(*dns.SRV).Target)...)
	}
}

func (z *fakeZone) apply(rr dns.RR) {
	h := rr.Header()
	switch h.Class {
	case dns.ClassINET:
		for _, e := range z.rrs {
			if dns.IsDuplicate(e, rr) {
				return
			}
		}
		z.rrs = append(z.rrs, rr)
	case dns.ClassANY: // delete an RRset
		z.drop(func(e dns.RR) bool {
			return strings.EqualFold(e.Header().Name, h.Name) && e.Header().Rrtype == h.Rrtype
		})
	case dns.ClassNONE: // delete one record
		z.drop(func(e dns.RR) bool {
			c := dns.Copy(rr)
			c.Header().Class = dns.ClassINET
			return dns.IsDuplicate(e, c)
		})
	}
}

func (z *fakeZone) drop(match func(dns.RR) bool) {
	kept := z.rrs[:0]
	for _, e := range z.rrs {
		if !match(e) {
			kept = append(kept, e)
		}
	}
	z.rrs = kept
}

func pub(z *fakeZone) *Publisher {
	return &Publisher{Server: z.addr, Domain: "lab.home", TSIGKey: "pi-key", TSIGSecret: testSecret}
}

func inst(name, ip string) Instance {
	return Instance{Name: name, Host: name, IPs: []net.IP{net.ParseIP(ip)}, Port: 8080, Scheme: "https", Version: "1.2.3"}
}

func TestPublishThenBrowse(t *testing.T) {
	z := startFakeZone(t)
	p := pub(z)
	ctx := context.Background()
	for _, in := range []Instance{inst("pi-03", "192.168.4.12"), inst("pi-04", "192.168.4.13")} {
		if err := p.Publish(ctx, in); err != nil {
			t.Fatalf("publish %s: %v", in.Name, err)
		}
	}
	found, err := FindDNS(ctx, "lab.home", z.addr)
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 2 || found[0].URL() != "https://192.168.4.12:8080" || found[1].Name != "pi-04" || found[0].Version != "1.2.3" {
		t.Fatalf("unexpected result: %+v", found)
	}
}

func TestPublishReplacesAndWithdraws(t *testing.T) {
	z := startFakeZone(t)
	p := pub(z)
	ctx := context.Background()
	if err := p.Publish(ctx, inst("pi-03", "192.168.4.12")); err != nil {
		t.Fatal(err)
	}
	if err := p.Publish(ctx, inst("pi-03", "192.168.4.99")); err != nil { // address changed
		t.Fatal(err)
	}
	found, _ := FindDNS(ctx, "lab.home", z.addr)
	if len(found) != 1 || found[0].IP.String() != "192.168.4.99" {
		t.Fatalf("stale address kept: %+v", found)
	}
	if err := p.Withdraw(ctx, inst("pi-03", "192.168.4.99")); err != nil {
		t.Fatal(err)
	}
	if found, _ = FindDNS(ctx, "lab.home", z.addr); len(found) != 0 {
		t.Fatalf("withdrawn node still listed: %+v", found)
	}
}

func TestPublishNeedsValidSignature(t *testing.T) {
	z := startFakeZone(t)
	p := pub(z)
	p.TSIGSecret = "d3Jvbmctd3Jvbmctd3Jvbmctd3Jvbmctd3Jvbmctd3Jvbmc="
	if err := p.Publish(context.Background(), inst("pi-03", "192.168.4.12")); err == nil {
		t.Fatal("update signed with the wrong key was accepted")
	}
}

func TestBrowseRejectsBadRecords(t *testing.T) {
	z := startFakeZone(t)
	in := inst("pi-03", "192.168.4.12")
	in.Scheme = "gopher"
	if err := pub(z).Publish(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	if found, _ := FindDNS(context.Background(), "lab.home", z.addr); len(found) != 0 {
		t.Fatalf("unknown scheme accepted: %+v", found)
	}
}

func TestZoneText(t *testing.T) {
	z := Zone("lab.home", []Instance{inst("pi-03", "192.168.4.12")}, 120)
	for _, want := range []string{
		"_pi-controller._tcp.lab.home.\t120\tIN\tPTR\tpi-03._pi-controller._tcp.lab.home.",
		"SRV\t0 0 8080 pi-03.lab.home.",
		`TXT	"scheme=https" "version=1.2.3"`,
		"pi-03.lab.home.\t120\tIN\tA\t192.168.4.12",
	} {
		if !strings.Contains(z, want) {
			t.Errorf("zone is missing %q:\n%s", want, z)
		}
	}
}

func TestDNSLabel(t *testing.T) {
	if got := dnsLabel("Spencer's Pi.local"); got != "Spencer-s-Pi-local" {
		t.Fatalf("got %q", got)
	}
}

func TestBuiltInServerAnswersBrowse(t *testing.T) {
	nodes := []Instance{inst("pi-03", "192.168.4.12"), inst("k3s-01", "192.168.1.40")}
	var mu sync.Mutex
	srv := NewServer("lab.home", func() []Instance { mu.Lock(); defer mu.Unlock(); return nodes }, 60)
	if err := srv.Start("127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	ctx := context.Background()
	found, err := FindDNS(ctx, "lab.home", srv.Addr())
	if err != nil || len(found) != 2 {
		t.Fatalf("found %+v, err %v", found, err)
	}
	mu.Lock()
	nodes = nodes[:1]
	mu.Unlock() // a node leaves: the next browse reflects it, no publishing step
	if found, _ = FindDNS(ctx, "lab.home", srv.Addr()); len(found) != 1 || found[0].Name != "pi-03" {
		t.Fatalf("after leaving: %+v", found)
	}
	// other domains are refused; unknown names in ours are NXDOMAIN with an SOA.
	c := new(dns.Client)
	for name, want := range map[string]int{"example.com.": dns.RcodeRefused, "nope.lab.home.": dns.RcodeNameError} {
		m := new(dns.Msg)
		m.SetQuestion(name, dns.TypeA)
		r, _, err := c.Exchange(m, srv.Addr())
		if err != nil || r.Rcode != want {
			t.Fatalf("%s: rcode %v err %v, want %s", name, r, err, dns.RcodeToString[want])
		}
	}
}

func TestListenBothUsesOnePortForUDPAndTCP(t *testing.T) {
	// A fixed port whose TCP side is taken is an error, not a retry.
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	if pc, ln, err := listenBoth(taken.Addr().String()); err == nil {
		_ = pc.Close()
		_ = ln.Close()
		t.Fatal("a fixed port with TCP taken should fail")
	}
	// With port 0 the pair is always opened, on one port, however busy the machine is.
	for i := 0; i < 50; i++ {
		pc, ln, err := listenBoth("127.0.0.1:0")
		if err != nil {
			t.Fatalf("try %d: %v", i, err)
		}
		if pc.LocalAddr().String() != ln.Addr().String() {
			t.Fatalf("UDP %s and TCP %s differ", pc.LocalAddr(), ln.Addr())
		}
		_ = pc.Close()
		_ = ln.Close()
	}
}
