package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const lsblkJSON = `{"blockdevices":[
 {"name":"loop0","path":"/dev/loop0","type":"loop","size":"1000","ro":true},
 {"name":"mmcblk0","path":"/dev/mmcblk0","type":"disk","size":31914983424,"model":null,"ro":false,"rm":"0",
  "children":[{"name":"mmcblk0p1","path":"/dev/mmcblk0p1","type":"part","size":536870912,"fstype":"vfat","label":"bootfs","mountpoint":"/boot/firmware","ro":"0","rm":"0"},
              {"name":"mmcblk0p2","path":"/dev/mmcblk0p2","type":"part","size":31375,"fstype":"ext4","mountpoint":"/","ro":false,"rm":false}]},
 {"name":"sda","path":"/dev/sda","type":"disk","size":"500107862016","model":"Samsung SSD 870 ","rm":true,"ro":false}]}`

func fakeEnv(t *testing.T, bins []string, cmds map[string]string) sysEnv {
	t.Helper()
	root := t.TempDir()
	has := map[string]bool{}
	for _, b := range bins {
		has[b] = true
	}
	return sysEnv{
		fs: netFS{root: root},
		run: func(_ context.Context, name string, args ...string) ([]byte, error) {
			key := name
			for _, a := range args {
				key += " " + a
			}
			if out, ok := cmds[key]; ok {
				return []byte(out), nil
			}
			return nil, errors.New("not faked: " + key)
		},
		has:      func(b string) bool { return has[b] },
		statfs:   func(string) (int64, int64, int64, error) { return 1000, 400, 600, nil },
		statWait: time.Second,
		hostname: func() (string, error) { return "pi-04", nil },
		arch:     "arm64",
	}
}

func TestParseLsblkHandlesVersionDifferences(t *testing.T) {
	devs, err := parseLsblk([]byte(lsblkJSON))
	require.NoError(t, err)
	require.Len(t, devs, 2, "loop devices are skipped")
	assert.Equal(t, int64(31914983424), devs[0].SizeBytes)
	require.Len(t, devs[0].Children, 2)
	assert.Equal(t, "/boot/firmware", devs[0].Children[0].Mountpoint)
	assert.Equal(t, "Samsung SSD 870", devs[1].Model)
	assert.True(t, devs[1].Removable)
	assert.Equal(t, int64(500107862016), devs[1].SizeBytes)
}

func TestParseServices(t *testing.T) {
	units := "  ssh.service loaded active running OpenBSD Secure Shell server\n  cups.service loaded inactive dead CUPS Scheduler\n  weird.socket loaded active running x\n"
	files := "ssh.service enabled enabled\ncups.service disabled enabled\n"
	svcs := parseServices([]byte(units), []byte(files))
	require.Len(t, svcs, 2)
	assert.Equal(t, "cups.service", svcs[0].Name)
	assert.Equal(t, "disabled", svcs[0].EnabledState)
	assert.Equal(t, "OpenBSD Secure Shell server", svcs[1].Description)
	assert.Equal(t, "running", svcs[1].SubState)
}

func TestParseUpdates(t *testing.T) {
	apt := parseAptUpgradable([]byte("Listing... Done\ncurl/stable 7.88.1-10+deb12u6 arm64 [upgradable from: 7.88.1-10+deb12u5]\n"))
	require.Len(t, apt, 1)
	assert.Equal(t, "curl", apt[0].Name)
	assert.Equal(t, "7.88.1-10+deb12u6", apt[0].NewVersion)
	assert.Equal(t, "7.88.1-10+deb12u5", apt[0].CurrentVersion)

	dnf := parseDnfCheckUpdate([]byte("\nbash.x86_64   5.2.26-3.fc40   updates\nkernel-core.x86_64 6.9.1-1 updates\n\nObsoleting Packages\nfoo.x86_64 1 2\n"))
	require.Len(t, dnf, 2)
	assert.Equal(t, "kernel-core", dnf[1].Name)

	pac := parsePacmanQu([]byte("linux 6.9.1-1 -> 6.9.2-1\n"))
	require.Len(t, pac, 1)
	assert.Equal(t, "6.9.2-1", pac[0].NewVersion)

	apk := parseApkVersion([]byte("Installed:                                Available:\nmusl-1.2.4-r2   <   1.2.4-r3\nbusybox-ssl_trigger-1.36.1-r5 < 1.36.1-r6\n"))
	require.Len(t, apk, 2)
	assert.Equal(t, "musl", apk[0].Name)
	assert.Equal(t, "1.2.4-r2", apk[0].CurrentVersion)
}

func TestMountsFilterPseudoAndFlagNetwork(t *testing.T) {
	e := fakeEnv(t, nil, nil)
	writeFile(t, e.fs.root, "proc/self/mounts", "/dev/sda2 / ext4 rw,relatime 0 0\nproc /proc proc rw 0 0\ntmpfs /run tmpfs rw 0 0\n"+
		"192.168.4.214:/export/data /mnt/my\\040data nfs4 rw 0 0\n/dev/sda1 /boot/firmware vfat rw 0 0\n")
	ms, _, err := collectMounts(e)
	require.NoError(t, err)
	require.Len(t, ms, 3)
	assert.Equal(t, "/", ms[0].Target)
	assert.Equal(t, int64(400), ms[0].UsedBytes)
	assert.Equal(t, "/mnt/my data", ms[2].Target)
	assert.True(t, ms[2].Network)
}

func TestDetectNetboot(t *testing.T) {
	root := t.TempDir()
	fs := netFS{root}
	writeFile(t, root, "proc/self/mounts", "/dev/sda2 / ext4 rw 0 0\n")
	writeFile(t, root, "proc/cmdline", "console=tty1 root=/dev/sda2")
	nb, _ := detectNetboot(fs)
	assert.False(t, nb)

	// An iSCSI disk shows up under a "session" directory in sysfs.
	require.NoError(t, os.MkdirAll(filepath.Join(root, "sys/class/block"), 0o755))
	require.NoError(t, os.Symlink("../../devices/platform/host3/session1/target3:0:0/3:0:0:0/block/sda/sda2", filepath.Join(root, "sys/class/block/sda2")))
	nb, why := detectNetboot(fs)
	assert.True(t, nb)
	assert.Contains(t, why, "iSCSI")

	root2 := t.TempDir()
	writeFile(t, root2, "proc/self/mounts", "192.168.4.214:/pi /  nfs rw 0 0\n")
	nb, why = detectNetboot(netFS{root2})
	assert.True(t, nb)
	assert.Contains(t, why, "nfs")

	root3 := t.TempDir()
	writeFile(t, root3, "proc/cmdline", "ip=dhcp nfsroot=1.2.3.4:/x")
	nb, _ = detectNetboot(netFS{root3})
	assert.True(t, nb)
}

func TestTimeAndDNS(t *testing.T) {
	e := fakeEnv(t, []string{"timedatectl"}, map[string]string{
		"timedatectl show --property=Timezone --property=NTP --property=NTPSynchronized": "Timezone=America/Chicago\nNTP=yes\nNTPSynchronized=yes\n",
	})
	writeFile(t, e.fs.root, "etc/systemd/timesyncd.conf", "[Time]\n#NTP=\n")
	writeFile(t, e.fs.root, "etc/systemd/timesyncd.conf.d/lab.conf", "[Time]\nNTP=192.168.4.1 time.example.org\n")
	writeFile(t, e.fs.root, "etc/resolv.conf", "search lab.example\nnameserver 192.168.4.1\n")
	tm := collectTime(context.Background(), e)
	assert.Equal(t, "America/Chicago", tm.Timezone)
	assert.True(t, tm.Synchronized)
	assert.Equal(t, "systemd-timesyncd", tm.Service)
	assert.Equal(t, []string{"192.168.4.1", "time.example.org"}, tm.Servers)
	d := collectDNS(e)
	assert.Equal(t, []string{"192.168.4.1"}, d.Servers)
	assert.Equal(t, []string{"lab.example"}, d.Search)
	assert.Equal(t, "static", d.Resolver)

	root := t.TempDir()
	writeFile(t, root, "etc/chrony.conf", "pool 2.pool.ntp.org iburst\nserver ntp.local\n")
	svc, servers := timeServers(netFS{root})
	assert.Equal(t, "chrony", svc)
	assert.Equal(t, []string{"2.pool.ntp.org", "ntp.local"}, servers)
}

func TestCollectInventoryOnDebianArm(t *testing.T) {
	e := fakeEnv(t, []string{"apt-get", "lsblk", "systemctl"}, map[string]string{
		"lsblk --json --bytes --output NAME,PATH,TYPE,SIZE,MODEL,FSTYPE,LABEL,MOUNTPOINT,RO,RM": lsblkJSON,
		"systemctl list-units --type=service --all --no-legend --no-pager --plain":              " ssh.service loaded active running SSH\n",
		"systemctl list-unit-files --type=service --no-legend --no-pager --plain":               "ssh.service enabled enabled\n",
		"apt list --upgradable": "curl/stable 8 arm64 [upgradable from: 7]\n",
	})
	writeFile(t, e.fs.root, "etc/os-release", "NAME=\"Debian\"\nPRETTY_NAME=\"Debian GNU/Linux 13 (trixie)\"\n")
	writeFile(t, e.fs.root, "run/systemd/system/.keep", "")
	writeFile(t, e.fs.root, "proc/self/mounts", "/dev/mmcblk0p2 / ext4 rw 0 0\n")
	inv := collectInventory(context.Background(), e)
	assert.Equal(t, "pi-04", inv.Hostname)
	assert.Equal(t, "Debian GNU/Linux 13 (trixie)", inv.OsName)
	assert.Equal(t, "apt", inv.PackageManager)
	assert.Equal(t, "systemd", inv.InitSystem)
	assert.Equal(t, "arm64", inv.Architecture)
	assert.Len(t, inv.BlockDevices, 2)
	assert.Len(t, inv.Services, 1)
	assert.Len(t, inv.Updates, 1)
	assert.False(t, inv.Netboot)
}

func TestCollectInventoryDegradesOnMinimalHost(t *testing.T) {
	// An Alpine-like box with no lsblk and no systemd still answers, and says why.
	e := fakeEnv(t, []string{"apk"}, map[string]string{"apk version -l <": "musl-1.2.4-r2 < 1.2.4-r3\n"})
	inv := collectInventory(context.Background(), e)
	assert.Equal(t, "apk", inv.PackageManager)
	assert.Empty(t, inv.InitSystem)
	assert.Len(t, inv.Updates, 1)
	assert.NotEmpty(t, inv.Warnings)
}

func TestFallbackTimezone(t *testing.T) {
	root := t.TempDir()
	assert.Empty(t, fallbackTimezone(netFS{root}))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "etc"), 0o755))
	require.NoError(t, os.Symlink("/usr/share/zoneinfo/Europe/Berlin", filepath.Join(root, "etc/localtime")))
	assert.Equal(t, "Europe/Berlin", fallbackTimezone(netFS{root}))
	root2 := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root2, "etc"), 0o755))
	require.NoError(t, os.Symlink("/somewhere/else", filepath.Join(root2, "etc/localtime")))
	assert.Empty(t, fallbackTimezone(netFS{root2}), "a link that is not a zoneinfo path must not panic or guess")
}

func TestStalledMountDoesNotHangTheInventory(t *testing.T) {
	e := fakeEnv(t, nil, nil)
	e.statWait = 50 * time.Millisecond
	release := make(chan struct{})
	var calls atomic.Int32
	e.statfs = func(p string) (int64, int64, int64, error) {
		if strings.HasSuffix(p, "/mnt/nas") {
			calls.Add(1)
			<-release // a stale NFS mount never answers
		}
		return 1000, 400, 600, nil
	}
	defer close(release)
	writeFile(t, e.fs.root, "proc/self/mounts", "/dev/sda2 / ext4 rw 0 0\n10.0.0.9:/vol /mnt/nas nfs4 rw 0 0\n")

	start := time.Now()
	ms, slow, err := collectMounts(e)
	require.NoError(t, err)
	assert.Less(t, time.Since(start), 2*time.Second)
	require.Len(t, ms, 2)
	assert.Equal(t, []string{"/mnt/nas"}, slow)
	assert.Equal(t, int64(1000), ms[0].TotalBytes, "the healthy mount keeps its sizes")
	assert.Zero(t, ms[1].TotalBytes)

	// Asking again must not start a second stuck call.
	_, slow, _ = collectMounts(e)
	assert.Equal(t, []string{"/mnt/nas"}, slow)
	assert.Equal(t, int32(1), calls.Load())
}

func TestRunCommandStopsAtTheOutputLimit(t *testing.T) {
	old := maxCmdOutput
	maxCmdOutput = 1000
	defer func() { maxCmdOutput = old }()
	out, err := runCommand(context.Background(), "yes")
	assert.ErrorIs(t, err, errOutputTruncated)
	assert.Len(t, out, 1000)

	out, err = runCommand(context.Background(), "echo", "hi")
	require.NoError(t, err)
	assert.Equal(t, "hi\n", string(out))
}

func TestInventoryWarnsWhenOutputIsCutOff(t *testing.T) {
	e := fakeEnv(t, []string{"apk"}, nil)
	e.run = func(context.Context, string, ...string) ([]byte, error) {
		return []byte("musl-1.2.4-r2 < 1.2.4-r3\n"), errOutputTruncated
	}
	inv := collectInventory(context.Background(), e)
	assert.Len(t, inv.Updates, 1)
	found := false
	for _, w := range inv.Warnings {
		found = found || strings.Contains(w, "truncated")
	}
	assert.True(t, found, inv.Warnings)
}

func TestMountSecretsAreRedacted(t *testing.T) {
	assert.Equal(t, "rw,username=bob,password=<hidden>,vers=3.0", redactOptions("rw,username=bob,password=hunter2,vers=3.0"))
	assert.Equal(t, "credentials=<hidden>,token=<hidden>,sec=ntlmssp", redactOptions("credentials=/root/.smb,token=abc,sec=ntlmssp"))
	assert.Equal(t, "rw,relatime", redactOptions("rw,relatime"))
	assert.Equal(t, "//nas/share", redactSource("//bob:hunter2@nas/share"))
	assert.Equal(t, "nas:/export", redactSource("bob@nas:/export"))
	assert.Equal(t, "10.0.0.9:/vol", redactSource("10.0.0.9:/vol"))
	assert.Equal(t, "/dev/sda1", redactSource("/dev/sda1"))

	e := fakeEnv(t, nil, nil)
	writeFile(t, e.fs.root, "proc/self/mounts", "//bob:hunter2@nas/share /mnt/s cifs rw,password=hunter2 0 0\n")
	ms, _, err := collectMounts(e)
	require.NoError(t, err)
	assert.NotContains(t, ms[0].Source+ms[0].Options, "hunter2")
}
