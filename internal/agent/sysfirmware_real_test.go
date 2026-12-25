package agent

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRealFirmwareWithFwupd reads real fwupd (PI_FW_REAL=1, in a throwaway container with fwupd and a running
// system bus and fwupd daemon). It only reads.
func TestRealFirmwareWithFwupd(t *testing.T) {
	if os.Getenv("PI_FW_REAL") != "1" {
		t.Skip("set PI_FW_REAL=1 in a container with fwupd running to run against the real tool")
	}
	if _, err := exec.LookPath("fwupdmgr"); err != nil {
		t.Skip("fwupdmgr is not installed")
	}
	r := collectFirmware(context.Background(), realSysEnv())
	t.Logf("%+v", r)
	require.True(t, r.FwupdInstalled)
	require.True(t, r.FwupdKnown, strings.Join(r.Warnings, ";"))
	assert.NotEmpty(t, r.Devices, "fwupd lists at least the CPU")
	for _, d := range r.Devices {
		assert.NotEmpty(t, d.Id)
	}
}
