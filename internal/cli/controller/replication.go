package controller

import (
	"crypto/x509"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/dsyorkd/pi-controller/internal/ca"
	"github.com/dsyorkd/pi-controller/internal/config"
	"github.com/dsyorkd/pi-controller/internal/fleet/replicated"
	"github.com/dsyorkd/pi-controller/internal/fleetsecret"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/sealed"
	"github.com/dsyorkd/pi-controller/internal/services"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

const defaultRaftPort = 7947

// raftAddress is where this node listens for, and is reached with, Raft
// traffic: the fleet's advertised host and the replication port.
func raftAddress(cfg *config.Config) (string, error) {
	host := cfg.Fleet.AdvertiseAddr
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	if host == "" {
		return "", fmt.Errorf("fleet.advertise_addr is required for replication: it is the address other nodes reach this one at")
	}
	port := cfg.Fleet.Replication.Port
	if port == 0 {
		port = defaultRaftPort
	}
	return net.JoinHostPort(host, strconv.Itoa(port)), nil
}

// replicationIdentity is this node's id in the group, the address its Raft
// traffic uses, and the folder holding its Raft state.
func replicationIdentity(cfg *config.Config) (id, addr, dir string, err error) {
	rc := cfg.Fleet.Replication
	if addr, err = raftAddress(cfg); err != nil {
		return "", "", "", err
	}
	id = rc.NodeID
	if id == "" {
		if id, err = os.Hostname(); err != nil {
			return "", "", "", fmt.Errorf("determine hostname: %w", err)
		}
	}
	dir = rc.DataDir
	if dir == "" {
		dir = filepath.Join(cfg.App.DataDir, "raft")
	}
	return id, addr, dir, nil
}

// checkFleetSecret refuses a weak secret on every member that runs shared fleet data. The secret protects the keys the
// fleet shares and, now, the secrets in the replicated log, so a member with a weak one would weaken them for all. Nobody
// is locked out by this: nodes that only gossip keep the warning (see the DNS and gossip start). Make a good one with
// `pi fleet secret`. It returns every generation of the secret this member accepts (one, until the secret is changed).
func checkFleetSecret(path string) (*fleetsecret.Keyset, error) {
	keys, err := fleetsecret.LoadKeysetStrict(path)
	if err != nil {
		return nil, fmt.Errorf("fleet.secret_file is not good enough for shared fleet data: %w (make one with `pi fleet secret`)", err)
	}
	return keys, nil
}

// recordKeyLabel is the purpose of the key that seals secrets in replicated records.
const recordKeyLabel = "pi-fleet/records/v1"

// useRecordKey installs the key for secrets in replicated records, derived from the fleet secret.
// The current generation seals; older ones only open what was sealed before.
func useRecordKey(keys *fleetsecret.Keyset) error {
	ring, err := sealed.NewKeyring(keys.DeriveAll(recordKeyLabel)...)
	if err != nil {
		return err
	}
	sealed.UseFleet(ring)
	return nil
}

// heldReplicationListeners, for tests, hands out the Raft and forwarding listeners they already hold for an address, so
// the ports stay theirs from the moment they were picked until the node starts. Either may be nil, and then the node
// binds the address itself, as it always does outside tests.
var heldReplicationListeners = func(string) (raft, forward net.Listener) { return nil, nil }

// serveForwarded accepts forwarded writes on held when there is such a listener, else on addr.
func serveForwarded(node *replicated.Node, addr string, held net.Listener, tc *replicated.TLS) error {
	var err error
	if held != nil {
		_, err = node.ServeForwardOn(held, tc)
	} else {
		_, err = node.ServeForward(addr, tc)
	}
	return err
}

// startReplication joins this node to the fleet's shared state when it is
// enabled. The first node (bootstrap) seeds the group with the data it already
// holds. A node that joins must start empty, because its own records would
// otherwise be silently replaced by the fleet's.
func startReplication(cfg *config.Config, db *storage.Database, log logger.Interface) (*replicated.Node, error) {
	rc := cfg.Fleet.Replication
	if !rc.Enabled {
		return nil, nil
	}
	if cfg.Fleet.SecretFile == "" {
		return nil, fmt.Errorf("fleet.secret_file is required for replication: it protects the secrets the fleet shares")
	}
	id, addr, dir, err := replicationIdentity(cfg)
	if err != nil {
		return nil, err
	}
	first := !hasRaftState(dir)
	keys, err := checkFleetSecret(cfg.Fleet.SecretFile)
	if err != nil {
		return nil, err
	}
	if err := useRecordKey(keys); err != nil {
		return nil, err
	}
	if first {
		if err := prepareFirstStart(cfg, db, log); err != nil {
			return nil, err
		}
	}
	// Say so now if the certificate cannot work, rather than leave peers that
	// silently cannot connect (the first node makes a new one itself).
	checkFleetIdentity(cfg, id, addr, time.Now(), log)
	tc, err := fleetTLS(cfg, id, addr)
	if err != nil {
		return nil, err
	}
	tc.Revoked = func(serial string) (bool, error) { return services.IsRevoked(db.DB(), serial) }
	tc.Pinned = func(c *x509.Certificate) error { return services.CheckNodeKey(db.DB(), c) }
	store := replicated.NewMultiStore(db.DB())
	heldRaft, heldForward := heldReplicationListeners(addr)
	node, err := replicated.Start(replicated.Config{ID: id, Addr: addr, Listener: heldRaft, DataDir: dir, Store: store, Bootstrap: rc.Bootstrap, TLS: tc, Warn: func(m string) { log.Warn(m) }})
	if err != nil {
		return nil, err
	}
	// Every node accepts forwarded writes, because leadership moves.
	fwdAddr, err := replicated.ForwardAddr(addr)
	if err != nil {
		_ = node.Close()
		return nil, err
	}
	if err := serveForwarded(node, fwdAddr, heldForward, tc); err != nil {
		_ = node.Close()
		return nil, fmt.Errorf("listen for forwarded writes: %w", err)
	}
	if rc.Bootstrap {
		if err := ensureSeeded(node, store, db, log); err != nil {
			_ = node.Close()
			return nil, err
		}
	}
	log.WithFields(map[string]interface{}{"address": addr, "bootstrap": rc.Bootstrap}).Info("Fleet replication is on")
	if !rc.Bootstrap && !node.IsLeader() {
		log.Info(joinHint(id, addr))
	}
	return node, nil
}

// prepareFirstStart does what must happen before a node's first start with
// replication: refuse a joiner that would lose data it did not agree to lose,
// back the database up, and carry out discard_local when it was asked for. It
// changes nothing until the backup has been made.
func prepareFirstStart(cfg *config.Config, db *storage.Database, log logger.Interface) error {
	rc := cfg.Fleet.Replication
	// discard_local stays in the config after the join, so it only counts once:
	// a restart, a recovery, or a lost Raft folder must not wipe local data again.
	discard := rc.DiscardLocal && !discardAlreadyUsed(cfg)
	joining := !rc.Bootstrap
	if joining {
		if err := refuseLocalData(cfg, db, discard); err != nil {
			return err
		}
		if rc.JoinVia == "" {
			return fmt.Errorf("fleet.replication.join_via is required for a node that is joining: it is the id of the node that will admit this one")
		}
	}
	// The way back if the fleet is not what the operator meant.
	backup, err := backupBeforeFleet(db, cfg.App.DataDir, time.Now())
	if err != nil {
		return fmt.Errorf("replication was not started and nothing was changed: %w", err)
	}
	log.WithField("backup", backup).Warn("Backed up the database before joining the fleet's shared state; to go back, restore this file (see docs/fleet.md)")
	if joining && discard {
		if err := setAsideLocalCA(cfg, time.Now()); err != nil {
			return err
		}
		// Recorded before the first start, so a failure after this point cannot
		// leave the option armed for a second time.
		if err := os.WriteFile(discardMarker(cfg), []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o600); err != nil {
			return fmt.Errorf("record that discard_local was used: %w", err)
		}
	}
	return nil
}

// discardMarker is the file that records discard_local has been used here.
func discardMarker(cfg *config.Config) string {
	return filepath.Join(cfg.App.DataDir, "discard-local.used")
}

func discardAlreadyUsed(cfg *config.Config) bool {
	_, err := os.Stat(discardMarker(cfg))
	return err == nil
}

// setAsideLocalCA moves a certificate authority this node made for itself out of
// the way, so a node that joins does not keep a second root. It is kept next to
// the original, not deleted.
func setAsideLocalCA(cfg *config.Config, now time.Time) error {
	dir := filepath.Join(cfg.App.DataDir, "ca")
	if !ca.Exists(dir) {
		return nil
	}
	aside := dir + ".pre-fleet-" + now.UTC().Format("20060102T150405Z")
	if err := os.Rename(dir, aside); err != nil {
		return fmt.Errorf("move this node's own certificate authority aside: %w", err)
	}
	return nil
}

func hasRaftState(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, "raft.db"))
	return err == nil
}

// refuseLocalData stops a joining node that already holds shared records, unless
// the operator allowed the fleet's records to replace them (discard_local).
func refuseLocalData(cfg *config.Config, db *storage.Database, discard bool) error {
	if discard {
		return nil
	}
	if used := discardUsedNote(cfg); used != "" {
		// Asking again would do nothing, so say why instead of pointing at it.
		if hasLocalData(cfg, db) {
			return fmt.Errorf("this node already has nodes, clusters, users or a certificate authority of its own, and %s", used)
		}
		return nil
	}
	if ca.Exists(filepath.Join(cfg.App.DataDir, "ca")) {
		return fmt.Errorf("this node already has a certificate authority of its own in %s; joining would leave the fleet with two roots. Move it aside first, or set fleet.replication.discard_local", filepath.Join(cfg.App.DataDir, "ca"))
	}
	for _, m := range []interface{}{&models.Node{}, &models.Cluster{}, &models.User{}} {
		var n int64
		if err := db.DB().Model(m).Count(&n).Error; err != nil {
			return err
		}
		if n > 0 {
			return fmt.Errorf("this node already has nodes, clusters or users of its own; joining the fleet would replace them. " +
				"Start it with a fresh database (move the old one aside), make it the first node with fleet.replication.bootstrap, " +
				"or set fleet.replication.discard_local to back it up and let the fleet's records replace its own")
		}
	}
	return nil
}

// discardUsedNote explains that discard_local has already been used, when it is
// set and has been; otherwise it is empty.
func discardUsedNote(cfg *config.Config) string {
	if !cfg.Fleet.Replication.DiscardLocal || !discardAlreadyUsed(cfg) {
		return ""
	}
	when := "an earlier start"
	if b, err := os.ReadFile(discardMarker(cfg)); err == nil && len(b) > 0 {
		when = strings.TrimSpace(string(b))
	}
	return fmt.Sprintf("discard_local was already used here (%s) and acts only once, which is why it did nothing this time. "+
		"If the first join failed and you want to try again, delete %s (the database is backed up again first); "+
		"otherwise start with a fresh database or make this the first node with fleet.replication.bootstrap", when, discardMarker(cfg))
}

// hasLocalData reports whether the node holds a CA, nodes, clusters or users.
func hasLocalData(cfg *config.Config, db *storage.Database) bool {
	if ca.Exists(filepath.Join(cfg.App.DataDir, "ca")) {
		return true
	}
	for _, m := range []interface{}{&models.Node{}, &models.Cluster{}, &models.User{}} {
		var n int64
		if err := db.DB().Model(m).Count(&n).Error; err == nil && n > 0 {
			return true
		}
	}
	return false
}

const seededSetting = "fleet.seeded"

// ensureSeeded shares what the first node already holds with the fleet, once. It
// is decided by a record in the fleet's own state, not by whether the Raft log
// was just created, so a first start that fails halfway (a busy port, a crash)
// is finished on the next start instead of leaving joiners without the data.
func ensureSeeded(node *replicated.Node, store replicated.MultiStore, db *storage.Database, log logger.Interface) error {
	var n int64
	if err := db.DB().Model(&models.Setting{}).Where("key = ?", seededSetting).Count(&n).Error; err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	if err := node.WaitLeader(10 * time.Second); err != nil {
		return err
	}
	if !node.IsLeader() {
		log.Warn("This node is not the fleet's leader, so it did not share its existing records; restart it once it is, or admit it as a joiner")
		return nil
	}
	if err := seedFleet(node, store); err != nil {
		return err
	}
	if err := node.Apply(replicated.Command{Type: replicated.CmdSetSetting, Key: seededSetting, Value: "1"}, 10*time.Second); err != nil {
		return err
	}
	log.Info("Shared this node's existing records with the fleet")
	return nil
}

// seedFleet puts everything this node already holds into the new group, so
// nodes that join later receive it.
func seedFleet(node *replicated.Node, store replicated.MultiStore) error {
	if err := node.WaitLeader(10 * time.Second); err != nil {
		return err
	}
	snap, err := store.Snapshot()
	if err != nil {
		return fmt.Errorf("read this node's records: %w", err)
	}
	return node.Apply(replicated.Command{Type: replicated.CmdImport, Value: string(snap)}, 30*time.Second)
}

// joinHint tells an operator how to admit a node that is waiting to join.
func joinHint(id, addr string) string {
	return "Admit this node from the leader: POST /api/v1/fleet/voters with {\"id\": \"" + id + "\", \"addr\": \"" + addr + "\"}"
}
