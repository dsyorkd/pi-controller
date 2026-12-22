package controller

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"gorm.io/gorm"

	"github.com/dsyorkd/pi-controller/internal/api/middleware"
	"github.com/dsyorkd/pi-controller/internal/config"
	"github.com/dsyorkd/pi-controller/internal/fleet/replicated"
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
	seed    bool
	jwtPath string
	keyPath string
	log     logger.Interface
}

// fleetSecretBox seals shared secrets under a key derived from the fleet
// secret file.
func fleetSecretBox(secretFile string) (*services.SecretBox, error) {
	raw, err := os.ReadFile(secretFile)
	if err != nil || len(raw) == 0 {
		return nil, fmt.Errorf("fleet.secret_file %q is needed to share secrets and could not be read", secretFile)
	}
	sum := sha256.Sum256(append([]byte("pi-fleet/shared-secrets/v1\n"), raw...))
	return services.NewSecretBoxFromKey(sum[:])
}

// startSecretSync shares the signing and stored-secrets keys until ctx ends.
// The first node publishes its own; every other node adopts the fleet's.
func startSecretSync(ctx context.Context, cfg *config.Config, db *storage.Database, repl services.Replicator,
	node *replicated.Node, auth *middleware.AuthManager, log logger.Interface) error {
	box, err := fleetSecretBox(cfg.Fleet.SecretFile)
	if err != nil {
		return err
	}
	s := &sharedSecrets{
		db: db, repl: repl, node: node, auth: auth, box: box, seed: cfg.Fleet.Replication.Bootstrap, log: log,
		jwtPath: filepath.Join(cfg.App.DataDir, "jwt.secret"),
	}
	if os.Getenv("PI_CONTROLLER_JWT_SECRET") != "" {
		s.jwtPath = "" // pinned by the environment on every node
	}
	if p := cfg.Database.Path; p != "" && p != ":memory:" {
		s.keyPath = filepath.Join(filepath.Dir(p), "secrets.key")
		// The first node needs the key to exist before it can share it.
		if _, err := services.NewSecretBox(s.keyPath); err != nil {
			return err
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
	return nil
}

func (s *sharedSecrets) tick() {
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
	enc, err := s.box.Open(sealed)
	if err != nil {
		return fmt.Errorf("open the fleet's shared secret: %w", err)
	}
	want, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		return err
	}
	have, rerr := os.ReadFile(path)
	if rerr == nil && string(have) == string(want) {
		return nil
	}
	if err := writeFileAtomic(path, want); err != nil {
		return err
	}
	if setting == settingSharedJWT && s.auth != nil {
		s.auth.SetSecret(want)
	}
	s.log.WithField("setting", setting).Info("Now using the fleet's shared secret")
	return nil
}

// writeFileAtomic replaces path with data, readable by the owner only.
func writeFileAtomic(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
