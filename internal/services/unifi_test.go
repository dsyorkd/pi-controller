package services

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

// fakeUnifi serves the shapes of UniFi's integration API: sites, then devices
// split over two pages, then networks. It counts requests to test caching.
func fakeUnifi(t *testing.T, key string, hits *int32) *httptest.Server {
	t.Helper()
	wrap := func(offset, total int, rows ...map[string]any) []byte {
		b, err := json.Marshal(map[string]any{"offset": offset, "limit": 200, "count": len(rows), "totalCount": total, "data": rows})
		require.NoError(t, err)
		return b
	}
	mux := http.NewServeMux()
	p := "/proxy/network/integration/v1/sites"
	mux.HandleFunc(p, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(wrap(0, 2, map[string]any{"id": "s-other", "name": "Cabin"}, map[string]any{"id": "s-1", "name": "Default"}))
	})
	mux.HandleFunc(p+"/s-1/devices", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("offset") == "0" {
			_, _ = w.Write(wrap(0, 3,
				map[string]any{"id": "d1", "name": "Dream Machine", "model": "UDM-Pro", "macAddress": "aa:bb:cc:00:00:01", "ipAddress": "192.168.4.1", "state": "ONLINE", "features": []string{"switching", "accessPoint"}},
				map[string]any{"id": "d2", "name": "Rack switch", "model": "USW-24-PoE", "macAddress": "aa:bb:cc:00:00:02", "ipAddress": "192.168.4.2", "state": "ONLINE", "features": []string{"switching"}},
			))
			return
		}
		_, _ = w.Write(wrap(2, 3, map[string]any{"id": "d3", "name": "Office AP", "model": "U6-Pro", "macAddress": "aa:bb:cc:00:00:03", "ipAddress": "192.168.4.3", "state": "OFFLINE", "features": []string{"accessPoint"}}))
	})
	mux.HandleFunc(p+"/s-1/networks", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(wrap(0, 2,
			map[string]any{"id": "n1", "name": "Default", "vlanId": 1, "management": "GATEWAY", "enabled": true},
			map[string]any{"id": "n2", "name": "IoT", "vlanId": 20, "management": "GATEWAY", "enabled": true},
		))
	})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits != nil {
			atomic.AddInt32(hits, 1)
		}
		if r.Header.Get("X-API-KEY") != key {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newUnifiFixture(t *testing.T) (*UnifiService, *storage.Database) {
	t.Helper()
	cfg := storage.DefaultConfig()
	cfg.Path = filepath.Join(t.TempDir(), "test.db")
	db, err := storage.New(cfg, logger.Default())
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	svc, err := NewUnifiService(db)
	require.NoError(t, err)
	return svc, db
}

func strp(s string) *string { return &s }

func TestUnifi_InventoryReadsEveryPageAndClassifies(t *testing.T) {
	var hits int32
	srv := fakeUnifi(t, "k-123", &hits)
	svc, _ := newUnifiFixture(t)
	_, err := svc.Save(UnifiSettings{URL: srv.URL, APIKey: strp("k-123"), InsecureTLS: true})
	require.NoError(t, err)

	inv, err := svc.Inventory(context.Background(), false)
	require.NoError(t, err)
	assert.Equal(t, "Default", inv.Site, "prefers the site named Default")
	require.Len(t, inv.Devices, 3, "both pages are read")
	kinds := map[string]string{}
	for _, d := range inv.Devices {
		kinds[d.ID] = d.Kind
	}
	assert.Equal(t, map[string]string{"d1": "router", "d2": "switch", "d3": "ap"}, kinds)
	require.Len(t, inv.Networks, 2)
	assert.Equal(t, 20, inv.Networks[1].VLANID)

	before := atomic.LoadInt32(&hits)
	_, err = svc.Inventory(context.Background(), false)
	require.NoError(t, err)
	assert.Equal(t, before, atomic.LoadInt32(&hits), "second read is cached")
	_, err = svc.Inventory(context.Background(), true)
	require.NoError(t, err)
	assert.Greater(t, atomic.LoadInt32(&hits), before, "force bypasses the cache")
}

func TestUnifi_WrongKeyIsRejected(t *testing.T) {
	srv := fakeUnifi(t, "right", nil)
	svc, _ := newUnifiFixture(t)
	_, err := svc.Save(UnifiSettings{URL: srv.URL, APIKey: strp("wrong"), InsecureTLS: true})
	require.NoError(t, err)
	_, err = svc.Inventory(context.Background(), true)
	assert.ErrorIs(t, err, ErrUnifiRejected)
}

func TestUnifi_SelfSignedNeedsOptIn(t *testing.T) {
	srv := fakeUnifi(t, "k", nil)
	svc, _ := newUnifiFixture(t)
	_, err := svc.Save(UnifiSettings{URL: srv.URL, APIKey: strp("k"), InsecureTLS: false})
	require.NoError(t, err)
	_, err = svc.Inventory(context.Background(), true)
	assert.ErrorIs(t, err, ErrUnifiUnreachable)
}

func TestUnifi_KeyIsEncryptedAndNeverReturned(t *testing.T) {
	svc, db := newUnifiFixture(t)
	st, err := svc.Save(UnifiSettings{URL: "192.168.4.1", APIKey: strp("super-secret-key")})
	require.NoError(t, err)
	assert.True(t, st.Configured)
	assert.True(t, st.HasKey)
	assert.Equal(t, "https://192.168.4.1", st.URL, "scheme defaults to https")
	out, err := json.Marshal(st)
	require.NoError(t, err)
	assert.NotContains(t, string(out), "super-secret-key")

	var row models.Setting
	require.NoError(t, db.DB().Where("key = ?", settingUnifiKey).First(&row).Error)
	assert.True(t, strings.HasPrefix(row.Value, "enc:v1:"))
	assert.NotContains(t, row.Value, "super-secret-key")

	// Saving without a key keeps the old one; forgetting removes everything.
	st, err = svc.Save(UnifiSettings{URL: "https://192.168.4.1", InsecureTLS: true})
	require.NoError(t, err)
	assert.True(t, st.HasKey)
	assert.True(t, st.InsecureTLS)
	require.NoError(t, svc.Forget())
	st, err = svc.Status()
	require.NoError(t, err)
	assert.False(t, st.Configured)
	assert.False(t, st.HasKey)
}

func TestUnifi_RejectsBadInput(t *testing.T) {
	svc, _ := newUnifiFixture(t)
	for _, in := range []UnifiSettings{
		{URL: "", APIKey: strp("k")},
		{URL: "https://user:pw@host", APIKey: strp("k")},
		{URL: "https://host/some/path", APIKey: strp("k")},
		{URL: "ftp://host", APIKey: strp("k")},
		{URL: "https://host", APIKey: strp("  ")},
		{URL: "https://host", APIKey: strp("a\nb")},
	} {
		_, err := svc.Save(in)
		assert.ErrorIs(t, err, ErrInvalidInput, "%+v", in)
	}
	_, err := svc.Inventory(context.Background(), true)
	assert.True(t, IsNotFound(err), "not configured")
}

func TestApplyUnifi_UpgradesGatewayAddsDevicesAndNamesSegments(t *testing.T) {
	m := &NetworkMap{
		Segments: []NetworkSegment{{ID: "192.168.4.0/24", Kind: "lan", CIDR: "192.168.4.0/24", Gateway: "192.168.4.1"}, {ID: "10.0.20.0/24", Kind: "vlan", CIDR: "10.0.20.0/24", VLANID: 20}},
		Devices:  []NetworkDevice{{ID: "gw-192.168.4.1", Kind: "router", Name: "Gateway", IP: "192.168.4.1"}},
		Links:    []NetworkLink{{From: "device:gw-192.168.4.1", To: "192.168.4.0/24"}},
	}
	inv := &UnifiInventory{
		Site: "Default",
		Devices: []UnifiDevice{
			{ID: "d1", Name: "Dream Machine", Model: "UDM-Pro", MAC: "aa", IP: "192.168.4.1", State: "ONLINE", Kind: "router"},
			{ID: "d2", Name: "Rack switch", Model: "USW", IP: "192.168.4.2", Kind: "switch"},
		},
		Networks: []UnifiNetwork{{Name: "Default", VLANID: 1}, {Name: "IoT", VLANID: 20}},
	}
	ApplyUnifi(m, inv)

	assert.True(t, m.Unifi.Connected)
	require.Len(t, m.Devices, 2)
	byID := map[string]NetworkDevice{}
	for _, d := range m.Devices {
		byID[d.ID] = d
	}
	gw := byID["gw-192.168.4.1"]
	assert.Equal(t, "Dream Machine", gw.Name)
	assert.Equal(t, "unifi", gw.Source)
	assert.Equal(t, "UDM-Pro", gw.Model)
	sw := byID["unifi-d2"]
	assert.Equal(t, "switch", sw.Kind)
	assert.Contains(t, m.Links, NetworkLink{From: "device:unifi-d2", To: "192.168.4.0/24"})
	assert.Equal(t, "Default", m.Segments[0].Name)
	assert.Equal(t, "IoT", m.Segments[1].Name)
}
