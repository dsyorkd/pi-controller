package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pb "github.com/dsyorkd/pi-controller/proto"
)

const (
	stagedPending = "*** PREPARING EEPROM UPDATES ***\n\nEEPROM updates pending. Please reboot to apply the update.\n"
	eepromHelp    = "Options:\n   -a Automatically install\n   -A Specify which type of EEPROM to automatically update\n   -r Removes temporary EEPROM update files\n"
)

// stageNode is a Raspberry Pi 5 with the tool's behaviour from its source: the status block, -b, -h, -A staging
// (a pieeprom.upd in the boot partition) and -r (taking it away).
type stageNode struct {
	sysEnv
	mu     sync.Mutex
	cmds   []string
	status string // what the bare tool prints
	exit   int
	staged string // what the staging run prints
	flash  bool   // the staging run flashes at once, as the tool does on a Pi 5 without RPI_EEPROM_IMMEDIATE_UPDATE=0
}

func newStageNode(t *testing.T, bins ...string) *stageNode {
	n := &stageNode{status: eepromOut, exit: 1, staged: stagedPending}
	n.sysEnv = fakeEnv(t, append([]string{rpiEepromUpdate, "vcgencmd", "env"}, bins...), nil)
	writeFile(t, n.fs.root, "proc/device-tree/model", "Raspberry Pi 5 Model B Rev 1.0\x00")
	writeFile(t, n.fs.root, "boot/firmware/config.txt", "")
	n.run = n.fake
	return n
}

func (n *stageNode) boot(f string) string { return filepath.Join(n.fs.root, "boot/firmware", f) }

func (n *stageNode) fake(_ context.Context, name string, args ...string) ([]byte, error) {
	key := strings.Join(append([]string{name}, args...), " ")
	n.mu.Lock()
	defer n.mu.Unlock()
	n.cmds = append(n.cmds, key)
	switch key {
	case "vcgencmd get_throttled":
		return []byte("throttled=0x0\n"), nil
	case "rpi-eeprom-update":
		if n.exit != 0 {
			return []byte(n.status), exitStatusErr(n.exit)
		}
		return []byte(n.status), nil
	case "rpi-eeprom-update -b":
		return []byte("/boot/firmware\n"), nil
	case "rpi-eeprom-update -h":
		return []byte(eepromHelp), nil
	case "rpi-eeprom-update -r":
		_ = os.Remove(n.boot("pieeprom.upd"))
		return []byte("Removing temporary files from previous EEPROM update\n"), nil
	case "env RPI_EEPROM_IMMEDIATE_UPDATE=0 rpi-eeprom-update -A bootloader":
		if n.flash {
			return []byte("UPDATING bootloader.\nUPDATE SUCCESSFUL\n"), nil
		}
		_ = os.WriteFile(n.boot("pieeprom.upd"), []byte("image"), 0o600)
		return []byte(n.staged), nil
	}
	return nil, errors.New("not faked: " + key)
}

func (n *stageNode) ran(cmd string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, c := range n.cmds {
		if c == cmd {
			return true
		}
	}
	return false
}

const stageCmd = "env RPI_EEPROM_IMMEDIATE_UPDATE=0 rpi-eeprom-update -A bootloader"

func stageReq(action string, ack bool) *pb.SystemChange {
	return &pb.SystemChange{Kind: "firmware", FirmwareAction: action, AckRisk: ack}
}

func TestStagingAnUpdateNeedsTheTickAndNeverFlashesOrRestarts(t *testing.T) {
	ctx := context.Background()
	n := newStageNode(t)
	p, err := firmwareChange{}.plan(ctx, n.sysEnv, stageReq("stage", false))
	require.NoError(t, err)
	assert.Empty(t, p.Refused)
	assert.True(t, p.NeedsAck)
	w := strings.Join(p.Warnings, " ")
	assert.Contains(t, w, "next boot")
	assert.Contains(t, w, "cannot be undone from here")
	assert.Contains(t, w, "recovery SD card")
	assert.Contains(t, w, "cancelled from this page")
	assert.Contains(t, p.Before, "2024")
	assert.Contains(t, p.After, "2024")

	c := newChanges(t)
	_, err = c.apply(ctx, n.sysEnv, stageReq("stage", false), 60)
	require.Error(t, err, "no tick, no staging")
	assert.False(t, n.ran(stageCmd))

	ch, err := c.apply(ctx, n.sysEnv, stageReq("stage", true), 60)
	require.NoError(t, err)
	assert.True(t, n.ran(stageCmd), "the updater is told not to flash at once")
	assert.FileExists(t, n.boot("pieeprom.upd"))
	require.NoError(t, firmwareChange{}.verify(ctx, n.sysEnv, stageReq("stage", true)))
	for _, cmd := range n.cmds {
		assert.NotContains(t, cmd, "reboot", "a node is never restarted from here")
	}
	_, err = c.confirm(n.sysEnv, ch.ChangeId)
	require.NoError(t, err)
	assert.FileExists(t, n.boot("pieeprom.upd"), "a confirmed update stays staged")
}

func TestAnUnconfirmedStagedUpdateIsTakenAwayAgain(t *testing.T) {
	n := newStageNode(t)
	c := newChanges(t)
	ch, err := c.apply(context.Background(), n.sysEnv, stageReq("stage", true), 1)
	require.NoError(t, err)
	require.Eventually(t, func() bool { g, _ := c.get(n.sysEnv, ch.ChangeId); return g != nil && g.State == changeReverted }, 10*time.Second, 20*time.Millisecond)
	assert.NoFileExists(t, n.boot("pieeprom.upd"))
	assert.True(t, n.ran("rpi-eeprom-update -r"))
}

func TestAnUpdaterThatFlashesAtOnceOrDoesNotSayPendingIsAnError(t *testing.T) {
	ctx := context.Background()
	n := newStageNode(t)
	n.flash = true
	_, err := newChanges(t).apply(ctx, n.sysEnv, stageReq("stage", true), 60)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "flashed the bootloader at once")

	n = newStageNode(t)
	n.staged = "something else\n"
	_, err = newChanges(t).apply(ctx, n.sysEnv, stageReq("stage", true), 60)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "did not say that the update is pending")
}

func TestStagingIsRefusedWhateverThePageSends(t *testing.T) {
	ctx := context.Background()
	for name, c := range map[string]struct {
		mod  func(t *testing.T, n *stageNode)
		want string
	}{
		"no tool":    {func(t *testing.T, n *stageNode) { n.has = func(b string) bool { return b != rpiEepromUpdate } }, "not installed"},
		"unreadable": {func(t *testing.T, n *stageNode) { n.status, n.exit = "something else\n", 2 }, "could not be read"},
		"frozen":     {func(t *testing.T, n *stageNode) { n.exit = 3 }, "frozen"},
		"up to date": {func(t *testing.T, n *stageNode) {
			n.status, n.exit = strings.Replace(eepromOut, "update available", "up to date", 1), 0
		}, "nothing to stage"},
		"older offered": {func(t *testing.T, n *stageNode) {
			n.status = strings.Replace(eepromOut, "(1733140800)", "(1700000000)", 1)
		}, "not newer"},
		"already staged": {func(t *testing.T, n *stageNode) { writeFile(t, n.fs.root, "boot/firmware/pieeprom.upd", "x") }, "already staged"},
		"under-voltage":  {func(t *testing.T, n *stageNode) { n.has = func(b string) bool { return b != "vcgencmd" } }, "power supply could not be checked"},
		"network boot": {func(t *testing.T, n *stageNode) {
			writeFile(t, n.fs.root, "proc/cmdline", "root=/dev/nfs nfsroot=10.0.0.2:/srv\n")
		}, "boots from the network"},
		"staged boot": {func(t *testing.T, n *stageNode) {
			writeFile(t, n.fs.root, "var/lib/pi-agent/piconfig.json", `{"staged":true}`)
		}, "only one staged change"},
		"flash at once": {func(t *testing.T, n *stageNode) {
			writeFile(t, n.fs.root, "etc/default/rpi-eeprom-update", "RPI_EEPROM_IMMEDIATE_UPDATE=1\n")
		}, "flash at once"},
		"no -A": {func(t *testing.T, n *stageNode) {
			n.run = func(c context.Context, nm string, a ...string) ([]byte, error) {
				if nm == rpiEepromUpdate && len(a) == 1 && a[0] == "-h" {
					return []byte("Options:\n   -a\n"), nil
				}
				return n.fake(c, nm, a...)
			}
		}, "no -A option"},
	} {
		n := newStageNode(t)
		c.mod(t, n)
		p, err := firmwareChange{}.plan(ctx, n.sysEnv, stageReq("stage", true))
		require.NoError(t, err, name)
		assert.Contains(t, p.Refused, c.want, name)
		assert.False(t, p.NeedsAck, name)
		_, err = newChanges(t).apply(ctx, n.sysEnv, stageReq("stage", true), 60)
		assert.Error(t, err, name)
		assert.False(t, n.ran(stageCmd), name+": the updater is never run")
	}
}

func TestAPiThatHasDippedInPowerIsNotStagedAndABadRequestIsRejected(t *testing.T) {
	ctx := context.Background()
	n := newStageNode(t)
	n.run = func(c context.Context, nm string, a ...string) ([]byte, error) {
		if nm == "vcgencmd" {
			return []byte("throttled=0x50005\n"), nil
		}
		return n.fake(c, nm, a...)
	}
	p, _ := firmwareChange{}.plan(ctx, n.sysEnv, stageReq("stage", true))
	assert.Contains(t, p.Refused, "under-voltage")
	for _, bad := range []*pb.SystemChange{{Kind: "firmware", FirmwareAction: "stage", FirmwareChannel: "latest"}, {Kind: "firmware", FirmwareAction: "cancel", FirmwareChannel: "default"}} {
		_, err := firmwareChange{}.plan(ctx, n.sysEnv, bad)
		assert.Error(t, err)
	}
}

func TestACancelTakesAStagedUpdateAwayAndNeedsNoTick(t *testing.T) {
	ctx := context.Background()
	n := newStageNode(t)
	p, err := firmwareChange{}.plan(ctx, n.sysEnv, stageReq("cancel", false))
	require.NoError(t, err)
	assert.Contains(t, p.Refused, "no bootloader update is staged")

	writeFile(t, n.fs.root, "boot/firmware/pieeprom.upd", "x")
	p, err = firmwareChange{}.plan(ctx, n.sysEnv, stageReq("cancel", false))
	require.NoError(t, err)
	assert.Empty(t, p.Refused)
	assert.False(t, p.NeedsAck)
	_, err = newChanges(t).apply(ctx, n.sysEnv, stageReq("cancel", false), 60)
	require.NoError(t, err)
	assert.NoFileExists(t, n.boot("pieeprom.upd"))
	require.NoError(t, firmwareChange{}.verify(ctx, n.sysEnv, stageReq("cancel", false)))
	assert.Error(t, firmwareChange{}.verify(ctx, n.sysEnv, stageReq("stage", true)))
}

func TestTheViewShowsAStagedUpdateAndALetItFlashAtOnceSetting(t *testing.T) {
	ctx := context.Background()
	n := newStageNode(t)
	assert.False(t, collectPiBootloader(ctx, n.sysEnv).Staged)
	writeFile(t, n.fs.root, "boot/firmware/recovery.bin", "x")
	writeFile(t, n.fs.root, "etc/default/rpi-eeprom-update", "RPI_EEPROM_IMMEDIATE_UPDATE=1\n")
	bl := collectPiBootloader(ctx, n.sysEnv)
	assert.True(t, bl.Staged)
	assert.True(t, bl.ImmediateUpdate)
	assert.False(t, n.ran("rpi-eeprom-update -b"), "reading the firmware does not start another program to find the boot folder")

	// when -b does not answer the two usual places are looked at
	m := newStageNode(t)
	writeFile(t, m.fs.root, "boot/pieeprom.upd", "x")
	m.run = func(c context.Context, nm string, a ...string) ([]byte, error) {
		if nm == rpiEepromUpdate && len(a) == 1 && a[0] == "-b" {
			return nil, errors.New("exit status 1")
		}
		return m.fake(c, nm, a...)
	}
	assert.True(t, eepromStaged(ctx, m.sysEnv))
}

func TestOnlyTheLastActiveImmediateUpdateLineCounts(t *testing.T) {
	for text, want := range map[string]bool{
		"":                                         false,
		"RPI_EEPROM_IMMEDIATE_UPDATE=0\n":          false,
		"RPI_EEPROM_IMMEDIATE_UPDATE=1\n":          true,
		"RPI_EEPROM_IMMEDIATE_UPDATE=\"1\"\n":      true,
		"#RPI_EEPROM_IMMEDIATE_UPDATE=1\n":         false,
		"export RPI_EEPROM_IMMEDIATE_UPDATE=1\r\n": true,
		"RPI_EEPROM_IMMEDIATE_UPDATE=1\nRPI_EEPROM_IMMEDIATE_UPDATE=0\n": false,
		"RPI_EEPROM_IMMEDIATE_UPDATE=\n":                                 true,
	} {
		assert.Equal(t, want, eepromImmediateUpdate(text), text)
	}
}

func TestAStagedBootloaderUpdateBlocksAKernelLineAndAConfigTxtChange(t *testing.T) {
	l := newPiLab(t, rpiEepromUpdate)
	writeFile(t, l.fs.root, "boot/firmware/pieeprom.upd", "x")
	_, err := act(t, l, stage("loglevel", "3"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "bootloader update is staged")
	_, err = cfgAct(t, l, "stage", "i2c", "on")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "bootloader update is staged")
	assert.False(t, loadPiCfgState(l.sysEnv).Staged, "nothing was staged")
}
