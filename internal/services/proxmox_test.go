package services

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

const (
	testPVEToken  = "pi-controller@pve!map"
	testPVESecret = "11111111-2222-3333-4444-555555555555"
)

// fakePVE answers like a Proxmox host: a token header is required, only GET is
// served, and every request is counted by path.
type fakePVE struct {
	*httptest.Server
	mu     sync.Mutex
	hits   map[string]int
	tokens []string
	other  int32 // requests that were not GET
}

func (f *fakePVE) count(path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hits[path]
}

func (f *fakePVE) total() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.hits {
		n += c
	}
	return n
}

func newFakePVE(t *testing.T) *fakePVE {
	t.Helper()
	f := &fakePVE{hits: map[string]int{}}
	data := map[string]string{
		"/api2/json/cluster/resources": `{"data":[
			{"type":"node","node":"pve1","status":"online","maxcpu":8,"maxmem":34359738368,"id":"node/pve1"},
			{"type":"node","node":"pve2","status":"offline","id":"node/pve2"},
			{"type":"qemu","node":"pve1","vmid":100,"name":"k3s-01","status":"running","maxcpu":4,"maxmem":8589934592,"template":0},
			{"type":"lxc","node":"pve1","vmid":101,"name":"pihole","status":"running","maxcpu":1,"maxmem":536870912},
			{"type":"qemu","node":"pve1","vmid":102,"name":"broken","status":"stopped"},
			{"type":"qemu","node":"pve1","vmid":9000,"name":"template","status":"stopped","template":1},
			{"type":"storage","node":"pve1","storage":"local","status":"available"}]}`,
		"/api2/json/nodes/pve1/network": `{"data":[
			{"iface":"eno1","type":"eth","active":1},
			{"iface":"vmbr0","type":"bridge","active":1,"cidr":"192.168.4.20/24","address":"192.168.4.20","netmask":"255.255.255.0","gateway":"192.168.4.1","bridge_ports":"eno1","bridge_vlan_aware":1},
			{"iface":"vmbr1","type":"bridge","active":"1","bridge_ports":"none"},
			{"iface":"vmbr0.30","type":"vlan","active":1,"vlan-id":"30","cidr":"10.30.0.2/24"}]}`,
		"/api2/json/nodes/pve1/qemu/100/config": `{"data":{"name":"k3s-01","cores":4,"net0":"virtio=BC:24:11:AA:00:01,bridge=vmbr0,firewall=1,tag=20","net1":"e1000=BC:24:11:AA:00:02,bridge=vmbr1"}}`,
		"/api2/json/nodes/pve1/lxc/101/config":  `{"data":{"hostname":"pihole","net0":"name=eth0,bridge=vmbr0,hwaddr=BC:24:11:AA:00:03,ip=192.168.4.31/24,gw=192.168.4.1,type=veth"}}`,
	}
	f.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.hits[r.URL.Path]++
		f.tokens = append(f.tokens, r.Header.Get("Authorization"))
		f.mu.Unlock()
		if r.Method != http.MethodGet {
			atomic.AddInt32(&f.other, 1)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if r.Header.Get("Authorization") != "PVEAPIToken="+testPVEToken+"="+testPVESecret {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		body, ok := data[r.URL.Path]
		switch {
		case r.URL.Path == "/api2/json/nodes/pve1/qemu/102/config":
			w.WriteHeader(http.StatusInternalServerError)
		case !ok:
			w.WriteHeader(http.StatusNotFound)
		default:
			_, _ = w.Write([]byte(body))
		}
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakePVE) fingerprint() string {
	sum := sha256.Sum256(f.Certificate().Raw)
	return hex.EncodeToString(sum[:])
}

func newProxmoxFixture(t *testing.T) *ProxmoxService {
	t.Helper()
	cfg := storage.DefaultConfig()
	cfg.Path = filepath.Join(t.TempDir(), "test.db")
	db, err := storage.New(cfg, logger.Default())
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	svc, err := NewProxmoxService(db)
	require.NoError(t, err)
	return svc
}

func saveFake(t *testing.T, svc *ProxmoxService, f *fakePVE, pin string) {
	t.Helper()
	_, err := svc.Save(ProxmoxSettings{URL: f.URL, TokenID: testPVEToken, Secret: strp(testPVESecret), Fingerprint: strp(pin)})
	require.NoError(t, err)
}

func TestProxmox_AnUntrustedCertificateIsRefusedBeforeTheTokenIsSent(t *testing.T) {
	f := newFakePVE(t)
	svc := newProxmoxFixture(t)
	saveFake(t, svc, f, "")

	_, err := svc.Inventory(context.Background(), true)
	var ce *ProxmoxCertError
	require.ErrorAs(t, err, &ce, "a certificate that chains to nothing this controller trusts is not accepted quietly")
	assert.Equal(t, f.fingerprint(), ce.Fingerprint, "and its fingerprint is handed back so it can be compared")
	assert.False(t, ce.Changed)
	assert.Zero(t, f.total(), "the server saw no request, so no token")
}

func TestProxmox_CheckCertificateShowsTheFingerprintWithoutSendingAnything(t *testing.T) {
	f := newFakePVE(t)
	svc := newProxmoxFixture(t)
	info, err := svc.CheckCertificate(context.Background(), f.URL)
	require.NoError(t, err)
	assert.Equal(t, f.fingerprint(), info.Fingerprint)
	assert.False(t, info.Trusted)
	assert.Zero(t, f.total())

	_, err = svc.CheckCertificate(context.Background(), "http://pve.lan")
	require.ErrorIs(t, err, ErrInvalidInput, "plain http is never offered")
}

func TestProxmox_APinnedCertificateWorksAndAChangedOneIsRefused(t *testing.T) {
	f := newFakePVE(t)
	svc := newProxmoxFixture(t)
	st, err := svc.Save(ProxmoxSettings{URL: f.URL, TokenID: testPVEToken, Secret: strp(testPVESecret), Fingerprint: strp(strings.ToUpper(f.fingerprint()))})
	require.NoError(t, err)
	assert.True(t, st.Pinned)
	assert.Empty(t, st.Warning)

	inv, err := svc.Inventory(context.Background(), true)
	require.NoError(t, err)
	assert.Len(t, inv.Hosts, 2)
	assert.Zero(t, atomic.LoadInt32(&f.other), "only GET is ever sent")

	// The same address now answers with another certificate: refused, token unsent.
	other := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("a request reached a server with another certificate")
	}))
	other.TLS = &tls.Config{Certificates: []tls.Certificate{freshCert(t)}}
	other.StartTLS()
	defer other.Close()
	require.NoError(t, svc.put(settingProxmoxURL, other.URL))
	svc.invalidate()
	_, err = svc.Inventory(context.Background(), true)
	var ce *ProxmoxCertError
	require.ErrorAs(t, err, &ce)
	assert.True(t, ce.Changed)
}

func TestProxmox_SaveChecksInputAndNeverEchoesTheSecret(t *testing.T) {
	f := newFakePVE(t)
	svc := newProxmoxFixture(t)
	for name, in := range map[string]ProxmoxSettings{
		"no address":      {URL: "", TokenID: testPVEToken, Secret: strp(testPVESecret)},
		"plain http":      {URL: "http://pve.lan:8006", TokenID: testPVEToken, Secret: strp(testPVESecret)},
		"a path":          {URL: "https://pve.lan:8006/api2", TokenID: testPVEToken, Secret: strp(testPVESecret)},
		"credentials":     {URL: "https://root:pw@pve.lan", TokenID: testPVEToken, Secret: strp(testPVESecret)},
		"bad token id":    {URL: f.URL, TokenID: "root@pam", Secret: strp(testPVESecret)},
		"bad secret":      {URL: f.URL, TokenID: testPVEToken, Secret: strp("has space")},
		"no secret":       {URL: f.URL, TokenID: testPVEToken},
		"bad fingerprint": {URL: f.URL, TokenID: testPVEToken, Secret: strp(testPVESecret), Fingerprint: strp("abc")},
	} {
		_, err := svc.Save(in)
		assert.ErrorIs(t, err, ErrInvalidInput, name)
	}
	st, err := svc.Status()
	require.NoError(t, err)
	assert.False(t, st.Configured, "a refused save changed nothing")

	saveFake(t, svc, f, f.fingerprint())
	st, err = svc.Status()
	require.NoError(t, err)
	b, _ := json.Marshal(st)
	assert.NotContains(t, string(b), testPVESecret)
	assert.True(t, st.HasSecret)

	raw, _, err := readSetting(svc.db.DB(), settingProxmoxSecret)
	require.NoError(t, err)
	assert.NotContains(t, raw, testPVESecret, "the secret is sealed at rest")
	assert.True(t, strings.HasPrefix(raw, "sealed:"))

	// Another address needs the secret again; it does not follow the old one.
	_, err = svc.Save(ProxmoxSettings{URL: "https://192.168.9.9", TokenID: testPVEToken})
	require.ErrorIs(t, err, ErrInvalidInput)
	st, err = svc.Save(ProxmoxSettings{URL: "192.168.9.9", TokenID: testPVEToken, Secret: strp(testPVESecret)})
	require.NoError(t, err)
	assert.Equal(t, "https://192.168.9.9:8006", st.URL, "the default port is added")
	assert.False(t, st.Pinned, "a pin belongs to the server it was confirmed for")

	require.NoError(t, svc.Forget())
	st, _ = svc.Status()
	assert.False(t, st.Configured)
	assert.False(t, st.HasSecret)
}

func TestProxmox_AWrongTokenIsRejected(t *testing.T) {
	f := newFakePVE(t)
	svc := newProxmoxFixture(t)
	_, err := svc.Save(ProxmoxSettings{URL: f.URL, TokenID: testPVEToken, Secret: strp("99999999-9999-9999-9999-999999999999"), Fingerprint: strp(f.fingerprint())})
	require.NoError(t, err)
	_, err = svc.Inventory(context.Background(), true)
	require.ErrorIs(t, err, ErrProxmoxRejected)
}

func TestProxmox_InventoryReadsHostsGuestsBridgesAndCards(t *testing.T) {
	f := newFakePVE(t)
	svc := newProxmoxFixture(t)
	saveFake(t, svc, f, f.fingerprint())

	inv, err := svc.Inventory(context.Background(), true)
	require.NoError(t, err)
	require.Len(t, inv.Hosts, 2)
	h := inv.Hosts[0]
	assert.Equal(t, "pve1", h.Name)
	assert.Equal(t, "192.168.4.20", h.IP, "the address on the interface with the gateway")
	assert.Equal(t, 8, h.CPUs)
	require.True(t, h.NetworkKnown)
	names := map[string]ProxmoxBridge{}
	for _, b := range h.Bridges {
		names[b.Name] = b
	}
	assert.NotContains(t, names, "eno1", "a bare port is shown by its bridge")
	assert.Equal(t, []string{"eno1"}, names["vmbr0"].Ports)
	assert.True(t, names["vmbr0"].VLANAware)
	assert.Empty(t, names["vmbr1"].Ports, `"none" is not a port`)
	assert.True(t, names["vmbr1"].Active, "numbers sent as strings are read")
	assert.Equal(t, 30, names["vmbr0.30"].VLANID)
	assert.False(t, inv.Hosts[1].NetworkKnown, "an offline host is not asked")
	assert.Zero(t, f.count("/api2/json/nodes/pve2/network"))

	g := map[int]ProxmoxGuest{}
	for _, x := range inv.Guests {
		g[x.VMID] = x
	}
	require.Len(t, g, 4)
	assert.Equal(t, "vm", g[100].Kind)
	assert.Equal(t, "ct", g[101].Kind)
	require.Len(t, g[100].NICs, 2)
	assert.Equal(t, ProxmoxNIC{Name: "net0", Model: "virtio", MAC: "bc:24:11:aa:00:01", Bridge: "vmbr0", VLAN: 20}, g[100].NICs[0])
	assert.Equal(t, "e1000", g[100].NICs[1].Model)
	require.Len(t, g[101].NICs, 1)
	assert.Equal(t, "192.168.4.31", g[101].NICs[0].IP)
	assert.Equal(t, "bc:24:11:aa:00:03", g[101].NICs[0].MAC)
	assert.True(t, g[9000].Template)
	assert.Zero(t, f.count("/api2/json/nodes/pve1/qemu/9000/config"), "a template's cards are not read")
	assert.False(t, g[102].NICsKnown, "a guest whose configuration cannot be read is marked unknown, not fatal")
	assert.True(t, inv.Truncated, "and the map says some cards are missing")
	assert.Equal(t, "2 hosts, 2 virtual machines, 1 containers", inv.Describe(), "templates are not counted")
}

func TestProxmox_RequestsStayCheap(t *testing.T) {
	f := newFakePVE(t)
	svc := newProxmoxFixture(t)
	saveFake(t, svc, f, f.fingerprint())

	_, err := svc.Inventory(context.Background(), true)
	require.NoError(t, err)
	first := f.total()

	_, err = svc.Inventory(context.Background(), false)
	require.NoError(t, err)
	assert.Equal(t, first, f.total(), "a second look inside the list window makes no request")

	// After the list window only the list is read again: cards and bridges are reused.
	svc.mu.Lock()
	svc.cacheAt = time.Now().Add(-time.Minute)
	svc.mu.Unlock()
	before := f.count("/api2/json/cluster/resources")
	cfg100 := f.count("/api2/json/nodes/pve1/qemu/100/config")
	_, err = svc.Inventory(context.Background(), false)
	require.NoError(t, err)
	assert.Equal(t, before+1, f.count("/api2/json/cluster/resources"))
	assert.Equal(t, cfg100, f.count("/api2/json/nodes/pve1/qemu/100/config"), "guest cards are kept for minutes, not seconds")
	assert.Equal(t, 1, f.count("/api2/json/nodes/pve1/network"))

	// A changed connection forgets what was read for the old one.
	require.NoError(t, svc.Forget())
	_, err = svc.Inventory(context.Background(), true)
	require.ErrorIs(t, err, ErrNotFound)
}

func TestParseProxmoxNIC(t *testing.T) {
	n := parseProxmoxNIC("net0", "virtio=BC:24:11:00:00:01,bridge=vmbr0,tag=20,firewall=1,rate=10")
	assert.Equal(t, ProxmoxNIC{Name: "net0", Model: "virtio", MAC: "bc:24:11:00:00:01", Bridge: "vmbr0", VLAN: 20}, n)
	n = parseProxmoxNIC("net1", "name=eth0,bridge=vmbr2,hwaddr=BC:24:11:00:00:02,ip=dhcp,type=veth")
	assert.Empty(t, n.IP, "dhcp is not an address")
	assert.Equal(t, "bc:24:11:00:00:02", n.MAC)
	n = parseProxmoxNIC("net2", "model=virtio,macaddr=BC:24:11:00:00:03,bridge=vmbr0")
	assert.Equal(t, "bc:24:11:00:00:03", n.MAC)
	assert.Empty(t, parseProxmoxNIC("net3", "garbage").MAC)
}
