package fleet

import (
	"crypto/sha256"
	"fmt"
	"os"
	"strings"

	"github.com/dsyorkd/pi-controller/internal/config"
	"github.com/dsyorkd/pi-controller/internal/logger"
)

// StartFromConfig starts gossip as configured. It returns nil, nil when the
// fleet is not enabled. extraSeeds are tried in addition to the configured
// ones, for example the addresses of nodes already in the database.
func StartFromConfig(cfg *config.Config, name string, meta Meta, extraSeeds []string, log logger.Interface) (*Fleet, error) {
	if !cfg.Fleet.Enabled {
		return nil, nil
	}
	port := cfg.Fleet.Port
	if port == 0 {
		port = DefaultPort
	}
	var key []byte
	if cfg.Fleet.SecretFile != "" {
		raw, err := os.ReadFile(cfg.Fleet.SecretFile)
		if err != nil {
			return nil, fmt.Errorf("fleet: read secret_file: %w", err)
		}
		secret := strings.TrimSpace(string(raw))
		if secret == "" {
			return nil, fmt.Errorf("fleet: secret_file %s is empty", cfg.Fleet.SecretFile)
		}
		sum := sha256.Sum256([]byte(secret))
		key = sum[:]
	} else {
		log.Warn("Fleet gossip has no secret_file: anyone on the network can join the fleet's membership list")
	}
	f, err := Start(Config{Name: name, Port: port, AdvertiseAddr: cfg.Fleet.AdvertiseAddr, SecretKey: key, Meta: meta})
	if err != nil {
		return nil, err
	}
	seeds := append(append([]string{}, cfg.Fleet.Seeds...), extraSeeds...)
	if n, err := f.Join(seeds); err != nil {
		log.WithError(err).Info("Fleet: no other node answered yet; waiting to be found")
	} else if n > 0 {
		log.WithField("nodes", n).Info("Fleet: joined")
	}
	return f, nil
}
