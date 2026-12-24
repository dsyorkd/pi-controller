package ca

import (
	"bytes"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestARootSealedToAHolderOpensOnlyWithThatHoldersKey(t *testing.T) {
	root, err := New(t.TempDir(), "test fleet")
	require.NoError(t, err)
	a, err := LoadOrCreateHolderKey(t.TempDir())
	require.NoError(t, err)
	b, err := LoadOrCreateHolderKey(t.TempDir())
	require.NoError(t, err)

	blob, err := root.ExportTo(a.Public(), "pi-a")
	require.NoError(t, err)
	opened, err := a.ImportFrom(blob, "pi-a", root.cert.Raw)
	require.NoError(t, err)
	assert.Equal(t, root.Fingerprint(), opened.Fingerprint())

	_, err = b.ImportFrom(blob, "pi-a", root.cert.Raw)
	assert.Error(t, err, "another node's key does not open it")

	// The fleet secret does not open it either.
	_, err = Import(blob, []byte("a-fleet-secret-of-some-length"))
	assert.Error(t, err)
}

func TestTwoSealsOfTheSameRootAreDifferent(t *testing.T) {
	root, err := New(t.TempDir(), "test fleet")
	require.NoError(t, err)
	k, err := LoadOrCreateHolderKey(t.TempDir())
	require.NoError(t, err)
	b1, err := root.ExportTo(k.Public(), "pi-k")
	require.NoError(t, err)
	b2, err := root.ExportTo(k.Public(), "pi-k")
	require.NoError(t, err)
	assert.NotEqual(t, b1, b2)
}

func TestATamperedSealIsRefused(t *testing.T) {
	root, err := New(t.TempDir(), "test fleet")
	require.NoError(t, err)
	k, err := LoadOrCreateHolderKey(t.TempDir())
	require.NoError(t, err)
	blob, err := root.ExportTo(k.Public(), "pi-k")
	require.NoError(t, err)
	blob[len(blob)-1] ^= 1
	_, err = k.ImportFrom(blob, "pi-k", root.cert.Raw)
	assert.Error(t, err)
	_, err = k.ImportFrom(blob[:10], "pi-k", root.cert.Raw)
	assert.Error(t, err)
}

func TestTheHolderKeyIsKeptAndPrivate(t *testing.T) {
	dir := t.TempDir()
	k1, err := LoadOrCreateHolderKey(dir)
	require.NoError(t, err)
	k2, err := LoadOrCreateHolderKey(dir)
	require.NoError(t, err)
	assert.Equal(t, k1.Public(), k2.Public(), "the same key every start")
	fi, err := os.Stat(filepath.Join(dir, holderKeyFile))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), fi.Mode().Perm())

	require.NoError(t, os.WriteFile(filepath.Join(dir, holderKeyFile), []byte("junk"), 0o600))
	_, err = LoadOrCreateHolderKey(dir)
	assert.Error(t, err, "a damaged key is not silently replaced")
}

func TestADamagedHolderKeyFileIsRefusedAndNamed(t *testing.T) {
	good := t.TempDir()
	_, err := LoadOrCreateHolderKey(good)
	require.NoError(t, err)
	whole, err := os.ReadFile(filepath.Join(good, holderKeyFile))
	require.NoError(t, err)
	wrongType := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: bytes.Repeat([]byte{1}, 32)})
	shortKey := pem.EncodeToMemory(&pem.Block{Type: holderKeyPEM, Bytes: []byte{1, 2, 3}})
	for name, content := range map[string][]byte{
		"truncated":  whole[:len(whole)/2],
		"garbage":    bytes.Repeat([]byte{0xff, 0x00}, 40),
		"empty":      {},
		"wrong type": wrongType,
		"short key":  shortKey,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, holderKeyFile)
			require.NoError(t, os.WriteFile(path, content, 0o600))
			_, err := LoadOrCreateHolderKey(dir)
			require.Error(t, err)
			assert.Contains(t, err.Error(), path, "the error says which file to look at")
			after, rerr := os.ReadFile(path)
			require.NoError(t, rerr)
			assert.Equal(t, content, after, "and the file is left as it was")
		})
	}
}

func TestASealedCopyOpensOnlyForItsRootAndItsNode(t *testing.T) {
	oldRoot, err := New(t.TempDir(), "old fleet")
	require.NoError(t, err)
	newRoot, err := New(t.TempDir(), "new fleet")
	require.NoError(t, err)
	k, err := LoadOrCreateHolderKey(t.TempDir())
	require.NoError(t, err)
	blob, err := oldRoot.ExportTo(k.Public(), "pi-a")
	require.NoError(t, err)

	_, err = k.ImportFrom(blob, "pi-a", newRoot.cert.Raw)
	assert.Error(t, err, "an old copy does not open once the fleet has another root")
	_, err = k.ImportFrom(blob, "pi-b", oldRoot.cert.Raw)
	assert.Error(t, err, "a copy made for one node does not open as another's")
	_, err = k.ImportFrom(blob, "pi-a", oldRoot.cert.Raw)
	assert.NoError(t, err)
}

func TestOnlyTheRootCanVouchForAStatement(t *testing.T) {
	root, err := New(t.TempDir(), "test fleet")
	require.NoError(t, err)
	other, err := New(t.TempDir(), "another fleet")
	require.NoError(t, err)
	sig, err := root.Attest([]byte("holder pi-a"))
	require.NoError(t, err)
	assert.NoError(t, VerifyAttestation(root.cert.Raw, []byte("holder pi-a"), sig))
	assert.Error(t, VerifyAttestation(root.cert.Raw, []byte("holder pi-b"), sig))
	assert.Error(t, VerifyAttestation(other.cert.Raw, []byte("holder pi-a"), sig))
	assert.Error(t, VerifyAttestation(root.cert.Raw, []byte("holder pi-a"), []byte("junk")))
}
