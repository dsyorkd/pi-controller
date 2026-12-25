package agent

import (
	"context"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// jailNode is a node whose fail2ban keeps one jail's three numbers and re-reads our file on reload.
type jailNode struct {
	sysEnv
	mu      sync.Mutex
	vals    map[string]int64
	testBad bool
	cmds    []string
}

func newJailNode(t *testing.T) *jailNode {
	t.Helper()
	n := &jailNode{vals: map[string]int64{"bantime": 600, "findtime": 600, "maxretry": 5}}
	n.sysEnv = fakeEnv(t, []string{"fail2ban-client", "systemctl", "ip"}, nil)
	n.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		n.mu.Lock()
		defer n.mu.Unlock()
		key := name + " " + strings.Join(args, " ")
		n.cmds = append(n.cmds, key)
		switch {
		case key == "systemctl is-active fail2ban":
			return []byte("active\n"), nil
		case name == "ip":
			return []byte("2: eth0    inet 192.168.0.10/24 brd 192.168.0.255 scope global eth0\n"), nil
		case key == "fail2ban-client status":
			return []byte("Status\n|- Number of jail:\t1\n`- Jail list:\tsshd\n"), nil
		case key == "fail2ban-client status sshd":
			return []byte("Status for the jail: sshd\n|- Filter\n|  |- Currently failed:\t0\n`- Actions\n   |- Currently banned:\t0\n   |- Total banned:\t0\n   `- Banned IP list:\t\n"), nil
		case name == "fail2ban-client" && len(args) == 3 && args[0] == "get" && args[1] == "sshd":
			return []byte(strconv.FormatInt(n.vals[args[2]], 10) + "\n"), nil
		case key == "fail2ban-client -t":
			if n.testBad {
				return nil, os.ErrInvalid
			}
			return []byte("OK: configuration test is successful\n"), nil
		case key == "fail2ban-client reload":
			n.vals = map[string]int64{"bantime": 600, "findtime": 600, "maxretry": 5}
			ours, _ := f2bOurSettings(n.sysEnv)
			for k, v := range ours["sshd"] {
				n.vals[k] = v
			}
			return []byte("OK\n"), nil
		}
		return nil, os.ErrNotExist
	}
	return n
}

func jailReq(action, setting, value string) *pb.SystemChange {
	return &pb.SystemChange{Kind: "security", SecurityAction: action, SecurityJail: "sshd", JailSetting: setting, JailValue: value}
}

func TestTheViewShowsEachJailsThreeNumbersAndWhichAreOurs(t *testing.T) {
	n := newJailNode(t)
	writeFile(t, n.fs.root, "etc/fail2ban/jail.d/zz-pictl.local", f2bOurBody(map[string]map[string]int64{"sshd": {"maxretry": 3}}))
	f := securityFail2ban(context.Background(), n.sysEnv)
	require.Len(t, f.Jails, 1)
	j := f.Jails[0]
	assert.True(t, j.SettingsKnown)
	assert.EqualValues(t, 600, j.BanSeconds)
	assert.EqualValues(t, 600, j.FindSeconds)
	assert.Equal(t, []string{"maxretry"}, j.SettingsOurs)
}

func TestSettingTheBanTimeWritesOurFileAndRollsBackWhenNotConfirmed(t *testing.T) {
	n := newJailNode(t)
	c := newChanges(t)
	st, err := c.apply(context.Background(), n.sysEnv, jailReq(secF2BSet, "bantime", "86400"), 1)
	require.NoError(t, err)
	assert.EqualValues(t, 86400, n.vals["bantime"])
	body, err := os.ReadFile(n.fs.path(f2bOurFile))
	require.NoError(t, err)
	assert.Contains(t, string(body), "bantime = 86400")
	require.Eventually(t, func() bool { g, _ := c.get(n.sysEnv, st.ChangeId); return g != nil && g.State == changeReverted }, 10*time.Second, 20*time.Millisecond)
	assert.EqualValues(t, 600, n.vals["bantime"], "put back, and fail2ban reads it again")
	_, err = os.Stat(n.fs.path(f2bOurFile))
	assert.True(t, os.IsNotExist(err))
}

func TestALongBanTimeNeedsTheBoxTickedButADayDoesNot(t *testing.T) {
	n := newJailNode(t)
	p, err := securityChange{}.plan(context.Background(), n.sysEnv, jailReq(secF2BSet, "bantime", "86400"))
	require.NoError(t, err)
	assert.NotContains(t, strings.Join(p.Warnings, " "), "tick the box")
	assert.False(t, p.NeedsAck)
	p, err = securityChange{}.plan(context.Background(), n.sysEnv, jailReq(secF2BSet, "bantime", "86401"))
	require.NoError(t, err)
	assert.Contains(t, strings.Join(p.Warnings, " "), "tick the box")
	_, err = newChanges(t).apply(context.Background(), n.sysEnv, jailReq(secF2BSet, "bantime", "2592000"), 1)
	require.Error(t, err, "a month without the tick is refused")
	assert.EqualValues(t, 600, n.vals["bantime"])
	r := jailReq(secF2BSet, "bantime", "2592000")
	r.AckRisk = true
	_, err = newChanges(t).apply(context.Background(), n.sysEnv, r, 1)
	require.NoError(t, err)
	assert.EqualValues(t, 2592000, n.vals["bantime"])
}

func TestAFileTheConfigTestRefusesIsPutBack(t *testing.T) {
	n := newJailNode(t)
	n.testBad = true
	c := newChanges(t)
	_, err := c.apply(context.Background(), n.sysEnv, jailReq(secF2BSet, "findtime", "3600"), 1)
	require.Error(t, err)
	assert.NotContains(t, n.cmds[:len(n.cmds)-1], "fail2ban-client reload", "the reload before the test never ran")
	_, statErr := os.Stat(n.fs.path(f2bOurFile))
	assert.True(t, os.IsNotExist(statErr), "nothing is left behind")
}

func TestValuesOutOfRangeAndPermanentBansAreRefused(t *testing.T) {
	n := newJailNode(t)
	for _, c := range [][2]string{{"bantime", "-1"}, {"bantime", "10"}, {"findtime", "x"}, {"maxretry", "0"}, {"maxretry", "51"}, {"bantime", "2592001"}} {
		_, err := securityChange{}.plan(context.Background(), n.sysEnv, jailReq(secF2BSet, c[0], c[1]))
		assert.Error(t, err, c[0]+" "+c[1])
	}
}

func TestAVeryLowLimitNeedsTheBoxTicked(t *testing.T) {
	n := newJailNode(t)
	p, err := securityChange{}.plan(context.Background(), n.sysEnv, jailReq(secF2BSet, "maxretry", "1"))
	require.NoError(t, err)
	assert.Empty(t, p.Refused)
	assert.Contains(t, strings.Join(p.Warnings, " "), "tick the box")
	assert.True(t, p.NeedsAck, "the page is told to show the tick by a flag, not by the wording")
	_, err = newChanges(t).apply(context.Background(), n.sysEnv, jailReq(secF2BSet, "maxretry", "1"), 1)
	require.Error(t, err)
	r := jailReq(secF2BSet, "maxretry", "1")
	r.AckRisk = true
	_, err = newChanges(t).apply(context.Background(), n.sysEnv, r, 1)
	require.NoError(t, err)
	assert.EqualValues(t, 1, n.vals["maxretry"])
}

func TestAFileOfThatNameThatIsNotOursIsLeftAlone(t *testing.T) {
	n := newJailNode(t)
	writeFile(t, n.fs.root, "etc/fail2ban/jail.d/zz-pictl.local", "[sshd]\nbantime = 5\n")
	p, err := securityChange{}.plan(context.Background(), n.sysEnv, jailReq(secF2BSet, "bantime", "3600"))
	require.NoError(t, err)
	assert.Contains(t, p.Refused, "not written by Pi Controller")
}

func TestAnotherFileSettingTheSameKeyIsWarnedAbout(t *testing.T) {
	n := newJailNode(t)
	writeFile(t, n.fs.root, "etc/fail2ban/jail.local", "[sshd]\nbantime = 1h\n")
	p, err := securityChange{}.plan(context.Background(), n.sysEnv, jailReq(secF2BSet, "bantime", "3600"))
	require.NoError(t, err)
	assert.Contains(t, strings.Join(p.Warnings, " "), "jail.local")
}

func TestResetTakesOnlyOurLineOutAndKeepsTheOthers(t *testing.T) {
	n := newJailNode(t)
	c := newChanges(t)
	_, err := c.apply(context.Background(), n.sysEnv, jailReq(secF2BSet, "bantime", "7200"), 1)
	require.NoError(t, err)
	st2, err := newChanges(t).apply(context.Background(), n.sysEnv, jailReq(secF2BSet, "maxretry", "4"), 1)
	require.NoError(t, err)
	_ = st2
	_, err = newChanges(t).apply(context.Background(), n.sysEnv, jailReq(secF2BReset, "maxretry", ""), 1)
	require.NoError(t, err)
	ours, ok := f2bOurSettings(n.sysEnv)
	require.True(t, ok)
	assert.EqualValues(t, 7200, ours["sshd"]["bantime"])
	_, has := ours["sshd"]["maxretry"]
	assert.False(t, has)
	assert.EqualValues(t, 5, n.vals["maxretry"])
}

func TestResetOfASettingWeNeverMadeIsRefused(t *testing.T) {
	n := newJailNode(t)
	p, err := securityChange{}.plan(context.Background(), n.sysEnv, jailReq(secF2BReset, "bantime", ""))
	require.NoError(t, err)
	assert.Contains(t, p.Refused, "not set from here")
}
