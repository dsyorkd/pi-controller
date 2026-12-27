package services

import (
	"crypto/rand"
	"encoding/base64"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sealV2 makes a v2 value the way the later writer will: nonce and data under the named key, bound to its place.
func sealV2(t *testing.T, key []byte, plain, aad string) string {
	t.Helper()
	aead, err := newAEAD(key)
	require.NoError(t, err)
	nonce := make([]byte, aead.NonceSize())
	_, err = rand.Read(nonce)
	require.NoError(t, err)
	return boundPrefixV2 + KeyID(key) + ":" + base64.StdEncoding.EncodeToString(aead.Seal(nonce, nonce, []byte(plain), []byte(aad)))
}

func newKey(t *testing.T) []byte {
	t.Helper()
	k := make([]byte, 32)
	_, err := rand.Read(k)
	require.NoError(t, err)
	return k
}

func TestAV2ValueOpensWithTheKeyItNamesAndOnlyInItsPlace(t *testing.T) {
	cur, other := newKey(t), newKey(t)
	box, err := NewSecretBoxFromKey(cur)
	require.NoError(t, err)

	got, err := box.OpenBound(sealV2(t, cur, "agent-token", "pi/nodes/agent_token/7"), "pi/nodes/agent_token/7")
	require.NoError(t, err)
	assert.Equal(t, "agent-token", got)

	_, err = box.OpenBound(sealV2(t, cur, "agent-token", "pi/nodes/agent_token/7"), "pi/nodes/agent_token/8")
	assert.Error(t, err, "copied into another row it does not open")

	v := sealV2(t, other, "x", "place")
	_, err = box.OpenBound(v, "place")
	assert.ErrorContains(t, err, "names a key this controller does not have", "a key the box was never given")
	require.NoError(t, box.AddOpenKey(other))
	got, err = box.OpenBound(v, "place")
	require.NoError(t, err)
	assert.Equal(t, "x", got, "an extra key opens what it sealed")

	for _, bad := range []string{boundPrefixV2, boundPrefixV2 + KeyID(cur), boundPrefixV2 + KeyID(cur) + ":%%%", boundPrefixV2 + KeyID(cur) + ":AAAA"} {
		_, err = box.OpenBound(bad, "place")
		assert.Error(t, err, bad)
	}
	assert.Error(t, box.AddOpenKey([]byte("short")))
}

func TestTheBoxStillSealsInTheOldFormat(t *testing.T) {
	box, err := NewSecretBox("")
	require.NoError(t, err)
	v, err := box.SealBound("s", "place")
	require.NoError(t, err)
	assert.Contains(t, v, boundPrefix, "nothing is written in v2 yet")
	assert.NotContains(t, v, boundPrefixV2)
}

func TestTheKeyIDFollowsTheKeyFileWhenItIsReplaced(t *testing.T) {
	path := t.TempDir() + "/secrets.key"
	box, err := NewSecretBox(path)
	require.NoError(t, err)
	k2 := newKey(t)
	require.NoError(t, writeKeyFile(path, k2))
	got, err := box.OpenBound(sealV2(t, k2, "late", "p"), "p")
	require.NoError(t, err)
	assert.Equal(t, "late", got, "a v2 value of the new key opens after the file was replaced")
}

// writeKeyFile replaces the key file and moves its modification time on, as another part of the process would.
func writeKeyFile(path string, key []byte) error {
	if err := os.WriteFile(path, key, 0o600); err != nil {
		return err
	}
	later := time.Now().Add(time.Minute)
	return os.Chtimes(path, later, later)
}
