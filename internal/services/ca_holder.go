package services

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/dsyorkd/pi-controller/internal/ca"
	"github.com/dsyorkd/pi-controller/internal/fleet/replicated"
	"github.com/dsyorkd/pi-controller/internal/models"
)

// By default every serving node can open the fleet's root key, because the fleet
// secret seals it. With holder keys on, only chosen nodes (holders) can: the root
// is sealed to each holder's own key and stored once per holder, and the fleet
// secret opens none of them. Other serving nodes ask a holder when a signature
// is needed.
const (
	caCertSetting    = "ca.cert"       // the root certificate (public): every node's trust anchor
	caHolderPrefix   = "ca.holder."    // + node id: a node's public key for receiving the root
	caRootNodePrefix = "ca.root.node." // + node id: the root, sealed to that node
	caAttestPrefix   = "ca.attest."    // + node id: the root's signature that this node holds it
)

// ErrNotHolder means this node does not hold the fleet's root key.
var ErrNotHolder = errors.New("this node does not hold the fleet's root key; ask a node that does")

// ErrHolderKeysOff answers an attempt to change holders where holder keys are off.
var ErrHolderKeysOff = fmt.Errorf("%w: holder keys are off on this node (fleet.replication.ca_holder_keys); nothing was changed", ErrConflict)

// ErrHolderChangeInProgress answers a holder change while another is under way.
var ErrHolderChangeInProgress = fmt.Errorf("%w: another change of the root key's holders is in progress; try again in a moment", ErrConflict)

// holderChangeKey is the lease that lets one holder change at a time, across nodes.
const (
	holderChangeKey = "ca.holders.change"
	holderChangeTTL = 2 * time.Minute
)

// ErrHolderFleet stops a node that has holder keys off in a fleet that uses them.
var ErrHolderFleet = errors.New("this fleet keeps its root key on holder nodes, but holder keys are off on this node: set fleet.replication.ca_holder_keys to true (and ca_holder if this node should hold the root) and start again; nothing was changed")

type holderState struct {
	nodeID string
	key    *ca.HolderKey
	// candidate says this node asks to hold the root. The first node of a fleet
	// always does.
	candidate bool
}

// EnableHolderKeys switches the CA to holder keys. keyDir is where this node's
// holder key is kept. The node publishes its public key so a holder can seal the
// root to it; it holds the root only once a holder has done so (the first node
// of a fleet makes the root and holds it).
func (s *CAService) EnableHolderKeys(nodeID, keyDir string, candidate bool) error {
	if nodeID == "" {
		return errors.New("holder keys need this node's id")
	}
	k, err := ca.LoadOrCreateHolderKey(keyDir)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.holder = &holderState{nodeID: nodeID, key: k, candidate: candidate}
	s.mu.Unlock()
	return s.publishHolderKey(nodeID, base64.StdEncoding.EncodeToString(k.Public()))
}

// holderPublishRetry is how often an unpublished holder key is tried again, and
// holderPublishFor how long to keep trying.
var (
	holderPublishRetry = 5 * time.Second
	holderPublishFor   = time.Hour
)

// SetNotify sets where the retry of an unpublished holder key reports.
func (s *CAService) SetNotify(n Notify) { s.notify = n }

// Close stops background retries.
func (s *CAService) Close() { s.bg.Stop() }

// publishHolderKey records this node's public holder key in the fleet. A key
// already recorded is left alone, so a restart does not need a leader. When
// there is no leader (the whole fleet is starting together) the node must not
// stop: it tries again in the background until the fleet answers, and says so.
func (s *CAService) publishHolderKey(nodeID, pub string) error {
	key := caHolderPrefix + nodeID
	if v, ok := s.settingValue(key); ok && v == pub {
		return nil
	}
	err := putSetting(s.db.DB(), s.repl, key, pub)
	var nl replicated.ErrNotLeader
	if !errors.As(err, &nl) || nl.Leader != "" {
		return err
	}
	s.notify.say("warn", "This node's holder key is not in the fleet yet because there is no leader; trying again until it is. Until then this node cannot be given the root key.")
	s.bg.retry(holderPublishRetry, holderPublishFor, func() bool {
		if v, ok := s.settingValue(key); ok && v == pub {
			return true
		}
		return putSetting(s.db.DB(), s.repl, key, pub) == nil
	}, func(outcome string) {
		switch outcome {
		case "done":
			s.notify.say("info", "This node's holder key is now in the fleet")
		case "gave up":
			s.notify.say("error", "This node's holder key could not be published after an hour without a leader; restart this node once the fleet has one")
		}
	})
	return nil
}

func (s *CAService) holderMode() *holderState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.holder
}

// settingValue returns a shared setting.
func (s *CAService) settingValue(key string) (string, bool) {
	var rows []models.Setting
	if err := s.db.DB().Where("key = ?", key).Limit(1).Find(&rows).Error; err != nil || len(rows) == 0 {
		return "", false
	}
	return rows[0].Value, true
}

// SharedRootCertPEM is the fleet's root certificate, which any node can read.
func (s *CAService) SharedRootCertPEM() ([]byte, bool) {
	v, ok := s.settingValue(caCertSetting)
	return []byte(v), ok
}

// sharedRootDER is the DER of the fleet's root certificate record.
func (s *CAService) sharedRootDER() ([]byte, bool) {
	v, ok := s.settingValue(caCertSetting)
	if !ok {
		return nil, false
	}
	blk, _ := pem.Decode([]byte(v))
	if blk == nil {
		return nil, false
	}
	return blk.Bytes, true
}

func (s *CAService) loadOrCreateHolder(h *holderState, commonName string) (*ca.CA, error) {
	if ca.Exists(s.dir) {
		c, err := ca.Load(s.dir)
		if err != nil {
			return nil, err
		}
		if err := s.checkSharedCert(c); err != nil {
			return nil, err
		}
		return c, s.ensureHolderRecords(h, c)
	}
	// The root sealed to this node.
	if v, ok := s.settingValue(caRootNodePrefix + h.nodeID); ok {
		blob, err := base64.StdEncoding.DecodeString(v)
		if err != nil {
			return nil, fmt.Errorf("the root sealed to this node is damaged: %w", err)
		}
		der, ok := s.sharedRootDER()
		if !ok {
			return nil, errors.New("the fleet's root certificate record is missing; the sealed root cannot be checked against it")
		}
		c, err := h.key.ImportFrom(blob, h.nodeID, der)
		if err != nil {
			return nil, err
		}
		if err := s.checkSharedCert(c); err != nil {
			return nil, err
		}
		return c, c.Save(s.dir)
	}
	// A fleet that started with the fleet secret: its first node moves it to holder keys.
	if c, err := s.migrateLegacyRoot(h); c != nil || err != nil {
		return c, err
	}
	if _, shared := s.SharedRootCertPEM(); shared || s.joiner || !h.candidate {
		return nil, ErrNotHolder
	}
	limits, err := s.newRootConstraints()
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}
	c, err := ca.NewConstrained(s.dir, commonName, limits)
	if err != nil {
		return nil, err
	}
	return c, s.publishAsHolder(h, c)
}

// migrateLegacyRoot moves a root sealed with the fleet secret to this node's key
// and removes the fleet-secret copy. Only a node that may hold the root does it.
func (s *CAService) migrateLegacyRoot(h *holderState) (*ca.CA, error) {
	if s.joiner || !h.candidate {
		return nil, nil
	}
	blob, ok := s.sharedRoot()
	if !ok {
		return nil, nil
	}
	c, err := s.importRoot(blob)
	if err != nil {
		return nil, err
	}
	if err := c.Save(s.dir); err != nil {
		return nil, err
	}
	if err := s.publishAsHolder(h, c); err != nil {
		return nil, err
	}
	// The copy the fleet secret opens goes last, once the new one is in place.
	return c, deleteSettings(s.db.DB(), s.repl, caRootSetting)
}

// publishAsHolder records the root certificate, this node's key, and the root
// sealed to it.
func (s *CAService) publishAsHolder(h *holderState, c *ca.CA) error {
	if err := putSetting(s.db.DB(), s.repl, caCertSetting, string(c.CACertPEM())); err != nil {
		return err
	}
	return s.sealTo(h.nodeID, h.key.Public(), c)
}

func (s *CAService) sealTo(id string, pub []byte, c *ca.CA) error {
	blob, err := c.ExportTo(pub, id)
	if err != nil {
		return err
	}
	sig, err := c.Attest(attestMessage(id, pub))
	if err != nil {
		return err
	}
	if err := putSetting(s.db.DB(), s.repl, caHolderPrefix+id, base64.StdEncoding.EncodeToString(pub)); err != nil {
		return err
	}
	if err := putSetting(s.db.DB(), s.repl, caRootNodePrefix+id, base64.StdEncoding.EncodeToString(blob)); err != nil {
		return err
	}
	return putSetting(s.db.DB(), s.repl, caAttestPrefix+id, base64.StdEncoding.EncodeToString(sig))
}

// attestMessage is what the root signs to say a node holds it: the node and the
// key the root was sealed to.
func attestMessage(id string, pub []byte) []byte {
	sum := sha256.Sum256(pub)
	return append([]byte("holder\x00"+id+"\x00"), sum[:]...)
}

// attested says whether the root itself vouches that node id holds it: a sealed
// copy exists, and the root's signature over that node and its published key
// verifies. A record any member could have written for itself does not count.
func (s *CAService) attested(id string) bool {
	if id == "" {
		return false
	}
	der, ok := s.sharedRootDER()
	if !ok {
		return false
	}
	if _, ok := s.settingValue(caRootNodePrefix + id); !ok {
		return false
	}
	pubV, ok := s.settingValue(caHolderPrefix + id)
	if !ok {
		return false
	}
	pub, err := base64.StdEncoding.DecodeString(pubV)
	if err != nil {
		return false
	}
	sigV, ok := s.settingValue(caAttestPrefix + id)
	if !ok {
		return false
	}
	sig, err := base64.StdEncoding.DecodeString(sigV)
	if err != nil {
		return false
	}
	return ca.VerifyAttestation(der, attestMessage(id, pub), sig) == nil
}

// checkSharedCert fails when the root a node holds is not the fleet's.
func (s *CAService) checkSharedCert(c *ca.CA) error {
	v, ok := s.settingValue(caCertSetting)
	if !ok {
		return nil
	}
	blk, _ := pem.Decode([]byte(v))
	if blk == nil {
		return errors.New("the fleet's root certificate record is damaged")
	}
	if !c.SameCertificate(blk.Bytes) {
		return fmt.Errorf("this node holds a CA (%s) that is not the fleet's: move %s aside", c.Fingerprint(), s.dir)
	}
	return nil
}

// HolderKeyFingerprint is the fingerprint of the public key a node published as
// its holder key, for an admin to compare with what that node shows
// (LocalHolderFingerprint) before the root is sealed to it. A node that can
// write its own record could otherwise be swapped for another's key unseen.
func (s *CAService) HolderKeyFingerprint(id string) (string, error) {
	pub, err := s.publishedHolderKey(id)
	if err != nil {
		return "", err
	}
	return ca.HolderFingerprint(pub), nil
}

// LocalHolderFingerprint is the fingerprint of this node's own holder key.
func (s *CAService) LocalHolderFingerprint() (string, error) {
	h := s.holderMode()
	if h == nil {
		return "", errors.New("holder keys are not on")
	}
	return h.key.Fingerprint(), nil
}

func (s *CAService) publishedHolderKey(id string) ([]byte, error) {
	v, ok := s.settingValue(caHolderPrefix + id)
	if !ok {
		return nil, fmt.Errorf("%w: node %q has not published a holder key (is it running a build with holder keys, and is it in the fleet?)", ErrNotFound, id)
	}
	pub, err := base64.StdEncoding.DecodeString(v)
	if err != nil {
		return nil, fmt.Errorf("the holder key of %q is damaged: %w", id, err)
	}
	return pub, nil
}

// requireHolder fails with a message that names the nodes that can do it.
func (s *CAService) requireHolder() error {
	if s.holderMode() == nil {
		return ErrHolderKeysOff
	}
	if s.IsHolder() {
		return nil
	}
	return s.notHolderError()
}

// PublicRoot is the root for showing and handing out (the trust page, the download, the name limits). A node that
// is not a holder has it too, from the fleet's public certificate record; it cannot sign with it.
func (s *CAService) PublicRoot() (*ca.CA, error) {
	root, err := s.Get()
	if !errors.Is(err, ErrNotHolder) {
		return root, err
	}
	pemBytes, ok := s.SharedRootCertPEM()
	if !ok {
		return nil, err
	}
	return ca.PublicRoot(pemBytes)
}

// notHolderError is ErrNotHolder with the nodes that do hold the root, so a page served by a node that does not can
// tell the admin where to go.
func (s *CAService) notHolderError() error {
	if holders := s.Holders(); len(holders) > 0 {
		return fmt.Errorf("%w (holders: %s)", ErrNotHolder, strings.Join(holders, ", "))
	}
	return ErrNotHolder
}

// AddHolder makes another node a holder: the root is sealed to the key that node
// published. Only a holder can do it, and only with the fingerprint of that key
// as the node itself shows it: confirm is compared with the published key, so a
// key someone else wrote in the node's place is not sealed to. actor is who asked,
// for the record of the change.
func (s *CAService) AddHolder(actor, id, confirm string) error {
	if err := s.requireHolder(); err != nil {
		return err
	}
	c, err := s.Get()
	if err != nil {
		return err
	}
	pub, err := s.publishedHolderKey(id)
	if err != nil {
		return err
	}
	got := ca.HolderFingerprint(pub)
	if !strings.EqualFold(strings.TrimSpace(confirm), got) {
		return fmt.Errorf("%w: the holder key published for %q has fingerprint %s; confirm it matches what that node shows, then add it with that fingerprint", ErrInvalidInput, id, got)
	}
	return s.changeHolders(actor, "holder.add", id, got, func() error { return s.sealTo(id, pub, c) })
}

// changeHolders runs one change of the holders under a lease taken through the
// fleet's log, so two changes on different nodes cannot interleave, and records
// it before and after: who asked, which node, which key fingerprint (never the
// key itself), and how it ended.
func (s *CAService) changeHolders(actor, action, id, fingerprint string, do func() error) (err error) {
	// Each change has its own owner: a claim by the same owner is renewed, so a
	// shared process name would let two changes on one node through together.
	owner := processOwner + "/" + uuid.NewString()
	if cerr := claimLease(s.repl, holderChangeKey, owner, holderChangeTTL); cerr != nil {
		if errors.Is(cerr, ErrClaimed) {
			return ErrHolderChangeInProgress
		}
		return cerr
	}
	defer func() { _ = claimLease(s.repl, holderChangeKey, owner, 0) }()
	settle := s.auditCA(actor, action, id, fingerprint)
	defer func() { settle(err) }()
	return do()
}

// RemoveHolder takes a node's sealed copy and its vouch away. It does not take
// the root out of a node that already opened it: see docs/fleet.md. It is
// refused if it would leave no holder with a sealed copy that is there and
// intact. The count is made under the lease that serialises changes, after the
// log has caught up, so two removals at once cannot both pass.
func (s *CAService) RemoveHolder(actor, id string) error {
	if err := s.requireHolder(); err != nil {
		return err
	}
	if _, ok := s.settingValue(caRootNodePrefix + id); !ok {
		return fmt.Errorf("%w: node %q is not a holder", ErrNotFound, id)
	}
	fp := ""
	if pub, err := s.publishedHolderKey(id); err == nil {
		fp = ca.HolderFingerprint(pub)
	}
	return s.changeHolders(actor, "holder.remove", id, fp, func() error {
		var left []string
		for _, h := range s.healthyHolders() {
			if h != id {
				left = append(left, h)
			}
		}
		if len(left) == 0 {
			return fmt.Errorf("%w: removing %q would leave no holder with an intact sealed copy of the root; the fleet could then never sign again", ErrConflict, id)
		}
		return deleteSettings(s.db.DB(), s.repl, caAttestPrefix+id, caRootNodePrefix+id)
	})
}

// sealedIntact says the sealed copy for id is there and well formed: a full
// ephemeral key, a nonce and a ciphertext with its tag. Only its holder can open it.
func (s *CAService) sealedIntact(id string) bool {
	v, ok := s.settingValue(caRootNodePrefix + id)
	if !ok {
		return false
	}
	blob, err := base64.StdEncoding.DecodeString(v)
	return err == nil && len(blob) >= 32+12+16+1
}

// healthyHolders are the holders the root vouches for whose sealed copy is intact.
func (s *CAService) healthyHolders() []string {
	var out []string
	for _, id := range s.Holders() {
		if s.sealedIntact(id) {
			out = append(out, id)
		}
	}
	return out
}

// Holders lists the nodes the root is sealed to.
func (s *CAService) Holders() []string {
	var rows []models.Setting
	if err := s.db.DB().Select("key").Where("key LIKE ?", caRootNodePrefix+"%").Find(&rows).Error; err != nil {
		return nil
	}
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		id := strings.TrimPrefix(r.Key, caRootNodePrefix)
		if s.attested(id) {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

// IsHolder reports whether this node holds the root.
func (s *CAService) IsHolder() bool {
	h := s.holderMode()
	if h == nil {
		return true // without holder keys every serving node can sign
	}
	if ca.Exists(s.dir) {
		return true
	}
	return s.attested(h.nodeID)
}

// ensureHolderRecords gives a node that holds the root from before holder keys
// (or from a first start that stopped half way) its records in the fleet, and
// removes the copy the fleet secret opens.
func (s *CAService) ensureHolderRecords(h *holderState, c *ca.CA) error {
	if s.joiner || !h.candidate {
		return nil
	}
	if !s.attested(h.nodeID) {
		if err := s.publishAsHolder(h, c); err != nil {
			return err
		}
	}
	if _, legacy := s.settingValue(caRootSetting); legacy {
		return deleteSettings(s.db.DB(), s.repl, caRootSetting)
	}
	return nil
}

// GuardWrite is the leader's check on a write a member forwarded, installed with
// Node.SetForwardGuard. Any member may write most shared settings, but the
// records that say who holds the fleet's root key are not for any member to
// change:
//
//   - ca.holder.<id> (a node's public key for receiving the root) only by node
//     <id> itself or by a holder;
//   - ca.cert, ca.root.node.* and the old ca.root only by a holder.
//
// It looks at every command that can write or delete a setting, not at one
// command type. The one exception is a fleet that has no holder yet and still
// keeps its root sealed with the fleet secret (every member can open that
// already): a member may then publish its own certificate and sealed copy, which
// is how an existing fleet moves to holder keys.
func (s *CAService) GuardWrite(peerID string, cmd replicated.Command) error {
	switch cmd.Type {
	case replicated.CmdSetSetting, replicated.CmdDeleteSetting, replicated.CmdConsumeSetting, replicated.CmdClaimSetting:
	default:
		return nil
	}
	if !s.holderFleet() {
		return nil // the root is sealed with the fleet secret: every member can already open it
	}
	key := cmd.Key
	guarded := key == caCertSetting || key == caRootSetting ||
		strings.HasPrefix(key, caHolderPrefix) || strings.HasPrefix(key, caRootNodePrefix) || strings.HasPrefix(key, caAttestPrefix) ||
		strings.HasPrefix(key, nodeKeyPrefix)
	if !guarded {
		return nil
	}
	if s.peerIsHolder(peerID) {
		return nil
	}
	if own := strings.TrimPrefix(key, caHolderPrefix); strings.HasPrefix(key, caHolderPrefix) && own == peerID {
		return nil
	}
	// A member may pin its own key (the first node does, and so does a member the fleet knew before pins existed);
	// another node's pin is written by a holder, which made or renewed its certificate.
	if own := strings.TrimPrefix(key, nodeKeyPrefix); strings.HasPrefix(key, nodeKeyPrefix) && own == peerID {
		return nil
	}
	// A fleet that still keeps its root sealed with the fleet secret lets every
	// member open it already, so a member may publish the certificate (once) and
	// its own sealed copy: that is how it moves to holder keys.
	if _, legacy := s.settingValue(caRootSetting); legacy {
		_, haveCert := s.settingValue(caCertSetting)
		if (key == caCertSetting && !haveCert) || key == caRootNodePrefix+peerID || key == caAttestPrefix+peerID {
			return nil
		}
	}
	return fmt.Errorf("%w: only a holder of the fleet's root key may change %s", ErrUnauthorized, key)
}

func (s *CAService) peerIsHolder(id string) bool {
	return s.attested(id)
}

// holderFleet says whether this fleet keeps its root on holders: this node has
// holder keys on, or the fleet already has a root certificate or a holder key
// record.
func (s *CAService) holderFleet() bool {
	return s.holderMode() != nil || s.fleetUsesHolders()
}

// fleetUsesHolders is holderFleet for a caller that already holds s.mu and knows
// holder keys are off here.
func (s *CAService) fleetUsesHolders() bool {
	if _, ok := s.settingValue(caCertSetting); ok {
		return true
	}
	var n int64
	s.db.DB().Model(&models.Setting{}).Where("key LIKE ?", caHolderPrefix+"%").Count(&n)
	return n > 0
}
