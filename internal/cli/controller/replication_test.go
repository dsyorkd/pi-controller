package controller

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/api/middleware"
	"github.com/dsyorkd/pi-controller/internal/ca"
	"github.com/dsyorkd/pi-controller/internal/config"
	"github.com/dsyorkd/pi-controller/internal/fleet/replicated"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/services"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

func testDB(t *testing.T) *storage.Database {
	t.Helper()
	log := logger.Default()
	db, err := storage.New(&storage.Config{
		Path: filepath.Join(t.TempDir(), "pi.db"), MaxOpenConns: 1, MaxIdleConns: 1, ConnMaxLifetime: "5m", LogLevel: "error",
	}, log)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	return db
}

func replConfig(t *testing.T, id string, port int, bootstrap bool) *config.Config {
	t.Helper()
	cfg := &config.Config{}
	cfg.App.DataDir = t.TempDir()
	cfg.Fleet.AdvertiseAddr = "127.0.0.1"
	cfg.Fleet.SecretFile = filepath.Join(t.TempDir(), "fleet.secret")
	require.NoError(t, os.WriteFile(cfg.Fleet.SecretFile, []byte("fleet-secret-for-tests"), 0o600))
	cfg.Fleet.Replication = config.ReplicationConfig{Enabled: true, Port: port, Bootstrap: bootstrap, NodeID: id}
	return cfg
}

// enrol gives a joining node the identity an admin of the seed's fleet would.
func enrol(t *testing.T, seed, joiner *config.Config, id string) {
	t.Helper()
	root, err := ca.Load(filepath.Join(seed.App.DataDir, "ca"))
	require.NoError(t, err)
	b, err := services.IssueNodeBundle(root, id, joiner.Fleet.AdvertiseAddr, services.NodeCertTTL)
	require.NoError(t, err)
	require.NoError(t, writeIdentity(tlsDir(joiner), b))
}

func TestReplicationIsOffUnlessEnabled(t *testing.T) {
	node, err := startReplication(&config.Config{}, testDB(t), logger.Default())
	require.NoError(t, err)
	assert.Nil(t, node)
}

func TestReplicationNeedsAnAddressOthersCanReach(t *testing.T) {
	cfg := replConfig(t, "a", 18500, true)
	cfg.Fleet.AdvertiseAddr = ""
	_, err := startReplication(cfg, testDB(t), logger.Default())
	assert.ErrorContains(t, err, "advertise_addr")
}

func TestTheFirstNodeSharesWhatItHoldsAndAJoinerReceivesIt(t *testing.T) {
	log := logger.Default()
	seedDB := testDB(t)
	require.NoError(t, seedDB.DB().Create(&models.Node{Name: "pi-03", IPAddress: "10.0.0.3", MACAddress: "aa:00:00:00:00:03"}).Error)
	require.NoError(t, seedDB.DB().Create(&models.User{Username: "admin", PasswordHash: "hash", Role: "admin"}).Error)

	seedCfg := replConfig(t, "pi-03", 18501, true)
	seed, err := startReplication(seedCfg, seedDB, log)
	require.NoError(t, err)
	require.NotNil(t, seed)
	t.Cleanup(func() { _ = seed.Close() })

	joinDB := testDB(t)
	joinCfg := replConfig(t, "pi-04", 18521, false)
	enrol(t, seedCfg, joinCfg, "pi-04")
	joiner, err := startReplication(joinCfg, joinDB, log)
	require.NoError(t, err)
	t.Cleanup(func() { _ = joiner.Close() })
	require.NoError(t, seed.AddVoter("pi-04", "127.0.0.1:18521"))

	require.Eventually(t, func() bool {
		var nodes, users int64
		joinDB.DB().Model(&models.Node{}).Where("mac_address = ?", "aa:00:00:00:00:03").Count(&nodes)
		joinDB.DB().Model(&models.User{}).Where("username = ?", "admin").Count(&users)
		return nodes == 1 && users == 1
	}, 10*time.Second, 50*time.Millisecond, "the joiner receives the seed's records")
}

func TestANodeWithRecordsOfItsOwnRefusesToJoin(t *testing.T) {
	db := testDB(t)
	require.NoError(t, db.DB().Create(&models.Node{Name: "pi-09", IPAddress: "10.0.0.9", MACAddress: "aa:00:00:00:00:09"}).Error)
	_, err := startReplication(replConfig(t, "pi-09", 18503, false), db, logger.Default())
	assert.ErrorContains(t, err, "already has")
}

func TestReplicationNeedsTheFleetSecret(t *testing.T) {
	cfg := replConfig(t, "a", 18504, true)
	cfg.Fleet.SecretFile = ""
	_, err := startReplication(cfg, testDB(t), logger.Default())
	assert.ErrorContains(t, err, "secret_file")
}

func TestLoginKeyAndStoredSecretsKeyAreSharedWithAJoiner(t *testing.T) {
	log := logger.Default()
	type side struct {
		cfg  *config.Config
		db   *storage.Database
		node *replicated.Node
		am   *middleware.AuthManager
	}
	var seedCfg *config.Config
	build := func(id string, port int, bootstrap bool, secret string) *side {
		cfg := replConfig(t, id, port, bootstrap)
		if bootstrap {
			seedCfg = cfg
		} else {
			enrol(t, seedCfg, cfg, id)
		}
		cfg.Database.Path = filepath.Join(t.TempDir(), "pi.db")
		db, err := storage.New(&storage.Config{Path: cfg.Database.Path, MaxOpenConns: 1, MaxIdleConns: 1, ConnMaxLifetime: "5m", LogLevel: "error"}, log)
		require.NoError(t, err)
		t.Cleanup(func() { db.Close() })
		jwtPath := filepath.Join(cfg.App.DataDir, "jwt.secret")
		require.NoError(t, os.WriteFile(jwtPath, []byte(secret), 0o600))
		ac := middleware.DefaultAuthConfig()
		ac.JWTSecretFromFile = jwtPath
		am, err := middleware.NewAuthManager(ac, log)
		require.NoError(t, err)
		node, err := startReplication(cfg, db, log)
		require.NoError(t, err)
		t.Cleanup(func() { _ = node.Close() })
		return &side{cfg: cfg, db: db, node: node, am: am}
	}
	seed := build("pi-03", 18531, true, "seed-signing-secret-seed-signing-secret-seed-signing-secret")
	join := build("pi-04", 18541, false, "joiner-own-secret-joiner-own-secret-joiner-own-secret-123")
	// Both nodes use one fleet secret, as they would in practice.
	join.cfg.Fleet.SecretFile = seed.cfg.Fleet.SecretFile

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	for _, s := range []*side{seed, join} {
		require.NoError(t, startSecretSync(ctx, s.cfg, s.db, services.RaftReplicator{Node: s.node}, s.node, s.am, log))
	}
	require.NoError(t, seed.node.AddVoter("pi-04", "127.0.0.1:18541"))

	token, err := seed.am.GenerateToken("1", "admin", "access")
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		_, verr := join.am.ValidateToken(token)
		return verr == nil
	}, 15*time.Second, 100*time.Millisecond, "a login from the seed works on the joiner")

	seedKey, err := os.ReadFile(filepath.Join(filepath.Dir(seed.cfg.Database.Path), "secrets.key"))
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		b, rerr := os.ReadFile(filepath.Join(filepath.Dir(join.cfg.Database.Path), "secrets.key"))
		return rerr == nil && string(b) == string(seedKey)
	}, 15*time.Second, 100*time.Millisecond, "the stored-secrets key is the same")
}

func TestAJoinerWithoutAnIdentityIsToldHowToGetOne(t *testing.T) {
	_, err := startReplication(replConfig(t, "pi-05", 18505, false), testDB(t), logger.Default())
	assert.ErrorContains(t, err, "/api/v1/fleet/invite")
}

func TestTheFirstNodeShareTheFleetCAAndALaterNodeCanSignWithIt(t *testing.T) {
	log := logger.Default()
	seedCfg := replConfig(t, "pi-03", 18551, true)
	seedDB := testDB(t)
	seed, err := startReplication(seedCfg, seedDB, log)
	require.NoError(t, err)
	t.Cleanup(func() { _ = seed.Close() })
	seedCA := services.NewCAService(seedDB, seedCfg.App.DataDir)
	require.NoError(t, shareCA(seedCfg, seedCA, services.RaftReplicator{Node: seed}))

	joinCfg := replConfig(t, "pi-04", 18561, false)
	joinCfg.Fleet.SecretFile = seedCfg.Fleet.SecretFile
	enrol(t, seedCfg, joinCfg, "pi-04")
	joinDB := testDB(t)
	joiner, err := startReplication(joinCfg, joinDB, log)
	require.NoError(t, err)
	t.Cleanup(func() { _ = joiner.Close() })
	require.NoError(t, seed.AddVoter("pi-04", "127.0.0.1:18561"))

	joinCA := services.NewCAService(joinDB, joinCfg.App.DataDir)
	require.NoError(t, shareCA(joinCfg, joinCA, services.RaftReplicator{Node: joiner}))
	require.Eventually(t, joinCA.Ready, 10*time.Second, 50*time.Millisecond, "the joiner receives the root")

	b, err := joinCA.IssueNode("pi-05", "10.0.0.5")
	require.NoError(t, err)
	root, err := seedCA.Get()
	require.NoError(t, err)
	assert.Equal(t, root.Fingerprint(), b.Fingerprint, "both nodes sign with the one fleet root")
}
