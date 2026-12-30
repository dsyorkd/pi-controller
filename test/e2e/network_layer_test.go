//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/models"
	pb "github.com/dsyorkd/pi-controller/proto"
)

// noNetworkAgent stands in for node agents on the map: the cluster layer comes
// from Kubernetes itself, so no node needs to answer.
type noNetworkAgent struct{}

func (noNetworkAgent) NetworkInfo(context.Context, *models.Node) (*pb.GetNetworkInfoResponse, error) {
	return &pb.GetNetworkInfoResponse{}, nil
}

type mapCluster struct {
	Name      string `json:"name"`
	Reachable bool   `json:"reachable"`
	Error     string `json:"error"`
	Nodes     []struct {
		Ready    bool     `json:"ready"`
		PodCIDRs []string `json:"pod_cidrs"`
		Pods     int      `json:"pods"`
	} `json:"nodes"`
	Exposed []struct {
		Name, Namespace, Type string
	} `json:"exposed"`
	Ingresses []struct {
		Name, Namespace string
		Hosts, Services []string
	} `json:"ingresses"`
	PolicyCount int      `json:"policy_count"`
	Denies      []string `json:"denies_by_default"`
}

func (e *env) mapCluster() *mapCluster {
	req := httptest.NewRequest("GET", "/api/v1/network/map", nil)
	req.RemoteAddr = nextClientAddr()
	rec := httptest.NewRecorder()
	e.srv.Router().ServeHTTP(rec, req)
	require.Equal(e.t, http.StatusOK, rec.Code, rec.Body.String())
	var m struct {
		Clusters []mapCluster `json:"clusters"`
	}
	require.NoError(e.t, json.Unmarshal(rec.Body.Bytes(), &m))
	for i := range m.Clusters {
		if m.Clusters[i].Name == "e2e" {
			return &m.Clusters[i]
		}
	}
	return nil
}

func (c *mapCluster) exposes(ns, name string) bool {
	for _, s := range c.Exposed {
		if s.Namespace == ns && s.Name == name {
			return true
		}
	}
	return false
}

func (c *mapCluster) routes(ns, name string) bool {
	for _, g := range c.Ingresses {
		if g.Namespace == ns && g.Name == name {
			return true
		}
	}
	return false
}

// networkLayer makes a service and an ingress in the real cluster and checks
// that the network map shows them, with the node's pod range, and stops
// showing them once the namespace is deleted.
func (e *env) networkLayer(t *testing.T) {
	const ns = "pi-netmap"
	manifest := "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: " + ns + "\n  labels:\n    pi-controller.io/project: netmap\n---\n" +
		"apiVersion: v1\nkind: Service\nmetadata:\n  name: shop\n  namespace: " + ns + "\nspec:\n  type: NodePort\n  selector: {app: shop}\n  ports:\n    - port: 80\n      targetPort: 80\n---\n" +
		"apiVersion: networking.k8s.io/v1\nkind: Ingress\nmetadata:\n  name: shop\n  namespace: " + ns + "\nspec:\n  rules:\n    - host: shop.e2e.test\n      http:\n        paths:\n          - path: /\n            pathType: Prefix\n            backend:\n              service:\n                name: shop\n                port: {number: 80}\n---\n" +
		"apiVersion: networking.k8s.io/v1\nkind: NetworkPolicy\nmetadata:\n  name: default-deny\n  namespace: " + ns + "\nspec:\n  podSelector: {}\n  policyTypes: [Ingress]\n"
	require.Equal(t, http.StatusOK, e.apply(manifest).Code)

	e.eventually("the map shows the service and the ingress", 2*time.Minute, func() bool {
		c := e.mapCluster()
		return c != nil && c.exposes(ns, "shop") && c.routes(ns, "shop")
	})
	c := e.mapCluster()
	require.NotNil(t, c)
	assert.True(t, c.Reachable, c.Error)
	require.NotEmpty(t, c.Nodes)
	assert.True(t, c.Nodes[0].Ready)
	assert.Contains(t, c.Denies, ns, "the default-deny policy shows up")
	assert.NotEmpty(t, c.Nodes[0].PodCIDRs, "K3s gives each node a pod range")
	assert.Positive(t, c.Nodes[0].Pods, "CoreDNS and friends run on the node")
	for _, g := range c.Ingresses {
		if g.Namespace == ns {
			assert.Equal(t, []string{"shop.e2e.test"}, g.Hosts)
			assert.Equal(t, []string{"shop"}, g.Services)
		}
	}

	require.Equal(t, http.StatusAccepted, e.do("DELETE", "/k8s/namespaces/"+ns, nil).Code)
	e.eventually("the map stops showing them", 3*time.Minute, func() bool {
		c := e.mapCluster()
		return c != nil && !c.exposes(ns, "shop") && !c.routes(ns, "shop")
	})
}
