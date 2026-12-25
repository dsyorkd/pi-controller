package handlers

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/logger"
)

func installTestServer(t *testing.T, dir string) *httptest.Server {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/download/:name", NewInstallHandler(dir, logger.Default()).Binary)
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	return srv
}

func sumOf(b string) string {
	h := sha256.Sum256([]byte(b))
	return hex.EncodeToString(h[:])
}

func fetch(t *testing.T, url string) (int, string, http.Header) {
	t.Helper()
	resp, err := http.Get(url)
	require.NoError(t, err)
	defer resp.Body.Close()
	buf := make([]byte, 4096)
	n, _ := resp.Body.Read(buf)
	return resp.StatusCode, string(buf[:n]), resp.Header
}

func TestBinaryWithoutASumsFileIsServedWithItsDigest(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "pi-linux-arm64"), []byte("BINARY"), 0o755))
	srv := installTestServer(t, dir)

	code, body, hdr := fetch(t, srv.URL+"/download/pi-linux-arm64")
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, "BINARY", body)
	assert.Equal(t, sumOf("BINARY"), hdr.Get(DigestHeader))

	code, body, _ = fetch(t, srv.URL+"/download/pi-linux-arm64.sha256")
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, sumOf("BINARY")+"  pi-linux-arm64\n", body)
}

func TestBinaryMatchingTheSumsFileIsServed(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "pi-linux-arm64"), []byte("BINARY"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "SHA256SUMS"),
		[]byte("# from the release\n"+sumOf("BINARY")+"  pi-linux-arm64\n"+sumOf("OTHER")+" *pi-linux-amd64\n"), 0o644))
	srv := installTestServer(t, dir)

	code, body, _ := fetch(t, srv.URL+"/download/pi-linux-arm64")
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, "BINARY", body)
}

func TestBinaryNotMatchingTheSumsFileIsRefused(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pi-linux-arm64")
	require.NoError(t, os.WriteFile(path, []byte("BINARY"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "SHA256SUMS"), []byte(sumOf("BINARY")+"  pi-linux-arm64\n"), 0o644))
	srv := installTestServer(t, dir)

	// The file changes after the list was made: the controller notices (a new size or time) and refuses.
	require.NoError(t, os.WriteFile(path, []byte("TAMPERED BINARY"), 0o755))
	for _, name := range []string{"pi-linux-arm64", "pi-linux-arm64.sha256"} {
		code, body, hdr := fetch(t, srv.URL+"/download/"+name)
		assert.Equal(t, http.StatusInternalServerError, code, name)
		assert.Contains(t, body, "does not match SHA256SUMS", name)
		assert.Contains(t, body, "was not served", name)
		assert.NotContains(t, body, "TAMPERED BINARY", name)
		assert.Empty(t, hdr.Get(DigestHeader), name)
	}
}

func TestBinaryMissingFromTheSumsFileIsRefused(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "pi-linux-arm64"), []byte("BINARY"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "SHA256SUMS"), []byte(sumOf("X")+"  pi-linux-amd64\n"), 0o644))
	srv := installTestServer(t, dir)

	code, body, _ := fetch(t, srv.URL+"/download/pi-linux-arm64")
	assert.Equal(t, http.StatusInternalServerError, code)
	assert.Contains(t, body, "has no entry for pi-linux-arm64")
}

func TestBinaryWithAnUnreadableSumsFileIsRefused(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "pi-linux-arm64"), []byte("BINARY"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "SHA256SUMS"), []byte("not a checksum line\n"), 0o644))
	srv := installTestServer(t, dir)

	code, body, _ := fetch(t, srv.URL+"/download/pi-linux-arm64")
	assert.Equal(t, http.StatusInternalServerError, code)
	assert.Contains(t, body, "could not read SHA256SUMS")
}

func TestBinaryNamesAreFixed(t *testing.T) {
	srv := installTestServer(t, t.TempDir())
	for _, name := range []string{"../etc/passwd", "pi-linux-mips", "SHA256SUMS", "pi-linux-arm64.sha256.sha256"} {
		code, _, _ := fetch(t, srv.URL+"/download/"+name)
		assert.Equal(t, http.StatusNotFound, code, name)
	}
}
