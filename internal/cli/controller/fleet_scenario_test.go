package controller

import (
	"crypto/x509"
	"encoding/pem"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/ca"
	"github.com/dsyorkd/pi-controller/internal/config"
	"github.com/dsyorkd/pi-controller/internal/fleet/replicated"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/services"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

// A fleet member as the controller starts it: its own database, its own Raft
// state and its own fleet certificate, talking to the others over TLS.
type fleetMember struct {
	id   string
	cfg  *config.Config
	db   *storage.Database
	node *replicated.Node
	cert []byte
}

func (m *fleetMember) alive() bool { return m.node != nil }

func (m *fleetMember) start(t *testing.T) {
	t.Helper()
	m.cfg.Fleet.Replication.Bootstrap = false // a restart never founds a second fleet
	n, err := startReplication(m.cfg, m.db, logger.Default())
	require.NoError(t, err)
	m.node = n
}

func (m *fleetMember) stop(t *testing.T) {
	t.Helper()
	require.NoError(t, m.node.Close())
	m.node = nil
}

func (m *fleetMember) set(key, value string) error {
	return services.RaftReplicator{Node: m.node}.Replicate(replicated.Command{Type: replicated.CmdSetSetting, Key: key, Value: value})
}

func (m *fleetMember) has(key, value string) bool {
	var s models.Setting
	return m.db.DB().Where("key = ?", key).First(&s).Error == nil && s.Value == value
}

// newFleet starts n members on one machine: the first founds the fleet and the
// others join it with certificates the first one's CA issued.
func newFleet(t *testing.T, ids []string, basePort int) []*fleetMember {
	t.Helper()
	var ms []*fleetMember
	for i, id := range ids {
		port := basePort + i*20 // the forward port is the Raft port + 1
		m := &fleetMember{id: id, cfg: replConfig(t, id, port, i == 0), db: testDB(t)}
		if i > 0 {
			m.cfg.Fleet.SecretFile = ms[0].cfg.Fleet.SecretFile
			root, err := ca.Load(filepath.Join(ms[0].cfg.App.DataDir, "ca"))
			require.NoError(t, err)
			b, err := services.IssueNodeBundle(root, id, m.cfg.Fleet.AdvertiseAddr, services.NodeCertTTL)
			require.NoError(t, err)
			require.NoError(t, writeIdentity(tlsDir(m.cfg), b))
			m.cfg.Fleet.Replication.JoinVia = ids[0]
			m.cert = b.CertPEM
		}
		n, err := startReplication(m.cfg, m.db, logger.Default())
		require.NoError(t, err)
		m.node = n
		t.Cleanup(func() {
			if m.alive() {
				_ = m.node.Close()
			}
		})
		if i > 0 {
			require.NoError(t, ms[0].node.AddVoter(id, m.cfg.Fleet.AdvertiseAddr+":"+strconv.Itoa(port)))
		}
		ms = append(ms, m)
	}
	return ms
}

func leaderOf(ms []*fleetMember) *fleetMember {
	for _, m := range ms {
		if m.alive() && m.node.IsLeader() {
			return m
		}
	}
	return nil
}

func serialOfPEM(t *testing.T, certPEM []byte) string {
	t.Helper()
	blk, _ := pem.Decode(certPEM)
	require.NotNil(t, blk)
	c, err := x509.ParseCertificate(blk.Bytes)
	require.NoError(t, err)
	return services.SerialOf(c)
}

// The whole story of a fleet of three, one step after the other: it forms,
// shares records, loses its leader and carries on, takes the old leader back,
// removes and locks out a node, and a lone survivor recovers.
func TestAFleetOfThreeFormsSharesLosesItsLeaderAndRecovers(t *testing.T) {
	ms := newFleet(t, []string{"pi-a", "pi-b", "pi-c"}, 18600)
	waitFor := func(what string, cond func() bool) {
		t.Helper()
		require.Eventually(t, cond, 20*time.Second, 50*time.Millisecond, what)
	}

	// 1. It forms: all three agree on a leader, and a write from a follower reaches everyone.
	waitFor("a leader is elected", func() bool { return leaderOf(ms) != nil })
	var follower *fleetMember
	for _, m := range ms {
		if !m.node.IsLeader() {
			follower = m
			break
		}
	}
	require.NoError(t, follower.set("scenario.one", "from a follower"))
	for _, m := range ms {
		m := m
		waitFor(m.id+" has the shared setting", func() bool { return m.has("scenario.one", "from a follower") })
	}

	// 2. The leader is lost: the others elect one and carry on.
	old := leaderOf(ms)
	old.stop(t)
	var rest []*fleetMember
	for _, m := range ms {
		if m.alive() {
			rest = append(rest, m)
		}
	}
	waitFor("a new leader is elected", func() bool { return leaderOf(rest) != nil })
	waitFor("the new leader has caught up", func() bool { return leaderOf(rest).node.CaughtUp() })
	require.NoError(t, rest[0].set("scenario.two", "while one was down"))
	for _, m := range rest {
		m := m
		waitFor(m.id+" has the setting written during the outage", func() bool { return m.has("scenario.two", "while one was down") })
	}

	// 3. The old leader comes back as a follower and catches up.
	old.start(t)
	waitFor("the returned node catches up", func() bool { return old.has("scenario.two", "while one was down") })
	waitFor("it is ready", func() bool { return old.node.CaughtUp() })
	assert.False(t, old.node.IsLeader() && leaderOf(rest) != nil && leaderOf(rest) != old, "there is one leader")

	// 4. A node is removed and its certificate revoked: it cannot write any more.
	var victim *fleetMember
	for _, m := range ms {
		if m.cert != nil && m != leaderOf(ms) {
			victim = m
			break
		}
	}
	require.NotNil(t, victim)
	lead := leaderOf(ms)
	require.NotNil(t, lead)
	require.NoError(t, lead.set("fleet.revoked."+serialOfPEM(t, victim.cert), "{}"))
	waitFor("a revoked node's writes are refused even before it is removed", func() bool { return victim.set("scenario.three", "should not land") != nil })
	require.NoError(t, lead.node.RemoveServer(victim.id))
	assert.False(t, lead.has("scenario.three", "should not land"))
	victim.stop(t)
	victim.start(t) // it cannot rejoin with a revoked certificate
	time.Sleep(2 * time.Second)
	assert.Error(t, victim.set("scenario.four", "still refused"))

	// 5. Only one node survives: it recovers as a fleet of one with everything it had.
	var survivor *fleetMember
	for _, m := range ms {
		if m != victim && m.alive() {
			if survivor == nil {
				survivor = m
			} else {
				m.stop(t)
			}
		}
	}
	victim.stop(t)
	survivor.stop(t)
	_, err := recoverFleet(survivor.cfg, survivor.db, time.Now())
	require.NoError(t, err)
	survivor.start(t)
	require.NoError(t, survivor.node.WaitLeader(15*time.Second))
	waitFor("the survivor is ready", survivor.node.CaughtUp)
	assert.True(t, survivor.has("scenario.one", "from a follower"))
	assert.True(t, survivor.has("scenario.two", "while one was down"))
	require.NoError(t, survivor.set("scenario.five", "after recovery"))
}

// With holder keys on, a node that joins the fleet does not receive the root key
// until a holder grants it.
func TestWithHolderKeysAJoinerHasNoRootUntilAHolderGrantsIt(t *testing.T) {
	log := logger.Default()
	seedCfg := replConfig(t, "pi-03", 18701, true)
	seedCfg.Fleet.Replication.CAHolderKeys = true
	seedDB := testDB(t)
	seed, err := startReplication(seedCfg, seedDB, log)
	require.NoError(t, err)
	t.Cleanup(func() { _ = seed.Close() })
	seedCA := services.NewCAService(seedDB, seedCfg.App.DataDir)
	require.NoError(t, shareCA(seedCfg, seedCA, services.RaftReplicator{Node: seed}))
	assert.Equal(t, []string{"pi-03"}, seedCA.Holders())

	joinCfg := replConfig(t, "pi-04", 18721, false)
	joinCfg.Fleet.SecretFile = seedCfg.Fleet.SecretFile
	joinCfg.Fleet.Replication.CAHolderKeys = true
	joinCfg.Fleet.Replication.CAHolder = true
	enrol(t, seedCfg, joinCfg, "pi-04")
	joinDB := testDB(t)
	joiner, err := startReplication(joinCfg, joinDB, log)
	require.NoError(t, err)
	t.Cleanup(func() { _ = joiner.Close() })
	require.NoError(t, seed.AddVoter("pi-04", "127.0.0.1:18721"))
	joinCA := services.NewCAService(joinDB, joinCfg.App.DataDir)
	require.NoError(t, shareCA(joinCfg, joinCA, services.RaftReplicator{Node: joiner}))

	require.Eventually(t, func() bool { _, ok := joinCA.SharedRootCertPEM(); return ok }, 10*time.Second, 50*time.Millisecond)
	_, err = joinCA.Get()
	assert.ErrorIs(t, err, services.ErrNotHolder, "the fleet secret alone gives it nothing")

	fp, err := joinCA.LocalHolderFingerprint()
	require.NoError(t, err)
	require.Eventually(t, func() bool { return seedCA.AddHolder("tester", "pi-04", fp) == nil }, 10*time.Second, 100*time.Millisecond, "the joiner's key reaches the seed")
	require.Eventually(t, joinCA.IsHolder, 10*time.Second, 50*time.Millisecond)
	got, err := joinCA.Get()
	require.NoError(t, err)
	root, err := seedCA.Get()
	require.NoError(t, err)
	assert.Equal(t, root.Fingerprint(), got.Fingerprint())
}
