package services

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/storage"
	testutils "github.com/dsyorkd/pi-controller/internal/testing"
)

// A device without a node id used to be accepted when some node existed: the
// existence check passed on a node that was not the one asked for, and the
// device was stored with node id 0, pointing at no node.
func TestCreateGPIODeviceNeedsARealNode(t *testing.T) {
	db, cleanup := testutils.SetupTestDBFile(t)
	t.Cleanup(cleanup)
	log := logger.Default()
	require.NoError(t, db.Create(&models.Node{Name: "n1", IPAddress: "10.0.0.1"}).Error)
	svc := NewGPIOService(storage.NewForTestWithDB(db, log), log)

	for _, nodeID := range []uint{0, 9999} {
		_, err := svc.Create(CreateGPIODeviceRequest{Name: "led", NodeID: nodeID, PinNumber: 4, Direction: "output"})
		require.Error(t, err, "node id %d", nodeID)
		assert.True(t, IsNotFound(err) || IsInvalidInput(err), "node id %d: %v", nodeID, err)
	}
	var n int64
	require.NoError(t, db.Model(&models.GPIODevice{}).Count(&n).Error)
	assert.Zero(t, n, "no device may be stored without a real node")
}
