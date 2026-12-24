package controller

import (
	"bytes"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/services"
)

func TestHoldersShowsTheRiskOfASingleHolderAndTheFingerprintToConfirm(t *testing.T) {
	db := testDB(t)
	cfg := replConfig(t, "pi-b", 18900, false)
	cfg.Fleet.Replication.CAHolderKeys = true

	// pi-a holds the root; pi-b (this node) has published a key and is not a holder yet.
	adir := t.TempDir()
	a := services.NewCAService(db, adir)
	require.NoError(t, a.EnableHolderKeys("pi-a", filepath.Join(adir, "holder"), true))
	_, err := a.Init("test fleet")
	require.NoError(t, err)
	b := services.NewCAService(db, cfg.App.DataDir)
	b.SetJoiner(true)
	require.NoError(t, b.EnableHolderKeys("pi-b", filepath.Join(cfg.App.DataDir, "ca-holder"), true))
	fp, err := b.LocalHolderFingerprint()
	require.NoError(t, err)

	var out bytes.Buffer
	require.NoError(t, printHolders(&out, cfg, db))
	assert.Contains(t, out.String(), "[pi-a]")
	assert.Contains(t, out.String(), "pi-b (key fingerprint "+fp+")", "what to compare when adding it")
	assert.Contains(t, out.String(), "holder: false")
	assert.Contains(t, out.String(), "This node's holder key fingerprint: "+fp)
	assert.Contains(t, out.String(), "WARNING: "+services.WarnOneHolder)

	advice := holderAdvice(cfg, db)
	assert.Contains(t, advice, "does not hold the fleet's root key")
	assert.Contains(t, advice, "pi-a")
}

func TestHoldersSaysSoWhenHolderKeysAreNotInUse(t *testing.T) {
	var out bytes.Buffer
	require.NoError(t, printHolders(&out, replConfig(t, "pi-a", 18902, true), testDB(t)))
	assert.Contains(t, out.String(), "Holder keys are not in use")
	assert.Empty(t, holderAdvice(replConfig(t, "pi-a", 18904, true), testDB(t)))
}
