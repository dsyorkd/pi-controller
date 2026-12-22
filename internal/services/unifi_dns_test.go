package services

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeUnifiDNS serves the DNS policy endpoints of UniFi's integration API.
type fakeUnifiDNS struct {
	mu       sync.Mutex
	policies []map[string]any
	next     int
}

func (f *fakeUnifiDNS) server(t *testing.T, key string) *httptest.Server {
	t.Helper()
	base := "/proxy/network/integration/v1/sites"
	mux := http.NewServeMux()
	mux.HandleFunc(base, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"offset": 0, "limit": 200, "count": 1, "totalCount": 1, "data": []map[string]any{{"id": "s-1", "name": "Default"}}})
	})
	mux.HandleFunc(base+"/s-1/dns/policies", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.Method == http.MethodPost {
			var p map[string]any
			_ = json.NewDecoder(r.Body).Decode(&p)
			f.next++
			p["id"] = "p" + string(rune('0'+f.next))
			f.policies = append(f.policies, p)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(p)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"offset": 0, "limit": 200, "count": len(f.policies), "totalCount": len(f.policies), "data": f.policies})
	})
	mux.HandleFunc(base+"/s-1/dns/policies/", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		id := r.URL.Path[len(base+"/s-1/dns/policies/"):]
		for i, p := range f.policies {
			if p["id"] == id {
				f.policies = append(f.policies[:i], f.policies[i+1:]...)
				w.WriteHeader(http.StatusOK)
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
	})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-KEY") != key {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestUnifiDNSForwards_NeedAllowChangesAndAreIdempotent(t *testing.T) {
	f := &fakeUnifiDNS{policies: []map[string]any{
		{"id": "x", "type": "A_RECORD", "enabled": true, "domain": "fleet.home.arpa"},
		{"id": "y", "type": "FORWARD_DOMAIN", "enabled": true, "domain": "other.example", "ipAddress": "1.1.1.1"},
	}}
	srv := f.server(t, "k")
	svc, _ := newUnifiFixture(t)
	_, err := svc.Save(UnifiSettings{URL: srv.URL, APIKey: strp("k"), InsecureTLS: true})
	require.NoError(t, err)
	ctx := context.Background()

	_, err = svc.EnsureDNSForwards(ctx, "fleet.home.arpa", []string{"192.168.4.12"})
	assert.ErrorIs(t, err, ErrUnifiChangesOff, "writes are refused until allowed")
	assert.Len(t, f.policies, 2)

	yes := true
	_, err = svc.Save(UnifiSettings{URL: srv.URL, AllowChanges: &yes, InsecureTLS: true})
	require.NoError(t, err)

	added, err := svc.EnsureDNSForwards(ctx, "fleet.home.arpa", []string{"192.168.4.12", "192.168.4.13"})
	require.NoError(t, err)
	assert.Len(t, added, 2)
	assert.Equal(t, "FORWARD_DOMAIN", f.policies[2]["type"])
	assert.Equal(t, "192.168.4.12", f.policies[2]["ipAddress"])

	added, err = svc.EnsureDNSForwards(ctx, "fleet.home.arpa", []string{"192.168.4.12", "192.168.4.14"})
	require.NoError(t, err)
	assert.Len(t, added, 1, "only the missing forwarder is added")

	got, err := svc.DNSForwards(ctx, "fleet.home.arpa")
	require.NoError(t, err)
	assert.Len(t, got, 3, "other domains and record types are ignored")

	n, err := svc.RemoveDNSForwards(ctx, "fleet.home.arpa")
	require.NoError(t, err)
	assert.Equal(t, 3, n)
	assert.Len(t, f.policies, 2, "unrelated policies stay")
}

func TestUnifiDNSForwards_RejectsBadAddress(t *testing.T) {
	f := &fakeUnifiDNS{}
	srv := f.server(t, "k")
	svc, _ := newUnifiFixture(t)
	yes := true
	_, err := svc.Save(UnifiSettings{URL: srv.URL, APIKey: strp("k"), InsecureTLS: true, AllowChanges: &yes})
	require.NoError(t, err)
	_, err = svc.EnsureDNSForwards(context.Background(), "fleet.home.arpa", []string{"not-an-ip"})
	assert.ErrorIs(t, err, ErrInvalidInput)
}

func TestDNSSDSettings(t *testing.T) {
	_, db := newUnifiFixture(t)
	svc := NewDNSSDService(db)
	got, err := svc.Get()
	require.NoError(t, err)
	assert.Equal(t, DNSSDSettings{}, got)

	saved, err := svc.Set(DNSSDSettings{Domain: " Fleet.Home.Arpa. ", Serve: true})
	require.NoError(t, err)
	assert.Equal(t, DNSSDSettings{Domain: "fleet.home.arpa", Serve: true}, saved)
	got, _ = svc.Get()
	assert.Equal(t, saved, got)

	for _, bad := range []string{"", "fleet", "lab.local", "bad domain.lab", "-x.lab", "a..b"} {
		_, err := svc.Set(DNSSDSettings{Domain: bad})
		assert.ErrorIs(t, err, ErrInvalidInput, bad)
	}
}
