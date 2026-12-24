package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// netBackend is the tool that holds one interface's IPv4 settings. A change to an interface goes through the same
// plan, guards, apply, confirm and roll back steps whichever tool the node uses; only reading and writing the
// settings differ.
type netBackend interface {
	name() string
	// target reads the interface's IPv4 settings, or says why they cannot be changed from here.
	target(ctx context.Context, e sysEnv, dev string) (nmIPv4, string)
	// set records its undo steps first and then puts next on the interface.
	set(ctx context.Context, e sysEnv, s *stepper, dev string, cur, next nmIPv4) error
	// saved reads back what the saved settings say.
	saved(ctx context.Context, e sysEnv, dev string) (nmIPv4, error)
	// live reads the IPv4 addresses the interface has now.
	live(ctx context.Context, e sysEnv, dev string) ([]string, error)
	steps(dev string) []string
}

// netBackendFor picks the tool that manages the node's network: NetworkManager when it runs, else netplan, else
// systemd-networkd, else dhcpcd, else ifupdown. It is nil when none of them applies.
func netBackendFor(ctx context.Context, e sysEnv) netBackend {
	switch {
	case nmRunning(ctx, e):
		return nmBackend{}
	case netplanInUse(e):
		return netplanBackend{}
	case networkdInUse(ctx, e):
		return networkdBackend{}
	case dhcpcdInUse(ctx, e):
		return dhcpcdBackend{}
	case ifupdownInUse(ctx, e):
		return ifupdownBackend{}
	}
	return nil
}

// netTarget finds the backend for an interface and reads its settings.
func netTarget(ctx context.Context, e sysEnv, dev string) (netBackend, nmIPv4, string) {
	be := netBackendFor(ctx, e)
	if be == nil {
		_, _, why := nmTarget(ctx, e, dev)
		return nil, nmIPv4{}, why
	}
	if _, isNM := be.(nmBackend); !isNM {
		if why := netStacked(e, dev); why != "" {
			return be, nmIPv4{}, why
		}
	}
	cur, why := be.target(ctx, e, dev)
	return be, cur, why
}

// netStacked says why an interface is not changed when something else is built on it, or it is built on
// something else: a VLAN, bridge, bond or other upper device, or a master it belongs to. Taking such an interface
// down or restarting it removes the routes and addresses of everything on top of it. It reads the kernel's view,
// so it holds whatever the configuration files say. An empty answer means nothing was found.
func netStacked(e sysEnv, dev string) string {
	base := e.fs.path("/sys/class/net/" + dev)
	if ups, _ := filepath.Glob(base + "/upper_*"); len(ups) > 0 {
		return dev + " has " + strings.TrimPrefix(filepath.Base(ups[0]), "upper_") + " built on it (a VLAN, bridge or bond), which would lose its addresses and routes, so it is not changed from here"
	}
	if m, err := os.Readlink(base + "/master"); err == nil {
		return dev + " is a member of " + filepath.Base(m) + " (a bridge or bond), so it is not changed from here"
	}
	if _, err := os.Lstat(base + "/master"); err == nil {
		return dev + " is a member of a bridge or bond, so it is not changed from here"
	}
	if ents, err := os.ReadDir(e.fs.path("/sys/class/net")); err == nil {
		for _, en := range ents {
			if strings.HasPrefix(en.Name(), dev+".") {
				if _, err := strconv.Atoi(strings.TrimPrefix(en.Name(), dev+".")); err == nil {
					return en.Name() + " (a VLAN) is built on " + dev + ", so it is not changed from here"
				}
			}
		}
	}
	return ""
}

// ipLive reads the IPv4 addresses an interface has, from the kernel's view.
func ipLive(ctx context.Context, e sysEnv, dev string) ([]string, error) {
	if !e.has("ip") {
		return nil, fmt.Errorf("the ip tool is not installed, so the interface's addresses cannot be read")
	}
	out, err := e.run(ctx, "ip", "-4", "-o", "addr", "show", "dev", dev)
	if err != nil {
		return nil, fmt.Errorf("ip addr show: %w", err)
	}
	var addrs []string
	for _, l := range strings.Split(string(out), "\n") {
		f := strings.Fields(l)
		for i, w := range f {
			if w == "inet" && i+1 < len(f) {
				addrs = append(addrs, f[i+1])
			}
		}
	}
	return addrs, nil
}

// ---- NetworkManager --------------------------------------------------------

type nmBackend struct{}

func (nmBackend) name() string { return "NetworkManager" }

func (nmBackend) target(ctx context.Context, e sysEnv, dev string) (nmIPv4, string) {
	_, cur, why := nmTarget(ctx, e, dev)
	return cur, why
}

func (nmBackend) set(ctx context.Context, e sysEnv, s *stepper, dev string, cur, next nmIPv4) error {
	conn, err := nmFor(ctx, e, dev)
	if err != nil {
		return err
	}
	return nmSet(ctx, s, conn, cur, next)
}

func (nmBackend) saved(ctx context.Context, e sysEnv, dev string) (nmIPv4, error) {
	conn, err := nmFor(ctx, e, dev)
	if err != nil {
		return nmIPv4{}, err
	}
	return nmReadIPv4(ctx, e, conn.UUID)
}

func (nmBackend) live(ctx context.Context, e sysEnv, dev string) ([]string, error) {
	a, _, err := nmLive(ctx, e, dev)
	return a, err
}

func (nmBackend) steps(dev string) []string {
	return []string{
		"change the connection profile on " + dev + " (NetworkManager)",
		"apply it to the running device without taking the link down",
		"check the node still has the address, and that the controller can reach it to confirm",
	}
}
