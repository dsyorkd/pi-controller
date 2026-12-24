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
