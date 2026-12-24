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
	w, err := cleanSSH(c)
	require.NoError(t, err)
	return planSSH(context.Background(), e, w).plan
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
	assert.Equal(t, sshMark+"\nPasswordAuthentication no\nPermitRootLogin prohibit-password\nPort 2222\n", w.content())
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
		if strings.HasPrefix(key, "systemctl reload") {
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
		if strings.HasPrefix(key, "systemctl reload") {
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
	}
	assert.Equal(t, 2, n, "reloaded once to apply and once to put back")
}

func TestAPortChangeNeedsTheNewPortOpenInTheFirewallFirst(t *testing.T) {
	e, cmds, _, _ := sshNode(t)
	cmds["ufw status verbose"] = "Status: inactive\n"
	p := planOf(t, e, sshSet("", "", "2222"))
	// With no readable firewall the plan says what it could not check, not that all is fine.
	assert.NotEmpty(t, p.Refused+strings.Join(p.Warnings, ""))
}
