// Package discovery lets nodes find a control plane on the local network with
// mDNS (also called Bonjour or Avahi). The control plane advertises the
// _pi-controller._tcp service; a node browses for it.
//
// Discovery only says where a control plane might be. It proves nothing about
// who is answering, so a node must still verify the control plane with a pin or
// CA file before it sends a secret there.
package discovery

import (
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/hashicorp/mdns"
)

// ServiceType is the mDNS service the control plane advertises.
const ServiceType = "_pi-controller._tcp"

// Controller is a control plane found on the network.
type Controller struct {
	Name    string `json:"name"` // instance name, e.g. pi-controller
	Host    string `json:"host"` // mDNS host name
	IP      net.IP `json:"ip"`   // address to reach it at
	Port    int    `json:"port"`
	Scheme  string `json:"scheme"`  // http or https
	Version string `json:"version"` // controller version, may be empty
}

// URL is the base URL to reach the control plane's REST API.
func (c Controller) URL() string {
	host := c.IP.String()
	if c.IP.To4() == nil {
		host = "[" + host + "]"
	}
	return fmt.Sprintf("%s://%s:%d", c.Scheme, host, c.Port)
}

// TXT builds the TXT records an advertisement carries.
func TXT(scheme, version string) []string {
	txt := []string{"scheme=" + scheme}
	if version != "" {
		txt = append(txt, "version="+version)
	}
	return txt
}

// parseEntry turns what the network sent into a Controller. Everything in it
// comes from other machines, so it is checked rather than trusted.
func parseEntry(e *mdns.ServiceEntry) (Controller, error) {
	c := Controller{Host: strings.TrimSuffix(e.Host, "."), Port: e.Port}
	c.Name = strings.TrimSuffix(e.Name, "."+ServiceType+".local.")
	if c.Name == e.Name {
		c.Name = strings.TrimSuffix(e.Name, ".")
	}
	switch {
	case e.AddrV4 != nil && !e.AddrV4.IsUnspecified():
		c.IP = e.AddrV4
	case e.AddrV6IPAddr != nil && e.AddrV6IPAddr.Zone == "" && !e.AddrV6IPAddr.IP.IsLinkLocalUnicast():
		c.IP = e.AddrV6IPAddr.IP
	default:
		return c, fmt.Errorf("no usable address")
	}
	if c.Port < 1 || c.Port > 65535 {
		return c, fmt.Errorf("invalid port %d", c.Port)
	}
	for _, f := range e.InfoFields {
		k, v, _ := strings.Cut(f, "=")
		switch k {
		case "scheme":
			c.Scheme = v
		case "version":
			c.Version = sanitize(v)
		}
	}
	if c.Scheme != "http" && c.Scheme != "https" {
		return c, fmt.Errorf("unknown scheme %q", c.Scheme)
	}
	c.Name, c.Host = sanitize(c.Name), sanitize(c.Host)
	return c, nil
}

// sanitize keeps printable ASCII, so a hostile name cannot smuggle terminal
// escape codes into what `pi discover` prints.
func sanitize(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= 0x20 && r < 0x7f {
			b.WriteRune(r)
		}
	}
	if b.Len() > 64 {
		return b.String()[:64]
	}
	return b.String()
}

// Find browses the network for control planes for the given time. It returns
// them in a stable order, once each, and an empty list when none answered.
func Find(ctx context.Context, wait time.Duration) ([]Controller, error) {
	entries := make(chan *mdns.ServiceEntry, 16)
	// The browser keeps filling in an entry after it has sent it, so entries are
	// only collected while the query runs and read once it has finished.
	var raw []*mdns.ServiceEntry
	done := make(chan struct{})
	go func() {
		defer close(done)
		for e := range entries {
			raw = append(raw, e)
		}
	}()

	params := mdns.DefaultParams(ServiceType)
	params.Entries = entries
	params.Timeout = wait
	if dl, ok := ctx.Deadline(); ok && time.Until(dl) < wait {
		// The browser only ends when its own timeout does, so a shorter deadline
		// on ctx is passed on to it.
		params.Timeout = max(time.Until(dl), time.Millisecond)
	}
	params.DisableIPv6 = true // the LAN setups here are IPv4
	params.Logger = log.New(io.Discard, "", 0)
	// Only after the query has returned is nothing sending on the channel or
	// changing an entry, so only then is the channel closed and entries read.
	err := mdns.QueryContext(ctx, params)
	close(entries)
	<-done

	var found []Controller
	seen := map[string]bool{}
	for _, e := range raw {
		c, perr := parseEntry(e)
		if perr != nil || seen[c.URL()] {
			continue
		}
		seen[c.URL()] = true
		found = append(found, c)
	}
	if err != nil && len(found) == 0 {
		return nil, fmt.Errorf("browse for control planes: %w", err)
	}
	sort.Slice(found, func(i, j int) bool { return found[i].URL() < found[j].URL() })
	return found, nil
}

// Advertiser announces this machine as a control plane until closed.
type Advertiser struct{ server *mdns.Server }

// Advertise announces a control plane listening on port. instance names it on
// the network; a hostname makes it easy to tell two apart. It fails on a
// machine with no usable network interface.
func Advertise(instance string, port int, scheme, version string) (*Advertiser, error) {
	if port < 1 || port > 65535 {
		return nil, fmt.Errorf("invalid port %d", port)
	}
	ips, err := localIPs()
	if err != nil {
		return nil, err
	}
	svc, err := mdns.NewMDNSService(instance, ServiceType, "", hostName(), port, ips, TXT(scheme, version))
	if err != nil {
		return nil, fmt.Errorf("describe mDNS service: %w", err)
	}
	srv, err := mdns.NewServer(&mdns.Config{Zone: svc, Logger: log.New(io.Discard, "", 0)})
	if err != nil {
		return nil, fmt.Errorf("start mDNS responder: %w", err)
	}
	return &Advertiser{server: srv}, nil
}

// Close stops the announcement.
func (a *Advertiser) Close() error {
	if a == nil || a.server == nil {
		return nil
	}
	return a.server.Shutdown()
}

// localIPs lists the machine's usable IPv4 addresses: up, multicast-capable, not loopback.
// containerInterface reports whether an interface belongs to a container or pod network (Docker, K3s and
// flannel, CNI plugins, libvirt, Podman). Their addresses mean nothing to other machines, so they are
// neither advertised as where to reach this node nor listened on.
func containerInterface(name string) bool {
	for _, p := range []string{"docker", "br-", "veth", "cni", "flannel", "cali", "cilium", "lxc", "virbr", "podman", "kube-", "weave"} {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

func localIPs() ([]net.IP, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, fmt.Errorf("list network interfaces: %w", err)
	}
	var ips []net.IP
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 || ifc.Flags&net.FlagMulticast == 0 || containerInterface(ifc.Name) {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			if ipn, ok := a.(*net.IPNet); ok && ipn.IP.To4() != nil && !ipn.IP.IsLinkLocalUnicast() {
				ips = append(ips, ipn.IP)
			}
		}
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("no network interface with an IPv4 address")
	}
	return ips, nil
}

// hostName is the short host name as an mDNS name ("pi-01."), or empty to let
// the library choose.
func hostName() string {
	h, err := os.Hostname()
	if err != nil || h == "" {
		return ""
	}
	if i := strings.IndexByte(h, '.'); i >= 0 {
		h = h[:i]
	}
	return h + "."
}

// Pick chooses the control plane a join should use: the only one found. With
// none or several it returns an error that says what to do.
func Pick(found []Controller) (Controller, error) {
	switch len(found) {
	case 0:
		return Controller{}, fmt.Errorf("no control plane answered on this network; check that it is running on the same network, or pass --controller")
	case 1:
		return found[0], nil
	}
	var lines []string
	for _, c := range found {
		lines = append(lines, fmt.Sprintf("  %s  (%s)", c.URL(), c.Name))
	}
	return Controller{}, fmt.Errorf("found %d control planes, so pass --controller to choose one:\n%s", len(found), strings.Join(lines, "\n"))
}
