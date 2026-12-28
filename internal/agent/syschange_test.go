package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// changeEnv is a Debian-like node with systemd, and a runner that records what it was asked to run.
type changeEnv struct {
	sysEnv
	mu   sync.Mutex
	cmds []string
	fail map[string]bool // a command (joined) that fails
	host string
	zone string
}

func newChangeEnv(t *testing.T, bins ...string) *changeEnv {
	ce := &changeEnv{host: "pi-04", fail: map[string]bool{}}
	ce.sysEnv = fakeEnv(t, append([]string{hostnamectl, timedatectl, "systemctl"}, bins...), nil)
	writeFile(t, ce.fs.root, "run/systemd/system/.keep", "")
	ce.hostname = func() (string, error) { ce.mu.Lock(); defer ce.mu.Unlock(); return ce.host, nil }
	ce.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		key := strings.Join(append([]string{name}, args...), " ")
		ce.mu.Lock()
		defer ce.mu.Unlock()
		ce.cmds = append(ce.cmds, key)
		if ce.fail[key] {
			return []byte("failed"), errors.New("exit 1")
		}
		if name == hostnamectl && len(args) == 2 {
			ce.host = args[1]
		}
		if name == timedatectl && len(args) == 2 { // keep "timedatectl show" in step with set-timezone
			ce.zone = args[1]
		}
		if name == timedatectl && len(args) > 0 && args[0] == "show" {
			return []byte("Timezone=" + ce.zone + "\nNTP=yes\nNTPSynchronized=yes\n"), nil
		}
		return nil, nil
	}
	ce.zone = "America/Chicago"
	return ce
}

func (ce *changeEnv) commands() []string {
	ce.mu.Lock()
	defer ce.mu.Unlock()
	var out []string
	for _, c := range ce.cmds {
		if !strings.HasPrefix(c, "systemctl is-active ") { // the K3s look-up is not a change
			out = append(out, c)
		}
	}
	return out
}

func newChanges(t *testing.T) *changes {
	trustedUID = uint32(os.Getuid())
	minConfirmSecs = 0
	t.Cleanup(func() { minConfirmSecs = 30 })
	c := &changes{dir: filepath.Join(t.TempDir(), "changes"), timers: map[string]*time.Timer{}}
	t.Cleanup(c.shutdown) // no timer or retry outlives the test that made it
	return c
}

func hostChange(name string) *pb.SystemChange {
	return &pb.SystemChange{Kind: "hostname", Hostname: name}
}

func TestHostnameChangeIsAppliedThenConfirmed(t *testing.T) {
	ce := newChangeEnv(t)
	writeFile(t, ce.fs.root, "etc/hostname", "pi-04\n")
	writeFile(t, ce.fs.root, "etc/hosts", "127.0.0.1\tlocalhost\n127.0.1.1\tpi-04\n::1 localhost\n")
	c := newChanges(t)

	plan, err := c.plan(context.Background(), ce.sysEnv, hostChange("Pi-Zero"))
	require.NoError(t, err)
	assert.Equal(t, "pi-04", plan.Before)
	assert.Equal(t, "pi-zero", plan.After)
	assert.Empty(t, plan.Refused)
	assert.Contains(t, strings.Join(plan.Steps, "\n"), "127.0.1.1")
	assert.NotContains(t, strings.Join(plan.Warnings, "\n"), "K3s", "the old, wrong K3s warning is gone; K3s nodes are refused instead")
	assert.Empty(t, ce.commands(), "a plan runs nothing")

	st, err := c.apply(context.Background(), ce.sysEnv, hostChange("pi-zero"), 60)
	require.NoError(t, err)
	assert.Equal(t, changePending, st.State)
	assert.WithinDuration(t, time.Now().Add(time.Minute), st.Deadline.AsTime(), 5*time.Second)
	b, _ := os.ReadFile(filepath.Join(ce.fs.root, "etc/hostname"))
	assert.Equal(t, "pi-zero\n", string(b))
	b, _ = os.ReadFile(filepath.Join(ce.fs.root, "etc/hosts"))
	assert.Contains(t, string(b), "127.0.1.1\tpi-zero")
	assert.Contains(t, string(b), "::1 localhost")
	assert.Equal(t, []string{"hostnamectl set-hostname pi-zero"}, ce.commands())

	_, err = c.apply(context.Background(), ce.sysEnv, hostChange("another"), 60)
	assert.Equal(t, codes.FailedPrecondition, code(err), "one change at a time")

	done, err := c.confirm(ce.sysEnv, st.ChangeId)
	require.NoError(t, err)
	assert.Equal(t, changeDone, done.State)
	_, err = c.confirm(ce.sysEnv, st.ChangeId)
	assert.Equal(t, codes.FailedPrecondition, code(err))
	_, err = c.confirm(ce.sysEnv, "nope")
	assert.Equal(t, codes.NotFound, code(err))
	got, err := c.get(ce.sysEnv, "")
	require.NoError(t, err)
	assert.Equal(t, changeDone, got.State)
}

func TestAnUnconfirmedChangeRollsItselfBack(t *testing.T) {
	ce := newChangeEnv(t)
	writeFile(t, ce.fs.root, "etc/hostname", "pi-04\n")
	c := newChanges(t)
	st, err := c.apply(context.Background(), ce.sysEnv, hostChange("pi-zero"), 1)
	require.NoError(t, err)
	require.Eventually(t, func() bool { g, _ := c.get(ce.sysEnv, st.ChangeId); return g != nil && g.State == changeReverted }, 5*time.Second, 20*time.Millisecond)
	b, _ := os.ReadFile(filepath.Join(ce.fs.root, "etc/hostname"))
	assert.Equal(t, "pi-04\n", string(b), "the file is back")
	assert.Equal(t, "pi-04", ce.host, "and the running name")
	assert.Equal(t, []string{"hostnamectl set-hostname pi-zero", "hostnamectl set-hostname pi-04"}, ce.commands())
	g, _ := c.get(ce.sysEnv, st.ChangeId)
	assert.Contains(t, g.Detail, "not confirmed in time")
}

func TestAStepThatFailsRollsEverythingBack(t *testing.T) {
	ce := newChangeEnv(t)
	writeFile(t, ce.fs.root, "etc/hostname", "pi-04\n")
	ce.fail["hostnamectl set-hostname pi-zero"] = true
	c := newChanges(t)
	_, err := c.apply(context.Background(), ce.sysEnv, hostChange("pi-zero"), 60)
	require.Error(t, err)
	assert.Equal(t, codes.Internal, code(err))
	b, _ := os.ReadFile(filepath.Join(ce.fs.root, "etc/hostname"))
	assert.Equal(t, "pi-04\n", string(b))
	g, _ := c.get(ce.sysEnv, "")
	assert.Equal(t, changeFailed, g.State)
	// And nothing is left waiting, so a new change may go ahead.
	ce.fail = map[string]bool{}
	_, err = c.apply(context.Background(), ce.sysEnv, hostChange("pi-two"), 60)
	assert.NoError(t, err)
}

func TestARestartedAgentRollsBackOrKeepsWaiting(t *testing.T) {
	ce := newChangeEnv(t)
	writeFile(t, ce.fs.root, "etc/hostname", "pi-04\n")
	c := newChanges(t)

	// The agent died after writing the file but before the change finished applying.
	rec := &changeRecord{ID: "1-a", Kind: "hostname", Summary: "x", State: changeApplying, Started: time.Now(),
		Undo: []undoStep{{Op: "file", Path: "/etc/hostname", Content: []byte("pi-04\n"), Mode: 0o644}}}
	require.NoError(t, ensureJobDir(c.dir))
	writeFile(t, ce.fs.root, "etc/hostname", "half-way\n")
	c.save(rec)
	// One that was waiting and whose deadline passed while the agent was down, and one still in time.
	late := &changeRecord{ID: "2-b", Kind: "hostname", Summary: "late", State: changePending, Started: time.Now().Add(time.Second), Deadline: time.Now().Add(-time.Minute),
		Undo: []undoStep{{Op: "cmd", Argv: []string{"hostnamectl", "set-hostname", "old-name"}}}}
	c.save(late)
	c.recoverAll(ce.sysEnv)
	b, _ := os.ReadFile(filepath.Join(ce.fs.root, "etc/hostname"))
	assert.Equal(t, "pi-04\n", string(b))
	g, _ := c.get(ce.sysEnv, "1-a")
	assert.Equal(t, changeFailed, g.State)
	g, _ = c.get(ce.sysEnv, "2-b")
	assert.Equal(t, changeReverted, g.State)
	assert.Contains(t, ce.commands(), "hostnamectl set-hostname old-name")

	// A change still inside its time is watched by the new agent and rolled back at the deadline.
	c2 := newChanges(t)
	require.NoError(t, ensureJobDir(c2.dir))
	soon := &changeRecord{ID: "3-c", Kind: "hostname", Summary: "soon", State: changePending, Started: time.Now(), Deadline: time.Now().Add(300 * time.Millisecond),
		Undo: []undoStep{{Op: "cmd", Argv: []string{"hostnamectl", "set-hostname", "back"}}}}
	c2.save(soon)
	c2.recoverAll(ce.sysEnv)
	g, _ = c2.get(ce.sysEnv, "3-c")
	assert.Equal(t, changePending, g.State)
	require.Eventually(t, func() bool { g, _ := c2.get(ce.sysEnv, "3-c"); return g.State == changeReverted }, 5*time.Second, 20*time.Millisecond)
	assert.Contains(t, ce.commands(), "hostnamectl set-hostname back")
}

func TestBadHostnamesAreRefusedBeforeAnything(t *testing.T) {
	ce := newChangeEnv(t)
	c := newChanges(t)
	for _, bad := range []string{"", "-bad", "bad-", "has space", "semi;colon", "a..b", "x$(id)", strings.Repeat("a", 64), "under_score"} {
		_, err := c.plan(context.Background(), ce.sysEnv, hostChange(bad))
		assert.Equal(t, codes.InvalidArgument, code(err), bad)
	}
	p, err := c.plan(context.Background(), ce.sysEnv, hostChange("PI-04"))
	require.NoError(t, err)
	assert.Contains(t, p.Refused, "already")
	_, err = c.apply(context.Background(), ce.sysEnv, hostChange("pi-04"), 60)
	assert.Equal(t, codes.FailedPrecondition, code(err))
	_, err = c.apply(context.Background(), ce.sysEnv, &pb.SystemChange{Kind: "reboot"}, 60)
	assert.Equal(t, codes.InvalidArgument, code(err))
	_, err = c.apply(context.Background(), ce.sysEnv, hostChange("pi-zero"), 100000)
	assert.Equal(t, codes.InvalidArgument, code(err))
	assert.Empty(t, ce.commands())
}

func TestTimezoneChange(t *testing.T) {
	ce := newChangeEnv(t)
	writeFile(t, ce.fs.root, "usr/share/zoneinfo/Europe/Berlin", "TZif")
	c := newChanges(t)
	for _, bad := range []string{"", "../etc/passwd", "Europe/../x", "a b", "x;y", "/etc/passwd"} {
		_, err := c.plan(context.Background(), ce.sysEnv, &pb.SystemChange{Kind: "timezone", Timezone: bad})
		assert.Equal(t, codes.InvalidArgument, code(err), bad)
	}
	p, err := c.plan(context.Background(), ce.sysEnv, &pb.SystemChange{Kind: "timezone", Timezone: "Mars/Olympus"})
	require.NoError(t, err)
	assert.Contains(t, p.Refused, "not a time zone this node knows")

	st, err := c.apply(context.Background(), ce.sysEnv, &pb.SystemChange{Kind: "timezone", Timezone: "Europe/Berlin"}, 60)
	require.NoError(t, err)
	assert.Equal(t, changePending, st.State)
	assert.Contains(t, ce.commands(), "timedatectl set-timezone Europe/Berlin")
	_, err = c.confirm(ce.sysEnv, st.ChangeId)
	require.NoError(t, err)

	// Without timedatectl the link and /etc/timezone are changed, and put back by a rollback.
	ce2 := newChangeEnv(t)
	ce2.has = func(string) bool { return false }
	writeFile(t, ce2.fs.root, "usr/share/zoneinfo/Europe/Berlin", "TZif")
	writeFile(t, ce2.fs.root, "usr/share/zoneinfo/America/Chicago", "TZif")
	writeFile(t, ce2.fs.root, "etc/timezone", "America/Chicago\n")
	require.NoError(t, os.Symlink("/usr/share/zoneinfo/America/Chicago", filepath.Join(ce2.fs.root, "etc/localtime")))
	c2 := newChanges(t)
	st, err = c2.apply(context.Background(), ce2.sysEnv, &pb.SystemChange{Kind: "timezone", Timezone: "Europe/Berlin"}, 1)
	require.NoError(t, err)
	l, _ := os.Readlink(filepath.Join(ce2.fs.root, "etc/localtime"))
	assert.Equal(t, "/usr/share/zoneinfo/Europe/Berlin", l)
	require.Eventually(t, func() bool { g, _ := c2.get(ce2.sysEnv, st.ChangeId); return g.State == changeReverted }, 5*time.Second, 20*time.Millisecond)
	l, _ = os.Readlink(filepath.Join(ce2.fs.root, "etc/localtime"))
	assert.Equal(t, "/usr/share/zoneinfo/America/Chicago", l)
	b, _ := os.ReadFile(filepath.Join(ce2.fs.root, "etc/timezone"))
	assert.Equal(t, "America/Chicago\n", string(b))
}

func TestTimeServers(t *testing.T) {
	// systemd-timesyncd gets a drop-in.
	ce := newChangeEnv(t)
	writeFile(t, ce.fs.root, "etc/systemd/timesyncd.conf", "[Time]\n#NTP=\n")
	c := newChanges(t)
	for _, bad := range [][]string{nil, {"bad host"}, {"a;b"}, {"-x"}, {"a", "b", "c", "d", "e", "f", "g"}} {
		_, err := c.plan(context.Background(), ce.sysEnv, &pb.SystemChange{Kind: "ntp", NtpServers: bad})
		assert.Equal(t, codes.InvalidArgument, code(err), bad)
	}
	st, err := c.apply(context.Background(), ce.sysEnv, &pb.SystemChange{Kind: "ntp", NtpServers: []string{"192.168.4.1", "time.example.org"}}, 60)
	require.NoError(t, err)
	b, _ := os.ReadFile(filepath.Join(ce.fs.root, "etc/systemd/timesyncd.conf.d/pi-controller.conf"))
	assert.Equal(t, "[Time]\nNTP=192.168.4.1 time.example.org\n", string(b))
	assert.Contains(t, ce.commands(), "systemctl restart systemd-timesyncd")
	_, err = c.confirm(ce.sysEnv, st.ChangeId)
	require.NoError(t, err)

	// chrony with a sourcedir gets a sources file and a reload; the servers it already has stay, and the plan says so.
	ce2 := newChangeEnv(t, "chronyc")
	writeFile(t, ce2.fs.root, "etc/chrony/chrony.conf", "pool 2.debian.pool.ntp.org iburst\nsourcedir /etc/chrony/sources.d\n")
	c2 := newChanges(t)
	plan, err := c2.plan(context.Background(), ce2.sysEnv, &pb.SystemChange{Kind: "ntp", NtpServers: []string{"192.168.4.1"}})
	require.NoError(t, err)
	assert.Empty(t, plan.Refused)
	assert.Contains(t, strings.Join(plan.Warnings, " "), "2.debian.pool.ntp.org")
	_, err = c2.apply(context.Background(), ce2.sysEnv, &pb.SystemChange{Kind: "ntp", NtpServers: []string{"192.168.4.1"}}, 60)
	require.NoError(t, err)
	b, _ = os.ReadFile(filepath.Join(ce2.fs.root, "etc/chrony/sources.d/pi-controller.sources"))
	assert.Equal(t, "server 192.168.4.1 iburst\n", string(b))
	assert.Contains(t, ce2.commands(), "chronyc reload sources")

	// chrony without a place for servers, and a node with no time service, are refused.
	ce3 := newChangeEnv(t)
	writeFile(t, ce3.fs.root, "etc/chrony.conf", "pool pool.ntp.org\n")
	p, err := newChanges(t).plan(context.Background(), ce3.sysEnv, &pb.SystemChange{Kind: "ntp", NtpServers: []string{"1.1.1.1"}})
	require.NoError(t, err)
	assert.Contains(t, p.Refused, "sourcedir")
	ce4 := newChangeEnv(t)
	p, err = newChanges(t).plan(context.Background(), ce4.sysEnv, &pb.SystemChange{Kind: "ntp", NtpServers: []string{"1.1.1.1"}})
	require.NoError(t, err)
	assert.Contains(t, p.Refused, "no time service")
}

func dnsChangeReq(servers ...string) *pb.SystemChange {
	return &pb.SystemChange{Kind: "dns", DnsServers: servers, DnsSearch: []string{"lab.example"}}
}

func TestDNSChangeStaticResolvConf(t *testing.T) {
	ce := newChangeEnv(t)
	writeFile(t, ce.fs.root, "etc/resolv.conf", "# my resolvers\nsearch old.example\nnameserver 192.168.4.1\noptions timeout:1\n")
	var probed []string
	dnsProbe = func(_ context.Context, s string) error { probed = append(probed, s); return nil }
	t.Cleanup(func() { dnsProbe = probeDNSServer })
	c := newChanges(t)
	for _, bad := range [][]string{nil, {"example.com"}, {"127.0.0.1"}, {"0.0.0.0"}, {"1.1.1.1", "8.8.8.8", "9.9.9.9", "4.4.4.4"}, {"1.1.1.1\nnameserver 6.6.6.6"}} {
		_, err := c.plan(context.Background(), ce.sysEnv, dnsChangeReq(bad...))
		assert.Equal(t, codes.InvalidArgument, code(err), bad)
	}
	st, err := c.apply(context.Background(), ce.sysEnv, dnsChangeReq("192.168.4.2", "1.1.1.1"), 60)
	require.NoError(t, err)
	b, _ := os.ReadFile(filepath.Join(ce.fs.root, "etc/resolv.conf"))
	assert.Equal(t, "search lab.example\nnameserver 192.168.4.2\nnameserver 1.1.1.1\n# my resolvers\noptions timeout:1\n", string(b), "options and comments are kept")
	assert.Equal(t, []string{"192.168.4.2"}, probed, "the first server that answers is enough")
	_, err = c.confirm(ce.sysEnv, st.ChangeId)
	require.NoError(t, err)
}

func TestDNSThatNobodyAnswersIsRolledBackAtOnce(t *testing.T) {
	ce := newChangeEnv(t)
	orig := "nameserver 192.168.4.1\n"
	writeFile(t, ce.fs.root, "etc/resolv.conf", orig)
	dnsProbe = func(context.Context, string) error { return errors.New("timeout") }
	t.Cleanup(func() { dnsProbe = probeDNSServer })
	c := newChanges(t)
	_, err := c.apply(context.Background(), ce.sysEnv, dnsChangeReq("10.9.9.9"), 60)
	require.Error(t, err)
	assert.Equal(t, codes.FailedPrecondition, code(err))
	assert.Contains(t, err.Error(), "rolled back")
	b, _ := os.ReadFile(filepath.Join(ce.fs.root, "etc/resolv.conf"))
	assert.Equal(t, orig, string(b))
	g, _ := c.get(ce.sysEnv, "")
	assert.Equal(t, changeFailed, g.State)
}

func TestDNSWithSystemdResolvedUsesADropIn(t *testing.T) {
	ce := newChangeEnv(t)
	writeFile(t, ce.fs.root, "run/systemd/resolve/stub-resolv.conf", "nameserver 127.0.0.53\n")
	require.NoError(t, os.MkdirAll(filepath.Join(ce.fs.root, "etc"), 0o755))
	require.NoError(t, os.Symlink("../run/systemd/resolve/stub-resolv.conf", filepath.Join(ce.fs.root, "etc/resolv.conf")))
	dnsProbe = func(context.Context, string) error { return nil }
	t.Cleanup(func() { dnsProbe = probeDNSServer })
	c := newChanges(t)
	_, err := c.apply(context.Background(), ce.sysEnv, dnsChangeReq("192.168.4.2"), 60)
	require.NoError(t, err)
	b, _ := os.ReadFile(filepath.Join(ce.fs.root, "etc/systemd/resolved.conf.d/pi-controller.conf"))
	assert.Equal(t, "[Resolve]\nDNS=192.168.4.2\nDomains=lab.example\n", string(b))
	assert.Contains(t, ce.commands(), "systemctl restart systemd-resolved")
}

func TestDNSIsRefusedWhereSomethingElseOwnsItOrTheNodeNetbootsWithoutAnOK(t *testing.T) {
	dnsProbe = func(context.Context, string) error { return nil }
	t.Cleanup(func() { dnsProbe = probeDNSServer })
	// NetworkManager.
	nm := newChangeEnv(t)
	writeFile(t, nm.fs.root, "run/NetworkManager/.keep", "")
	writeFile(t, nm.fs.root, "etc/resolv.conf", "nameserver 1.1.1.1\n")
	p, err := newChanges(t).plan(context.Background(), nm.sysEnv, dnsChangeReq("9.9.9.9"))
	require.NoError(t, err)
	assert.Contains(t, p.Refused, "NetworkManager")
	// A resolv.conf that something regenerates.
	gen := newChangeEnv(t)
	writeFile(t, gen.fs.root, "etc/resolv.conf", "# Generated by resolvconf\nnameserver 1.1.1.1\n")
	p, err = newChanges(t).plan(context.Background(), gen.sysEnv, dnsChangeReq("9.9.9.9"))
	require.NoError(t, err)
	assert.Contains(t, p.Refused, "written by something else")
	// A node that boots from the network needs an explicit OK.
	nb := newChangeEnv(t)
	writeFile(t, nb.fs.root, "etc/resolv.conf", "nameserver 1.1.1.1\n")
	writeFile(t, nb.fs.root, "proc/self/mounts", "10.0.0.9:/pi / nfs rw 0 0\n")
	c := newChanges(t)
	_, err = c.apply(context.Background(), nb.sysEnv, dnsChangeReq("9.9.9.9"), 60)
	assert.Equal(t, codes.FailedPrecondition, code(err))
	assert.Contains(t, err.Error(), "boots from the network")
	ok := dnsChangeReq("9.9.9.9")
	ok.AllowNetboot = true
	_, err = c.apply(context.Background(), nb.sysEnv, ok, 60)
	assert.NoError(t, err)
}

func TestAClockThatStartedInThePastDoesNotStretchTheWait(t *testing.T) {
	ce := newChangeEnv(t)
	c := newChanges(t)
	require.NoError(t, ensureJobDir(c.dir))
	old := watchCap
	watchCap = 300 * time.Millisecond
	t.Cleanup(func() { watchCap = old })
	// The deadline was written by a clock that is hours ahead of this one.
	far := &changeRecord{ID: "9-z", Kind: "hostname", Summary: "far", State: changePending, Started: time.Now(), Deadline: time.Now().Add(10 * time.Hour),
		Undo: []undoStep{{Op: "cmd", Argv: []string{"hostnamectl", "set-hostname", "back"}}}}
	c.save(far)
	c.recoverAll(ce.sysEnv)
	require.Eventually(t, func() bool { g, _ := c.get(ce.sysEnv, "9-z"); return g.State == changeReverted }, 5*time.Second, 20*time.Millisecond)
}

func TestAConfirmThatComesAfterTheTimerHasFiredIsRefused(t *testing.T) {
	ce := newChangeEnv(t)
	c := newChanges(t)
	require.NoError(t, ensureJobDir(c.dir))
	c.recovered.Do(func() {}) // this agent is already running, not just started
	rec := &changeRecord{ID: "8-y", Kind: "hostname", Summary: "x", State: changeReverting, Started: time.Now(), Undo: []undoStep{}}
	c.save(rec)
	_, err := c.confirm(ce.sysEnv, "8-y")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "rolled back")
	// A restart in that state finishes the rollback.
	c2 := &changes{dir: c.dir, timers: map[string]*time.Timer{}}
	c2.recoverAll(ce.sysEnv)
	c = c2
	g, _ := c.get(ce.sysEnv, "8-y")
	assert.Equal(t, changeReverted, g.State)
}

func TestRenamingAK3sNodeIsRefused(t *testing.T) {
	ce := newChangeEnv(t)
	c := newChanges(t)
	req := &pb.SystemChange{Kind: "hostname", Hostname: "pi-new"}
	for _, unit := range []string{"etc/systemd/system/k3s.service", "etc/systemd/system/k3s-agent.service", "var/lib/rancher/k3s/.keep"} {
		root := t.TempDir()
		e := ce.sysEnv
		e.fs = netFS{root: root}
		writeFile(t, root, unit, "")
		p, err := c.plan(context.Background(), e, req)
		require.NoError(t, err)
		assert.Contains(t, p.Refused, "K3s", unit)
	}
	// A running unit with no files we know of still counts.
	e := ce.sysEnv
	e.fs = netFS{root: t.TempDir()}
	e.has = func(b string) bool { return b == "systemctl" }
	e.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "systemctl" && len(args) == 2 && args[1] == "k3s-agent" {
			return []byte("active\n"), nil
		}
		return nil, errors.New("inactive")
	}
	p, err := c.plan(context.Background(), e, req)
	require.NoError(t, err)
	assert.Contains(t, p.Refused, "k3s-agent is running")
	// A node without K3s is renamed as before.
	e.run = func(context.Context, string, ...string) ([]byte, error) { return nil, errors.New("inactive") }
	p, err = c.plan(context.Background(), e, req)
	require.NoError(t, err)
	assert.Empty(t, p.Refused)
}

func TestTheJournalIsSyncedBeforeItIsRelied(t *testing.T) {
	// atomicWrite leaves the finished file and no temp file behind.
	d := t.TempDir()
	require.NoError(t, atomicWrite(filepath.Join(d, "a.json"), []byte("{}"), 0o600))
	ents, _ := os.ReadDir(d)
	require.Len(t, ents, 1)
	assert.Equal(t, "a.json", ents[0].Name())
}

func TestAFileEditedAfterTheChangeIsKeptBesideTheRestoredOne(t *testing.T) {
	ce := newChangeEnv(t)
	writeFile(t, ce.fs.root, "etc/hostname", "pi-04\n")
	c := newChanges(t)
	st, err := c.apply(context.Background(), ce.sysEnv, &pb.SystemChange{Kind: "hostname", Hostname: "pi-new"}, 60)
	require.NoError(t, err)
	// Something rewrites the file while the change waits.
	writeFile(t, ce.fs.root, "etc/hostname", "edited-by-hand\n")
	c.settleRevert(ce.sysEnv, c.find(st.ChangeId), "not confirmed", changeReverted)
	b, _ := os.ReadFile(filepath.Join(ce.fs.root, "etc/hostname"))
	assert.Equal(t, "pi-04\n", string(b), "the old file is put back whatever happened to it")
	kept, err := os.ReadFile(filepath.Join(ce.fs.root, "etc/hostname.pi-edited-"+st.ChangeId))
	require.NoError(t, err)
	assert.Equal(t, "edited-by-hand\n", string(kept))
	g, _ := c.get(ce.sysEnv, st.ChangeId)
	assert.Contains(t, g.Detail, "your version is kept at /etc/hostname.pi-edited-")
	assert.Equal(t, changeReverted, g.State)

	// A second pass finds the restored file and makes no copy of its own work.
	_, err = revert(context.Background(), ce.sysEnv, c.find(st.ChangeId))
	require.NoError(t, err)
	b, _ = os.ReadFile(filepath.Join(ce.fs.root, "etc/hostname"))
	assert.Equal(t, "pi-04\n", string(b))
	ents, _ := filepath.Glob(filepath.Join(ce.fs.root, "etc/hostname.pi-edited-*"))
	assert.Len(t, ents, 1)
}

func TestSettingsAndPackageWorkDoNotRunAtTheSameTime(t *testing.T) {
	ce := newChangeEnv(t)
	c := newChanges(t)
	agentJobs.mu.Lock()
	agentJobs.cur = &pkgJob{ID: "j", Action: "upgrade_all", State: jobRunning, Started: time.Now()}
	agentJobs.mu.Unlock()
	t.Cleanup(func() { agentJobs.mu.Lock(); agentJobs.cur = nil; agentJobs.mu.Unlock() })
	_, err := c.apply(context.Background(), ce.sysEnv, &pb.SystemChange{Kind: "hostname", Hostname: "pi-new"}, 60)
	assert.Equal(t, codes.FailedPrecondition, code(err))
	assert.Contains(t, err.Error(), "package job")
	agentJobs.mu.Lock()
	agentJobs.cur = nil
	agentJobs.mu.Unlock()

	// The other way round: a change that is waiting keeps a package job from starting.
	_, err = c.apply(context.Background(), ce.sysEnv, &pb.SystemChange{Kind: "hostname", Hostname: "pi-new"}, 60)
	require.NoError(t, err)
	old := changeInFlight
	changeInFlight = c.inFlight
	t.Cleanup(func() { changeInFlight = old })
	withApt := ce.sysEnv
	withApt.has = func(b string) bool { return b == "apt-get" || b == "systemctl" }
	_, err = (&packageJobs{dir: t.TempDir()}).start(context.Background(), withApt, "install", []string{"htop"}, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "settings change")
}

func TestAHandEditIsNoticedByTheNewAndTheOldJournalFormat(t *testing.T) {
	dir := t.TempDir()
	full := filepath.Join(dir, "f.conf")
	require.NoError(t, os.WriteFile(full, []byte("written by the change\n"), 0o644))
	sum := sha256.Sum256([]byte("written by the change\n"))
	for name, u := range map[string]undoStep{
		"new journal": {Op: "file", Path: "f.conf", Content: []byte("before\n"), WroteData: []byte("written by the change\n")},
		"old journal": {Op: "file", Path: "f.conf", Content: []byte("before\n"), Wrote: hex.EncodeToString(sum[:])},
	} {
		require.NoError(t, os.WriteFile(full, []byte("written by the change\n"), 0o644))
		note, kept := keepEditedCopy(full, u, "id1")
		assert.Empty(t, note, name+": untouched since the change, nothing to keep")
		assert.Empty(t, kept, name)
		require.NoError(t, os.WriteFile(full, []byte("written by the change\n# my edit\n"), 0o644))
		note, kept = keepEditedCopy(full, u, "id1")
		assert.Contains(t, note, "was edited after this change", name)
		assert.NotEmpty(t, kept, name)
		_ = os.Remove(kept)
	}
}

// TestNoSecondChangeStartsWhileAnotherWaitsOrRollsBack forces the order the engine must keep: the agent has one
// journal, a change is recorded as applying in the same step that checks for another, and a change whose time ran
// out is recorded as rolling back before its undo starts, so a timed rollback never overlaps a change being made.
func TestNoSecondChangeStartsWhileAnotherWaitsOrRollsBack(t *testing.T) {
	ce := newChangeEnv(t)
	writeFile(t, ce.fs.root, "etc/hostname", "pi-04\n")
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	inner := ce.run
	ce.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == hostnamectl && len(args) == 2 && args[1] == "pi-04" { // the undo: held until the test lets it go
			started <- struct{}{}
			<-release
		}
		return inner(ctx, name, args...)
	}
	c := newChanges(t)
	first, err := c.apply(context.Background(), ce.sysEnv, hostChange("pi-zero"), 1)
	require.NoError(t, err)

	_, err = c.apply(context.Background(), ce.sysEnv, hostChange("other-one"), 60)
	assert.Equal(t, codes.FailedPrecondition, code(err), "refused while the first waits to be confirmed")

	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("the timed rollback never started")
	}
	got, err := c.get(ce.sysEnv, first.ChangeId)
	require.NoError(t, err)
	assert.Equal(t, changeReverting, got.State, "the change is already marked as rolling back while its undo runs")
	_, err = c.apply(context.Background(), ce.sysEnv, hostChange("other-two"), 60)
	assert.Equal(t, codes.FailedPrecondition, code(err), "refused while the rollback is running")
	assert.Contains(t, c.inFlight(), "still waiting")
	_, err = c.confirm(ce.sysEnv, first.ChangeId)
	assert.Equal(t, codes.FailedPrecondition, code(err), "a late confirmation is refused, not undone after it was accepted")

	close(release)
	require.Eventually(t, func() bool { g, _ := c.get(ce.sysEnv, first.ChangeId); return g != nil && g.State == changeReverted }, 10*time.Second, 20*time.Millisecond)
	assert.Empty(t, c.inFlight())
	_, err = c.apply(context.Background(), ce.sysEnv, hostChange("other-three"), 60)
	assert.NoError(t, err, "allowed once the rollback has finished")
}

// TestASettingsChangeIsRefusedWhileADiskIsFormattedOrItsTableWritten forces the order: the lock a format and a
// partition change hold is taken before the change engine looks at its journal, so the two never overlap, and the
// other way round the engine records its change while holding the same lock, which the disk work then sees.
func TestASettingsChangeIsRefusedWhileADiskIsFormattedOrItsTableWritten(t *testing.T) {
	ce := newChangeEnv(t)
	writeFile(t, ce.fs.root, "etc/hostname", "pi-04\n")
	c := newChanges(t)

	release, busy := diskWorkStart("a partition change on /dev/sdb")
	require.Empty(t, busy)
	_, err := c.apply(context.Background(), ce.sysEnv, hostChange("pi-zero"), 60)
	assert.Equal(t, codes.FailedPrecondition, code(err))
	assert.Contains(t, err.Error(), "a partition change on /dev/sdb is running")
	assert.Empty(t, c.inFlight(), "nothing was recorded or changed")
	release()

	first, err := c.apply(context.Background(), ce.sysEnv, hostChange("pi-zero"), 60)
	require.NoError(t, err)
	assert.Empty(t, diskWorkBusy(), "the lock is let go as soon as the change is recorded")
	assert.NotEmpty(t, changeInFlightOf(c), "and the change waiting to be confirmed is what a disk change then sees")
	_, err = c.confirm(ce.sysEnv, first.ChangeId)
	require.NoError(t, err)
}

func changeInFlightOf(c *changes) string { return c.inFlight() }
