package agent

import (
	"context"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The text rpi-eeprom-update prints (from its source): the bootloader block, then the USB chip's.
const eepromOut = `BOOTLOADER: update available
   CURRENT: Thu 11 Apr 2024 13:31:46 UTC (1712842306)
    LATEST: Mon 02 Dec 2024 12:00:00 UTC (1733140800)
   RELEASE: default (/usr/lib/firmware/raspberrypi/bootloader-2712/default)
            Use raspi-config to change the release.

  VL805_FW: Dedicated VL805 EEPROM
     VL805: up to date
   CURRENT: 000138c0
    LATEST: 000138c0
`

func TestTheBootloaderStatusIsReadAndTheUsbChipBlockIsIgnored(t *testing.T) {
	p := parseEepromStatus([]byte(eepromOut), 1)
	assert.True(t, p.Known)
	assert.True(t, p.UpdateAvailable)
	assert.EqualValues(t, 1712842306, p.CurrentEpoch)
	assert.EqualValues(t, 1733140800, p.LatestEpoch)
	assert.Equal(t, "default", p.Release)
	assert.False(t, p.Frozen)
	assert.Contains(t, p.Current, "2024")

	up := parseEepromStatus([]byte(strings.Replace(eepromOut, "update available", "up to date", 1)), 0)
	assert.False(t, up.UpdateAvailable)
	assert.True(t, parseEepromStatus([]byte(eepromOut), 3).Frozen)
	junk := parseEepromStatus([]byte("rpi-eeprom-update: something else\n"), 2)
	assert.False(t, junk.Known)
	assert.NotEmpty(t, junk.Detail)
}

func piFirmwareEnv(t *testing.T, eeprom string, err error) sysEnv {
	e := fakeEnv(t, []string{"rpi-eeprom-update", "vcgencmd"}, nil)
	e.run = func(_ context.Context, name string, _ ...string) ([]byte, error) {
		switch name {
		case "rpi-eeprom-update":
			return []byte(eeprom), err
		case "vcgencmd":
			return []byte("throttled=0x50005\n"), nil
		}
		return nil, os.ErrNotExist
	}
	writeFile(t, e.fs.root, "proc/device-tree/model", "Raspberry Pi 5 Model B Rev 1.0\x00")
	return e
}

func TestARaspberryPiShowsItsBootloaderAndWhetherThePowerHasDipped(t *testing.T) {
	r := collectFirmware(context.Background(), piFirmwareEnv(t, eepromOut, exitStatusErr(1)))
	assert.Equal(t, "raspberry-pi", r.Platform)
	assert.Equal(t, "Raspberry Pi 5 Model B Rev 1.0", r.Model)
	require.NotNil(t, r.Pi)
	assert.True(t, r.Pi.UpdateAvailable)
	assert.True(t, r.ThrottleKnown)
	assert.True(t, r.UnderVoltageNow)
	assert.True(t, r.UnderVoltageSeen)
}

func TestAPiWithoutTheToolOrWithoutAnAnswerIsSaidSo(t *testing.T) {
	e := fakeEnv(t, nil, nil)
	writeFile(t, e.fs.root, "proc/device-tree/model", "Raspberry Pi 4 Model B\x00")
	r := collectFirmware(context.Background(), e)
	assert.False(t, r.Pi.Installed)
	assert.Contains(t, strings.Join(r.Warnings, " "), "rpi-eeprom-update is not installed")

	r = collectFirmware(context.Background(), piFirmwareEnv(t, "", exitStatusErr(2)))
	assert.True(t, r.Pi.Installed)
	assert.False(t, r.Pi.Known)
	assert.Contains(t, r.Pi.Detail, "did not answer")
}

func TestAnX86BoardShowsItsBiosFromDmiAndWhetherItBootedUefi(t *testing.T) {
	e := fakeEnv(t, nil, nil)
	for k, v := range map[string]string{"bios_vendor": "American Megatrends", "bios_version": "F.42", "bios_date": "03/04/2024", "sys_vendor": "HP", "product_name": "EliteDesk 800"} {
		writeFile(t, e.fs.root, "sys/class/dmi/id/"+k, v+"\n")
	}
	assert.Equal(t, "x86-bios", collectFirmware(context.Background(), e).Platform)
	require.NoError(t, os.MkdirAll(e.fs.root+"/sys/firmware/efi", 0o755))
	r := collectFirmware(context.Background(), e)
	assert.Equal(t, "x86-uefi", r.Platform)
	assert.Equal(t, "F.42", r.BiosVersion)
	assert.Equal(t, "EliteDesk 800", r.Model)
	assert.True(t, r.Efi)
}

const fwupdDevices = `{"Devices":[{"Name":"System Firmware","DeviceId":"abc123","Version":"F.42","Vendor":"HP","Flags":["internal","updatable"]},{"Name":"Samsung SSD","DeviceId":"def456","Version":"4B2QEXM7","Vendor":"Samsung","Flags":["internal"]}]}`
const fwupdUpdates = `{"Devices":[{"Name":"System Firmware","DeviceId":"abc123","Version":"F.42","Releases":[{"Version":"F.50","Summary":"Security update"}]}]}`

func fwupdEnv(t *testing.T, devices, updates string, updatesErr error) sysEnv {
	e := fakeEnv(t, []string{"fwupdmgr"}, nil)
	e.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "fwupdmgr" && len(args) > 0 {
			switch args[0] {
			case "get-devices":
				return []byte(devices), nil
			case "get-updates":
				return []byte(updates), updatesErr
			}
		}
		return nil, os.ErrNotExist
	}
	return e
}

func TestFwupdDevicesAndTheUpdateOfferedForEachAreListed(t *testing.T) {
	r := collectFirmware(context.Background(), fwupdEnv(t, fwupdDevices, fwupdUpdates, nil))
	require.True(t, r.FwupdKnown)
	require.Len(t, r.Devices, 2)
	assert.True(t, r.Devices[0].Updatable)
	assert.Equal(t, "F.50", r.Devices[0].UpdateVersion)
	assert.False(t, r.Devices[1].Updatable)
	assert.Empty(t, r.Devices[1].UpdateVersion)
	assert.EqualValues(t, 1, r.UpdatesAvailable)
}

func TestNoUpdatesIsAnAnswerAndAFwupdThatFailsIsNot(t *testing.T) {
	r := collectFirmware(context.Background(), fwupdEnv(t, fwupdDevices, "", exitStatusErr(2)))
	assert.True(t, r.FwupdKnown, "exit status 2 is fwupd's way of saying there is nothing to update")
	assert.EqualValues(t, 0, r.UpdatesAvailable)

	r = collectFirmware(context.Background(), fwupdEnv(t, fwupdDevices, "", exitStatusErr(1)))
	assert.False(t, r.FwupdKnown)
	assert.Empty(t, r.Devices, "nothing is shown when fwupd could not answer")
	assert.Contains(t, strings.Join(r.Warnings, " "), "fwupd did not answer")

	r = collectFirmware(context.Background(), fwupdEnv(t, "not json", "", exitStatusErr(1)))
	assert.False(t, r.FwupdKnown)
}

// TestOnlyTheReadOnlyCommandsCanRun fails if the view ever starts running anything but the three reads: a later edit
// that added -a, update, refresh or install to these tools would stage or download something from a page that
// only looks.
func TestOnlyTheReadOnlyCommandsCanRun(t *testing.T) {
	allowed := map[string]bool{
		"fwupdmgr get-devices --json --no-metadata-check --no-unreported-check": true,
		"fwupdmgr get-updates --json --no-metadata-check --no-unreported-check": true,
		"rpi-eeprom-update":      true,
		"vcgencmd get_throttled": true,
	}
	e := fakeEnv(t, []string{"fwupdmgr", "rpi-eeprom-update", "vcgencmd"}, nil)
	writeFile(t, e.fs.root, "proc/device-tree/model", "Raspberry Pi 5 Model B\x00")
	var (
		mu  sync.Mutex // fwupd's two questions are asked together
		ran []string
	)
	e.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		cmd := strings.TrimSpace(name + " " + strings.Join(args, " "))
		mu.Lock()
		ran = append(ran, cmd)
		mu.Unlock()
		if !allowed[cmd] {
			t.Errorf("the firmware view ran %q, which is not one of the read-only commands", cmd)
		}
		return nil, os.ErrNotExist
	}
	collectFirmware(context.Background(), e)
	assert.GreaterOrEqual(t, len(ran), 3, "the three tools were all asked")
}

func TestWhenTheTimeRunsOutNothingMoreIsStartedAndTheViewSaysSo(t *testing.T) {
	old := viewDeadline
	viewDeadline = 50 * time.Millisecond
	defer func() { viewDeadline = old }()
	e := fakeEnv(t, []string{"fwupdmgr", "rpi-eeprom-update"}, nil)
	writeFile(t, e.fs.root, "proc/device-tree/model", "Raspberry Pi 5 Model B\x00")
	calls := 0
	e.run = func(ctx context.Context, name string, _ ...string) ([]byte, error) {
		calls++
		<-ctx.Done() // a tool that hangs
		return nil, ctx.Err()
	}
	start := time.Now()
	r := collectFirmware(context.Background(), e)
	assert.Less(t, time.Since(start), 5*time.Second)
	assert.Equal(t, 1, calls, "only the first command was started")
	assert.Contains(t, r.Pi.Detail, "did not answer")
	assert.Contains(t, strings.Join(r.Warnings, " "), "ran out")
	assert.False(t, r.FwupdKnown)
}

func TestHostileFirmwareNamesAreCleaned(t *testing.T) {
	bad := strings.Replace(fwupdDevices, "System Firmware", "Evil\\u202eName\\nx", 1)
	r := collectFirmware(context.Background(), fwupdEnv(t, bad, fwupdUpdates, nil))
	assert.Equal(t, "Evil Name x", r.Devices[0].Name)
}

func TestAMachineWithNothingToReadIsPlatformOther(t *testing.T) {
	r := collectFirmware(context.Background(), fakeEnv(t, nil, nil))
	assert.Equal(t, "other", r.Platform)
}

// exitStatusErr is what a failed command looks like to the code that reads exit statuses.
type exitStatusErr int

func (e exitStatusErr) Error() string { return "exit status " + strconv.Itoa(int(e)) }

func TestAFwupdThatNeverAnswersDoesNotHoldUpTheRestOfTheFirmwareRead(t *testing.T) {
	old := fwupdBudget
	fwupdBudget = 100 * time.Millisecond
	t.Cleanup(func() { fwupdBudget = old })
	e := fakeEnv(t, []string{"fwupdmgr"}, nil)
	e.run = func(ctx context.Context, name string, _ ...string) ([]byte, error) {
		<-ctx.Done() // a fwupdmgr that waits on a D-Bus service that is not there
		return nil, ctx.Err()
	}
	start := time.Now()
	r := collectFirmware(context.Background(), e)
	assert.Less(t, time.Since(start), 2*time.Second, "the read answers inside the controller's window")
	assert.True(t, r.FwupdInstalled)
	assert.False(t, r.FwupdKnown)
	assert.Contains(t, strings.Join(r.Warnings, " "), "did not answer in time")
}
