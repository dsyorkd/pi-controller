package integration

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/api"
	"github.com/dsyorkd/pi-controller/internal/config"
)

func TestUnifiSettingsOverREST(t *testing.T) {
	db, log := newTestDB(t)
	srv := api.New(&config.APIConfig{Host: "localhost", Port: 8080, ReadTimeout: "30s", WriteTimeout: "30s"}, log, db)

	console := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-KEY") != "good-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/proxy/network/integration/v1/sites":
			_, _ = w.Write([]byte(`{"offset":0,"limit":200,"count":1,"totalCount":1,"data":[{"id":"s1","name":"Default"}]}`))
		case "/proxy/network/integration/v1/sites/s1/devices":
			_, _ = w.Write([]byte(`{"offset":0,"limit":200,"count":1,"totalCount":1,"data":[{"id":"d1","name":"UDM","model":"UDM-Pro","ipAddress":"192.168.4.1","features":["switching"]}]}`))
		default:
			_, _ = w.Write([]byte(`{"offset":0,"limit":200,"count":0,"totalCount":0,"data":[]}`))
		}
	}))
	defer console.Close()

	// Nothing saved yet.
	rec := doJSON(srv, "GET", "/api/v1/network/integrations/unifi", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `"configured":false`)

	// Bad input is a 400; a good save never echoes the key.
	assert.Equal(t, http.StatusBadRequest, doJSON(srv, "PUT", "/api/v1/network/integrations/unifi", map[string]any{"url": "", "api_key": "x"}).Code)
	rec = doJSON(srv, "PUT", "/api/v1/network/integrations/unifi", map[string]any{"url": console.URL, "api_key": "bad-key", "insecure_tls": true})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), "bad-key")

	rec = doJSON(srv, "POST", "/api/v1/network/integrations/unifi/test", nil)
	assert.Equal(t, http.StatusBadGateway, rec.Code)
	assert.Contains(t, rec.Body.String(), "rejected the API key")

	rec = doJSON(srv, "PUT", "/api/v1/network/integrations/unifi", map[string]any{"url": console.URL, "api_key": "good-key", "insecure_tls": true})
	require.Equal(t, http.StatusOK, rec.Code)
	rec = doJSON(srv, "POST", "/api/v1/network/integrations/unifi/test", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"devices":1`)

	rec = doJSON(srv, "GET", "/api/v1/network/integrations/unifi", nil)
	assert.Contains(t, rec.Body.String(), `"has_key":true`)
	assert.NotContains(t, rec.Body.String(), "good-key")

	assert.Equal(t, http.StatusNoContent, doJSON(srv, "DELETE", "/api/v1/network/integrations/unifi", nil).Code)
	rec = doJSON(srv, "GET", "/api/v1/network/integrations/unifi", nil)
	assert.Contains(t, rec.Body.String(), `"has_key":false`)
}
