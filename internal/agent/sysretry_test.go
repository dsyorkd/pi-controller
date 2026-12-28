package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// brokenNM makes every "nmcli connection modify" fail, as when the profile is gone or NetworkManager is down.
func brokenNM(e sysEnv) sysEnv {
	b := e
	inner := e.run
	b.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "nmcli" && len(args) > 1 && args[0] == "connection" && args[1] == "modify" {
			return []byte("Error: NetworkManager is not running"), errors.New("exit status 8")
		}
		return inner(ctx, name, args...)
	}
	return b
}

func stuckChange(t *testing.T) (*changes, sysEnv, string, *nmFake) {
	e, f := nmNode(t)
	c := newChanges(t)
	c.retryEvery, c.giveUpAfter = 10*time.Millisecond, 80*time.Millisecond
	st, err := c.apply(context.Background(), e, dnsChangeReq("9.9.9.9"), 60)
	require.NoError(t, err)
	c.mu.Lock()
	if tm := c.timers[st.ChangeId]; tm != nil {
		tm.Stop()
	}
	c.mu.Unlock()
	c.settleRevert(brokenNM(e), c.find(st.ChangeId), "it was not confirmed in time, so it was rolled back", changeReverted)
	require.Eventually(t, func() bool { g, _ := c.get(e, st.ChangeId); return g.State == changeFailed }, 5*time.Second, 10*time.Millisecond)
	return c, e, st.ChangeId, f
}

func TestAFailedRollBackCanBeTriedAgainAndThenFinishes(t *testing.T) {
	c, e, id, f := stuckChange(t)
	g, _ := c.get(e, id)
	assert.True(t, g.CanRetryRollback, "the node says it can be tried again")
	require.Contains(t, f.profiles["eth0"].v.DNS, "9.9.9.9", "the node is still on the new setting")

	st, err := c.retryRollback(e, id)
	require.NoError(t, err)
	assert.Equal(t, changeReverting, st.State)
	assert.False(t, st.CanRetryRollback)
	require.Eventually(t, func() bool { g, _ := c.get(e, id); return g.State == changeReverted }, 5*time.Second, 10*time.Millisecond)
	g, _ = c.get(e, id)
	assert.False(t, g.CanRetryRollback)
	assert.NotContains(t, f.profiles["eth0"].v.DNS, "9.9.9.9", "the old setting is back")
	assert.Empty(t, c.inFlight())
}

func TestARollBackThatFailsAgainCanBeTriedYetAgain(t *testing.T) {
	c, e, id, _ := stuckChange(t)
	// The retry runs against the real environment given to it; here that one is still broken.
	_, err := c.retryRollback(brokenNM(e), id)
	require.NoError(t, err)
	require.Eventually(t, func() bool { g, _ := c.get(e, id); return g.State == changeFailed && g.CanRetryRollback }, 5*time.Second, 10*time.Millisecond)
	_, err = c.retryRollback(e, id)
	require.NoError(t, err)
	require.Eventually(t, func() bool { g, _ := c.get(e, id); return g.State == changeReverted }, 5*time.Second, 10*time.Millisecond)
}

func TestOnlyAStuckRollBackCanBeTriedAgain(t *testing.T) {
	e, _ := nmNode(t)
	c := newChanges(t)
	st, err := c.apply(context.Background(), e, dnsChangeReq("9.9.9.9"), 60)
	require.NoError(t, err)
	_, err = c.retryRollback(e, st.ChangeId)
	assert.Equal(t, codes.FailedPrecondition, code(err), "a change waiting for its confirmation")
	_, err = c.confirm(e, st.ChangeId)
	require.NoError(t, err)
	_, err = c.retryRollback(e, st.ChangeId)
	assert.Equal(t, codes.FailedPrecondition, code(err), "a change that was kept")
	_, err = c.retryRollback(e, "nope")
	assert.Equal(t, codes.NotFound, code(err))
}

func TestARetryWaitsWhileAnotherChangeIsInFlight(t *testing.T) {
	c, e, id, _ := stuckChange(t)
	_, err := c.apply(context.Background(), e, dnsChangeReq("1.1.1.1"), 60)
	require.NoError(t, err)
	_, err = c.retryRollback(e, id)
	assert.Equal(t, codes.FailedPrecondition, code(err))
}

func TestARetryNeverPutsAnOldValueOverANewerChange(t *testing.T) {
	c, e, id, f := stuckChange(t)
	b, err := c.apply(context.Background(), e, dnsChangeReq("1.1.1.1"), 60)
	require.NoError(t, err)
	_, err = c.retryRollback(e, id)
	assert.Equal(t, codes.FailedPrecondition, code(err), "B is waiting for its confirmation")
	_, err = c.confirm(e, b.ChangeId)
	require.NoError(t, err)
	_, err = c.retryRollback(e, id)
	require.Error(t, err)
	assert.Equal(t, codes.FailedPrecondition, code(err), "B is confirmed")
	assert.Contains(t, err.Error(), "newer change")
	assert.Contains(t, err.Error(), b.Summary, "it names the newer change")
	assert.Equal(t, []string{"1.1.1.1"}, f.profiles["eth0"].v.DNS, "B's setting is untouched")
	g, _ := c.get(e, id)
	assert.Equal(t, changeFailed, g.State, "and A still says what happened to it")
}

func TestARetryIsAllowedOnceTheNewerChangeWasRolledBack(t *testing.T) {
	c, e, id, _ := stuckChange(t)
	b, err := c.apply(context.Background(), e, dnsChangeReq("1.1.1.1"), 60)
	require.NoError(t, err)
	c.mu.Lock()
	if tm := c.timers[b.ChangeId]; tm != nil {
		tm.Stop()
	}
	c.mu.Unlock()
	c.settleRevert(e, c.find(b.ChangeId), "it was not confirmed in time, so it was rolled back", changeReverted)
	_, err = c.retryRollback(e, id)
	require.NoError(t, err, "B ended as reverted, so it holds nothing")
}

func TestWhichChangesOverlap(t *testing.T) {
	rec := func(kind, scope string, paths ...string) *changeRecord {
		r := &changeRecord{Kind: kind, Scope: scope}
		for _, p := range paths {
			r.Undo = append(r.Undo, undoStep{Op: "file", Path: p})
		}
		return r
	}
	assert.True(t, overlaps(rec("dns", ""), rec("dns", "")))
	assert.True(t, overlaps(rec("network", "eth0"), rec("network", "eth0")))
	assert.False(t, overlaps(rec("network", "eth0"), rec("network", "eth1")), "another device")
	assert.False(t, overlaps(rec("hostname", "", "/etc/hostname"), rec("dns", "", "/etc/resolv.conf")))
	assert.True(t, overlaps(rec("dns", "", "/etc/resolv.conf"), rec("network", "eth0", "/etc/resolv.conf")), "the same file")
	assert.True(t, overlaps(rec("mount", "/mnt/a"), rec("hostname", "", "/etc/fstab")), "a mount and anything that wrote fstab")
	assert.False(t, overlaps(rec("mount", "/mnt/a"), rec("mount", "/mnt/b")), "another mount point")
	assert.True(t, overlaps(rec("wifi", "wifi:wlan0"), rec("network", "wlan0")), "a Wi-Fi join and an address change on one device")
	assert.False(t, overlaps(rec("wifi", "wifi:wlan0"), rec("network", "eth0")), "another device")
	assert.False(t, overlaps(rec("wifi", "wifi:"), rec("network", "")), "no device named is not one device")
}

func TestARetryAndAnApplyStartedTogetherNeverBothRun(t *testing.T) {
	for i := 0; i < 15; i++ {
		c, e, id, f := stuckChange(t)
		start := make(chan struct{})
		var retryErr, applyErr error
		done := make(chan struct{}, 2)
		go func() { <-start; _, retryErr = c.retryRollback(e, id); done <- struct{}{} }()
		go func() {
			<-start
			_, applyErr = c.apply(context.Background(), e, dnsChangeReq("1.1.1.1"), 60)
			done <- struct{}{}
		}()
		close(start)
		<-done
		<-done
		if retryErr == nil {
			require.Eventually(t, func() bool { g, _ := c.get(e, id); return g.State == changeReverted }, 5*time.Second, 5*time.Millisecond)
		}
		switch {
		case retryErr == nil && applyErr == nil:
			// The retry ended before B began, so B is newer and stays.
			assert.Equal(t, []string{"1.1.1.1"}, f.profiles["eth0"].v.DNS, "round %d: B must not be overwritten by A's roll back", i)
		case retryErr == nil:
			assert.NotContains(t, f.profiles["eth0"].v.DNS, "9.9.9.9", "round %d", i)
		default:
			assert.NoError(t, applyErr, "round %d", i)
		}
	}
}

func TestAStuckChangeCanStillBeTriedAgainAfterTheAgentRestarts(t *testing.T) {
	c, e, id, f := stuckChange(t)
	restarted := &changes{dir: c.dir, timers: map[string]*time.Timer{}}
	restarted.recoverAll(e)
	g, err := restarted.get(e, id)
	require.NoError(t, err)
	assert.Equal(t, changeFailed, g.State, "the restart leaves it as it was")
	assert.True(t, g.CanRetryRollback)
	_, err = restarted.retryRollback(e, id)
	require.NoError(t, err)
	require.Eventually(t, func() bool { g, _ := restarted.get(e, id); return g.State == changeReverted }, 5*time.Second, 10*time.Millisecond)
	assert.NotContains(t, f.profiles["eth0"].v.DNS, "9.9.9.9")
}

func TestUndoCommandsThatFindTheirWorkDoneCountAsDone(t *testing.T) {
	for _, tc := range []struct {
		argv []string
		out  string
		done bool
	}{
		{[]string{"umount", "/mnt/x"}, "umount: /mnt/x: not mounted.", true},
		{[]string{"/usr/bin/umount", "/mnt/x"}, "umount: /mnt/x: no mount point specified.", true},
		{[]string{"umount", "/mnt/x"}, "umount: /mnt/x: target is busy.", false},
		{[]string{"mount", "/dev/sda1", "/mnt/x"}, "mount: /mnt/x: /dev/sda1 already mounted on /mnt/x.", true},
		{[]string{"mount", "/dev/sda1", "/mnt/x"}, "mount: wrong fs type", false},
		{[]string{"rmdir", "/mnt/x"}, "rmdir: failed to remove '/mnt/x': No such file or directory", true},
		{[]string{"rmdir", "/mnt/x"}, "rmdir: failed to remove '/mnt/x': Directory not empty", false},
		{[]string{"hostnamectl", "set-hostname", "a"}, "not mounted", false},
	} {
		assert.Equal(t, tc.done, alreadyUndone(tc.argv, tc.out), "%v %q", tc.argv, tc.out)
	}
}

func TestARollBackThatStoppedHalfWayCanRunAgain(t *testing.T) {
	rec := &changeRecord{ID: "1-a", Kind: "x", Undo: []undoStep{
		{Op: "cmd", Argv: []string{"rmdir", "/mnt/x"}},
		{Op: "cmd", Argv: []string{"umount", "/mnt/x"}},
	}}
	e := fakeEnv(t, nil, nil)
	mounted, dirExists, rmdirFailsOnce := true, true, true
	e.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		switch name {
		case "umount":
			if !mounted {
				return []byte("umount: /mnt/x: not mounted."), errors.New("exit status 32")
			}
			mounted = false
		case "rmdir":
			if !dirExists {
				return []byte("rmdir: failed to remove '/mnt/x': No such file or directory"), errors.New("exit status 1")
			}
			if rmdirFailsOnce {
				rmdirFailsOnce = false
				return []byte("rmdir: failed to remove '/mnt/x': Device or resource busy"), errors.New("exit status 1")
			}
			dirExists = false
		}
		return nil, nil
	}
	_, err := revert(context.Background(), e, rec)
	require.Error(t, err, "the unmount ran, then removing the folder failed")
	assert.False(t, mounted)
	_, err = revert(context.Background(), e, rec)
	require.NoError(t, err, "the second pass finds the unmount done and finishes the rest")
	assert.False(t, mounted)
	assert.False(t, dirExists)
	_, err = revert(context.Background(), e, rec)
	assert.NoError(t, err, "and a third pass changes nothing and still succeeds")
}

func TestAHostnameRollBackThatStoppedHalfWayRunsAgainCleanly(t *testing.T) {
	ce := newChangeEnv(t)
	writeFile(t, ce.fs.root, "etc/hostname", "pi-04\n")
	c := newChanges(t)
	st, err := c.apply(context.Background(), ce.sysEnv, &pb.SystemChange{Kind: "hostname", Hostname: "pi-new"}, 60)
	require.NoError(t, err)
	ce.fail["hostnamectl set-hostname pi-04"] = true
	c.settleRevert(ce.sysEnv, c.find(st.ChangeId), "x", changeReverted)
	g, _ := c.get(ce.sysEnv, st.ChangeId)
	assert.True(t, g.CanRetryRollback, "the file went back but the running name did not")
	delete(ce.fail, "hostnamectl set-hostname pi-04")
	_, err = c.retryRollback(ce.sysEnv, st.ChangeId)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		g, _ := c.get(ce.sysEnv, st.ChangeId)
		return g.State == changeReverted && !g.CanRetryRollback
	}, 5*time.Second, 10*time.Millisecond)
	b, _ := os.ReadFile(filepath.Join(ce.fs.root, "etc/hostname"))
	assert.Equal(t, "pi-04\n", string(b))
	assert.Equal(t, "pi-04", ce.host)
	kept, _ := filepath.Glob(filepath.Join(ce.fs.root, "etc/hostname.pi-edited-*"))
	assert.Empty(t, kept, "the second pass does not mistake its own restored file for an edit")
}

func TestCommandsRunInTheCLocaleSoTheirMessagesCanBeMatched(t *testing.T) {
	out, err := runCommand(context.Background(), "sh", "-c", "echo $LC_ALL")
	require.NoError(t, err)
	assert.Equal(t, "C\n", string(out))
}
