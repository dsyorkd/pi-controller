//go:build e2e

package e2e

import (
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	failoverNamespace = "pi-failover-lab"
	failoverAddr      = "127.0.0.1:8088"
)

// The Kubernetes failover lab on the page builds this manifest. The file is a copy of what the page makes with its
// defaults (kubes-aura keeps a test that fails when the page's output changes), so the real cluster is asked for what
// the page really builds: the pods must start as an ordinary user with every capability dropped and a read-only root,
// and the load balancer must answer on every node's address, here the one node of this cluster.
func (e *env) failoverLab(t *testing.T) {
	manifest, err := os.ReadFile("testdata/failover-lab.manifest.yaml")
	require.NoError(t, err)
	rec := e.apply(string(manifest))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	t.Cleanup(func() { e.do("DELETE", "/k8s/namespaces/"+failoverNamespace, nil) })

	ready := func() int {
		n := 0
		for _, p := range e.list("/k8s/pods?namespace=" + failoverNamespace) {
			if p["status"] == "Running" && p["ready"] == "1/1" {
				n++
			}
		}
		return n
	}
	e.eventually("three whoami copies ready", 4*time.Minute, func() bool { return ready() == 3 })

	var addr string
	for _, s := range e.list("/k8s/services?namespace=" + failoverNamespace) {
		if s["name"] == "whoami" && s["type"] == "LoadBalancer" {
			addr = failoverAddr
		}
	}
	require.NotEmpty(t, addr, "the whoami LoadBalancer service")

	var body string
	e.eventually("the lab answers on the node's address", 3*time.Minute, func() bool {
		resp, err := http.Get("http://" + addr + "/") //nolint:noctx // a short-lived probe of a test cluster
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		body = string(b)
		return resp.StatusCode == http.StatusOK
	})
	assert.True(t, strings.Contains(body, "Hostname: whoami-"), "each answer names the copy that served it: %q", body)
}
