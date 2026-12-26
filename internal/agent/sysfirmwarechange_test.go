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

func TestTheLatestChannelSaysWhetherTheUpdateServiceWouldStageAndFlash(t *testing.T) {
	ctx := context.Background()
	mk := func(enabled string) sysEnv {
		e := fakeEnv(t, []string{rpiEepromUpdate, "systemctl"}, map[string]string{"systemctl is-enabled " + eepromService: enabled})
		writeFile(t, e.fs.root, "etc/default/rpi-eeprom-update", eepromDefaults)
		return e
	}
	p, err := firmwareChange{}.plan(ctx, mk("enabled\n"), fwReq("latest", false))
	require.NoError(t, err)
	w := strings.Join(p.Warnings, " ")
	assert.Contains(t, w, "service on this node is enabled")
	assert.Contains(t, w, "flashed at the next restart")
	assert.Contains(t, w, "does not start")
	assert.True(t, p.NeedsAck)

	p, _ = firmwareChange{}.plan(ctx, mk("disabled\n"), fwReq("latest", false))
	assert.Contains(t, strings.Join(p.Warnings, " "), "is not enabled on this node")
	assert.NotContains(t, strings.Join(p.Warnings, " "), "does not start")

	// systemctl missing: not known, so the warning assumes the worse case
	e := fwNode(t, eepromDefaults)
	p, _ = firmwareChange{}.plan(ctx, e, fwReq("latest", false))
	assert.Contains(t, strings.Join(p.Warnings, " "), "assumed to be enabled")
}

func TestANodeThatBootsFromTheNetworkIsNotOfferedTheLatestChannel(t *testing.T) {
	ctx := context.Background()
	e := fwNode(t, "FIRMWARE_RELEASE_STATUS=default\n")
	writeFile(t, e.fs.root, "proc/cmdline", "console=tty1 root=/dev/nfs nfsroot=10.0.0.2:/srv\n")
	p, err := firmwareChange{}.plan(ctx, e, fwReq("latest", true))
	require.NoError(t, err)
	assert.Contains(t, p.Refused, "boots from the network")
	assert.False(t, p.NeedsAck)
	_, err = newChanges(t).apply(ctx, e, fwReq("latest", true), 60)
	assert.Error(t, err, "the node refuses whatever the page sends")

	// going back to the default channel is the safe direction and stays possible
	e2 := fwNode(t, "FIRMWARE_RELEASE_STATUS=latest\n")
	writeFile(t, e2.fs.root, "proc/cmdline", "root=/dev/nfs nfsroot=10.0.0.2:/srv\n")
	p, _ = firmwareChange{}.plan(ctx, e2, fwReq("default", false))
	assert.Empty(t, p.Refused)
}
