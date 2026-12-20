package models

import (
	"fmt"
	"net/netip"
	"regexp"
	"strings"
)

// CNI choices for a cluster. K3s ships Flannel; "none" leaves the pod network
// to a CNI the user installs afterwards (Cilium, Calico, ...).
const (
	CNIFlannel = "flannel"
	CNINone    = "none"
)

// Flannel backends K3s supports.
var flannelBackends = map[string]bool{"vxlan": true, "host-gw": true, "wireguard-native": true}

// Defaults K3s uses when a network setting is left empty.
const (
	DefaultPodCIDR     = "10.42.0.0/16"
	DefaultServiceCIDR = "10.43.0.0/16"
)

var tlsSANPattern = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.:-]{0,251}[A-Za-z0-9])?$`)

// ClusterNetwork is the optional pod and service networking of a cluster. Every
// field may be empty, which means "use the K3s default". It is stored with the
// cluster and applied when the first server is installed.
type ClusterNetwork struct {
	// PodCIDR is the pod network, e.g. 10.42.0.0/16.
	PodCIDR string `json:"pod_cidr,omitempty"`
	// ServiceCIDR is the service (ClusterIP) network, e.g. 10.43.0.0/16.
	ServiceCIDR string `json:"service_cidr,omitempty"`
	// ClusterDNS is the cluster DNS address; it must lie inside ServiceCIDR.
	ClusterDNS string `json:"cluster_dns,omitempty"`
	// CNI is "flannel" (the default) or "none" for a user-installed CNI.
	CNI string `json:"cni,omitempty"`
	// FlannelBackend is vxlan, host-gw or wireguard-native; only with flannel.
	FlannelBackend string `json:"flannel_backend,omitempty"`
	// TLSSANs are extra names or addresses the API server certificate covers,
	// such as a load balancer address in front of several servers.
	TLSSANs []string `json:"tls_sans,omitempty"`
}

// IsZero reports whether no networking was customised.
func (n ClusterNetwork) IsZero() bool {
	return n.PodCIDR == "" && n.ServiceCIDR == "" && n.ClusterDNS == "" &&
		n.CNI == "" && n.FlannelBackend == "" && len(n.TLSSANs) == 0
}

// Validate checks the settings and returns a message the user can act on.
func (n ClusterNetwork) Validate() error {
	pod, err := parseCIDR("pod_cidr", n.PodCIDR)
	if err != nil {
		return err
	}
	svc, err := parseCIDR("service_cidr", n.ServiceCIDR)
	if err != nil {
		return err
	}
	if pod.IsValid() && svc.IsValid() && pod.Overlaps(svc) {
		return fmt.Errorf("pod_cidr %s and service_cidr %s overlap; they must be separate networks", pod, svc)
	}
	if n.ClusterDNS != "" {
		ip, err := netip.ParseAddr(n.ClusterDNS)
		if err != nil {
			return fmt.Errorf("cluster_dns %q is not an IP address", n.ClusterDNS)
		}
		in := svc
		if !in.IsValid() {
			in = netip.MustParsePrefix(DefaultServiceCIDR)
		}
		if !in.Contains(ip) {
			return fmt.Errorf("cluster_dns %s must be inside the service network %s", ip, in)
		}
	}
	switch n.CNI {
	case "", CNIFlannel, CNINone:
	default:
		return fmt.Errorf("cni must be %q or %q", CNIFlannel, CNINone)
	}
	if n.FlannelBackend != "" {
		if n.CNI == CNINone {
			return fmt.Errorf("flannel_backend cannot be set when cni is %q", CNINone)
		}
		if !flannelBackends[n.FlannelBackend] {
			return fmt.Errorf("flannel_backend must be vxlan, host-gw or wireguard-native")
		}
	}
	for _, san := range n.TLSSANs {
		if !tlsSANPattern.MatchString(san) {
			return fmt.Errorf("tls_sans entry %q is not a valid name or address", san)
		}
	}
	return nil
}

// Normalize trims whitespace and drops blank or repeated TLS names.
func (n ClusterNetwork) Normalize() ClusterNetwork {
	n.PodCIDR = strings.TrimSpace(n.PodCIDR)
	n.ServiceCIDR = strings.TrimSpace(n.ServiceCIDR)
	n.ClusterDNS = strings.TrimSpace(n.ClusterDNS)
	n.CNI = strings.TrimSpace(n.CNI)
	n.FlannelBackend = strings.TrimSpace(n.FlannelBackend)
	seen := map[string]bool{}
	var sans []string
	for _, s := range n.TLSSANs {
		s = strings.TrimSpace(s)
		if s != "" && !seen[s] {
			seen[s] = true
			sans = append(sans, s)
		}
	}
	n.TLSSANs = sans
	return n
}

// OverlapsHost reports whether the pod or service network contains the given
// node address, which would make that node unreachable from inside the cluster.
func (n ClusterNetwork) OverlapsHost(ip string) (string, bool) {
	addr, err := netip.ParseAddr(strings.TrimSpace(ip))
	if err != nil {
		return "", false
	}
	for _, c := range []string{orDefault(n.PodCIDR, DefaultPodCIDR), orDefault(n.ServiceCIDR, DefaultServiceCIDR)} {
		if p, err := netip.ParsePrefix(c); err == nil && p.Contains(addr) {
			return c, true
		}
	}
	return "", false
}

func orDefault(v, d string) string {
	if v == "" {
		return d
	}
	return v
}

func parseCIDR(field, v string) (netip.Prefix, error) {
	if v == "" {
		return netip.Prefix{}, nil
	}
	p, err := netip.ParsePrefix(v)
	if err != nil {
		return netip.Prefix{}, fmt.Errorf("%s %q is not a CIDR such as 10.42.0.0/16", field, v)
	}
	if p.Addr() != p.Masked().Addr() {
		return netip.Prefix{}, fmt.Errorf("%s %q has host bits set; did you mean %s?", field, v, p.Masked())
	}
	if p.Addr().Is6() {
		return netip.Prefix{}, fmt.Errorf("%s: IPv6 is not supported yet", field)
	}
	if p.Bits() < 8 || p.Bits() > 24 {
		return netip.Prefix{}, fmt.Errorf("%s %q must be between /8 and /24", field, v)
	}
	return p, nil
}
