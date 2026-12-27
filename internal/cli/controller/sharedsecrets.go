package controller

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"gorm.io/gorm"

	"github.com/dsyorkd/pi-controller/internal/api/middleware"
	"github.com/dsyorkd/pi-controller/internal/ca"
	"github.com/dsyorkd/pi-controller/internal/config"
	"github.com/dsyorkd/pi-controller/internal/fleet"
	"github.com/dsyorkd/pi-controller/internal/fleet/keychange"
	"github.com/dsyorkd/pi-controller/internal/fleet/replicated"
	"github.com/dsyorkd/pi-controller/internal/fleet/rotation"
	"github.com/dsyorkd/pi-controller/internal/fleetsecret"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/services"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

// Settings that carry the fleet's shared secrets. Both are sealed under a key
// derived from the fleet secret, so the database alone never holds them in the
// clear.
const (
	settingSharedJWT = "fleet.jwt_secret"
	settingSharedKey = "fleet.secrets_key"
	secretSyncPeriod = 3 * time.Second
)

// sharedSecrets keeps the login signing key and the stored-secrets key the same
// on every serving node, so a login or a saved router key works on any of them.
type sharedSecrets struct {
	db      *storage.Database
	repl    services.Replicator
	node    *replicated.Node
	auth    *middleware.AuthManager
	box     *services.SecretBox
	legacy  *services.SecretBox
	older   []*services.SecretBox
	seed    bool
	jwtPath string
	keyPath string
	log     logger.Interface
	// rot runs a change of the fleet secret; set by attachRotation once the rest of the controller is up.
	rot atomic.Pointer[rotation.Engine]
	// keys runs a change of the signing key; set by attachKeychange.
	keys atomic.Pointer[keychange.Engine]
	// stored runs a change of the stored-secrets key; gossip says which members read the new sealed format.
	stored atomic.Pointer[keychange.Engine]
	gossip *fleet.Fleet
	// sealedVersions says which sealed format each online member reads, as it told the fleet; set from gossip.
	sealedVersions func() map[string]int
	// memberID and memberKey are this member's id and its public key (base64), published so a secret can be sealed to it.
	memberID   string
	memberKey  string
	memberPriv *ca.HolderKey
	secretFile string
	// afterKeyAdopted runs when this member has replaced its secrets.key with the fleet's.
	afterKeyAdopted func()
}

// fleetSecretBox seals shared secrets under a key derived from the fleet
// secret file.
func fleetSecretBox(secretFile string) (*services.SecretBox, error) {
	// Weakness was judged (and warned about) when replication started.
	keys, _, err := fleetsecret.LoadKeyset(secretFile)
	if err != nil {
		return nil, fmt.Errorf("fleet.secret_file is needed to share secrets: %w", err)
	}
	return services.NewSecretBoxFromKey(keys.DeriveAll(sharedSecretsLabel)[0])
}

const (
	sharedSecretsLabel = "pi-fleet/shared-secrets/v2"
	caSealLabel        = "pi-fleet/ca-seal/v2"
)

// olderSecretBoxes open what was sealed under earlier generations of the fleet secret.
func olderSecretBoxes(secretFile string) ([]*services.SecretBox, error) {
	keys, _, err := fleetsecret.LoadKeyset(secretFile)
	if err != nil {
		return nil, err
	}
	var boxes []*services.SecretBox
	for _, k := range keys.DeriveAll(sharedSecretsLabel)[1:] {
		b, err := services.NewSecretBoxFromKey(k)
		if err != nil {
			return nil, err
		}
		boxes = append(boxes, b)
	}
	return boxes, nil
}

// legacySecretBox opens what was sealed before keys were derived per purpose.
func legacySecretBox(secretFile string) (*services.SecretBox, error) {
	raw, err := fleetsecret.Legacy(secretFile)
	if err != nil {
		return nil, err
	}
	return services.NewSecretBoxFromKey(fleetsecret.LegacySharedKey(raw))
}

// startSecretSync shares the signing and stored-secrets keys until ctx ends.
// The first node publishes its own; every other node adopts the fleet's.
func startSecretSync(ctx context.Context, cfg *config.Config, db *storage.Database, repl services.Replicator,
	node *replicated.Node, auth *middleware.AuthManager, log logger.Interface) (*sharedSecrets, error) {
	box, err := fleetSecretBox(cfg.Fleet.SecretFile)
	if err != nil {
		return nil, err
	}
	old, _ := legacySecretBox(cfg.Fleet.SecretFile)
	older, err := olderSecretBoxes(cfg.Fleet.SecretFile)
	if err != nil {
		return nil, err
	}
	s := &sharedSecrets{legacy: old, older: older,
		db: db, repl: repl, node: node, auth: auth, box: box, seed: cfg.Fleet.Replication.Bootstrap, log: log,
		jwtPath: filepath.Join(cfg.App.DataDir, "jwt.secret"),
	}
	s.afterKeyAdopted = func() {
		if err := sealAfterAdoption(db.DB(), s.keyPath, log, time.Now()); err != nil {
			log.WithError(err).Error("Could not seal stored secrets with the fleet's key; they stay readable but are not sealed locally until the next start")
		}
	}
	if err := s.useMemberKey(cfg); err != nil {
		return nil, err
	}
	if os.Getenv("PI_CONTROLLER_JWT_SECRET") != "" {
		s.jwtPath = "" // pinned by the environment on every node
	}
	if p := cfg.Database.Path; p != "" && p != ":memory:" {
		s.keyPath = filepath.Join(filepath.Dir(p), "secrets.key")
		// The first node needs the key to exist before it can share it.
		if _, err := services.NewSecretBox(s.keyPath); err != nil {
			return nil, err
		}
	}
	go func() {
		t := time.NewTicker(secretSyncPeriod)
		defer t.Stop()
		for {
			s.tick()
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
	return s, nil
}

// memberKeyDir is where this member keeps the private half of its key for receiving sealed secrets.
func memberKeyDir(cfg *config.Config) string { return filepath.Join(cfg.App.DataDir, "member-key") }

// useMemberKey makes (or reads) this member's key, so tick can publish the public half.
func (s *sharedSecrets) useMemberKey(cfg *config.Config) error {
	id, _, _, err := replicationIdentity(cfg)
	if err != nil {
		return err
	}
	k, err := ca.LoadOrCreateHolderKey(memberKeyDir(cfg))
	if err != nil {
		return fmt.Errorf("member key: %w", err)
	}
	s.memberID, s.memberKey, s.memberPriv, s.secretFile = id, base64.StdEncoding.EncodeToString(k.Public()), k, cfg.Fleet.SecretFile
	return nil
}

// publishMemberKey records this member's public key in the fleet when it is not there yet (or has changed). Without a
// leader it waits for the next tick.
func (s *sharedSecrets) publishMemberKey() error {
	if s.memberKey == "" {
		return nil
	}
	key := replicated.MemberKeyPrefix + s.memberID
	var row models.Setting
	if err := s.db.DB().Where("key = ?", key).First(&row).Error; err == nil && row.Value == s.memberKey {
		return nil
	}
	err := s.repl.Replicate(replicated.Command{Type: replicated.CmdSetSetting, Key: key, Value: s.memberKey})
	var nl replicated.ErrNotLeader
	if errors.As(err, &nl) && nl.Leader == "" {
		return nil // no leader yet: try again at the next tick
	}
	return err
}

// rotationParts are what a change of the fleet secret needs from the rest of the controller.
type rotationParts struct {
	// revoke revokes the certificates issued for a node id.
	revoke func(id string) (int, error)
	// ca holds the shared root; gossip is the running gossip, or nil.
	ca     *services.CAService
	gossip *fleet.Fleet
}

// attachRotation lets this member take part in a change of the fleet secret. The engine runs on every tick.
func (s *sharedSecrets) attachRotation(p rotationParts) *rotation.Engine {
	host := rotationHost{
		selfID: s.memberID, secretFile: s.secretFile, db: s.db.DB(), repl: s.repl, node: s.node, key: s.memberPriv,
		revoke: p.revoke,
		apply:  func(ks *fleetsecret.Keyset) error { return s.applyKeyset(ks, p) },
		reseal: func() error { return s.resealAll(p) },
		snapshot: func() error {
			if _, left, err := resealEnvelopes(s.db.DB()); err != nil {
				return err
			} else if left > 0 {
				s.log.WithField("values", left).Warn("Some sealed values could not be sealed again under the new key")
			}
			return s.node.ForceSnapshot()
		},
	}
	eng := rotation.New(newRotationEnv(host))
	s.rot.Store(eng)
	return eng
}

// attachKeychange lets this member take part in a change of the sign-in signing key. The engine runs on every tick.
func (s *sharedSecrets) attachKeychange(gossip *fleet.Fleet) (signing, stored *keychange.Engine) {
	s.gossip = gossip
	s.sealedVersions = func() map[string]int {
		out := map[string]int{}
		if gossip != nil {
			for _, m := range gossip.Members() {
				if m.Online {
					out[m.Name] = m.SealedVersion
				}
			}
		}
		return out
	}
	signing = keychange.New(newSigningEnv(s))
	stored = keychange.NewWith(newStoredEnv(s), keychange.Options{Reseal: true})
	s.keys.Store(signing)
	s.stored.Store(stored)
	return signing, stored
}

// applyKeyset installs a keyset in every keyring this process holds: gossip, the replicated records, the shared
// secrets box and the certificate authority's seal. It runs on the tick goroutine, like every use of s.box.
func (s *sharedSecrets) applyKeyset(ks *fleetsecret.Keyset, p rotationParts) error {
	if err := useRecordKey(ks); err != nil {
		return err
	}
	if p.gossip != nil {
		var others [][]byte
		for _, old := range ks.Older() {
			others = append(others, fleetsecret.GossipKey(old))
		}
		if err := p.gossip.SetKeys(fleetsecret.GossipKey(ks.Current().Secret), others...); err != nil {
			return err
		}
	}
	keys := ks.DeriveAll(sharedSecretsLabel)
	box, err := services.NewSecretBoxFromKey(keys[0])
	if err != nil {
		return err
	}
	var older []*services.SecretBox
	for _, k := range keys[1:] {
		b, err := services.NewSecretBoxFromKey(k)
		if err != nil {
			return err
		}
		older = append(older, b)
	}
	s.box, s.older = box, older
	if p.ca != nil {
		seal := ks.DeriveAll(caSealLabel)
		p.ca.SetSealingSecret(seal[0], seal[1:]...)
	}
	return nil
}

// resealAll writes the shared secrets and the CA root again under the current generation.
func (s *sharedSecrets) resealAll(p rotationParts) error {
	for _, item := range []struct{ setting, path string }{{settingSharedJWT, s.jwtPath}, {settingSharedKey, s.keyPath}} {
		if item.path == "" {
			continue
		}
		if err := s.sync(item.setting, item.path); err != nil {
			return err
		}
	}
	if p.ca != nil {
		return p.ca.ResealShared()
	}
	return nil
}

func (s *sharedSecrets) tick() {
	if eng := s.rot.Load(); eng != nil && s.node.CaughtUp() {
		if err := eng.Step(); err != nil {
			s.log.WithError(err).Warn("A change of the fleet secret could not take its next step; it is tried again")
		}
	}
	if eng := s.keys.Load(); eng != nil && s.node.CaughtUp() {
		if err := eng.Step(); err != nil {
			s.log.WithError(err).Warn("A change of the signing key could not take its next step; it is tried again")
		}
	}
	if eng := s.stored.Load(); eng != nil && s.node.CaughtUp() {
		if err := eng.Step(); err != nil {
			s.log.WithError(err).Warn("A change of the key that seals stored secrets could not take its next step; it is tried again")
		}
	}
	if err := s.publishMemberKey(); err != nil {
		s.log.WithError(err).Warn("Could not publish this member's key to the fleet")
	}
	for _, item := range []struct{ setting, path string }{{settingSharedJWT, s.jwtPath}, {settingSharedKey, s.keyPath}} {
		if item.path == "" {
			continue
		}
		if err := s.sync(item.setting, item.path); err != nil {
			s.log.WithError(err).WithField("setting", item.setting).Warn("Could not share a secret with the fleet")
		}
	}
}

// sync publishes the local secret when this is the first node and nothing is
// published yet, and otherwise adopts the published one.
func (s *sharedSecrets) sync(setting, path string) error {
	var row models.Setting
	err := s.db.DB().Where("key = ?", setting).First(&row).Error
	switch {
	case err == nil:
		return s.adopt(setting, path, row.Value)
	case errors.Is(err, gorm.ErrRecordNotFound) && s.seed && s.node.IsLeader():
		return s.publish(setting, path)
	case errors.Is(err, gorm.ErrRecordNotFound):
		return nil
	default:
		return err
	}
}

func (s *sharedSecrets) publish(setting, path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	sealed, err := s.box.Seal(base64.StdEncoding.EncodeToString(raw))
	if err != nil {
		return err
	}
	return s.repl.Replicate(replicated.Command{Type: replicated.CmdSetSetting, Key: setting, Value: sealed})
}

func (s *sharedSecrets) adopt(setting, path, sealed string) error {
	if setting == settingSharedKey && newStoredEnv(s).running() {
		return nil // the change owns secrets.key until it is over
	}
	enc, err := s.box.Open(sealed)
	for _, old := range append(append([]*services.SecretBox{}, s.older...), s.legacy) {
		if err == nil || old == nil {
			continue
		}
		if plain, oerr := old.Open(sealed); oerr == nil {
			enc, err = plain, nil
			s.reseal(setting, enc)
		}
	}
	if err != nil {
		return fmt.Errorf("open the fleet's shared secret: %w. If the fleet's secret was changed while this node was away (or it came back from an old backup), "+
			"it holds an older one: get the current one from a healthy member with `pi fleet secret export`, put it in %s and restart", err, s.secretFile)
	}
	want, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		return err
	}
	have, rerr := os.ReadFile(path)
	if rerr == nil && string(have) == string(want) {
		return nil
	}
	if setting == settingSharedKey && rerr == nil && sealingActive() {
		// This member may hold rows sealed under the key it is about to lose (it missed a whole change, or was left
		// out of one). Keep that key for opening only until the rows are sealed again under the fleet's.
		if err := writeFileAtomic(path+services.OldKeySuffix, have); err != nil {
			return fmt.Errorf("keep this member's own key for opening before taking over the fleet's: %w", err)
		}
	}
	if err := writeFileAtomic(path, want); err != nil {
		return err
	}
	if setting == settingSharedJWT && s.auth != nil && !s.keychangeRunning() {
		// While the signing key is being changed the change owns the running keys; Settle puts them right afterwards.
		s.auth.SetSecret(want)
	}
	s.log.WithField("setting", setting).Info("Now using the fleet's shared secret")
	if setting == settingSharedKey && s.afterKeyAdopted != nil {
		s.afterKeyAdopted()
	}
	return nil
}

// reseal replaces a value sealed under the old key with one under the current
// key. Only the leader does it, so two nodes do not race.
func (s *sharedSecrets) reseal(setting, enc string) {
	if s.node == nil || !s.node.IsLeader() {
		return
	}
	sealed, err := s.box.Seal(enc)
	if err == nil {
		err = s.repl.Replicate(replicated.Command{Type: replicated.CmdSetSetting, Key: setting, Value: sealed})
	}
	if err != nil {
		s.log.WithError(err).WithField("setting", setting).Warn("Could not seal a shared secret again under the new key")
	}
}

// writeFileAtomic replaces path with data, readable by the owner only. It is
// written to a temporary file, flushed and renamed, so a crash leaves the old
// file or the new one.
func writeFileAtomic(path string, data []byte) error {
	return ca.WriteFileAtomic(path, data, 0o600)
}
