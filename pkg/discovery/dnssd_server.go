package discovery

import (
	"context"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/miekg/dns"
	"golang.org/x/time/rate"
)

// Server is a small authoritative DNS server for one DNS-SD domain. It answers
// from a list of nodes that the caller keeps current, so a network with no DNS
// server of its own can still let clients find nodes: point the router's
// conditional forwarding for the domain at any node that runs this.
//
// It serves only the fleet domain. Anything else is refused, so it is safe to
// leave on a node that is not anyone's resolver.
type Server struct {
	domain string // fully qualified, lower case
	list   func() []Instance
	ttl    uint32
	serial uint32

	mu      sync.Mutex
	addrs   []string
	servers []*dns.Server

	// Per-source limit on UDP queries, whose source address is easy to forge,
	// so the server cannot be used to flood a victim or to burn the node's CPU.
	limitMu    sync.Mutex
	sources    map[string]*sourceLimit
	shared     *rate.Limiter // for sources that do not fit in the table
	sharedOver uint32
	pruned     time.Time
	now        func() time.Time // time.Now unless a test sets it
}

type sourceLimit struct {
	lim  *rate.Limiter
	seen time.Time
	over uint32 // queries refused so far, to pick the ones that get a slip
}

const (
	udpQueriesPerSecond = 20
	udpQueryBurst       = 40
	maxTrackedSources   = 4096
	// Sources beyond the table share one limiter, so a flood from many forged
	// addresses cannot lift the limit and costs no more than a map lookup.
	sharedQueriesPerSecond = 200
	sharedQueryBurst       = 400
	// One refused query in slipEvery gets a tiny truncated reply (a "slip"), so
	// a real client whose address is being forged by a flooder retries over TCP,
	// which is not limited. The reply is small, so it adds no amplification.
	slipEvery = 5
	// maxUDPAnswer caps the answer size whatever a query's EDNS option asks for
	// (the size commonly used to avoid fragmentation); larger answers are
	// truncated and the client retries over TCP.
	maxUDPAnswer = 1232
)

type verdict int

const (
	answer verdict = iota // within the rate
	slip                  // over it: a tiny truncated reply
	drop                  // over it: no reply
)

// check says what to do with a UDP query from this address.
func (s *Server) check(addr net.Addr) verdict {
	ip := addr.String()
	if h, _, err := net.SplitHostPort(ip); err == nil {
		ip = h
	}
	now := time.Now()
	if s.now != nil {
		now = s.now()
	}
	s.limitMu.Lock()
	defer s.limitMu.Unlock()
	if s.sources == nil {
		s.sources = map[string]*sourceLimit{}
		s.shared = rate.NewLimiter(sharedQueriesPerSecond, sharedQueryBurst)
	}
	// Idle entries are dropped at most once a minute, in one pass, never per query.
	if now.Sub(s.pruned) >= time.Minute {
		s.pruned = now
		for k, v := range s.sources {
			if now.Sub(v.seen) > time.Minute {
				delete(s.sources, k)
			}
		}
	}
	e := s.sources[ip]
	if e == nil {
		if len(s.sources) >= maxTrackedSources {
			// Table full: this source shares one limiter with the others that did
			// not fit. Nothing is reset, and nobody already tracked is affected.
			if s.shared.AllowN(now, 1) {
				return answer
			}
			s.sharedOver++
			return slipOrDrop(s.sharedOver)
		}
		e = &sourceLimit{lim: rate.NewLimiter(udpQueriesPerSecond, udpQueryBurst)}
		s.sources[ip] = e
	}
	e.seen = now
	if e.lim.AllowN(now, 1) {
		return answer
	}
	e.over++
	return slipOrDrop(e.over)
}

func slipOrDrop(over uint32) verdict {
	if over%slipEvery == 0 {
		return slip
	}
	return drop
}

// NewServer answers for domain with the instances list returns at query time.
func NewServer(domain string, list func() []Instance, ttl uint32) *Server {
	if ttl == 0 {
		ttl = defaultTTL
	}
	return &Server{domain: strings.ToLower(dns.Fqdn(domain)), list: list, ttl: ttl, serial: uint32(time.Now().Unix())}
}

// Start listens on every address (host:port, UDP and TCP each) and returns once
// all are accepting queries. Port 53 needs root or CAP_NET_BIND_SERVICE. Binding
// to the node's own addresses, not the wildcard, avoids clashing with a local
// resolver such as systemd-resolved on 127.0.0.53.
func (s *Server) Start(addrs ...string) error {
	if len(addrs) == 0 {
		return fmt.Errorf("no address to listen on")
	}
	mux := dns.NewServeMux()
	mux.HandleFunc(".", s.handle)
	ready := make(chan struct{}, 2*len(addrs))
	for _, addr := range addrs {
		if err := s.listen(addr, mux, ready); err != nil {
			_ = s.Close()
			return err
		}
	}
	for i := 0; i < 2*len(addrs); i++ {
		select {
		case <-ready:
		case <-time.After(5 * time.Second):
			_ = s.Close()
			return fmt.Errorf("DNS server did not start")
		}
	}
	return nil
}

// listenBoth opens UDP and TCP on the same port. With port 0 the system picks
// the UDP port, and the same number may already be taken for TCP by another
// process; that is not an error then, so it picks again.
func listenBoth(addr string) (net.PacketConn, net.Listener, error) {
	_, port, _ := net.SplitHostPort(addr)
	tries := 1
	if port == "0" {
		tries = 20
	}
	var err error
	for i := 0; i < tries; i++ {
		var pc net.PacketConn
		pc, err = net.ListenPacket("udp", addr)
		if err != nil {
			return nil, nil, err
		}
		var ln net.Listener
		if ln, err = net.Listen("tcp", pc.LocalAddr().String()); err == nil {
			return pc, ln, nil
		}
		_ = pc.Close()
	}
	return nil, nil, err
}

func (s *Server) listen(addr string, mux *dns.ServeMux, ready chan<- struct{}) error {
	pc, ln, err := listenBoth(addr)
	if err != nil {
		return fmt.Errorf("listen for DNS on %s: %w", addr, err)
	}
	notify := func() { ready <- struct{}{} }
	udp := &dns.Server{PacketConn: pc, Handler: mux, NotifyStartedFunc: notify}
	tcp := &dns.Server{Listener: ln, Handler: mux, NotifyStartedFunc: notify}
	s.mu.Lock()
	s.addrs = append(s.addrs, pc.LocalAddr().String())
	s.servers = append(s.servers, udp, tcp)
	s.mu.Unlock()
	go func() { _ = udp.ActivateAndServe() }()
	go func() { _ = tcp.ActivateAndServe() }()
	return nil
}

// Addr is the first address the server listens on, once started.
func (s *Server) Addr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.addrs) == 0 {
		return ""
	}
	return s.addrs[0]
}

// Addrs lists every address the server listens on.
func (s *Server) Addrs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.addrs...)
}

// Close stops the server.
func (s *Server) Close() error {
	s.mu.Lock()
	servers := s.servers
	s.servers, s.addrs = nil, nil
	s.mu.Unlock()
	var err error
	for _, srv := range servers {
		if e := srv.ShutdownContext(context.Background()); e != nil {
			err = e
		}
	}
	return err
}

func (s *Server) handle(w dns.ResponseWriter, r *dns.Msg) {
	if _, tcp := w.RemoteAddr().(*net.TCPAddr); !tcp {
		switch s.check(w.RemoteAddr()) {
		case drop:
			return // over its rate: no answer, so nothing to amplify
		case slip:
			// Empty and truncated: the real owner of a forged address learns
			// to ask again over TCP, and the reply is no bigger than the query.
			m := new(dns.Msg)
			m.SetReply(r)
			m.Truncated = true
			_ = w.WriteMsg(m)
			return
		}
	}
	m := new(dns.Msg)
	m.SetReply(r)
	m.Authoritative = true
	if r.Opcode != dns.OpcodeQuery || len(r.Question) != 1 {
		m.Rcode = dns.RcodeNotImplemented
		_ = w.WriteMsg(m)
		return
	}
	q := r.Question[0]
	name := strings.ToLower(q.Name)
	if name != s.domain && !strings.HasSuffix(name, "."+s.domain) {
		m.Rcode = dns.RcodeRefused
		m.Authoritative = false
		_ = w.WriteMsg(m)
		return
	}
	s.fill(m, name, q.Qtype)
	if len(m.Answer) == 0 {
		m.Ns = append(m.Ns, s.soa()) // lets resolvers cache "no such record"
		if !s.nameExists(name) {
			m.Rcode = dns.RcodeNameError
		}
	}
	m.Truncate(dnsSize(r, w))
	_ = w.WriteMsg(m)
}

func dnsSize(r *dns.Msg, w dns.ResponseWriter) int {
	if _, ok := w.RemoteAddr().(*net.TCPAddr); ok {
		return dns.MaxMsgSize
	}
	if o := r.IsEdns0(); o != nil {
		if size := int(o.UDPSize()); size < maxUDPAnswer {
			if size < dns.MinMsgSize {
				return dns.MinMsgSize
			}
			return size
		}
		return maxUDPAnswer
	}
	return dns.MinMsgSize
}

func (s *Server) soa() dns.RR {
	return &dns.SOA{
		Hdr: dns.RR_Header{Name: s.domain, Rrtype: dns.TypeSOA, Class: dns.ClassINET, Ttl: s.ttl},
		Ns:  "ns." + s.domain, Mbox: "hostmaster." + s.domain,
		Serial: s.serial, Refresh: 3600, Retry: 600, Expire: 86400, Minttl: s.ttl,
	}
}

// records is every record this server holds right now.
func (s *Server) records() []dns.RR {
	var all []dns.RR
	for _, in := range s.list() {
		if in.Port < 1 || in.Port > 65535 {
			continue
		}
		all = append(all, Records(s.domain, in, s.ttl)...)
	}
	return all
}

func (s *Server) nameExists(name string) bool {
	if name == s.domain {
		return true
	}
	for _, rr := range s.records() {
		if strings.EqualFold(rr.Header().Name, name) {
			return true
		}
	}
	return false
}

// fill adds the answer and, for SRV and PTR, the records the client needs next
// as additional records.
func (s *Server) fill(m *dns.Msg, name string, qtype uint16) {
	if name == s.domain && (qtype == dns.TypeSOA || qtype == dns.TypeANY) {
		m.Answer = append(m.Answer, s.soa())
		return
	}
	all := s.records()
	seen := map[string]bool{}
	for _, rr := range all {
		h := rr.Header()
		if !strings.EqualFold(h.Name, name) || (qtype != dns.TypeANY && h.Rrtype != qtype) {
			continue
		}
		if key := rr.String(); !seen[key] {
			seen[key] = true
			m.Answer = append(m.Answer, rr)
		}
	}
	if qtype != dns.TypeSRV && qtype != dns.TypePTR {
		return
	}
	for _, a := range m.Answer {
		m.Extra = append(m.Extra, followUp(all, answerTarget(a))...)
	}
}

// answerTarget is the name an SRV or PTR answer points at.
func answerTarget(rr dns.RR) string {
	switch v := rr.(type) {
	case *dns.SRV:
		return v.Target
	case *dns.PTR:
		return v.Ptr
	}
	return ""
}

// followUp is every address, SRV and TXT record held for target.
func followUp(all []dns.RR, target string) []dns.RR {
	var out []dns.RR
	for _, rr := range all {
		switch rr.Header().Rrtype {
		case dns.TypeA, dns.TypeAAAA, dns.TypeSRV, dns.TypeTXT:
			if strings.EqualFold(rr.Header().Name, target) {
				out = append(out, rr)
			}
		}
	}
	return out
}
