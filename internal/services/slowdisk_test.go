package services

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/dsyorkd/pi-controller/internal/api/middleware"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

// TestLoginOnSlowDisk is run by hand under strace, which delays every fsync:
// PI_SLOW_DISK=1 strace -f --seccomp-bpf -e trace=fsync,fdatasync -e inject=fsync,fdatasync:delay_enter=2000000 go-test-binary
func TestLoginOnSlowDisk(t *testing.T) {
	if os.Getenv("PI_SLOW_DISK") == "" {
		t.Skip("set PI_SLOW_DISK=1 and run under a delayed fsync")
	}
	cfg := storage.DefaultConfig()
	cfg.Path = filepath.Join(t.TempDir(), "slow.db")
	log := logger.Default()
	db, err := storage.New(cfg, log)
	require.NoError(t, err)
	am, err := middleware.NewAuthManager(middleware.DefaultAuthConfig(), log)
	require.NoError(t, err)
	svc := NewAuthService(db, am, log)
	_, err = svc.EnsureAdmin("initial-admin-pw")
	require.NoError(t, err)

	// Two background writers that must be durable, like joins and approvals,
	// each writing every four seconds.
	stop := make(chan struct{})
	var wg sync.WaitGroup
	require.NoError(t, db.DB().Exec("CREATE TABLE IF NOT EXISTS bg (n INTEGER)").Error)
	for w := 0; w < 2; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				case <-time.After(4 * time.Second):
					start := time.Now()
					err := db.DB().Transaction(func(tx *gorm.DB) error { return tx.Exec("INSERT INTO bg VALUES (1)").Error })
					t.Logf("durable write: %v err=%v", time.Since(start).Round(time.Millisecond), err)
				}
			}
		}()
	}
	for i := 0; i < 6; i++ {
		time.Sleep(time.Second)
		start := time.Now()
		_, err := svc.Login("admin", "initial-admin-pw")
		t.Logf("login %d: %v err=%v", i, time.Since(start).Round(time.Millisecond), err)
	}
	close(stop)
	wg.Wait()
}
