package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pb "github.com/dsyorkd/pi-controller/proto"
)

func sysctlReq(action, key, value string, mut ...func(*pb.SystemChange)) *pb.SystemChange {
	c := &pb.SystemChange{Kind: "sysctl", SysctlAction: action, SysctlKey: key, SysctlValue: value}
	for _, m := range mut {
		m(c)
	}
	return c
}

// sysctlNode is a node whose /proc/sys is a folder of files and whose sysctl tool writes them.
func sysctlNode(t *testing.T, active ...string) (sysEnv, *[]string) {
	t.Helper()
	e := fakeEnv(t, []string{"sysctl", "systemctl"}, nil)
	for k, v := range map[string]string{
		"vm/swappiness": "60", "vm/max_map_count": "65530", "net/ipv4/ip_forward": "1", "net/ipv6/conf/all/disable_ipv6": "0",
		"net/bridge/bridge-nf-call-iptables": "1", "kernel/panic": "0", "fs/inotify/max_user_watches": "8192",
	} {
		writeFile(t, e.fs.root, "proc/sys/"+k, v+"\n")
	}
	act := map[string]bool{}
	for _, a := range active {
		act[a] = true
	}
	var mu sync.Mutex
	var log []string
	e.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		mu.Lock()
		defer mu.Unlock()
		log = append(log, name+" "+strings.Join(args, " "))
		switch {
		case name == "systemctl" && len(args) == 2 && args[0] == "is-active":
			if act[args[1]] {
				return []byte("active\n"), nil
			}
			return []byte("inactive\n"), nil
		case name == "sysctl" && len(args) == 2 && args[0] == "-w":
			k, v, _ := strings.Cut(args[1], "=")
			p := filepath.Join(e.fs.root, "proc/sys", strings.ReplaceAll(k, ".", "/"))
			if _, err := os.Stat(p); err != nil {
				return []byte("cannot stat"), err
			}
			return nil, os.WriteFile(p, []byte(v+"\n"), 0o644)
		}
		return nil, os.ErrNotExist
	}
	return e, &log
}

func readOurs(e sysEnv) string {
	b, _ := os.ReadFile(filepath.Join(e.fs.root, strings.TrimPrefix(sysctlOurFile, "/")))
	return string(b)
}

func TestTheViewShowsRunningSavedAndOverridingValuesAndTheFilesInOrder(t *testing.T) {
	e, _ := sysctlNode(t)
	writeFile(t, e.fs.root, "etc/sysctl.d/10-network.conf", "# network\nvm.swappiness = 30\n")
	writeFile(t, e.fs.root, "etc/sysctl.d/90-pi-controller.conf", netplanMarker+"\nvm.max_map_count = 262144\nkernel.panic = 10\n")
	writeFile(t, e.fs.root, "usr/lib/sysctl.d/99-late.conf", "kernel/panic=0\n")
	writeFile(t, e.fs.root, "etc/sysctl.conf", "vm.max_map_count = 131072\n")
	r := collectSysctl(context.Background(), e)
	assert.True(t, r.CanChange, r.Problem)
	by := map[string]*pb.SysctlKey{}
	for _, k := range r.Keys {
		by[k.Key] = k
	}
	assert.Equal(t, "60", by["vm.swappiness"].Live)
	assert.True(t, by["vm.swappiness"].Present)
	assert.Equal(t, "262144", by["vm.max_map_count"].Saved)
	assert.Equal(t, "/etc/sysctl.conf", by["vm.max_map_count"].OverriddenBy, "the last file wins")
	assert.Equal(t, "131072", by["vm.max_map_count"].OverriddenValue)
	assert.Equal(t, "/usr/lib/sysctl.d/99-late.conf", by["kernel.panic"].OverriddenBy)
	assert.Empty(t, by["vm.swappiness"].OverriddenBy, "a file read before ours does not override it")
	assert.False(t, by["fs.inotify.max_user_instances"].Present, "a setting this kernel lacks is said to be missing")
	var order []string
	for _, f := range r.Files {
		order = append(order, f.Path)
	}
	assert.Equal(t, []string{"/etc/sysctl.d/10-network.conf", "/etc/sysctl.d/90-pi-controller.conf", "/usr/lib/sysctl.d/99-late.conf", "/etc/sysctl.conf"}, order)
	assert.True(t, r.Files[1].Ours)
	assert.Contains(t, r.Files[2].Settings, "kernel.panic = 0", "slashes in a key are read as dots")
}

func TestASettingIsWrittenToOurFileOnlyAppliedAtOnceAndPutBackUnlessConfirmed(t *testing.T) {
	e, log := sysctlNode(t)
	writeFile(t, e.fs.root, "etc/sysctl.d/10-mine.conf", "vm.swappiness = 30\n")
	writeFile(t, e.fs.root, "etc/sysctl.conf", "# mine\n")
	req := sysctlReq("set", "vm.swappiness", "10")
	p, err := sysctlChange{}.plan(context.Background(), e, req)
	require.NoError(t, err)
	require.Empty(t, p.Refused)
	assert.Contains(t, p.Before, "vm.swappiness = 60")
	assert.Contains(t, p.Warnings[0], "10-mine.conf also sets vm.swappiness")

	c := newChanges(t)
	st, err := c.apply(context.Background(), e, req, 1)
	require.NoError(t, err)
	assert.Equal(t, "10", strings.TrimSpace(mustRead(t, e, "proc/sys/vm/swappiness")))
	assert.Contains(t, readOurs(e), "vm.swappiness = 10")
	assert.True(t, strings.HasPrefix(readOurs(e), netplanMarker))
	assert.Equal(t, "vm.swappiness = 30\n", mustRead(t, e, "etc/sysctl.d/10-mine.conf"), "the person's files are never edited")
	assert.Equal(t, "# mine\n", mustRead(t, e, "etc/sysctl.conf"))
	require.NoError(t, sysctlChange{}.verify(context.Background(), e, req))
	assert.Contains(t, strings.Join(*log, "\n"), "sysctl -w vm.swappiness=10")

	// Nobody confirms: the kernel and the file go back.
	require.Eventually(t, func() bool { g, _ := c.get(e, st.ChangeId); return g != nil && g.State == changeReverted }, 10*time.Second, 20*time.Millisecond)
	assert.Equal(t, "60", strings.TrimSpace(mustRead(t, e, "proc/sys/vm/swappiness")))
	_, err = os.Stat(filepath.Join(e.fs.root, strings.TrimPrefix(sysctlOurFile, "/")))
	assert.True(t, os.IsNotExist(err))
}

func mustRead(t *testing.T, e sysEnv, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(e.fs.root, rel))
	require.NoError(t, err)
	return string(b)
}

func TestSeveralSettingsShareOneFileAndRemovingOneKeepsTheOthers(t *testing.T) {
	e, _ := sysctlNode(t)
	c := newChanges(t)
	for _, r := range []*pb.SystemChange{sysctlReq("set", "vm.swappiness", "10"), sysctlReq("set", "kernel.panic", "0"), sysctlReq("set", "vm.max_map_count", "262144")} {
		st, err := c.apply(context.Background(), e, r, 60)
		require.NoError(t, err)
		_, err = c.confirm(e, st.ChangeId)
		require.NoError(t, err)
	}
	f := readOurs(e)
	assert.Contains(t, f, "kernel.panic = 0\nvm.max_map_count = 262144\nvm.swappiness = 10\n", "sorted, one line each")

	st, err := c.apply(context.Background(), e, sysctlReq("remove", "vm.swappiness", ""), 60)
	require.NoError(t, err)
	_, err = c.confirm(e, st.ChangeId)
	require.NoError(t, err)
	f = readOurs(e)
	assert.NotContains(t, f, "swappiness")
	assert.Contains(t, f, "vm.max_map_count = 262144")
	assert.Equal(t, "10", strings.TrimSpace(mustRead(t, e, "proc/sys/vm/swappiness")), "the running value stays until the next restart")
	require.NoError(t, sysctlChange{}.verify(context.Background(), e, sysctlReq("remove", "vm.swappiness", "")))
}

func TestASettingThatIsNotAllowedOrAlreadyDoneIsRefusedAndNothingIsWritten(t *testing.T) {
	cases := map[string]struct {
		setup func(e *sysEnv, t *testing.T)
		req   *pb.SystemChange
		want  string
	}{
		"a key the page does not offer": {nil, sysctlReq("set", "kernel.modules_disabled", "1"), ""},
		"above the range":               {nil, sysctlReq("set", "vm.swappiness", "101"), ""},
		"below the range":               {nil, sysctlReq("set", "vm.max_map_count", "100"), ""},
		"not a number":                  {nil, sysctlReq("set", "vm.swappiness", "10; reboot"), ""},
		"an unknown action":             {nil, sysctlReq("delete", "vm.swappiness", "1"), ""},
		"a setting the kernel lacks":    {nil, sysctlReq("set", "fs.inotify.max_user_instances", "256"), "does not have fs.inotify.max_user_instances"},
		"a file of that name that is not ours": {func(e *sysEnv, t *testing.T) {
			writeFile(t, e.fs.root, "etc/sysctl.d/90-pi-controller.conf", "vm.swappiness = 5\n")
		}, sysctlReq("set", "vm.swappiness", "10"), "was not written by Pi Controller"},
		"overridden by a later file": {func(e *sysEnv, t *testing.T) {
			writeFile(t, e.fs.root, "etc/sysctl.d/99-tuning.conf", "vm.swappiness = 5\n")
		}, sysctlReq("set", "vm.swappiness", "10"), "99-tuning.conf sets vm.swappiness to 5 after"},
		"overridden by sysctl.conf": {func(e *sysEnv, t *testing.T) {
			writeFile(t, e.fs.root, "etc/sysctl.conf", "vm.swappiness=5\n")
		}, sysctlReq("set", "vm.swappiness", "10"), "/etc/sysctl.conf sets vm.swappiness to 5"},
		"already as asked": {func(e *sysEnv, t *testing.T) {
			writeFile(t, e.fs.root, "etc/sysctl.d/90-pi-controller.conf", netplanMarker+"\nvm.swappiness = 60\n")
		}, sysctlReq("set", "vm.swappiness", "60"), "already 60"},
		"removing what is not ours": {nil, sysctlReq("remove", "vm.swappiness", ""), "nothing to take away"},
		"no sysctl tool":            {func(e *sysEnv, t *testing.T) { e.has = func(string) bool { return false } }, sysctlReq("set", "vm.swappiness", "10"), "procps"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e, log := sysctlNode(t)
			if tc.setup != nil {
				tc.setup(&e, t)
			}
			before := readOurs(e)
			p, err := sysctlChange{}.plan(context.Background(), e, tc.req)
			if tc.want == "" {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				assert.Contains(t, p.Refused, tc.want)
			}
			_, err = newChanges(t).apply(context.Background(), e, tc.req, 60)
			require.Error(t, err)
			assert.Equal(t, before, readOurs(e), "our file is untouched")
			assert.NotContains(t, strings.Join(*log, "\n"), "sysctl -w")
		})
	}
}

func TestALaterFileThatSetsTheSameValueIsNotAProblem(t *testing.T) {
	e, _ := sysctlNode(t)
	writeFile(t, e.fs.root, "etc/sysctl.d/99-same.conf", "vm.swappiness = 10\n")
	p, err := sysctlChange{}.plan(context.Background(), e, sysctlReq("set", "vm.swappiness", "10"))
	require.NoError(t, err)
	assert.Empty(t, p.Refused)
}

func TestAMaskedFileIsNotCounted(t *testing.T) {
	e, _ := sysctlNode(t)
	require.NoError(t, os.MkdirAll(filepath.Join(e.fs.root, "etc/sysctl.d"), 0o755))
	require.NoError(t, os.Symlink("/dev/null", filepath.Join(e.fs.root, "etc/sysctl.d/99-masked.conf")))
	writeFile(t, e.fs.root, "usr/lib/sysctl.d/99-masked.conf", "vm.swappiness = 5\n")
	p, err := sysctlChange{}.plan(context.Background(), e, sysctlReq("set", "vm.swappiness", "10"))
	require.NoError(t, err)
	assert.Empty(t, p.Refused, "an earlier folder's file of the same name hides the later one; /dev/null empties it")
}

func TestTurningOffForwardingOrBridgeFilteringOnAClusterNodeIsRefused(t *testing.T) {
	for _, unit := range []string{"k3s", "k3s-agent", "docker", "containerd"} {
		for _, r := range []*pb.SystemChange{sysctlReq("set", "net.ipv4.ip_forward", "0"), sysctlReq("set", "net.bridge.bridge-nf-call-iptables", "0")} {
			e, log := sysctlNode(t, unit)
			p, err := sysctlChange{}.plan(context.Background(), e, r)
			require.NoError(t, err)
			assert.Contains(t, p.Refused, unit+" runs", unit+" "+r.SysctlKey)
			_, err = newChanges(t).apply(context.Background(), e, r, 60)
			require.Error(t, err)
			assert.NotContains(t, strings.Join(*log, "\n"), "sysctl -w")
		}
	}
	// With nothing running that needs it, it may be turned off; turning it on is always fine.
	e, _ := sysctlNode(t)
	p, err := sysctlChange{}.plan(context.Background(), e, sysctlReq("set", "net.ipv4.ip_forward", "0"))
	require.NoError(t, err)
	assert.Empty(t, p.Refused)
	e, _ = sysctlNode(t, "k3s")
	p, err = sysctlChange{}.plan(context.Background(), e, sysctlReq("set", "net.ipv4.ip_forward", "1"))
	require.NoError(t, err)
	assert.Empty(t, p.Refused, "turning it on, or saving what it is now, is fine on a cluster node")
}

func TestAValueWithAWarningNeedsTheWarningToBeConfirmed(t *testing.T) {
	e, log := sysctlNode(t)
	req := sysctlReq("set", "net.ipv6.conf.all.disable_ipv6", "1")
	p, err := sysctlChange{}.plan(context.Background(), e, req)
	require.NoError(t, err)
	require.Empty(t, p.Refused)
	assert.Contains(t, strings.Join(p.Warnings, "\n"), "removes every IPv6 address")
	assert.Contains(t, strings.Join(p.Warnings, "\n"), "tick the box")
	_, err = newChanges(t).apply(context.Background(), e, req, 60)
	require.Error(t, err)
	assert.NotContains(t, strings.Join(*log, "\n"), "sysctl -w")
	req.AckRisk = true
	_, err = newChanges(t).apply(context.Background(), e, req, 60)
	require.NoError(t, err)
	assert.Equal(t, "1", strings.TrimSpace(mustRead(t, e, "proc/sys/net/ipv6/conf/all/disable_ipv6")))

	// A harmless value of the same key needs no confirmation.
	e, _ = sysctlNode(t)
	p, _ = sysctlChange{}.plan(context.Background(), e, sysctlReq("set", "kernel.panic", "30"))
	assert.Contains(t, strings.Join(p.Warnings, "\n"), "restarts by itself")
}

func TestANetworkSettingOnANetworkBootedNodeNeedsTheNetbootYes(t *testing.T) {
	e, log := sysctlNode(t)
	writeFile(t, e.fs.root, "proc/self/mounts", "10.0.0.1:/pi / nfs4 rw 0 0\n")
	req := sysctlReq("set", "net.core.somaxconn", "1024")
	writeFile(t, e.fs.root, "proc/sys/net/core/somaxconn", "128\n")
	p, err := sysctlChange{}.plan(context.Background(), e, req)
	require.NoError(t, err)
	assert.Contains(t, p.Refused, "boots from the network")
	_, err = newChanges(t).apply(context.Background(), e, req, 60)
	require.Error(t, err)
	assert.NotContains(t, strings.Join(*log, "\n"), "sysctl -w")
	// A setting that is not about the network is fine.
	p, _ = sysctlChange{}.plan(context.Background(), e, sysctlReq("set", "vm.swappiness", "10"))
	assert.Empty(t, p.Refused)
	req.AllowNetboot = true
	p, _ = sysctlChange{}.plan(context.Background(), e, req)
	assert.Empty(t, p.Refused)
}

func TestAFailedKernelWriteLeavesNothingBehind(t *testing.T) {
	e, _ := sysctlNode(t)
	base := e.run
	e.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "sysctl" && len(args) == 2 && strings.HasSuffix(args[1], "=10") {
			return []byte("sysctl: setting key: Invalid argument"), os.ErrInvalid
		}
		return base(ctx, name, args...)
	}
	c := newChanges(t)
	_, err := c.apply(context.Background(), e, sysctlReq("set", "vm.swappiness", "10"), 60)
	require.Error(t, err)
	_, statErr := os.Stat(filepath.Join(e.fs.root, strings.TrimPrefix(sysctlOurFile, "/")))
	assert.True(t, os.IsNotExist(statErr), "the file is put back when the kernel refuses")
	assert.Equal(t, "60", strings.TrimSpace(mustRead(t, e, "proc/sys/vm/swappiness")))
}

func TestTurningIPv6OffIsRefusedWhereTheNodeDependsOnIt(t *testing.T) {
	v6 := "ipv6_route"
	defaultV6 := "00000000000000000000000000000000 00 00000000000000000000000000000000 00 fe800000000000000000000000000001 00000064 00000001 00000000 00000003 eth0\n"
	rejectLo := "00000000000000000000000000000000 00 00000000000000000000000000000000 00 00000000000000000000000000000000 ffffffff 00000001 00000000 00200200 lo\n"
	cases := map[string]func(t *testing.T, e sysEnv) context.Context{
		"the controller calls over IPv6": func(t *testing.T, e sysEnv) context.Context {
			return fromController(context.Background(), "2001:db8::5")
		},
		"the controller calls over a mapped IPv6 address": func(t *testing.T, e sysEnv) context.Context {
			return fromController(context.Background(), "[2001:db8::5]")
		},
		"the default route is IPv6": func(t *testing.T, e sysEnv) context.Context {
			writeFile(t, e.fs.root, "proc/net/"+v6, rejectLo+defaultV6)
			return context.Background()
		},
		"K3s uses an IPv6 node address": func(t *testing.T, e sysEnv) context.Context {
			writeFile(t, e.fs.root, "etc/rancher/k3s/config.yaml", "node-ip: 10.0.0.5,fd00::5\n")
			return context.Background()
		},
		"the root is on NFS over IPv6": func(t *testing.T, e sysEnv) context.Context {
			writeFile(t, e.fs.root, "proc/self/mounts", "[fd00::1]:/pi / nfs4 rw 0 0\n")
			return context.Background()
		},
	}
	for name, setup := range cases {
		e, log := sysctlNode(t)
		ctx := setup(t, e)
		req := sysctlReq("set", "net.ipv6.conf.all.disable_ipv6", "1")
		req.AckRisk, req.AllowNetboot = true, true
		p, err := sysctlChange{}.plan(ctx, e, req)
		require.NoError(t, err, name)
		assert.Contains(t, p.Refused, "cut this node off", name)
		_, err = newChanges(t).apply(ctx, e, req, 60)
		assert.Error(t, err, name)
		assert.NotContains(t, strings.Join(*log, "\n"), "sysctl -w", name)
	}

	// An IPv4 caller, an IPv4 default route and a reject route on lo do not stop it; turning IPv6 on never does.
	e, _ := sysctlNode(t)
	writeFile(t, e.fs.root, "proc/net/"+v6, rejectLo)
	req := sysctlReq("set", "net.ipv6.conf.all.disable_ipv6", "1")
	p, err := sysctlChange{}.plan(fromController(context.Background(), "10.0.0.2"), e, req)
	require.NoError(t, err)
	assert.Empty(t, p.Refused)
	assert.Contains(t, strings.Join(p.Warnings, "\n"), "do not come back by themselves")
	e, _ = sysctlNode(t)
	writeFile(t, e.fs.root, "proc/net/"+v6, defaultV6)
	writeFile(t, e.fs.root, "proc/sys/net/ipv6/conf/all/disable_ipv6", "1\n")
	p, err = sysctlChange{}.plan(fromController(context.Background(), "2001:db8::5"), e, sysctlReq("set", "net.ipv6.conf.all.disable_ipv6", "0"))
	require.NoError(t, err)
	assert.Empty(t, p.Refused)
}
