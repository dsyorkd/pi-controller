package ca

import (
	"crypto/x509"
	"fmt"
	"net"
	"strings"
)

// Constraints limit which names a root may ever vouch for. They are written into
// the root certificate as critical name constraints, so a client that checks the
// chain refuses anything outside them even if the root key is stolen, and Sign
// refuses before it signs. A fleet lives on private networks, so a stolen root
// should not be able to sign for a public site.
//
// No URI constraint is set: node identities (pi-controller://node/<id>) are URIs
// and are not names anyone else can use.
type Constraints struct {
	// DNS lists permitted domains. "local" permits "local" and every name under it.
	DNS []string
	// IPs lists permitted address ranges.
	IPs []*net.IPNet
}

// DefaultConstraints permits private, loopback, link-local and Tailscale
// addresses, and the domains homes and labs use for names that never leave them.
func DefaultConstraints() Constraints {
	// Built from numbers, not strings: these are the fixed private ranges, not
	// addresses a person typed, and nothing here is parsed that could fail.
	v4 := func(a, b byte, bits int) *net.IPNet {
		return &net.IPNet{IP: net.IPv4(a, b, 0, 0).To4(), Mask: net.CIDRMask(bits, 32)}
	}
	v6 := func(first byte, second byte, bits int) *net.IPNet {
		ip := make(net.IP, net.IPv6len)
		ip[0], ip[1] = first, second
		return &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, 128)}
	}
	loop6 := make(net.IP, net.IPv6len)
	loop6[net.IPv6len-1] = 1
	return Constraints{
		DNS: []string{"local", "lan", "home.arpa", "internal", "localdomain", "localhost", "ts.net"},
		IPs: []*net.IPNet{
			v4(10, 0, 8), v4(172, 16, 12), v4(192, 168, 16), // private
			v4(127, 0, 8), v4(169, 254, 16), // loopback, link-local
			v4(100, 64, 10), // Tailscale and other carrier-grade NAT space
			{IP: loop6, Mask: net.CIDRMask(128, 128)}, // IPv6 loopback
			v6(0xfc, 0, 7),     // IPv6 unique-local, which includes Tailscale's
			v6(0xfe, 0x80, 10), // IPv6 link-local
		},
	}
}

// Limited says the root restricts the names it signs.
func (k Constraints) Limited() bool { return !k.empty() }

// Ranges writes the permitted address ranges the way a person reads them ("10.0.0.0/8").
func (k Constraints) Ranges() []string {
	out := make([]string, 0, len(k.IPs))
	for _, n := range k.IPs {
		out = append(out, n.String())
	}
	return out
}

// Domains lists the permitted domains, each also permitting every name under it.
func (k Constraints) Domains() []string { return append([]string{}, k.DNS...) }

func (k Constraints) empty() bool { return len(k.DNS) == 0 && len(k.IPs) == 0 }

// apply writes the constraints into a certificate template.
func (k Constraints) apply(t *x509.Certificate) {
	if k.empty() {
		return
	}
	t.PermittedDNSDomainsCritical = true
	t.PermittedDNSDomains = append([]string(nil), k.DNS...)
	t.PermittedIPRanges = append([]*net.IPNet(nil), k.IPs...)
}

// constraintsOf reads back what a certificate permits.
func constraintsOf(c *x509.Certificate) Constraints {
	return Constraints{DNS: c.PermittedDNSDomains, IPs: c.PermittedIPRanges}
}

// Constraints says what names this CA's root may vouch for. The zero value means
// anything: roots made before name constraints existed are left as they are.
func (c *CA) Constraints() Constraints { return constraintsOf(c.cert) }

// Check says whether a certificate for these names would be inside the root's
// constraints, with an error that names what is not and what would be.
func (k Constraints) Check(names []string, ips []net.IP) error {
	if k.empty() {
		return nil
	}
	for _, n := range names {
		if !k.permitsDNS(n) {
			return fmt.Errorf("ca: the name %q is outside what this fleet's root may sign: use an address in a private range or a name under %s", n, strings.Join(k.DNS, ", "))
		}
	}
	for _, ip := range ips {
		if !k.permitsIP(ip) {
			return fmt.Errorf("ca: the address %s is outside what this fleet's root may sign (private, loopback, link-local and Tailscale ranges)", ip)
		}
	}
	return nil
}

func (k Constraints) permitsDNS(name string) bool {
	if len(k.DNS) == 0 {
		return true
	}
	name = strings.ToLower(strings.TrimSuffix(name, "."))
	for _, d := range k.DNS {
		d = strings.ToLower(strings.TrimPrefix(d, "."))
		if name == d || strings.HasSuffix(name, "."+d) {
			return true
		}
	}
	return false
}

func (k Constraints) permitsIP(ip net.IP) bool {
	if len(k.IPs) == 0 {
		return true
	}
	for _, n := range k.IPs {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// checkIntermediate refuses an intermediate whose domains or ranges are wider than
// the root's, which no client would accept anyway.
func (k Constraints) checkIntermediate(o IntermediateOptions) error {
	if k.empty() {
		return nil
	}
	for _, d := range o.Domains {
		if !k.permitsDNS(strings.TrimPrefix(d, ".")) {
			return fmt.Errorf("ca: the domain %q is outside what this fleet's root may sign: use a name under %s", d, strings.Join(k.DNS, ", "))
		}
	}
	for _, r := range o.IPRanges {
		if len(r.IP) != len(r.Mask) {
			return fmt.Errorf("ca: the range %s has an address and a mask of different lengths", r)
		}
		last := make(net.IP, len(r.IP))
		for i := range r.IP {
			last[i] = r.IP[i] | ^r.Mask[i]
		}
		if !k.permitsIP(r.IP) || !k.permitsIP(last) {
			return fmt.Errorf("ca: the range %s is outside what this fleet's root may sign", r)
		}
	}
	return nil
}

// Permitted keeps the names and addresses the constraints allow, so a caller that
// builds a list of what a machine is known by can leave out what the root cannot
// sign (a bare host name, say) instead of failing as a whole.
func (k Constraints) Permitted(names, ips []string) (okNames, okIPs []string) {
	for _, n := range names {
		if k.permitsDNS(n) {
			okNames = append(okNames, n)
		}
	}
	for _, s := range ips {
		if ip := net.ParseIP(s); ip != nil && k.permitsIP(ip) {
			okIPs = append(okIPs, s)
		}
	}
	return okNames, okIPs
}

// Extend adds domains and address ranges to the constraints, for names a fleet
// really uses beyond the defaults. Constraints are fixed when a root is made, so
// this is read at creation. It refuses what would lift the limit altogether.
func (k Constraints) Extend(domains, ranges []string) (Constraints, error) {
	out := Constraints{DNS: append([]string(nil), k.DNS...), IPs: append([]*net.IPNet(nil), k.IPs...)}
	for _, d := range domains {
		d = strings.ToLower(strings.Trim(strings.TrimSpace(d), "."))
		if d == "" || strings.ContainsAny(d, " /*@:") {
			return k, fmt.Errorf("ca: %q is not a usable domain for the root's name constraints", d)
		}
		out.DNS = append(out.DNS, d)
	}
	for _, r := range ranges {
		_, n, err := net.ParseCIDR(strings.TrimSpace(r))
		if err != nil {
			return k, fmt.Errorf("ca: %q is not an address range like 10.0.0.0/8: %w", r, err)
		}
		if ones, _ := n.Mask.Size(); ones == 0 {
			return k, fmt.Errorf("ca: the range %s would allow every address, which is the limit the constraints exist to set", r)
		}
		out.IPs = append(out.IPs, n)
	}
	return out, nil
}

// CheckDomain says whether a whole domain, and every name under it, is inside the
// limits. With none set, anything is.
func (k Constraints) CheckDomain(d string) error {
	if k.empty() || k.permitsDNS(strings.TrimPrefix(d, ".")) {
		return nil
	}
	return fmt.Errorf("ca: the domain %q is outside what this fleet's root may sign: use a domain under %s, or set fleet.ca_extra_domains before the first node starts (limits are fixed when the root is made, so a root that exists needs a new one)", d, strings.Join(k.DNS, ", "))
}

// FallbackDomain is a domain under home.arpa, or under the first permitted domain,
// that a cluster named name can use when its first choice is not allowed. It is
// empty if the limits permit neither.
func (k Constraints) FallbackDomain(name string) string {
	label := strings.Trim(strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-':
			return r
		case r >= 'A' && r <= 'Z':
			return r + 'a' - 'A'
		}
		return '-'
	}, name), "-")
	if label == "" {
		return ""
	}
	for _, base := range append([]string{"home.arpa"}, k.DNS...) {
		if d := label + "." + base; k.permitsDNS(d) {
			return d
		}
	}
	return ""
}
