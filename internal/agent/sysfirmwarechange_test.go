package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pb "github.com/dsyorkd/pi-controller/proto"
)

func fwReq(ch string, ack bool) *pb.SystemChange {
	return &pb.SystemChange{Kind: "firmware", FirmwareAction: "set_channel", FirmwareChannel: ch, AckRisk: ack}
}

const eepromDefaults = "# Raspberry Pi bootloader update settings\nFIRMWARE_RELEASE_STATUS=\"default\"  # the channel\n\nFIRMWARE_BACKUP_DIR=\"/var/backups\"\n"

func fwNode(t *testing.T, text string) sysEnv {
	t.Helper()
	e := fakeEnv(t, []string{rpiEepromUpdate}, nil)
	if text != "" {
		writeFile(t, e.fs.root, "etc/default/rpi-eeprom-update", text)
	}
	return e
}

func TestTheChannelLineIsFoundOnlyWhenItIsSetOnce(t *testing.T) {
	v, i, only := eepromChannelLine(eepromDefaults)
	assert.Equal(t, "default", v)
	assert.Equal(t, 1, i)
	assert.True(t, only)
	_, _, only = eepromChannelLine("#FIRMWARE_RELEASE_STATUS=latest\n")
	assert.False(t, only, "a commented line is not a setting")
	_, _, only = eepromChannelLine("FIRMWARE_RELEASE_STATUS=default\nFIRMWARE_RELEASE_STATUS=latest\n")
	assert.False(t, only, "twice is not edited")
	v, _, only = eepromChannelLine("FIRMWARE_RELEASE_STATUS=latest\r\n")
	assert.True(t, only)
	assert.Equal(t, "latest", v)
}

func TestRefusedFirmwareChannelChanges(t *testing.T) {
	ctx := context.Background()
	for _, bad := range []*pb.SystemChange{
		{Kind: "firmware", FirmwareAction: "stage", FirmwareChannel: "latest"},
		{Kind: "firmware", FirmwareAction: "set_channel", FirmwareChannel: "beta"},
		{Kind: "firmware", FirmwareAction: "set_channel", FirmwareChannel: `latest"; rm -rf /`},
		{Kind: "firmware"},
	} {
		_, err := firmwareChange{}.plan(ctx, fwNode(t, eepromDefaults), bad)
		assert.Error(t, err)
	}
	for _, c := range []struct {
		e    sysEnv
		req  *pb.SystemChange
		want string
	}{
		{fwNode(t, eepromDefaults), fwReq("default", false), "already default"},
		{fwNode(t, ""), fwReq("latest", true), "could not be read"},
		{fwNode(t, "FIRMWARE_RELEASE_STATUS=a\nFIRMWARE_RELEASE_STATUS=b\n"), fwReq("latest", true), "exactly once"},
		{fakeEnv(t, nil, nil), fwReq("latest", true), "not installed"},
	} {
		p, err := firmwareChange{}.plan(ctx, c.e, c.req)
		require.NoError(t, err)
		assert.Contains(t, p.Refused, c.want)
		assert.False(t, p.NeedsAck, "a refused plan asks for no tick")
	}
}

func TestTheLatestChannelNeedsTheTickAndAnUnconfirmedChangeIsPutBack(t *testing.T) {
	e := fwNode(t, eepromDefaults)
	path := filepath.Join(e.fs.root, "etc/default/rpi-eeprom-update")
	req := fwReq("latest", false)
	p, err := firmwareChange{}.plan(context.Background(), e, req)
	require.NoError(t, err)
	assert.Empty(t, p.Refused)
	assert.True(t, p.NeedsAck)
	assert.Contains(t, strings.Join(p.Warnings, " "), "less tested")
	assert.Contains(t, strings.Join(p.Warnings, " "), "Nothing is installed or flashed")
	c := newChanges(t)
	_, err = c.apply(context.Background(), e, req, 1)
	require.Error(t, err, "no tick, no change")
	b, _ := os.ReadFile(path)
	assert.Equal(t, eepromDefaults, string(b))

	req.AckRisk = true
	ch, err := c.apply(context.Background(), e, req, 1)
	require.NoError(t, err)
	b, _ = os.ReadFile(path)
	assert.Contains(t, string(b), "FIRMWARE_RELEASE_STATUS=\"latest\"\n", "only the one line changes")
	assert.Contains(t, string(b), "FIRMWARE_BACKUP_DIR=\"/var/backups\"")
	assert.Contains(t, string(b), "# Raspberry Pi bootloader update settings")
	require.NoError(t, firmwareChange{}.verify(context.Background(), e, req))
	require.Eventually(t, func() bool { g, _ := c.get(e, ch.ChangeId); return g != nil && g.State == changeReverted }, 10*time.Second, 20*time.Millisecond)
	b, _ = os.ReadFile(path)
	assert.Equal(t, eepromDefaults, string(b), "the file is exactly as it was")
}

func TestTheDefaultChannelNeedsNoTick(t *testing.T) {
	e := fwNode(t, "FIRMWARE_RELEASE_STATUS=latest\r\nOTHER=1\r\n")
	req := fwReq("default", false)
	p, err := firmwareChange{}.plan(context.Background(), e, req)
	require.NoError(t, err)
	assert.False(t, p.NeedsAck)
	c := newChanges(t)
	_, err = c.apply(context.Background(), e, req, 60)
	require.NoError(t, err)
	b, _ := os.ReadFile(filepath.Join(e.fs.root, "etc/default/rpi-eeprom-update"))
	assert.Equal(t, "FIRMWARE_RELEASE_STATUS=\"default\"\r\nOTHER=1\r\n", string(b), "line endings stay")
}

func TestFirmwareVerifyFailsWhenTheFileSaysAnotherChannel(t *testing.T) {
	e := fwNode(t, eepromDefaults)
	assert.Error(t, firmwareChange{}.verify(context.Background(), e, fwReq("latest", true)))
	assert.NoError(t, firmwareChange{}.verify(context.Background(), e, fwReq("default", false)))
}
