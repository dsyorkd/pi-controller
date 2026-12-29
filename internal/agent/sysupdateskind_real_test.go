package agent

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The real-tool tests of what kind an update is and whether the node must restart run in the same throw-away containers
// as the restore point ones (PI_PKG_REAL=apt or dnf). The real package manager lists the updates and says which
// archive offers each one; the agent's reading of that is what is checked.

const (
	kindSec    = "pictl-kind-sec"
	kindBug    = "pictl-kind-bug"
	kindNone   = "pictl-kind-none"
	kindVendor = "pictl-kind-vendor"
	kindAptRP  = "/etc/apt/sources.list.d/pictl-kind.list"
)

func realKinds(t *testing.T, mgr string) map[string]string {
	t.Helper()
	ups, err := collectUpdates(context.Background(), realSysEnv(), mgr)
	require.NoError(t, err)
	got := map[string]string{}
	for _, u := range ups {
		// The container's own archive may offer real updates too; only this test's packages are checked.
		if strings.HasPrefix(u.GetName(), "pictl-kind-") {
			got[u.GetName()] = u.GetSecurity()
		}
	}
	return got
}

func TestRealUpdateKindsWithApt(t *testing.T) {
	if os.Getenv("PI_PKG_REAL") != "apt" {
		t.Skip("set PI_PKG_REAL=apt in a throwaway debian or ubuntu container")
	}
	root, err := os.MkdirTemp("/var/tmp", "pictl-kind-")
	require.NoError(t, err)
	require.NoError(t, os.Chmod(root, 0o755))
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	var lines []string
	// A flat repository whose Release file names the suite (the pocket apt shows beside each update).
	makeRepo := func(name, suite, origin string, pkgs map[string]string) {
		dir := filepath.Join(root, name)
		require.NoError(t, os.MkdirAll(dir, 0o755))
		for pkg, version := range pkgs {
			tree := filepath.Join(t.TempDir(), pkg+version)
			require.NoError(t, os.MkdirAll(filepath.Join(tree, "DEBIAN"), 0o755))
			ctl := fmt.Sprintf("Package: %s\nVersion: %s\nArchitecture: all\nMaintainer: test <test@invalid>\nDescription: a package for the update kind test\n", pkg, version)
			require.NoError(t, os.WriteFile(filepath.Join(tree, "DEBIAN/control"), []byte(ctl), 0o644))
			deb := filepath.Join(dir, fmt.Sprintf("%s_%s_all.deb", pkg, version))
			realSh(t, "dpkg-deb", "--build", "--root-owner-group", tree, deb)
			require.NoError(t, os.Chmod(deb, 0o644))
		}
		realSh(t, "sh", "-c", "cd "+dir+" && dpkg-scanpackages -m . /dev/null > Packages && apt-ftparchive release . > Release.tmp && "+
			fmt.Sprintf("{ printf 'Origin: %s\\nSuite: %s\\nCodename: %s\\n'; cat Release.tmp; } > Release && rm Release.tmp && chmod -R a+rX .", origin, suite, suite))
		lines = append(lines, "deb [trusted=yes] file:"+dir+" ./\n")
		require.NoError(t, os.WriteFile(kindAptRP, []byte(strings.Join(lines, "")), 0o644))
	}
	t.Cleanup(func() { _ = os.Remove(kindAptRP) })
	// Only this test's archives are refreshed, so it needs no network; the agent's own commands read all the sources.
	refresh := func() {
		realSh(t, "apt-get", "update", "-o", "Dir::Etc::sourcelist="+kindAptRP, "-o", "Dir::Etc::sourceparts=-", "-o", "APT::Get::List-Cleanup=0")
	}
	makeRepo("base", "testing", "PictlKind", map[string]string{kindSec: "1.0", kindBug: "1.0", kindVendor: "1.0"})
	refresh()
	realSh(t, "apt-get", "install", "-y", "-qq", kindSec+"=1.0", kindBug+"=1.0", kindVendor+"=1.0")
	t.Cleanup(func() {
		_ = exec.Command("apt-get", "-y", "-qq", "remove", kindSec, kindBug, kindVendor).Run()
		stale, _ := filepath.Glob("/var/lib/apt/lists/*pictl-kind*")
		for _, f := range stale {
			_ = os.Remove(f)
		}
	})
	// The newer versions come from three archives: the security and updates pockets of one origin, and a vendor's.
	makeRepo("updates", "testing-updates", "PictlKind", map[string]string{kindBug: "2.0"})
	makeRepo("security", "testing-security", "PictlKind", map[string]string{kindSec: "2.0"})
	makeRepo("vendor", "stable", "SomeVendor", map[string]string{kindVendor: "2.0"})
	refresh()
	got := realKinds(t, "apt")
	assert.Equal(t, map[string]string{kindSec: "security", kindBug: "other", kindVendor: "unknown"}, got,
		"real apt says which archive offers each update: a security pocket, its sibling pocket of the same origin, and a vendor's archive the node cannot judge")

	// A restart the distribution recorded is read back with its reasons; without one, a node that has no update-notifier
	// cannot say.
	_ = os.Remove("/run/reboot-required")
	r := collectRestart(context.Background(), realSysEnv(), "apt")
	if _, err := exec.LookPath("update-notifier"); err != nil && !strings.HasPrefix(realShOr(t, "dpkg-query", "-W", "-f=${db:Status-Abbrev}", "update-notifier-common"), "ii") {
		assert.Equal(t, "unknown", r.State)
	}
	require.NoError(t, os.WriteFile("/run/reboot-required", []byte("*** System restart required ***\n"), 0o644))
	require.NoError(t, os.WriteFile("/run/reboot-required.pkgs", []byte("libc6\nlinux-image-generic\n"), 0o644))
	t.Cleanup(func() { _ = os.Remove("/run/reboot-required"); _ = os.Remove("/run/reboot-required.pkgs") })
	r = collectRestart(context.Background(), realSysEnv(), "apt")
	assert.Equal(t, "yes", r.State)
	assert.Equal(t, []string{"libc6", "linux-image-generic"}, r.Reasons)
}

// realShOr runs a command and returns what it printed, whether or not it succeeded.
func realShOr(t *testing.T, name string, args ...string) string {
	t.Helper()
	out, _ := exec.Command(name, args...).CombinedOutput()
	return strings.TrimSpace(string(out))
}

const kindUpdateinfo = `<?xml version="1.0"?>
<updates>
  <update from="test@invalid" status="stable" type="security" version="1">
    <id>PICTL-2024:0001</id><title>security fix</title><release>Test</release>
    <issued date="2024-01-01 00:00:00"/><severity>Important</severity><description>fixes a hole</description>
    <pkglist><collection short="test"><name>test</name>
      <package name="%[1]s" version="2.0" release="1" epoch="0" arch="noarch" src="x.src.rpm"><filename>%[1]s-2.0-1.noarch.rpm</filename></package>
    </collection></pkglist>
  </update>
  <update from="test@invalid" status="stable" type="bugfix" version="1">
    <id>PICTL-2024:0002</id><title>bug fix</title><release>Test</release>
    <issued date="2024-01-01 00:00:00"/><description>fixes a bug</description>
    <pkglist><collection short="test"><name>test</name>
      <package name="%[2]s" version="2.0" release="1" epoch="0" arch="noarch" src="x.src.rpm"><filename>%[2]s-2.0-1.noarch.rpm</filename></package>
    </collection></pkglist>
  </update>
</updates>
`

func TestRealUpdateKindsWithDnf(t *testing.T) {
	if os.Getenv("PI_PKG_REAL") != "dnf" {
		t.Skip("set PI_PKG_REAL=dnf in a throwaway rocky or fedora container")
	}
	repo, err := os.MkdirTemp("/var/tmp", "pictl-kind-")
	require.NoError(t, err)
	require.NoError(t, os.Chmod(repo, 0o755))
	top := t.TempDir()
	t.Cleanup(func() { _ = os.RemoveAll(repo) })
	build := func(name, version string) {
		spec := fmt.Sprintf("Name: %s\nVersion: %s\nRelease: 1\nSummary: a package for the update kind test\nLicense: MIT\nBuildArch: noarch\n%%description\nupdate kind test\n%%files\n", name, version)
		p := filepath.Join(top, name+"-"+version+".spec")
		require.NoError(t, os.WriteFile(p, []byte(spec), 0o644))
		realSh(t, "rpmbuild", "-bb", "--define", "_topdir "+top, "--define", "_rpmdir "+repo, p)
	}
	for _, n := range []string{kindSec, kindBug, kindNone} {
		build(n, "1.0")
		build(n, "2.0")
	}
	realSh(t, "sh", "-c", "cp "+repo+"/noarch/*.rpm "+repo+" && rm -r "+repo+"/noarch && chmod -R a+rX "+repo)
	realSh(t, "createrepo_c", repo)
	// Advisories for two of the three updates: one security, one bug fix. The third has none.
	info := filepath.Join(top, "updateinfo.xml")
	require.NoError(t, os.WriteFile(info, []byte(fmt.Sprintf(kindUpdateinfo, kindSec, kindBug)), 0o644))
	realSh(t, "modifyrepo_c", info, filepath.Join(repo, "repodata"))
	conf := "/etc/yum.repos.d/pictl-kind.repo"
	// The old versions are installed from the repository before the newer ones are hidden from the install step.
	require.NoError(t, os.WriteFile(conf, []byte("[pictl-kind]\nname=pictl-kind\nbaseurl=file://"+repo+"\nenabled=1\ngpgcheck=0\nmetadata_expire=never\n"), 0o644))
	t.Cleanup(func() {
		_ = exec.Command("dnf", "-y", "-q", "remove", kindSec, kindBug, kindNone).Run()
		_ = os.Remove(conf)
	})
	realSh(t, "dnf", "-q", "makecache")
	realSh(t, "dnf", "-y", "-q", "install", kindSec+"-1.0-1", kindBug+"-1.0-1", kindNone+"-1.0-1")
	got := realKinds(t, "dnf")
	assert.Equal(t, map[string]string{kindSec: "security", kindBug: "other", kindNone: "unknown"}, got,
		"real dnf updateinfo: a security advisory, a bug fix advisory, and an update no advisory covers")
	r := collectRestart(context.Background(), realSysEnv(), "dnf")
	t.Logf("needs-restarting: state=%s reasons=%v unknown=%s", r.State, r.Reasons, r.UnknownReason)
	assert.Contains(t, []string{"yes", "no"}, r.State, "the real needs-restarting answers (installing dnf-plugins-core is part of the scenario)")
}
