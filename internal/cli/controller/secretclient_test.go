package controller

import (
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/config"
)

// serverCertFile writes the test server's certificate where the client expects the API certificate.
func serverCertFile(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "server.crt")
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	require.NoError(t, os.WriteFile(path, pemBytes, 0o600))
	return path
}

func exportServer(t *testing.T, seenAuth *string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/auth/login", func(w http.ResponseWriter, r *http.Request) {
		var in map[string]string
		_ = json.NewDecoder(r.Body).Decode(&in)
		if in["username"] != "alice" || in["password"] != "right-password" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"access_token": "tok-1"})
	})
	mux.HandleFunc("/api/v1/fleet/secret/export", func(w http.ResponseWriter, r *http.Request) {
		*seenAuth = r.Header.Get("Authorization")
		_ = json.NewEncoder(w).Encode(map[string]any{"secret": "the-exported-secret", "generation": 1})
	})
	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestTheClientSignsInAndAsksTheControllerOverTheCertificateItWasGiven(t *testing.T) {
	var seen string
	srv := exportServer(t, &seen)
	a, err := newSecretAPI(&config.Config{}, srv.URL, serverCertFile(t, srv))
	require.NoError(t, err)
	t.Setenv(passwordEnv, "right-password")
	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	require.NoError(t, a.signIn(cmd, "alice"))

	var out struct{ Secret string }
	require.NoError(t, a.do(t.Context(), http.MethodPost, "/api/v1/fleet/secret/export", struct{}{}, &out))
	assert.Equal(t, "Bearer tok-1", seen)
	assert.Equal(t, "the-exported-secret", out.Secret)
}

func TestAWrongPasswordGetsNoSecret(t *testing.T) {
	var seen string
	srv := exportServer(t, &seen)
	a, err := newSecretAPI(&config.Config{}, srv.URL, serverCertFile(t, srv))
	require.NoError(t, err)
	t.Setenv(passwordEnv, "wrong-password")
	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	require.Error(t, a.signIn(cmd, "alice"))
	assert.Empty(t, seen, "the export was never asked for")
}

func TestTheClientRefusesAControllerThatShowsAnotherCertificate(t *testing.T) {
	var seen string
	srv := exportServer(t, &seen)
	other := exportServer(t, &seen)
	a, err := newSecretAPI(&config.Config{}, srv.URL, serverCertFile(t, other))
	require.NoError(t, err)
	err = a.do(t.Context(), http.MethodPost, "/api/v1/auth/login", map[string]string{"username": "alice", "password": "x"}, nil)
	require.Error(t, err, "a different certificate than the one given is not trusted")
}

func TestTheClientRefusesAnAddressThatIsNotHTTPSBeforeAnyPasswordIsAsked(t *testing.T) {
	var seen string
	srv := exportServer(t, &seen)
	cert := serverCertFile(t, srv)
	for _, bad := range []string{"http://127.0.0.1:8080", "HTTP://127.0.0.1:8080", "ftp://127.0.0.1", "127.0.0.1:8080", "//127.0.0.1:8080", "https://", "https:///x", ":8080"} {
		_, err := newSecretAPI(&config.Config{}, bad, cert)
		require.Error(t, err, bad)
		assert.Contains(t, err.Error(), "https://", bad)
	}
	_, err := newSecretAPI(&config.Config{}, srv.URL, cert)
	require.NoError(t, err, "an https address is accepted")
}

func TestRemoveListsWhatToRenewForACompromisedNode(t *testing.T) {
	mux := http.NewServeMux()
	var gotPath string
	mux.HandleFunc("/api/v1/auth/login", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"access_token": "tok-1"})
	})
	mux.HandleFunc("/api/v1/fleet/voters/", func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.RequestURI()
		_, _ = w.Write([]byte(`{"removed":"pi-lost","revoked_certificates":2,"not_clean_until":[` +
			`{"what":"Change the fleet secret","how":"pi fleet secret rotate","available":true},` +
			`{"what":"Replace the root","available":false},` +
			`{"what":"Replace the CA root","how":"pi ca replace start --stolen","available":false,"limit":"A fleet that shares the root cannot do this yet."}]}`))
	})
	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)
	cfgFile := filepath.Join(t.TempDir(), "c.yaml")
	require.NoError(t, os.WriteFile(cfgFile, []byte("app: {data_dir: "+t.TempDir()+"}\n"), 0o600))
	old := configFile
	configFile = cfgFile
	t.Cleanup(func() { configFile = old })
	t.Setenv(passwordEnv, "right-password")

	cmd := NewRemoveCommand()
	var out strings.Builder
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"pi-lost", "--compromised", "--url", srv.URL, "--cert", serverCertFile(t, srv)})
	cmd.SetContext(t.Context())
	require.NoError(t, cmd.Execute())
	assert.Equal(t, "/api/v1/fleet/voters/pi-lost?compromised=true", gotPath)
	assert.Contains(t, out.String(), "revoked 2 certificate")
	assert.Contains(t, out.String(), "run: pi fleet secret rotate")
	assert.Contains(t, out.String(), "(no command for this yet)")
	assert.Contains(t, out.String(), "run: pi ca replace start --stolen")
	assert.Contains(t, out.String(), "note: A fleet that shares the root cannot do this yet.")
}

func TestAddingAndRemovingAHolderGoThroughTheAdminRoutes(t *testing.T) {
	var calls []string
	var body map[string]string
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/auth/login", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"access_token": "tok-1"})
	})
	mux.HandleFunc("/api/v1/fleet/ca/holders", func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		_ = json.NewDecoder(r.Body).Decode(&body)
		_, _ = w.Write([]byte(`{"holders":["pi-a","pi-b"],"warnings":[]}`))
	})
	mux.HandleFunc("/api/v1/fleet/ca/holders/", func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		_, _ = w.Write([]byte(`{"holders":["pi-a"],"warnings":["only one holder"]}`))
	})
	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)
	cfgFile := filepath.Join(t.TempDir(), "c.yaml")
	require.NoError(t, os.WriteFile(cfgFile, []byte("app: {data_dir: "+t.TempDir()+"}\n"), 0o600))
	old := configFile
	configFile = cfgFile
	t.Cleanup(func() { configFile = old })
	t.Setenv(passwordEnv, "right-password")
	cert := serverCertFile(t, srv)

	run := func(args ...string) string {
		cmd := NewHoldersCommand()
		var out strings.Builder
		cmd.SetOut(&out)
		cmd.SetArgs(append(args, "--url", srv.URL, "--cert", cert))
		cmd.SetContext(t.Context())
		require.NoError(t, cmd.Execute())
		return out.String()
	}
	out := run("add", "pi-b", "--fingerprint", "aa:bb")
	assert.Contains(t, out, "pi-a, pi-b")
	assert.Equal(t, map[string]string{"id": "pi-b", "fingerprint": "aa:bb"}, body)
	out = run("remove", "pi-b")
	assert.Contains(t, out, "WARNING: only one holder")
	assert.Equal(t, []string{"POST /api/v1/fleet/ca/holders", "DELETE /api/v1/fleet/ca/holders/pi-b"}, calls)

	cmd := NewHoldersCommand()
	cmd.SetArgs([]string{"add", "pi-b"})
	cmd.SetContext(t.Context())
	assert.ErrorContains(t, cmd.Execute(), "--fingerprint")
}

func TestTheKeysCommandsAskForTheSigningKeyAndGoThroughTheAdminRoutes(t *testing.T) {
	var calls []string
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/auth/login", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"access_token": "tok-1"})
	})
	keysHandler := func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		calls = append(calls, strings.TrimSpace(r.Method+" "+r.URL.Path+" "+strings.TrimSpace(string(body))))
		_, _ = w.Write([]byte(`{"running":true,"phase":"prepare","members":["a","b"],"late":["b"],"old_key_until":"the switch (members); everyone has to sign in again once the change is over","age_seconds":3}`))
	}
	mux.HandleFunc("/api/v1/fleet/keys/signing", keysHandler)
	mux.HandleFunc("/api/v1/fleet/keys/stored", keysHandler)
	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)
	cfgFile := filepath.Join(t.TempDir(), "c.yaml")
	require.NoError(t, os.WriteFile(cfgFile, []byte("app: {data_dir: "+t.TempDir()+"}\n"), 0o600))
	old := configFile
	configFile = cfgFile
	t.Cleanup(func() { configFile = old })
	t.Setenv(passwordEnv, "right-password")

	run := func(args ...string) (string, error) {
		cmd := NewKeysCommand()
		var out strings.Builder
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(append(args, "--url", srv.URL, "--cert", serverCertFile(t, srv)))
		cmd.SetContext(t.Context())
		err := cmd.Execute()
		return out.String(), err
	}

	_, err := run("rotate")
	require.Error(t, err, "which key has to be named")
	assert.Empty(t, calls, "nothing was sent")

	out, err := run("rotate", "--signing", "--now")
	require.NoError(t, err)
	assert.Equal(t, []string{`POST /api/v1/fleet/keys/signing {"now":true}`}, calls)
	assert.Contains(t, out, "the switch")
	assert.Contains(t, out, "Waiting for: b")

	_, err = run("status", "--signing")
	require.NoError(t, err)
	_, err = run("abort", "--signing")
	require.NoError(t, err)
	assert.Equal(t, []string{`GET /api/v1/fleet/keys/signing`, `DELETE /api/v1/fleet/keys/signing`}, calls[1:])

	calls = nil
	out, err = run("status")
	require.NoError(t, err)
	assert.Equal(t, []string{`GET /api/v1/fleet/keys/signing`, `GET /api/v1/fleet/keys/stored`}, calls, "without a key named both are shown")
	assert.Contains(t, out, "stored-secrets")

	calls = nil
	_, err = run("rotate", "--stored")
	require.NoError(t, err)
	_, err = run("rotate", "--stored", "--now")
	require.Error(t, err, "--now is for the sign-in key")
	_, err = run("abort")
	require.Error(t, err, "abort has to name its key")
	_, err = run("rotate", "--signing", "--stored")
	require.Error(t, err, "one key at a time")
	assert.Equal(t, []string{`POST /api/v1/fleet/keys/stored {"now":false}`}, calls)
}

func TestThePinsCommandsShowAndRequire(t *testing.T) {
	var calls []string
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/fleet/pins", func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		_, _ = w.Write([]byte(`{"pinned":[{"id":"a","fingerprint":"aa:bb:cc:dd:ee:ff:00:11","by":"self","since":"2026-12-27T07:00:00Z"}],"missing":["b"],"required":false}`))
	})
	mux.HandleFunc("/api/v1/fleet/pins/require", func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		_, _ = w.Write([]byte(`{"pinned":[{"id":"a","fingerprint":"aa:bb:cc:dd:ee:ff:00:11","by":"self","since":"2026-12-27T07:00:00Z"},{"id":"b","fingerprint":"11:22:33:44:55:66:77:88","by":"enrol","since":"2026-12-27T07:00:00Z"}],"missing":[],"required":true}`))
	})
	srv := adminCLIServer(t, mux)
	run := func(args ...string) string {
		cmd := NewPinsCommand()
		var out strings.Builder
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(append(args, "--url", srv.URL, "--cert", serverCertFile(t, srv)))
		cmd.SetContext(t.Context())
		require.NoError(t, cmd.Execute())
		return out.String()
	}
	out := run("status")
	assert.Contains(t, out, "Members without one: b")
	assert.Contains(t, out, "aa:bb:cc:dd:ee:ff:00:11  self", "the fingerprint and how the pin was made are shown")
	assert.Contains(t, out, "not required yet")
	out = run("require")
	assert.Contains(t, out, "are required")
	assert.Equal(t, []string{"GET /api/v1/fleet/pins", "POST /api/v1/fleet/pins/require"}, calls)
}

// adminCLIServer serves mux over TLS with a sign-in route and points the command line at a throwaway config, so a
// command can be run against it.
func adminCLIServer(t *testing.T, mux *http.ServeMux) *httptest.Server {
	t.Helper()
	mux.HandleFunc("/api/v1/auth/login", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"access_token": "tok-1"})
	})
	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)
	cfgFile := filepath.Join(t.TempDir(), "c.yaml")
	require.NoError(t, os.WriteFile(cfgFile, []byte("app: {data_dir: "+t.TempDir()+"}\n"), 0o600))
	old := configFile
	configFile = cfgFile
	t.Cleanup(func() { configFile = old })
	t.Setenv(passwordEnv, "right-password")
	return srv
}
