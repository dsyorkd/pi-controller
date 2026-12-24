package controller

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/config"
)

func TestRootLimitsAddTheConfiguredAndTheFleetDomain(t *testing.T) {
	cfg := &config.Config{}
	cfg.Fleet.CAExtraDomains = []string{"home.example.com"}
	cfg.Fleet.CAExtraRanges = []string{"203.0.113.0/24"}
	k, err := rootLimits(cfg, "fleet.lab")
	require.NoError(t, err)
	assert.Contains(t, k.DNS, "home.example.com")
	assert.Contains(t, k.DNS, "fleet.lab", "the fleet's own DNS domain is allowed when one is set")
	assert.Contains(t, k.DNS, "local")
	var found bool
	for _, n := range k.IPs {
		found = found || n.String() == "203.0.113.0/24"
	}
	assert.True(t, found)

	cfg.Fleet.CAExtraRanges = []string{"0.0.0.0/0"}
	_, err = rootLimits(cfg, "")
	assert.Error(t, err, "lifting the limit altogether is refused")
}
