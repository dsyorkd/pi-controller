package discovery

// Unicast DNS-SD (RFC 6763): the same service records mDNS uses, kept in an
// ordinary DNS zone. Because they live in normal DNS, nodes on other networks
// can be found without an mDNS reflector, and nothing is flooded or echoed.
//
// A service instance is four kinds of record:
//
//	_pi-controller._tcp.lab.home.        PTR  pi-03._pi-controller._tcp.lab.home.
//	pi-03._pi-controller._tcp.lab.home.  SRV  0 0 8080 pi-03.lab.home.
//	pi-03._pi-controller._tcp.lab.home.  TXT  "scheme=https" "version=1.2.3"
//	pi-03.lab.home.                      A    192.168.4.12

import (
	"context"
	"fmt"
	"net"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/miekg/dns"
)

const defaultTTL = 300

// Instance is one node advertised through DNS-SD.
type Instance struct {
	Name    string // instance label, usually the host name
	Host    string // host label the A/AAAA records are published under
	IPs     []net.IP
	Port    int
	Scheme  string
	Version string
}

// serviceName is the PTR owner name for a domain.
func serviceName(domain string) string {
	return ServiceType + "." + dns.Fqdn(domain)
}

func (in Instance) instanceFQDN(domain string) string {
	return dnsLabel(in.Name) + "." + serviceName(domain)
}

func (in Instance) hostFQDN(domain string) string {
	return dnsLabel(in.Host) + "." + dns.Fqdn(domain)
}

// dnsLabel makes a name safe to use as one DNS label: letters, digits, "-" and
// "_" only, at most 63 bytes.
func dnsLabel(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		out = "node"
	}
	if len(out) > 63 {
		out = out[:63]
	}
	return out
}

// Records builds the PTR, SRV, TXT and address records for in under domain.
func Records(domain string, in Instance, ttl uint32) []dns.RR {
	if ttl == 0 {
		ttl = defaultTTL
	}
	hdr := func(name string, t uint16) dns.RR_Header {
		return dns.RR_Header{Name: name, Rrtype: t, Class: dns.ClassINET, Ttl: ttl}
	}
	inst, host := in.instanceFQDN(domain), in.hostFQDN(domain)
	rrs := []dns.RR{
		&dns.PTR{Hdr: hdr(serviceName(domain), dns.TypePTR), Ptr: inst},
		&dns.SRV{Hdr: hdr(inst, dns.TypeSRV), Port: uint16(in.Port), Target: host},
		&dns.TXT{Hdr: hdr(inst, dns.TypeTXT), Txt: TXT(in.Scheme, in.Version)},
	}
	for _, ip := range in.IPs {
		if v4 := ip.To4(); v4 != nil {
			rrs = append(rrs, &dns.A{Hdr: hdr(host, dns.TypeA), A: v4})
		} else if ip.To16() != nil {
			rrs = append(rrs, &dns.AAAA{Hdr: hdr(host, dns.TypeAAAA), AAAA: ip})
		}
	}
	return rrs
}

// Zone renders the records for instances as zone-file text to paste into a DNS
// server (BIND, CoreDNS file plugin, Unbound local-data, and so on).
func Zone(domain string, instances []Instance, ttl uint32) string {
	var b strings.Builder
	fmt.Fprintf(&b, "; Pi Controller nodes for %s (DNS-SD, RFC 6763)\n", dns.Fqdn(domain))
	sorted := append([]Instance(nil), instances...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Name < sorted[j].Name })
	for _, in := range sorted {
		for _, rr := range Records(domain, in, ttl) {
			b.WriteString(rr.String())
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// Publisher writes instances into a DNS zone with RFC 2136 dynamic updates.
type Publisher struct {
	Server string // host:port of the primary DNS server for the zone
	Domain string // the zone to update; also the DNS-SD domain
	TTL    uint32

	// TSIG signs updates. All three are needed together; leave them empty for a
	// server that accepts unsigned updates from this host.
	TSIGKey       string
	TSIGSecret    string // base64, as in a BIND key file
	TSIGAlgorithm string // default hmac-sha256

	Timeout time.Duration
}

// Publish adds or refreshes in. The instance's own SRV, TXT and address records
// are replaced; the shared PTR record is only added to, so other nodes stay.
func (p *Publisher) Publish(ctx context.Context, in Instance) error {
	rrs := Records(p.Domain, in, p.TTL)
	m := p.newUpdate()
	var replace []dns.RR
	for _, rr := range rrs {
		if rr.Header().Rrtype != dns.TypePTR {
			replace = append(replace, rr)
		}
	}
	m.RemoveRRset(replace)
	m.Insert(rrs)
	return p.send(ctx, m)
}

// Withdraw removes in from the zone.
func (p *Publisher) Withdraw(ctx context.Context, in Instance) error {
	rrs := Records(p.Domain, in, p.TTL)
	m := p.newUpdate()
	for _, rr := range rrs {
		if rr.Header().Rrtype == dns.TypePTR {
			m.Remove([]dns.RR{rr})
		} else {
			m.RemoveRRset([]dns.RR{rr})
		}
	}
	return p.send(ctx, m)
}

func (p *Publisher) newUpdate() *dns.Msg {
	m := new(dns.Msg)
	m.SetUpdate(dns.Fqdn(p.Domain))
	return m
}

func (p *Publisher) send(ctx context.Context, m *dns.Msg) error {
	timeout := p.Timeout
	if timeout == 0 {
		timeout = 5 * time.Second
	}
	c := &dns.Client{Net: "tcp", Timeout: timeout}
	if p.TSIGKey != "" {
		alg := p.TSIGAlgorithm
		if alg == "" {
			alg = dns.HmacSHA256
		}
		key := dns.Fqdn(p.TSIGKey)
		c.TsigSecret = map[string]string{key: p.TSIGSecret}
		m.SetTsig(key, dns.Fqdn(alg), 300, time.Now().Unix())
	}
	r, _, err := c.ExchangeContext(ctx, m, p.Server)
	if err != nil {
		return fmt.Errorf("send DNS update to %s: %w", p.Server, err)
	}
	if r.Rcode != dns.RcodeSuccess {
		return fmt.Errorf("DNS server %s refused the update: %s", p.Server, dns.RcodeToString[r.Rcode])
	}
	if p.TSIGKey != "" && r.IsTsig() == nil {
		return fmt.Errorf("DNS server %s did not sign its reply", p.Server)
	}
	return nil
}

// SearchDomain returns the DNS search domain the machine got (from DHCP option
// 15 or 119, or its resolver settings), or "" when there is none.
func SearchDomain() string {
	cfg, err := dns.ClientConfigFromFile("/etc/resolv.conf")
	if err != nil {
		return ""
	}
	for _, d := range cfg.Search {
		d = strings.TrimSuffix(d, ".")
		if d != "" && d != "local" {
			return d
		}
	}
	return ""
}

// systemResolver is the first nameserver in /etc/resolv.conf.
func systemResolver() (string, error) {
	cfg, err := dns.ClientConfigFromFile("/etc/resolv.conf")
	if err != nil || len(cfg.Servers) == 0 {
		return "", fmt.Errorf("no DNS server configured")
	}
	return net.JoinHostPort(cfg.Servers[0], cfg.Port), nil
}

// FindDNS browses domain with unicast DNS-SD. server is host:port; empty uses
// the system resolver. It returns the instances found, once each, in a stable
// order. Everything in the answers is checked like mDNS results are.
func FindDNS(ctx context.Context, domain, server string) ([]Controller, error) {
	domain = dns.Fqdn(domain)
	if server == "" {
		var err error
		if server, err = systemResolver(); err != nil {
			return nil, err
		}
	}
	q := &dnsQuerier{server: server}
	ptrs, _, err := q.ask(ctx, serviceName(domain), dns.TypePTR)
	if err != nil {
		return nil, fmt.Errorf("browse %s: %w", serviceName(domain), err)
	}
	var found []Controller
	seen := map[string]bool{}
	for _, rr := range ptrs {
		ptr, ok := rr.(*dns.PTR)
		if !ok || !strings.HasSuffix(strings.ToLower(ptr.Hdr.Name), strings.ToLower(serviceName(domain))) {
			continue
		}
		c, err := q.resolve(ctx, ptr.Ptr, domain)
		if err != nil || seen[c.URL()] {
			continue
		}
		seen[c.URL()] = true
		found = append(found, c)
	}
	sort.Slice(found, func(i, j int) bool { return found[i].URL() < found[j].URL() })
	return found, nil
}

type dnsQuerier struct{ server string }

// ask sends one query, retrying over TCP when the answer was truncated. It
// returns the answer and additional sections.
func (q *dnsQuerier) ask(ctx context.Context, name string, qtype uint16) (answer, extra []dns.RR, err error) {
	m := new(dns.Msg)
	m.SetQuestion(name, qtype)
	m.RecursionDesired = true
	c := &dns.Client{Timeout: 3 * time.Second}
	r, _, err := c.ExchangeContext(ctx, m, q.server)
	if err == nil && r.Truncated {
		c.Net = "tcp"
		r, _, err = c.ExchangeContext(ctx, m, q.server)
	}
	if err != nil {
		return nil, nil, err
	}
	if r.Rcode != dns.RcodeSuccess && r.Rcode != dns.RcodeNameError {
		return nil, nil, fmt.Errorf("DNS error: %s", dns.RcodeToString[r.Rcode])
	}
	return r.Answer, r.Extra, nil
}

// resolve fills in one instance from its SRV, TXT and address records.
func (q *dnsQuerier) resolve(ctx context.Context, inst, domain string) (Controller, error) {
	c := Controller{}
	srvs, extra, err := q.ask(ctx, inst, dns.TypeSRV)
	if err != nil {
		return c, err
	}
	var srv *dns.SRV
	for _, rr := range srvs {
		if s, ok := rr.(*dns.SRV); ok {
			srv = s
			break
		}
	}
	if srv == nil {
		return c, fmt.Errorf("no SRV record for %s", inst)
	}
	c.Name = sanitize(strings.TrimSuffix(inst, "."+serviceName(domain)))
	c.Host = sanitize(strings.TrimSuffix(srv.Target, "."))
	c.Port = int(srv.Port)
	if c.Port < 1 || c.Port > 65535 {
		return c, fmt.Errorf("invalid port %d", c.Port)
	}
	txts, _, err := q.ask(ctx, inst, dns.TypeTXT)
	if err != nil {
		return c, err
	}
	for _, rr := range txts {
		if t, ok := rr.(*dns.TXT); ok {
			applyTXT(&c, t.Txt)
		}
	}
	if c.Scheme != "http" && c.Scheme != "https" {
		return c, fmt.Errorf("unknown scheme %q", c.Scheme)
	}
	c.IP = q.address(ctx, srv.Target, extra)
	if c.IP == nil {
		return c, fmt.Errorf("no usable address")
	}
	return c, nil
}

func applyTXT(c *Controller, fields []string) {
	for _, f := range fields {
		k, v, _ := strings.Cut(f, "=")
		switch k {
		case "scheme":
			c.Scheme = v
		case "version":
			c.Version = sanitize(v)
		}
	}
}

// pickAddress chooses an IPv4 (preferred) or global IPv6 address for host from rrs.
func pickAddress(rrs []dns.RR, host string) net.IP {
	var v6 net.IP
	for _, rr := range rrs {
		if !strings.EqualFold(rr.Header().Name, host) {
			continue
		}
		switch a := rr.(type) {
		case *dns.A:
			if !a.A.IsUnspecified() {
				return a.A
			}
		case *dns.AAAA:
			if !a.AAAA.IsLinkLocalUnicast() && !a.AAAA.IsUnspecified() {
				v6 = a.AAAA
			}
		}
	}
	return v6
}

// address finds an address for host, from the additional section when the
// server sent it, otherwise by asking.
func (q *dnsQuerier) address(ctx context.Context, host string, extra []dns.RR) net.IP {
	if ip := pickAddress(extra, host); ip != nil {
		return ip
	}
	for _, t := range []uint16{dns.TypeA, dns.TypeAAAA} {
		if ans, _, err := q.ask(ctx, host, t); err == nil {
			if ip := pickAddress(ans, host); ip != nil {
				return ip
			}
		}
	}
	return nil
}

// LocalIPs lists this machine's usable IPv4 addresses.
func LocalIPs() ([]net.IP, error) { return localIPs() }

// LocalInstance describes this machine for publishing: its short host name and
// its usable IPv4 addresses, unless ips says otherwise.
func LocalInstance(name string, port int, scheme, version string, ips []net.IP) (Instance, error) {
	host, err := os.Hostname()
	if err != nil || host == "" {
		return Instance{}, fmt.Errorf("cannot read host name")
	}
	if i := strings.IndexByte(host, '.'); i >= 0 {
		host = host[:i]
	}
	if name == "" {
		name = host
	}
	if len(ips) == 0 {
		if ips, err = localIPs(); err != nil {
			return Instance{}, err
		}
	}
	return Instance{Name: name, Host: host, IPs: ips, Port: port, Scheme: scheme, Version: version}, nil
}
