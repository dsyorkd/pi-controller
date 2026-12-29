package agent

import (
	"context"
	"errors"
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

func macReq(action, name string, ack bool) *pb.SystemChange {
	return &pb.SystemChange{Kind: "mac", MacAction: action, MacName: name, AckRisk: ack}
}

// macNode fakes AppArmor over the kernel's profile list, which aa-complain and aa-enforce rewrite.
func macNode(t *testing.T, profiles string) (sysEnv, *[]string) {
	t.Helper()
	e := fakeEnv(t, []string{aaComplain, aaEnforce}, nil)
	writeFile(t, e.fs.root, "sys/module/apparmor/parameters/enabled", "Y\n")
	writeFile(t, e.fs.root, "sys/kernel/security/apparmor/profiles", profiles)
	var mu sync.Mutex
	var calls []string
	e.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, name+" "+strings.Join(args, " "))
		if (name != aaComplain && name != aaEnforce) || len(args) != 1 {
			return nil, errors.New("not faked: " + name)
		}
		mode := map[string]string{aaComplain: "complain", aaEnforce: "enforce"}[name]
		p := filepath.Join(e.fs.root, "sys/kernel/security/apparmor/profiles")
		cur, _ := os.ReadFile(p)
		var out []string
		for _, l := range strings.Split(strings.TrimRight(string(cur), "\n"), "\n") {
			if strings.HasPrefix(l, args[0]+" (") {
				l = args[0] + " (" + mode + ")"
			}
			out = append(out, l)
		}
		return nil, os.WriteFile(p, []byte(strings.Join(out, "\n")+"\n"), 0o644)
	}
	return e, &calls
}

const macProfiles = "/usr/sbin/cupsd (enforce)\n/usr/bin/man (complain)\nlsb_release (kill)\nunconfined (unconfined)\n"

func TestRefusedAppArmorModeChanges(t *testing.T) {
	e, calls := macNode(t, macProfiles)
	for _, c := range []struct {
		req  *pb.SystemChange
		want string
	}{
		{macReq("aa_complain", "/usr/bin/man", false), "already in complain mode"},
		{macReq("aa_enforce", "/usr/sbin/cupsd", false), "already in enforce mode"},
		{macReq("aa_complain", "/usr/sbin/nothere", false), "does not list a profile"},
		{macReq("aa_complain", "lsb_release", false), "only enforce and complain are switched"},
	} {
		p, err := macChange{}.plan(context.Background(), e, c.req)
		require.NoError(t, err)
		assert.Contains(t, p.Refused, c.want, c.req.MacName)
	}
	for _, name := range []string{"", "-a", "../x", "a b", "x\ny", "/etc/../shadow"} {
		_, err := macChange{}.plan(context.Background(), e, macReq("aa_complain", name, false))
		assert.Error(t, err, name)
	}
	_, err := macChange{}.plan(context.Background(), e, macReq("disable", "/usr/sbin/cupsd", false))
	assert.Error(t, err)
	assert.Empty(t, *calls, "planning writes nothing")

	off := fakeEnv(t, []string{aaComplain, aaEnforce}, nil)
	p, _ := macChange{}.plan(context.Background(), off, macReq("aa_complain", "/usr/sbin/cupsd", false))
	assert.Contains(t, p.Refused, "not enabled")
	e2, _ := macNode(t, macProfiles)
	e2.has = func(b string) bool { return false }
	p, _ = macChange{}.plan(context.Background(), e2, macReq("aa_complain", "/usr/sbin/cupsd", false))
	assert.Contains(t, p.Refused, "apparmor-utils")
}

func TestAProfileIsPutInComplainModeAndBackUnlessConfirmed(t *testing.T) {
	e, calls := macNode(t, macProfiles)
	req := macReq("aa_complain", "/usr/sbin/cupsd", false)
	p, err := macChange{}.plan(context.Background(), e, req)
	require.NoError(t, err)
	assert.Empty(t, p.Refused)
	assert.False(t, p.NeedsAck, "complain only logs, it needs no tick")
	c := newChanges(t)
	ch, err := c.apply(context.Background(), e, req, 1)
	require.NoError(t, err)
	require.NoError(t, macChange{}.verify(context.Background(), e, req))
	require.Eventually(t, func() bool { g, _ := c.get(e, ch.ChangeId); return g != nil && g.State == changeReverted }, 10*time.Second, 20*time.Millisecond)
	mode, _ := aaModeOf(e, "/usr/sbin/cupsd")
	assert.Equal(t, "enforce", mode, "put back by the tool that is the opposite of the change")
	assert.Equal(t, []string{"aa-complain /usr/sbin/cupsd", "aa-enforce /usr/sbin/cupsd"}, *calls)
}

func TestEnforcingAProfileNeedsTheTickAndIsPutBackInComplainUnlessConfirmed(t *testing.T) {
	e, _ := macNode(t, macProfiles)
	req := macReq("aa_enforce", "/usr/bin/man", false)
	p, err := macChange{}.plan(context.Background(), e, req)
	require.NoError(t, err)
	assert.True(t, p.NeedsAck)
	assert.Contains(t, strings.Join(p.Warnings, " "), "a service can stop")
	c := newChanges(t)
	_, err = c.apply(context.Background(), e, req, 1)
	require.Error(t, err, "no tick, no change")
	mode, _ := aaModeOf(e, "/usr/bin/man")
	assert.Equal(t, "complain", mode)
	req.AckRisk = true
	ch, err := c.apply(context.Background(), e, req, 1)
	require.NoError(t, err)
	require.NoError(t, macChange{}.verify(context.Background(), e, req))
	require.Eventually(t, func() bool { g, _ := c.get(e, ch.ChangeId); return g != nil && g.State == changeReverted }, 10*time.Second, 20*time.Millisecond)
	mode, _ = aaModeOf(e, "/usr/bin/man")
	assert.Equal(t, "complain", mode)
}

func TestVerifyFailsWhenTheKernelListsAnotherMode(t *testing.T) {
	e, _ := macNode(t, macProfiles)
	assert.Error(t, macChange{}.verify(context.Background(), e, macReq("aa_complain", "/usr/sbin/cupsd", false)))
	assert.Error(t, macChange{}.verify(context.Background(), e, macReq("aa_complain", "/usr/sbin/gone", false)))
}

// seNode fakes SELinux: setenforce rewrites the kernel's enforce file and setsebool a table that getsebool reads.
func seNode(t *testing.T, mode string, bools map[string]string) (sysEnv, *[]string) {
	t.Helper()
	e := fakeEnv(t, []string{setenforceBin, setseboolBin, getseboolBin}, nil)
	writeFile(t, e.fs.root, "sys/fs/selinux/enforce", mode+"\n")
	writeFile(t, e.fs.root, "proc/self/attr/current", "system_u:system_r:unconfined_service_t:s0\x00")
	var mu sync.Mutex
	var calls []string
	e.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, name+" "+strings.Join(args, " "))
		switch {
		case name == setenforceBin && len(args) == 1:
			return nil, os.WriteFile(filepath.Join(e.fs.root, "sys/fs/selinux/enforce"), []byte(args[0]+"\n"), 0o644)
		case name == setseboolBin && len(args) == 2:
			if _, ok := bools[args[0]]; !ok {
				return []byte("Boolean " + args[0] + " is not defined"), errors.New("exit 255")
			}
			bools[args[0]] = args[1]
			return nil, nil
		case name == getseboolBin && len(args) == 1:
			v, ok := bools[args[0]]
			if !ok {
				return []byte("Error getting active value for " + args[0]), errors.New("exit 255")
			}
			return []byte(args[0] + " --> " + v + "\n"), nil
		}
		return nil, errors.New("not faked: " + name)
	}
	return e, &calls
}

func seReq(action, name string, ack bool) *pb.SystemChange {
	return &pb.SystemChange{Kind: "mac", MacAction: action, MacName: name, AckRisk: ack}
}

func TestRefusedSelinuxChanges(t *testing.T) {
	ctx := context.Background()
	e, calls := seNode(t, "1", map[string]string{"httpd_can_network_connect": "off"})
	for _, c := range []struct {
		req  *pb.SystemChange
		want string
	}{
		{seReq("se_enforce", "", true), "already enforcing"},
		{seReq("se_bool_off", "httpd_can_network_connect", false), "already off"},
		{seReq("se_bool_on", "no_such_bool", false), "does not list a boolean"},
	} {
		p, err := macChange{}.plan(ctx, e, c.req)
		require.NoError(t, err)
		assert.Contains(t, p.Refused, c.want)
	}
	for _, bad := range []*pb.SystemChange{seReq("se_permissive", "x", false), seReq("se_bool_on", "", false), seReq("se_bool_on", "a b", false), seReq("se_bool_on", "-P", false), seReq("se_bool_on", "x;y", false), seReq("se_disable", "", false)} {
		_, err := macChange{}.plan(ctx, e, bad)
		assert.Error(t, err, bad.MacAction+" "+bad.MacName)
	}
	for _, r := range *calls {
		assert.NotContains(t, r, "setenforce", "planning writes nothing")
		assert.NotContains(t, r, "setsebool")
	}
	off := fakeEnv(t, []string{setenforceBin}, nil)
	p, _ := macChange{}.plan(ctx, off, seReq("se_permissive", "", false))
	assert.Contains(t, p.Refused, "not enabled")
	noTool := fakeEnv(t, nil, nil)
	writeFile(t, noTool.fs.root, "sys/fs/selinux/enforce", "1\n")
	p, _ = macChange{}.plan(ctx, noTool, seReq("se_permissive", "", false))
	assert.Contains(t, p.Refused, "setenforce is missing")
}

func TestPermissiveModeNeedsNoTickAndIsPutBackUnlessConfirmed(t *testing.T) {
	e, calls := seNode(t, "1", nil)
	req := seReq("se_permissive", "", false)
	p, err := macChange{}.plan(context.Background(), e, req)
	require.NoError(t, err)
	assert.Empty(t, p.Refused)
	assert.False(t, p.NeedsAck)
	assert.Contains(t, strings.Join(p.Warnings, " "), "/etc/selinux/config is not changed")
	assert.Contains(t, strings.Join(p.Warnings, " "), "short-term troubleshooting only", "permissive is never presented as a fix")
	assert.Contains(t, strings.Join(p.Warnings, " "), "Do not leave SELinux off")
	c := newChanges(t)
	ch, err := c.apply(context.Background(), e, req, 1)
	require.NoError(t, err)
	require.NoError(t, macChange{}.verify(context.Background(), e, req))
	require.Eventually(t, func() bool { g, _ := c.get(e, ch.ChangeId); return g != nil && g.State == changeReverted }, 10*time.Second, 20*time.Millisecond)
	assert.Equal(t, "enforcing", seRunningMode(e))
	assert.Equal(t, []string{"setenforce 0", "setenforce 1"}, *calls)
}

func TestEnforcingNeedsTheTickAndIsPutBackPermissiveUnlessConfirmed(t *testing.T) {
	e, _ := seNode(t, "0", nil)
	req := seReq("se_enforce", "", false)
	p, err := macChange{}.plan(context.Background(), e, req)
	require.NoError(t, err)
	assert.True(t, p.NeedsAck)
	assert.Contains(t, strings.Join(p.Warnings, " "), "a service can stop")
	c := newChanges(t)
	_, err = c.apply(context.Background(), e, req, 1)
	require.Error(t, err, "no tick, no change")
	assert.Equal(t, "permissive", seRunningMode(e))
	req.AckRisk = true
	ch, err := c.apply(context.Background(), e, req, 1)
	require.NoError(t, err)
	require.NoError(t, macChange{}.verify(context.Background(), e, req))
	require.Eventually(t, func() bool { g, _ := c.get(e, ch.ChangeId); return g != nil && g.State == changeReverted }, 10*time.Second, 20*time.Millisecond)
	assert.Equal(t, "permissive", seRunningMode(e))
}

func TestABooleanIsChangedForNowAndPutBackUnlessConfirmed(t *testing.T) {
	bools := map[string]string{"httpd_can_network_connect": "off"}
	e, calls := seNode(t, "1", bools)
	req := seReq("se_bool_on", "httpd_can_network_connect", false)
	p, err := macChange{}.plan(context.Background(), e, req)
	require.NoError(t, err)
	assert.Empty(t, p.Refused)
	assert.Equal(t, []string{"setsebool httpd_can_network_connect on"}, p.Steps, "never -P: nothing is made permanent")
	c := newChanges(t)
	ch, err := c.apply(context.Background(), e, req, 1)
	require.NoError(t, err)
	require.NoError(t, macChange{}.verify(context.Background(), e, req))
	require.Eventually(t, func() bool { g, _ := c.get(e, ch.ChangeId); return g != nil && g.State == changeReverted }, 10*time.Second, 20*time.Millisecond)
	assert.Equal(t, "off", bools["httpd_can_network_connect"])
	for _, r := range *calls {
		assert.NotContains(t, r, " -P")
	}
	assert.Error(t, macChange{}.verify(context.Background(), e, req), "verify fails once it is off again")
}

func TestEnforcingIsOfferedOnlyWhenTheAgentIsNotConfined(t *testing.T) {
	ctx := context.Background()
	for label, ok := range map[string]bool{
		"system_u:system_r:unconfined_service_t:s0":             true,
		"unconfined_u:unconfined_r:unconfined_t:s0-s0:c0.c1023": true,
		"system_u:system_r:init_t:s0":                           false,
		"system_u:system_r:unconfined_service_t_evil:s0":        false,
		"kernel": false,
		"":       false,
	} {
		e, calls := seNode(t, "0", nil)
		writeFile(t, e.fs.root, "proc/self/attr/current", label)
		p, err := macChange{}.plan(ctx, e, seReq("se_enforce", "", true))
		require.NoError(t, err)
		if ok {
			assert.Empty(t, p.Refused, label)
			continue
		}
		assert.Contains(t, p.Refused, "enforcing is not offered", label)
		assert.False(t, p.NeedsAck, label)
		_, err = newChanges(t).apply(ctx, e, seReq("se_enforce", "", true), 60)
		assert.Error(t, err, "the node refuses whatever the page sends: "+label)
		assert.NotContains(t, strings.Join(*calls, "|"), "setenforce 1", label)
	}
	// no label file at all (an agent that cannot read it): cannot tell, so refuse
	e, _ := seNode(t, "0", nil)
	require.NoError(t, os.Remove(filepath.Join(e.fs.root, "proc/self/attr/current")))
	p, _ := macChange{}.plan(ctx, e, seReq("se_enforce", "", true))
	assert.Contains(t, p.Refused, "could not be read")
	// permissive stays allowed whatever the label
	conf, _ := seNode(t, "1", nil)
	writeFile(t, conf.fs.root, "proc/self/attr/current", "system_u:system_r:init_t:s0")
	p, _ = macChange{}.plan(ctx, conf, seReq("se_permissive", "", false))
	assert.Empty(t, p.Refused)
}

func TestSelinuxPlansSayTheyAreUntriedOnARealSelinuxNode(t *testing.T) {
	ctx := context.Background()
	e, _ := seNode(t, "0", nil)
	p, _ := macChange{}.plan(ctx, e, seReq("se_enforce", "", false))
	assert.Contains(t, strings.Join(p.Warnings, " "), "not been tried on a node with SELinux yet")
	assert.Contains(t, strings.Join(p.Warnings, " "), "keep another way into the node")
	b, _ := seNode(t, "1", map[string]string{"x": "off"})
	p, _ = macChange{}.plan(ctx, b, seReq("se_bool_on", "x", false))
	assert.Contains(t, strings.Join(p.Warnings, " "), "not been tried on a node with SELinux yet")
}
