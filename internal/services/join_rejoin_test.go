package services

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

func TestJoinAfterNodeWasRemoved(t *testing.T) {
	cfg := storage.DefaultConfig()
	cfg.Path = filepath.Join(t.TempDir(), "test.db")
	db, err := storage.New(cfg, logger.Default())
	require.NoError(t, err)
	defer db.Close()

	joins := NewJoinService(db, logger.Default())
	nodes := NewNodeService(db, logger.Default())
	join := func(name, mac string) *JoinResult {
		token, _, err := joins.CreateToken("", 0)
		require.NoError(t, err)
		res, err := joins.Join(JoinRequest{Token: token, Name: name, MACAddress: mac, IPAddress: "192.0.2.1"})
		require.NoError(t, err)
		return res
	}

	first := join("pi", "aa:bb:cc:dd:ee:01")
	require.NoError(t, nodes.Delete(first.Node.ID))

	// The same machine comes back, is removed again, and is then replaced by
	// different hardware under the same name.
	again := join("pi", "aa:bb:cc:dd:ee:01")
	require.NoError(t, nodes.Delete(again.Node.ID))
	join("pi", "aa:bb:cc:dd:ee:02")
}

func TestRegisterLocalIsIdempotentAndNeedsNoToken(t *testing.T) {
	cfg := storage.DefaultConfig()
	cfg.Path = filepath.Join(t.TempDir(), "test.db")
	db, err := storage.New(cfg, logger.Default())
	require.NoError(t, err)
	defer db.Close()

	joins := NewJoinService(db, logger.Default())
	req := JoinRequest{Name: "pi-03", MACAddress: "aa:bb:cc:dd:ee:03", IPAddress: "192.0.2.3"}

	first, err := joins.RegisterLocal(req)
	require.NoError(t, err)
	second, err := joins.RegisterLocal(req)
	require.NoError(t, err)

	// A restart is the same node with a rotated agent token, not a duplicate.
	require.Equal(t, first.Node.ID, second.Node.ID)
	require.NotEqual(t, first.AgentToken, second.AgentToken)

	_, err = joins.RegisterLocal(JoinRequest{Name: "bad name!", MACAddress: "x", IPAddress: "y"})
	require.Error(t, err)
}
