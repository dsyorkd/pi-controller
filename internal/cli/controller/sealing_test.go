package controller

import (
	"errors"
	"gorm.io/gorm"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/config"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/sealed"
	"github.com/dsyorkd/pi-controller/internal/sealed/sealedtest"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

// sealFixture is a database on disk with a node, a cluster and a join request that hold their secrets in plain text,
// as an install from before sealing does. Sealing starts off.
func sealFixture(t *testing.T) (*config.Config, *storage.Database) {
	t.Helper()
	sealedtest.Set(t, nil, nil) // sealing starts off, and no earlier test's fleet key is left behind
	dir := t.TempDir()
	cfg := &config.Config{}
	cfg.App.DataDir = filepath.Join(dir, "data")
	cfg.Database = storage.Config{Path: filepath.Join(dir, "pi.db"), MaxOpenConns: 1, MaxIdleConns: 1, ConnMaxLifetime: "5m", LogLevel: "error"}
	require.NoError(t, os.MkdirAll(cfg.App.DataDir, 0o700))
	db, err := storage.New(&cfg.Database, logger.Default())
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	require.NoError(t, db.DB().Create(&models.Node{Name: "a", IPAddress: "10.0.0.1", MACAddress: "02:00:00:00:00:0a", AgentToken: "token-a"}).Error)
	require.NoError(t, db.DB().Create(&models.Cluster{Name: "c", NodeToken: "join-c", KubeConfig: "a3ViZQ=="}).Error)
	require.NoError(t, db.DB().Create(&models.JoinRequest{PollHash: "ph", Name: "n", MACAddress: "02:00:00:00:00:0b", ExpiresAt: time.Now().Add(time.Hour), AgentToken: "held"}).Error)
	return cfg, db
}

func rawValue(t *testing.T, db *storage.Database, table, column string) string {
	t.Helper()
	var v string
	require.NoError(t, db.DB().Raw("SELECT "+column+" FROM "+table+" LIMIT 1").Scan(&v).Error)
	return v
}

func TestFirstStartSealsWhatWasStoredInPlainTextAfterTakingACopy(t *testing.T) {
	cfg, db := sealFixture(t)
	now := time.Now()
	require.NoError(t, startSealing(cfg, db, logger.Default(), now))

	for _, c := range sealedColumns {
		assert.True(t, sealed.IsSealed(rawValue(t, db, c.table, c.column)), "%s.%s", c.table, c.column)
	}
	var n models.Node
	require.NoError(t, db.DB().First(&n).Error)
	assert.Equal(t, "token-a", n.AgentToken, "the controller still reads the plain value")
	assert.True(t, sealed.Active())

	// The copy taken first holds the old values, is private, and the key file is never copied into the folder.
	copies, _ := filepath.Glob(filepath.Join(cfg.App.DataDir, "backups", "pre-seal-*.db"))
	require.Len(t, copies, 1)
	info, err := os.Stat(copies[0])
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	entries, err := os.ReadDir(filepath.Join(cfg.App.DataDir, "backups"))
	require.NoError(t, err)
	for _, e := range entries {
		assert.Equal(t, ".db", filepath.Ext(e.Name()), "only database copies are kept here, never the key")
	}
	keyInfo, err := os.Stat(filepath.Join(filepath.Dir(cfg.Database.Path), "secrets.key"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), keyInfo.Mode().Perm())

	// A second start changes nothing and takes no second copy.
	require.NoError(t, startSealing(cfg, db, logger.Default(), now.Add(time.Minute)))
	again, _ := filepath.Glob(filepath.Join(cfg.App.DataDir, "backups", "pre-seal-*.db"))
	assert.Len(t, again, 1)
}

func TestAMissingKeyWithSealedValuesStopsTheStartAndMakesNoKey(t *testing.T) {
	cfg, db := sealFixture(t)
	require.NoError(t, startSealing(cfg, db, logger.Default(), time.Now()))
	keyPath := filepath.Join(filepath.Dir(cfg.Database.Path), "secrets.key")
	require.NoError(t, os.Remove(keyPath))
	sealed.Use(nil)

	err := startSealing(cfg, db, logger.Default(), time.Now())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "is missing")
	assert.Contains(t, err.Error(), "pi secrets reset")
	_, statErr := os.Stat(keyPath)
	assert.True(t, os.IsNotExist(statErr), "no key is made silently")

	// The marker alone is enough, even when every sealed value is gone.
	require.NoError(t, db.DB().Exec("UPDATE nodes SET agent_token = ''; UPDATE clusters SET node_token = '', kube_config = ''; UPDATE join_requests SET agent_token = ''").Error)
	require.Error(t, startSealing(cfg, db, logger.Default(), time.Now()))
}

func TestNoSealingPassRunsWhenTheCopyCannotBeMade(t *testing.T) {
	cfg, db := sealFixture(t)
	require.NoError(t, os.WriteFile(filepath.Join(cfg.App.DataDir, "backups"), []byte("a file where the folder should be"), 0o600))
	require.NoError(t, startSealing(cfg, db, logger.Default(), time.Now()))
	assert.Equal(t, "token-a", rawValue(t, db, "nodes", "agent_token"), "nothing was sealed without the copy")
}

func TestUnsealPutsPlainTextBackAndResetBlanksWithoutDeletingRows(t *testing.T) {
	cfg, db := sealFixture(t)
	keyPath := sealingKeyPath(cfg)
	require.NoError(t, startSealing(cfg, db, logger.Default(), time.Now()))

	n, err := unsealStored(db.DB(), keyPath)
	require.NoError(t, err)
	assert.Equal(t, 4, n)
	assert.Equal(t, "token-a", rawValue(t, db, "nodes", "agent_token"))
	assert.Equal(t, "join-c", rawValue(t, db, "clusters", "node_token"))
	marked, err := sealingMarked(db.DB())
	require.NoError(t, err)
	assert.False(t, marked)

	// Seal again, then lose the key for good.
	require.NoError(t, startSealing(cfg, db, logger.Default(), time.Now()))
	blanked, err := resetSealed(db.DB(), keyPath, time.Now())
	require.NoError(t, err)
	assert.Equal(t, 4, blanked)
	for _, c := range sealedColumns {
		assert.Empty(t, rawValue(t, db, c.table, c.column), "%s.%s", c.table, c.column)
	}
	var rows int64
	require.NoError(t, db.DB().Model(&models.Node{}).Count(&rows).Error)
	assert.Equal(t, int64(1), rows, "no row is deleted")
	_, statErr := os.Stat(keyPath)
	assert.True(t, os.IsNotExist(statErr), "the old key was moved aside")
	moved, _ := filepath.Glob(keyPath + ".lost-*")
	assert.Len(t, moved, 1)
	// The controller then starts with a new key and seals new values.
	sealed.Use(nil)
	require.NoError(t, startSealing(cfg, db, logger.Default(), time.Now()))
	assert.True(t, sealed.Active())
}

// replicationOn makes cfg a replicating member with a good fleet secret.
func replicationOn(t *testing.T, cfg *config.Config, bootstrap bool) {
	t.Helper()
	cfg.Fleet.SecretFile = secretFile(t, "0123456789abcdef0123456789abcdef")
	cfg.Fleet.Replication.Enabled = true
	cfg.Fleet.Replication.Bootstrap = bootstrap
}

func TestAControllerWithSealedValuesCanTurnSharedFleetDataOnWithoutUnsealing(t *testing.T) {
	cfg, db := sealFixture(t)
	require.NoError(t, startSealing(cfg, db, logger.Default(), time.Now()))
	replicationOn(t, cfg, true)
	sealed.Use(nil)
	require.NoError(t, startSealing(cfg, db, logger.Default(), time.Now()), "its own sealed rows stay sealed with its own key")
	assert.True(t, sealed.Active())
	assert.True(t, sealed.FleetActive(), "and the records it shares are sealed for the fleet")
	var n models.Node
	require.NoError(t, db.DB().First(&n).Error)
	assert.Equal(t, "token-a", n.AgentToken)
}

func TestSharedFleetDataRefusesAWeakSecretOnEveryMember(t *testing.T) {
	cfg, db := sealFixture(t)
	replicationOn(t, cfg, true)
	cfg.Fleet.SecretFile = secretFile(t, "short")
	require.ErrorContains(t, startSealing(cfg, db, logger.Default(), time.Now()), "pi fleet secret")
	cfg.Fleet.Replication.Bootstrap = false
	require.ErrorContains(t, startSealing(cfg, db, logger.Default(), time.Now()), "pi fleet secret")
}

func TestAJoinerSealsOnlyAfterItHasTheFleetsKeyAndThenConvertsWhatArrived(t *testing.T) {
	cfg, db := sealFixture(t)
	require.NoError(t, db.DB().Exec("DELETE FROM nodes; DELETE FROM clusters; DELETE FROM join_requests").Error)
	replicationOn(t, cfg, false)

	// A fresh joiner makes no key of its own and seals nothing locally.
	require.NoError(t, startSealing(cfg, db, logger.Default(), time.Now()))
	assert.False(t, sealed.Active())
	_, statErr := os.Stat(sealingKeyPath(cfg))
	assert.True(t, os.IsNotExist(statErr), "a key made now would be replaced a moment later")

	// A record applied meanwhile is kept as the fleet's envelope, and reads as plain text through the fleet key.
	mac := "02:00:00:00:00:77"
	require.NoError(t, db.DB().Create(&models.Node{Name: "n", IPAddress: "10.0.0.7", MACAddress: mac, AgentToken: "token-from-fleet"}).Error)
	assert.True(t, sealed.IsEnvelope(rawValue(t, db, "nodes", "agent_token")), "no plain text without a local key")
	var n models.Node
	require.NoError(t, db.DB().First(&n).Error)
	assert.Equal(t, "token-from-fleet", n.AgentToken)

	// The key arrives (the shared-secret sync writes the file), and the envelope is sealed with it.
	require.NoError(t, os.WriteFile(sealingKeyPath(cfg), []byte(strings.Repeat("a", 32)), 0o600))
	require.NoError(t, sealAfterAdoption(db.DB(), sealingKeyPath(cfg), logger.Default(), time.Now()))
	assert.True(t, sealed.Active())
	assert.True(t, sealed.IsLocal(rawValue(t, db, "nodes", "agent_token")))
	require.NoError(t, db.DB().First(&n).Error)
	assert.Equal(t, "token-from-fleet", n.AgentToken)

	// A restart takes the normal path: marker, key and check agree.
	sealed.Use(nil)
	require.NoError(t, startSealing(cfg, db, logger.Default(), time.Now()))
	assert.True(t, sealed.Active())
}

func TestUnsealAlsoOpensValuesSealedForTheFleet(t *testing.T) {
	cfg, db := sealFixture(t)
	replicationOn(t, cfg, true)
	require.NoError(t, startSealing(cfg, db, logger.Default(), time.Now()))
	env, err := sealed.SealRecord(sealed.KindCluster, "node_token", "c", "join-c")
	require.NoError(t, err)
	require.NoError(t, db.DB().Exec("UPDATE clusters SET node_token = ?", env).Error)

	n, err := unsealStored(db.DB(), sealingKeyPath(cfg))
	require.NoError(t, err)
	assert.Equal(t, 4, n)
	assert.Equal(t, "join-c", rawValue(t, db, "clusters", "node_token"))
	assert.Equal(t, "token-a", rawValue(t, db, "nodes", "agent_token"))
}

func TestOldCopiesExpireAndCanBeDeleted(t *testing.T) {
	cfg, db := sealFixture(t)
	now := time.Now()
	require.NoError(t, startSealing(cfg, db, logger.Default(), now))
	copies, _ := filepath.Glob(filepath.Join(cfg.App.DataDir, "backups", "pre-seal-*.db"))
	require.Len(t, copies, 1)

	removeOldCopies(cfg.App.DataDir, now.Add(sealCopyKeep-time.Hour), logger.Default())
	_, err := os.Stat(copies[0])
	require.NoError(t, err, "still kept before it expires")
	removeOldCopies(cfg.App.DataDir, now.Add(sealCopyKeep+time.Hour), logger.Default())
	_, err = os.Stat(copies[0])
	assert.True(t, os.IsNotExist(err), "removed after 14 days")

	require.NoError(t, os.WriteFile(filepath.Join(cfg.App.DataDir, "backups", "pre-seal-x.db"), []byte("x"), 0o600))
	n, err := deleteCopies(cfg.App.DataDir)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
}

func TestAWrongKeyFileStopsTheStartButOneDamagedRowDoesNot(t *testing.T) {
	cfg, db := sealFixture(t)
	keyPath := sealingKeyPath(cfg)
	require.NoError(t, startSealing(cfg, db, logger.Default(), time.Now()))

	// One misplaced value: the controller still starts, the row is flagged when read.
	require.NoError(t, db.DB().Create(&models.Node{Name: "b", IPAddress: "10.0.0.2", MACAddress: "02:00:00:00:00:0c", AgentToken: "token-b"}).Error)
	require.NoError(t, db.DB().Exec("UPDATE nodes SET agent_token = (SELECT agent_token FROM nodes WHERE id = 1) WHERE id = 2").Error)
	sealed.Use(nil)
	require.NoError(t, startSealing(cfg, db, logger.Default(), time.Now()))

	// A key file that is there but is not the one used: refuse, naming the file and the ways out.
	sealed.Use(nil)
	require.NoError(t, os.WriteFile(keyPath, []byte(strings.Repeat("q", 32)), 0o600))
	err := startSealing(cfg, db, logger.Default(), time.Now())
	require.Error(t, err)
	assert.Contains(t, err.Error(), keyPath)
	assert.Contains(t, err.Error(), "does not match")
	assert.Contains(t, err.Error(), "pi secrets reset --i-understand")
	assert.False(t, sealed.Active(), "nothing runs with the wrong key")
}

func TestTheBackupFolderIsTightenedAndAFailedPassReusesItsCopyOnly(t *testing.T) {
	cfg, db := sealFixture(t)
	dir := filepath.Join(cfg.App.DataDir, "backups")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	failing := true
	prev := sealPass
	sealPass = func(g *gorm.DB) error {
		if failing {
			return errors.New("disk full")
		}
		return sealStored(g)
	}
	t.Cleanup(func() { sealPass = prev })

	// A pass that fails leaves its copy; the next start reuses it rather than take another plain-text copy.
	require.Error(t, startSealing(cfg, db, logger.Default(), time.Now()))
	sealed.Use(nil)
	require.Error(t, startSealing(cfg, db, logger.Default(), time.Now()))
	copies, _ := filepath.Glob(filepath.Join(dir, "pre-seal-*.db"))
	assert.Len(t, copies, 1)
	info, err := os.Stat(dir)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())

	failing = false
	sealed.Use(nil)
	require.NoError(t, startSealing(cfg, db, logger.Default(), time.Now()))
	copies, _ = filepath.Glob(filepath.Join(dir, "pre-seal-*.db"))
	assert.Len(t, copies, 1, "the pass that worked used the copy of the failed one")

	// Unseal, change something, seal again within the hour: this is a new pass and gets a fresh copy.
	_, err = unsealStored(db.DB(), sealingKeyPath(cfg))
	require.NoError(t, err)
	require.NoError(t, db.DB().Create(&models.Node{Name: "late", IPAddress: "10.0.0.9", MACAddress: "02:00:00:00:00:0d", AgentToken: "token-late"}).Error)
	sealed.Use(nil)
	require.NoError(t, startSealing(cfg, db, logger.Default(), time.Now().Add(time.Minute)))
	copies, _ = filepath.Glob(filepath.Join(dir, "pre-seal-*.db"))
	assert.Len(t, copies, 2, "the way back includes the node added in between")
}

func TestCommandSequencesLeaveNoStaleStateBehind(t *testing.T) {
	cfg, db := sealFixture(t)
	keyPath := sealingKeyPath(cfg)
	start := func() error {
		sealed.Use(nil)
		return startSealing(cfg, db, logger.Default(), time.Now())
	}
	require.NoError(t, start())

	// Reset, start with a new key, enrol a node, restart: the controller starts.
	_, err := resetSealed(db.DB(), keyPath, time.Now())
	require.NoError(t, err)
	require.NoError(t, start())
	require.NoError(t, db.DB().Create(&models.Node{Name: "new", IPAddress: "10.0.0.5", MACAddress: "02:00:00:00:00:0e", AgentToken: "token-new"}).Error)
	require.NoError(t, start())

	// Reset twice in a row (no key file the second time, nothing sealed) works and the next start works.
	_, err = resetSealed(db.DB(), keyPath, time.Now())
	require.NoError(t, err)
	_, err = resetSealed(db.DB(), keyPath, time.Now().Add(time.Second))
	require.NoError(t, err)
	require.NoError(t, start())

	// Unseal, then start again: sealed again with the same key, and a restart is fine.
	require.NoError(t, db.DB().Create(&models.Node{Name: "again", IPAddress: "10.0.0.6", MACAddress: "02:00:00:00:00:0f", AgentToken: "token-again"}).Error)
	require.NoError(t, start())
	_, err = unsealStored(db.DB(), keyPath)
	require.NoError(t, err)
	require.NoError(t, start())
	require.NoError(t, start())
	plain, err := countValues(db.DB(), kindPlain)
	require.NoError(t, err)
	assert.Zero(t, plain, "nothing is left in plain text")
	have, err := countValues(db.DB(), kindLocal)
	require.NoError(t, err)
	assert.NotZero(t, have)
}

func TestRestoringACopyThenStarting(t *testing.T) {
	cfg, db := sealFixture(t)
	keyPath := sealingKeyPath(cfg)
	// The copy taken by the first start holds plain text: restoring it and starting seals it again with the key.
	require.NoError(t, startSealing(cfg, db, logger.Default(), time.Now()))
	copies, _ := filepath.Glob(filepath.Join(cfg.App.DataDir, "backups", "pre-seal-*.db"))
	require.Len(t, copies, 1)
	db.Close()
	raw, err := os.ReadFile(copies[0])
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(cfg.Database.Path, raw, 0o600))
	for _, ext := range []string{"-wal", "-shm"} {
		_ = os.Remove(cfg.Database.Path + ext)
	}
	restored, err := storage.New(&cfg.Database, logger.Default())
	require.NoError(t, err)
	t.Cleanup(func() { restored.Close() })
	sealed.Use(nil)
	require.NoError(t, startSealing(cfg, restored, logger.Default(), time.Now().Add(time.Minute)))
	assert.True(t, sealed.IsSealed(rawValue(t, restored, "nodes", "agent_token")))
	_, err = os.Stat(keyPath)
	require.NoError(t, err)

	// A copy taken after sealing, with its key lost and a new key made: refused as a wrong key, never opened wrongly.
	lost, err := os.ReadFile(keyPath)
	require.NoError(t, err)
	_ = lost
	require.NoError(t, os.WriteFile(keyPath, []byte(strings.Repeat("r", 32)), 0o600))
	sealed.Use(nil)
	require.ErrorContains(t, startSealing(cfg, restored, logger.Default(), time.Now()), "does not match")
}

func TestAV2ValueCountsAsSealedAndNeverAsPlainText(t *testing.T) {
	_, db := sealFixture(t)
	plain, err := countValues(db.DB(), kindPlain)
	require.NoError(t, err)
	require.Positive(t, plain)
	require.NoError(t, db.DB().Exec("UPDATE nodes SET agent_token = ?", sealed.PrefixV2+"0123456789abcdef:data").Error)

	local, err := countValues(db.DB(), kindLocal)
	require.NoError(t, err)
	assert.Equal(t, 1, local, "the v2 value is a locally sealed one")
	after, err := countValues(db.DB(), kindPlain)
	require.NoError(t, err)
	assert.Equal(t, plain-1, after, "and no longer plain text, so no pass seals it again")
}
