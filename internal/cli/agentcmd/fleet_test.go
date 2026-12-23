package agentcmd

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/ca"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/services"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

// fleetServer serves the two endpoints a node uses to enrol, backed by the real services.
func fleetServer(t *testing.T) (*httptest.Server, *services.FleetEnrolService, *ca.CA) {
	t.Helper()
	dir := t.TempDir()
	db, err := storage.New(&storage.Config{Path: filepath.Join(dir, "pi.db"), MaxOpenConns: 1, MaxIdleConns: 1, ConnMaxLifetime: "5m", LogLevel: "error"}, logger.Default())
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	caSvc := services.NewCAService(db, dir)
	root, err := caSvc.Init("test fleet")
	require.NoError(t, err)
	enrol, err := services.NewFleetEnrolService(db, caSvc)
	require.NoError(t, err)

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/ca/certificate", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(root.CACertPEM()) })
	mux.HandleFunc("/api/v1/fleet/enrol", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ TokenID, CSR, MAC string }
		var raw map[string]string
		_ = json.NewDecoder(r.Body).Decode(&raw)
		req.TokenID, req.CSR, req.MAC = raw["token_id"], raw["csr"], raw["mac"]
		caPEM, certPEM, err := enrol.Redeem(req.TokenID, []byte(req.CSR), req.MAC)
		if err != nil {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"ca": string(caPEM), "cert": string(certPEM)})
	})
	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)
	return srv, enrol, root
}

func TestANodeEnrolsWithAToken(t *testing.T) {
	srv, enrol, root := fleetServer(t)
	tok, err := enrol.CreateToken("pi-04", "10.0.0.4", time.Hour)
	require.NoError(t, err)
	dir := t.TempDir()

	require.NoError(t, enrolNode(srv.URL, root.Fingerprint(), tok.Token, "pi-04", dir))
	for _, f := range []string{"ca.pem", "node.pem"} {
		_, err := os.Stat(filepath.Join(dir, f))
		assert.NoError(t, err, f)
	}

	// The token is single-use.
	assert.Error(t, enrolNode(srv.URL, root.Fingerprint(), tok.Token, "pi-04", t.TempDir()))
}

func TestEnrolmentRefusesTheWrongFingerprintAndTheWrongToken(t *testing.T) {
	srv, enrol, root := fleetServer(t)
	tok, err := enrol.CreateToken("pi-04", "10.0.0.4", time.Hour)
	require.NoError(t, err)

	assert.ErrorContains(t, enrolNode(srv.URL, "00:11", tok.Token, "pi-04", t.TempDir()), "fingerprint")

	bad := tok.Token[:len(tok.Token)-1] + "0"
	if bad == tok.Token {
		bad = tok.Token[:len(tok.Token)-1] + "1"
	}
	assert.Error(t, enrolNode(srv.URL, root.Fingerprint(), bad, "pi-04", t.TempDir()), "a token with the wrong secret proves nothing")
	// The real token still works afterwards: a failed attempt does not burn it.
	assert.NoError(t, enrolNode(srv.URL, root.Fingerprint(), tok.Token, "pi-04", t.TempDir()))
}

func TestATokenIsOnlyGoodForItsNodeId(t *testing.T) {
	srv, enrol, root := fleetServer(t)
	tok, err := enrol.CreateToken("pi-04", "10.0.0.4", time.Hour)
	require.NoError(t, err)
	// The identity comes from the token, so asking as another id gets a certificate that fails the id check.
	assert.ErrorContains(t, enrolNode(srv.URL, root.Fingerprint(), tok.Token, "pi-99", t.TempDir()), "not for node")
}
