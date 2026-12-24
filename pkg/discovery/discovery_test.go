package discovery

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/mdns"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func entry(fields ...string) *mdns.ServiceEntry {
	return &mdns.ServiceEntry{
		Name: "pi-controller._pi-controller._tcp.local.", Host: "pi-01.local.",
		AddrV4: net.ParseIP("192.168.1.10"), Port: 8080, InfoFields: fields,
	}
}

func TestParseEntry(t *testing.T) {
	c, err := parseEntry(entry("scheme=https", "version=1.2.3"))
	require.NoError(t, err)
	assert.Equal(t, "pi-controller", c.Name)
	assert.Equal(t, "pi-01.local", c.Host)
	assert.Equal(t, "https://192.168.1.10:8080", c.URL())
	assert.Equal(t, "1.2.3", c.Version)
}

func TestParseEntryRejectsBadAnnouncements(t *testing.T) {
	cases := map[string]*mdns.ServiceEntry{
		"no scheme":      entry(),
		"unknown scheme": entry("scheme=ftp"),
		"no address":     {Name: "x", Port: 8080, InfoFields: []string{"scheme=http"}},
		"zero port":      func() *mdns.ServiceEntry { e := entry("scheme=http"); e.Port = 0; return e }(),
		"huge port":      func() *mdns.ServiceEntry { e := entry("scheme=http"); e.Port = 70000; return e }(),
		"unspecified ip": func() *mdns.ServiceEntry { e := entry("scheme=http"); e.AddrV4 = net.IPv4zero; return e }(),
	}
	for name, e := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := parseEntry(e)
			assert.Error(t, err)
		})
	}
}

func TestParseEntryStripsControlCharacters(t *testing.T) {
	e := entry("scheme=http", "version=1.0\x1b[31mred")
	e.Name = "evil\x1b]0;owned\x07._pi-controller._tcp.local."
	c, err := parseEntry(e)
	require.NoError(t, err)
	assert.NotContains(t, c.Name+c.Version, "\x1b")
	assert.NotContains(t, c.Name, "\x07")
	long := entry("scheme=http", "version="+strings.Repeat("a", 500))
	c, err = parseEntry(long)
	require.NoError(t, err)
	assert.LessOrEqual(t, len(c.Version), 64)
}

func TestIPv6URLIsBracketed(t *testing.T) {
	c := Controller{IP: net.ParseIP("2001:db8::1"), Port: 8080, Scheme: "http"}
	assert.Equal(t, "http://[2001:db8::1]:8080", c.URL())
}

func TestPick(t *testing.T) {
	a := Controller{Name: "a", IP: net.ParseIP("10.0.0.1"), Port: 8080, Scheme: "https"}
	b := Controller{Name: "b", IP: net.ParseIP("10.0.0.2"), Port: 8080, Scheme: "https"}

	got, err := Pick([]Controller{a})
	require.NoError(t, err)
	assert.Equal(t, a, got)

	_, err = Pick(nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--controller")

	_, err = Pick([]Controller{a, b})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "https://10.0.0.1:8080")
	assert.Contains(t, err.Error(), "https://10.0.0.2:8080")
}

func TestTXT(t *testing.T) {
	assert.Equal(t, []string{"scheme=http"}, TXT("http", ""))
	assert.Equal(t, []string{"scheme=https", "version=1.0"}, TXT("https", "1.0"))
}

func TestAdvertiseRejectsBadPort(t *testing.T) {
	_, err := Advertise("x", 0, "http", "")
	assert.Error(t, err)
}

// On a machine whose network allows multicast, an advertised control plane is found.
// Sandboxes and some CI runners block multicast, so this skips rather than fails there.
func TestAdvertiseThenFind(t *testing.T) {
	adv, err := Advertise("pi-controller-test", 18080, "http", "test")
	if err != nil {
		t.Skipf("cannot advertise here: %v", err)
	}
	defer adv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	found, err := Find(ctx, 2*time.Second)
	if err != nil || len(found) == 0 {
		t.Skipf("multicast does not loop back here (err=%v, found=%d)", err, len(found))
	}
	var ours *Controller
	for i := range found {
		if found[i].Port == 18080 {
			ours = &found[i]
		}
	}
	require.NotNil(t, ours, "found %v", found)
	assert.Equal(t, "http", ours.Scheme)
	assert.Equal(t, "test", ours.Version)
}

func TestContainerInterface(t *testing.T) {
	for _, n := range []string{"docker0", "br-1a2b3c", "veth12ab", "cni0", "flannel.1", "cali123", "virbr0", "podman0"} {
		if !containerInterface(n) {
			t.Errorf("%s should count as a container interface", n)
		}
	}
	for _, n := range []string{"eth0", "end0", "wlan0", "enp3s0", "tailscale0", "bond0"} {
		if containerInterface(n) {
			t.Errorf("%s should not count as a container interface", n)
		}
	}
}

// A browse whose context has a deadline ends with it, and never sends on a
// closed channel (it used to close the channel under the running query).
func TestAFindWithADeadlineEndsWithItAndDoesNotRace(t *testing.T) {
	for i := 0; i < 20; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		start := time.Now()
		_, _ = Find(ctx, 10*time.Second)
		cancel()
		if took := time.Since(start); took > 3*time.Second {
			t.Fatalf("Find took %v after its context ended", took)
		}
	}
}
