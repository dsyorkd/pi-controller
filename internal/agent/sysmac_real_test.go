package agent

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRealAppArmorModeChange switches a real AppArmor profile between complain and enforce with the real
// aa-complain and aa-enforce, in a throw-away container on a kernel with AppArmor (PI_APPARMOR_REAL=1,
// PI_APPARMOR_REQUIRE=1 makes a kernel without it a failure). The profile is one the test writes and loads itself,
// for a program that does not exist, so nothing running is confined by it.
func TestRealAppArmorModeChange(t *testing.T) {
	if os.Getenv("PI_APPARMOR_REAL") != "1" {
		t.Skip("set PI_APPARMOR_REAL=1 (as root, with apparmor and apparmor-utils) to run against the real kernel")
	}
	for _, b := range []string{"apparmor_parser", aaComplain, aaEnforce} {
		if _, err := exec.LookPath(b); err != nil {
			t.Skip(b + " is not installed")
		}
	}
	e := realSysEnv()
	if a := collectAppArmor(e); !a.Present || !a.Known {
		if os.Getenv("PI_APPARMOR_REQUIRE") == "1" {
			t.Fatalf("this kernel has no usable AppArmor: present=%v known=%v", a.Present, a.Known)
		}
		t.Skip("this kernel has no usable AppArmor")
	}
	const name = "pictl-test"
	file := filepath.Join("/etc/apparmor.d", name)
	require.NoError(t, os.MkdirAll("/etc/apparmor.d", 0o755))
	require.NoError(t, os.WriteFile(file, []byte("profile "+name+" /usr/local/bin/pictl-no-such-program {\n}\n"), 0o644))
	t.Cleanup(func() {
		_ = exec.Command("apparmor_parser", "-R", file).Run()
		_ = os.Remove(file)
		_ = os.Remove(filepath.Join("/etc/apparmor.d/force-complain", name))
	})
	out, err := exec.Command("apparmor_parser", "-r", file).CombinedOutput()
	require.NoError(t, err, "loading the test profile: %s", out)
	mode, ok := aaModeOf(e, name)
	require.True(t, ok, "the kernel lists the test profile")
	require.Equal(t, "enforce", mode)

	ctx := context.Background()
	c := newChanges(t)
	to := func(action string, ack bool, confirm int) *changeResult {
		t.Helper()
		ch := macReq(action, name, ack)
		p, err := c.plan(ctx, e, ch)
		require.NoError(t, err)
		t.Logf("plan %s: refused=%q steps=%v", action, p.Refused, p.Steps)
		require.Empty(t, p.Refused)
		st, err := c.apply(ctx, e, ch, confirm)
		require.NoError(t, err)
		require.NoError(t, macChange{}.verify(ctx, e, ch))
		return &changeResult{id: st.ChangeId}
	}

	r := to("aa_complain", false, 60)
	mode, _ = aaModeOf(e, name)
	assert.Equal(t, "complain", mode)
	_, err = c.confirm(e, r.id)
	require.NoError(t, err)
	mode, _ = aaModeOf(e, name)
	assert.Equal(t, "complain", mode, "a confirmed change stays")

	r = to("aa_enforce", true, 60)
	mode, _ = aaModeOf(e, name)
	assert.Equal(t, "enforce", mode)
	_, err = c.confirm(e, r.id)
	require.NoError(t, err)

	// Not confirmed: the node puts the profile back by itself.
	r = to("aa_complain", false, 1)
	require.Eventually(t, func() bool { g, _ := c.get(e, r.id); return g != nil && g.State == changeReverted }, 30*time.Second, 200*time.Millisecond)
	mode, _ = aaModeOf(e, name)
	assert.Equal(t, "enforce", mode, "rolled back to enforce")
}

type changeResult struct{ id string }
