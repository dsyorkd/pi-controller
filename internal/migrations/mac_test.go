package migrations

import (
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestCanonicalizeNodeMACsSkipsCollisions(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.Exec("CREATE TABLE nodes (id INTEGER PRIMARY KEY, mac_address TEXT, deleted_at DATETIME)").Error)
	for _, m := range []string{"AA-BB-CC-00-00-01", "aa:bb:cc:00:00:02", "AA:BB:CC:00:00:02", ""} {
		require.NoError(t, db.Exec("INSERT INTO nodes (mac_address) VALUES (?)", m).Error)
	}
	require.NoError(t, canonicalizeNodeMACs(db))
	var got []string
	require.NoError(t, db.Raw("SELECT mac_address FROM nodes ORDER BY id").Scan(&got).Error)
	assert.Equal(t, []string{"aa:bb:cc:00:00:01", "aa:bb:cc:00:00:02", "AA:BB:CC:00:00:02", ""}, got, "the colliding row is left alone")
}

func TestCanonicalizeNodeMACsDropsARemovedNodeHoldingTheNormalForm(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.Exec("CREATE TABLE nodes (id INTEGER PRIMARY KEY, mac_address TEXT, deleted_at DATETIME)").Error)
	require.NoError(t, db.Exec("INSERT INTO nodes (id, mac_address, deleted_at) VALUES (1, 'aa:bb:cc:00:00:09', '2026-01-01')").Error)
	require.NoError(t, db.Exec("INSERT INTO nodes (id, mac_address) VALUES (2, 'AA:BB:CC:00:00:09')").Error)
	require.NoError(t, canonicalizeNodeMACs(db))

	var live string
	require.NoError(t, db.Raw("SELECT mac_address FROM nodes WHERE id = 2").Scan(&live).Error)
	assert.Equal(t, "aa:bb:cc:00:00:09", live, "the active row is renamed")
	var n int64
	require.NoError(t, db.Raw("SELECT count(*) FROM nodes WHERE id = 1").Scan(&n).Error)
	assert.Zero(t, n, "the removed row is gone")
}
