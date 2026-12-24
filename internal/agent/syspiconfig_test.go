package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pb "github.com/dsyorkd/pi-controller/proto"
)

const piCfgBase = "dtparam=audio=on\n[pi5]\ndtoverlay=vc4-kms-v3d\n"

func cfgAct(t *testing.T, l *bootLab, action, id, val string, mut ...func(*pb.PiConfigRequest)) (*pb.PiConfigView, error) {
	t.Helper()
	r := &pb.PiConfigRequest{Action: action, Setting: id, Value: val}
	for _, m := range mut {
		m(r)
	}
	return piCfgAction(context.Background(), l.sysEnv, r)
}

func cfgSettingOf(v *pb.PiConfigView, id string) *pb.PiConfigSetting {
	for _, s := range v.Settings {
		if s.Id == id {
			return s
		}
	}
	return nil
}

func tryboot(t *testing.T, l *bootLab, flag byte) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(l.fs.root, "proc/device-tree/chosen/bootloader/tryboot"), []byte{0, 0, 0, flag}, 0o644))
}

func TestTheConfigViewShowsWhatTheFileSaysAndWhatRuns(t *testing.T) {
	l := newPiLab(t)
	writeFile(t, l.fs.root, "dev/i2c-1", "")
	v := piCfgView(context.Background(), l.sysEnv)
	assert.True(t, v.Supported, v.Unsupported)
	assert.True(t, v.OneTime, v.OneTimeNote)
	assert.Equal(t, "on", cfgSettingOf(v, "audio").File)
	assert.Equal(t, "off", cfgSettingOf(v, "i2c").File)
	assert.Equal(t, "yes", cfgSettingOf(v, "i2c").Running, "the running system shows the bus")
	assert.Equal(t, "none", v.State)
}

func TestAStagedChangeLeavesConfigTxtAloneAndTheTrialFileIsAFullCopy(t *testing.T) {
	l := newPiLab(t)
	v, err := cfgAct(t, l, "stage", "i2c", "on")
	require.NoError(t, err)
	assert.Equal(t, "staged", v.State)
	assert.Equal(t, []string{"+ [all]", "+ dtparam=i2c_arm=on"}[1:], v.Diff[len(v.Diff)-1:])
	assert.Equal(t, piCfgBase, l.rd("boot/firmware/config.txt"))
	assert.False(t, l.exists("boot/firmware/tryboot.txt"), "the trial file is made right before the restart")

	argv, _, err := piCfgArm(context.Background(), l.sysEnv)
	require.NoError(t, err)
	assert.Equal(t, []string{systemctl, "reboot", "0 tryboot"}, argv)
	try := l.rd("boot/firmware/tryboot.txt")
	assert.Contains(t, try, "dtparam=audio=on")
	assert.Contains(t, try, "[all]\ndtparam=i2c_arm=on")
	assert.Equal(t, piCfgBase, l.rd("boot/firmware/config.txt"))
}

func TestKeepingNeedsAnotherBootFromTheTrial(t *testing.T) {
	l := newPiLab(t)
	_, err := cfgAct(t, l, "stage", "i2c", "on")
	require.NoError(t, err)
	_, err = cfgAct(t, l, "make_permanent", "", "")
	require.Error(t, err, "nothing has been tried yet")
	_, _, err = piCfgArm(context.Background(), l.sysEnv)
	require.NoError(t, err)
	assert.Equal(t, "waiting", piCfgView(context.Background(), l.sysEnv).State)

	// The node comes back from an ordinary boot: the trial did not apply.
	writeFile(t, l.fs.root, "proc/sys/kernel/random/boot_id", "boot-2\n")
	tryboot(t, l, 0)
	assert.Equal(t, "not_applied", piCfgView(context.Background(), l.sysEnv).State)
	_, err = cfgAct(t, l, "make_permanent", "", "")
	require.Error(t, err)

	// It comes back from a trial boot.
	tryboot(t, l, 1)
	assert.Equal(t, "worked", piCfgView(context.Background(), l.sysEnv).State)
	v, err := cfgAct(t, l, "make_permanent", "", "")
	require.NoError(t, err)
	assert.Equal(t, "changed", v.State)
	assert.Contains(t, l.rd("boot/firmware/config.txt"), "[all]\ndtparam=i2c_arm=on")
	assert.Equal(t, piCfgBase, l.rd("boot/firmware/config.txt.pictl-backup"))
	assert.False(t, l.exists("boot/firmware/tryboot.txt"))
	assert.Equal(t, "on", cfgSettingOf(v, "i2c").File)
}

func TestNoLineOtherThanTheSettingsOwnIsTouched(t *testing.T) {
	l := newPiLab(t)
	writeFile(t, l.fs.root, "boot/firmware/config.txt", "# my notes\ndtparam=i2c_arm=off\ndtparam=audio=on\n[all]\nenable_uart=1\n")
	v, err := cfgAct(t, l, "stage", "i2c", "on")
	require.NoError(t, err)
	assert.Equal(t, []string{"- dtparam=i2c_arm=off", "+ dtparam=i2c_arm=on"}, v.Diff)
}

func TestASettingKeptInAModelSectionIsNotChanged(t *testing.T) {
	l := newPiLab(t)
	writeFile(t, l.fs.root, "boot/firmware/config.txt", "[pi4]\ndtparam=i2c_arm=on\n[all]\n")
	v := piCfgView(context.Background(), l.sysEnv)
	assert.Equal(t, "conditional", cfgSettingOf(v, "i2c").File)
	_, err := cfgAct(t, l, "stage", "i2c", "off")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "certain models")
}

func TestAlreadyThatValueAndUnknownSettingsAreRefused(t *testing.T) {
	l := newPiLab(t)
	_, err := cfgAct(t, l, "stage", "audio", "on")
	require.Error(t, err)
	_, err = cfgAct(t, l, "stage", "gpu_mem", "on")
	require.Error(t, err)
	_, err = cfgAct(t, l, "stage", "i2c", "maybe")
	require.Error(t, err)
}

func TestSerialNeedsAYesBecauseItMovesBluetoothAndTheConsole(t *testing.T) {
	l := newPiLab(t)
	_, err := cfgAct(t, l, "stage", "uart", "on")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Bluetooth")
	_, err = cfgAct(t, l, "stage", "uart", "on", func(r *pb.PiConfigRequest) { r.AckRisk = true })
	require.NoError(t, err)
}

func TestOnlyOneChangeIsTriedAtATimeAcrossTheKernelLineAndConfigTxt(t *testing.T) {
	l := newPiLab(t)
	_, err := cfgAct(t, l, "stage", "i2c", "on")
	require.NoError(t, err)
	_, err = act(t, l, stage("loglevel", "3"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "config.txt change is staged")
	_, err = cfgAct(t, l, "stage", "spi", "on")
	require.NoError(t, err, "restaging replaces nothing: a second staged change is refused only while a trial has run")

	l2 := newPiLab(t)
	_, err = act(t, l2, stage("loglevel", "3"))
	require.NoError(t, err)
	_, err = cfgAct(t, l2, "stage", "i2c", "on")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "kernel command line change is staged")
}

func TestDiscardRemovesTheStagedChangeAndTheTrialFile(t *testing.T) {
	l := newPiLab(t)
	_, err := cfgAct(t, l, "stage", "i2c", "on")
	require.NoError(t, err)
	_, _, err = piCfgArm(context.Background(), l.sysEnv)
	require.NoError(t, err)
	v, err := cfgAct(t, l, "discard", "", "")
	require.NoError(t, err)
	assert.Equal(t, "none", v.State)
	assert.False(t, l.exists("boot/firmware/tryboot.txt"))
	assert.Equal(t, piCfgBase, l.rd("boot/firmware/config.txt"))
}

func TestAChangeToConfigTxtAfterStagingIsNotWrittenOver(t *testing.T) {
	l := newPiLab(t)
	_, err := cfgAct(t, l, "stage", "i2c", "on")
	require.NoError(t, err)
	_, _, err = piCfgArm(context.Background(), l.sysEnv)
	require.NoError(t, err)
	writeFile(t, l.fs.root, "boot/firmware/config.txt", piCfgBase+"gpu_mem=128\n")
	writeFile(t, l.fs.root, "proc/sys/kernel/random/boot_id", "boot-2\n")
	tryboot(t, l, 1)
	_, err = cfgAct(t, l, "make_permanent", "", "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "changed after")
}

func TestWithoutAOneTimeBootAChangeIsMadeAtOnceAndOnlyAfterAYes(t *testing.T) {
	l := newPiLab(t)
	require.NoError(t, os.Remove(filepath.Join(l.fs.root, "proc/device-tree/chosen/bootloader/build-timestamp")))
	_, err := cfgAct(t, l, "stage", "i2c", "on")
	require.Error(t, err)
	_, err = cfgAct(t, l, "set_permanent", "i2c", "on")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "by hand")
	v, err := cfgAct(t, l, "set_permanent", "i2c", "on", func(r *pb.PiConfigRequest) { r.AckRisk = true })
	require.NoError(t, err)
	assert.Equal(t, "changed", v.State)
	assert.Contains(t, l.rd("boot/firmware/config.txt"), "dtparam=i2c_arm=on")
	assert.Equal(t, piCfgBase, l.rd("boot/firmware/config.txt.pictl-backup"))
}

func TestADryRunChangesNothing(t *testing.T) {
	l := newPiLab(t)
	v, err := cfgAct(t, l, "stage", "i2c", "on", func(r *pb.PiConfigRequest) { r.DryRun = true })
	require.NoError(t, err)
	assert.NotEmpty(t, v.Diff)
	assert.False(t, l.exists("var/lib/pi-agent/piconfig.json"))
	assert.Equal(t, "none", piCfgView(context.Background(), l.sysEnv).State)
}

func TestNotAPiAnIncludeALinkAndANetworkBootAreLeftAlone(t *testing.T) {
	l := newBootLab(t)
	v := piCfgView(context.Background(), l.sysEnv)
	assert.False(t, v.Supported)
	assert.Contains(t, v.Unsupported, "not a Raspberry Pi")

	l = newPiLab(t)
	writeFile(t, l.fs.root, "boot/firmware/config.txt", "include extra.txt\n")
	v = piCfgView(context.Background(), l.sysEnv)
	assert.False(t, v.Supported)
	_, err := cfgAct(t, l, "stage", "i2c", "on")
	require.Error(t, err)

	l = newPiLab(t)
	require.NoError(t, os.Remove(filepath.Join(l.fs.root, "boot/firmware/config.txt")))
	require.NoError(t, os.Symlink("/etc/hostname", filepath.Join(l.fs.root, "boot/firmware/config.txt")))
	assert.Contains(t, piCfgView(context.Background(), l.sysEnv).Unsupported, "link")
}

func TestARebootPlanForAConfigTrialIsOfferedAndRefusedWhenNothingIsStaged(t *testing.T) {
	l := newPiLab(t)
	ok, _ := trialStaged(context.Background(), l.sysEnv)
	assert.False(t, ok)
	_, err := cfgAct(t, l, "stage", "i2c", "on")
	require.NoError(t, err)
	ok, why := trialStaged(context.Background(), l.sysEnv)
	assert.True(t, ok, why)
	argv, _, err := armTrialReboot(context.Background(), l.sysEnv)
	require.NoError(t, err)
	assert.Equal(t, "0 tryboot", argv[len(argv)-1])
	assert.True(t, l.exists("boot/firmware/tryboot.txt"))
}

func TestLineEditsKeepEverythingElse(t *testing.T) {
	s := findPiCfgSetting("one_wire")
	out, err := cfgSet("# a\ndtoverlay=w1-gpio,gpiopin=5\n[all]\n", s, false)
	require.NoError(t, err)
	assert.Equal(t, "# a\n[all]\n", out)
	out, err = cfgSet("dtparam=audio=on", s, true)
	require.NoError(t, err)
	assert.Equal(t, "dtparam=audio=on\ndtoverlay=w1-gpio\n", out)
	assert.Equal(t, "on", cfgLineState("dtparam=i2c_arm"))
	assert.Equal(t, "off", cfgLineState("dtparam=spi=off"))
	assert.Equal(t, "on", cfgLineState("enable_uart=1"))
}
