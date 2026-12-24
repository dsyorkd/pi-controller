package agent

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOneReadingOfSudoersServesBothTheWayInCheckAndTheSecurityView(t *testing.T) {
	e := secNode(t, nil, nil)
	writeFile(t, e.fs.root, "etc/passwd", "root:x:0:0::/root:/bin/bash\ndba:x:1000:1000::/home/dba:/bin/bash\nweb:x:1001:1001::/home/web:/bin/bash\nops:x:1002:1002::/home/ops:/bin/bash\n")
	writeFile(t, e.fs.root, "etc/shadow", "root:*:1:0:99999:7:::\ndba:$6$a$b:1:0:99999:7:::\nweb:$6$a$b:1:0:99999:7:::\nops:$6$a$b:1:0:99999:7:::\n")
	writeFile(t, e.fs.root, "etc/sudoers", "Defaults env_reset\nops ALL=(ALL) NOPASSWD: \\\n  ALL\n")
	writeFile(t, e.fs.root, "etc/sudoers.d/90-pi", "dba ALL=(postgres) NOPASSWD: ALL\nweb otherhost=(ALL) NOPASSWD: ALL\nops ALL=(ALL) PASSWD: ALL\n")
	writeFile(t, e.fs.root, "etc/sudoers.d/91-backup", "")

	sd := readSudoers(e)
	require.True(t, sd.complete())
	require.Len(t, sd.rules, 4)
	assert.Equal(t, 2, sd.rules[0].line, "a continued line is numbered where it starts")
	assert.Equal(t, "ALL", sd.rules[0].commands)

	r := collectSecurity(context.Background(), e)
	acct := map[string]bool{}
	limited := map[string]bool{}
	for _, a := range r.Accounts {
		acct[a.Name], limited[a.Name] = a.Sudo, a.LimitedSudo
	}
	assert.True(t, acct["ops"], "a later PASSWD rule still leaves full sudo")
	assert.False(t, acct["dba"])
	assert.True(t, limited["dba"], "(postgres) is limited sudo, not root")
	assert.False(t, acct["web"], "a rule for another host is not this node's")
	assert.False(t, limited["web"])

	// The way-in check reads the same rules: the later PASSWD rule means a password is asked.
	yes, readable := sudoNoPasswd(e, "ops", nil)
	assert.True(t, readable)
	assert.False(t, yes)
	assert.True(t, canSudo(e, passwdEntry{name: "ops"}, nil))
	assert.False(t, canSudo(e, passwdEntry{name: "dba"}, nil))
}

func TestWhenSudoersCannotBeFullyReadNobodyIsCalledAnAdministrator(t *testing.T) {
	e := secNode(t, nil, nil)
	writeFile(t, e.fs.root, "etc/sudoers.d/92-alias", "User_Alias ADMINS = pi\n")
	r := collectSecurity(context.Background(), e)
	assert.False(t, r.SudoKnown)
	assert.Contains(t, r.SudoDetail, "aliases")
	for _, a := range r.Accounts {
		if a.Name == "pi" {
			assert.True(t, a.Sudo, "membership of the sudo group is still shown")
		}
		if a.Name == "toor" {
			assert.False(t, a.Sudo)
		}
	}
}

func TestAnIncompleteSudoersStillShowsTheAdministratorsItRead(t *testing.T) {
	e := secNode(t, nil, nil)
	writeFile(t, e.fs.root, "etc/passwd", "root:x:0:0::/root:/bin/bash\nops:x:1002:1002::/home/ops:/bin/bash\n")
	writeFile(t, e.fs.root, "etc/shadow", "root:*:1:0:99999:7:::\nops:$6$a$b:1:0:99999:7:::\n")
	writeFile(t, e.fs.root, "etc/sudoers", "")
	writeFile(t, e.fs.root, "etc/sudoers.d/90-pi", "ops ALL=(ALL) NOPASSWD: ALL\n")
	writeFile(t, e.fs.root, "etc/sudoers.d/91-backup", "")
	writeFile(t, e.fs.root, "etc/sudoers.d/92-alias", "User_Alias X = y\n")
	r := collectSecurity(context.Background(), e)
	require.False(t, r.SudoKnown)
	sudo := map[string]bool{}
	limited := map[string]bool{}
	for _, a := range r.Accounts {
		sudo[a.Name], limited[a.Name] = a.Sudo, a.LimitedSudo
	}
	assert.True(t, sudo["ops"], "a plain NOPASSWD: ALL rule that was read is full root")
	assert.False(t, limited["ops"])
	assert.True(t, sudo["root"], "root is always full root")
	// The lockout check still counts nothing from an incomplete read.
	assert.False(t, canSudo(e, passwdEntry{name: "ops"}, nil))
	yes, readable := sudoNoPasswd(e, "ops", nil)
	assert.False(t, yes)
	assert.False(t, readable)
}

func TestARuleThatSkipsThePasswordForSomeCommandsIsShownAsNotAsked(t *testing.T) {
	e := secNode(t, nil, nil)
	writeFile(t, e.fs.root, "etc/sudoers.d/92-mixed", "ops ALL=(root) NOPASSWD: /bin/ls, PASSWD: /bin/cat\nlib ALL=(ALL) PASSWD: ALL\n")
	r := collectSecurity(context.Background(), e)
	got := map[string]bool{}
	for _, s := range r.SudoRules {
		got[s.Who] = s.Nopasswd
	}
	assert.True(t, got["ops"], "the password is skipped for /bin/ls")
	assert.False(t, got["lib"])
	// For ALL the tag written last decides.
	sd := readSudoers(e)
	for _, x := range sd.rules {
		if x.who == "ops" {
			assert.False(t, x.all)
			assert.False(t, x.allNoPasswd)
		}
	}
}
