package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// countingApt is a node whose apt list answers are counted.
func countingApt(t *testing.T, withDpkg bool) (sysEnv, *int, string) {
	t.Helper()
	e := fakeEnv(t, []string{"apt"}, map[string]string{
		"apt list --upgradable": "Listing... Done\ncurl/stable-security 7.88.1-10+deb12u6 arm64 [upgradable from: 7.88.1-10+deb12u5]\n",
		"apt-cache policy":      "Package files:\n",
	})
	status := filepath.Join(e.fs.root, "var/lib/dpkg/status")
	if withDpkg {
		require.NoError(t, os.MkdirAll(filepath.Dir(status), 0o755))
		require.NoError(t, os.WriteFile(status, []byte("Package: a\n"), 0o644))
	}
	inner, n := e.run, 0
	e.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "apt" {
			n++
		}
		return inner(ctx, name, args...)
	}
	return e, &n, status
}

func TestUpgradableListIsKeptUntilDpkgOrAptChange(t *testing.T) {
	e, n, status := countingApt(t, true)
	for i := 0; i < 3; i++ {
		ups, err := collectUpdates(context.Background(), e, "apt")
		require.NoError(t, err)
		require.Len(t, ups, 1)
		assert.Equal(t, "curl", ups[0].Name)
	}
	assert.Equal(t, 1, *n, "three reads, one run of apt")

	// dpkg installed something: the database file was replaced.
	future := time.Now().Add(time.Hour)
	require.NoError(t, os.Chtimes(status, future, future))
	_, err := collectUpdates(context.Background(), e, "apt")
	require.NoError(t, err)
	assert.Equal(t, 2, *n)

	// apt update added a list file: the folder changed.
	lists := filepath.Join(e.fs.root, "var/lib/apt/lists")
	require.NoError(t, os.MkdirAll(lists, 0o755))
	_, err = collectUpdates(context.Background(), e, "apt")
	require.NoError(t, err)
	assert.Equal(t, 3, *n)
	_, err = collectUpdates(context.Background(), e, "apt")
	require.NoError(t, err)
	assert.Equal(t, 3, *n)
}

func TestUpgradableListIsNotKeptWithoutDpkgsDatabaseOrPastItsAge(t *testing.T) {
	e, n, _ := countingApt(t, false)
	for i := 0; i < 2; i++ {
		_, err := collectUpdates(context.Background(), e, "apt")
		require.NoError(t, err)
	}
	assert.Equal(t, 2, *n, "no database to stamp, so every read asks apt")

	e, n, _ = countingApt(t, true)
	now := time.Now()
	aptNow = func() time.Time { return now }
	t.Cleanup(func() { aptNow = time.Now })
	_, _ = collectUpdates(context.Background(), e, "apt")
	now = now.Add(aptStampMax + time.Second)
	_, _ = collectUpdates(context.Background(), e, "apt")
	assert.Equal(t, 2, *n, "an old answer is not trusted")
}

func TestAKeptAnswerCannotBeChangedByItsReader(t *testing.T) {
	e, _, _ := countingApt(t, true)
	first, err := collectUpdates(context.Background(), e, "apt")
	require.NoError(t, err)
	first[0].Name = "tampered"
	second, err := collectUpdates(context.Background(), e, "apt")
	require.NoError(t, err)
	assert.Equal(t, "curl", second[0].Name)
}

func TestAnAptErrorIsNotKept(t *testing.T) {
	e := fakeEnv(t, []string{"apt"}, map[string]string{})
	status := filepath.Join(e.fs.root, "var/lib/dpkg/status")
	require.NoError(t, os.MkdirAll(filepath.Dir(status), 0o755))
	require.NoError(t, os.WriteFile(status, []byte("x"), 0o644))
	_, err := collectUpdates(context.Background(), e, "apt")
	require.Error(t, err)
	_, ok := cachedAptUpdates(e)
	assert.False(t, ok)
}
