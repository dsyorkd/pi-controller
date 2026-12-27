//go:build e2e

package e2e

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// keysetOf reads the generations a member holds, without printing a secret: the numbers, how many, and which seals.
type keysetSummary struct {
	Current int
	Count   int
	Secret  string
}

func readKeyset(t *testing.T, n *fleetNode) keysetSummary {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(n.dir, "fleet.secret.keys"))
	if os.IsNotExist(err) {
		return keysetSummary{Count: 1}
	}
	require.NoError(t, err)
	var f struct {
		Current int `json:"current"`
		Keys    []struct {
			N      int    `json:"n"`
			Secret string `json:"secret"`
		} `json:"keys"`
	}
	require.NoError(t, json.Unmarshal(raw, &f))
	out := keysetSummary{Current: f.Current, Count: len(f.Keys)}
	for _, k := range f.Keys {
		if k.N == f.Current {
			out.Secret = k.Secret
		}
	}
	return out
}

// secretCmd runs `pi fleet secret ...` against a node, signed in as the admin.
func (f *realFleet) secretCmd(n *fleetNode, args ...string) (string, error) {
	full := append([]string{"fleet", "secret"}, args...)
	full = append(full, "-c", n.cfgPath, "--url", n.url(""), "--cert", f.certFile, "--user", "admin")
	cmd := exec.Command(f.piBin, full...)
	cmd.Env = append(os.Environ(), "PI_CONTROLLER_PASSWORD="+f.password)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// copyDir copies a node's folder, as a backup taken from the disk would.
func copyDir(t *testing.T, from, to string) {
	t.Helper()
	out, err := exec.Command("cp", "-a", from, to).CombinedOutput()
	require.NoError(t, err, string(out))
}

// The fleet secret is changed on three real processes through the signed-in command, nobody copies a file, and the
// fleet keeps working, also after everything restarts. A member that comes back from a backup taken before the change
// is told how to get the new secret.
func TestTheFleetSecretChangesOnThreeRealProcesses(t *testing.T) {
	f := startRealFleet(t)
	a, b, c := f.nodes[0], f.nodes[1], f.nodes[2]
	f.writeUser(b, "before-change")
	for _, n := range f.nodes {
		f.seen(n, "before-change")
	}
	oldKeys := readKeyset(t, a)
	require.Equal(t, 1, oldKeys.Count)

	// A backup of the third member, taken before the change.
	c.stop()
	backup := c.dir + ".backup"
	copyDir(t, c.dir, backup)
	c.start()
	c.waitReady(90 * time.Second)

	// Without a sign-in nothing is revealed, and a plain address is refused before a password is asked for.
	plain := exec.Command(f.piBin, "fleet", "secret", "export", "-c", a.cfgPath, "--url", "http://"+a.ip, "--user", "admin")
	plain.Env = append(os.Environ(), "PI_CONTROLLER_PASSWORD="+f.password)
	refused, err := plain.CombinedOutput()
	require.Error(t, err)
	assert.Contains(t, string(refused), "https://")

	out, rerr := f.secretCmd(a, "rotate")
	err = rerr
	require.NoError(t, err, out)
	require.Eventually(t, func() bool {
		out, err := f.secretCmd(a, "rotation", "status")
		return err == nil && strings.Contains(out, "No change of the fleet secret is running")
	}, 3*time.Minute, 2*time.Second, "the change finishes\n%s\n%s", a.tail(), b.tail())

	for _, n := range f.nodes {
		k := readKeyset(t, n)
		assert.Equal(t, 1, k.Count, "%s holds one generation after the change", n.id)
		assert.NotEqual(t, oldKeys.Secret, k.Secret, "%s switched to a new secret", n.id)
		assert.Equal(t, readKeyset(t, a).Secret, k.Secret, "%s and the first node hold the same secret", n.id)
	}

	// The fleet keeps working, also through each node and after everything is stopped and started again.
	f.writeUser(c, "after-change")
	for _, n := range f.nodes {
		f.seen(n, "after-change")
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
	f.tokens = map[*fleetNode]string{}
	f.writeUser(a, "after-restart")
	for _, n := range f.nodes {
		f.seen(n, "after-restart")
		f.seen(n, "before-change")
	}

	// The export needs the sign-in, gives the new secret and leaves a line in the audit file, never the secret.
	secret, err := f.secretCmd(a, "export")
	require.NoError(t, err, secret)
	assert.Equal(t, readKeyset(t, a).Secret != "", strings.TrimSpace(secret) != "")
	audit, err := os.ReadFile(filepath.Join(a.dir, "data", "fleet-secret-audit.log"))
	require.NoError(t, err)
	assert.Contains(t, string(audit), "export generation=1")
	assert.Contains(t, string(audit), "by=admin admin")
	assert.NotContains(t, string(audit), strings.TrimSpace(secret))

	// The third member comes back from the backup it had before the change: it holds only the old secret.
	c.stop()
	require.NoError(t, os.RemoveAll(c.dir))
	require.NoError(t, os.Rename(backup, c.dir))
	require.NoError(t, os.Remove(c.log))
	c.start()
	require.Eventually(t, func() bool { return c.logHas("fleet secret export") }, 90*time.Second, time.Second,
		"the member that holds only the old secret is told to get the new one with `fleet secret export`\n%s", c.tail())
	assert.NotContains(t, c.tail(), strings.TrimSpace(secret), "the log never holds a secret")
}

// A member that is locked out of a change is cut off first, stays on the old secret, and never sees what is written
// afterwards, while the other two carry on.
func TestAMemberLockedOutOfTheChangeStaysOnTheOldSecret(t *testing.T) {
	f := startRealFleet(t)
	a, b, c := f.nodes[0], f.nodes[1], f.nodes[2]
	f.writeUser(b, "before-lockout")
	for _, n := range f.nodes {
		f.seen(n, "before-lockout")
	}
	oldKeys := readKeyset(t, c)

	c.stop() // the lost node
	out, err := f.secretCmd(a, "rotate", "--revoke", c.id)
	require.NoError(t, err, out)
	require.Eventually(t, func() bool {
		out, err := f.secretCmd(a, "rotation", "status")
		return err == nil && strings.Contains(out, "No change of the fleet secret is running")
	}, 3*time.Minute, 2*time.Second, "the change finishes without the member that was cut off\n%s\n%s", a.tail(), b.tail())

	assert.NotEqual(t, oldKeys.Secret, readKeyset(t, a).Secret, "the first node switched")
	assert.Equal(t, readKeyset(t, a).Secret, readKeyset(t, b).Secret, "the second node holds the same new secret")
	assert.Equal(t, oldKeys, readKeyset(t, c), "the member that was cut off never got the new secret")

	f.writeUser(b, "after-lockout")
	f.seen(a, "after-lockout")

	// It comes back with everything it had: it must not see what was written after it was cut off.
	c.start()
	time.Sleep(20 * time.Second)
	code, raw := c.call("POST", "/api/v1/auth/login", "", map[string]string{"username": "admin", "password": f.password})
	t.Logf("a sign-in on the cut-off member answers %d", code)
	if code == 200 {
		var out struct {
			AccessToken string `json:"access_token"`
		}
		require.NoError(t, json.Unmarshal(raw, &out))
		assert.False(t, c.usernames(out.AccessToken)["after-lockout"], "the member that was cut off sees what was written after")
	}
	assert.NotContains(t, c.tail(), "after-lockout")
}
