//go:build e2e

package e2e

import (
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// keysCmd runs `pi fleet keys ...` against a node, signed in as the admin.
func (f *realFleet) keysCmd(n *fleetNode, args ...string) (string, error) {
	full := append([]string{"fleet", "keys"}, args...)
	full = append(full, "-c", n.cfgPath, "--url", n.url(""), "--cert", f.certFile, "--user", "admin")
	cmd := exec.Command(f.piBin, full...)
	cmd.Env = append(os.Environ(), "PI_CONTROLLER_PASSWORD="+f.password)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func signingKeyOf(t *testing.T, n *fleetNode) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(n.dir, "data", "jwt.secret"))
	require.NoError(t, err)
	return string(raw)
}

// accepted says whether a node lets this token in.
func accepted(n *fleetNode, token string) bool { return answerTo(n, token) == http.StatusOK }

// answerTo is the status a node gives this token. 503 means the node is still catching up with the fleet, which says
// nothing about the token.
func answerTo(n *fleetNode, token string) int {
	code, _ := n.call(http.MethodGet, "/api/v1/users", token, nil)
	return code
}

// waitAccepts waits for a node to let a token in, and says what the node last answered when it never does.
func waitAccepts(t *testing.T, n *fleetNode, token string) {
	t.Helper()
	code := answerTo(n, token)
	for deadline := time.Now().Add(time.Minute); code != http.StatusOK && time.Now().Before(deadline); {
		time.Sleep(500 * time.Millisecond)
		code = answerTo(n, token)
	}
	require.Equal(t, http.StatusOK, code, "%s accepts a sign-in made on another node\n%s", n.id, n.tail())
}

// holdsOnlyTheNewKey says whether every node has the same key, which is not old, has no extra key file and refuses the
// token made under the old key.
func holdsOnlyTheNewKey(t *testing.T, f *realFleet, oldKey, oldToken string) bool {
	for _, n := range f.nodes {
		_, err := os.Stat(filepath.Join(n.dir, "data", "jwt.secret.next"))
		if accepted(n, oldToken) || !os.IsNotExist(err) || signingKeyOf(t, n) == oldKey {
			return false
		}
	}
	return true
}

func assertOnlyTheNewKey(t *testing.T, f *realFleet, stage, oldKey, oldToken string) {
	t.Helper()
	newKey := signingKeyOf(t, f.nodes[0])
	assert.NotEqual(t, oldKey, newKey, "%s: the key changed", stage)
	for _, n := range f.nodes {
		assert.Equal(t, newKey, signingKeyOf(t, n), "%s: %s holds the new key", stage, n.id)
		_, err := os.Stat(filepath.Join(n.dir, "data", "jwt.secret.next"))
		assert.True(t, os.IsNotExist(err), "%s: %s keeps no extra key file", stage, n.id)
		assert.False(t, accepted(n, oldToken), "%s: %s refuses a token under the retired key", stage, n.id)
	}
}

// The sign-in key is changed on three real processes through the signed-in command. The key file is the same new key
// on every node, a token made under the old key is refused everywhere afterwards, a new sign-in works on every node,
// and all of it still holds after every process is stopped and started again.
func TestTheSigningKeyChangesOnThreeRealProcesses(t *testing.T) {
	f := startRealFleet(t)
	a := f.nodes[0]
	for _, n := range f.nodes {
		f.tokenOf(n)
	}
	oldKey, old := signingKeyOf(t, a), f.tokens[f.nodes[1]]
	for _, n := range f.nodes {
		require.Equal(t, oldKey, signingKeyOf(t, n), "%s starts on the fleet's key", n.id)
		waitAccepts(t, n, old)
	}

	out, err := f.keysCmd(a, "rotate", "--signing")
	require.NoError(t, err, out)
	require.Eventually(t, func() bool {
		out, err := f.keysCmd(a, "status")
		return err == nil && strings.Contains(out, "No change of the sign-in key is running")
	}, 3*time.Minute, 2*time.Second, "the change finishes\n%s\n%s", a.tail(), f.nodes[1].tail())
	// Each node tidies up on its next tick after the change is over.
	require.Eventually(t, func() bool { return holdsOnlyTheNewKey(t, f, oldKey, old) }, time.Minute, time.Second,
		"every node holds the new key alone once the change is over")
	assertOnlyTheNewKey(t, f, "after the change", oldKey, old)

	f.tokens = map[*fleetNode]string{}
	fresh := f.tokenOf(f.nodes[2])
	for _, n := range f.nodes {
		assert.True(t, accepted(n, fresh), "%s accepts a sign-in made on another node under the new key", n.id)
	}

	for _, n := range f.nodes {
		n.stop()
	}
	for _, n := range f.nodes {
		n.start()
	}
	for _, n := range f.nodes {
		n.waitReady(120 * time.Second)
	}
	for _, n := range f.nodes {
		n := n
		require.Eventually(t, func() bool { return accepted(n, fresh) }, 30*time.Second, 500*time.Millisecond,
			"%s still accepts a sign-in made before the restart", n.id)
	}
	assertOnlyTheNewKey(t, f, "after a restart", oldKey, old)
}
