package fleet

import (
	"fmt"
	"time"

	"github.com/dsyorkd/pi-controller/internal/config"
	"github.com/dsyorkd/pi-controller/internal/fleetsecret"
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
	var others [][]byte
	if cfg.Fleet.SecretFile != "" {
		keys, warnings, err := fleetsecret.LoadKeyset(cfg.Fleet.SecretFile)
		if err != nil {
			return nil, fmt.Errorf("fleet: %w", err)
		}
		for _, w := range warnings {
			log.Warn(w)
		}
		key = fleetsecret.GossipKey(keys.Current().Secret)
		for _, old := range keys.Older() {
			others = append(others, fleetsecret.GossipKey(old))
		}
	} else {
		log.Warn("Fleet gossip has no secret_file: anyone on the network can join the fleet's membership list")
	}
	f, err := Start(Config{Name: name, Port: port, AdvertiseAddr: cfg.Fleet.AdvertiseAddr, SecretKey: key, OtherKeys: others, Meta: meta})
	if err != nil {
		return nil, err
	}
	seeds := append(append([]string{}, cfg.Fleet.Seeds...), extraSeeds...)
	if n, err := f.Join(seeds); err != nil {
		log.WithError(err).Info("Fleet: no other node answered yet; waiting to be found")
	} else if n > 0 {
		log.WithField("nodes", n).Info("Fleet: joined")
	}
	f.Rejoin(seeds, rejoinEvery)
	return f, nil
}

// rejoinEvery is how often a node that is alone tries its seeds again.
const rejoinEvery = 10 * time.Second
