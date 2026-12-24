package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// acctNode is the SSH test node with fixed ids, shells, the account tools and a stand-in for them that edits the
// same files the real tools do.
type acctSim struct {
	mu   sync.Mutex
	root string
	cmds []string
}

func (s *acctSim) rd(rel string) []string {
	b, _ := os.ReadFile(filepath.Join(s.root, rel))
	return lines(b)
}

func (s *acctSim) wr(rel string, l []string) {
	_ = os.WriteFile(filepath.Join(s.root, rel), []byte(strings.Join(l, "\n")+"\n"), 0o644)
}

func (s *acctSim) uidOf(name string) (uid, gid string, ok bool) {
	for _, l := range s.rd("etc/passwd") {
		if f := strings.Split(l, ":"); f[0] == name {
			return f[2], f[3], true
		}
	}
	return "", "", false
}

func (s *acctSim) groupHas(name string) bool {
	for _, l := range s.rd("etc/group") {
		if strings.Split(l, ":")[0] == name {
			return true
		}
	}
	return false
}

func (s *acctSim) setMembers(user, group string, add bool) error {
	gl := s.rd("etc/group")
	for i, l := range gl {
		f := strings.Split(l, ":")
		if f[0] != group {
			continue
		}
		var ms []string
		had := false
		for _, m := range strings.Split(f[3], ",") {
			if m == user {
				had = true
			} else if m != "" {
				ms = append(ms, m)
			}
		}
		if add {
			ms = append(ms, user)
		} else if !had {
			return fmt.Errorf("gpasswd: user '%s' is not a member of '%s'", user, group)
		}
		f[3] = strings.Join(ms, ",")
		gl[i] = strings.Join(f, ":")
		s.wr("etc/group", gl)
		return nil
	}
	return fmt.Errorf("gpasswd: group '%s' does not exist", group)
}

func flagVal(args []string, flag string) string {
	for i, a := range args {
		if a == flag && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

func (s *acctSim) run(name string, args ...string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cmds = append(s.cmds, name+" "+strings.Join(args, " "))
	user := args[len(args)-1]
	fail := func(f string, a ...any) ([]byte, error) {
		return []byte(fmt.Sprintf(f, a...)), errors.New("exit status 9")
	}
	switch name {
	case "useradd":
		if _, _, ok := s.uidOf(user); ok {
			return fail("useradd: user '%s' already exists", user)
		}
		uid, gid := flagVal(args, "-u"), flagVal(args, "-g")
		if uid == "" {
			uid = "1500"
		}
		if gid == "" { // -U: the group gets the same number when it is free, as the real tool does
			n, _ := strconv.Atoi(uid)
			taken := func(n int) bool {
				for _, l := range s.rd("etc/group") {
					if strings.Split(l, ":")[2] == strconv.Itoa(n) {
						return true
					}
				}
				return false
			}
			for taken(n) {
				n++
			}
			gid = strconv.Itoa(n)
			s.wr("etc/group", append(s.rd("etc/group"), fmt.Sprintf("%s:x:%s:", user, gid)))
		} else if !func() bool {
			for _, l := range s.rd("etc/group") {
				if strings.Split(l, ":")[2] == gid {
					return true
				}
			}
			return false
		}() {
			return fail("useradd: group '%s' does not exist", gid)
		}
		home := flagVal(args, "-d")
		s.wr("etc/passwd", append(s.rd("etc/passwd"), fmt.Sprintf("%s:x:%s:%s:%s:%s:%s", user, uid, gid, flagVal(args, "-c"), home, flagVal(args, "-s"))))
		s.wr("etc/shadow", append(s.rd("etc/shadow"), user+":!:19000:0:99999:7:::"))
		for _, a := range args {
			if a == "-m" {
				_ = os.MkdirAll(filepath.Join(s.root, home), 0o755)
			}
		}
		for _, g := range strings.Split(flagVal(args, "-G"), ",") {
			if g != "" {
				if err := s.setMembers(user, g, true); err != nil {
					return fail("%v", err)
				}
			}
		}
	case "userdel":
		uid, gid, ok := s.uidOf(user)
		if !ok {
			return fail("userdel: user '%s' does not exist", user)
		}
		var home string
		var keep []string
		for _, l := range s.rd("etc/passwd") {
			if f := strings.Split(l, ":"); f[0] == user {
				home = f[5]
			} else {
				keep = append(keep, l)
			}
		}
		s.wr("etc/passwd", keep)
		var sh []string
		for _, l := range s.rd("etc/shadow") {
			if strings.Split(l, ":")[0] != user {
				sh = append(sh, l)
			}
		}
		s.wr("etc/shadow", sh)
		var gl []string
		for _, l := range s.rd("etc/group") {
			f := strings.Split(l, ":")
			if f[0] == user && f[2] == gid && f[3] == "" {
				continue
			}
			var ms []string
			for _, m := range strings.Split(f[3], ",") {
				if m != user && m != "" {
					ms = append(ms, m)
				}
			}
			f[3] = strings.Join(ms, ",")
			gl = append(gl, strings.Join(f, ":"))
		}
		s.wr("etc/group", gl)
		_ = uid
		if args[0] == "-r" {
			_ = os.RemoveAll(filepath.Join(s.root, home))
		}
	case "usermod", "chage":
		if _, _, ok := s.uidOf(user); !ok {
			return fail("%s: user '%s' does not exist", name, user)
		}
		sh := s.rd("etc/shadow")
		pw := s.rd("etc/passwd")
		for i, l := range sh {
			f := strings.Split(l, ":")
			if f[0] != user {
				continue
			}
			switch {
			case name == "usermod" && args[0] == "-L":
				f[1] = "!" + f[1]
			case name == "usermod" && args[0] == "-U":
				f[1] = strings.TrimPrefix(f[1], "!")
				if f[1] == "" {
					return fail("usermod: unlocking the user's password would result in a passwordless account.")
				}
			case name == "chage":
				if args[1] == "-1" {
					f[7] = ""
				} else {
					f[7] = args[1]
				}
			}
			sh[i] = strings.Join(f, ":")
		}
		s.wr("etc/shadow", sh)
		if name == "usermod" && args[0] == "-s" {
			for i, l := range pw {
				if f := strings.Split(l, ":"); f[0] == user {
					f[6] = args[1]
					pw[i] = strings.Join(f, ":")
				}
			}
			s.wr("etc/passwd", pw)
		}
	case "gpasswd":
		if _, _, ok := s.uidOf(args[1]); !ok {
			return fail("gpasswd: user '%s' does not exist", args[1])
		}
		if err := s.setMembers(args[1], args[2], args[0] == "-a"); err != nil {
			return fail("%v", err)
		}
	case "groupadd":
		if s.groupHas(user) {
			return fail("groupadd: group '%s' already exists", user)
		}
		gid := flagVal(args, "-g")
		if gid == "" {
			gid = "1600"
		}
		s.wr("etc/group", append(s.rd("etc/group"), fmt.Sprintf("%s:x:%s:", user, gid)))
	case "groupdel":
		if !s.groupHas(user) {
			return fail("groupdel: group '%s' does not exist", user)
		}
		var gl []string
		for _, l := range s.rd("etc/group") {
			if strings.Split(l, ":")[0] != user {
				gl = append(gl, l)
			}
		}
		s.wr("etc/group", gl)
	default:
		return nil, errors.New("not faked: " + name)
	}
	return nil, nil
}

func (s *acctSim) seen(sub string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.cmds {
		if strings.Contains(c, sub) {
			return true
		}
	}
	return false
}

const acctPw = "$6$salt$SECRETHASHVALUE"

func acctNode(t *testing.T) (sysEnv, *acctSim) {
	t.Helper()
	e, _, _, _ := sshNode(t)
	root := e.fs.root
	writeFile(t, root, "etc/passwd", "root:x:0:0:root:/root:/bin/bash\npi:x:1000:1000:Pi User:/home/pi:/bin/bash\ndeploy:x:1001:1001::/home/deploy:/bin/sh\nwww:x:33:33::/var/www:/usr/sbin/nologin\n")
	writeFile(t, root, "etc/group", "root:x:0:\nwww:x:33:\nsudo:x:27:pi\ndocker:x:998:\npi:x:1000:\ndeploy:x:1001:\ndevs:x:1002:deploy\nempty:x:1003:\n")
	writeFile(t, root, "etc/shadow", "root:*:19000:0:99999:7:::\npi:"+acctPw+":19000:0:99999:7:::\ndeploy:!:19000:0:99999:7:::\nwww:*:19000:0:99999:7:::\n")
	writeFile(t, root, "etc/shells", "# shells\n/bin/sh\n/bin/bash\n/usr/sbin/nologin\n/bin/missing\n")
	for _, f := range []string{"bin/sh", "bin/bash", "usr/sbin/nologin"} {
		writeFile(t, root, f, "")
	}
	writeFile(t, root, "etc/sudoers", "root ALL=(ALL:ALL) ALL\n%sudo ALL=(ALL:ALL) ALL\n")
	require.NoError(t, os.MkdirAll(filepath.Join(root, "home"), 0o755))
	sim := &acctSim{root: root}
	old := e.run
	e.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		switch name {
		case "useradd", "usermod", "userdel", "groupadd", "groupdel", "gpasswd", "chage":
			return sim.run(name, args...)
		}
		return old(ctx, name, args...)
	}
	oldHas := e.has
	e.has = func(b string) bool {
		switch b {
		case "useradd", "usermod", "userdel", "groupadd", "groupdel", "gpasswd", "chage":
			return true
		}
		return oldHas(b)
	}
	return e, sim
}

func acct(action, name string) *pb.SystemChange {
	return &pb.SystemChange{Kind: "account", AccountAction: action, AccountName: name}
}

func acctRefused(t *testing.T, e sysEnv, c *pb.SystemChange) string {
	t.Helper()
	p, err := newChanges(t).plan(context.Background(), e, c)
	require.NoError(t, err)
	return p.Refused
}

func rollBack(t *testing.T, c *changes, e sysEnv, id string) {
	t.Helper()
	rec := c.find(id)
	require.NotNil(t, rec)
	c.settleRevert(e, rec, "test", changeReverted)
	g, err := c.get(e, id)
	require.NoError(t, err)
	assert.Equal(t, changeReverted, g.State, g.Detail)
}

func TestTheAccountViewListsUsersAndGroupsWithoutAnyPasswordHash(t *testing.T) {
	e, _ := acctNode(t)
	r := collectAccounts(context.Background(), e)
	require.True(t, r.Known)
	assert.True(t, r.CanChange)
	assert.Equal(t, "sudo", r.SudoGroup)
	assert.Contains(t, r.Shells, "/bin/bash")
	assert.NotContains(t, r.Shells, "/bin/missing", "a shell that is not there is not offered")
	pi := acctUserIn(r, "pi")
	require.NotNil(t, pi)
	assert.Equal(t, "set", pi.Password)
	assert.True(t, pi.Sudo)
	assert.Equal(t, "Pi User", pi.Comment)
	assert.Equal(t, []string{"pi", "sudo"}, pi.Groups, "the main group first")
	assert.False(t, pi.System)
	assert.Equal(t, "none", acctUserIn(r, "deploy").Password, "key only")
	assert.True(t, acctUserIn(r, "www").System)
	assert.True(t, pi.HomeExists)
	assert.False(t, acctUserIn(r, "deploy").HomeExists)
	b := fmt.Sprintf("%v", r)
	assert.NotContains(t, b, "SECRETHASH")
	var devs *pb.AccountGroup
	for _, g := range r.Groups {
		if g.Name == "devs" {
			devs = g
		}
	}
	require.NotNil(t, devs)
	assert.Equal(t, []string{"deploy"}, devs.Members)
	assert.False(t, devs.System)
}

func TestAnAccountIsMadeWithItsOwnGroupAndRolledBackWhole(t *testing.T) {
	e, sim := acctNode(t)
	c := newChanges(t)
	req := acct(acCreateUser, "ana")
	req.AccountComment = "Ana Lyst"
	req.AccountGroups = []string{"devs"}
	p, err := c.plan(context.Background(), e, req)
	require.NoError(t, err)
	require.Empty(t, p.Refused)
	assert.Contains(t, p.After, "/home/ana")
	assert.Contains(t, strings.Join(p.Warnings, "|"), "no password")
	st, err := c.apply(context.Background(), e, req, 60)
	require.NoError(t, err)
	r := collectAccounts(context.Background(), e)
	ana := acctUserIn(r, "ana")
	require.NotNil(t, ana)
	assert.Equal(t, "/bin/bash", ana.Shell)
	assert.Equal(t, []string{"ana", "devs"}, ana.Groups)
	assert.Equal(t, "Ana Lyst", ana.Comment)
	require.NoError(t, accountChange{}.verify(context.Background(), e, req))
	_, err = os.Stat(filepath.Join(e.fs.root, "home/ana"))
	require.NoError(t, err)
	// Nobody confirms: the account, its group and its home go.
	rollBack(t, c, e, st.ChangeId)
	assert.Nil(t, acctUserIn(collectAccounts(context.Background(), e), "ana"))
	_, err = os.Stat(filepath.Join(e.fs.root, "home/ana"))
	assert.True(t, os.IsNotExist(err))
	assert.True(t, sim.seen("userdel -r ana"))
}

func TestAccountsThatCannotBeMadeAreRefusedWithTheReason(t *testing.T) {
	e, _ := acctNode(t)
	require.NoError(t, os.MkdirAll(filepath.Join(e.fs.root, "home/taken"), 0o755))
	with := func(f func(c *pb.SystemChange)) *pb.SystemChange {
		c := acct(acCreateUser, "ana")
		f(c)
		return c
	}
	for name, tc := range map[string]struct {
		c    *pb.SystemChange
		want string
	}{
		"exists":        {acct(acCreateUser, "pi"), "already exists"},
		"group exists":  {acct(acCreateUser, "devs"), "a group named devs"},
		"home exists":   {acct(acCreateUser, "taken"), "already exists"},
		"unknown shell": {with(func(c *pb.SystemChange) { c.AccountShell = "/bin/zsh" }), "listed in /etc/shells"},
		"missing shell": {with(func(c *pb.SystemChange) { c.AccountShell = "/bin/missing" }), "listed in /etc/shells"},
		"unknown group": {with(func(c *pb.SystemChange) { c.AccountGroups = []string{"nope"} }), "no group named nope"},
		"docker":        {with(func(c *pb.SystemChange) { c.AccountGroups = []string{"docker"} }), "amounts to root"},
		"sudo no ack":   {with(func(c *pb.SystemChange) { c.AccountSudo = "yes" }), "run anything as root"},
	} {
		assert.Contains(t, acctRefused(t, e, tc.c), tc.want, name)
	}
	ok := with(func(c *pb.SystemChange) { c.AccountSudo = "yes"; c.AckRisk = true })
	assert.Empty(t, acctRefused(t, e, ok))
	_, err := newChanges(t).plan(context.Background(), e, with(func(c *pb.SystemChange) { c.AccountName = "x;rm -rf /" }))
	require.Error(t, err)
	for _, bad := range []string{"-n", "Bob", "a b", "", strings.Repeat("a", 33), "ana\nroot"} {
		_, err := newChanges(t).plan(context.Background(), e, acct(acCreateUser, bad))
		assert.Error(t, err, bad)
	}
	c := with(func(c *pb.SystemChange) { c.AccountComment = "a:b" })
	_, err = newChanges(t).plan(context.Background(), e, c)
	assert.Error(t, err, "a colon would break the passwd line")
}

func TestTheLastWayInIsNeverRemovedLockedOrLeftWithoutSudo(t *testing.T) {
	e, _ := acctNode(t)
	del := acct(acDeleteUser, "pi")
	del.AckRisk = true
	assert.Contains(t, acctRefused(t, e, del), "nobody who can log in by key and use sudo")
	dis := acct(acDisableUser, "pi")
	assert.Contains(t, acctRefused(t, e, dis), "nobody who can log in by key and use sudo")
	sh := acct(acSetShell, "pi")
	sh.AccountShell = "/usr/sbin/nologin"
	assert.Contains(t, acctRefused(t, e, sh), "nobody who can log in by key and use sudo")
	rm := acct(acRemoveGroup, "pi")
	rm.AccountGroup = "sudo"
	assert.Contains(t, acctRefused(t, e, rm), "nobody who can log in by key and use sudo")
	sd := acct(acSetSudo, "pi")
	sd.AccountSudo = "no"
	assert.Contains(t, acctRefused(t, e, sd), "nobody who can log in by key and use sudo")
	// An account nobody counts on can go, and a login shell can still be swapped.
	d := acct(acDeleteUser, "deploy")
	d.AckRisk = true
	assert.Empty(t, acctRefused(t, e, d))
	sh2 := acct(acSetShell, "pi")
	sh2.AccountShell = "/bin/sh"
	assert.Empty(t, acctRefused(t, e, sh2))
}

func TestAnotherWayInLetsTheFirstOneGo(t *testing.T) {
	e, _ := acctNode(t)
	key, _ := newPubKey(t, "deploy@ci")
	root := e.fs.root
	writeFile(t, root, "home/deploy/.ssh/authorized_keys", key+"\n")
	require.NoError(t, os.Chmod(filepath.Join(root, "home/deploy/.ssh"), 0o700))
	require.NoError(t, os.Chmod(filepath.Join(root, "home/deploy/.ssh/authorized_keys"), 0o600))
	// deploy has a key but no sudo: still not a way in.
	assert.Contains(t, acctRefused(t, e, acct(acDisableUser, "pi")), "nobody")
	give := acct(acSetSudo, "deploy")
	give.AccountSudo = "yes"
	give.AckRisk = true
	c := newChanges(t)
	_, err := c.apply(context.Background(), e, give, 60)
	require.NoError(t, err)
	assert.True(t, acctUserIn(collectAccounts(context.Background(), e), "deploy").Sudo)
	// deploy's password is locked ("!"), so sudo needs a rule: with a NOPASSWD rule it counts.
	assert.Contains(t, acctRefused(t, e, acct(acDisableUser, "pi")), "nobody", "sudo that asks for a password it does not have is no way in")
	writeFile(t, root, "etc/sudoers", "root ALL=(ALL:ALL) ALL\n%sudo ALL=(ALL:ALL) ALL\ndeploy ALL=(ALL) NOPASSWD: ALL\n")
	assert.Contains(t, acctRefused(t, e, acct(acDisableUser, "pi")), "nobody", "a locked account is turned away whatever sudo says")
	writeFile(t, root, "etc/shadow", "root:*:19000:0:99999:7:::\npi:"+acctPw+":19000:0:99999:7:::\ndeploy:"+acctPw+":19000:0:99999:7:::\nwww:*:19000:0:99999:7:::\n")
	assert.Empty(t, acctRefused(t, e, acct(acDisableUser, "pi")))
}

func TestSwitchingAnAccountOffAndOnPutsTheOldExpiryBack(t *testing.T) {
	e, sim := acctNode(t)
	c := newChanges(t)
	req := acct(acDisableUser, "deploy")
	st, err := c.apply(context.Background(), e, req, 60)
	require.NoError(t, err)
	u := acctUserIn(collectAccounts(context.Background(), e), "deploy")
	assert.True(t, u.Disabled)
	assert.False(t, sim.seen("usermod -L deploy"), "a key-only account has no password to lock")
	assert.Contains(t, acctRefused(t, e, req), "already switched off")
	_, err = c.confirm(e, st.ChangeId)
	require.NoError(t, err)

	on := acct(acEnableUser, "deploy")
	st, err = c.apply(context.Background(), e, on, 60)
	require.NoError(t, err)
	assert.False(t, acctUserIn(collectAccounts(context.Background(), e), "deploy").Disabled)
	// Not confirmed: back to switched off.
	rollBack(t, c, e, st.ChangeId)
	assert.True(t, acctUserIn(collectAccounts(context.Background(), e), "deploy").Disabled)
	assert.Contains(t, acctRefused(t, e, acct(acEnableUser, "www")), "system account")
}

func TestAnAccountWithAPasswordIsLockedAndUnlockedAsWell(t *testing.T) {
	e, sim := acctNode(t)
	// Give pi a second sudo way in so it may be switched off.
	require.NoError(t, os.WriteFile(filepath.Join(e.fs.root, "etc/sudoers"), []byte("root ALL=(ALL) ALL\n%sudo ALL=(ALL) ALL\n"), 0o644))
	key, _ := newPubKey(t, "ana")
	_ = key
	writeFile(t, e.fs.root, "etc/passwd", "root:x:0:0:root:/root:/bin/bash\npi:x:1000:1000:Pi User:/home/pi:/bin/bash\nsam:x:1004:1004::/home/sam:/bin/bash\n")
	writeFile(t, e.fs.root, "etc/group", "root:x:0:\nsudo:x:27:\nsam:x:1004:\npi:x:1000:\n")
	writeFile(t, e.fs.root, "etc/shadow", "root:*:19000:0:99999:7:::\npi:"+acctPw+":19000:0:99999:7:::\nsam:"+acctPw+":19000:0:99999:7:::\n")
	c := newChanges(t)
	st, err := c.apply(context.Background(), e, acct(acDisableUser, "sam"), 60)
	require.NoError(t, err)
	assert.True(t, sim.seen("usermod -L sam"))
	assert.Equal(t, "locked", acctUserIn(collectAccounts(context.Background(), e), "sam").Password)
	_, err = c.confirm(e, st.ChangeId)
	require.NoError(t, err)
	_, err = c.apply(context.Background(), e, acct(acEnableUser, "sam"), 60)
	require.NoError(t, err)
	u := acctUserIn(collectAccounts(context.Background(), e), "sam")
	assert.Equal(t, "set", u.Password)
	assert.False(t, u.Disabled)
}

func TestRemovingAnAccountKeepsTheHomeAndARollBackBringsTheAccountBackWithItsGroups(t *testing.T) {
	e, sim := acctNode(t)
	require.NoError(t, os.MkdirAll(filepath.Join(e.fs.root, "home/deploy"), 0o755))
	req := acct(acDeleteUser, "deploy")
	assert.Contains(t, acctRefused(t, e, req), "confirm", "needs the acknowledgement")
	req.AckRisk = true
	c := newChanges(t)
	p, err := c.plan(context.Background(), e, req)
	require.NoError(t, err)
	assert.Contains(t, strings.Join(p.Warnings, "|"), "stay, owned by user number 1001")
	st, err := c.apply(context.Background(), e, req, 60)
	require.NoError(t, err)
	assert.Nil(t, acctUserIn(collectAccounts(context.Background(), e), "deploy"))
	_, err = os.Stat(filepath.Join(e.fs.root, "home/deploy"))
	require.NoError(t, err, "the home folder is kept")
	assert.False(t, sim.seen("userdel -r"))
	rollBack(t, c, e, st.ChangeId)
	back := acctUserIn(collectAccounts(context.Background(), e), "deploy")
	require.NotNil(t, back)
	assert.EqualValues(t, 1001, back.Uid)
	assert.EqualValues(t, 1001, back.Gid)
	assert.Equal(t, "/bin/sh", back.Shell)
	assert.Equal(t, "/home/deploy", back.Home)
	assert.ElementsMatch(t, []string{"deploy", "devs"}, back.Groups)
	assert.Equal(t, "none", back.Password, "the password is not kept, so the account comes back with none")
}

func TestARollBackThatRunsAgainIsSafe(t *testing.T) {
	e, _ := acctNode(t)
	c := newChanges(t)
	req := acct(acDeleteUser, "deploy")
	req.AckRisk = true
	st, err := c.apply(context.Background(), e, req, 60)
	require.NoError(t, err)
	for i := 0; i < 2; i++ {
		rollBack(t, c, e, st.ChangeId)
	}
	assert.NotNil(t, acctUserIn(collectAccounts(context.Background(), e), "deploy"))
}

func TestGroupMembershipSudoAndGroupsThemselves(t *testing.T) {
	e, _ := acctNode(t)
	c := newChanges(t)
	add := acct(acAddGroup, "deploy")
	add.AccountGroup = "docker"
	assert.Contains(t, acctRefused(t, e, add), "amounts to root")
	add.AckRisk = true
	assert.Empty(t, acctRefused(t, e, add))
	dup := acct(acAddGroup, "deploy")
	dup.AccountGroup = "devs"
	assert.Contains(t, acctRefused(t, e, dup), "already in")
	prim := acct(acRemoveGroup, "deploy")
	prim.AccountGroup = "deploy"
	assert.Contains(t, acctRefused(t, e, prim), "main group")
	assert.Contains(t, acctRefused(t, e, acct(acDeleteGroup, "devs")), "still has members")
	out := acct(acRemoveGroup, "deploy")
	out.AccountGroup = "devs"
	st, err := c.apply(context.Background(), e, out, 60)
	require.NoError(t, err)
	_, err = c.confirm(e, st.ChangeId)
	require.NoError(t, err)
	assert.NotContains(t, acctUserIn(collectAccounts(context.Background(), e), "deploy").Groups, "devs")

	root := acct(acAddGroup, "root")
	root.AccountGroup = "devs"
	assert.Contains(t, acctRefused(t, e, root), "root's groups")

	mk := acct(acCreateGroup, "labs")
	st, err = c.apply(context.Background(), e, mk, 60)
	require.NoError(t, err)
	_, err = c.confirm(e, st.ChangeId)
	require.NoError(t, err)
	assert.Contains(t, acctRefused(t, e, mk), "already exists")
	assert.Empty(t, acctRefused(t, e, acct(acDeleteGroup, "labs")))
	for name, want := range map[string]string{"deploy": "main group", "docker": "system group", "nope": "no group"} {
		assert.Contains(t, acctRefused(t, e, acct(acDeleteGroup, name)), want, name)
	}
	assert.Empty(t, acctRefused(t, e, acct(acDeleteGroup, "empty")))
}

func TestAccountsAreNotChangedWithoutTheTools(t *testing.T) {
	e, _ := acctNode(t)
	oldHas := e.has
	e.has = func(b string) bool { return b != "chage" && oldHas(b) }
	assert.Contains(t, acctRefused(t, e, acct(acCreateGroup, "labs")), "no useradd")
	assert.False(t, collectAccounts(context.Background(), e).CanChange)
}

func TestSudoThatNeedsAGroupSaysSoWhenNoneGivesIt(t *testing.T) {
	e, _ := acctNode(t)
	writeFile(t, e.fs.root, "etc/sudoers", "root ALL=(ALL) ALL\n")
	r := collectAccounts(context.Background(), e)
	assert.Equal(t, "", r.SudoGroup)
	assert.Contains(t, strings.Join(r.Warnings, "|"), "does not give")
	sd := acct(acSetSudo, "deploy")
	sd.AccountSudo = "yes"
	sd.AckRisk = true
	assert.Contains(t, acctRefused(t, e, sd), "no group on this node gives sudo")
}

func TestEveryAccountChangeKeepsItsOwnScope(t *testing.T) {
	assert.Equal(t, "account:ana", scopeOf(acct(acCreateUser, "ana")))
	assert.True(t, retryRevert("account"))
}

func TestRootIsNeverSwitchedOff(t *testing.T) {
	e, _ := acctNode(t)
	assert.Contains(t, acctRefused(t, e, acct(acDisableUser, "root")), "root is not switched off")
}

func TestANewAccountNeverGetsTheNumberOfAKeptHome(t *testing.T) {
	e, _ := acctNode(t)
	require.NoError(t, os.MkdirAll(filepath.Join(e.fs.root, "home/old"), 0o755))
	old := homeOwner
	homeOwner = func(p string) (uint32, bool) {
		if strings.HasSuffix(p, "/home/old") {
			return 1005, true // an account that was removed
		}
		return 1000, true // pi
	}
	t.Cleanup(func() { homeOwner = old })
	c := newChanges(t)
	req := acct(acCreateUser, "ana")
	p, err := c.plan(context.Background(), e, req)
	require.NoError(t, err)
	require.Empty(t, p.Refused)
	assert.Contains(t, strings.Join(p.Warnings, "|"), "/home/old (owner number 1005)")
	assert.Contains(t, strings.Join(p.Warnings, "|"), "gets the number 1006")
	_, err = c.apply(context.Background(), e, req, 60)
	require.NoError(t, err)
	assert.EqualValues(t, 1006, acctUserIn(collectAccounts(context.Background(), e), "ana").Uid)
}

func TestAPlanSaysWhenProgramsRunAsTheAccount(t *testing.T) {
	e, _ := acctNode(t)
	writeFile(t, e.fs.root, "proc/42/status", "Name:\tk3s-server\nUid:\t1001\t1001\t1001\t1001\n")
	writeFile(t, e.fs.root, "proc/42/comm", "k3s-server\n")
	writeFile(t, e.fs.root, "proc/43/status", "Name:\tbash\nUid:\t1000\t1000\t1000\t1000\n")
	writeFile(t, e.fs.root, "proc/43/comm", "bash\n")
	del := acct(acDeleteUser, "deploy")
	del.AckRisk = true
	p, err := newChanges(t).plan(context.Background(), e, del)
	require.NoError(t, err)
	require.Empty(t, p.Refused)
	w := strings.Join(p.Warnings, "|")
	assert.Contains(t, w, "running programs now (k3s-server)")
	assert.Contains(t, w, "cluster or container software")
	assert.NotContains(t, w, "bash", "another account's programs are not named")
	dis, err := newChanges(t).plan(context.Background(), e, acct(acDisableUser, "deploy"))
	require.NoError(t, err)
	assert.Contains(t, strings.Join(dis.Warnings, "|"), "k3s-server")
	assert.Contains(t, acctRefused(t, e, func() *pb.SystemChange { c := acct(acAddGroup, "deploy"); c.AccountGroup = "docker"; return c }()), "amounts to root")
}

func TestVirtualisationGroupsNeedTheConfirmationToo(t *testing.T) {
	assert.True(t, powerfulGroups["libvirt"])
	assert.True(t, powerfulGroups["incus-admin"])
}
