package agentcmd

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func fakeControlPlane(t *testing.T, replies ...string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var polls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/join-requests", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":1,"poll_token":"pirp_x","code":"123 456","expires_at":"2030-01-01T00:00:00Z"}`))
	})
	mux.HandleFunc("/api/v1/join-requests/poll", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["poll_token"] != "pirp_x" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		i := int(polls.Add(1)) - 1
		if i >= len(replies) {
			i = len(replies) - 1
		}
		_, _ = w.Write([]byte(replies[i]))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, &polls
}

func TestRequestFlowWaitsThenSavesToken(t *testing.T) {
	pollEvery = time.Millisecond
	srv, polls := fakeControlPlane(t,
		`{"status":"pending"}`, `{"status":"pending"}`,
		`{"status":"approved","node":{"id":7,"name":"pi-ask"},"agent_token":"s3cret"}`)
	tokenFile := filepath.Join(t.TempDir(), "sub", "agent.token")

	err := runRequestFlow(context.Background(), srv.Client(), srv.URL+"/api/v1", map[string]interface{}{"name": "pi-ask"}, tokenFile)
	require.NoError(t, err)
	assert.EqualValues(t, 3, polls.Load())
	b, err := os.ReadFile(tokenFile)
	require.NoError(t, err)
	assert.Equal(t, "s3cret\n", string(b))
	info, _ := os.Stat(tokenFile)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}

func TestRequestFlowOutcomes(t *testing.T) {
	pollEvery = time.Millisecond
	cases := map[string]struct{ reply, wantErr string }{
		"denied":    {`{"status":"denied"}`, "denied"},
		"expired":   {`{"status":"expired"}`, "expired"},
		"collected": {`{"status":"approved","collected":true}`, "already collected"},
		"unknown":   {`{"status":"weird"}`, "unexpected status"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			srv, _ := fakeControlPlane(t, c.reply)
			tokenFile := filepath.Join(t.TempDir(), "agent.token")
			err := runRequestFlow(context.Background(), srv.Client(), srv.URL+"/api/v1", map[string]interface{}{"name": "x"}, tokenFile)
			require.Error(t, err)
			assert.True(t, strings.Contains(err.Error(), c.wantErr), err.Error())
			_, statErr := os.Stat(tokenFile)
			assert.True(t, os.IsNotExist(statErr), "no token file is written")
		})
	}
}

func TestRequestFlowStopsWhenCancelled(t *testing.T) {
	pollEvery = time.Millisecond
	srv, _ := fakeControlPlane(t, `{"status":"pending"}`)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	err := runRequestFlow(ctx, srv.Client(), srv.URL+"/api/v1", map[string]interface{}{"name": "x"}, filepath.Join(t.TempDir(), "t"))
	assert.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestJoinReportsTheAgentCertificateFingerprint(t *testing.T) {
	tokenFile := filepath.Join(t.TempDir(), "agent.token")
	first := map[string]interface{}{}
	require.NoError(t, addAgentFingerprint(first, tokenFile))
	fp, _ := first["agent_cert_fingerprint"].(string)
	assert.Len(t, fp, 64)

	// the certificate is kept, so a later join (or the agent itself) agrees
	again := map[string]interface{}{}
	require.NoError(t, addAgentFingerprint(again, tokenFile))
	assert.Equal(t, fp, again["agent_cert_fingerprint"])
}
