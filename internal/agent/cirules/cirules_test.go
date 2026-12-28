package cirules

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var sub = []IDRange{{165536, 65536}}

func rendered(t *testing.T) []string {
	t.Helper()
	out, err := Render(Params{JobUID: 5, SubIDs: sub, GitAddr: "10.0.0.2", GitPort: 80})
	require.NoError(t, err)
	return strings.Split(out, "\n")
}

func line(lines []string, contains string) int {
	for i, l := range lines {
		if strings.Contains(l, contains) {
			return i
		}
	}
	return -1
}

func TestRenderFillsEveryPlaceholder(t *testing.T) {
	out, err := Render(Params{JobUID: 1234, SubIDs: []IDRange{{165536, 65536}, {300000, 10}}, GitAddr: "192.168.1.5", GitPort: 3030})
	require.NoError(t, err)
	assert.NotContains(t, out, "@")
	assert.Contains(t, out, "meta skuid != { 1234, 165536-231071, 300000-300009 } accept", "the user's own id and its whole sub-id range are judged")
	assert.Contains(t, out, "ip daddr 192.168.1.5 tcp dport 3030 accept")
	assert.Contains(t, out, "ct original protocol tcp ct original ip daddr 192.168.1.5 ct original proto-dst 3030 accept", "a port Docker publishes is judged by the address the job asked for, not the container's own")
}

// Every range a job must be kept out of is in the rules; this list is the contract, and the CI check has a listener in
// the ranges that Docker, VPNs and home networks use.
func TestEveryPrivateRangeIsRefused(t *testing.T) {
	lines := rendered(t)
	v4 := lines[line(lines, "ip daddr { 0.0.0.0/8")]
	for _, c := range []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "0.0.0.0/8", "224.0.0.0/4"} {
		assert.Contains(t, v4, c)
	}
	assert.Contains(t, v4, "reject")
}

// Whatever address the node itself has, public or global IPv6, is refused, and so is every IPv6 address.
func TestTheNodeItselfAndAllOfIPv6AreRefused(t *testing.T) {
	lines := rendered(t)
	local := line(lines, "fib daddr type local reject")
	v6 := line(lines, "meta nfproto ipv6 reject")
	require.NotEqual(t, -1, local, "every address of the node itself")
	require.NotEqual(t, -1, v6, "all of IPv6")
	// The exceptions come first, so the git server and the stub resolver stay reachable.
	assert.Less(t, line(lines, "tcp dport 80 accept"), local)
	assert.Less(t, line(lines, "ct original protocol tcp ct original ip daddr 10.0.0.2"), line(lines, "172.16.0.0/12"), "the rewritten destination (a container's private address) is let through before the private ranges are refused")
	assert.Less(t, line(lines, "th dport 53 accept"), local)
}

func TestNameServersAreReachableOnPort53Only(t *testing.T) {
	out, err := Render(Params{JobUID: 5, SubIDs: sub, GitAddr: "10.0.0.2", GitPort: 80, DNS: []string{"10.0.0.2", "192.168.1.1", "127.0.0.53", "192.168.1.1"}})
	require.NoError(t, err)
	assert.Contains(t, out, "ip daddr { 127.0.0.53, 10.0.0.2, 192.168.1.1 } meta l4proto { tcp, udp } th dport 53 accept", "the stub resolver first, each server once")
	lines := strings.Split(out, "\n")
	assert.Less(t, line(lines, "th dport 53 accept"), line(lines, "fib daddr type local"), "the exception comes before the local and private refusals")
	// Without any listed server there is still the stub resolver.
	out, err = Render(Params{JobUID: 5, SubIDs: sub, GitAddr: "10.0.0.2", GitPort: 80})
	require.NoError(t, err)
	assert.Contains(t, out, "ip daddr { 127.0.0.53 } meta l4proto")
	for _, bad := range []string{"fd00::1", "not-an-address", "10.0.0.2 accept", "127.0.0.1", "127.0.0.54", "0.0.0.0", "224.0.0.251", "169.254.1.1"} {
		_, err := Render(Params{JobUID: 5, SubIDs: sub, GitAddr: "10.0.0.2", GitPort: 80, DNS: []string{bad}})
		assert.Error(t, err, bad)
	}
}

func TestNoMoreThanThreeNameServers(t *testing.T) {
	_, err := Render(Params{JobUID: 5, SubIDs: sub, GitAddr: "10.0.0.2", GitPort: 80, DNS: []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"}})
	assert.NoError(t, err)
	_, err = Render(Params{JobUID: 5, SubIDs: sub, GitAddr: "10.0.0.2", GitPort: 80, DNS: []string{"10.0.0.1", "10.0.0.2", "10.0.0.3", "10.0.0.4"}})
	assert.Error(t, err)
}

func TestRenderRefusesValuesThatCouldChangeTheRules(t *testing.T) {
	for _, p := range []Params{
		{JobUID: 0, SubIDs: sub, GitAddr: "10.0.0.2", GitPort: 80},
		{JobUID: -1, SubIDs: sub, GitAddr: "10.0.0.2", GitPort: 80},
		{JobUID: 5, SubIDs: sub, GitAddr: "10.0.0.2 accept", GitPort: 80},
		{JobUID: 5, SubIDs: sub, GitAddr: "fd00::2", GitPort: 80},
		{JobUID: 5, SubIDs: sub, GitAddr: "10.0.0.2", GitPort: 0},
		{JobUID: 5, SubIDs: sub, GitAddr: "10.0.0.2", GitPort: 70000},
		{JobUID: 5, GitAddr: "10.0.0.2", GitPort: 80},                                // no sub-ids: refused, not guessed
		{JobUID: 5, SubIDs: []IDRange{{0, 65536}}, GitAddr: "10.0.0.2", GitPort: 80}, // would judge root
		{JobUID: 5, SubIDs: []IDRange{{100000, 0}}, GitAddr: "10.0.0.2", GitPort: 80},
	} {
		_, err := Render(p)
		assert.Error(t, err, "%+v", p)
	}
}

// Only the job user's traffic is judged: everyone else is accepted on the first rule, before anything rejects.
func TestOtherUsersAreAcceptedFirst(t *testing.T) {
	lines := rendered(t)
	first := line(lines, "meta skuid")
	require.NotEqual(t, -1, first)
	for i, l := range lines {
		if strings.Contains(l, "reject") {
			assert.Less(t, first, i)
		}
	}
}
