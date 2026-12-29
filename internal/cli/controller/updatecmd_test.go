package controller

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type updateServer struct {
	mu    sync.Mutex
	calls []string
	posts map[string]map[string]any
}

func newUpdateServer(t *testing.T) (*httptest.Server, *updateServer) {
	t.Helper()
	us := &updateServer{posts: map[string]map[string]any{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/auth/login", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"access_token": "tok"})
	})
	mux.HandleFunc("/api/v1/updates/", func(w http.ResponseWriter, r *http.Request) {
		us.mu.Lock()
		defer us.mu.Unlock()
		us.calls = append(us.calls, r.Method+" "+r.URL.Path)
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodPost {
			var b map[string]any
			_ = json.NewDecoder(r.Body).Decode(&b)
			us.posts[r.URL.Path] = b
		}
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/cluster-rollback"):
			_ = json.NewEncoder(w).Encode(clusterRollbackPlan{
				Cluster: "lab", Restore: "s1", SnapshotUnix: 1700000000, SnapshotTime: "2023-11-14T22:13:20Z", AgeSeconds: 90,
				TypeToConfirm: "lab", Version: "v1.34.13+k3s1", Servers: []string{"s1", "s2", "s3"}, Workers: []string{"w1"},
				Warnings: []string{"everything changed since the snapshot is lost", "the API is down meanwhile"},
			})
		case strings.HasSuffix(r.URL.Path, "/cancel"):
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":"Conflict","message":"nothing to cancel"}`))
		default:
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"id":"r1"}`))
		}
	})
	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)
	return srv, us
}

func runUpdate(t *testing.T, srv *httptest.Server, stdin string, args ...string) (string, error) {
	t.Helper()
	t.Setenv(passwordEnv, "pw")
	root := &cobra.Command{Use: "pi"}
	root.AddCommand(NewUpdateCommand())
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetIn(strings.NewReader(stdin))
	cfgFile := serverCertFile(t, srv)
	root.SetArgs(append([]string{"update"}, append(args, "--url", srv.URL, "--cert", cfgFile)...))
	err := root.ExecuteContext(t.Context())
	return out.String(), err
}

func TestUpdateStartSendsTheChoicesAndPostMethodsHitTheirRoutes(t *testing.T) {
	srv, us := newUpdateServer(t)
	_, err := runUpdate(t, srv, "", "start", "lab", "--allow-minor-k3s")
	require.NoError(t, err)
	assert.Equal(t, true, us.posts["/api/v1/updates/rollouts"]["allow_minor_k3s"])
	assert.Equal(t, "lab", us.posts["/api/v1/updates/rollouts"]["cluster"])
	for _, verb := range []string{"pause", "resume", "abort", "skip"} {
		_, err := runUpdate(t, srv, "", verb, "r1")
		require.NoError(t, err)
		assert.Contains(t, us.calls, "POST /api/v1/updates/rollouts/r1/"+verb)
	}
	_, err = runUpdate(t, srv, "", "rollback", "r1", "n1", "--confirm")
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"node": "n1", "confirm": true}, us.posts["/api/v1/updates/rollouts/r1/rollback"])
}

func TestClusterRollbackStartShowsWhatIsLostAndNeedsTheClusterName(t *testing.T) {
	srv, us := newUpdateServer(t)
	out, err := runUpdate(t, srv, "wrong\n", "cluster-rollback", "start", "r1")
	require.Error(t, err)
	assert.Contains(t, out, "2023-11-14T22:13:20Z")
	assert.Contains(t, out, "everything changed since the snapshot is lost")
	assert.Contains(t, out, "the API is down meanwhile")
	assert.NotContains(t, us.calls, "POST /api/v1/updates/rollouts/r1/cluster-rollback", "nothing is sent for a wrong name")

	_, err = runUpdate(t, srv, "", "cluster-rollback", "start", "r1")
	require.Error(t, err, "no input is no confirmation")
	assert.NotContains(t, us.calls, "POST /api/v1/updates/rollouts/r1/cluster-rollback")

	_, err = runUpdate(t, srv, "lab\n", "cluster-rollback", "start", "r1")
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"cluster": "lab", "snapshot_unix": float64(1700000000)}, us.posts["/api/v1/updates/rollouts/r1/cluster-rollback"])
}

func TestClusterRollbackPlanChangesNothingAndCancelShowsTheRefusal(t *testing.T) {
	srv, us := newUpdateServer(t)
	out, err := runUpdate(t, srv, "", "cluster-rollback", "plan", "r1")
	require.NoError(t, err)
	assert.Contains(t, out, "v1.34.13+k3s1")
	assert.Len(t, us.posts, 0)
	_, err = runUpdate(t, srv, "", "cluster-rollback", "cancel", "r1")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "nothing to cancel")
}
