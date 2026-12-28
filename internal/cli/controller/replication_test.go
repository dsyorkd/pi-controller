package controller

import (
	"bytes"
	"context"
	"crypto/tls"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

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
	joiner.Fleet.Replication.JoinVia = seed.Fleet.Replication.NodeID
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

func TestReplicationRefusesAWeakFleetSecret(t *testing.T) {
	cfg := replConfig(t, "a", 18506, true)
	require.NoError(t, os.WriteFile(cfg.Fleet.SecretFile, []byte("short"), 0o600))
	_, err := startReplication(cfg, testDB(t), logger.Default())
	assert.ErrorContains(t, err, "not good enough")
	assert.ErrorContains(t, err, "pi fleet secret")

	require.NoError(t, os.WriteFile(cfg.Fleet.SecretFile, []byte("0123456789abcdef0123"), 0o644))
	require.NoError(t, os.Chmod(cfg.Fleet.SecretFile, 0o644))
	_, err = startReplication(cfg, testDB(t), logger.Default())
	assert.ErrorContains(t, err, "other users")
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
		_, serr := startSecretSync(ctx, s.cfg, s.db, services.RaftReplicator{Node: s.node}, s.node, s.am, log)
		require.NoError(t, serr)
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
	cfg := replConfig(t, "pi-05", 18505, false)
	cfg.Fleet.Replication.JoinVia = "pi-03"
	_, err := startReplication(cfg, testDB(t), logger.Default())
	assert.ErrorContains(t, err, "pi fleet enrol")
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

	adopted, err := joinCA.Get()
	require.NoError(t, err)
	root, err := seedCA.Get()
	require.NoError(t, err)
	assert.Equal(t, root.Fingerprint(), adopted.Fingerprint(), "both nodes sign with the one fleet root")
}

func TestAHalfWrittenIdentityIsMadeAgainOnTheFirstNodeAndRefusedOnOthers(t *testing.T) {
	cfg := replConfig(t, "pi-03", 18581, true)
	_, err := fleetTLS(cfg, "pi-03", "127.0.0.1:18581")
	require.NoError(t, err)

	// Only a certificate, no key: what a crash mid-write would have left.
	nodePath := filepath.Join(tlsDir(cfg), tlsNodeFile)
	raw, err := os.ReadFile(nodePath)
	require.NoError(t, err)
	cert := raw[:bytes.Index(raw, []byte("-----BEGIN EC PRIVATE KEY"))]
	require.NoError(t, os.WriteFile(nodePath, cert, 0o600))

	tc, err := fleetTLS(cfg, "pi-03", "127.0.0.1:18581")
	require.NoError(t, err, "the first node makes its identity again")
	_, err = tc.Cert()
	assert.NoError(t, err)

	joiner := replConfig(t, "pi-04", 18591, false)
	enrol(t, cfg, joiner, "pi-04")
	require.NoError(t, os.WriteFile(filepath.Join(tlsDir(joiner), tlsNodeFile), cert, 0o600))
	_, err = fleetTLS(joiner, "pi-04", "127.0.0.1:18591")
	assert.ErrorContains(t, err, "no usable fleet identity", "another node asks to be enrolled again")
}

func TestTheLoaderKeepsServingTheLastGoodPair(t *testing.T) {
	cfg := replConfig(t, "pi-03", 18601, true)
	tc, err := fleetTLS(cfg, "pi-03", "127.0.0.1:18601")
	require.NoError(t, err)
	good, err := tc.Cert()
	require.NoError(t, err)

	path := filepath.Join(tlsDir(cfg), tlsNodeFile)
	require.NoError(t, os.WriteFile(path, []byte("garbage"), 0o600))
	require.NoError(t, os.Chtimes(path, time.Now().Add(time.Hour), time.Now().Add(time.Hour)))
	still, err := tc.Cert()
	require.NoError(t, err)
	assert.Equal(t, good, still, "a damaged file does not take the node off the network")
}

func TestANodeWithACAOfItsOwnRefusesToJoin(t *testing.T) {
	cfg := replConfig(t, "pi-06", 18611, false)
	_, err := ca.New(filepath.Join(cfg.App.DataDir, "ca"), "old")
	require.NoError(t, err)
	cfg.Fleet.Replication.JoinVia = "pi-03"
	_, err = startReplication(cfg, testDB(t), logger.Default())
	assert.ErrorContains(t, err, "certificate authority of its own")
}

func TestAJoinerNeverMakesARootAndNeverKeepsADifferentOne(t *testing.T) {
	log := logger.Default()
	seedCfg := replConfig(t, "pi-03", 18621, true)
	seedDB := testDB(t)
	seed, err := startReplication(seedCfg, seedDB, log)
	require.NoError(t, err)
	t.Cleanup(func() { _ = seed.Close() })
	seedCA := services.NewCAService(seedDB, seedCfg.App.DataDir)
	require.NoError(t, shareCA(seedCfg, seedCA, services.RaftReplicator{Node: seed}))

	joinCfg := replConfig(t, "pi-04", 18631, false)
	joinCfg.Fleet.SecretFile = seedCfg.Fleet.SecretFile
	enrol(t, seedCfg, joinCfg, "pi-04")
	joinDB := testDB(t)
	joiner, err := startReplication(joinCfg, joinDB, log)
	require.NoError(t, err)
	t.Cleanup(func() { _ = joiner.Close() })

	// Before the fleet's root arrives, asking the joiner for a CA does not make a second one.
	early := services.NewCAService(joinDB, joinCfg.App.DataDir)
	early.SetJoiner(true)
	_, err = early.Init("rogue")
	if err == nil {
		// The root may already have replicated; then it must be the fleet's.
		root, gerr := early.Get()
		require.NoError(t, gerr)
		want, gerr := seedCA.Get()
		require.NoError(t, gerr)
		assert.Equal(t, want.Fingerprint(), root.Fingerprint())
	} else {
		assert.ErrorIs(t, err, services.ErrNotFound)
	}

	require.NoError(t, seed.AddVoter("pi-04", "127.0.0.1:18631"))
	svc := services.NewCAService(joinDB, joinCfg.App.DataDir)
	require.NoError(t, shareCA(joinCfg, svc, services.RaftReplicator{Node: joiner}))
	require.Eventually(t, svc.Ready, 10*time.Second, 50*time.Millisecond)
	adopted, err := svc.Get()
	require.NoError(t, err)
	want, err := seedCA.Get()
	require.NoError(t, err)
	assert.Equal(t, want.Fingerprint(), adopted.Fingerprint())

	// A different root left in the joiner's directory is reported, not used.
	other := t.TempDir()
	_, err = ca.New(other, "stale")
	require.NoError(t, err)
	require.NoError(t, os.RemoveAll(filepath.Join(joinCfg.App.DataDir, "ca")))
	require.NoError(t, os.CopyFS(filepath.Join(joinCfg.App.DataDir, "ca"), os.DirFS(other)))
	stale := services.NewCAService(joinDB, joinCfg.App.DataDir)
	require.NoError(t, shareCA(joinCfg, stale, services.RaftReplicator{Node: joiner}))
	_, err = stale.Get()
	assert.ErrorContains(t, err, "not the fleet's")
}

func TestAFirstStartThatFailedHalfwayIsFinishedOnTheNextStart(t *testing.T) {
	log := logger.Default()
	seedCfg := replConfig(t, "pi-03", 18641, true)
	seedDB := testDB(t)
	require.NoError(t, seedDB.DB().Create(&models.Node{Name: "pi-03", IPAddress: "10.0.0.3", MACAddress: "aa:00:00:00:00:13"}).Error)

	// The forwarding port is taken, so the first start fails after the Raft group exists.
	busy, err := net.Listen("tcp", "127.0.0.1:18642")
	require.NoError(t, err)
	_, err = startReplication(seedCfg, seedDB, log)
	require.Error(t, err)
	require.NoError(t, busy.Close())

	seed, err := startReplication(seedCfg, seedDB, log)
	require.NoError(t, err)
	t.Cleanup(func() { _ = seed.Close() })

	joinCfg := replConfig(t, "pi-04", 18651, false)
	enrol(t, seedCfg, joinCfg, "pi-04")
	joinDB := testDB(t)
	joiner, err := startReplication(joinCfg, joinDB, log)
	require.NoError(t, err)
	t.Cleanup(func() { _ = joiner.Close() })
	require.NoError(t, seed.AddVoter("pi-04", "127.0.0.1:18651"))
	require.Eventually(t, func() bool {
		var n int64
		joinDB.DB().Model(&models.Node{}).Where("mac_address = ?", "aa:00:00:00:00:13").Count(&n)
		return n == 1
	}, 10*time.Second, 50*time.Millisecond, "the records the first node held reach the joiner")
}

func TestANodeRenewsAnExpiringCertificate(t *testing.T) {
	cfg := replConfig(t, "pi-03", 18571, true)
	db := testDB(t)
	node, err := startReplication(cfg, db, logger.Default())
	require.NoError(t, err)
	t.Cleanup(func() { _ = node.Close() })
	svc := services.NewCAService(db, cfg.App.DataDir)
	require.NoError(t, shareCA(cfg, svc, services.RaftReplicator{Node: node}))
	node.SetSigner(svc.SignRenewal)

	// Give the node a certificate that is nearly out of date.
	root, err := svc.Get()
	require.NoError(t, err)
	short, err := services.IssueNodeBundle(root, "pi-03", "127.0.0.1", 24*time.Hour)
	require.NoError(t, err)
	require.NoError(t, writeIdentity(tlsDir(cfg), short))
	path := filepath.Join(tlsDir(cfg), tlsNodeFile)
	before, err := os.ReadFile(path)
	require.NoError(t, err)

	require.NoError(t, node.WaitLeader(10*time.Second))
	require.NoError(t, renewIfDue(tlsDir(cfg), node, svc.Holders))
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.NotEqual(t, string(before), string(after), "the certificate was replaced")
	due, err := ca.NeedsRenewal(after, renewWindow)
	require.NoError(t, err)
	assert.False(t, due, "the new certificate is good for a long time")
	_, err = tls.LoadX509KeyPair(path, path)
	assert.NoError(t, err, "the new key matches the new certificate")
}

func TestTheDatabaseIsBackedUpBeforeReplicationFirstStarts(t *testing.T) {
	db := testDB(t)
	require.NoError(t, db.DB().Create(&models.Node{Name: "pi-03", IPAddress: "10.0.0.3", MACAddress: "aa:00:00:00:00:03"}).Error)
	cfg := replConfig(t, "pi-03", 18860, true)
	node, err := startReplication(cfg, db, logger.Default())
	require.NoError(t, err)
	t.Cleanup(func() { _ = node.Close() })

	files, err := filepath.Glob(filepath.Join(cfg.App.DataDir, "backups", "pre-fleet-*.db"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	info, err := os.Stat(files[0])
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	require.NoError(t, checkBackup(files[0]))

	copyDB, err := gorm.Open(storage.SQLite(files[0]), &gorm.Config{})
	require.NoError(t, err)
	var n int64
	require.NoError(t, copyDB.Model(&models.Node{}).Where("mac_address = ?", "aa:00:00:00:00:03").Count(&n).Error)
	assert.EqualValues(t, 1, n, "the backup holds what the node had")
}

func TestReplicationDoesNotStartWhenTheBackupCannotBeMade(t *testing.T) {
	cfg := replConfig(t, "pi-03", 18861, true)
	// a file where the backup folder should be
	require.NoError(t, os.WriteFile(filepath.Join(cfg.App.DataDir, "backups"), []byte("x"), 0o600))
	node, err := startReplication(cfg, testDB(t), logger.Default())
	assert.ErrorContains(t, err, "nothing was changed")
	assert.Nil(t, node)
	_, statErr := os.Stat(filepath.Join(cfg.App.DataDir, "raft"))
	assert.True(t, os.IsNotExist(statErr), "no Raft state was created")
}

func TestAJoinerWithDataOfItsOwnJoinsOnlyWhenToldToDiscardIt(t *testing.T) {
	log := logger.Default()
	seedDB := testDB(t)
	require.NoError(t, seedDB.DB().Create(&models.User{Username: "admin", PasswordHash: "fleet", Role: "admin", TokenVersion: 4000}).Error)
	seedCfg := replConfig(t, "pi-03", 18862, true)
	seed, err := startReplication(seedCfg, seedDB, log)
	require.NoError(t, err)
	t.Cleanup(func() { _ = seed.Close() })

	// the joiner is an old control plane with an account of the same name
	joinDB := testDB(t)
	require.NoError(t, joinDB.DB().Create(&models.User{Username: "admin", PasswordHash: "mine", Role: "admin", TokenVersion: 777}).Error)
	require.NoError(t, joinDB.DB().Create(&models.Node{Name: "old", IPAddress: "10.0.0.8", MACAddress: "aa:00:00:00:00:08"}).Error)
	joinCfg := replConfig(t, "pi-04", 18872, false)
	enrol(t, seedCfg, joinCfg, "pi-04")

	_, err = startReplication(joinCfg, joinDB, log)
	require.ErrorContains(t, err, "discard_local")
	_, statErr := os.Stat(filepath.Join(joinCfg.App.DataDir, "backups"))
	assert.True(t, os.IsNotExist(statErr), "a refused join changes nothing, not even a backup")

	joinCfg.Fleet.Replication.DiscardLocal = true
	joiner, err := startReplication(joinCfg, joinDB, log)
	require.NoError(t, err)
	t.Cleanup(func() { _ = joiner.Close() })
	require.NoError(t, seed.AddVoter("pi-04", "127.0.0.1:18872"))

	backups, _ := filepath.Glob(filepath.Join(joinCfg.App.DataDir, "backups", "pre-fleet-*.db"))
	require.Len(t, backups, 1, "the joiner's own data is kept in a backup")

	require.Eventually(t, func() bool {
		var u models.User
		return joinDB.DB().Where("username = ?", "admin").First(&u).Error == nil && u.PasswordHash == "fleet"
	}, 10*time.Second, 50*time.Millisecond, "the fleet's account replaces the local one")

	var u models.User
	require.NoError(t, joinDB.DB().Where("username = ?", "admin").First(&u).Error)
	// A session check accepts a token only on the account's exact version, so a
	// session issued by the old local account (777) is rejected from now on.
	assert.Equal(t, 4000, u.TokenVersion)
	assert.NotEqual(t, 777, u.TokenVersion)
	var old int64
	require.NoError(t, joinDB.DB().Model(&models.Node{}).Where("mac_address = ?", "aa:00:00:00:00:08").Count(&old).Error)
	assert.Zero(t, old, "the joiner's own nodes are gone, as the fleet's replace them")
}

func TestDiscardLocalActsOnlyOnTheFirstJoin(t *testing.T) {
	log := logger.Default()
	seedDB := testDB(t)
	require.NoError(t, seedDB.DB().Create(&models.User{Username: "admin", PasswordHash: "fleet", Role: "admin", TokenVersion: 4000}).Error)
	seedCfg := replConfig(t, "pi-03", 18863, true)
	seed, err := startReplication(seedCfg, seedDB, log)
	require.NoError(t, err)
	t.Cleanup(func() { _ = seed.Close() })

	joinDB := testDB(t)
	require.NoError(t, joinDB.DB().Create(&models.Node{Name: "old", IPAddress: "10.0.0.8", MACAddress: "aa:00:00:00:00:08"}).Error)
	joinCfg := replConfig(t, "pi-04", 18873, false)
	joinCfg.Fleet.Replication.DiscardLocal = true
	enrol(t, seedCfg, joinCfg, "pi-04")
	joiner, err := startReplication(joinCfg, joinDB, log)
	require.NoError(t, err)
	require.NoError(t, joiner.Close())
	_, err = os.Stat(discardMarker(joinCfg))
	require.NoError(t, err, "using discard_local is recorded")

	// The Raft folder is lost, and the option is still in the config. Local data
	// (here a node the operator added since) must not be wiped quietly.
	require.NoError(t, os.RemoveAll(filepath.Join(joinCfg.App.DataDir, "raft")))
	require.NoError(t, joinDB.DB().Create(&models.Node{Name: "new", IPAddress: "10.0.0.9", MACAddress: "aa:00:00:00:00:09"}).Error)
	_, err = startReplication(joinCfg, joinDB, log)
	assert.ErrorContains(t, err, "already has")
	assert.ErrorContains(t, err, "discard_local was already used", "and says what to delete to use it again")
	assert.ErrorContains(t, err, discardMarker(joinCfg))
}

func TestABackupIsNeverOverwritten(t *testing.T) {
	db := testDB(t)
	dir := t.TempDir()
	now := time.Date(2026, 12, 24, 3, 0, 0, 0, time.UTC)
	first, err := backupBeforeFleet(db, dir, now)
	require.NoError(t, err)
	before, err := os.ReadFile(first)
	require.NoError(t, err)
	second, err := backupBeforeFleet(db, dir, now) // the very same second
	require.NoError(t, err)
	assert.NotEqual(t, first, second)
	after, err := os.ReadFile(first)
	require.NoError(t, err)
	assert.Equal(t, before, after, "the earlier backup is untouched")
}

// A first start that stops before it has shared the node's records (a busy port,
// a crash) is finished on the next start, even though the Raft log already exists.
func TestAFirstStartThatDidNotFinishSharingIsFinishedOnTheNextStart(t *testing.T) {
	log := logger.Default()
	db := testDB(t)
	require.NoError(t, db.DB().Create(&models.Node{Name: "pi-03", IPAddress: "10.0.0.3", MACAddress: "aa:00:00:00:00:03"}).Error)
	cfg := replConfig(t, "pi-03", 18570, true)
	seeded := func() int64 {
		var n int64
		require.NoError(t, db.DB().Model(&models.Setting{}).Where("key = ?", seededSetting).Count(&n).Error)
		return n
	}

	node, err := startReplication(cfg, db, log)
	require.NoError(t, err)
	require.EqualValues(t, 1, seeded(), "the first start records that it shared its records")
	require.NoError(t, node.Close())

	// Make it look as if the start had stopped just before the record was written.
	require.NoError(t, db.DB().Where("key = ?", seededSetting).Delete(&models.Setting{}).Error)
	require.Zero(t, seeded())

	node, err = startReplication(cfg, db, log)
	require.NoError(t, err)
	t.Cleanup(func() { _ = node.Close() })
	assert.EqualValues(t, 1, seeded(), "the next start shared them after all")
}
