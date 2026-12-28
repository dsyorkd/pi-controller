package agent

import (
	"context"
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

type bootLab struct {
	sysEnv
	mu   sync.Mutex
	cmds []string
	fail map[string]bool         // command prefixes that fail
	menu func(l *bootLab) string // what grub-mkconfig writes
}

func (l *bootLab) ran() string { l.mu.Lock(); defer l.mu.Unlock(); return strings.Join(l.cmds, "\n") }
func (l *bootLab) rd(rel string) string {
	b, _ := os.ReadFile(filepath.Join(l.fs.root, rel))
	return string(b)
}
func (l *bootLab) exists(rel string) bool {
	_, err := os.Stat(filepath.Join(l.fs.root, rel))
	return err == nil
}

func newBootLab(t *testing.T, bins ...string) *bootLab {
	t.Helper()
	l := &bootLab{fail: map[string]bool{}}
	l.sysEnv = fakeEnv(t, append([]string{"systemctl"}, bins...), nil)
	writeFile(t, l.fs.root, "proc/sys/kernel/random/boot_id", "boot-1\n")
	writeFile(t, l.fs.root, "proc/self/mounts", "/dev/mmcblk0p2 / ext4 rw 0 0\n")
	l.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		l.mu.Lock()
		defer l.mu.Unlock()
		key := name + " " + strings.Join(args, " ")
		l.cmds = append(l.cmds, key)
		for p := range l.fail {
			if strings.HasPrefix(key, p) {
				return []byte("boom"), os.ErrInvalid
			}
		}
		switch name {
		case "grub-mkconfig":
			require.NoError(t, os.WriteFile(args[1], []byte(l.menu(l)), 0o644))
		case "grub-probe":
			if strings.Contains(key, "abstraction") {
				return nil, nil
			}
			return []byte("ext2\n"), nil
		}
		return nil, nil
	}
	return l
}

const piCmdline = "console=serial0,115200 console=tty1 root=PARTUUID=abcd-02 rootfstype=ext4 fsck.repair=yes rootwait quiet splash"

func newPiLab(t *testing.T, bins ...string) *bootLab {
	l := newBootLab(t, bins...)
	writeFile(t, l.fs.root, "proc/device-tree/model", "Raspberry Pi 4 Model B Rev 1.4\x00")
	require.NoError(t, os.MkdirAll(filepath.Join(l.fs.root, "proc/device-tree/chosen/bootloader"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(l.fs.root, "proc/device-tree/chosen/bootloader/build-timestamp"), []byte{0x66, 0x00, 0x00, 0x00}, 0o644)) // 2024
	writeFile(t, l.fs.root, "boot/firmware/cmdline.txt", piCmdline+"\n")
	writeFile(t, l.fs.root, "boot/firmware/config.txt", "dtparam=audio=on\n[pi5]\ndtoverlay=vc4-kms-v3d\n")
	writeFile(t, l.fs.root, "proc/cmdline", piCmdline+" smsc95xx.macaddr=aa\n")
	return l
}

func act(t *testing.T, l *bootLab, req *pb.BootLineRequest) (*pb.BootLineView, error) {
	t.Helper()
	return bootAction(context.Background(), l.sysEnv, req)
}

func stage(id, val string, mut ...func(*pb.BootLineRequest)) *pb.BootLineRequest {
	r := &pb.BootLineRequest{Action: "stage", Setting: id, Value: val}
	for _, m := range mut {
		m(r)
	}
	return r
}

func settingOf(v *pb.BootLineView, id string) *pb.BootSetting {
	for _, s := range v.Settings {
		if s.Id == id {
			return s
		}
	}
	return nil
}

func TestThePiViewShowsTheLineTheSettingsAndThatAOneTimeBootIsAvailable(t *testing.T) {
	l := newPiLab(t)
	v := bootView(context.Background(), l.sysEnv)
	assert.Equal(t, "raspberrypi", v.Loader)
	assert.Empty(t, v.Unsupported)
	assert.Equal(t, piCmdline, v.FileLine)
	assert.True(t, v.OneTime, v.OneTimeNote)
	assert.Equal(t, "none", v.State)
	assert.Equal(t, "on", settingOf(v, "quiet").Running)
	assert.Equal(t, "serial0,115200 tty1", settingOf(v, "console").Running)
	assert.True(t, settingOf(v, "mitigations").Offered)
	assert.Nil(t, settingOf(v, "net_ifnames"), "net.ifnames is not on the list")
}

func TestAStagedChangeTouchesNoTokenButTheOneAskedAndLeavesTheDefaultAlone(t *testing.T) {
	l := newPiLab(t)
	v, err := act(t, l, stage("loglevel", "3"))
	require.NoError(t, err)
	assert.Equal(t, "staged", v.State)
	assert.Equal(t, piCmdline+" loglevel=3", v.StagedLine)
	assert.Equal(t, piCmdline+"\n", l.rd("boot/firmware/cmdline.txt"), "the default line is not touched")
	assert.Equal(t, piCmdline+" loglevel=3\n", l.rd("boot/firmware/cmdline-pictl-try.txt"))
	assert.False(t, l.exists("boot/firmware/tryboot.txt"), "tryboot.txt is made right before the reboot")
	assert.Equal(t, "dtparam=audio=on\n[pi5]\ndtoverlay=vc4-kms-v3d\n", l.rd("boot/firmware/config.txt"))
	// A second change is stacked on the first.
	v, err = act(t, l, stage("quiet", "", func(r *pb.BootLineRequest) { r.Remove = true }))
	require.NoError(t, err)
	assert.Equal(t, strings.Replace(piCmdline, " quiet", "", 1)+" loglevel=3", v.StagedLine)
	assert.Contains(t, v.StagedLine, "root=PARTUUID=abcd-02 rootfstype=ext4")
}

func TestADryRunWritesNothing(t *testing.T) {
	l := newPiLab(t)
	v, err := act(t, l, stage("loglevel", "3", func(r *pb.BootLineRequest) { r.DryRun = true }))
	require.NoError(t, err)
	assert.Equal(t, piCmdline+" loglevel=3", v.After)
	assert.Contains(t, strings.Join(v.Warnings, " "), "power off and on")
	assert.False(t, l.exists("boot/firmware/cmdline-pictl-try.txt"))
	assert.False(t, l.exists("var/lib/pi-agent/bootline.json"))
}

func TestBadValuesAndRiskySettingsNeedTheRightInput(t *testing.T) {
	l := newPiLab(t)
	for name, req := range map[string]*pb.BootLineRequest{
		"unknown setting":       stage("net_ifnames", "0"),
		"loglevel out of range": stage("loglevel", "9"),
		"loglevel text":         stage("loglevel", "3 root=/dev/sda1"),
		"console with a space":  stage("console", "ttyS0 root=/dev/sda", func(r *pb.BootLineRequest) { r.AckRisk = true }),
		"console not a console": stage("console", "foo", func(r *pb.BootLineRequest) { r.AckRisk = true }),
		"mitigations bad":       stage("mitigations", "nopti", func(r *pb.BootLineRequest) { r.AckRisk = true }),
		"usb out of range":      stage("usb_autosuspend", "99999"),
		"cgroup bad":            stage("unified_cgroup_hierarchy", "2"),
		"mitigations no ack":    stage("mitigations", "off"),
		"console no ack":        stage("console", "ttyS0,115200"),
		"already that":          stage("quiet", "on"),
		"nothing to remove":     stage("loglevel", "", func(r *pb.BootLineRequest) { r.Remove = true }),
	} {
		_, err := act(t, l, req)
		assert.Error(t, err, name)
	}
	assert.False(t, l.exists("boot/firmware/cmdline-pictl-try.txt"))
	v, err := act(t, l, stage("mitigations", "off", func(r *pb.BootLineRequest) { r.AckRisk = true }))
	require.NoError(t, err)
	assert.Contains(t, v.StagedLine, "mitigations=off")
	assert.Contains(t, settingOf(v, "mitigations").Risk, "CPU security flaws")
}

func TestATrialRebootNeedsAStagedLineAndMakesATrybootCopyOfConfigTxt(t *testing.T) {
	l := newPiLab(t)
	e := l.sysEnv
	p, err := planPowerFor(context.Background(), e, "reboot", true)
	require.NoError(t, err)
	assert.Contains(t, p.Refused, "no staged")
	_, err = act(t, l, stage("loglevel", "3"))
	require.NoError(t, err)
	p, err = planPowerFor(context.Background(), e, "reboot", true)
	require.NoError(t, err)
	assert.Empty(t, p.Refused)
	assert.True(t, p.Trial)
	assert.Contains(t, strings.Join(p.Warnings, " "), "power off and on")
	plain, _ := planPowerFor(context.Background(), e, "reboot", false)
	assert.NotEqual(t, plain.Digest, p.Digest, "an acknowledgement of a plain reboot does not cover a trial")
	_, err = planPowerFor(context.Background(), e, "shutdown", true)
	assert.Error(t, err)

	powerDelay = 0
	t.Cleanup(func() { powerDelay = 3 * time.Second; clearPowerPending() })
	_, err = applyPower(context.Background(), e, &pb.PowerRequest{Action: "reboot", Trial: true, Acknowledge: true, PlanDigest: p.Digest})
	require.NoError(t, err)
	require.Eventually(t, func() bool { return strings.Contains(l.ran(), "reboot") }, time.Second, 10*time.Millisecond)
	assert.Contains(t, l.ran(), "systemctl reboot 0 tryboot")
	tb := l.rd("boot/firmware/tryboot.txt")
	assert.True(t, strings.HasPrefix(tb, bootMark))
	assert.Contains(t, tb, "dtoverlay=vc4-kms-v3d", "the whole config.txt is copied")
	assert.True(t, strings.HasSuffix(tb, "[all]\ncmdline=cmdline-pictl-try.txt\n"))
	assert.Equal(t, "dtparam=audio=on\n[pi5]\ndtoverlay=vc4-kms-v3d\n", l.rd("boot/firmware/config.txt"))
	assert.Equal(t, "waiting", bootView(context.Background(), e).State)
}

func TestTheNewLineIsKeptOnlyAfterATrialBootThatShowsIt(t *testing.T) {
	l := newPiLab(t)
	e := l.sysEnv
	_, err := act(t, l, stage("loglevel", "3"))
	require.NoError(t, err)
	_, err = act(t, l, &pb.BootLineRequest{Action: "make_permanent"})
	require.Error(t, err, "staged but never tried")
	_, _, err = armTrialReboot(context.Background(), e)
	require.NoError(t, err)
	_, err = act(t, l, &pb.BootLineRequest{Action: "make_permanent"})
	require.Error(t, err, "the node has not come back yet")

	// Back, but on the old line: a power cut, or firmware that ignored tryboot.txt.
	writeFile(t, l.fs.root, "proc/sys/kernel/random/boot_id", "boot-2\n")
	v := bootView(context.Background(), e)
	assert.Equal(t, "not_applied", v.State)
	_, err = act(t, l, &pb.BootLineRequest{Action: "make_permanent"})
	require.Error(t, err)
	assert.Equal(t, piCmdline+"\n", l.rd("boot/firmware/cmdline.txt"))

	// Another trial: this time the running line shows it.
	_, _, err = armTrialReboot(context.Background(), e)
	require.NoError(t, err)
	writeFile(t, l.fs.root, "proc/sys/kernel/random/boot_id", "boot-3\n")
	writeFile(t, l.fs.root, "proc/cmdline", piCmdline+" loglevel=3\n")
	assert.Equal(t, "worked", bootView(context.Background(), e).State)
	v, err = act(t, l, &pb.BootLineRequest{Action: "make_permanent"})
	require.NoError(t, err)
	assert.Equal(t, piCmdline+" loglevel=3\n", l.rd("boot/firmware/cmdline.txt"))
	assert.Equal(t, piCmdline+"\n", l.rd("boot/firmware/cmdline.txt.pictl-backup"))
	assert.False(t, l.exists("boot/firmware/tryboot.txt"))
	assert.False(t, l.exists("boot/firmware/cmdline-pictl-try.txt"))
	assert.Equal(t, "changed", v.State)
	assert.Equal(t, piCmdline, v.BackupLine)
	assert.Contains(t, v.RestoreHelp, piCmdline)
	// And back again.
	v, err = act(t, l, &pb.BootLineRequest{Action: "restore_backup"})
	require.NoError(t, err)
	assert.Equal(t, piCmdline+"\n", l.rd("boot/firmware/cmdline.txt"))
	assert.Equal(t, "none", v.State)
}

func TestWhatWasStagedSurvivesAnAgentRestartAndDiscardIsSafeToRunTwice(t *testing.T) {
	l := newPiLab(t)
	_, err := act(t, l, stage("loglevel", "3"))
	require.NoError(t, err)
	// A new agent reads the same files.
	assert.Equal(t, "staged", bootView(context.Background(), l.sysEnv).State)
	for i := 0; i < 2; i++ {
		v, err := act(t, l, &pb.BootLineRequest{Action: "discard"})
		require.NoError(t, err)
		assert.Equal(t, "none", v.State)
	}
	assert.False(t, l.exists("boot/firmware/cmdline-pictl-try.txt"))
	assert.False(t, l.exists("var/lib/pi-agent/bootline.json"))
}

func TestWhereThereIsNoOneTimeBootTheChangeIsMadeAtOnceWithABackupAndTheRiskySettingsAreNotOffered(t *testing.T) {
	cases := map[string]func(l *bootLab, t *testing.T){
		"older firmware": func(l *bootLab, t *testing.T) {
			require.NoError(t, os.WriteFile(filepath.Join(l.fs.root, "proc/device-tree/chosen/bootloader/build-timestamp"), []byte{0x60, 0, 0, 0}, 0o644))
		},
		"a Pi without the firmware property": func(l *bootLab, t *testing.T) {
			require.NoError(t, os.RemoveAll(filepath.Join(l.fs.root, "proc/device-tree/chosen")))
		},
		"a tryboot.txt that is not ours": func(l *bootLab, t *testing.T) {
			writeFile(t, l.fs.root, "boot/firmware/tryboot.txt", "dtparam=i2c=on\n")
		},
		"config.txt with its own [tryboot]": func(l *bootLab, t *testing.T) {
			writeFile(t, l.fs.root, "boot/firmware/config.txt", "[tryboot]\ndtparam=x\n")
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			l := newPiLab(t)
			setup(l, t)
			v := bootView(context.Background(), l.sysEnv)
			assert.False(t, v.OneTime)
			assert.NotEmpty(t, v.OneTimeNote)
			assert.False(t, settingOf(v, "mitigations").Offered)
			assert.False(t, settingOf(v, "console").Offered)
			assert.True(t, settingOf(v, "loglevel").Offered)
			assert.Contains(t, strings.Join(v.Warnings, " "), "repaired by hand")
			_, err := act(t, l, stage("loglevel", "3"))
			require.Error(t, err, "staging needs a one-time boot")
			_, err = act(t, l, &pb.BootLineRequest{Action: "set_permanent", Setting: "loglevel", Value: "3"})
			require.Error(t, err, "without the acceptance")
			_, err = act(t, l, &pb.BootLineRequest{Action: "set_permanent", Setting: "mitigations", Value: "off", AckRisk: true})
			require.Error(t, err, "never offered here")
			_, err = act(t, l, &pb.BootLineRequest{Action: "set_permanent", Setting: "console", Value: "ttyS0,115200", AckRisk: true})
			require.Error(t, err)
			assert.Equal(t, piCmdline+"\n", l.rd("boot/firmware/cmdline.txt"))
			v, err = act(t, l, &pb.BootLineRequest{Action: "set_permanent", Setting: "loglevel", Value: "3", AckRisk: true})
			require.NoError(t, err)
			assert.Equal(t, piCmdline+" loglevel=3\n", l.rd("boot/firmware/cmdline.txt"))
			assert.Equal(t, piCmdline+"\n", l.rd("boot/firmware/cmdline.txt.pictl-backup"))
			assert.Equal(t, "changed", v.State)
			assert.Contains(t, v.RestoreHelp, piCmdline)
			// A second change keeps the first backup: that is the line that is known to start the node.
			_, err = act(t, l, &pb.BootLineRequest{Action: "set_permanent", Setting: "quiet", Remove: true, AckRisk: true})
			require.NoError(t, err)
			assert.Equal(t, piCmdline, loadBootState(l.sysEnv).Backup)
			v, err = act(t, l, &pb.BootLineRequest{Action: "restore_backup"})
			require.NoError(t, err)
			assert.Equal(t, piCmdline+"\n", l.rd("boot/firmware/cmdline.txt"))
		})
	}
}

func TestOneTimeBootIsNotUsedWhenItIsAvailableForSetPermanent(t *testing.T) {
	l := newPiLab(t)
	_, err := act(t, l, &pb.BootLineRequest{Action: "set_permanent", Setting: "loglevel", Value: "3", AckRisk: true})
	require.Error(t, err)
}

func TestWhatIsNotChangedHereIsShownAndSaysWhy(t *testing.T) {
	cases := map[string]func(l *bootLab, t *testing.T){
		"Ubuntu on a Pi (flash-kernel)": func(l *bootLab, t *testing.T) {
			l.has = func(b string) bool { return b == "flash-kernel" || b == "systemctl" }
		},
		"a config.txt with its own cmdline=": func(l *bootLab, t *testing.T) {
			writeFile(t, l.fs.root, "boot/firmware/config.txt", "cmdline=other.txt\n")
		},
		"a network-booted node": func(l *bootLab, t *testing.T) {
			writeFile(t, l.fs.root, "proc/cmdline", piCmdline+" nfsroot=10.0.0.1:/srv\n")
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			l := newPiLab(t)
			setup(l, t)
			v := bootView(context.Background(), l.sysEnv)
			assert.Empty(t, v.Loader)
			assert.NotEmpty(t, v.Unsupported)
			assert.NotEmpty(t, v.RunningLine)
			for _, s := range v.Settings {
				assert.False(t, s.Offered)
			}
			_, err := act(t, l, stage("loglevel", "3"))
			require.Error(t, err)
			assert.False(t, l.exists("boot/firmware/cmdline-pictl-try.txt"))
		})
	}
}

func TestUnrecognisedBootLoadersAreReadOnly(t *testing.T) {
	for name, setup := range map[string]func(l *bootLab, t *testing.T){
		"entries as files (BLS)": func(l *bootLab, t *testing.T) {
			writeFile(t, l.fs.root, "boot/loader/entries/a.conf", "title x\n")
			writeFile(t, l.fs.root, "etc/default/grub", "GRUB_DEFAULT=saved\n")
		},
		"systemd-boot": func(l *bootLab, t *testing.T) { writeFile(t, l.fs.root, "boot/efi/loader/loader.conf", "default x\n") },
		"nothing":      func(l *bootLab, t *testing.T) {},
		"GRUB set to read BLS": func(l *bootLab, t *testing.T) {
			writeFile(t, l.fs.root, "etc/default/grub", "GRUB_ENABLE_BLSCFG=true\n")
			writeFile(t, l.fs.root, "boot/grub/grub.cfg", "x\n")
		},
	} {
		t.Run(name, func(t *testing.T) {
			l := newBootLab(t, "grub-mkconfig")
			writeFile(t, l.fs.root, "proc/cmdline", "root=/dev/sda2 ro quiet\n")
			setup(l, t)
			v := bootView(context.Background(), l.sysEnv)
			assert.Empty(t, v.Loader)
			assert.NotEmpty(t, v.Unsupported)
			_, err := act(t, l, stage("loglevel", "3"))
			require.Error(t, err)
		})
	}
}

// ---------------------------------------------------------------- GRUB

const grubLine = "quiet splash"

func newGrubLab(t *testing.T, grubDefault string) *bootLab {
	l := newBootLab(t, "grub-mkconfig", "grub-reboot", "grub-editenv", "grub-script-check", "grub-set-default", "grub-probe")
	defaults := "GRUB_CMDLINE_LINUX_DEFAULT=\"" + grubLine + "\"\nGRUB_CMDLINE_LINUX=\"\"\n"
	if grubDefault != "" {
		defaults = "GRUB_DEFAULT=" + grubDefault + "\n" + defaults
	}
	writeFile(t, l.fs.root, "etc/default/grub", defaults)
	writeFile(t, l.fs.root, "boot/grub/grub.cfg", "# old menu\n")
	writeFile(t, l.fs.root, "usr/sbin/grub-mkconfig", "#!/bin/sh\nif test -d /etc/default/grub.d; then for x in /etc/default/grub.d/*.cfg; do . \"$x\"; done; fi\n")
	writeFile(t, l.fs.root, "proc/cmdline", "BOOT_IMAGE=/vmlinuz root=UUID=u ro "+grubLine+"\n")
	// grub-mkconfig, as far as the trial entry goes: our script's line, in the entry the distribution's script makes.
	l.menu = func(l *bootLab) string {
		cfg := "menuentry 'Ubuntu' --class ubuntu $menuentry_id_option 'gnulinux-simple-u' {\n\tlinux /vmlinuz root=UUID=u ro " + grubLine + "\n}\n"
		if s := l.rd("etc/grub.d/42_pictl_try"); s != "" {
			i := strings.Index(s, "GRUB_CMDLINE_LINUX_DEFAULT='")
			line := s[i+len("GRUB_CMDLINE_LINUX_DEFAULT='"):]
			line = line[:strings.Index(line, "'")]
			cfg += "menuentry 'Pi Controller trial boot' --class ubuntu $menuentry_id_option '" + grubTryID + "' {\n\tlinux /vmlinuz root=UUID=u ro " + line + "\n}\n"
		}
		return cfg
	}
	return l
}

func TestGrubStagesATrialEntryAndKeepsEntryZeroTheDefault(t *testing.T) {
	l := newGrubLab(t, "")
	v := bootView(context.Background(), l.sysEnv)
	assert.Equal(t, "grub", v.Loader)
	assert.True(t, v.OneTime, v.OneTimeNote)
	assert.Equal(t, grubLine, v.FileLine)
	v, err := act(t, l, stage("loglevel", "3"))
	require.NoError(t, err)
	assert.Equal(t, "staged", v.State)
	script := l.rd("etc/grub.d/42_pictl_try")
	assert.True(t, strings.HasPrefix(script, "#!/bin/sh\n"+bootMark))
	assert.Contains(t, script, "GRUB_CMDLINE_LINUX_DEFAULT='quiet splash loglevel=3'")
	assert.Contains(t, script, "/etc/grub.d/10_linux")
	info, err := os.Stat(filepath.Join(l.fs.root, "etc/grub.d/42_pictl_try"))
	require.NoError(t, err)
	assert.NotZero(t, info.Mode()&0o100, "the script is executable")
	// The default entry stays the first: the script sorts after 10_linux, saved_entry is set to 0.
	assert.Equal(t, "GRUB_DEFAULT=saved", strings.Split(l.rd("etc/default/grub.d/89-pi-controller-default.cfg"), "\n")[1])
	assert.Contains(t, l.ran(), "grub-set-default 0")
	assert.Contains(t, l.rd("boot/grub/grub.cfg"), "pictl-try")
	assert.Contains(t, l.ran(), "grub-script-check")
	assert.Equal(t, "GRUB_CMDLINE_LINUX_DEFAULT=\""+grubLine+"\"\nGRUB_CMDLINE_LINUX=\"\"\n", l.rd("etc/default/grub"), "the person's file is not edited")
	assert.NotContains(t, l.ran(), "grub-reboot", "staging does not boot anything")
}

func TestGrubArmsTheEntryForOneBootOnlyAndRebuildsTheMenuFirst(t *testing.T) {
	l := newGrubLab(t, "saved")
	_, err := act(t, l, stage("loglevel", "3"))
	require.NoError(t, err)
	assert.False(t, l.exists("etc/default/grub.d/89-pi-controller-default.cfg"), "already saved: the default is not touched")
	assert.NotContains(t, l.ran(), "grub-set-default")
	before := strings.Count(l.ran(), "grub-mkconfig")
	argv, _, err := armTrialReboot(context.Background(), l.sysEnv)
	require.NoError(t, err)
	assert.Equal(t, []string{"systemctl", "reboot"}, argv)
	assert.Greater(t, strings.Count(l.ran(), "grub-mkconfig"), before, "the menu is rebuilt right before the reboot")
	assert.Contains(t, l.ran(), "grub-reboot pictl-try")
}

func TestAKernelUpdateThatBreaksTheStagedEntryIsRefusedAtRebootTime(t *testing.T) {
	l := newGrubLab(t, "")
	_, err := act(t, l, stage("loglevel", "3"))
	require.NoError(t, err)
	l.menu = func(l *bootLab) string {
		return "menuentry 'Ubuntu' $menuentry_id_option 'gnulinux-simple-u' {\n\tlinux /vmlinuz-new root=UUID=u ro quiet\n}\n"
	} // the entry is gone
	_, _, err = armTrialReboot(context.Background(), l.sysEnv)
	require.Error(t, err)
	assert.NotContains(t, l.ran(), "grub-reboot")
	l.menu = func(l *bootLab) string {
		return "menuentry 'T' $menuentry_id_option 'pictl-try' {\n\tlinux /vmlinuz-new root=UUID=u ro quiet\n}\n" // the entry lost the setting
	}
	_, _, err = armTrialReboot(context.Background(), l.sysEnv)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "loglevel=3")
}

func TestGrubWhenAnythingGoesWrongNothingIsLeftBehind(t *testing.T) {
	for name, setup := range map[string]func(l *bootLab){
		"mkconfig fails":     func(l *bootLab) { l.fail["grub-mkconfig"] = true },
		"script check fails": func(l *bootLab) { l.fail["grub-script-check"] = true },
		"no entry made":      func(l *bootLab) { l.menu = func(*bootLab) string { return "menuentry 'Ubuntu' {\n\tlinux /v\n}\n" } },
		"set-default fails":  func(l *bootLab) { l.fail["grub-set-default"] = true },
	} {
		t.Run(name, func(t *testing.T) {
			l := newGrubLab(t, "")
			setup(l)
			_, err := act(t, l, stage("loglevel", "3"))
			require.Error(t, err)
			assert.False(t, l.exists("etc/grub.d/42_pictl_try"))
			assert.False(t, l.exists("etc/default/grub.d/89-pi-controller-default.cfg"))
			assert.Equal(t, "# old menu\n", l.rd("boot/grub/grub.cfg"), "the menu in use is untouched")
			assert.False(t, l.exists("var/lib/pi-agent/bootline.json"))
			assert.Equal(t, "none", bootView(context.Background(), l.sysEnv).State)
		})
	}
}

func TestGrubOneTimeBootIsRefusedWhereItCannotHold(t *testing.T) {
	for name, setup := range map[string]func(l *bootLab, t *testing.T){
		"another default entry": func(l *bootLab, t *testing.T) {
			writeFile(t, l.fs.root, "etc/default/grub", "GRUB_DEFAULT=2\nGRUB_CMDLINE_LINUX_DEFAULT=\"quiet\"\n")
		},
		"a menu title as the default": func(l *bootLab, t *testing.T) {
			writeFile(t, l.fs.root, "etc/default/grub", "GRUB_DEFAULT=\"Advanced options for Ubuntu\"\nGRUB_CMDLINE_LINUX_DEFAULT=\"quiet\"\n")
		},
		"settings on LVM or RAID": func(l *bootLab, t *testing.T) {
			orig := l.run
			l.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
				if name == "grub-probe" && strings.Contains(strings.Join(args, " "), "abstraction") {
					return []byte("lvm\n"), nil
				}
				return orig(ctx, name, args...)
			}
		},
		"settings on btrfs": func(l *bootLab, t *testing.T) {
			orig := l.run
			l.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
				if name == "grub-probe" && strings.Contains(strings.Join(args, " "), "--target=fs") {
					return []byte("btrfs\n"), nil
				}
				return orig(ctx, name, args...)
			}
		},
		"grub-reboot missing": func(l *bootLab, t *testing.T) {
			l.has = func(b string) bool { return b != "grub-reboot" && b != "" }
		},
		"a later drop-in sets the line too": func(l *bootLab, t *testing.T) {
			writeFile(t, l.fs.root, "etc/default/grub.d/95-late.cfg", "GRUB_CMDLINE_LINUX_DEFAULT=\"x\"\n")
		},
	} {
		t.Run(name, func(t *testing.T) {
			l := newGrubLab(t, "")
			setup(l, t)
			v := bootView(context.Background(), l.sysEnv)
			assert.False(t, v.OneTime)
			assert.NotEmpty(t, v.OneTimeNote)
			assert.False(t, settingOf(v, "mitigations").Offered)
			_, err := act(t, l, stage("loglevel", "3"))
			require.Error(t, err)
			assert.False(t, l.exists("etc/grub.d/42_pictl_try"))
		})
	}
}

func TestGrubDefaultIsSwitchedBackWhenTheTrialEnds(t *testing.T) {
	l := newGrubLab(t, "")
	_, err := act(t, l, stage("loglevel", "3"))
	require.NoError(t, err)
	_, err = act(t, l, &pb.BootLineRequest{Action: "discard"})
	require.NoError(t, err)
	assert.False(t, l.exists("etc/grub.d/42_pictl_try"))
	assert.False(t, l.exists("etc/default/grub.d/89-pi-controller-default.cfg"), "GRUB_DEFAULT is back to what it was")
	assert.Contains(t, l.ran(), "grub-editenv - unset saved_entry")
	assert.Contains(t, l.ran(), "grub-editenv - unset next_entry")
	assert.NotContains(t, l.rd("boot/grub/grub.cfg"), "pictl-try")
	assert.False(t, l.exists("var/lib/pi-agent/bootline.json"))
}

func TestGrubKeepsTheLineInADropInAndNeverEditsThePersonsFile(t *testing.T) {
	l := newGrubLab(t, "")
	_, err := act(t, l, stage("loglevel", "3"))
	require.NoError(t, err)
	_, _, err = armTrialReboot(context.Background(), l.sysEnv)
	require.NoError(t, err)
	writeFile(t, l.fs.root, "proc/sys/kernel/random/boot_id", "boot-2\n")
	writeFile(t, l.fs.root, "proc/cmdline", "BOOT_IMAGE=/vmlinuz root=UUID=u ro quiet splash loglevel=3\n")
	assert.Equal(t, "worked", bootView(context.Background(), l.sysEnv).State)
	v, err := act(t, l, &pb.BootLineRequest{Action: "make_permanent"})
	require.NoError(t, err)
	assert.Equal(t, bootMark+"\nGRUB_CMDLINE_LINUX_DEFAULT=\"quiet splash loglevel=3\"\n", l.rd("etc/default/grub.d/90-pi-controller.cfg"))
	assert.Equal(t, "GRUB_CMDLINE_LINUX_DEFAULT=\""+grubLine+"\"\nGRUB_CMDLINE_LINUX=\"\"\n", l.rd("etc/default/grub"))
	assert.False(t, l.exists("etc/grub.d/42_pictl_try"))
	assert.False(t, l.exists("etc/default/grub.d/89-pi-controller-default.cfg"))
	assert.Equal(t, "changed", v.State)
	assert.Equal(t, grubLine, v.BackupLine)
	assert.Equal(t, "quiet splash loglevel=3", v.FileLine, "the view reads the drop-in too")
	v, err = act(t, l, &pb.BootLineRequest{Action: "restore_backup"})
	require.NoError(t, err)
	assert.Equal(t, "quiet splash", v.FileLine)
}

func TestGrubRefusesALineItCannotCopySafelyAndAFileThatIsNotOurs(t *testing.T) {
	l := newGrubLab(t, "")
	writeFile(t, l.fs.root, "etc/default/grub", "GRUB_CMDLINE_LINUX_DEFAULT=\"quiet foo='bar'\"\n")
	_, err := act(t, l, stage("loglevel", "3"))
	require.Error(t, err)
	assert.False(t, l.exists("etc/grub.d/42_pictl_try"))

	l = newGrubLab(t, "")
	writeFile(t, l.fs.root, "etc/default/grub.d/90-pi-controller.cfg", "GRUB_CMDLINE_LINUX_DEFAULT=\"mine\"\n") // not ours: no marker
	l.has = func(b string) bool { return b != "grub-reboot" }                                                   // no one-time boot, so the change is made at once
	_, err = act(t, l, &pb.BootLineRequest{Action: "set_permanent", Setting: "loglevel", Value: "3", AckRisk: true})
	require.Error(t, err)
	assert.Equal(t, "GRUB_CMDLINE_LINUX_DEFAULT=\"mine\"\n", l.rd("etc/default/grub.d/90-pi-controller.cfg"))

	l = newGrubLab(t, "")
	writeFile(t, l.fs.root, "etc/default/grub", "GRUB_CMDLINE_LINUX_DEFAULT=\"$(whoami)\"\n")
	v := bootView(context.Background(), l.sysEnv)
	assert.NotEmpty(t, v.Unsupported)
}

func TestTheGeneratedMenuEntryCheckFindsTheTokens(t *testing.T) {
	cfg := "menuentry 'x' $menuentry_id_option 'pictl-try' {\n\tload_video\n\tlinux /vmlinuz root=UUID=u ro quiet loglevel=3\n}\n"
	assert.NoError(t, checkTrialEntry(cfg, []string{"loglevel=3"}))
	assert.Error(t, checkTrialEntry(cfg, []string{"loglevel=4"}))
	assert.Error(t, checkTrialEntry("nothing", nil))
	assert.Error(t, checkTrialEntry("menuentry 'x' $menuentry_id_option 'pictl-try' {\n}\n", nil))
}

func TestKeepRefusesWhenTheLineChangedAfterStaging(t *testing.T) {
	l := newPiLab(t)
	_, err := act(t, l, stage("loglevel", "3"))
	require.NoError(t, err)
	_, _, err = armTrialReboot(context.Background(), l.sysEnv)
	require.NoError(t, err)
	writeFile(t, l.fs.root, "proc/sys/kernel/random/boot_id", "boot-2\n")
	writeFile(t, l.fs.root, "proc/cmdline", piCmdline+" loglevel=3\n")
	// Someone edits the real file by hand between the trial and "keep".
	writeFile(t, l.fs.root, "boot/firmware/cmdline.txt", "console=tty1 root=PARTUUID=other rootwait quiet\n")
	_, err = act(t, l, &pb.BootLineRequest{Action: "make_permanent"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "changed after it was staged")
	assert.Equal(t, "console=tty1 root=PARTUUID=other rootwait quiet\n", l.rd("boot/firmware/cmdline.txt"), "the file found is left as it is")
}

func TestAFailedSecondStageOnGrubDropsTheFirstOneAndItsNote(t *testing.T) {
	l := newGrubLab(t, "")
	_, err := act(t, l, &pb.BootLineRequest{Action: "stage", Setting: "loglevel", Value: "3"})
	require.NoError(t, err)
	l.fail["grub-set-default"] = true
	l.fail["grub-mkconfig"] = true
	_, err = act(t, l, &pb.BootLineRequest{Action: "stage", Setting: "quiet", Remove: true})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "dropped as well")
	assert.False(t, l.exists("etc/grub.d/42_pictl_try"), "nothing of the first stage is left on disk")
	v := bootView(context.Background(), l.sysEnv)
	assert.Equal(t, "none", v.State, "and the state no longer says a change is staged")
	assert.Empty(t, v.StagedLine)
}

func TestGrubWithoutDropInSupportIsRefusedForTrialsAndKeeps(t *testing.T) {
	l := newGrubLab(t, "")
	writeFile(t, l.fs.root, "usr/sbin/grub-mkconfig", "#!/bin/sh\n# a GRUB that does not read the drop-in directory\n")
	v := bootView(context.Background(), l.sysEnv)
	assert.False(t, v.OneTime)
	assert.Contains(t, v.OneTimeNote, "does not read /etc/default/grub.d")
	_, err := act(t, l, &pb.BootLineRequest{Action: "stage", Setting: "loglevel", Value: "3"})
	require.Error(t, err)
	req := &pb.BootLineRequest{Action: "set_permanent", Setting: "loglevel", Value: "3", AckRisk: true}
	_, err = act(t, l, req)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "does not read /etc/default/grub.d")
	assert.False(t, l.exists("etc/default/grub.d/90-pi-controller.cfg"))
	// Where it cannot be told, nothing is written either.
	require.NoError(t, os.Remove(l.fs.path("usr/sbin/grub-mkconfig")))
	_, err = act(t, l, req)
	require.Error(t, err)
}
