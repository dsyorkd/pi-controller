package cirules

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRenderFillsEveryPlaceholder(t *testing.T) {
	out, err := Render(Params{JobUID: 1234, GitAddr: "192.168.1.5", GitPort: 3030})
	require.NoError(t, err)
	assert.NotContains(t, out, "@")
	assert.Contains(t, out, "meta skuid != 1234 accept")
	assert.Contains(t, out, "ip daddr 192.168.1.5 tcp dport 3030 accept")
}

// Every range a job must be kept out of is in the rules; this list is the contract, and the CI check has a listener in
// each of the ranges that Docker, VPNs and home networks use.
func TestEveryPrivateRangeIsRefused(t *testing.T) {
	out, err := Render(Params{JobUID: 5, GitAddr: "10.0.0.2", GitPort: 80})
	require.NoError(t, err)
	var v4, v6 string
	for _, l := range strings.Split(out, "\n") {
		switch {
		case strings.Contains(l, "ip daddr {"):
			v4 = l
		case strings.Contains(l, "ip6 daddr {"):
			v6 = l
		}
	}
	for _, c := range []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "0.0.0.0/8", "224.0.0.0/4"} {
		assert.Contains(t, v4, c)
	}
	for _, c := range []string{"::1/128", "fc00::/7", "fe80::/10", "fd7a:115c:a1e0::/48", "::ffff:0:0/96"} {
		assert.Contains(t, v6, c)
	}
	assert.Contains(t, v4, "reject")
	assert.Contains(t, v6, "reject")
}

func TestRenderRefusesValuesThatCouldChangeTheRules(t *testing.T) {
	for _, p := range []Params{
		{JobUID: 0, GitAddr: "10.0.0.2", GitPort: 80},
		{JobUID: -1, GitAddr: "10.0.0.2", GitPort: 80},
		{JobUID: 5, GitAddr: "10.0.0.2 accept", GitPort: 80},
		{JobUID: 5, GitAddr: "fd00::2", GitPort: 80},
		{JobUID: 5, GitAddr: "10.0.0.2", GitPort: 0},
		{JobUID: 5, GitAddr: "10.0.0.2", GitPort: 70000},
	} {
		_, err := Render(p)
		assert.Error(t, err, "%+v", p)
	}
}

// The job user's own traffic is the only traffic the rules judge: everyone else is accepted on the first line.
func TestOtherUsersAreAcceptedFirst(t *testing.T) {
	out, _ := Render(Params{JobUID: 5, GitAddr: "10.0.0.2", GitPort: 80})
	lines := strings.Split(out, "\n")
	first := -1
	for i, l := range lines {
		if strings.Contains(l, "meta skuid") {
			first = i
		}
		if strings.Contains(l, "reject") {
			require.NotEqual(t, -1, first)
			assert.Less(t, first, i)
		}
	}
}
