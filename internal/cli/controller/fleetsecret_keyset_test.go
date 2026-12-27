package controller

import (
	"bytes"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/fleet/replicated"
	"github.com/dsyorkd/pi-controller/internal/fleetsecret"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/sealed"
	"github.com/dsyorkd/pi-controller/internal/sealed/sealedtest"
	"github.com/dsyorkd/pi-controller/internal/services"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

// Built at run time: a secret written out as a literal looks like a leaked key to the secret scan.
var (
	keysetOldSecret = strings.Repeat("old-generation-", 3)
	keysetNewSecret = strings.Repeat("new-generation-", 3)
)

// twoGenerations writes a secret file and a keyset file whose current generation is the new secret.
func twoGenerations(t *testing.T) string {
	t.Helper()
	p := secretFile(t, keysetOldSecret)
	ks := &fleetsecret.Keyset{Gens: []fleetsecret.Generation{{N: 1, Secret: []byte(keysetNewSecret)}, {N: 0, Secret: []byte(keysetOldSecret)}}}
	require.NoError(t, ks.Save(p))
	return p
}

func TestRecordsSealedUnderAnOlderGenerationStillOpen(t *testing.T) {
	const mac = "aa:bb:cc:dd:ee:ff"
	oldRing, err := sealed.NewKeyring(fleetsecret.Derive([]byte(keysetOldSecret), recordKeyLabel))
	require.NoError(t, err)
	sealedtest.Set(t, nil, oldRing)
	envelope, err := sealed.SealRecord(sealed.KindNode, "agent_token", mac, "agent-token-plain-1")
	require.NoError(t, err)

	keys, err := checkFleetSecret(twoGenerations(t))
	require.NoError(t, err)
	require.NoError(t, useRecordKey(keys))
	got, err := sealed.OpenRecord(sealed.KindNode, "agent_token", mac, envelope)
	require.NoError(t, err)
	assert.Equal(t, "agent-token-plain-1", got)

	fresh, err := sealed.SealRecord(sealed.KindNode, "agent_token", mac, "agent-token-plain-2")
	require.NoError(t, err)
	currentKid := sealed.KeyID(fleetsecret.Derive(keys.Current().Secret, recordKeyLabel))
	assert.Contains(t, fresh, sealed.EnvelopePrefix+currentKid+":", "new seals use the current generation")

	sealedtest.Set(t, nil, oldRing)
	_, err = sealed.OpenRecord(sealed.KindNode, "agent_token", mac, fresh)
	assert.Error(t, err, "a member that only has the older generation cannot open what is sealed now")
}

func TestSharedSecretsSealedUnderAnOlderGenerationAreAdoptedAndSealedAgain(t *testing.T) {
	p := twoGenerations(t)
	older, err := olderSecretBoxes(p)
	require.NoError(t, err)
	require.Len(t, older, 1)
	box, err := fleetSecretBox(p)
	require.NoError(t, err)

	oldBox, err := services.NewSecretBoxFromKey(fleetsecret.Derive([]byte(keysetOldSecret), sharedSecretsLabel))
	require.NoError(t, err)
	sealedValue, err := oldBox.Seal(base64.StdEncoding.EncodeToString([]byte("signing-key")))
	require.NoError(t, err)
	_, err = box.Open(sealedValue)
	require.Error(t, err, "the current generation does not open it by itself")

	path := filepath.Join(t.TempDir(), "jwt.secret")
	s := &sharedSecrets{box: box, older: older, log: logger.Default()}
	require.NoError(t, s.adopt("shared.jwt", path, sealedValue))
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "signing-key", string(got))
}

func TestAFleetWithOneGenerationBehavesAsBefore(t *testing.T) {
	p := secretFile(t, keysetOldSecret)
	keys, err := checkFleetSecret(p)
	require.NoError(t, err)
	assert.Len(t, keys.Gens, 1)
	older, err := olderSecretBoxes(p)
	require.NoError(t, err)
	assert.Empty(t, older)
	box, err := fleetSecretBox(p)
	require.NoError(t, err)
	plain, err := services.NewSecretBoxFromKey(fleetsecret.Derive([]byte(keysetOldSecret), sharedSecretsLabel))
	require.NoError(t, err)
	v, err := plain.Seal("x")
	require.NoError(t, err)
	got, err := box.Open(v)
	require.NoError(t, err)
	assert.Equal(t, "x", got)
}

func TestADamagedKeysetStopsEveryUse(t *testing.T) {
	p := secretFile(t, keysetOldSecret)
	require.NoError(t, os.WriteFile(fleetsecret.KeysPath(p), []byte("{nope"), 0o600))
	_, err := checkFleetSecret(p)
	require.ErrorIs(t, err, fleetsecret.ErrDamagedKeyset)
	_, err = fleetSecretBox(p)
	require.ErrorIs(t, err, fleetsecret.ErrDamagedKeyset)
	_, err = olderSecretBoxes(p)
	require.ErrorIs(t, err, fleetsecret.ErrDamagedKeyset)
	assert.NotContains(t, err.Error(), keysetOldSecret)
}

func TestShowNamesGenerationsWithoutTheSecretsAndExportIsAudited(t *testing.T) {
	p := twoGenerations(t)
	keys, _, err := fleetsecret.LoadKeyset(p)
	require.NoError(t, err)
	out := describeGenerations(keys)
	assert.Contains(t, out, "generation 1")
	assert.Contains(t, out, "generation 0")
	assert.Contains(t, out, keys.Current().ID())
	assert.NotContains(t, out, keysetNewSecret)
	assert.NotContains(t, out, keysetOldSecret)

	dir := t.TempDir()
	require.NoError(t, auditSecretExport(dir, keys.Current(), time.Date(2026, 12, 26, 20, 0, 0, 0, time.UTC)))
	raw, err := os.ReadFile(filepath.Join(dir, "fleet-secret-audit.log"))
	require.NoError(t, err)
	assert.True(t, bytes.Contains(raw, []byte("generation=1")))
	assert.NotContains(t, string(raw), keysetNewSecret)
	info, err := os.Stat(filepath.Join(dir, "fleet-secret-audit.log"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}

// A member's key is accepted from that member alone, over the real forward channel and its certificate checks.
func TestAMembersKeyAndAcknowledgementAreAcceptedOnlyFromThatMember(t *testing.T) {
	ms := newFleet(t, []string{"pi-a", "pi-b", "pi-c"}, 19300)
	for _, m := range ms {
		m.node.SetForwardGuard(replicated.GuardMemberRecords(nil))
	}
	require.Eventually(t, func() bool { return leaderOf(ms) != nil }, 20*time.Second, 50*time.Millisecond)
	var follower, other *fleetMember
	for _, m := range ms {
		switch {
		case m.node.IsLeader():
		case follower == nil:
			follower = m
		default:
			other = m
		}
	}
	require.NotNil(t, other)

	require.NoError(t, follower.set(replicated.MemberKeyPrefix+follower.id, "its-own-key"))
	require.NoError(t, follower.set(replicated.SecretAckPrefix+follower.id, "1"))
	for _, m := range ms {
		m := m
		require.Eventually(t, func() bool { return m.has(replicated.MemberKeyPrefix+follower.id, "its-own-key") }, 20*time.Second, 50*time.Millisecond)
	}

	require.Error(t, follower.set(replicated.MemberKeyPrefix+other.id, "a-key-for-someone-else"))
	require.Error(t, follower.set(replicated.SecretAckPrefix+other.id, "1"))
	require.Error(t, follower.set(replicated.SecretRotationKey, "{}"))
	require.Error(t, follower.set(replicated.SecretWrapPrefix+follower.id, "x"))
	assert.False(t, other.has(replicated.MemberKeyPrefix+other.id, "a-key-for-someone-else"))

	leader := leaderOf(ms)
	require.NoError(t, leader.set(replicated.SecretRotationKey, "{}"), "the leader writes the rotation record itself")
}

type settingWriter struct {
	db  *storage.Database
	err error
}

func (w settingWriter) Replicate(cmd replicated.Command) error {
	if w.err != nil {
		return w.err
	}
	return w.db.DB().Create(&models.Setting{Key: cmd.Key, Value: cmd.Value}).Error
}

func TestAMemberPublishesItsKeyOnceAndWaitsQuietlyForALeader(t *testing.T) {
	db := testDB(t)
	cfg := replConfig(t, "pi-a", 19400, true)
	s := &sharedSecrets{db: db, log: logger.Default()}
	require.NoError(t, s.useMemberKey(cfg))
	assert.NotEmpty(t, s.memberKey)
	info, err := os.Stat(filepath.Join(memberKeyDir(cfg), "holder.key"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	s.repl = settingWriter{db: db, err: replicated.ErrNotLeader{}}
	require.NoError(t, s.publishMemberKey(), "no leader yet is not an error: it is tried again at the next tick")
	var n int64
	db.DB().Model(&models.Setting{}).Where("key = ?", replicated.MemberKeyPrefix+"pi-a").Count(&n)
	assert.Zero(t, n)

	s.repl = settingWriter{db: db}
	require.NoError(t, s.publishMemberKey())
	require.NoError(t, s.publishMemberKey(), "a key already published is not written again (a second create would fail)")
	var row models.Setting
	require.NoError(t, db.DB().Where("key = ?", replicated.MemberKeyPrefix+"pi-a").First(&row).Error)
	assert.Equal(t, s.memberKey, row.Value)

	again := &sharedSecrets{db: db, log: logger.Default()}
	require.NoError(t, again.useMemberKey(cfg))
	assert.Equal(t, s.memberKey, again.memberKey, "a restart keeps the same key")
}

// A member that holds only an older generation than the fleet is told how to get the current one.
func TestAMemberOnAnOlderSecretIsToldToExportTheNewOne(t *testing.T) {
	p := secretFile(t, keysetOldSecret)
	box, err := fleetSecretBox(p)
	require.NoError(t, err)
	newBox, err := services.NewSecretBoxFromKey(fleetsecret.Derive([]byte(keysetNewSecret), sharedSecretsLabel))
	require.NoError(t, err)
	sealedValue, err := newBox.Seal(base64.StdEncoding.EncodeToString([]byte("signing-key")))
	require.NoError(t, err)

	s := &sharedSecrets{box: box, log: logger.Default(), secretFile: p}
	err = s.adopt("shared.jwt", filepath.Join(t.TempDir(), "jwt.secret"), sealedValue)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "fleet secret export")
	assert.Contains(t, err.Error(), p)
	assert.NotContains(t, err.Error(), keysetOldSecret)
	assert.NotContains(t, err.Error(), keysetNewSecret)
}
