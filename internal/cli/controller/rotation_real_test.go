package controller

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/fleet/replicated"
	"github.com/dsyorkd/pi-controller/internal/fleet/rotation"
	"github.com/dsyorkd/pi-controller/internal/fleetsecret"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/sealed"
	"github.com/dsyorkd/pi-controller/internal/sealed/sealedtest"
	"github.com/dsyorkd/pi-controller/internal/services"
)

// rotMember is one member of a real replicated group with the pieces a change of the fleet secret needs. Everything
// that is process-wide in a real controller (the keyrings) is recorded per member instead, since the members share one
// process here.
type rotMember struct {
	*fleetMember
	secretFile string
	shared     *sharedSecrets
	eng        *rotation.Engine
	host       rotationHost
	mu         sync.Mutex
	applied    *fleetsecret.Keyset
	resealed   int
	removed    []string
}

func (m *rotMember) appliedKeyset() *fleetsecret.Keyset {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.applied
}

// newRotationGroup makes three members with their own secret files and published member keys.
func newRotationGroup(t *testing.T, basePort int) []*rotMember {
	t.Helper()
	ms := newFleet(t, []string{"pi-a", "pi-b", "pi-c"}, basePort)
	first, err := os.ReadFile(ms[0].cfg.Fleet.SecretFile)
	require.NoError(t, err)
	var out []*rotMember
	for _, fm := range ms {
		fm.node.SetForwardGuard(replicated.GuardMemberRecords(nil))
		fm.cfg.Fleet.SecretFile = filepath.Join(t.TempDir(), "fleet.secret") // each member has its own copy
		require.NoError(t, os.WriteFile(fm.cfg.Fleet.SecretFile, first, 0o600))
		m := &rotMember{fleetMember: fm, secretFile: fm.cfg.Fleet.SecretFile}
		ks, _, err := fleetsecret.LoadKeyset(m.secretFile)
		require.NoError(t, err)
		m.applied = ks
		m.shared = &sharedSecrets{db: fm.db, repl: services.RaftReplicator{Node: fm.node}, node: fm.node, log: logger.Default()}
		require.NoError(t, m.shared.useMemberKey(fm.cfg))
		out = append(out, m)
	}
	require.Eventually(t, func() bool { return leaderOf(ms) != nil }, 20*time.Second, 50*time.Millisecond)
	for _, m := range out {
		m := m
		require.Eventually(t, func() bool { return m.shared.publishMemberKey() == nil }, 20*time.Second, 50*time.Millisecond)
	}
	for _, m := range out {
		m := m
		require.Eventually(t, func() bool { return m.hasKeyOf(out) }, 20*time.Second, 50*time.Millisecond)
	}
	return out
}

// hasKeyOf says whether this member has every member's published key.
func (m *rotMember) hasKeyOf(all []*rotMember) bool {
	for _, o := range all {
		if !m.has(replicated.MemberKeyPrefix+o.id, o.shared.memberKey) {
			return false
		}
	}
	return true
}

func (m *rotMember) attach(t *testing.T) {
	host := rotationHost{
		selfID: m.id, secretFile: m.secretFile, db: m.db.DB(), repl: m.shared.repl, node: m.node, key: m.shared.memberPriv,
		revoke: func(id string) (int, error) {
			m.mu.Lock()
			m.removed = append(m.removed, id)
			m.mu.Unlock()
			return 0, nil
		},
		apply:  func(ks *fleetsecret.Keyset) error { m.mu.Lock(); m.applied = ks; m.mu.Unlock(); return nil },
		reseal: func() error { m.mu.Lock(); m.resealed++; m.mu.Unlock(); return nil },
		snapshot: func() error {
			_, _, err := resealEnvelopes(m.db.DB())
			if err != nil {
				return err
			}
			return m.node.ForceSnapshot()
		},
	}
	m.host = host
	m.eng = rotation.New(newRotationEnv(host))
}

func leaderRot(ms []*rotMember) *rotMember {
	for _, m := range ms {
		if m.alive() && m.node.IsLeader() {
			return m
		}
	}
	return nil
}

// stepUntilDone steps the listed members until the rotation record is gone from every one of them.
func stepUntilDone(t *testing.T, ms []*rotMember) {
	t.Helper()
	require.Eventually(t, func() bool {
		for _, m := range ms {
			if err := m.eng.Step(); err != nil {
				t.Logf("%s: %v", m.id, err)
			}
		}
		for _, m := range ms {
			_, ok, err := rotationEnv{rotationHost{db: m.db.DB()}}.Record()
			if err != nil || ok {
				return false
			}
		}
		return true
	}, 60*time.Second, 100*time.Millisecond, "the change finishes on every member")
}

func TestAChangeOfTheFleetSecretRunsOnARealGroup(t *testing.T) {
	ms := newRotationGroup(t, 19500)
	for _, m := range ms {
		m.attach(t)
	}
	leader := leaderRot(ms)
	require.NotNil(t, leader)
	require.NoError(t, leader.eng.Start(rotation.StartOptions{}))
	assert.ErrorIs(t, leader.eng.Start(rotation.StartOptions{}), rotation.ErrRunning, "a second change is refused")
	for _, m := range ms {
		if m != leader {
			assert.ErrorIs(t, m.eng.Start(rotation.StartOptions{}), rotation.ErrNotLeader)
		}
	}
	var forged replicated.Command
	for _, m := range ms {
		if m != leader {
			forged = replicated.Command{Type: replicated.CmdSetSetting, Key: replicated.SecretRotationKey, Value: "x"}
			require.Error(t, m.shared.repl.Replicate(forged), "a member cannot write the record itself")
		}
	}

	stepUntilDone(t, ms)

	var id string
	for _, m := range ms {
		ks, _, err := fleetsecret.LoadKeyset(m.secretFile)
		require.NoError(t, err)
		require.Len(t, ks.Gens, 1, "%s keeps only the new generation", m.id)
		require.Equal(t, 1, ks.Current().N)
		require.Equal(t, ks.Gens, m.appliedKeyset().Gens, "%s: the keyrings follow the file", m.id)
		if id == "" {
			id = ks.Current().ID()
		}
		require.Equal(t, id, ks.Current().ID(), "every member holds the same secret")
	}
	assert.Equal(t, 1, leader.resealed)
}

func TestLockingAMemberOutOfARealGroupLeavesItOnTheOldSecret(t *testing.T) {
	ms := newRotationGroup(t, 19560)
	for _, m := range ms {
		m.attach(t)
	}
	leader := leaderRot(ms)
	require.NotNil(t, leader)
	var c *rotMember // the member locked out is one that is not running the change
	for _, m := range ms {
		if m != leader {
			c = m
			break
		}
	}
	require.NoError(t, leader.eng.Start(rotation.StartOptions{Revoke: []string{c.id}}))
	assert.Contains(t, leader.removed, c.id, "it was cut off first")

	var rest []*rotMember
	for _, m := range ms {
		if m != c {
			rest = append(rest, m)
		}
	}
	stepUntilDone(t, rest)

	for _, m := range rest {
		ks, _, err := fleetsecret.LoadKeyset(m.secretFile)
		require.NoError(t, err)
		require.Equal(t, 1, ks.Current().N)
		require.Len(t, ks.Gens, 1)
	}
	old, _, err := fleetsecret.LoadKeyset(c.secretFile)
	require.NoError(t, err)
	assert.Equal(t, 0, old.Current().N, "the locked-out member never got the new secret")
	assert.Len(t, old.Gens, 1)
}

func TestApplyingAKeysetPutsTheNewGenerationFirstInEveryKeyring(t *testing.T) {
	sealedtest.Set(t, nil, nil)
	db := testDB(t)
	s := &sharedSecrets{db: db, log: logger.Default()}
	oldSecret, newSecret := strings.Repeat("old-generation-", 3), strings.Repeat("new-generation-", 3)
	ks := (&fleetsecret.Keyset{Gens: []fleetsecret.Generation{{N: 0, Secret: []byte(oldSecret)}}}).
		WithGeneration(1, []byte(newSecret))
	cur, err := ks.MakeCurrent(1)
	require.NoError(t, err)

	caSvc := services.NewCAService(db, t.TempDir())
	require.NoError(t, s.applyKeyset(cur, rotationParts{ca: caSvc}))

	oldBox, err := services.NewSecretBoxFromKey(fleetsecret.Derive([]byte(oldSecret), sharedSecretsLabel))
	require.NoError(t, err)
	newBox, err := services.NewSecretBoxFromKey(fleetsecret.Derive([]byte(newSecret), sharedSecretsLabel))
	require.NoError(t, err)
	v, err := s.box.Seal("x")
	require.NoError(t, err)
	got, err := newBox.Open(v)
	require.NoError(t, err)
	assert.Equal(t, "x", got, "the shared box seals with the new generation")
	old, err := oldBox.Seal("y")
	require.NoError(t, err)
	require.Len(t, s.older, 1)
	got, err = s.older[0].Open(old)
	require.NoError(t, err)
	assert.Equal(t, "y", got, "and still opens what the old one sealed")

	envelope, err := sealed.SealRecord(sealed.KindNode, "agent_token", "aa:bb:cc:dd:ee:ff", "tok")
	require.NoError(t, err)
	assert.Contains(t, envelope, sealed.EnvelopePrefix+sealed.KeyID(fleetsecret.Derive([]byte(newSecret), recordKeyLabel))+":")

	require.NoError(t, s.applyKeyset(cur.Drop(func(n int) bool { return n < 1 }), rotationParts{ca: caSvc}))
	assert.Empty(t, s.older, "after the old generation is retired nothing is kept for it")
	_, err = s.box.Open(old)
	assert.Error(t, err)
}

// A leader that has not seen the newest record must not overwrite it: the claim carries what the caller read, and every
// member compares that with what it holds when it applies the claim.
func TestAClaimBuiltOnAnOlderRecordChangesNothing(t *testing.T) {
	ms := newRotationGroup(t, 19580)
	leader := leaderRot(ms)
	require.NotNil(t, leader)
	leader.attach(t)
	env := newRotationEnv(leader.host)

	first := rotation.Record{Epoch: 1, Nonce: "a", Phase: rotation.PhasePrepare}
	require.NoError(t, env.ClaimRecord(nil, first))
	second := first
	second.Phase = rotation.PhaseSwitch
	require.NoError(t, env.ClaimRecord(&first, second))

	// A caller that still holds the first record, with the leader's own check bypassed (as a leader that is behind would
	// have it), is refused by the claim itself and the stored record stays the second.
	stale, err := encodeRecord(first)
	require.NoError(t, err)
	third, err := encodeRecord(rotation.Record{Epoch: 1, Nonce: "a", Phase: rotation.PhaseSnapshot})
	require.NoError(t, err)
	err = leader.node.ClaimExpecting(replicated.SecretRotationKey, third, &stale, services.ReplicateTimeout)
	require.ErrorIs(t, err, replicated.ErrClaimed)
	// A claim for "no record yet" is refused too while one exists.
	err = leader.node.ClaimExpecting(replicated.SecretRotationKey, third, nil, services.ReplicateTimeout)
	require.ErrorIs(t, err, replicated.ErrClaimed)

	got, ok, err := env.Record()
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, rotation.PhaseSwitch, got.Phase)

	// A follower cannot write the record at all.
	for _, m := range ms {
		if m != leader {
			require.ErrorAs(t, m.node.ClaimExpecting(replicated.SecretRotationKey, third, nil, time.Second), new(replicated.ErrNotLeader))
		}
	}
}
