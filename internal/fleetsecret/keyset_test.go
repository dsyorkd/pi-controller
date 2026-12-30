package fleetsecret

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Built at run time: a secret written out as a literal looks like a leaked key to the secret scan.
var (
	testSecretA = strings.Repeat("first-secret-", 3)
	testSecretB = strings.Repeat("second-secret-", 3)
)

func writeSecret(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "fleet.secret")
	require.NoError(t, os.WriteFile(p, []byte(content+"\n"), 0o600))
	return p
}

func TestWithoutAKeysetFileTheSecretFileIsTheOnlyGeneration(t *testing.T) {
	p := writeSecret(t, testSecretA)
	ks, _, err := LoadKeyset(p)
	require.NoError(t, err)
	assert.False(t, ks.FromFile)
	assert.Equal(t, 0, ks.Current().N)
	assert.Equal(t, []byte(testSecretA), ks.Current().Secret)
	assert.Empty(t, ks.Older())
	assert.Equal(t, [][]byte{Derive([]byte(testSecretA), "x")}, ks.DeriveAll("x"))
}

func TestAKeysetFileWinsAndPutsTheCurrentGenerationFirst(t *testing.T) {
	p := writeSecret(t, testSecretA)
	ks := &Keyset{Gens: []Generation{{N: 1, Secret: []byte(testSecretB)}, {N: 0, Secret: []byte(testSecretA)}}}
	require.NoError(t, ks.Save(p))
	info, err := os.Stat(KeysPath(p))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	got, _, err := LoadKeyset(p)
	require.NoError(t, err)
	assert.True(t, got.FromFile)
	assert.Equal(t, 1, got.Current().N)
	assert.Equal(t, [][]byte{[]byte(testSecretB), []byte(testSecretA)}, got.Secrets())
	assert.Equal(t, [][]byte{[]byte(testSecretA)}, got.Older())
	assert.NotEqual(t, got.Gens[0].ID(), got.Gens[1].ID())
}

func TestADamagedKeysetFileNeverFallsBackToTheSecretFile(t *testing.T) {
	for name, content := range map[string]string{
		"not json":           "{nope",
		"current is missing": `{"current":3,"keys":[{"n":0,"secret":"6162636465666768696a6b6c6d6e6f70"}]}`,
		"empty secret":       `{"current":0,"keys":[{"n":0,"secret":""}]}`,
		"not hex":            `{"current":0,"keys":[{"n":0,"secret":"zz"}]}`,
		"repeated number":    `{"current":0,"keys":[{"n":0,"secret":"6162"},{"n":0,"secret":"6364"}]}`,
		"empty file":         "",
	} {
		t.Run(name, func(t *testing.T) {
			p := writeSecret(t, testSecretA)
			require.NoError(t, os.WriteFile(KeysPath(p), []byte(content), 0o600))
			_, _, err := LoadKeyset(p)
			require.Error(t, err)
			assert.True(t, errors.Is(err, ErrDamagedKeyset), err.Error())
			assert.NotContains(t, err.Error(), testSecretA)
			assert.NotContains(t, err.Error(), "6162636465666768")
		})
	}
}

func TestAStaleTemporaryFileIsRemovedAndNeverRead(t *testing.T) {
	p := writeSecret(t, testSecretA)
	ks := &Keyset{Gens: []Generation{{N: 0, Secret: []byte(testSecretA)}}}
	require.NoError(t, ks.Save(p))
	require.NoError(t, os.WriteFile(KeysPath(p)+".tmp", []byte("{half"), 0o600))
	got, _, err := LoadKeyset(p)
	require.NoError(t, err)
	assert.Equal(t, []byte(testSecretA), got.Current().Secret)
	_, err = os.Stat(KeysPath(p) + ".tmp")
	assert.True(t, os.IsNotExist(err))
}

func TestATemporaryFileLeftByACrashedSaveIsRemoved(t *testing.T) {
	p := writeSecret(t, testSecretA)
	ks := &Keyset{Gens: []Generation{{N: 0, Secret: []byte(testSecretA)}}}
	require.NoError(t, ks.Save(p))
	left := filepath.Join(filepath.Dir(KeysPath(p)), "."+filepath.Base(KeysPath(p))+".tmp-987654")
	require.NoError(t, os.WriteFile(left, []byte("{half"), 0o600))
	_, _, err := LoadKeyset(p)
	require.NoError(t, err)
	_, err = os.Stat(left)
	assert.True(t, os.IsNotExist(err))
}

func TestASaveReplacesTheFileInOneStep(t *testing.T) {
	p := writeSecret(t, testSecretA)
	first := &Keyset{Gens: []Generation{{N: 0, Secret: []byte(testSecretA)}}}
	require.NoError(t, first.Save(p))
	second := &Keyset{Gens: []Generation{{N: 1, Secret: []byte(testSecretB)}, {N: 0, Secret: []byte(testSecretA)}}}
	require.NoError(t, second.Save(p))
	got, _, err := LoadKeyset(p)
	require.NoError(t, err)
	assert.Equal(t, 1, got.Current().N)
	entries, err := os.ReadDir(filepath.Dir(p))
	require.NoError(t, err)
	assert.Len(t, entries, 2, "the secret file and the keyset file, no temporary file left behind")
}

func TestAWeakCurrentSecretIsAWarningAndStrictRefusesIt(t *testing.T) {
	p := writeSecret(t, testSecretA)
	ks := &Keyset{Gens: []Generation{{N: 1, Secret: []byte("short")}, {N: 0, Secret: []byte(testSecretA)}}}
	require.NoError(t, ks.Save(p))
	_, warnings, err := LoadKeyset(p)
	require.NoError(t, err)
	assert.NotEmpty(t, warnings)
	_, err = LoadKeysetStrict(p)
	assert.Error(t, err)
}

func TestAKeysetFileOthersCanReadIsAWarningAndStrictRefusesIt(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file modes are not checked on Windows")
	}
	p := writeSecret(t, testSecretA)
	ks := &Keyset{Gens: []Generation{{N: 0, Secret: []byte(testSecretA)}}}
	require.NoError(t, ks.Save(p))
	_, warnings, err := LoadKeyset(p)
	require.NoError(t, err)
	assert.Empty(t, warnings, "a file made by Save is 0600")

	require.NoError(t, os.Chmod(KeysPath(p), 0o644))
	_, warnings, err = LoadKeyset(p)
	require.NoError(t, err)
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0], "can be read by other users")
	assert.NotContains(t, warnings[0], testSecretA)
	_, err = LoadKeysetStrict(p)
	assert.Error(t, err, "shared fleet data refuses a keyset file others can read, as it does the secret file")
}

func TestGenerationsCanBeAddedMadeCurrentAndDroppedWithoutChangingTheOriginal(t *testing.T) {
	base := &Keyset{Gens: []Generation{{N: 0, Secret: []byte(testSecretA)}}}
	added := base.WithGeneration(1, []byte(testSecretB))
	assert.Len(t, base.Gens, 1, "the original is not changed")
	assert.Equal(t, 0, added.Current().N, "a new generation only opens data until it is made current")
	assert.True(t, added.Has(1))
	assert.Len(t, added.WithGeneration(1, []byte("other")).Gens, 2, "adding one that is held changes nothing")

	cur, err := added.MakeCurrent(1)
	require.NoError(t, err)
	assert.Equal(t, 1, cur.Current().N)
	assert.Equal(t, 0, cur.Gens[1].N)
	_, err = added.MakeCurrent(7)
	assert.Error(t, err)

	dropped := cur.Drop(func(n int) bool { return n < 1 })
	require.Len(t, dropped.Gens, 1)
	assert.Equal(t, 1, dropped.Current().N)
	keep := cur.Drop(func(n int) bool { return n == 1 })
	assert.Equal(t, 1, keep.Current().N, "the current generation is never dropped")
	assert.Len(t, keep.Gens, 2)
}
