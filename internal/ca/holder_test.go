package ca

import (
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

	blob, err := root.ExportTo(a.Public())
	require.NoError(t, err)
	opened, err := a.ImportFrom(blob)
	require.NoError(t, err)
	assert.Equal(t, root.Fingerprint(), opened.Fingerprint())

	_, err = b.ImportFrom(blob)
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
	b1, err := root.ExportTo(k.Public())
	require.NoError(t, err)
	b2, err := root.ExportTo(k.Public())
	require.NoError(t, err)
	assert.NotEqual(t, b1, b2)
}

func TestATamperedSealIsRefused(t *testing.T) {
	root, err := New(t.TempDir(), "test fleet")
	require.NoError(t, err)
	k, err := LoadOrCreateHolderKey(t.TempDir())
	require.NoError(t, err)
	blob, err := root.ExportTo(k.Public())
	require.NoError(t, err)
	blob[len(blob)-1] ^= 1
	_, err = k.ImportFrom(blob)
	assert.Error(t, err)
	_, err = k.ImportFrom(blob[:10])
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
