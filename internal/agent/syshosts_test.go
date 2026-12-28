package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pb "github.com/dsyorkd/pi-controller/proto"
)

func hostsReq(action, ip string, names ...string) *pb.SystemChange {
	return &pb.SystemChange{Kind: "hosts", HostsAction: action, HostsIp: ip, HostsNames: names}
}

func hostsNode(t *testing.T, body string) sysEnv {
	t.Helper()
	e := fakeEnv(t, nil, nil)
	e.hostname = func() (string, error) { return "pi-01", nil }
	writeFile(t, e.fs.root, "etc/hosts", body)
	return e
}

const baseHosts = "127.0.0.1\tlocalhost\n127.0.1.1\tpi-01\n# a note\n10.0.0.5 db.lan db # mine\n10.0.0.9 nas.lan # pi-controller\n::1 ip6-localhost\n"

func TestTheViewListsEntriesMarksOursAndLocksLocalhostAndTheNodesOwnName(t *testing.T) {
	r := collectHosts(context.Background(), hostsNode(t, baseHosts))
	require.True(t, r.Known)
	assert.True(t, r.CanChange)
	require.Len(t, r.Entries, 5)
	by := map[string]*pb.HostsEntry{}
	for _, en := range r.Entries {
		by[en.Ip] = en
	}
	assert.True(t, by["127.0.0.1"].Locked)
	assert.True(t, by["127.0.1.1"].Locked, "the node's own name is locked")
	assert.True(t, by["::1"].Locked)
	assert.False(t, by["10.0.0.5"].Ours, "a comment of the person's is not our marker")
	assert.Equal(t, "# mine", by["10.0.0.5"].Comment)
	assert.True(t, by["10.0.0.9"].Ours)
	assert.EqualValues(t, 5, by["10.0.0.9"].Line)
}

func TestALinkedOrMissingHostsFileIsShownButNotChanged(t *testing.T) {
	e := fakeEnv(t, nil, nil)
	e.hostname = func() (string, error) { return "pi-01", nil }
	r := collectHosts(context.Background(), e)
	assert.False(t, r.Known)
	assert.NotEmpty(t, r.Warnings)
	writeFile(t, e.fs.root, "real-hosts", "10.0.0.1 a\n")
	require.NoError(t, os.MkdirAll(filepath.Join(e.fs.root, "etc"), 0o755))
	require.NoError(t, os.Symlink("/real-hosts", filepath.Join(e.fs.root, "etc/hosts")))
	r = collectHosts(context.Background(), e)
	assert.False(t, r.Known)
	assert.Contains(t, r.Warnings[0], "link")
	p, err := hostsChange{}.plan(context.Background(), e, hostsReq("add", "10.0.0.2", "b"))
	require.NoError(t, err)
	assert.Contains(t, p.Refused, "link")
}

func TestALineIsAddedAtTheEndKeepingEverythingElseAndPutBackUnlessConfirmed(t *testing.T) {
	e := hostsNode(t, baseHosts)
	req := hostsReq("add", "10.0.0.20", "Web.lan", "web")
	p, err := hostsChange{}.plan(context.Background(), e, req)
	require.NoError(t, err)
	require.Empty(t, p.Refused)
	assert.NotEmpty(t, p.Warnings)
	c := newChanges(t)
	st, err := c.apply(context.Background(), e, req, 1)
	require.NoError(t, err)
	assert.Equal(t, baseHosts+"10.0.0.20 web.lan web # pi-controller\n", mustRead(t, e, "etc/hosts"))
	require.NoError(t, hostsChange{}.verify(context.Background(), e, req))
	require.Eventually(t, func() bool { g, _ := c.get(e, st.ChangeId); return g != nil && g.State == changeReverted }, 10*time.Second, 20*time.Millisecond)
	assert.Equal(t, baseHosts, mustRead(t, e, "etc/hosts"), "put back byte for byte")
}

func TestLineEndingsAndAMissingFinalNewlineAreKept(t *testing.T) {
	e := hostsNode(t, "127.0.0.1 localhost\r\n10.0.0.5 db")
	req := hostsReq("add", "10.0.0.6", "cache")
	_, err := newChanges(t).apply(context.Background(), e, req, 1)
	require.NoError(t, err)
	assert.Equal(t, "127.0.0.1 localhost\r\n10.0.0.5 db\r\n10.0.0.6 cache # pi-controller\r\n", mustRead(t, e, "etc/hosts"))
}

func TestOnlyALineAddedFromHereIsRemovedAndNothingElseIsTouched(t *testing.T) {
	e := hostsNode(t, baseHosts)
	p, err := hostsChange{}.plan(context.Background(), e, hostsReq("remove", "10.0.0.5", "db", "db.lan"))
	require.NoError(t, err)
	assert.Contains(t, p.Refused, "not added from here")
	p, err = hostsChange{}.plan(context.Background(), e, hostsReq("remove", "10.0.0.77", "x"))
	require.NoError(t, err)
	assert.Contains(t, p.Refused, "no such line")

	req := hostsReq("remove", "10.0.0.9", "NAS.lan")
	_, err = newChanges(t).apply(context.Background(), e, req, 1)
	require.NoError(t, err)
	assert.Equal(t, "127.0.0.1\tlocalhost\n127.0.1.1\tpi-01\n# a note\n10.0.0.5 db.lan db # mine\n::1 ip6-localhost\n", mustRead(t, e, "etc/hosts"))
	require.NoError(t, hostsChange{}.verify(context.Background(), e, req))
}

func TestRefusedAdditions(t *testing.T) {
	e := hostsNode(t, baseHosts)
	for name, c := range map[string]*pb.SystemChange{
		"the same line again":        hostsReq("add", "10.0.0.9", "nas.lan"),
		"a name used for another ip": hostsReq("add", "10.0.0.50", "db"),
		"localhost":                  hostsReq("add", "10.0.0.50", "localhost"),
		"a loopback address":         hostsReq("add", "127.0.0.9", "x"),
		"the node's own name":        hostsReq("add", "10.0.0.50", "PI-01"),
	} {
		p, err := hostsChange{}.plan(context.Background(), e, c)
		require.NoError(t, err, name)
		assert.NotEmpty(t, p.Refused, name)
		_, err = newChanges(t).apply(context.Background(), e, c, 1)
		assert.Error(t, err, name)
	}
	assert.Equal(t, baseHosts, mustRead(t, e, "etc/hosts"))
}

func TestOddInputIsRefusedBeforeAnythingIsRead(t *testing.T) {
	e := hostsNode(t, baseHosts)
	for name, c := range map[string]*pb.SystemChange{
		"no action":      hostsReq("", "10.0.0.5", "a"),
		"a bad address":  hostsReq("add", "10.0.0.256", "a"),
		"no names":       hostsReq("add", "10.0.0.5"),
		"a space":        hostsReq("add", "10.0.0.5", "a b"),
		"a comment":      hostsReq("add", "10.0.0.5", "a#b"),
		"a trailing dot": hostsReq("add", "10.0.0.5", "a."),
		"too many":       hostsReq("add", "10.0.0.5", "a", "b", "c", "d", "e", "f", "g", "h", "i"),
		"underscore":     hostsReq("add", "10.0.0.5", "a_b"),
	} {
		_, err := hostsChange{}.plan(context.Background(), e, c)
		assert.Error(t, err, name)
	}
}
