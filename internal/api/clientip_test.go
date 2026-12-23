package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/config"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

func clientIPFor(t *testing.T, cfg *config.APIConfig, remote, forwarded string) string {
	t.Helper()
	t.Setenv("PI_CONTROLLER_ENVIRONMENT", "development")
	log := logger.Default()
	db, err := storage.New(&storage.Config{Path: ":memory:", MaxOpenConns: 1, MaxIdleConns: 1, ConnMaxLifetime: "5m", LogLevel: "error"}, log)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	srv := New(cfg, log, db)
	if srv.agentWatcher != nil {
		t.Cleanup(srv.agentWatcher.Close)
	}
	srv.Router().GET("/__ip", func(c *gin.Context) { c.String(http.StatusOK, c.ClientIP()) })
	req := httptest.NewRequest("GET", "/__ip", nil)
	req.RemoteAddr = remote
	if forwarded != "" {
		req.Header.Set("X-Forwarded-For", forwarded)
	}
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	return rec.Body.String()
}

func TestForwardedForIsIgnoredByDefault(t *testing.T) {
	cfg := &config.APIConfig{Host: "localhost", Port: 8080, ReadTimeout: "30s", WriteTimeout: "30s"}
	require.Equal(t, "192.0.2.7", clientIPFor(t, cfg, "192.0.2.7:4000", "127.0.0.1"))
}

func TestForwardedForIsBelievedOnlyFromTrustedProxies(t *testing.T) {
	cfg := &config.APIConfig{Host: "localhost", Port: 8080, ReadTimeout: "30s", WriteTimeout: "30s", TrustedProxies: []string{"10.0.0.0/8"}}
	require.Equal(t, "203.0.113.9", clientIPFor(t, cfg, "10.1.2.3:4000", "203.0.113.9"))
	require.Equal(t, "192.0.2.7", clientIPFor(t, cfg, "192.0.2.7:4000", "203.0.113.9"))
}
