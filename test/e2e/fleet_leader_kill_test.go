//go:build e2e

package e2e

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	signingKeyRoute = "/api/v1/fleet/keys/signing"
	secretRoute     = "/api/v1/fleet/secret/rotation"
)

// phase reads how far a change (of the sign-in key or the fleet secret, by route) is, as one node sees it. A node that
// does not answer with a status (it is catching up with the fleet, say) says nothing about the change: running and
// phase are then both empty and known is false, so a caller never takes "no answer" for "the change is over". A token
// made under a key that has since changed is refused (401): it is dropped, and the next call signs in again.
func (f *realFleet) phase(n *fleetNode, route string) (running bool, phase string, known bool) {
	code, raw := n.call(http.MethodGet, route, f.tokenOf(n), nil)
	if code == http.StatusUnauthorized {
		delete(f.tokens, n)
	}
	if code != http.StatusOK {
		return false, "", false
	}
	var v struct {
		Running bool   `json:"running"`
		Phase   string `json:"phase"`
	}
	if json.Unmarshal(raw, &v) != nil {
		return false, "", false
	}
	return v.Running, v.Phase, true
}

// startChangeOnTheLeader starts a change on whichever node leads and returns that node. A node
// that is not the leader says who is.
func (f *realFleet) startChangeOnTheLeader(t *testing.T, live []*fleetNode, route string) *fleetNode {
	t.Helper()
	var leader *fleetNode
	told := map[string]bool{}
	require.Eventually(t, func() bool {
		for _, n := range live {
			code, raw := n.call(http.MethodPost, route, f.tokenOf(n), struct{}{})
			if code == http.StatusOK {
				leader = n
				return true
			}
			if note := strings.TrimSpace(string(raw)); code != http.StatusServiceUnavailable && !told[note] {
				told[note] = true
				t.Logf("%s does not start the change yet: %d %s", n.id, code, note)
			}
			var v struct {
				Leader string `json:"leader"`
			}
			if json.Unmarshal(raw, &v) == nil && v.Leader != "" {
				for _, m := range live {
					if m.id == v.Leader {
						code, _ = m.call(http.MethodPost, route, f.tokenOf(m), struct{}{})
						if code == http.StatusOK {
							leader = m
							return true
						}
					}
				}
			}
		}
		return false
	}, 2*time.Minute, time.Second, "a change is started on the leader")
	return leader
}

// killWhen stops the node the moment its own view of the change reaches the phase.
func killWhen(t *testing.T, f *realFleet, n *fleetNode, route, phase string) {
	t.Helper()
	require.Eventually(t, func() bool {
		running, got, _ := f.phase(n, route)
		return running && got == phase
	}, 2*time.Minute, 50*time.Millisecond, "the change reaches %q on %s\n%s", phase, n.id, n.tail())
	n.stop()
}

// The leader is killed in the middle of a change of the sign-in key, once while members prepare and once at the switch.
// The others elect a leader, the change waits for the member that is gone, and when it comes back the new leader finishes
// it: every node ends with the same new key, nothing is left half done and a token under the retired key is refused.
func TestTheLeaderIsKilledInTheMiddleOfAKeyChangeAndTheFleetFinishesIt(t *testing.T) {
	f := startRealFleet(t)
	for _, n := range f.nodes {
		f.tokenOf(n)
	}
	for _, phase := range []string{"prepare", "switch"} {
		oldKey, old := signingKeyOf(t, f.nodes[1]), f.tokens[f.nodes[1]]
		leader := f.startChangeOnTheLeader(t, f.nodes, signingKeyRoute)
		t.Logf("%s leads; it is killed when the change reaches %q", leader.id, phase)
		killWhen(t, f, leader, signingKeyRoute, phase)

		var rest []*fleetNode
		for _, n := range f.nodes {
			if n != leader {
				rest = append(rest, n)
			}
		}
		// The two that are left elect a leader and keep the change on record, waiting for the one that is gone.
		require.Eventually(t, func() bool {
			for _, n := range rest {
				if running, _, known := f.phase(n, signingKeyRoute); !known || !running {
					return false
				}
			}
			return true
		}, time.Minute, time.Second, "the change is still on record on the other members")

		leader.start()
		leader.waitReady(120 * time.Second)
		f.tokens = map[*fleetNode]string{}
		require.Eventually(t, func() bool {
			for _, n := range f.nodes {
				if running, _, known := f.phase(n, signingKeyRoute); !known || running {
					return false
				}
			}
			return true
		}, 4*time.Minute, 2*time.Second, "the change finishes on every node after the leader returns\n%s\n%s", leader.tail(), rest[0].tail())
		require.Eventually(t, func() bool { return holdsOnlyTheNewKey(t, f, oldKey, old) }, time.Minute, time.Second,
			"every node holds the new key alone")
		assertOnlyTheNewKey(t, f, "after the leader was killed at "+phase, oldKey, old)

		f.tokens = map[*fleetNode]string{}
		fresh := f.tokenOf(f.nodes[2])
		for _, n := range f.nodes {
			assert.True(t, accepted(n, fresh), "%s accepts a sign-in made on another node under the new key (%s)", n.id, phase)
		}
		out, err := f.keysCmd(f.nodes[2], "status", "--signing")
		require.NoError(t, err, out)
		assert.True(t, strings.Contains(out, "No change of the sign-in key is running"), out)
		for _, n := range f.nodes {
			f.tokenOf(n) // the next round starts from tokens made under the new key
		}
	}
}

// The same for the fleet secret: the leader is killed at the switch, the other two keep the change on record, and when
// the leader returns the change finishes with every node on the same single new generation and the fleet still working.
func TestTheLeaderIsKilledInTheMiddleOfAFleetSecretChangeAndTheFleetFinishesIt(t *testing.T) {
	f := startRealFleet(t)
	for _, n := range f.nodes {
		f.tokenOf(n)
	}
	f.writeUser(f.nodes[1], "before-change")
	oldKeys := readKeyset(t, f.nodes[0])

	leader := f.startChangeOnTheLeader(t, f.nodes, secretRoute)
	t.Logf("%s leads; it is killed at the switch", leader.id)
	killWhen(t, f, leader, secretRoute, "switch")
	var rest []*fleetNode
	for _, n := range f.nodes {
		if n != leader {
			rest = append(rest, n)
		}
	}
	require.Eventually(t, func() bool {
		for _, n := range rest {
			if running, _, known := f.phase(n, secretRoute); !known || !running {
				return false
			}
		}
		return true
	}, time.Minute, time.Second, "the change is still on record on the other members")

	leader.start()
	leader.waitReady(120 * time.Second)
	require.Eventually(t, func() bool {
		for _, n := range f.nodes {
			if running, _, known := f.phase(n, secretRoute); !known || running {
				return false
			}
		}
		return true
	}, 4*time.Minute, 2*time.Second, "the change finishes on every node after the leader returns\n%s\n%s", leader.tail(), rest[0].tail())

	want := readKeyset(t, f.nodes[0])
	assert.NotEqual(t, oldKeys.Secret, want.Secret, "the secret changed")
	for _, n := range f.nodes {
		// A member drops the old generation when it retires it, which can be a moment after the record is gone.
		require.Eventually(t, func() bool { return readKeyset(t, n).Count == 1 }, time.Minute, 500*time.Millisecond,
			"%s holds one generation\n%s", n.id, n.tail())
		assert.Equal(t, want.Secret, readKeyset(t, n).Secret, "%s holds the same secret as the others", n.id)
	}
	f.writeUser(f.nodes[2], "after-change")
	for _, n := range f.nodes {
		f.seen(n, "after-change")
		f.seen(n, "before-change")
	}
}
