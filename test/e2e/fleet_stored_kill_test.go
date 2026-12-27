//go:build e2e

package e2e

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/dsyorkd/pi-controller/internal/sealed"
	"github.com/dsyorkd/pi-controller/internal/services"
)

const storedKeyRoute = "/api/v1/fleet/keys/stored"

// changeIsOver says whether no member reports a running change on the route.
func (f *realFleet) changeIsOver(route string) bool {
	for _, n := range f.nodes {
		if running, _ := keyPhase(n, f.tokenOf(n), route); running {
			return false
		}
	}
	return true
}

// waitForGossip waits until every node lists every node as online in gossip. A change of the stored-secrets key does not
// start before each member has told the fleet which sealed format it reads.
func (f *realFleet) waitForGossip(t *testing.T) {
	t.Helper()
	for _, n := range f.nodes {
		require.Eventually(t, func() bool {
			code, raw := n.call(http.MethodGet, "/api/v1/fleet/members", f.tokenOf(n), nil)
			var v struct {
				Members []struct {
					Name   string `json:"name"`
					Online bool   `json:"online"`
				} `json:"members"`
			}
			if code != http.StatusOK || json.Unmarshal(raw, &v) != nil {
				return false
			}
			online := 0
			for _, m := range v.Members {
				if m.Online {
					online++
				}
			}
			return online == len(f.nodes)
		}, 2*time.Minute, time.Second, "%s sees every member online in gossip\n%s", n.id, n.tail())
	}
}

// cutAndFinish stops the node as soon as it reports the phase, checks that the others keep the change on record, starts
// the node again and waits until the change is over everywhere.
func (f *realFleet) cutAndFinish(t *testing.T, victim *fleetNode, route, phase string) {
	t.Helper()
	killWhen(t, f, victim, route, phase)
	for _, n := range f.nodes {
		if n == victim {
			continue
		}
		require.Eventually(t, func() bool {
			running, _ := keyPhase(n, f.tokenOf(n), route)
			return running
		}, time.Minute, time.Second, "%s keeps the change on record while %s is gone", n.id, victim.id)
	}
	victim.start()
	victim.waitReady(120 * time.Second)
	f.tokens = map[*fleetNode]string{}
	require.Eventually(t, func() bool { return f.changeIsOver(route) }, 5*time.Minute, 2*time.Second,
		"the change finishes on every node once %s is back\n%s", victim.id, victim.tail())
}

// assertRowsOpen stops every node and reads its own database with its own key files, as the process would at its next
// start: the agent token must open, and the row must name the key the node now holds. No spare key file may remain.
func (f *realFleet) assertRowsOpen(t *testing.T, stage, agentToken string) {
	t.Helper()
	require.Eventually(t, func() bool {
		for _, n := range f.nodes {
			for _, suffix := range []string{services.OldKeySuffix, ".next"} {
				if _, err := os.Stat(filepath.Join(n.dir, "data", "secrets.key"+suffix)); err == nil {
					return false
				}
			}
		}
		return true
	}, 2*time.Minute, time.Second, "%s: no node keeps a spare key file once the change is over", stage)
	for _, n := range f.nodes {
		n.stop()
	}
	var kid string
	for _, n := range f.nodes {
		keyFile := filepath.Join(n.dir, "data", "secrets.key")
		box, err := services.NewSecretBox(keyFile)
		require.NoError(t, err, "%s: %s opens its key", stage, n.id)
		if kid == "" {
			kid = box.CurrentKeyID()
		}
		assert.Equal(t, kid, box.CurrentKeyID(), "%s: %s holds the same key as the others", stage, n.id)
		for _, suffix := range []string{services.OldKeySuffix, ".next"} {
			assert.NoFileExists(t, keyFile+suffix, "%s: %s keeps no spare key file", stage, n.id)
		}
		db, err := gorm.Open(sqlite.Open(filepath.Join(n.dir, "data", "pi.db")), &gorm.Config{})
		require.NoError(t, err)
		var row struct {
			ID         uint
			AgentToken string
		}
		require.NoError(t, db.Raw("SELECT id, agent_token FROM nodes WHERE name = ?", "pi-sealed").Scan(&row).Error)
		raw := row.AgentToken
		assert.True(t, strings.HasPrefix(raw, sealed.PrefixV2+kid+":"), "%s: %s row names the key it holds", stage, n.id)
		old := sealed.Swap(box)
		opened, openErr := sealed.Open("nodes", "agent_token", row.ID, raw)
		sealed.Swap(old)
		require.NoError(t, openErr, "%s: %s opens its own sealed row", stage, n.id)
		assert.Equal(t, agentToken, opened, "%s: %s reads the same token back", stage, n.id)
		sqlDB, err := db.DB()
		require.NoError(t, err)
		require.NoError(t, sqlDB.Close())
	}
	for _, n := range f.nodes {
		n.start()
	}
	for _, n := range f.nodes {
		n.waitReady(120 * time.Second)
	}
	f.tokens = map[*fleetNode]string{}
}

// The key that seals stored secrets is changed on three real processes, and each time a member is killed without
// warning in the middle of it: first the leader while rows are being sealed again, then a follower. Losing this key would
// lose data, so after each change every node is stopped and its own database is opened with its own key files: the agent
// token must still open and every row must name the key the node holds.
func TestAMemberKilledInTheMiddleOfAStoredKeyChangeStillOpensItsSealedRows(t *testing.T) {
	f := startRealFleetWith(t, true)
	for _, n := range f.nodes {
		f.tokenOf(n)
	}
	agentToken := joinSealedNode(t, f.nodes[0], f.tokenOf(f.nodes[0]))
	for _, n := range f.nodes {
		require.Eventually(t, func() bool { return n.hasNode(f.tokenOf(n), "pi-sealed") }, 60*time.Second, 500*time.Millisecond,
			"%s sees the joined node\n%s", n.id, n.tail())
	}

	f.waitForGossip(t)
	leader := f.startChangeOnTheLeader(t, f.nodes, storedKeyRoute)
	t.Logf("%s leads; it is killed while rows are sealed again", leader.id)
	f.cutAndFinish(t, leader, storedKeyRoute, "reseal")
	f.assertRowsOpen(t, "after the leader was killed", agentToken)

	f.waitForGossip(t)
	leader = f.startChangeOnTheLeader(t, f.nodes, storedKeyRoute)
	var follower *fleetNode
	for _, n := range f.nodes {
		if n != leader {
			follower = n
			break
		}
	}
	t.Logf("%s is a follower; it is killed at the switch", follower.id)
	f.cutAndFinish(t, follower, storedKeyRoute, "switch")
	f.assertRowsOpen(t, "after a follower was killed", agentToken)
}
