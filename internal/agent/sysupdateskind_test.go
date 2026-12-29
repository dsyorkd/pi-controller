package agent

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pb "github.com/dsyorkd/pi-controller/proto"
)

const ubuntuUpgradable = "Listing...\n" +
	"openssl/jammy-updates,jammy-security 3.0.2-0ubuntu1.15 amd64 [upgradable from: 3.0.2-0ubuntu1.14]\n" +
	"vim/jammy-updates 2:8.2.3995-1ubuntu2.17 amd64 [upgradable from: 2:8.2.3995-1ubuntu2.16]\n" +
	"htop/now 3.0.5 amd64 [upgradable from: 3.0.4]\n" +
	"docker-ce/jammy 5:26.1.0-1 amd64 [upgradable from: 5:26.0.0-1]\n"

const policyWithSecurity = "Package files:\n" +
	" 500 https://download.docker.com/linux/ubuntu jammy/stable amd64 Packages\n" +
	"     release o=Docker,a=jammy,l=Docker CE,c=stable,b=amd64\n" +
	" 100 http://archive.ubuntu.com/ubuntu jammy-updates/main amd64 Packages\n" +
	"     release v=22.04,o=Ubuntu,a=jammy-updates,n=jammy,l=Ubuntu,c=main,b=amd64\n" +
	" 100 http://security.ubuntu.com/ubuntu jammy-security/main amd64 Packages\n" +
	"     release v=22.04,o=Ubuntu,a=jammy-security,n=jammy,l=Ubuntu,c=main,b=amd64\n"

const policyWithoutSecurity = "Package files:\n" +
	" 500 http://deb.example.org stable/main amd64 Packages\n" +
	"     release o=Example,a=stable,n=stable,l=Example,c=main,b=amd64\n"

func updatesOf(t *testing.T, n *pkgNode, mgr string) map[string]string {
	t.Helper()
	ups, err := collectUpdates(context.Background(), n.sysEnv, mgr)
	require.NoError(t, err)
	got := map[string]string{}
	for _, u := range ups {
		got[u.GetName()] = u.GetSecurity()
	}
	return got
}

func TestAptUpdatesAreSecurityOnlyWhenOfferedFromASecurityPocket(t *testing.T) {
	n := newPkgNode(t)
	n.answ["apt list --upgradable"] = ubuntuUpgradable
	n.answ["apt-cache policy"] = policyWithSecurity
	got := updatesOf(t, n, "apt")
	assert.Equal(t, "security", got["openssl"], "one of its pockets is a security pocket")
	assert.Equal(t, "other", got["vim"], "from the same archive as the security pocket")
	assert.Equal(t, "unknown", got["htop"], "an installed package's \"now\" is not an archive")
	assert.Equal(t, "unknown", got["docker-ce"], "a vendor's archive: the node cannot know whether this is a security fix")
}

func TestAptUpdatesAreUnknownWhenNoSecurityPocketIsSetUpOrTheOriginIsMissing(t *testing.T) {
	n := newPkgNode(t)
	n.answ["apt list --upgradable"] = ubuntuUpgradable + "odd 1.0 amd64 [upgradable from: 0.9]\n"
	n.answ["apt-cache policy"] = policyWithoutSecurity
	got := updatesOf(t, n, "apt")
	assert.Equal(t, "security", got["openssl"], "its pocket says so whatever else is set up")
	assert.Equal(t, "unknown", got["vim"], "this archive has no security pocket on the node, so a missing security fix could be anywhere")
	assert.NotContains(t, got, "odd", "a line without an origin is not a package line")

	n.answ["apt-cache policy"] = "" // cannot be read at all
	delete(n.answ, "apt-cache policy")
	assert.Equal(t, "unknown", updatesOf(t, n, "apt")["vim"])
}

func TestDnfUpdateinfoGivesSecurityOtherAndUnknown(t *testing.T) {
	out := []byte("RLSA-2024:1001 Important/Sec. openssl-1:3.0.7-25.el9_3.x86_64\n" +
		"RLBA-2024:2002 bugfix tzdata-2024a-1.el9.noarch\n" +
		"RLEA-2024:3003 enhancement tzdata-2024a-1.el9.noarch\n" +
		"RLSA-2024:4004 Moderate/Sec. kernel-5.14.0-362.8.1.el9_3.x86_64\n" +
		"RLBA-2024:4005 bugfix kernel-5.14.0-362.8.1.el9_3.x86_64\n" +
		"RLXX-2024:5005 mystery strange-1.0-1.el9.x86_64\n" +
		"RLBA-2024:6006 bugfix mixed-1.0-1.el9.noarch\n" +
		"RLXX-2024:6007 mystery mixed-1.0-1.el9.noarch\n")
	got := parseDnfUpdateinfo(out)
	assert.Equal(t, "security", got["openssl"])
	assert.Equal(t, "other", got["tzdata"])
	assert.Equal(t, "security", got["kernel"], "a security advisory wins over a bugfix one")
	assert.Equal(t, "unknown", got["strange"])
	assert.Equal(t, "unknown", got["mixed"], "an advisory it cannot read keeps it unknown, whatever else says other")
	dnf5 := parseDnfUpdateinfo([]byte("FEDORA-2024-aaaa security openssl-1:3.2.1-1.fc40.x86_64\n"))
	assert.Equal(t, "security", dnf5["openssl"], "the word 'security' as the type")

	n := newPkgNode(t)
	n.answ["dnf -q check-update"] = "openssl.x86_64 3.0.7-26.el9 baseos\nnoadvisory.x86_64 2.0-1.el9 baseos\ntzdata.noarch 2024b-1.el9 baseos\n"
	n.answ["dnf -q updateinfo list --updates --cacheonly"] = string(out)
	g := updatesOf(t, n, "dnf")
	assert.Equal(t, map[string]string{"openssl": "security", "noadvisory": "unknown", "tzdata": "other"}, g)
	delete(n.answ, "dnf -q updateinfo list --updates --cacheonly")
	for name, k := range updatesOf(t, n, "dnf") {
		assert.Equal(t, "unknown", k, name+": repositories that cannot be asked say nothing")
	}
}

func TestOtherPackageManagersSayUnknown(t *testing.T) {
	n := newPkgNode(t)
	n.answ["pacman -Qu"] = "linux 6.1-1 -> 6.2-1\n"
	assert.Equal(t, map[string]string{"linux": "unknown"}, updatesOf(t, n, "pacman"))
}

func TestAptRestartFromTheDistributionsOwnFile(t *testing.T) {
	n := newPkgNode(t)
	writeFile(t, n.fs.root, "run/reboot-required", "*** System restart required ***\n")
	writeFile(t, n.fs.root, "run/reboot-required.pkgs", "linux-image-6.5.0-14-generic\nlibc6\n")
	r := collectRestart(context.Background(), n.sysEnv, "apt")
	assert.Equal(t, "yes", r.State)
	assert.Equal(t, []string{"linux-image-6.5.0-14-generic", "libc6"}, r.Reasons)

	m := newPkgNode(t)
	m.answ["dpkg-query -W"] = "ii "
	r = collectRestart(context.Background(), m.sysEnv, "apt")
	assert.Equal(t, "no", r.State, "update-notifier-common would have left the file")

	k := newPkgNode(t) // nothing records a restart on this node
	r = collectRestart(context.Background(), k.sysEnv, "apt")
	assert.Equal(t, "unknown", r.State)
	assert.Contains(t, r.UnknownReason, "update-notifier-common")
}

func kernelNode(t *testing.T, running string, installed ...string) *pkgNode {
	t.Helper()
	n := newPkgNode(t)
	n.answ["dpkg-query -W"] = "ii "
	writeFile(t, n.fs.root, "proc/sys/kernel/osrelease", running+"\n")
	for _, k := range installed {
		require.NoError(t, os.MkdirAll(filepath.Join(n.fs.root, "lib/modules", k), 0o755))
	}
	return n
}

func restartOf(n *pkgNode) *pb.RestartInfo {
	return collectRestart(context.Background(), n.sysEnv, "apt")
}

func TestANewerKernelOfTheRunningFlavourNeedsARestartWhateverElseSays(t *testing.T) {
	n := kernelNode(t, "6.1.0-18-arm64", "6.1.0-18-arm64")
	assert.Equal(t, "no", restartOf(n).State, "the running kernel is the newest one")
	require.NoError(t, os.MkdirAll(filepath.Join(n.fs.root, "lib/modules/6.1.0-20-arm64"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(n.fs.root, "lib/modules/6.1.0-9-arm64"), 0o755))
	r := restartOf(n)
	assert.Equal(t, "yes", r.State)
	require.Len(t, r.Reasons, 1)
	assert.Contains(t, r.Reasons[0], "6.1.0-20-arm64")
}

func TestTheOtherRaspberryPiKernelFlavourIsNotANewerKernel(t *testing.T) {
	// 64-bit Raspberry Pi OS installs both; a Pi 4 runs -v8 and a Pi 5 runs -2712, and neither is newer than the other.
	n := kernelNode(t, "6.12.34+rpt-rpi-v8", "6.12.34+rpt-rpi-v8", "6.12.34+rpt-rpi-2712")
	assert.Equal(t, "no", restartOf(n).State)
	n = kernelNode(t, "6.12.25+rpt-rpi-v8", "6.12.25+rpt-rpi-v8", "6.12.34+rpt-rpi-2712")
	assert.Equal(t, "no", restartOf(n).State, "a newer build of another flavour does not count")
	n = kernelNode(t, "6.12.25+rpt-rpi-v8", "6.12.25+rpt-rpi-v8", "6.12.34+rpt-rpi-v8", "6.12.34+rpt-rpi-2712")
	r := restartOf(n)
	assert.Equal(t, "yes", r.State, "a newer build of the same flavour does")
	assert.Contains(t, r.Reasons[0], "6.12.34+rpt-rpi-v8")
	n = kernelNode(t, "6.1.21-v8+", "6.1.21-v8+", "6.1.21-v7l+")
	assert.Equal(t, "no", restartOf(n).State, "the older Raspberry Pi OS naming too")
}

func TestCloudAndPlainKernelsOfDebianAreDifferentFlavours(t *testing.T) {
	n := kernelNode(t, "6.1.0-18-amd64", "6.1.0-18-amd64", "6.1.0-20-cloud-amd64")
	assert.Equal(t, "no", restartOf(n).State)
	n = kernelNode(t, "6.1.0-18-cloud-amd64", "6.1.0-18-cloud-amd64", "6.1.0-20-amd64", "6.1.0-19-cloud-amd64")
	r := restartOf(n)
	assert.Equal(t, "yes", r.State)
	assert.Contains(t, r.Reasons[0], "6.1.0-19-cloud-amd64")
}

func TestWhenTheKernelFlavourCannotBeWorkedOutANoBecomesUnknown(t *testing.T) {
	n := kernelNode(t, "weird", "7.0.0-1-generic")
	r := restartOf(n)
	assert.Equal(t, "unknown", r.State)
	assert.Contains(t, r.UnknownReason, "weird")
	writeFile(t, n.fs.root, "run/reboot-required", "x")
	assert.Equal(t, "yes", restartOf(n).State, "the distribution's own record still counts")
}

func TestKernelBuildsAreComparedByNumbersNotText(t *testing.T) {
	b := func(r string) kernelBuild { k, ok := parseKernelRelease(r); require.True(t, ok, r); return k }
	assert.True(t, kernelNewer(b("6.1.0-20-arm64"), b("6.1.0-9-arm64")))
	assert.False(t, kernelNewer(b("6.1.0-9-arm64"), b("6.1.0-20-arm64")))
	assert.False(t, kernelNewer(b("6.1.0-18-arm64"), b("6.1.0-18-arm64")))
	assert.True(t, kernelNewer(b("6.12.10+rpt-rpi-v8"), b("6.12.9+rpt-rpi-v8")))
	_, ok := parseKernelRelease("6.1.0")
	assert.False(t, ok, "no flavour to compare")
}

func exitErr(t *testing.T, code string) error {
	t.Helper()
	err := exec.Command("sh", "-c", "exit "+code).Run()
	require.Error(t, err)
	return err
}

func TestDnfRestartFromNeedsRestarting(t *testing.T) {
	run := func(out string, err error) *pb.RestartInfo {
		n := newPkgNode(t)
		n.sysEnv.run = func(context.Context, string, ...string) ([]byte, error) { return []byte(out), err }
		return collectRestart(context.Background(), n.sysEnv, "dnf")
	}
	r := run("Core libraries or services have been updated since boot-up:\n  * kernel\n  * glibc\n\nReboot is required to fully utilize these updates.\n", exitErr(t, "1"))
	assert.Equal(t, "yes", r.State)
	assert.Equal(t, []string{"kernel", "glibc"}, r.Reasons)
	assert.Equal(t, "no", run("No core libraries or services have been updated since boot-up.\nReboot should not be necessary.\n", nil).State)
	assert.Equal(t, "no", run("Reboot should not be necessary.\n", exitErr(t, "1")).State)
	r = run("No such command: needs-restarting\n", exitErr(t, "2"))
	assert.Equal(t, "unknown", r.State)
	assert.Contains(t, r.UnknownReason, "dnf-plugins-core")
	assert.Equal(t, "unknown", run("", errors.New("not found")).State)
}

func TestVersionsCarryTheKindOfEachUpdateAndTheRestartState(t *testing.T) {
	n := aptPkgNode(t)
	n.answ["apt list --upgradable"] = "Listing...\n" +
		"curl/stable-security 8.0.1 arm64 [upgradable from: 7.88.1]\n" +
		"libfoo1/stable 2.0 arm64 [upgradable from: 1.9]\n"
	n.answ["apt-cache policy"] = "     release o=Debian,a=stable-security,n=bookworm-security\n     release o=Debian,a=stable,n=bookworm\n"
	res, err := packageVersions(context.Background(), n.sysEnv, nil)
	require.NoError(t, err)
	kinds := map[string]string{}
	for _, p := range res.Packages {
		kinds[p.Name] = p.Security
	}
	assert.Equal(t, "security", kinds["curl"])
	assert.Equal(t, "other", kinds["libfoo1"])
	require.NotNil(t, res.Restart)
	assert.Equal(t, "unknown", res.Restart.State)
}

func TestASuiteNameTwoArchivesShareIsUnknownWhicheverLineComesLast(t *testing.T) {
	// Debian and the Raspberry Pi OS archive are both served with a suite called "stable".
	debian := "     release o=Debian,a=stable,n=bookworm,l=Debian,c=main,b=arm64\n" +
		"     release o=Debian,a=stable-security,n=bookworm-security,l=Debian-Security,c=main,b=arm64\n"
	pi := "     release o=Raspberry Pi Foundation,a=stable,n=bookworm,l=Raspberry Pi Foundation,c=main,b=arm64\n"
	for name, policy := range map[string]string{"pi last": debian + pi, "pi first": pi + debian} {
		n := newPkgNode(t)
		n.answ["apt list --upgradable"] = "Listing...\nraspi-firmware/stable 1:1.2 arm64 [upgradable from: 1:1.1]\n"
		n.answ["apt-cache policy"] = policy
		assert.Equal(t, map[string]string{"raspi-firmware": "unknown"}, updatesOf(t, n, "apt"), name)
	}
	// When every archive that uses the suite name has a security pocket, it is still "other".
	n := newPkgNode(t)
	n.answ["apt list --upgradable"] = "Listing...\ncurl/stable 8.0 arm64 [upgradable from: 7.9]\n"
	n.answ["apt-cache policy"] = debian + "     release o=Debian,a=stable,n=bookworm,l=Debian,c=contrib,b=arm64\n"
	assert.Equal(t, map[string]string{"curl": "other"}, updatesOf(t, n, "apt"))
}
