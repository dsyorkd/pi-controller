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
