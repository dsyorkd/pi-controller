package controller

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/config"
)

func TestTheGossipNameIsTheMembersIDInTheGroupAndOtherwiseTheHostName(t *testing.T) {
	cfg := &config.Config{}
	host, err := os.Hostname()
	require.NoError(t, err)
	got, err := gossipName(cfg)
	require.NoError(t, err)
	assert.Equal(t, host, got, "without an id the host name is used, as the group does")

	cfg.Fleet.Replication.NodeID = "pi-a"
	got, err = gossipName(cfg)
	require.NoError(t, err)
	assert.Equal(t, "pi-a", got, "a configured id is used in gossip too, so gossip and the group agree on who is who")
}
