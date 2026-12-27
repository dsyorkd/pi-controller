package storage

import (
	"fmt"
	"path/filepath"
	"sync"
	"testing"

	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/stretchr/testify/require"
)

// runReadThenWrite races transactions that read a row and then write, the shape
// of join, token use and cluster create. It returns how many failed.
func runReadThenWrite(t *testing.T, dial gorm.Dialector) int {
	db, err := gorm.Open(dial, &gorm.Config{Logger: logger.Discard})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	defer sqlDB.Close()
	sqlDB.SetMaxOpenConns(25)
	require.NoError(t, db.Exec("CREATE TABLE t (id INTEGER PRIMARY KEY, n INTEGER)").Error)
	require.NoError(t, db.Exec("INSERT INTO t (id, n) VALUES (1, 0)").Error)

	var mu sync.Mutex
	failed := 0
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				err := db.Transaction(func(tx *gorm.DB) error {
					var n int
					if err := tx.Raw("SELECT n FROM t WHERE id = 1").Scan(&n).Error; err != nil {
						return fmt.Errorf("select: %w", err)
					}
					if err := tx.Exec("UPDATE t SET n = ? WHERE id = 1", n+1).Error; err != nil {
						return fmt.Errorf("update: %w", err)
					}
					return nil
				})
				if err != nil {
					mu.Lock()
					failed++
					mu.Unlock()
				}
			}
		}()
	}
	wg.Wait()
	return failed
}

func TestReadThenWriteTransactionsDoNotFailBusy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "busy.db")
	require.Zero(t, runReadThenWrite(t, SQLite(path)), "read-then-write transactions failed with a busy error")
}

func TestImmediateTransactionCommitRollbackAndSavepoint(t *testing.T) {
	db, err := gorm.Open(SQLite(filepath.Join(t.TempDir(), "tx.db")), &gorm.Config{Logger: logger.Discard})
	require.NoError(t, err)
	require.NoError(t, db.Exec("CREATE TABLE t (n INTEGER)").Error)

	require.NoError(t, db.Transaction(func(tx *gorm.DB) error { return tx.Exec("INSERT INTO t VALUES (1)").Error }))
	_ = db.Transaction(func(tx *gorm.DB) error {
		require.NoError(t, tx.Exec("INSERT INTO t VALUES (2)").Error)
		return fmt.Errorf("undo")
	})
	// A failed inner transaction undoes only itself.
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		require.NoError(t, tx.Exec("INSERT INTO t VALUES (3)").Error)
		_ = tx.Transaction(func(in *gorm.DB) error {
			require.NoError(t, in.Exec("INSERT INTO t VALUES (4)").Error)
			return fmt.Errorf("undo inner")
		})
		return nil
	}))
	var got []int
	require.NoError(t, db.Raw("SELECT n FROM t ORDER BY n").Scan(&got).Error)
	require.Equal(t, []int{1, 3}, got)

	sqlDB, err := db.DB()
	require.NoError(t, err)
	require.Zero(t, sqlDB.Stats().InUse, "a finished transaction must give its connection back")
}
