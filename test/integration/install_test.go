package integration

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInstallCommandAndDownloads(t *testing.T) {
	srv := newAuthServer(t)
	admin := login(t, srv)

	// The installer is public
	script := getWithToken(srv, "/install.sh", "")
	require.Equal(t, http.StatusOK, script.Code)
	assert.True(t, strings.HasPrefix(script.Body.String(), "#!/bin/sh"))

	// Only known binary names are served
	for _, path := range []string{"/download/pi-linux-mips", "/download/passwd", "/download/pi-linux-arm64"} {
		assert.Equal(t, http.StatusNotFound, getWithToken(srv, path, "").Code, path)
	}

	// The command is built from the address the admin used
	create := func(host, body string) (command, warning string) {
		req, err := http.NewRequest("POST", "/api/v1/join-tokens", strings.NewReader(body))
		require.NoError(t, err)
		req.Host = host
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+admin.AccessToken)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)
		require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
		var out struct {
			Token   string            `json:"token"`
			Command string            `json:"install_command"`
			Warning string            `json:"install_warning"`
			Files   map[string]string `json:"boot_files"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		require.NotEmpty(t, out.Token)
		if out.Command != "" {
			assert.Contains(t, out.Command, out.Token)
			assert.Contains(t, out.Files["pi-join.conf"], "token="+out.Token)
			assert.Contains(t, out.Files["pi-join.sh"], "pi-join")
			assert.Contains(t, out.Files["pi-join.conf"], "insecure=true")
		} else {
			assert.Empty(t, out.Files)
		}
		return out.Command, out.Warning
	}

	// No command over plain http unless the admin asks for one
	command, warning := create("cp.lan:8080", "{}")
	assert.Empty(t, command)
	assert.Contains(t, warning, "not using TLS")

	command, warning = create("cp.lan:8080", `{"insecure":true,"node_name":"rack-1"}`)
	assert.Contains(t, command, "'http://cp.lan:8080/install.sh' | sudo sh")
	assert.Contains(t, warning, "not using TLS")

	_, warning = create("localhost:8080", `{"insecure":true}`)
	assert.Contains(t, warning, "localhost")

	// A Host header that would break out of the shell command is not used
	command, warning = create("cp;reboot", `{"insecure":true}`)
	assert.Empty(t, command)
	assert.NotEmpty(t, warning)
}
