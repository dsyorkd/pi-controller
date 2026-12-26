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

	"github.com/dsyorkd/pi-controller/internal/fleetsecret"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/sealed"
	"github.com/dsyorkd/pi-controller/internal/sealed/sealedtest"
	"github.com/dsyorkd/pi-controller/internal/services"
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
