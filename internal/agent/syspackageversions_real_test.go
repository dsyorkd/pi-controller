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
	"google.golang.org/grpc/codes"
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
	// add builds one more package into the repository (depends is its one requirement, or empty) and refreshes the lists.
	add func(t *testing.T, name, version, depends string)
	// present says whether the package is installed.
	present func(t *testing.T, name string) bool
	// install2 installs exactly this version of one package.
	install2 func(t *testing.T, name, version string)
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

// realAptOps builds the test repository with the real dpkg tools and returns what drives it.
func realAptOps(t *testing.T) realPkgOps {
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
	return realPkgOps{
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
		add: func(t *testing.T, name, version, depends string) {
			build(name, version, depends)
			index()
			t.Cleanup(func() { _ = exec.Command("apt-get", "-y", "-qq", "remove", name).Run() })
		},
		install2: func(t *testing.T, name, v string) {
			realSh(t, "apt-get", "install", "-y", "-qq", "--allow-downgrades", name+"="+v)
		},
		present: func(t *testing.T, name string) bool {
			return strings.Contains(realShOK("dpkg-query", "-W", "-f", "${Status}", name), "install ok installed")
		},
	}
}

func TestRealPackageRestoreWithApt(t *testing.T) {
	if os.Getenv("PI_PKG_REAL") != "apt" {
		t.Skip("set PI_PKG_REAL=apt in a throwaway debian or ubuntu container")
	}
	realFlow(t, realAptOps(t), "1.0", "2.0")
}

func TestRealUpgradeOnlyWithApt(t *testing.T) {
	if os.Getenv("PI_PKG_REAL") != "apt" {
		t.Skip("set PI_PKG_REAL=apt in a throwaway debian or ubuntu container")
	}
	realUpgradeOnlyFlow(t, realAptOps(t), "1.0", "2.0")
}

// TestRealPackageRestoreWithDnf is the same flow with rpm packages and dnf (4), in a throw-away rocky or fedora
// container. dnf keeps no saved files here: the old versions come back from the repository by name and version.
func realDnfOps(t *testing.T) realPkgOps {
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
	return realPkgOps{
		mgr: "dnf",
		install: func(t *testing.T, v string) {
			realSh(t, "dnf", "-y", "-q", "install", "--allowerasing", realDemo+"-"+v+"-1", realLib+"-"+v+"-1")
		},
		upgrade: func(t *testing.T) { realSh(t, "dnf", "-y", "-q", "upgrade", realDemo, realLib) },
		installed: func(t *testing.T, name string) string {
			return realSh(t, "rpm", "-q", "--qf", "%{VERSION}", name)
		},
		check: func(t *testing.T) { realSh(t, "rpm", "-Va", "--nofiles", realDemo, realLib) },
		add: func(t *testing.T, name, version, depends string) {
			build(name, version, depends)
			realSh(t, "sh", "-c", "cp "+repo+"/noarch/*.rpm "+repo+" 2>/dev/null; rm -rf "+repo+"/noarch; chmod -R a+rX "+repo)
			realSh(t, "createrepo_c", "--update", repo)
			realSh(t, "dnf", "-q", "clean", "metadata")
			realSh(t, "dnf", "-q", "makecache")
			t.Cleanup(func() { _ = exec.Command("dnf", "-y", "-q", "remove", name).Run() })
		},
		install2: func(t *testing.T, name, v string) {
			realSh(t, "dnf", "-y", "-q", "install", "--allowerasing", name+"-"+v+"-1")
		},
		present: func(t *testing.T, name string) bool { return exec.Command("rpm", "-q", name).Run() == nil },
	}
}

func TestRealPackageRestoreWithDnf(t *testing.T) {
	if os.Getenv("PI_PKG_REAL") != "dnf" {
		t.Skip("set PI_PKG_REAL=dnf in a throwaway rocky or fedora container")
	}
	realFlow(t, realDnfOps(t), "1.0", "2.0")
}

func TestRealUpgradeOnlyWithDnf(t *testing.T) {
	if os.Getenv("PI_PKG_REAL") != "dnf" {
		t.Skip("set PI_PKG_REAL=dnf in a throwaway rocky or fedora container")
	}
	realUpgradeOnlyFlow(t, realDnfOps(t), "1.0", "2.0")
}

// realShOK is realSh for a probe: the output, or empty when the command fails.
func realShOK(name string, args ...string) string {
	out, _ := exec.Command(name, args...).CombinedOutput()
	return strings.TrimSpace(string(out))
}

// realUpgradeOnlyFlow proves the "upgrade only these packages" job against the node's own package manager: the named
// package moves and the others do not, a plan that would pull anything else in is refused before anything changes,
// and a package that is not installed or a new dependency is refused too.
func realUpgradeOnlyFlow(t *testing.T, ops realPkgOps, oldV, newV string) {
	ctx := context.Background()
	e := realSysEnv()
	trustedUID = uint32(os.Getuid())
	require.Equal(t, ops.mgr, detectPackageManager(e.has))
	t.Cleanup(func() { _ = os.RemoveAll(restoreDirDefault) })
	j := &packageJobs{exec: realJobExec, dir: t.TempDir()}
	newer := func(t *testing.T, name string) bool { return strings.Contains(ops.installed(t, name), newV) }

	// 1. Upgrading the library leaves the program that uses it alone (its old version still works with it).
	ops.install(t, oldV)
	id, err := j.startFrom(ctx, e, "upgrade_only", []string{realLib}, false, "")
	require.NoError(t, err)
	require.Equal(t, jobSucceeded, realWait(t, j, e, id))
	assert.True(t, newer(t, realLib), "the named package moved")
	assert.Equal(t, oldV, strings.Split(ops.installed(t, realDemo), "-")[0], "the other package did not")
	ops.check(t)

	// 2. The program's new version needs the new library: upgrading it alone would pull the library in, which was not
	// asked for. It is refused, with the library named, before anything changed.
	ops.install(t, oldV)
	require.Equal(t, oldV, strings.Split(ops.installed(t, realLib), "-")[0])
	_, err = j.startFrom(ctx, e, "upgrade_only", []string{realDemo}, false, "")
	require.Error(t, err, "a plan that pulls in another package is not put through")
	assert.Equal(t, codes.FailedPrecondition, code(err))
	assert.Contains(t, err.Error(), realLib, "the extra package is named")
	assert.Contains(t, err.Error(), "nothing was changed")
	assert.Equal(t, oldV, strings.Split(ops.installed(t, realDemo), "-")[0], "nothing changed")
	assert.Equal(t, oldV, strings.Split(ops.installed(t, realLib), "-")[0], "nothing changed")
	// The preview says the same thing in a form the planner reads: the library is an installed package that would also
	// change, and naming it leaves nothing else.
	prev, err := j.previewFrom(ctx, e, "upgrade_only", []string{realDemo}, "")
	require.NoError(t, err)
	assert.Empty(t, prev.Refused)
	assert.Equal(t, []string{realLib}, prev.AlsoChanges)
	assert.Empty(t, prev.AlsoInstalls)
	prev, err = j.previewFrom(ctx, e, "upgrade_only", []string{realDemo, realLib}, "")
	require.NoError(t, err)
	assert.Empty(t, prev.AlsoChanges)
	// Naming both is what was planned: it goes through.
	id, err = j.startFrom(ctx, e, "upgrade_only", []string{realDemo, realLib}, false, "")
	require.NoError(t, err)
	require.Equal(t, jobSucceeded, realWait(t, j, e, id))
	assert.True(t, newer(t, realDemo) && newer(t, realLib))
	ops.check(t)

	// 3. A package whose new version needs one that is not installed: the new dependency is refused, named.
	ops.add(t, "pictl-app", "1.0", "")
	ops.install2(t, "pictl-app", "1.0")
	ops.add(t, "pictl-newdep", "1.0", "")
	ops.add(t, "pictl-app", "2.0", "pictl-newdep")
	prev, err = j.previewFrom(ctx, e, "upgrade_only", []string{"pictl-app"}, "")
	require.NoError(t, err)
	assert.Equal(t, []string{"pictl-newdep"}, prev.AlsoInstalls, "a new package is reported as new, which a rollback cannot take away")
	assert.Empty(t, prev.AlsoChanges)
	_, err = j.startFrom(ctx, e, "upgrade_only", []string{"pictl-app"}, false, "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "pictl-newdep")
	assert.False(t, ops.present(t, "pictl-newdep"), "the new dependency was not installed")
	assert.Equal(t, "1.0", strings.Split(ops.installed(t, "pictl-app"), "-")[0])
	// And a name that is not installed at all is not installed by an upgrade.
	_, err = j.startFrom(ctx, e, "upgrade_only", []string{"pictl-newdep"}, false, "")
	require.Error(t, err)
	assert.False(t, ops.present(t, "pictl-newdep"))
}
