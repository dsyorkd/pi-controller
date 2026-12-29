package testing

import (
	"database/sql/driver"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

// TestDB holds test database connection and mock
type TestDB struct {
	DB   *gorm.DB
	Mock sqlmock.Sqlmock
}

// SetupTestDB creates a test database instance with mocking capabilities
func SetupTestDB(t *testing.T) *TestDB {
	_, mock, err := sqlmock.New()
	require.NoError(t, err)

	gormDB, err := gorm.Open(storage.SQLite(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)

	return &TestDB{
		DB:   gormDB,
		Mock: mock,
	}
}

// SetupTestDBFile creates a real SQLite test database file
func SetupTestDBFile(t *testing.T) (*gorm.DB, func()) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")

	db, err := gorm.Open(storage.SQLite(dbPath), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)

	// Run migrations
	err = db.AutoMigrate(
		&models.Cluster{},
		&models.Node{},
		&models.GPIODevice{},
		&models.GPIOReading{},
		&models.User{},
		&models.JoinToken{},
		&models.JoinRequest{},
		&models.Session{},
	)
	require.NoError(t, err)

	cleanup := func() {
		sqlDB, _ := db.DB()
		if sqlDB != nil {
			sqlDB.Close()
		}
		os.RemoveAll(tmpDir)
	}

	return db, cleanup
}

// CloseTestDB closes the test database and verifies mock expectations
func (tdb *TestDB) Close(t *testing.T) {
	sqlDB, err := tdb.DB.DB()
	require.NoError(t, err)
	sqlDB.Close()
	require.NoError(t, tdb.Mock.ExpectationsWereMet())
}

// AnyTime is a mock argument matcher for any time value
type AnyTime struct{}

// Match satisfies sqlmock.Argument interface
func (a AnyTime) Match(v driver.Value) bool {
	_, ok := v.(time.Time)
	return ok
}

// CreateTestCluster creates a test cluster for testing purposes
func CreateTestCluster(t *testing.T) *models.Cluster {
	return &models.Cluster{
		ID:          1,
		Name:        "test-cluster",
		Description: "Test cluster for unit tests",
		Status:      models.ClusterStatusActive,
		CreatedAt:   time.Now(),
		UpdatedAt:   time.Now(),
	}
}

// CreateTestNode creates a test node for testing purposes
func CreateTestNode(t *testing.T, clusterID uint) *models.Node {
	return &models.Node{
		ID:        1,
		Name:      "test-node",
		IPAddress: "192.168.1.100",
		Status:    models.NodeStatusReady,
		ClusterID: &clusterID,
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
	}
}

// CreateTestGPIODevice creates a test GPIO device for testing purposes
func CreateTestGPIODevice(t *testing.T, nodeID uint) *models.GPIODevice {
	return &models.GPIODevice{
		ID:          1,
		Name:        "test-gpio",
		Description: "Test GPIO device",
		PinNumber:   18,
		Direction:   models.GPIODirectionOutput,
		PullMode:    models.GPIOPullNone,
		Value:       0,
		DeviceType:  models.GPIODeviceTypeDigital,
		Status:      models.GPIOStatusActive,
		NodeID:      nodeID,
		CreatedAt:   time.Now(),
		UpdatedAt:   time.Now(),
	}
}

// CreateTestGPIOReading creates a test GPIO reading for testing purposes
func CreateTestGPIOReading(t *testing.T, deviceID uint) *models.GPIOReading {
	return &models.GPIOReading{
		ID:        1,
		DeviceID:  deviceID,
		Value:     1.0,
		Timestamp: time.Now(),
	}
}

// TestConfig returns a test configuration
type TestConfig struct {
	DatabasePath string
	APIPort      int
	GRPCPort     int
	WSPort       int
	MockGPIO     bool
}

// DefaultTestConfig returns a default test configuration
func DefaultTestConfig() *TestConfig {
	return &TestConfig{
		DatabasePath: ":memory:",
		APIPort:      0, // Random available port
		GRPCPort:     0, // Random available port
		WSPort:       0, // Random available port
		MockGPIO:     true,
	}
}

// AssertStatusCode is a helper for asserting HTTP status codes
func AssertStatusCode(t *testing.T, expected, actual int) {
	if expected != actual {
		t.Errorf("Expected status code %d, got %d", expected, actual)
	}
}

// AssertNoError is a helper for asserting no error occurred
func AssertNoError(t *testing.T, err error) {
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
}

// AssertError is a helper for asserting an error occurred
func AssertError(t *testing.T, err error) {
	if err == nil {
		t.Fatal("Expected error but got nil")
	}
}

// GPIOTestPins defines safe test pins that can be used in tests
var GPIOTestPins = []int{18, 19, 20, 21, 22, 23, 24, 25}

// IsTestEnvironment returns true if running in test environment
func IsTestEnvironment() bool {
	return os.Getenv("GO_TEST") != "" || os.Getenv("CI") != ""
}

// FreeGossipPort is a port that nothing holds for TCP or UDP right now, for a gossip node that has to be told its port
// before it starts (a node started with port 0 picks one itself and keeps it, which is better where a test can do
// that). Another process may take it before the node does, so start through WithFreePort.
func FreeGossipPort(t *testing.T) int {
	t.Helper()
	for range 50 {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		port := l.Addr().(*net.TCPAddr).Port
		u, uerr := net.ListenPacket("udp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		_ = l.Close()
		if uerr == nil {
			_ = u.Close()
			return port
		}
	}
	require.FailNow(t, "no port free for both TCP and UDP")
	return 0
}

// WithFreePort starts something on a free gossip port, on a new port when another process took the one it had been
// given before it could start.
func WithFreePort[T any](t *testing.T, start func(port int) (T, error)) T {
	t.Helper()
	var last error
	for range 5 {
		v, err := start(FreeGossipPort(t))
		if err == nil {
			return v
		}
		last = err
	}
	require.FailNow(t, "could not start on a free port five times in a row", "%v", last)
	var zero T
	return zero
}
