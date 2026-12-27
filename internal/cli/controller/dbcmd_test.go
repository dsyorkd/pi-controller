package controller

import (
	"net"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/config"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

func TestRepairRefusesWhileTheControllerIsListening(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer l.Close()
	cfg := &config.Config{}
	cfg.API.Host = "127.0.0.1"
	cfg.API.Port = l.Addr().(*net.TCPAddr).Port
	err = mayRepair(cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Nothing was changed")
}

func TestRepairRefusesOnAFleetNode(t *testing.T) {
	cfg := &config.Config{}
	cfg.Fleet.Replication.Enabled = true
	assert.ErrorContains(t, mayRepair(cfg), "fleet")
}

func TestRepairAllowedWhenNothingListens(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := l.Addr().(*net.TCPAddr).Port
	require.NoError(t, l.Close())
	cfg := &config.Config{}
	cfg.API.Host = "127.0.0.1"
	cfg.API.Port = port
	assert.NoError(t, mayRepair(cfg))
}

func TestPrintedFindingsNameNoValues(t *testing.T) {
	var out strings.Builder
	printFindings(&out, []storage.FKFinding{{Table: "nodes", Column: "cluster_id", Parent: "clusters", Count: 2, RowIDs: []int64{1, 2},
		Action: storage.FKSetNull, Repairable: true}})
	assert.Contains(t, out.String(), "nodes.cluster_id -> clusters: 2 row(s)")
	assert.Contains(t, out.String(), "empty cluster_id")
}
