package agent

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pb "github.com/dsyorkd/pi-controller/proto"
)

func sshSet(pw, root, port string) *pb.SystemChange {
	return &pb.SystemChange{Kind: "ssh", SshAction: "set", SshPasswordAuth: pw, SshRootLogin: root, SshPort: port}
}

func planOf(t *testing.T, e sysEnv, c *pb.SystemChange) *pb.SystemChangePlan {
	t.Helper()
	p, err := sshChange{}.plan(context.Background(), e, c)
	require.NoError(t, err)
	return p
}

func TestSSHRequestsAreCheckedBeforeAnything(t *testing.T) {
	for _, c := range []*pb.SystemChange{
		{Kind: "ssh", SshAction: "x", SshPort: "22"},
		sshSet("maybe", "", ""), sshSet("", "yes", ""), sshSet("", "", "0"), sshSet("", "", "65536"), sshSet("", "", "22; rm"), sshSet("", "", ""),
	} {
		_, err := cleanSSH(c)
		assert.Error(t, err, c.String())
	}
	w, err := cleanSSH(sshSet("no", "prohibit-password", "2222"))
	require.NoError(t, err)
	assert.Equal(t, sshMark+"\nPasswordAuthentication no\nPermitRootLogin prohibit-password\nPort 2222\n", sshManaged{password: w.password, root: w.rootLogin, ports: []int{w.port}}.content())
}

func TestPasswordsStayOnWhenNobodyCouldLogInByKey(t *testing.T) {
	e, _, _, _ := sshNode(t)
	// Nobody has a key that works: pi's file is fine, but take it away.
	require.NoError(t, os.Remove(e.fs.root+"/home/pi/.ssh/authorized_keys"))
	p := planOf(t, e, sshSet("no", "", ""))
	assert.Contains(t, p.Refused, "nobody able to log in")
}

func TestPasswordsCanBeTurnedOffWhenASudoUserHasAKeyAndTheWayInIsNamed(t *testing.T) {
	e, cmds, _, piFP := sshNode(t)
	cmds["systemctl reload ssh.service"] = ""
	// The fixture's drop-in 10-ours.conf already says no; the main file's line is after the Include.
	p := planOf(t, e, sshSet("no", "", ""))
	require.Empty(t, p.Refused)
	assert.Contains(t, strings.Join(p.KeptOpen, " "), piFP)
	assert.Contains(t, p.Steps, "systemctl reload ssh.service")
	assert.Contains(t, p.Steps, "open sessions stay connected")
}

func TestAnEarlierLineThatSetsTheSameKeywordIsSaidNotFought(t *testing.T) {
	e, _, _, _ := sshNode(t)
	writeFile(t, e.fs.root, "etc/ssh/sshd_config", "PasswordAuthentication yes\n"+sshMain)
	p := planOf(t, e, sshSet("no", "", ""))
	assert.Contains(t, p.Refused, "sets passwordauthentication before the drop-in is read")
	assert.Contains(t, p.Refused, "/etc/ssh/sshd_config:1")
}

func TestWithoutTheIncludeLineOurDropInWouldNotBeReadSoItIsRefused(t *testing.T) {
	e, _, _, _ := sshNode(t)
	writeFile(t, e.fs.root, "etc/ssh/sshd_config", "Port 22\n")
	p := planOf(t, e, sshSet("no", "", ""))
	assert.Contains(t, p.Refused, "does not include")
	assert.Contains(t, p.Refused, "does not edit your own configuration")
}

func TestAFileOfTheirsAtOurPathIsNotReplaced(t *testing.T) {
	e, _, _, _ := sshNode(t)
	writeFile(t, e.fs.root, "etc/ssh/sshd_config.d/00-pi-controller.conf", "PasswordAuthentication yes\n")
	p := planOf(t, e, sshSet("no", "", ""))
	assert.Contains(t, p.Refused, "was not made by this page")
}

func TestWhenSshdWillNotAnswerOrDoesNotAcceptItsConfigNothingIsChanged(t *testing.T) {
	e, cmds, _, _ := sshNode(t)
	delete(cmds, "sshd -T")
	assert.Contains(t, planOf(t, e, sshSet("no", "", "")).Refused, "would not say")
}

func TestAnAuthenticationMethodThatNeedsAPasswordIsRefused(t *testing.T) {
	e, cmds, _, _ := sshNode(t)
	cmds["sshd -T"] = sshEff + "authenticationmethods publickey,password\n"
	assert.Contains(t, planOf(t, e, sshSet("no", "", "")).Refused, "requires")
}

func TestClosingRootLoginNeedsAnotherAccountWithAKeyAndSudo(t *testing.T) {
	e, _, _, _ := sshNode(t)
	assert.Empty(t, planOf(t, e, sshSet("", "no", "")).Refused, "pi has a key and sudo")
	require.NoError(t, os.Remove(e.fs.root+"/home/pi/.ssh/authorized_keys"))
	assert.Contains(t, planOf(t, e, sshSet("", "no", "")).Refused, "closing root login")
}

func TestAPortOwnedBySshSocketIsRefused(t *testing.T) {
	e, cmds, _, _ := sshNode(t)
	cmds["systemctl is-active ssh.service ssh.socket"] = "active\nactive\n"
	assert.Contains(t, planOf(t, e, sshSet("", "", "2222")).Refused, "ssh.socket")
}

func TestAPortAlreadyInUseIsRefused(t *testing.T) {
	e, cmds, _, _ := sshNode(t)
	cmds["ss -H -tulnp"] += "tcp LISTEN 0 128 0.0.0.0:2222 0.0.0.0:* users:((\"nginx\",pid=9,fd=3))\n"
	assert.Contains(t, planOf(t, e, sshSet("", "", "2222")).Refused, "already used")
}

func TestSELinuxLabelsAreReadFromSemanage(t *testing.T) {
	out := "ssh_port_t                     tcp      22, 2200-2210\nhttp_port_t                    tcp      80, 81, 443, 8008-8009\n"
	have, other := sshPortLabel(out, 2205)
	assert.True(t, have)
	assert.Empty(t, other)
	have, other = sshPortLabel(out, 8008)
	assert.False(t, have)
	assert.Equal(t, "http_port_t", other)
	have, other = sshPortLabel(out, 2222)
	assert.False(t, have)
	assert.Empty(t, other)
}

func recording(e sysEnv, failOn string) (sysEnv, *[]string) {
	var got []string
	inner := e.run
	e.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		key := strings.Join(append([]string{name}, args...), " ")
		got = append(got, key)
		if key == failOn {
			return []byte("line 3: bad option"), errors.New("exit 255")
		}
		if strings.HasPrefix(key, "systemctl reload") || strings.HasPrefix(key, "sh -c systemctl reload") {
			return nil, nil
		}
		return inner(ctx, name, args...)
	}
	return e, &got
}

func TestTheSSHChangeWritesOneDropInTestsItThenReloadsWithoutEndingSessions(t *testing.T) {
	e, _, _, _ := sshNode(t)
	e, cmds := recording(e, "")
	c := newChanges(t)
	st, err := c.apply(context.Background(), e, sshSet("no", "", ""), 60)
	require.NoError(t, err)
	assert.Equal(t, changePending, st.State)
	b, err := os.ReadFile(e.fs.root + sshDropIn)
	require.NoError(t, err)
	assert.Equal(t, sshMark+"\nPasswordAuthentication no\n", string(b))
	mine, _ := os.ReadFile(e.fs.root + "/etc/ssh/sshd_config")
	assert.Equal(t, sshMain, string(mine), "their own configuration is not touched")
	rIdx := -1
	for i, k := range *cmds {
		if k == "systemctl reload ssh.service" {
			rIdx = i
		}
	}
	require.Greater(t, rIdx, 0, "%v", *cmds)
	assert.Equal(t, "sshd -t", (*cmds)[rIdx-1], "the config is tested right before sshd is told to read it")
	assert.NotContains(t, strings.Join(*cmds, "\n"), "restart")
}

func TestAConfigSshdDoesNotAcceptIsNeverLoadedAndIsPutBack(t *testing.T) {
	e, _, _, _ := sshNode(t)
	// plan runs sshd -t too, so only fail the second time (after the file is written).
	n := 0
	inner := e.run
	var cmds []string
	e.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		key := strings.Join(append([]string{name}, args...), " ")
		cmds = append(cmds, key)
		if key == "sshd -t" {
			n++
			if n >= 2 {
				return []byte("bad"), errors.New("exit 255")
			}
		}
		if strings.HasPrefix(key, "systemctl reload") || strings.HasPrefix(key, "sh -c systemctl reload") {
			return nil, nil
		}
		return inner(ctx, name, args...)
	}
	c := newChanges(t)
	_, err := c.apply(context.Background(), e, sshSet("no", "", ""), 60)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "does not accept")
	_, statErr := os.Stat(e.fs.root + sshDropIn)
	assert.True(t, os.IsNotExist(statErr), "the file is taken away again")
	assert.NotContains(t, cmds, "systemctl reload ssh.service", "never reloaded a configuration that failed the test")
}

func TestTheSSHChangeIsPutBackWhenNotConfirmedAndTheUndoIsSafeTwice(t *testing.T) {
	e, _, _, _ := sshNode(t)
	e, cmds := recording(e, "")
	c := newChanges(t)
	st, err := c.apply(context.Background(), e, sshSet("no", "", ""), 1)
	require.NoError(t, err)
	require.Eventually(t, func() bool { g, _ := c.get(e, st.ChangeId); return g != nil && g.State == changeReverted }, 10*time.Second, 20*time.Millisecond)
	_, statErr := os.Stat(e.fs.root + sshDropIn)
	assert.True(t, os.IsNotExist(statErr))
	n := 0
	for _, k := range *cmds {
		if k == "systemctl reload ssh.service" {
			n++
		}
		if k == "sh -c systemctl reload ssh.service || systemctl start ssh.service" {
			n += 10
		}
	}
	assert.Equal(t, 11, n, "reloaded once to apply; put back with a reload that starts sshd when it is not running")
}

func TestAPortChangeNeedsTheNewPortOpenInTheFirewallFirst(t *testing.T) {
	e, cmds, _, _ := sshNode(t)
	cmds["ufw status verbose"] = "Status: inactive\n"
	p := planOf(t, e, sshSet("", "", "2222"))
	// With no readable firewall the plan says what it could not check, not that all is fine.
	assert.NotEmpty(t, p.Refused+strings.Join(p.Warnings, ""))
}

func TestAnAccountThatCannotReallyGetInIsNotAWayIn(t *testing.T) {
	// Each of these leaves pi (the only account with a key and sudo) out, so passwords stay on.
	for name, fix := range map[string]func(e sysEnv){
		"locked":  func(e sysEnv) { writeFile(t, e.fs.root, "etc/shadow", "pi:!$6$salt$hash:19000:0:99999:7:::\n") },
		"expired": func(e sysEnv) { writeFile(t, e.fs.root, "etc/shadow", "pi:$6$salt$hash:19000:0:99999:7::1:\n") },
		"must change the password": func(e sysEnv) {
			writeFile(t, e.fs.root, "etc/shadow", "pi:$6$salt$hash:0:0:99999:7:::\n")
		},
		"no shadow":                      func(e sysEnv) { require.NoError(t, os.Remove(e.fs.root+"/etc/shadow")) },
		"key-only, sudo asks a password": func(e sysEnv) { writeFile(t, e.fs.root, "etc/shadow", "pi:*:19000:0:99999:7:::\n") },
		"forced command": func(e sysEnv) {
			k, _ := newPubKey(t, "ci")
			writeFile(t, e.fs.root, "home/pi/.ssh/authorized_keys", `command="/usr/bin/backup" `+k+"\n")
			require.NoError(t, os.Chmod(e.fs.root+"/home/pi/.ssh/authorized_keys", 0o600))
		},
		"from limit": func(e sysEnv) {
			k, _ := newPubKey(t, "ci")
			writeFile(t, e.fs.root, "home/pi/.ssh/authorized_keys", `from="10.0.0.0/8" `+k+"\n")
			require.NoError(t, os.Chmod(e.fs.root+"/home/pi/.ssh/authorized_keys", 0o600))
		},
	} {
		e, cmds, _, _ := sshNode(t)
		cmds["sshd -T"] = sshEff + "usepam yes\n"
		fix(e)
		p := planOf(t, e, sshSet("no", "", ""))
		assert.Contains(t, p.Refused, "no account can be counted on", name)
		assert.Contains(t, p.Refused, "pi:", name+": says which account was left out and why")
	}
}

func TestSudoWithoutAPasswordCountsWhenSudoersSaysNOPASSWD(t *testing.T) {
	e, cmds, _, _ := sshNode(t)
	cmds["systemctl reload ssh.service"] = ""
	cmds["sshd -T"] = sshEff + "usepam yes\n"
	writeFile(t, e.fs.root, "etc/shadow", "pi:*:19000:0:99999:7:::\n")
	assert.Contains(t, planOf(t, e, sshSet("no", "", "")).Refused, "no account")
	writeFile(t, e.fs.root, "etc/sudoers.d/90-pi", "%sudo ALL=(ALL) NOPASSWD: ALL\n")
	p := planOf(t, e, sshSet("no", "", ""))
	require.Empty(t, p.Refused)
	assert.Contains(t, strings.Join(p.KeptOpen, " "), "NOPASSWD in sudoers", "the plan says what it relied on")
}

func TestWhenAuthenticationMethodsCannotBeReadItIsARefusal(t *testing.T) {
	e, cmds, _, _ := sshNode(t)
	cmds["sshd -T"] = strings.Replace(sshEff, "authenticationmethods any\n", "", 1)
	assert.Contains(t, planOf(t, e, sshSet("no", "", "")).Refused, "AuthenticationMethods")
}

func TestPortsTheNodeNeedsAreRefusedEvenWhenNothingListensOnThem(t *testing.T) {
	for _, port := range []string{"6443", "10250", "2379", "9091", "8080"} {
		e, _, _, _ := sshNode(t)
		assert.Contains(t, planOf(t, e, sshSet("", "", port)).Refused, "so sshd is not moved to it", port)
	}
}

func TestClosingTheOldPortKeepsOnlyTheOneChosenAndNeedsItToBeListening(t *testing.T) {
	e, cmds, _, _ := sshNode(t)
	cmds["sshd -T"] = strings.Replace(sshEff, "port 22\n", "port 22\nport 2222\n", 1)
	cmds["systemctl reload ssh.service"] = ""
	cmds["ss -H -tulnp"] += "tcp LISTEN 0 128 0.0.0.0:2222 0.0.0.0:* users:((\"sshd\",pid=812,fd=4))\n"
	cmds["ss -H -tnp"] = "ESTAB 0 0 192.168.4.20:2222 192.168.4.5:50122 users:((\"sshd\",pid=1200,fd=4))\n"
	// A drop-in this page made earlier holds both ports and a password setting that must survive.
	writeFile(t, e.fs.root, "etc/ssh/sshd_config.d/00-pi-controller.conf", sshManaged{password: "no", ports: []int{22, 2222}}.content())
	// The main file's own Port 22 would stay in force and cannot be closed from here.
	assert.Contains(t, planOf(t, e, &pb.SystemChange{Kind: "ssh", SshAction: sshCloseOld, SshPort: "2222"}).Refused, "does not edit your own configuration")
	writeFile(t, e.fs.root, "etc/ssh/sshd_config", strings.Replace(sshMain, "Port 22\n", "", 1))
	p := planOf(t, e, &pb.SystemChange{Kind: "ssh", SshAction: sshCloseOld, SshPort: "2222"})
	require.Empty(t, p.Refused)
	assert.Contains(t, p.After, "Port 2222")
	assert.Contains(t, p.After, "PasswordAuthentication no", "what an earlier change set is kept")
	assert.NotContains(t, p.After, "Port 22;")
	assert.Contains(t, strings.Join(p.Warnings, " "), "stop at once")
	assert.Contains(t, planOf(t, e, &pb.SystemChange{Kind: "ssh", SshAction: sshCloseOld, SshPort: "2299"}).Refused, "not listening on port 2299")
}

func TestAPortChangeKeepsWhatAnEarlierChangeSetInTheSameFile(t *testing.T) {
	m := sshManaged{password: "no", ports: []int{22}}
	assert.Equal(t, sshMark+"\nPasswordAuthentication no\nPort 22\n", m.content())
	e, _, _, _ := sshNode(t)
	writeFile(t, e.fs.root, "etc/ssh/sshd_config.d/00-pi-controller.conf", m.content())
	got := readManaged(e)
	assert.Equal(t, m, got)
}

func TestClosingTheOldPortIsRefusedWhenNobodyHasShownTheKeptPortWorks(t *testing.T) {
	e, cmds, _, _ := sshNode(t)
	cmds["sshd -T"] = strings.Replace(sshEff, "port 22\n", "port 22\nport 2222\n", 1)
	cmds["ss -H -tulnp"] += "tcp LISTEN 0 128 0.0.0.0:2222 0.0.0.0:* users:((\"sshd\",pid=812,fd=4))\n"
	writeFile(t, e.fs.root, "etc/ssh/sshd_config", strings.Replace(sshMain, "Port 22\n", "", 1))
	writeFile(t, e.fs.root, "etc/ssh/sshd_config.d/00-pi-controller.conf", sshManaged{ports: []int{22, 2222}}.content())
	closeCh := &pb.SystemChange{Kind: "ssh", SshAction: sshCloseOld, SshPort: "2222"}

	// Every open session is on port 22, which would be closed.
	cmds["ss -H -tnp"] = "ESTAB 0 0 192.168.4.20:22 192.168.4.5:50122 users:((\"sshd\",pid=1200,fd=4))\n"
	p := planOf(t, e, closeCh)
	assert.Contains(t, p.Refused, "every open SSH session is on a port that would be closed")
	assert.Contains(t, p.Refused, "Log in on port 2222")

	// One of them is on the kept port: fine.
	cmds["ss -H -tnp"] += "ESTAB 0 0 192.168.4.20:2222 192.168.4.5:50123 users:((\"sshd\",pid=1201,fd=4))\n"
	assert.Empty(t, planOf(t, e, closeCh).Refused)

	// None open at all: fine.
	cmds["ss -H -tnp"] = ""
	assert.Empty(t, planOf(t, e, closeCh).Refused)

	// The list of sessions cannot be read: refused.
	delete(cmds, "ss -H -tnp")
	assert.Contains(t, planOf(t, e, closeCh).Refused, "could not be listed")
}

func TestAFirewallThatCannotBeReadCountsAgainstTheKeptPort(t *testing.T) {
	fw := &pb.GetFirewallResponse{Families: []*pb.FirewallFamily{{Family: "ipv4", State: "protected"}, {Family: "ipv6", State: stUnknown}}}
	assert.Contains(t, sshFirewallUnknown(fw, 2222), "could not be read completely")
	fw.Families[1].State = "protected"
	assert.Empty(t, sshFirewallUnknown(fw, 2222))
}

func TestAnAccountWithOnlyAFewAllowedSudoCommandsIsNotCountedAsAWayIn(t *testing.T) {
	e, _, _, _ := sshNode(t)
	writeFile(t, e.fs.root, "etc/sudoers.d/91-pi", "pi ALL=(root) NOPASSWD: /usr/bin/rsync\n")
	// pi has a key, sudo only through a rsync rule, and no group that grants sudo.
	writeFile(t, e.fs.root, "etc/group", "root:x:0:\npi:x:1000:\n")
	writeFile(t, e.fs.root, "etc/shadow", "root:*:19000:0:99999:7:::\npi:!:19000:0:99999:7:::\ndeploy:*:19000:0:99999:7:::\nwww:*:19000:0:99999:7:::\n")
	r := collectSSH(context.Background(), e)
	pi := userNamed(r, "pi")
	require.NotNil(t, pi)
	assert.NotEqual(t, "nopasswd", pi.SudoBasis, "a rule for rsync only is not NOPASSWD sudo")
	for _, w := range sshWayIn(r, "", false) {
		assert.NotContains(t, w, "pi (", "limited sudo does not count as a way in")
	}
}

func TestOnlyARuleForFullRootCountsAsSudoForTheWayInCheck(t *testing.T) {
	cases := []struct {
		name, rule string
		sudo, nopw bool
	}{
		{"root all", "pi ALL=(ALL:ALL) NOPASSWD: ALL", true, true},
		{"empty runas", "pi ALL=NOPASSWD: ALL", true, true},
		{"root named", "pi ALL=(root) NOPASSWD: ALL", true, true},
		{"another user", "pi ALL=(postgres) NOPASSWD: ALL", false, false},
		{"another user, group part", "pi ALL=(postgres:ALL) NOPASSWD: ALL", false, false},
		{"few commands", "pi ALL=(root) NOPASSWD: /usr/bin/rsync", false, false},
		{"password needed", "pi ALL=(ALL) ALL", true, false},
	}
	for _, c := range cases {
		e, _, _, _ := sshNode(t)
		writeFile(t, e.fs.root, "etc/group", "root:x:0:\npi:x:1000:\n")
		writeFile(t, e.fs.root, "etc/sudoers.d/91-pi", c.rule+"\n")
		pe := passwdEntry{name: "pi"}
		assert.Equal(t, c.sudo, canSudo(e, pe, nil), c.name)
		yes, readable := sudoNoPasswd(e, "pi", nil)
		assert.True(t, readable, c.name)
		assert.Equal(t, c.nopw, yes, c.name)
	}
}

func TestSudoersThatCannotBeFullyReadCountForNothing(t *testing.T) {
	for name, extra := range map[string]string{"alias": "User_Alias A = pi\n", "include": "@include /etc/sudoers.more\n", "other dir": "@includedir /opt/s.d\n"} {
		e, _, _, _ := sshNode(t)
		writeFile(t, e.fs.root, "etc/group", "root:x:0:\npi:x:1000:\n")
		writeFile(t, e.fs.root, "etc/sudoers.d/91-pi", extra+"pi ALL=(ALL) NOPASSWD: ALL\n")
		assert.False(t, canSudo(e, passwdEntry{name: "pi"}, nil), name)
		yes, readable := sudoNoPasswd(e, "pi", nil)
		assert.False(t, yes, name)
		assert.False(t, readable, name)
	}
}

func TestTheLastApplicableSudoRuleDecidesAndNegationsAndOtherHostsDoNotCount(t *testing.T) {
	const nopw = "pi ALL=(ALL) NOPASSWD: ALL\n"
	cases := []struct {
		name, first, second string
		sudo, nopw          bool
	}{
		{"later PASSWD in a later file", nopw, "pi ALL=(ALL) PASSWD: ALL\n", true, false},
		{"later tag on the same line", "pi ALL=(ALL) NOPASSWD: /bin/ls, PASSWD: ALL\n", "", true, false},
		{"negation", nopw, "pi ALL=(ALL) ALL, !/bin/su\n", false, false},
		{"negation in the same rule", "pi ALL=(ALL) NOPASSWD: ALL, !/bin/su\n", "", false, false},
		{"another host", "pi web01=(ALL) NOPASSWD: ALL\n", "", false, false},
		{"this host", "pi pi-04=(ALL) NOPASSWD: ALL\n", "", true, true},
		{"this host in a list", "pi web01,pi-04=(ALL) NOPASSWD: ALL\n", "", true, true},
		{"a host that is negated", "pi !pi-04=(ALL) NOPASSWD: ALL\n", "", false, false},
		{"later NOPASSWD wins over an earlier PASSWD", "pi ALL=(ALL) PASSWD: ALL\n", nopw, true, true},
	}
	for _, c := range cases {
		e, _, _, _ := sshNode(t) // the node is called pi-04
		writeFile(t, e.fs.root, "etc/group", "root:x:0:\npi:x:1000:\n")
		writeFile(t, e.fs.root, "etc/sudoers.d/91-first", c.first)
		writeFile(t, e.fs.root, "etc/sudoers.d/92-second", c.second)
		assert.Equal(t, c.sudo, canSudo(e, passwdEntry{name: "pi"}, nil), c.name)
		yes, readable := sudoNoPasswd(e, "pi", nil)
		assert.True(t, readable, c.name)
		assert.Equal(t, c.nopw, yes, c.name)
	}
}
