package agent

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// Runs the SSH view against a real sshd in a throw-away container: PI_SSH_REAL=1. The container has a
// user "alice" (in sudo or wheel) with one key, a user "bob" with none, and a drop-in that turns passwords off.
func TestRealSSHView(t *testing.T) {
	if os.Getenv("PI_SSH_REAL") != "1" {
		t.Skip("runs only inside a container with sshd (PI_SSH_REAL=1)")
	}
	r := collectSSH(context.Background(), realSysEnv())
	require.True(t, r.Installed)
	t.Logf("service=%s/%s ports=%v dropins=%v valid=%v selinux=%q", r.Service, r.ServiceState, r.Ports, r.DropinsRead, r.ConfigValid, r.Selinux)
	for _, s := range r.Settings {
		t.Logf("setting %s=%s (%s) %s", s.Name, s.Value, s.Source, s.Note)
	}
	for _, u := range r.Users {
		t.Logf("user %s sudo=%v allowed=%v pw=%s keys=%d warn=%v", u.Name, u.Sudo, u.Allowed, u.PasswordAuth, len(u.Keys), u.Warnings)
	}
	t.Logf("warnings: %v", r.Warnings)
	assert.True(t, r.SettingsKnown)
	assert.True(t, r.ConfigValid, r.ConfigError)
	assert.True(t, r.DropinsRead)
	assert.Contains(t, r.Ports, int32(22))
	assert.NotEmpty(t, r.HostKeys)
	var alice, bob bool
	for _, u := range r.Users {
		switch u.Name {
		case "alice":
			alice = true
			assert.True(t, u.Sudo)
			assert.Len(t, u.Keys, 1)
			assert.Equal(t, "no", u.PasswordAuth, "the drop-in wins over the main file")
		case "bob":
			bob = true
			assert.Empty(t, u.Keys)
			assert.False(t, u.Allowed, "AllowUsers leaves bob out")
		}
	}
	assert.True(t, alice && bob)
	pw := ""
	for _, s := range r.Settings {
		if s.Name == "passwordauthentication" {
			pw = s.Source + " " + s.Value
		}
	}
	assert.True(t, strings.HasPrefix(pw, "/etc/ssh/sshd_config.d/10-pi.conf:"), pw)
}

// Changes a real sshd (PI_SSH_REAL=1, in the container): a new port next to the old one, closing the old one as a
// separate change, a roll back that has to start sshd because it died, and a refusal judged from shadow and sudoers.
func TestRealSSHChangeAndRollBack(t *testing.T) {
	if os.Getenv("PI_SSH_REAL") != "1" {
		t.Skip("runs only inside a container with sshd (PI_SSH_REAL=1)")
	}
	ctx := context.Background()
	e := realSysEnv()
	c := newChanges(t)
	peer := context.WithValue(ctx, peerAddrKey, "192.0.2.9:50000")

	ch := sshSet("yes", "", "2222")
	plan, err := c.plan(ctx, e, ch)
	require.NoError(t, err)
	require.Empty(t, plan.Refused)
	t.Logf("plan: %v warnings=%v", plan.Steps, plan.Warnings)
	st, err := c.apply(ctx, e, ch, 60)
	require.NoError(t, err)
	require.NoError(t, sshChange{}.verify(ctx, e, ch))
	assert.ElementsMatch(t, []int32{22, 2222}, collectSSH(ctx, e).Ports, "the old port stays until it is closed on purpose")
	require.NoError(t, sshBannerCheck(ctx, "127.0.0.1:2222"))
	require.NoError(t, sshBannerCheck(ctx, "127.0.0.1:22"))
	_, err = c.confirmFrom(peer, e, st.ChangeId)
	require.NoError(t, err)

	// Close the old port as its own change.
	cl := &pb.SystemChange{Kind: "ssh", SshAction: sshCloseOld, SshPort: "2222"}
	plan, err = c.plan(ctx, e, cl)
	require.NoError(t, err)
	require.Empty(t, plan.Refused, plan.Refused)
	st, err = c.apply(ctx, e, cl, 5)
	require.NoError(t, err)
	require.NoError(t, sshChange{}.verify(ctx, e, cl))
	assert.Equal(t, []int32{2222}, collectSSH(ctx, e).Ports)
	b, _ := os.ReadFile(sshDropIn)
	assert.Contains(t, string(b), "PasswordAuthentication yes", "the earlier setting is kept")
	require.NoError(t, exec.Command("pkill", "-x", "sshd").Run(), "sshd dies before the roll back")
	// Not confirmed and sshd gone: the roll back has to start it again, on the old settings.
	require.Eventually(t, func() bool { g, _ := c.get(e, st.ChangeId); return g != nil && g.State == changeReverted }, 30*time.Second, 200*time.Millisecond)
	require.Eventually(t, func() bool { return containsPort(collectSSH(ctx, e).Ports, 22) }, 15*time.Second, 200*time.Millisecond, "sshd was started again")
	assert.Contains(t, collectSSH(ctx, e).Ports, int32(2222))

	// What the node says about shadow and sudoers decides the way in: alice has NOPASSWD, bob has no key.
	p, err := c.plan(ctx, e, sshSet("no", "no", ""))
	require.NoError(t, err)
	t.Logf("password off + root closed: refused=%q kept=%v", p.Refused, p.KeptOpen)
	require.Empty(t, p.Refused)
	assert.Contains(t, strings.Join(p.KeptOpen, " "), "NOPASSWD in sudoers")
}

// With a real ufw (PI_SSH_REAL=1 and PI_SSH_UFW=1): the new port is opened first, and closing the old port is
// refused while the kept port is not let in.
func TestRealSSHPortAndFirewall(t *testing.T) {
	if os.Getenv("PI_SSH_REAL") != "1" || os.Getenv("PI_SSH_UFW") != "1" {
		t.Skip("needs sshd and ufw in a container (PI_SSH_REAL=1 PI_SSH_UFW=1)")
	}
	ctx := context.Background()
	e := realSysEnv()
	c := newChanges(t)
	peer := context.WithValue(ctx, peerAddrKey, "192.0.2.9:50000")
	_ = os.Remove(sshDropIn)
	sh := func(cmd string) {
		out, err := exec.Command("sh", "-c", cmd).CombinedOutput()
		require.NoError(t, err, string(out))
	}
	sh("pkill -x sshd; sleep 1; /usr/sbin/sshd; sleep 1; ufw --force reset; ufw default deny incoming; ufw allow 22/tcp; ufw --force enable")

	ch := sshSet("", "", "2222")
	plan, err := c.plan(ctx, e, ch)
	require.NoError(t, err)
	require.Empty(t, plan.Refused, plan.Refused)
	assert.Contains(t, strings.Join(plan.Steps, "|"), "ufw")
	st, err := c.apply(ctx, e, ch, 60)
	require.NoError(t, err)
	require.NoError(t, sshChange{}.verify(ctx, e, ch))
	_, err = c.confirmFrom(peer, e, st.ChangeId)
	require.NoError(t, err)
	out, _ := exec.Command("ufw", "status").CombinedOutput()
	assert.Contains(t, string(out), "2222", "the new port was opened in ufw first")

	sh("ufw delete allow 2222/tcp")
	cl := &pb.SystemChange{Kind: "ssh", SshAction: sshCloseOld, SshPort: "2222"}
	p, err := c.plan(ctx, e, cl)
	require.NoError(t, err)
	assert.Contains(t, p.Refused, "firewall does not let port 2222 in")
	sh("ufw allow 2222/tcp")
	p, err = c.plan(ctx, e, cl)
	require.NoError(t, err)
	assert.Empty(t, p.Refused)
}

// Adds and removes keys on a real account (PI_SSH_REAL=1, in the container): the file keeps its owner and mode,
// sshd lists the key, the last working key cannot be removed.
func TestRealSSHKeys(t *testing.T) {
	if os.Getenv("PI_SSH_REAL") != "1" {
		t.Skip("runs only inside a container with sshd (PI_SSH_REAL=1)")
	}
	ctx := context.Background()
	e := realSysEnv()
	c := newChanges(t)
	peer := context.WithValue(ctx, peerAddrKey, "192.0.2.9:50000")
	// An earlier test in this run left passwords on and sshd on one port: start from the container's own setup.
	_ = os.Remove(sshDropIn)
	require.NoError(t, exec.Command("sh", "-c", "pkill -x sshd; sleep 1; /usr/sbin/sshd; sleep 1").Run())
	r := collectSSH(ctx, e)
	alice := userNamed(r, "alice")
	require.NotNil(t, alice)
	require.Len(t, alice.Keys, 1)
	first := alice.Keys[0].Fingerprint
	_, err := c.plan(ctx, e, removeKey("alice", first))
	require.NoError(t, err)
	p, _ := c.plan(ctx, e, removeKey("alice", first))
	assert.Contains(t, p.Refused, "last working key", "passwords are off in the container")

	line, fp := newPubKey(t, "second@laptop")
	st, err := c.apply(ctx, e, addKey("alice", line), 60)
	require.NoError(t, err)
	require.NoError(t, sshChange{}.verify(ctx, e, addKey("alice", line)))
	fi, err := os.Stat("/home/alice/.ssh/authorized_keys")
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), fi.Mode().Perm())
	assert.Equal(t, uint32(alice.Uid), fi.Sys().(*syscall.Stat_t).Uid, "still owned by alice")
	assert.Len(t, userNamed(collectSSH(ctx, e), "alice").Keys, 2)
	_, err = c.confirmFrom(peer, e, st.ChangeId)
	require.NoError(t, err)

	st, err = c.apply(ctx, e, removeKey("alice", first), 3)
	require.NoError(t, err)
	require.NoError(t, sshChange{}.verify(ctx, e, removeKey("alice", first)))
	ks := userNamed(collectSSH(ctx, e), "alice").Keys
	require.Len(t, ks, 1)
	assert.Equal(t, fp, ks[0].Fingerprint)
	// Not confirmed: the first key comes back.
	require.Eventually(t, func() bool { g, _ := c.get(e, st.ChangeId); return g != nil && g.State == changeReverted }, 20*time.Second, 100*time.Millisecond)
	assert.Len(t, userNamed(collectSSH(ctx, e), "alice").Keys, 2)
}
