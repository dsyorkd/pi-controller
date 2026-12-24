package services

import (
	"encoding/json"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/ca"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

func enrolService(t *testing.T) *FleetEnrolService {
	t.Helper()
	dir := t.TempDir()
	db, err := storage.New(&storage.Config{Path: filepath.Join(dir, "pi.db"), MaxOpenConns: 1, MaxIdleConns: 1, ConnMaxLifetime: "5m", LogLevel: "error"}, logger.Default())
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	caSvc := NewCAService(db, dir)
	_, err = caSvc.Init("test fleet")
	require.NoError(t, err)
	svc, err := NewFleetEnrolService(db, caSvc)
	require.NoError(t, err)
	return svc
}

func TestATokenWorksForExactlyOneOfManyRacingRequests(t *testing.T) {
	svc := enrolService(t)
	tok, err := svc.CreateToken("pi-04", "10.0.0.4", time.Hour, "tester", false)
	require.NoError(t, err)

	const racers = 20
	var wg sync.WaitGroup
	results := make(chan error, racers)
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			key, err := ca.NewKey()
			if err != nil {
				results <- err
				return
			}
			csr, err := ca.NewCSR(key, "pi-04")
			if err != nil {
				results <- err
				return
			}
			id, mac, err := ca.TokenMAC(tok.Token, csr)
			if err != nil {
				results <- err
				return
			}
			_, _, err = svc.Redeem(id, csr, mac)
			results <- err
		}()
	}
	wg.Wait()
	close(results)
	wins := 0
	for err := range results {
		if err == nil {
			wins++
		} else {
			assert.ErrorIs(t, err, ErrUnauthorized)
		}
	}
	assert.Equal(t, 1, wins, "one token gets one certificate")
}

func TestATokenIsRefusedWhenExpiredOrForTheWrongProof(t *testing.T) {
	svc := enrolService(t)
	tok, err := svc.CreateToken("pi-04", "10.0.0.4", time.Hour, "tester", false)
	require.NoError(t, err)
	key, _ := ca.NewKey()
	csr, _ := ca.NewCSR(key, "pi-04")
	id, _, err := ca.TokenMAC(tok.Token, csr)
	require.NoError(t, err)
	_, _, err = svc.Redeem(id, csr, "00")
	assert.ErrorIs(t, err, ErrUnauthorized)
	_, _, err = svc.Redeem("nosuchtoken", csr, "00")
	assert.ErrorIs(t, err, ErrUnauthorized)
}

func TestExpiredTokensArePurgedWhenANewOneIsMade(t *testing.T) {
	svc := enrolService(t)
	raw, err := json.Marshal(enrolRecord{ID: "old", Address: "10.0.0.9", Secret: "s", Expires: time.Now().Add(-time.Hour)})
	require.NoError(t, err)
	sealed, err := svc.box.Seal(string(raw))
	require.NoError(t, err)
	require.NoError(t, putSetting(svc.db.DB(), nil, enrolPrefix+"stale", sealed))

	_, err = svc.CreateToken("pi-04", "10.0.0.4", time.Hour, "tester", false)
	require.NoError(t, err)
	var n int64
	require.NoError(t, svc.db.DB().Model(&models.Setting{}).Where("key = ?", enrolPrefix+"stale").Count(&n).Error)
	assert.Zero(t, n, "the expired token is gone")
	require.NoError(t, svc.db.DB().Model(&models.Setting{}).Where("key LIKE ?", enrolPrefix+"%").Count(&n).Error)
	assert.EqualValues(t, 1, n, "the new one is kept")
}
