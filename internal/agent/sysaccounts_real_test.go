package agent

import (
	"context"
	"os"
	"os/exec"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// A run against the real account tools on a throw-away container: PI_ACCT_REAL=1, as root, never on a real node.
func TestAccountsWithTheRealTools(t *testing.T) {
	if os.Getenv("PI_ACCT_REAL") != "1" || os.Getuid() != 0 {
		t.Skip("set PI_ACCT_REAL=1 and run as root in a throw-away container")
	}
	e := realSysEnv()
	ctx := context.Background()
	c := newChanges(t)
	t.Cleanup(func() {
		_ = exec.Command("userdel", "-r", "ana").Run()
		_ = exec.Command("groupdel", "labs").Run()
	})
	view := collectAccounts(ctx, e)
	require.True(t, view.Known)
	if !view.CanChange {
		p, err := c.plan(ctx, e, acct(acCreateGroup, "labs"))
		require.NoError(t, err)
		assert.Contains(t, p.Refused, "no useradd")
		return
	}
	t.Logf("sudo group %q, shells %v", view.SudoGroup, view.Shells)
	do := func(req func() error) {
		t.Helper()
		require.NoError(t, req())
	}
	run := func(name string, f func() error) {
		t.Run(name, func(t *testing.T) { do(f) })
	}
	applyOK := func(a string, name string, set func(*acctReq)) func() error {
		return func() error {
			r := newAcctReq(a, name)
			set(r)
			st, err := c.apply(ctx, e, r.c, 60)
			if err != nil {
				return err
			}
			_, err = c.confirm(e, st.ChangeId)
			return err
		}
	}
	run("group", applyOK(acCreateGroup, "labs", func(*acctReq) {}))
	run("user", applyOK(acCreateUser, "ana", func(r *acctReq) { r.c.AccountComment = "Ana Lyst"; r.c.AccountGroups = []string{"labs"} }))
	v := collectAccounts(ctx, e)
	ana := acctUserIn(v, "ana")
	require.NotNil(t, ana)
	assert.Equal(t, "none", ana.Password, "no password, so key only")
	assert.Equal(t, "Ana Lyst", ana.Comment)
	assert.True(t, ana.HomeExists)
	assert.Contains(t, ana.Groups, "labs")
	assert.Equal(t, "ana", ana.Groups[0], "the main group first")

	run("disable", applyOK(acDisableUser, "ana", func(*acctReq) {}))
	assert.True(t, acctUserIn(collectAccounts(ctx, e), "ana").Disabled)
	run("enable", applyOK(acEnableUser, "ana", func(*acctReq) {}))
	assert.False(t, acctUserIn(collectAccounts(ctx, e), "ana").Disabled)
	out, _ := exec.Command("chage", "-l", "ana").CombinedOutput()
	assert.Contains(t, string(out), "Account expires\t\t\t\t\t\t: never")

	if containsStr(view.Shells, "/usr/sbin/nologin") {
		run("shell", applyOK(acSetShell, "ana", func(r *acctReq) { r.c.AccountShell = "/usr/sbin/nologin" }))
		assert.Equal(t, "/usr/sbin/nologin", acctUserIn(collectAccounts(ctx, e), "ana").Shell)
		run("shell back", applyOK(acSetShell, "ana", func(r *acctReq) { r.c.AccountShell = ana.Shell }))
	}
	run("leave group", applyOK(acRemoveGroup, "ana", func(r *acctReq) { r.c.AccountGroup = "labs" }))
	assert.NotContains(t, acctUserIn(collectAccounts(ctx, e), "ana").Groups, "labs")
	run("join group", applyOK(acAddGroup, "ana", func(r *acctReq) { r.c.AccountGroup = "labs" }))
	if view.SudoGroup != "" {
		run("sudo", applyOK(acSetSudo, "ana", func(r *acctReq) { r.c.AccountSudo = "yes"; r.c.AckRisk = true }))
		assert.Contains(t, acctUserIn(collectAccounts(ctx, e), "ana").Groups, view.SudoGroup)
		run("no sudo", applyOK(acSetSudo, "ana", func(r *acctReq) { r.c.AccountSudo = "no" }))
		assert.NotContains(t, acctUserIn(collectAccounts(ctx, e), "ana").Groups, view.SudoGroup)
	}

	// Remove it, then roll the removal back: same number, shell, home and groups.
	before := *acctUserIn(collectAccounts(ctx, e), "ana")
	r := newAcctReq(acDeleteUser, "ana")
	r.c.AckRisk = true
	st, err := c.apply(ctx, e, r.c, 60)
	require.NoError(t, err)
	assert.Nil(t, acctUserIn(collectAccounts(ctx, e), "ana"))
	_, err = os.Stat(before.Home)
	require.NoError(t, err, "the home folder is kept")
	rollBack(t, c, e, st.ChangeId)
	back := acctUserIn(collectAccounts(ctx, e), "ana")
	require.NotNil(t, back)
	assert.Equal(t, before.Uid, back.Uid)
	assert.Equal(t, before.Gid, back.Gid)
	assert.Equal(t, before.Shell, back.Shell)
	assert.Equal(t, before.Home, back.Home)
	assert.ElementsMatch(t, before.Groups, back.Groups)

	// A new account that is not confirmed goes, with its home, and the roll back is safe to run twice.
	r2 := newAcctReq(acCreateUser, "ana2")
	st, err = c.apply(ctx, e, r2.c, 60)
	require.NoError(t, err)
	rollBack(t, c, e, st.ChangeId)
	rollBack(t, c, e, st.ChangeId)
	assert.Nil(t, acctUserIn(collectAccounts(ctx, e), "ana2"))
	_, err = os.Stat("/home/ana2")
	assert.True(t, os.IsNotExist(err))
	assert.Error(t, exec.Command("getent", "group", "ana2").Run(), "its own group went with it")
}

type acctReq struct{ c *pb.SystemChange }

func newAcctReq(action, name string) *acctReq { return &acctReq{c: acct(action, name)} }
