package storage

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

const synchronousFull, synchronousNormal = 2, 1

func openDurabilityDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(SQLite(filepath.Join(t.TempDir(), "d.db")), &gorm.Config{Logger: logger.Discard})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(8)
	require.NoError(t, db.Exec("CREATE TABLE t (n INTEGER)").Error)
	return db
}

// everyConnection returns the synchronous setting of eight connections held open
// at once, so the pool has to make new ones rather than reuse one.
func everyConnection(t *testing.T, db *gorm.DB) []int {
	t.Helper()
	sqlDB, err := db.DB()
	require.NoError(t, err)
	ctx := context.Background()
	var conns []*sql.Conn
	var got []int
	for i := 0; i < 8; i++ {
		c, err := sqlDB.Conn(ctx)
		require.NoError(t, err)
		conns = append(conns, c)
		var v int
		require.NoError(t, c.QueryRowContext(ctx, "PRAGMA synchronous").Scan(&v))
		got = append(got, v)
	}
	for _, c := range conns {
		require.NoError(t, c.Close())
	}
	return got
}

func TestEveryPooledConnectionSyncsOnCommit(t *testing.T) {
	db := openDurabilityDB(t)
	for _, v := range everyConnection(t, db) {
		require.Equal(t, synchronousFull, v)
	}
}

func TestRelaxedWriteSkipsTheSyncAndGivesTheConnectionBack(t *testing.T) {
	db := openDurabilityDB(t)

	var inside int
	require.NoError(t, Relaxed(db).Transaction(func(tx *gorm.DB) error {
		return tx.Raw("PRAGMA synchronous").Scan(&inside).Error
	}))
	require.Equal(t, synchronousNormal, inside)

	// A relaxed statement outside a transaction, and a failed relaxed transaction.
	require.NoError(t, Relaxed(db).Exec("INSERT INTO t VALUES (1)").Error)
	_ = Relaxed(db).Transaction(func(tx *gorm.DB) error {
		require.NoError(t, tx.Exec("INSERT INTO t VALUES (2)").Error)
		return context.Canceled
	})

	for _, v := range everyConnection(t, db) {
		require.Equal(t, synchronousFull, v, "a connection used for a relaxed write must be switched back")
	}
	var plain int
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		return tx.Raw("PRAGMA synchronous").Scan(&plain).Error
	}))
	require.Equal(t, synchronousFull, plain)
}
