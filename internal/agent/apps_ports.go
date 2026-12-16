package agent

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// k3sHostPorts are the host ports K3s takes on a node it is installed on. The
// ingress (Traefik, through the service load balancer) holds 80 and 443 on
// every node through iptables rules, so they do not show up as listening
// sockets and a container asking for them fails or breaks the ingress.
var k3sHostPorts = map[int]string{
	80:    "the K3s ingress (Traefik)",
	443:   "the K3s ingress (Traefik)",
	2379:  "K3s etcd",
	2380:  "K3s etcd",
	6443:  "the Kubernetes API",
	10250: "the kubelet",
}

const (
	portProbeTimeout = 5 * time.Second
	// suggestStart is where the search for a free port begins. 8080 is the
	// conventional alternative HTTP port and is easy to remember.
	suggestStart = 8080
	suggestSpan  = 100
)

// checkPort refuses a main port the node already uses and says which free
// port to try instead.
func (m *AppManager) checkPort(spec *appSpec, port int) error {
	if port == 0 {
		return nil
	}
	if why := m.portTaken(port); why != "" {
		msg := fmt.Sprintf("%s %d is already used by %s on this node", spec.port, port, why)
		if free := m.suggestPort(port); free != 0 {
			msg += fmt.Sprintf("; try %d", free)
		}
		return fmt.Errorf("%s", msg)
	}
	return nil
}

// portTaken says what holds a host port, or returns "" when it looks free.
func (m *AppManager) portTaken(port int) string {
	if m.k3sInstalled() {
		if who, ok := k3sHostPorts[port]; ok {
			return who
		}
	}
	if m.listening()[port] {
		return "another program"
	}
	return ""
}

func (m *AppManager) k3sInstalled() bool {
	if m.k3sBinary == "" {
		return false
	}
	_, err := os.Stat(m.k3sBinary)
	return err == nil
}

// listening returns the TCP ports with a listening socket. When `ss` is not
// available it returns nothing, and Docker's own error covers that case.
func (m *AppManager) listening() map[int]bool {
	ctx, cancel := context.WithTimeout(context.Background(), portProbeTimeout)
	defer cancel()
	out, err := m.runner.Run(ctx, nil, "ss", "-H", "-ltn")
	if err != nil {
		return nil
	}
	ports := map[int]bool{}
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}
		local := fields[3] // address:port, [::]:port or *:port
		if i := strings.LastIndex(local, ":"); i >= 0 {
			if p, err := strconv.Atoi(local[i+1:]); err == nil {
				ports[p] = true
			}
		}
	}
	return ports
}

// suggestPort finds a free port at or above 8080, or 0 when none is found.
func (m *AppManager) suggestPort(taken int) int {
	used := m.listening()
	start := suggestStart
	if taken >= suggestStart {
		start = taken + 1
	}
	for p := start; p < start+suggestSpan && p <= 65535; p++ {
		if p == 53 || used[p] {
			continue
		}
		if _, reserved := k3sHostPorts[p]; reserved && m.k3sInstalled() {
			continue
		}
		return p
	}
	return 0
}
