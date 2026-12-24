package agentcmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTheAgentTokenFileIsPrivateEvenWhenAnOlderOneWasNot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.token")
	require.NoError(t, os.WriteFile(path, []byte("old\n"), 0o644))
	require.NoError(t, os.Chmod(path, 0o644))

	require.NoError(t, writeTokenFile(path, "new\n"))
	st, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), st.Mode().Perm())
	got, _ := os.ReadFile(path)
	assert.Equal(t, "new\n", string(got))
	entries, _ := os.ReadDir(filepath.Dir(path))
	assert.Len(t, entries, 1, "no temporary file is left")
}
