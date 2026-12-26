package integration

import (
	"os"
	"testing"

	"github.com/dsyorkd/pi-controller/internal/sealed/sealedtest"
)

// TestMain runs the tests with sealing on when PI_TEST_SEAL=1.
func TestMain(m *testing.M) { os.Exit(sealedtest.Run(m)) }
