package fsutil

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWriteFileAtomicReplacesAndNarrowsMode(t *testing.T) {
	p := filepath.Join(t.TempDir(), "secret")
	require.NoError(t, os.WriteFile(p, []byte("old"), 0o644))
	require.NoError(t, WriteFileAtomic(p, []byte("new"), 0o600))
	b, err := os.ReadFile(p)
	require.NoError(t, err)
	require.Equal(t, "new", string(b))
	st, err := os.Stat(p)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), st.Mode().Perm())
}

func TestWriteFileAtomicLeavesNoTempFileAndKeepsOldOnFailure(t *testing.T) {
	d := t.TempDir()
	p := filepath.Join(d, "f")
	require.NoError(t, WriteFileAtomic(p, []byte("a"), 0o600))
	ents, err := os.ReadDir(d)
	require.NoError(t, err)
	require.Len(t, ents, 1)
	// A path whose folder is missing fails and creates nothing.
	require.Error(t, WriteFileAtomic(filepath.Join(d, "nope", "f"), []byte("b"), 0o600))
	b, _ := os.ReadFile(p)
	require.Equal(t, "a", string(b))
}

func TestCopyFileAtomic(t *testing.T) {
	d := t.TempDir()
	src, dst := filepath.Join(d, "src"), filepath.Join(d, "dst")
	require.NoError(t, os.WriteFile(src, []byte("payload"), 0o644))
	require.NoError(t, CopyFileAtomic(src, dst, 0o755))
	b, err := os.ReadFile(dst)
	require.NoError(t, err)
	require.Equal(t, "payload", string(b))
	st, _ := os.Stat(dst)
	require.Equal(t, os.FileMode(0o755), st.Mode().Perm())
	require.Error(t, CopyFileAtomic(filepath.Join(d, "missing"), dst, 0o600))
}
