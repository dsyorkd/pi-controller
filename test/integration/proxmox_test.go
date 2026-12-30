package integration

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/api"
	"github.com/dsyorkd/pi-controller/internal/config"
	"github.com/dsyorkd/pi-controller/internal/models"
	pb "github.com/dsyorkd/pi-controller/proto"
)

const (
	pveToken  = "pi-controller@pve!map"
	pveSecret = "11111111-2222-3333-4444-555555555555"
)

func TestProxmoxOverREST(t *testing.T) {
	db, log := newTestDB(t)
	lan := &pb.GetNetworkInfoResponse{
		DefaultGateway: "10.5.0.1", DefaultGatewayInterface: "eth0",
		Interfaces: []*pb.NetworkInterfaceInfo{{Name: "eth0", Mac: "bc:24:11:aa:00:01", Up: true, Kind: "physical", Addresses: []string{"10.5.0.10/24"}}},
	}
	srv := api.New(&config.APIConfig{Host: "localhost", Port: 8080, ReadTimeout: "30s", WriteTimeout: "30s"},
		log, db, api.WithNetworkAgent(fakeNetworkAgent{byIP: map[string]*pb.GetNetworkInfoResponse{"10.5.0.10": lan}}))
	require.NoError(t, db.DB().Create(&models.Node{Name: "k3s-01", IPAddress: "10.5.0.10", MACAddress: "02:00:00:00:05:01", AgentToken: "a"}).Error)

	pve := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "PVEAPIToken="+pveToken+"="+pveSecret {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api2/json/cluster/resources":
			_, _ = w.Write([]byte(`{"data":[{"type":"node","node":"pve1","status":"online","maxcpu":8},{"type":"qemu","node":"pve1","vmid":100,"name":"k3s-01","status":"running"}]}`))
		case "/api2/json/nodes/pve1/network":
			_, _ = w.Write([]byte(`{"data":[{"iface":"vmbr0","type":"bridge","active":1,"cidr":"10.5.0.2/24","gateway":"10.5.0.1","bridge_ports":"eno1"}]}`))
		case "/api2/json/nodes/pve1/qemu/100/config":
			_, _ = w.Write([]byte(`{"data":{"net0":"virtio=BC:24:11:AA:00:01,bridge=vmbr0"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer pve.Close()
	sum := sha256.Sum256(pve.Certificate().Raw)
	fp := hex.EncodeToString(sum[:])
	base := "/api/v1/network/integrations/proxmox"

	rec := doJSON(srv, "GET", base, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `"configured":false`)

	// Look at the certificate first; nothing secret is sent.
	rec = doJSON(srv, "POST", base+"/certificate", map[string]any{"url": pve.URL})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), fp)
	assert.Contains(t, rec.Body.String(), `"trusted":false`)
	assert.Equal(t, http.StatusBadRequest, doJSON(srv, "POST", base+"/certificate", map[string]any{"url": "http://pve.lan"}).Code)

	// Saved without trusting the certificate: the test says so and shows the fingerprint.
	rec = doJSON(srv, "PUT", base, map[string]any{"url": pve.URL, "token_id": pveToken, "secret": pveSecret})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), pveSecret)
	rec = doJSON(srv, "POST", base+"/test", nil)
	assert.Equal(t, http.StatusBadGateway, rec.Code)
	assert.Contains(t, rec.Body.String(), `"certificate":true`)
	assert.Contains(t, rec.Body.String(), fp)

	// Trusting it knowingly, by its fingerprint.
	rec = doJSON(srv, "PUT", base, map[string]any{"url": pve.URL, "token_id": pveToken, "fingerprint": fp})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"pinned":true`)
	rec = doJSON(srv, "POST", base+"/test", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"hosts":1`)

	// The guest that is a fleet node is tied to it on the map.
	rec = doJSON(srv, "GET", "/api/v1/network/map", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var m struct {
		Proxmox struct {
			Connected bool `json:"connected"`
		} `json:"proxmox"`
		Hypervisors []struct {
			Name   string `json:"name"`
			IP     string `json:"ip"`
			Guests []struct {
				VMID   int    `json:"vmid"`
				Match  string `json:"match"`
				NodeID uint   `json:"node_id"`
				NICs   []struct {
					Segment string `json:"segment"`
				} `json:"nics"`
			} `json:"guests"`
		} `json:"hypervisors"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &m))
	assert.True(t, m.Proxmox.Connected)
	require.Len(t, m.Hypervisors, 1)
	assert.Equal(t, "10.5.0.2", m.Hypervisors[0].IP)
	require.Len(t, m.Hypervisors[0].Guests, 1)
	g := m.Hypervisors[0].Guests[0]
	assert.Equal(t, "mac", g.Match)
	assert.NotZero(t, g.NodeID)
	require.Len(t, g.NICs, 1)
	assert.Equal(t, "10.5.0.0/24", g.NICs[0].Segment)

	assert.Equal(t, http.StatusNoContent, doJSON(srv, "DELETE", base, nil).Code)
	rec = doJSON(srv, "GET", base, nil)
	assert.Contains(t, rec.Body.String(), `"has_secret":false`)
}
