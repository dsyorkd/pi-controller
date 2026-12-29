package agent

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The real-tool tests of package restore points run in a throw-away container (PI_PKG_REAL=apt in debian or ubuntu,
// PI_PKG_REAL=dnf in fedora). They build two versions of two small packages, one depending on the other, into a
// repository on local disk, and use the node's real package manager to install the old versions, upgrade, and go back.

// realPkgOps is what differs between package managers in the flow.
type realPkgOps struct {
	mgr       string
	install   func(t *testing.T, versions string)    // install exactly these versions of both packages
	upgrade   func(t *testing.T)                     // upgrade both to the newest
	installed func(t *testing.T, name string) string // the installed version, as the node reports it
	dropOld   func(t *testing.T)                     // remove the old versions from the repository
	check     func(t *testing.T)                     // the package database is consistent
}

const (
	realLib  = "pictl-demo-lib"
	realDemo = "pictl-demo"
)

func realSh(t *testing.T, name string, args ...string) string {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Env = append(os.Environ(), "DEBIAN_FRONTEND=noninteractive", "LC_ALL=C")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s %s: %s", name, strings.Join(args, " "), out)
	return strings.TrimSpace(string(out))
}

// realWait is waitState with the time a real package manager takes on a slow runner.
func realWait(t *testing.T, j *packageJobs, e sysEnv, id string) string {
	t.Helper()
	require.Eventually(t, func() bool { s, _ := j.get(e, id, 0); return s != nil && s.State != jobRunning }, 3*time.Minute, 100*time.Millisecond)
	s, _ := j.get(e, id, 0)
	return s.State
}

func realFlow(t *testing.T, ops realPkgOps, oldV, newV string) {
	ctx := context.Background()
	e := realSysEnv()
	trustedUID = uint32(os.Getuid())
	require.Equal(t, ops.mgr, detectPackageManager(e.has))
	t.Cleanup(func() { _ = os.RemoveAll(restoreDirDefault) })

	ops.install(t, oldV)
	require.Equal(t, oldV, ops.installed(t, realDemo))
	require.Equal(t, oldV, ops.installed(t, realLib))

	// What is installed, what an upgrade would bring, and whether the old version could be had again.
	vs, err := packageVersions(ctx, e, []string{realDemo, realLib})
	require.NoError(t, err)
	require.True(t, vs.RestoreSupported)
	require.Len(t, vs.Packages, 2)
	for _, p := range vs.Packages {
		assert.Equal(t, oldV, strings.Split(p.InstalledVersion, "-")[0], p.Name)
		assert.Contains(t, p.CandidateVersion, newV, p.Name)
		assert.Equal(t, "repo", p.OldSource, p.Name)
	}

	// A restore point before the upgrade.
	rp, err := saveRestorePoint(ctx, e, []string{realDemo, realLib})
	require.NoError(t, err)
	require.NotEmpty(t, rp.Ref)
	require.Len(t, rp.Entries, 2)
	for _, en := range rp.Entries {
		assert.True(t, en.Saved, "%s: %s", en.Name, en.NotSavedReason)
	}

	ops.upgrade(t)
	require.Contains(t, ops.installed(t, realDemo), newV)
	require.Contains(t, ops.installed(t, realLib), newV)

	if ops.dropOld != nil {
		// The repository no longer has the old versions: only the copies kept in the restore point can bring them back.
		ops.dropOld(t)
		assert.NotEmpty(t, savedCopy(e, realDemo, oldV), "the saved copy is what is left")
		assert.NotEmpty(t, savedCopy(e, realLib, oldV))
	}

	j := &packageJobs{exec: realJobExec, dir: t.TempDir()}

	// Putting back only the library would leave the program that needs the newer one without it. Whatever the package
	// manager would do about that (refuse, or move the program too), a package that was not asked for is never
	// changed: the request is refused before it runs, and nothing is different afterwards.
	_, err = j.startFrom(ctx, e, "downgrade", []string{realLib}, false, rp.Ref)
	require.Error(t, err, "a downgrade that would touch another package is not put through")
	pvLib, perr := j.previewFrom(ctx, e, "downgrade", []string{realLib}, rp.Ref)
	if perr == nil {
		assert.NotEmpty(t, pvLib.Refused, "the dry run says why")
	}
	require.Contains(t, ops.installed(t, realLib), newV, "nothing changed")
	require.Contains(t, ops.installed(t, realDemo), newV, "nothing changed")
	t.Logf("only the library: %v / %+v", err, pvLib)

	// Both together, with the dry run first. The second run does the same again and changes nothing more.
	pv, err := j.previewFrom(ctx, e, "downgrade", []string{realDemo, realLib}, rp.Ref)
	require.NoError(t, err)
	assert.True(t, pv.Simulated)
	assert.Empty(t, pv.Refused)
	assert.Empty(t, pv.Removals, "going back removes nothing")
	id, err := j.startFrom(ctx, e, "downgrade", []string{realDemo, realLib}, false, rp.Ref)
	require.NoError(t, err)
	require.Equal(t, jobSucceeded, realWait(t, j, e, id))
	assert.Equal(t, oldV, strings.Split(ops.installed(t, realDemo), "-")[0])
	assert.Equal(t, oldV, strings.Split(ops.installed(t, realLib), "-")[0])
	ops.check(t)
	// The same request again finds both already back: it says so and changes nothing more.
	_, err = j.startFrom(ctx, e, "downgrade", []string{realDemo, realLib}, false, rp.Ref)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "already at the version")
	assert.Equal(t, oldV, strings.Split(ops.installed(t, realDemo), "-")[0])
	ops.check(t)

	// A package that must stay as it is cannot be put back from here.
	_, err = j.startFrom(ctx, e, "downgrade", []string{"libc6"}, false, rp.Ref)
	require.Error(t, err)
}

func TestRealPackageRestoreWithApt(t *testing.T) {
	if os.Getenv("PI_PKG_REAL") != "apt" {
		t.Skip("set PI_PKG_REAL=apt in a throwaway debian or ubuntu container")
	}
	// apt fetches as the unprivileged _apt user, so the repository must be readable by everyone.
	repo, err := os.MkdirTemp("/var/tmp", "pictl-real-repo-")
	require.NoError(t, err)
	require.NoError(t, os.Chmod(repo, 0o755))
	t.Cleanup(func() { _ = os.RemoveAll(repo) })
	build := func(name, version, depends string) {
		tree := filepath.Join(t.TempDir(), name)
		require.NoError(t, os.MkdirAll(filepath.Join(tree, "DEBIAN"), 0o755))
		require.NoError(t, os.MkdirAll(filepath.Join(tree, "usr/share/"+name), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(tree, "usr/share/"+name+"/VERSION"), []byte(version+"\n"), 0o644))
		ctl := fmt.Sprintf("Package: %s\nVersion: %s\nArchitecture: all\nMaintainer: test <test@invalid>\nDescription: a package for the restore point test\n", name, version)
		if depends != "" {
			ctl += "Depends: " + depends + "\n"
		}
		require.NoError(t, os.WriteFile(filepath.Join(tree, "DEBIAN/control"), []byte(ctl), 0o644))
		realSh(t, "dpkg-deb", "--build", "--root-owner-group", tree, filepath.Join(repo, fmt.Sprintf("%s_%s_all.deb", name, version)))
		require.NoError(t, os.Chmod(filepath.Join(repo, fmt.Sprintf("%s_%s_all.deb", name, version)), 0o644))
	}
	build(realLib, "1.0", "")
	build(realLib, "2.0", "")
	build(realDemo, "1.0", realLib+" (>= 1.0)")
	build(realDemo, "2.0", realLib+" (>= 2.0)")
	index := func() {
		cmd := exec.Command("sh", "-c", "cd "+repo+" && dpkg-scanpackages -m . /dev/null > Packages")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
		require.NoError(t, os.Chmod(filepath.Join(repo, "Packages"), 0o644))
		list := "/etc/apt/sources.list.d/pictl-real.list"
		require.NoError(t, os.WriteFile(list, []byte("deb [trusted=yes] file:"+repo+" ./\n"), 0o644))
		// Only this repository is refreshed, so the test needs no network; the agent's own commands read the lists as they are.
		realSh(t, "apt-get", "update", "-o", "Dir::Etc::sourcelist="+list, "-o", "Dir::Etc::sourceparts=-", "-o", "APT::Get::List-Cleanup=0")
	}
	index()
	t.Cleanup(func() {
		_ = exec.Command("apt-get", "-y", "-qq", "remove", realDemo, realLib).Run()
		_ = os.Remove("/etc/apt/sources.list.d/pictl-real.list")
		stale, _ := filepath.Glob("/var/lib/apt/lists/*pictl-real-repo*")
		for _, f := range stale {
			_ = os.Remove(f)
		}
	})
	ver := func(t *testing.T, name string) string {
		return realSh(t, "dpkg-query", "-W", "-f", "${Version}", name)
	}
	realFlow(t, realPkgOps{
		mgr: "apt",
		install: func(t *testing.T, v string) {
			realSh(t, "apt-get", "install", "-y", "-qq", "--allow-downgrades", realDemo+"="+v, realLib+"="+v)
		},
		upgrade:   func(t *testing.T) { realSh(t, "apt-get", "install", "-y", "-qq", realDemo, realLib) },
		installed: ver,
		dropOld: func(t *testing.T) {
			require.NoError(t, os.Remove(filepath.Join(repo, realLib+"_1.0_all.deb")))
			require.NoError(t, os.Remove(filepath.Join(repo, realDemo+"_1.0_all.deb")))
			index()
		},
		check: func(t *testing.T) {
			realSh(t, "dpkg", "--audit")
			realSh(t, "apt-get", "check", "-o", "Dir::Etc::sourcelist=/etc/apt/sources.list.d/pictl-real.list", "-o", "Dir::Etc::sourceparts=-")
		},
	}, "1.0", "2.0")
}

// TestRealPackageRestoreWithDnf is the same flow with rpm packages and dnf (4), in a throw-away rocky or fedora
// container. dnf keeps no saved files here: the old versions come back from the repository by name and version.
func TestRealPackageRestoreWithDnf(t *testing.T) {
	if os.Getenv("PI_PKG_REAL") != "dnf" {
		t.Skip("set PI_PKG_REAL=dnf in a throwaway rocky or fedora container")
	}
	repo, err := os.MkdirTemp("/var/tmp", "pictl-real-repo-")
	require.NoError(t, err)
	require.NoError(t, os.Chmod(repo, 0o755))
	top := t.TempDir()
	t.Cleanup(func() { _ = os.RemoveAll(repo) })
	build := func(name, version, requires string) {
		spec := fmt.Sprintf("Name: %s\nVersion: %s\nRelease: 1\nSummary: a package for the restore point test\nLicense: MIT\nBuildArch: noarch\n", name, version)
		if requires != "" {
			spec += "Requires: " + requires + "\n"
		}
		spec += fmt.Sprintf("%%description\nrestore point test\n%%install\nmkdir -p %%{buildroot}/usr/share/%s\necho %s > %%{buildroot}/usr/share/%s/VERSION\n%%files\n/usr/share/%s/VERSION\n", name, version, name, name)
		p := filepath.Join(top, name+"-"+version+".spec")
		require.NoError(t, os.WriteFile(p, []byte(spec), 0o644))
		realSh(t, "rpmbuild", "-bb", "--define", "_topdir "+top, "--define", "_rpmdir "+repo, p)
	}
	build(realLib, "1.0", "")
	build(realLib, "2.0", "")
	build(realDemo, "1.0", realLib+" >= 1.0")
	build(realDemo, "2.0", realLib+" >= 2.0")
	realSh(t, "sh", "-c", "cp "+repo+"/noarch/*.rpm "+repo+" && rm -r "+repo+"/noarch && chmod -R a+rX "+repo)
	realSh(t, "createrepo_c", repo)
	conf := "/etc/yum.repos.d/pictl-real.repo"
	require.NoError(t, os.WriteFile(conf, []byte("[pictl-real]\nname=pictl-real\nbaseurl=file://"+repo+"\nenabled=1\ngpgcheck=0\nmetadata_expire=never\n"), 0o644))
	realSh(t, "dnf", "-q", "makecache")
	t.Cleanup(func() {
		_ = exec.Command("dnf", "-y", "-q", "remove", realDemo, realLib).Run()
		_ = os.Remove(conf)
	})
	realFlow(t, realPkgOps{
		mgr: "dnf",
		install: func(t *testing.T, v string) {
			realSh(t, "dnf", "-y", "-q", "install", "--allowerasing", realDemo+"-"+v+"-1", realLib+"-"+v+"-1")
		},
		upgrade: func(t *testing.T) { realSh(t, "dnf", "-y", "-q", "upgrade", realDemo, realLib) },
		installed: func(t *testing.T, name string) string {
			return realSh(t, "rpm", "-q", "--qf", "%{VERSION}", name)
		},
		check: func(t *testing.T) { realSh(t, "rpm", "-Va", "--nofiles", realDemo, realLib) },
	}, "1.0", "2.0")
}
