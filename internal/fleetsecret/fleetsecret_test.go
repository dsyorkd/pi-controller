package fleetsecret

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func write(t *testing.T, content string, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "secret")
	require.NoError(t, os.WriteFile(p, []byte(content), mode))
	return p
}

func TestATrailingNewlineDoesNotChangeTheSecret(t *testing.T) {
	a, _, err := Load(write(t, "0123456789abcdef0123\n", 0o600))
	require.NoError(t, err)
	b, _, err := Load(write(t, "0123456789abcdef0123", 0o600))
	require.NoError(t, err)
	assert.Equal(t, a, b)
	assert.Equal(t, GossipKey(a), GossipKey(b))
	assert.Equal(t, Derive(a, "x"), Derive(b, "x"))
}

func TestWeakSecretsAreWarnedAboutAndRefusedWhenStrict(t *testing.T) {
	short := write(t, "short\n", 0o600)
	_, w, err := Load(short)
	require.NoError(t, err)
	assert.NotEmpty(t, w)
	_, err = LoadStrict(short)
	assert.Error(t, err)

	open := write(t, "0123456789abcdef0123", 0o644)
	_, w, err = Load(open)
	require.NoError(t, err)
	assert.NotEmpty(t, w)
	_, err = LoadStrict(open)
	assert.Error(t, err)

	_, _, err = Load(write(t, "  \n", 0o600))
	assert.Error(t, err)
	_, _, err = Load(filepath.Join(t.TempDir(), "missing"))
	assert.Error(t, err)

	_, err = LoadStrict(write(t, "0123456789abcdef0123", 0o600))
	assert.NoError(t, err)
}

func TestDerivedKeysDifferByPurpose(t *testing.T) {
	s := []byte("0123456789abcdef0123")
	assert.Len(t, Derive(s, "a"), 32)
	assert.NotEqual(t, Derive(s, "a"), Derive(s, "b"))
	assert.NotEqual(t, Derive(s, "a"), GossipKey(s))
}

func TestGenerateMakesAPrivateStrongFileAndWontOverwrite(t *testing.T) {
	p := filepath.Join(t.TempDir(), "fleet.secret")
	require.NoError(t, Generate(p))
	st, err := os.Stat(p)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), st.Mode().Perm())
	_, err = LoadStrict(p)
	require.NoError(t, err)
	assert.Error(t, Generate(p))
}
