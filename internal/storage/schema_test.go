package storage

import (
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm/schema"

	applogger "github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
)

// The schema comes from hand-written SQL while queries come from the models, so
// a column the migrations do not create only fails when the row is written.
func TestFreshDatabaseHasEveryModelColumn(t *testing.T) {
	db, err := New(&Config{Path: filepath.Join(t.TempDir(), "fresh.db"), LogLevel: "error"}, applogger.Default())
	require.NoError(t, err)
	defer db.Close()

	for _, model := range []interface{}{
		&models.Cluster{}, &models.Node{}, &models.GPIODevice{}, &models.GPIOReading{},
		&models.User{}, &models.JoinToken{}, &models.JoinRequest{}, &models.NetworkObject{}, &models.NodeAction{},
	} {
		parsed, err := schema.Parse(model, &sync.Map{}, db.DB().NamingStrategy)
		require.NoError(t, err)
		for _, column := range parsed.DBNames {
			assert.True(t, db.DB().Migrator().HasColumn(model, column), "%s has no column %s", parsed.Table, column)
		}
	}

	device := &models.GPIODevice{
		Name: "sensor", PinNumber: 2, DeviceType: models.GPIODeviceTypeI2C,
		Config: models.GPIOConfig{I2CAddress: 0x48, I2CBus: 1},
	}
	node := &models.Node{Name: "pi", IPAddress: "10.0.0.2", MACAddress: "02:00:00:00:00:01"}
	require.NoError(t, db.DB().Create(node).Error)
	device.NodeID = node.ID
	require.NoError(t, db.DB().Create(device).Error)

	var got models.GPIODevice
	require.NoError(t, db.DB().First(&got, device.ID).Error)
	assert.Equal(t, 0x48, got.Config.I2CAddress)
	assert.Equal(t, 1, got.Config.I2CBus)
}
