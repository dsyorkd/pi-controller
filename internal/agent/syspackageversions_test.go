package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
)

// pkgNode is a Debian-like node whose package tools answer from a table of command prefixes, and which records what
// it was asked to run. Plenty of free disk space is reported.
type pkgNode struct {
	sysEnv
	mu   sync.Mutex
	ran  []string
	answ map[string]string // command prefix -> output
	fail map[string]bool
	free int64
	// lowAfterDownload, when set, is the free space reported once a package has been downloaded.
	lowAfterDownload int64
	meta             map[string]string // dpkg-deb -f answers by file base name, to make a file say it is another package
	size             map[string]int64  // the size apt-get download --print-uris gives, by "name=version"
}

func newPkgNode(t *testing.T, bins ...string) *pkgNode {
	n := &pkgNode{answ: map[string]string{}, fail: map[string]bool{}, free: 10 << 30, meta: map[string]string{}, size: map[string]int64{}}
	n.sysEnv = fakeEnv(t, append([]string{"apt-get", "dpkg-query", "apt-cache", "dpkg-deb"}, bins...), nil)
	n.statfs = func(string) (int64, int64, int64, error) { return 100 << 30, 0, n.free, nil }
	n.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		key := strings.Join(append([]string{name}, args...), " ")
		n.mu.Lock()
		n.ran = append(n.ran, key)
		n.mu.Unlock()
		for p := range n.fail {
			if strings.HasPrefix(key, p) {
				return []byte("E: failed"), errors.New("exit 100")
			}
		}
		if name == "apt-get" && len(args) == 3 && args[0] == "download" && args[1] == "--print-uris" {
			nv := strings.SplitN(args[2], "=", 2)
			sz := n.size[args[2]]
			if sz == 0 {
				sz = int64(len("deb of " + args[2]))
			}
			return []byte(fmt.Sprintf("'file:///repo/%s' %s %d SHA256:abc\n", aptFileName(nv[0], nv[1], "arm64"), aptFileName(nv[0], nv[1], "arm64"), sz)), nil
		}
		if name == "dpkg-deb" && len(args) >= 2 && args[0] == "-f" {
			base := filepath.Base(args[1])
			if m, ok := n.meta[base]; ok {
				return []byte(m), nil
			}
			parts := strings.Split(strings.TrimSuffix(base, ".deb"), "_")
			if len(parts) == 3 {
				return []byte("Package: " + parts[0] + "\nVersion: " + strings.ReplaceAll(parts[1], "%3a", ":") + "\nArchitecture: " + parts[2] + "\n"), nil
			}
		}
		if name == "sh" && len(args) >= 5 && strings.Contains(args[1], "apt-get download") {
			// "apt-get download name=version" leaves the .deb in the folder it was started in
			nv := strings.SplitN(args[4], "=", 2)
			_ = os.WriteFile(filepath.Join(args[3], aptFileName(nv[0], nv[1], "arm64")), []byte("deb of "+args[4]), 0o600)
			if n.lowAfterDownload > 0 {
				n.free = n.lowAfterDownload
			}
			return nil, nil
		}
		for p, out := range n.answ {
			if strings.HasPrefix(key, p) {
				return []byte(out), nil
			}
		}
		return nil, errors.New("not faked: " + key)
	}
	return n
}

func (n *pkgNode) cache(t *testing.T, name, version, content string) {
	writeFile(t, n.fs.root, "var/cache/apt/archives/"+aptFileName(name, version, "arm64"), content)
}

func (n *pkgNode) commands() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]string(nil), n.ran...)
}

const upgradable = "Listing...\n" +
	"curl/stable 8.0.1 arm64 [upgradable from: 7.88.1]\n" +
	"libfoo1/stable 2.0 arm64 [upgradable from: 1.9]\n" +
	"postgresql-15/stable 15.5 arm64 [upgradable from: 15.4]\n" +
	"linux-image-6.1.0-18-arm64/stable 6.1.99 arm64 [upgradable from: 6.1.90]\n" +
	"libc6/stable 2.37 arm64 [upgradable from: 2.36]\n"

const dpkgOut = "curl\t7.88.1\tarm64\tii \nlibfoo1\t1.9\tarm64\tii \npostgresql-15\t15.4\tarm64\tii \nlinux-image-6.1.0-18-arm64\t6.1.90\tarm64\tii \nlibc6\t2.36\tarm64\tii \n"

const madison = " curl | 7.88.1 | http://deb.debian.org stable/main arm64 Packages\n curl | 8.0.1 | http://deb.debian.org stable/main arm64 Packages\n" +
	" libfoo1 | 2.0 | http://deb.debian.org stable/main arm64 Packages\n"

func aptPkgNode(t *testing.T) *pkgNode {
	n := newPkgNode(t)
	n.answ["apt list --upgradable"] = upgradable
	n.answ["dpkg-query"] = dpkgOut
	n.answ["apt-cache madison"] = madison
	n.cache(t, "libfoo1", "1.9", "old libfoo1 package")
	return n
}

func TestVersionsSayWhereTheOldVersionCouldBeHadAgainAndFlagWhatNeedsCare(t *testing.T) {
	n := aptPkgNode(t)
	res, err := packageVersions(context.Background(), n.sysEnv, nil)
	require.NoError(t, err)
	assert.True(t, res.RestoreSupported)
	assert.Equal(t, "apt", res.PackageManager)
	by := map[string]int{}
	for i, p := range res.Packages {
		by[p.Name] = i
	}
	require.Len(t, res.Packages, 5)
	curl, foo, pg, kern, libc := res.Packages[by["curl"]], res.Packages[by["libfoo1"]], res.Packages[by["postgresql-15"]], res.Packages[by["linux-image-6.1.0-18-arm64"]], res.Packages[by["libc6"]]
	assert.Equal(t, "7.88.1", curl.InstalledVersion)
	assert.Equal(t, "8.0.1", curl.CandidateVersion)
	assert.Equal(t, "repo", curl.OldSource, "the repository still has the installed version")
	assert.Equal(t, "cache", foo.OldSource, "the package cache has it, and the repository does not")
	assert.Equal(t, "none", pg.OldSource)
	assert.True(t, pg.MigratesData)
	assert.False(t, pg.KernelOrFirmware)
	assert.True(t, kern.KernelOrFirmware)
	assert.NotEmpty(t, libc.ProtectedReason, "it cannot be put back from here")
	assert.Empty(t, curl.ProtectedReason)
}

func TestVersionsOfNamedPackagesOnlyAndAPackageThatIsNotInstalledIsLeftOut(t *testing.T) {
	n := aptPkgNode(t)
	res, err := packageVersions(context.Background(), n.sysEnv, []string{"curl", "nothere"})
	require.NoError(t, err)
	require.Len(t, res.Packages, 1)
	assert.Equal(t, "curl", res.Packages[0].Name)
	_, err = packageVersions(context.Background(), n.sysEnv, []string{"--bad"})
	assert.Equal(t, codes.InvalidArgument, code(err))
}

func TestOtherPackageManagersSayRestorePointsAreNotSupported(t *testing.T) {
	for _, bin := range []string{"apk", "pacman", "zypper"} {
		e := fakeEnv(t, []string{bin}, nil)
		res, err := packageVersions(context.Background(), e, nil)
		require.NoError(t, err)
		assert.False(t, res.RestoreSupported, bin)
		assert.Contains(t, res.UnsupportedReason, "not supported", bin)
		rp, err := saveRestorePoint(context.Background(), e, nil)
		require.NoError(t, err)
		assert.False(t, rp.Supported, bin)
		assert.Empty(t, rp.Ref, bin)
	}
	_, _, err := pkgCommand("apk", "downgrade", []string{"x"})
	assert.Equal(t, codes.FailedPrecondition, code(err))
}

func TestARestorePointKeepsCopiesFromTheCacheAndTheRepositoryAndSaysWhatItCouldNotKeep(t *testing.T) {
	n := aptPkgNode(t)
	rp, err := saveRestorePoint(context.Background(), n.sysEnv, nil)
	require.NoError(t, err)
	require.Regexp(t, restoreRefPattern, rp.Ref)
	by := map[string]*struct {
		saved  bool
		source string
		reason string
	}{}
	for _, en := range rp.Entries {
		by[en.Name] = &struct {
			saved  bool
			source string
			reason string
		}{en.Saved, en.Source, en.NotSavedReason}
	}
	assert.Equal(t, "file", by["libfoo1"].source, "copied from the package cache")
	assert.Equal(t, "file", by["curl"].source, "downloaded, because the repository still had it")
	assert.True(t, by["curl"].saved)
	assert.False(t, by["postgresql-15"].saved)
	assert.Contains(t, by["postgresql-15"].reason, "not in the package cache or the repository")
	assert.Positive(t, rp.Bytes)
	b, err := os.ReadFile(filepath.Join(n.fs.root, restoreDirDefault, rp.Ref, aptFileName("libfoo1", "1.9", "arm64")))
	require.NoError(t, err)
	assert.Equal(t, "old libfoo1 package", string(b))
	assert.Contains(t, strings.Join(n.commands(), "\n"), "curl=7.88.1", "the old curl was downloaded")
	fi, err := os.Stat(filepath.Join(n.fs.root, restoreDirDefault, rp.Ref))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), fi.Mode().Perm(), "only root reads the kept packages")
}

func TestARestorePointKeepsTheNewestTwoOnly(t *testing.T) {
	n := aptPkgNode(t)
	var refs []string
	for i := 0; i < 4; i++ {
		rp, err := saveRestorePoint(context.Background(), n.sysEnv, []string{"libfoo1"})
		require.NoError(t, err)
		refs = append(refs, rp.Ref)
		// The ref carries the time to a millionth of a second, which makes the order certain only if it is made so.
		manifestAge(t, n, rp.Ref, i)
		pruneRestorePoints(n.sysEnv, restoreKeep)
	}
	got := manifests(n.sysEnv)
	require.Len(t, got, restoreKeep)
	assert.Equal(t, refs[3], got[0].Ref, "the newest is kept")
	assert.Equal(t, refs[2], got[1].Ref)
	_, err := os.Stat(filepath.Join(n.fs.root, restoreDirDefault, refs[0]))
	assert.True(t, errors.Is(err, os.ErrNotExist), "the oldest is deleted")
}

// manifestAge sets the creation time of a restore point to i seconds after a fixed start, so the order is certain.
func manifestAge(t *testing.T, n *pkgNode, ref string, i int) {
	p := filepath.Join(n.fs.root, restoreDirDefault, ref, "manifest.json")
	b, err := os.ReadFile(p)
	require.NoError(t, err)
	var m restoreManifest
	require.NoError(t, json.Unmarshal(b, &m))
	m.Created = time.Date(2026, 12, 28, 0, 0, i, 0, time.UTC)
	b, err = json.Marshal(m)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(p, b, 0o600))
}

func TestARestorePointStaysUnderItsSizeLimitAndRefusesToFillTheDisk(t *testing.T) {
	n := aptPkgNode(t)
	n.cache(t, "bigone", "1.0", strings.Repeat("x", 100))
	n.answ["dpkg-query"] = "bigone\t1.0\tarm64\tii \nlibfoo1\t1.9\tarm64\tii \n"
	old := maxRestoreBytes
	maxRestoreBytes = 110
	defer func() { maxRestoreBytes = old }()
	rp, err := saveRestorePoint(context.Background(), n.sysEnv, []string{"bigone", "libfoo1"})
	require.NoError(t, err)
	saved := 0
	for _, en := range rp.Entries {
		if en.Saved {
			saved++
		} else {
			assert.Contains(t, en.NotSavedReason, "size limit")
		}
	}
	assert.Equal(t, 1, saved, "the second copy would not fit")

	maxRestoreBytes = old // the disk, not the limit, is what is checked now
	n.free = 1 << 20
	rp, err = saveRestorePoint(context.Background(), n.sysEnv, []string{"libfoo1"})
	require.NoError(t, err)
	require.Len(t, rp.Entries, 1)
	assert.False(t, rp.Entries[0].Saved)
	assert.Contains(t, rp.Entries[0].NotSavedReason, "free disk space")
}

func TestGoingBackUsesTheSavedFileOtherwiseTheNameAndOldVersion(t *testing.T) {
	n := aptPkgNode(t)
	rp, err := saveRestorePoint(context.Background(), n.sysEnv, []string{"libfoo1", "curl"})
	require.NoError(t, err)
	tokens, err := restoreTokens(context.Background(), n.sysEnv, "apt", rp.Ref, []string{"libfoo1", "curl"})
	require.NoError(t, err)
	assert.Equal(t, path.Join(restoreDirDefault, rp.Ref, aptFileName("libfoo1", "1.9", "arm64")), tokens[0])
	assert.Equal(t, path.Join(restoreDirDefault, rp.Ref, aptFileName("curl", "7.88.1", "arm64")), tokens[1])

	// A package whose file was lost is fetched by name and version while the repository has it; otherwise it is refused.
	require.NoError(t, os.Remove(filepath.Join(n.fs.root, restoreDirDefault, rp.Ref, aptFileName("curl", "7.88.1", "arm64"))))
	_, err = restoreTokens(context.Background(), n.sysEnv, "apt", rp.Ref, []string{"curl"})
	assert.Equal(t, codes.FailedPrecondition, code(err), "the saved file is gone")

	_, err = restoreTokens(context.Background(), n.sysEnv, "apt", rp.Ref, []string{"wget"})
	assert.Equal(t, codes.NotFound, code(err))
	_, err = restoreTokens(context.Background(), n.sysEnv, "apt", "rp-1-1", []string{"curl"})
	assert.Equal(t, codes.NotFound, code(err))
	for _, bad := range []string{"", "../etc", "rp-1", "rp-1-1/../../x"} {
		_, err = restoreTokens(context.Background(), n.sysEnv, "apt", bad, []string{"curl"})
		assert.Equal(t, codes.InvalidArgument, code(err), bad)
	}
	_, err = restoreTokens(context.Background(), n.sysEnv, "dnf", rp.Ref, []string{"libfoo1"})
	assert.Equal(t, codes.FailedPrecondition, code(err), "a restore point made with apt is not used with dnf")
}

func TestADowngradeJobHasTheDryRunAndTheRefusalsOfOtherPackageJobs(t *testing.T) {
	argv, sim, err := pkgCommand("apt", "downgrade", []string{"/var/lib/pi-controller/rollback/packages/rp-1-1/x.deb", "curl=7.88.1"})
	require.NoError(t, err)
	assert.Contains(t, argv, "--allow-downgrades")
	assert.Contains(t, argv, "--no-remove", "a downgrade never removes anything")
	assert.Equal(t, []string{"apt-get", "-s", "install", "-o", "Dpkg::Options::=--force-confdef", "-o", "Dpkg::Options::=--force-confold", "-o", dpkgLock, "--allow-downgrades", "/var/lib/pi-controller/rollback/packages/rp-1-1/x.deb", "curl=7.88.1"}, sim)
	dargv, dsim, err := pkgCommand("dnf", "downgrade", []string{"curl-7.88.1"})
	require.NoError(t, err)
	assert.Equal(t, []string{"dnf", "-y", "downgrade", "curl-7.88.1"}, dargv)
	assert.Equal(t, []string{"dnf", "--assumeno", "downgrade", "curl-7.88.1"}, dsim)

	c := protectCtx{}
	assert.NoError(t, checkPackageJob("downgrade", []string{"curl"}, c))
	for _, protected := range []string{"libc6", "systemd", "openssh-server", "k3s", "linux-image-amd64"} {
		err = checkPackageJob("downgrade", []string{protected}, c)
		assert.Equal(t, codes.FailedPrecondition, code(err), protected)
		assert.Contains(t, err.Error(), "not put back to an older version", protected)
	}
	assert.Equal(t, codes.InvalidArgument, code(checkPackageJob("downgrade", nil, c)))
	assert.Equal(t, codes.InvalidArgument, code(checkPackageJob("downgrade", []string{"-bad"}, c)))
	many := make([]string, maxDowngradeNames+1)
	for i := range many {
		many[i] = "p" + strings.Repeat("a", i%5)
	}
	assert.Equal(t, codes.InvalidArgument, code(checkPackageJob("downgrade", many, c)))
}

func TestDowngradePreviewAndStartGoThroughTheDryRunAndRunTheRightCommandTwiceSafely(t *testing.T) {
	n := aptPkgNode(t)
	rp, err := saveRestorePoint(context.Background(), n.sysEnv, []string{"libfoo1"})
	require.NoError(t, err)
	n.answ["apt-get -s install"] = "Inst libfoo1 [2.0] (1.9 stable [arm64])\n"
	n.answ["dpkg-query"] = strings.Replace(n.answ["dpkg-query"], "libfoo1\t1.9", "libfoo1\t2.0", 1) // upgraded since the restore point was made

	var got [][]string
	var mu sync.Mutex
	j := newJobs(t, func(_ context.Context, argv []string, out io.Writer) (int, error) {
		mu.Lock()
		got = append(got, argv)
		mu.Unlock()
		_, _ = out.Write([]byte("Setting up libfoo1 (1.9)\n"))
		return 0, nil
	})
	pv, err := j.previewFrom(context.Background(), n.sysEnv, "downgrade", []string{"libfoo1"}, rp.Ref)
	require.NoError(t, err)
	assert.True(t, pv.Simulated)
	assert.Empty(t, pv.Refused)
	assert.Empty(t, pv.Removals)

	for i := 0; i < 2; i++ { // safe to run twice: the same command each time
		id, err := j.startFrom(context.Background(), n.sysEnv, "downgrade", []string{"libfoo1"}, false, rp.Ref)
		require.NoError(t, err)
		assert.Equal(t, jobSucceeded, waitState(t, j, n.sysEnv, id))
	}
	require.Len(t, got, 2)
	assert.Equal(t, got[0], got[1])
	assert.Contains(t, got[0], "--allow-downgrades")
	assert.Contains(t, got[0], path.Join(restoreDirDefault, rp.Ref, aptFileName("libfoo1", "1.9", "arm64")))

	// A dry run that would remove a protected package refuses the whole thing.
	n.answ["apt-get -s install"] = "Remv openssh-server [1]\n"
	_, err = j.startFrom(context.Background(), n.sysEnv, "downgrade", []string{"libfoo1"}, false, rp.Ref)
	assert.Equal(t, codes.FailedPrecondition, code(err))
	assert.Contains(t, err.Error(), "openssh-server")
	// A restore point that is not on the node is refused before anything runs.
	_, err = j.startFrom(context.Background(), n.sysEnv, "downgrade", []string{"libfoo1"}, false, "rp-9-9")
	assert.Equal(t, codes.NotFound, code(err))
}

func TestDnfVersionsAndRestorePointUseTheHistoryAndTheRepository(t *testing.T) {
	n := newPkgNode(t, "dnf", "rpm")
	has := n.has
	n.has = func(b string) bool { return b != "apt-get" && has(b) } // a Fedora-like node
	n.answ["dnf -q check-update --cacheonly"] = "curl.aarch64  8.0.1-1.fc40  updates\n"
	n.answ["rpm -q"] = "curl\t7.88.1-2.fc40\taarch64\tii\n"
	n.answ["dnf -q repoquery"] = "curl\t7.88.1-2.fc40\ncurl\t8.0.1-1.fc40\n"
	n.answ["dnf -q history list"] = "ID | Command line | Date and time | Action(s) | Altered\n---\n  42 | upgrade -y | 2026-12-28 | Upgrade | 3\n"
	res, err := packageVersions(context.Background(), n.sysEnv, nil)
	require.NoError(t, err)
	require.Len(t, res.Packages, 1)
	assert.Equal(t, "repo", res.Packages[0].OldSource)
	rp, err := saveRestorePoint(context.Background(), n.sysEnv, nil)
	require.NoError(t, err)
	require.Len(t, rp.Entries, 1)
	assert.Equal(t, "repo", rp.Entries[0].Source)
	m := manifests(n.sysEnv)
	require.Len(t, m, 1)
	assert.Equal(t, "42", m[0].HistoryID)
	tokens, err := restoreTokens(context.Background(), n.sysEnv, "dnf", rp.Ref, []string{"curl"})
	require.NoError(t, err)
	assert.Equal(t, []string{"curl-7.88.1-2.fc40"}, tokens)
}

// savedPackage saves a restore point of libfoo1 (from the package cache) and curl (downloaded) and returns it.
func savedPackages(t *testing.T, n *pkgNode) (ref string) {
	rp, err := saveRestorePoint(context.Background(), n.sysEnv, []string{"libfoo1", "curl"})
	require.NoError(t, err)
	return rp.Ref
}

func TestASavedPackageThatWasCutShortOrChangedIsNotInstalledAsRoot(t *testing.T) {
	for name, damage := range map[string]func(p string){
		"cut down to five bytes": func(p string) { require.NoError(t, os.WriteFile(p, []byte("12345"), 0o600)) },
		"same size, other bytes": func(p string) {
			b, err := os.ReadFile(p)
			require.NoError(t, err)
			b[0] ^= 0xff
			require.NoError(t, os.WriteFile(p, b, 0o600))
		},
		"gone": func(p string) { require.NoError(t, os.Remove(p)) },
	} {
		t.Run(name, func(t *testing.T) {
			n := aptPkgNode(t)
			ref := savedPackages(t, n)
			// Both are fine on disk first; damage one of them.
			_, err := restoreTokens(context.Background(), n.sysEnv, "apt", ref, []string{"libfoo1", "curl"})
			require.NoError(t, err)
			damage(filepath.Join(n.fs.root, restoreDirDefault, ref, aptFileName("libfoo1", "1.9", "arm64")))
			_, err = restoreTokens(context.Background(), n.sysEnv, "apt", ref, []string{"curl", "libfoo1"})
			require.Error(t, err, "one bad file refuses the whole request")
			assert.Equal(t, codes.FailedPrecondition, code(err))
			assert.Contains(t, err.Error(), "libfoo1")
			assert.Contains(t, err.Error(), "nothing was put back")
		})
	}
}

func TestASavedPackageThatIsAnotherPackageOrVersionIsRefusedAndSoIsOneThatCannotBeChecked(t *testing.T) {
	n := aptPkgNode(t)
	ref := savedPackages(t, n)
	base := aptFileName("libfoo1", "1.9", "arm64")
	for name, meta := range map[string]string{
		"another name":    "Package: evil\nVersion: 1.9\nArchitecture: arm64\n",
		"another version": "Package: libfoo1\nVersion: 6.6.6\nArchitecture: arm64\n",
		"another arch":    "Package: libfoo1\nVersion: 1.9\nArchitecture: amd64\n",
	} {
		n.meta[base] = meta
		_, err := restoreTokens(context.Background(), n.sysEnv, "apt", ref, []string{"libfoo1"})
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), "not libfoo1 1.9", name)
	}
	delete(n.meta, base)
	_, err := restoreTokens(context.Background(), n.sysEnv, "apt", ref, []string{"libfoo1"})
	require.NoError(t, err)

	// Without the tool that reads a package, a saved file is not trusted.
	has := n.has
	n.has = func(b string) bool { return b != "dpkg-deb" && has(b) }
	_, err = restoreTokens(context.Background(), n.sysEnv, "apt", ref, []string{"libfoo1"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "dpkg-deb is not installed")

	// A restore point from before the checksum was kept is not trusted either.
	n.has = has
	m := manifests(n.sysEnv)[0]
	for i := range m.Entries {
		m.Entries[i].Sum = ""
	}
	b, err := json.Marshal(m)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(n.fs.root, restoreDirDefault, ref, "manifest.json"), b, 0o600))
	_, err = restoreTokens(context.Background(), n.sysEnv, "apt", ref, []string{"libfoo1"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no recorded size and checksum")
}

func TestTheManifestRecordsEachSavedFilesSizeAndChecksum(t *testing.T) {
	n := aptPkgNode(t)
	ref := savedPackages(t, n)
	for _, en := range manifests(n.sysEnv)[0].Entries {
		if en.File == "" {
			continue
		}
		sum, size, err := fileSum(filepath.Join(n.fs.root, restoreDirDefault, ref, en.File))
		require.NoError(t, err)
		assert.Equal(t, sum, en.Sum, en.Name)
		assert.Equal(t, size, en.Bytes, en.Name)
		assert.Len(t, en.Sum, 64)
	}
}

func TestADownloadIsSizedFirstAndTheDiskIsLookedAtAgainAfterwards(t *testing.T) {
	// A big package is not downloaded at all when it would pass the limit or leave too little room.
	n := aptPkgNode(t)
	n.size["curl=7.88.1"] = 900 << 20
	n.free = 1 << 30 // room for 900 MiB would leave less than the margin
	rp, err := saveRestorePoint(context.Background(), n.sysEnv, []string{"curl"})
	require.NoError(t, err)
	require.Len(t, rp.Entries, 1)
	assert.Equal(t, "repo", rp.Entries[0].Source, "no copy was kept; the repository still has the version")
	assert.Contains(t, rp.Entries[0].NotSavedReason, "free disk space")
	for _, c := range n.commands() {
		assert.False(t, strings.HasPrefix(c, "sh -c"), "nothing was downloaded: %s", c)
	}
	n.size["curl=7.88.1"] = 2 << 30
	n.free = 100 << 30
	rp, err = saveRestorePoint(context.Background(), n.sysEnv, []string{"curl"})
	require.NoError(t, err)
	assert.Contains(t, rp.Entries[0].NotSavedReason, "size limit")

	// A disk that fills while the package downloads: the copy is given up and removed.
	n = aptPkgNode(t)
	n.lowAfterDownload = 10 << 20
	rp, err = saveRestorePoint(context.Background(), n.sysEnv, []string{"curl"})
	require.NoError(t, err)
	assert.Equal(t, "repo", rp.Entries[0].Source)
	assert.Contains(t, rp.Entries[0].NotSavedReason, "too full")
	_, err = os.Stat(filepath.Join(n.fs.root, restoreDirDefault, rp.Ref, aptFileName("curl", "7.88.1", "arm64")))
	assert.True(t, errors.Is(err, os.ErrNotExist), "the half-made copy is not left behind")

	// A download that is not the size the repository gave is not kept.
	n = aptPkgNode(t)
	n.size["curl=7.88.1"] = 4
	rp, err = saveRestorePoint(context.Background(), n.sysEnv, []string{"curl"})
	require.NoError(t, err)
	assert.Equal(t, "repo", rp.Entries[0].Source)
	assert.Contains(t, rp.Entries[0].NotSavedReason, "not the size")
}

const dnfDowngradeBoth = `Dependencies resolved.
================================================================================
 Package            Architecture  Version        Repository               Size
================================================================================
Downgrading:
 pictl-demo         noarch        1.0-1          pictl-real              3.0 k
 pictl-demo-lib     noarch        1.0-1          pictl-real              3.0 k

Transaction Summary
================================================================================
Downgrade  2 Packages

Operation aborted.
`

const dnf5Downgrade = `Package                Arch   Version      Repository        Size
Downgrading:
 pictl-demo            noarch 1.0-1        pictl-real     3.0 KiB
   replacing pictl-demo noarch 2.0-1        @System        3.0 KiB
 pictl-demo-lib        noarch 1.0-1        pictl-real     3.0 KiB
   replacing pictl-demo-lib noarch 2.0-1    @System        3.0 KiB

Transaction Summary:
 Downgrading:         2 packages
 Replacing:           2 packages
`

func TestAPutBackRequestThatWouldChangeAnotherPackageIsRefusedWithTheList(t *testing.T) {
	// dnf takes the program back with its library: not asked for, so not done.
	extra, why := otherChanges("dnf", []byte(dnfDowngradeBoth), []string{"pictl-demo-lib"})
	assert.Empty(t, why)
	assert.Equal(t, []string{"pictl-demo"}, extra)
	extra, why = otherChanges("dnf", []byte(dnfDowngradeBoth), []string{"pictl-demo", "pictl-demo-lib"})
	assert.Empty(t, why)
	assert.Empty(t, extra)
	// dnf 5 lays the same plan out with "replacing" rows and a "Transaction Summary:" with a colon.
	extra, why = otherChanges("dnf", []byte(dnf5Downgrade), []string{"pictl-demo-lib"})
	assert.Empty(t, why)
	assert.Equal(t, []string{"pictl-demo"}, extra)
	extra, why = otherChanges("dnf", []byte(dnf5Downgrade), []string{"pictl-demo", "pictl-demo-lib"})
	assert.Empty(t, why)
	assert.Empty(t, extra)
	// every kind of change counts, and a long name on a line of its own is one package
	long := "Installing dependencies:\n a-very-long-package-name-that-wraps\n                noarch 2-1 repo 5 k\nUpgrading:\n up noarch 2-1 repo 1 k\nRemoving:\n gone noarch 1-1 @repo 1 k\nInstalling:\n x noarch 1 repo 1 k\n replacing  y.noarch 1\n\nTransaction Summary\n"
	extra, why = otherChanges("dnf", []byte(long), []string{"x"})
	assert.Empty(t, why)
	assert.Equal(t, []string{"a-very-long-package-name-that-wraps", "gone", "up"}, extra)
	// apt: installs and removals of other packages
	apt := "Inst libfoo1 [2.0] (1.9 repo [arm64])\nInst libbar (3 repo [arm64])\nRemv old [1]\nConf libfoo1 (1.9 repo [arm64])\n"
	extra, why = otherChanges("apt", []byte(apt), []string{"libfoo1"})
	assert.Empty(t, why)
	assert.Equal(t, []string{"libbar", "old"}, extra)

	// Through the dry run of a job: nothing runs.
	for mgr, out := range map[string]string{"dnf": dnfDowngradeBoth, "apt": "Inst pictl-demo [2.0] (1.0 repo [all])\nInst pictl-demo-lib [2.0] (1.0 repo [all])\n"} {
		e := simEnv(t, out, nil)
		_, err := simulatePlan(context.Background(), e, mgr, []string{"x"}, protectCtx{}, []string{"pictl-demo-lib"})
		require.Error(t, err, mgr)
		assert.Equal(t, codes.FailedPrecondition, code(err), mgr)
		assert.Contains(t, err.Error(), "pictl-demo, which was not asked for", mgr)
		_, err = simulatePlan(context.Background(), e, mgr, []string{"x"}, protectCtx{}, []string{"pictl-demo", "pictl-demo-lib"})
		assert.NoError(t, err, mgr)
	}
}

// A dry run that cannot be read is not "nothing else changes".
func TestADryRunThatCannotBeReadRefusesTheRequest(t *testing.T) {
	for name, c := range map[string]struct{ mgr, out string }{
		"dnf: another section title": {"dnf", "Dependencies resolved.\nUpgrading dependents:\n pictl-demo noarch 3 repo 1 k\nDowngrading:\n pictl-demo-lib noarch 1.0-1 repo 3 k\n\nTransaction Summary\n"},
		"dnf: only a title":          {"dnf", "Dependencies resolved.\nSwitching:\n pictl-demo-lib noarch 1.0-1 repo 3 k\n\nTransaction Summary\n"},
		"apt: another action word":   {"apt", "Inst pictl-demo-lib [2.0] (1.0 repo [all])\nPurg pictl-demo [2.0]\n"},
		"apt: other wording":         {"apt", "pictl-demo-lib will be downgraded\nthe following will be removed: pictl-demo\n"},
		"empty":                      {"apt", ""},
		"dnf empty":                  {"dnf", ""},
		"dnf: asked name missing":    {"dnf", "Downgrading:\n other noarch 1 repo 3 k\n\nTransaction Summary\n"},
		"apt: asked name missing":    {"apt", "Inst other [2] (1 repo [all])\n"},
	} {
		t.Run(name, func(t *testing.T) {
			_, why := otherChanges(c.mgr, []byte(c.out), []string{"pictl-demo-lib"})
			assert.NotEmpty(t, why)
			_, err := simulatePlan(context.Background(), simEnv(t, c.out, nil), c.mgr, []string{"x"}, protectCtx{}, []string{"pictl-demo-lib"})
			require.Error(t, err)
			assert.Equal(t, codes.FailedPrecondition, code(err))
			assert.Contains(t, err.Error(), "could not")
		})
	}
}

func TestOtherPackagesThatMovedAreFoundFromTheVersionsBeforeAndAfter(t *testing.T) {
	before := map[string]string{"a:all": "1", "b:arm64": "1", "c:arm64": "1", "lib:all": "2"}
	assert.Empty(t, movedBesides(before, map[string]string{"a:all": "1", "b:arm64": "1", "c:arm64": "1", "lib:all": "1"}, []string{"lib"}))
	assert.Equal(t, []string{"a", "d"}, movedBesides(before, map[string]string{"a:all": "2", "b:arm64": "1", "c:arm64": "1", "lib:all": "1", "d:all": "1"}, []string{"lib"}))
	assert.Equal(t, []string{"b"}, movedBesides(before, map[string]string{"a:all": "1", "c:arm64": "1", "lib:all": "2"}, []string{"lib"}), "removed")
}

func TestADowngradeThatMovedAnotherPackageIsReportedAsFailed(t *testing.T) {
	n := aptPkgNode(t)
	rp, err := saveRestorePoint(context.Background(), n.sysEnv, []string{"libfoo1"})
	require.NoError(t, err)
	n.answ["apt-get -s install"] = "Inst libfoo1 [2.0] (1.9 stable [arm64])\n"
	n.answ["dpkg-query"] = strings.Replace(n.answ["dpkg-query"], "libfoo1\t1.9", "libfoo1\t2.0", 1)
	listing := n.answ["dpkg-query"]
	for name, after := range map[string]string{
		"another version": strings.Replace(listing, "curl\t7.88.1", "curl\t8.0", 1),
		"one removed":     strings.Replace(listing, "curl\t7.88.1\tarm64\tii \n", "", 1),
	} {
		t.Run(name, func(t *testing.T) {
			n.answ["dpkg-query"] = listing
			require.NotEqual(t, listing, after)
			j := newJobs(t, func(_ context.Context, _ []string, out io.Writer) (int, error) {
				n.answ["dpkg-query"] = after // the package manager moved curl too
				_, _ = out.Write([]byte("done\n"))
				return 0, nil
			})
			id, err := j.startFrom(context.Background(), n.sysEnv, "downgrade", []string{"libfoo1"}, false, rp.Ref)
			require.NoError(t, err)
			require.Equal(t, jobFailed, waitState(t, j, n.sysEnv, id))
			s, _ := j.get(n.sysEnv, id, 0)
			assert.Contains(t, s.Error, "not asked for")
			assert.Contains(t, s.Error, "curl")
		})
	}

	// The installed packages cannot be listed before the job: it does not start.
	n.answ["dpkg-query"] = ""
	j := newJobs(t, func(context.Context, []string, io.Writer) (int, error) { t.Fatal("must not run"); return 0, nil })
	_, err = j.startFrom(context.Background(), n.sysEnv, "downgrade", []string{"libfoo1"}, false, rp.Ref)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "could not be listed")
}

func TestAPutBackOfPackagesThatAreAlreadyBackDoesNothingAndIsSaid(t *testing.T) {
	n := aptPkgNode(t)
	rp, err := saveRestorePoint(context.Background(), n.sysEnv, []string{"libfoo1"})
	require.NoError(t, err)
	n.answ["apt-get -s install"] = "Reading package lists...\n0 upgraded, 0 newly installed, 0 to remove.\n" // libfoo1 is at 1.9, the saved version
	j := newJobs(t, func(context.Context, []string, io.Writer) (int, error) { t.Fatal("must not run"); return 0, nil })
	_, err = j.startFrom(context.Background(), n.sysEnv, "downgrade", []string{"libfoo1"}, false, rp.Ref)
	require.Error(t, err)
	assert.Equal(t, codes.FailedPrecondition, code(err))
	assert.Contains(t, err.Error(), "already at the version")
	pv, err := j.previewFrom(context.Background(), n.sysEnv, "downgrade", []string{"libfoo1"}, rp.Ref)
	require.NoError(t, err)
	assert.Contains(t, pv.Refused, "already at the version")
}

func TestAPinnedRestorePointIsNeverPrunedAndPinningCanBeRepeated(t *testing.T) {
	n := aptPkgNode(t)
	var refs []string
	for i := 0; i < 5; i++ {
		rp, err := saveRestorePoint(context.Background(), n.sysEnv, []string{"libfoo1"})
		require.NoError(t, err)
		manifestAge(t, n, rp.Ref, i)
		refs = append(refs, rp.Ref)
		if i == 0 { // the first is pinned by a rollout
			for j := 0; j < 2; j++ { // twice: the same answer
				p, err := setPinned(n.sysEnv, rp.Ref, true, "rollout:7")
				require.NoError(t, err)
				assert.True(t, p.Pinned)
			}
		}
		// A later save prunes: the pinned one stays, and so do the newest two unpinned ones.
		pruneRestorePoints(n.sysEnv, restoreKeep)
	}
	list := listRestorePoints(n.sysEnv)
	var got []string
	for _, p := range list.Points {
		got = append(got, p.Ref)
		assert.Equal(t, p.Ref == refs[0], p.Pinned, p.Ref)
	}
	assert.ElementsMatch(t, []string{refs[0], refs[3], refs[4]}, got)

	// Unpinned, it is pruned like the others (it is the oldest).
	p, err := setPinned(n.sysEnv, refs[0], false, "")
	require.NoError(t, err)
	assert.False(t, p.Pinned)
	_, err = setPinned(n.sysEnv, refs[0], false, "")
	require.NoError(t, err, "unpinning again is fine")
	pruneRestorePoints(n.sysEnv, restoreKeep)
	assert.Len(t, listRestorePoints(n.sysEnv).Points, 2)

	_, err = setPinned(n.sysEnv, "rp-1-1", true, "")
	assert.Equal(t, codes.NotFound, code(err))
	_, err = setPinned(n.sysEnv, "../x", true, "")
	assert.Equal(t, codes.InvalidArgument, code(err))
}

func TestPinnedRestorePointsCountAgainstTheSizeLimit(t *testing.T) {
	n := aptPkgNode(t)
	n.cache(t, "bigone", "1.0", strings.Repeat("x", 100))
	n.answ["dpkg-query"] = "bigone\t1.0\tarm64\tii \n"
	old := maxRestoreBytes
	maxRestoreBytes = 150
	defer func() { maxRestoreBytes = old }()
	first, err := saveRestorePoint(context.Background(), n.sysEnv, []string{"bigone"})
	require.NoError(t, err)
	require.True(t, first.Entries[0].Saved)
	_, err = setPinned(n.sysEnv, first.Ref, true, "rollout:7")
	require.NoError(t, err)
	// Another copy of 100 bytes would be 200 bytes of restore points: not kept, and the reason says so.
	second, err := saveRestorePoint(context.Background(), n.sysEnv, []string{"bigone"})
	require.NoError(t, err)
	assert.NotEqual(t, "file", second.Entries[0].Source)
	assert.Contains(t, second.Entries[0].NotSavedReason, "size limit")
	got := listRestorePoints(n.sysEnv)
	assert.True(t, got.Supported)
	assert.Equal(t, "apt", got.PackageManager)
	require.Len(t, got.Points, 2)
}

func TestARestorePointCanBeDeletedEvenWhenHeldButNotWhileAPackageJobRuns(t *testing.T) {
	n := aptPkgNode(t)
	rp, err := saveRestorePoint(context.Background(), n.sysEnv, []string{"libfoo1"})
	require.NoError(t, err)
	p, err := setPinned(n.sysEnv, rp.Ref, true, "rollout:12")
	require.NoError(t, err)
	assert.Equal(t, "rollout:12", p.PinnedBy)
	assert.Equal(t, "rollout:12", listRestorePoints(n.sysEnv).Points[0].PinnedBy, "kept on disk with the restore point")
	_, err = setPinned(n.sysEnv, rp.Ref, true, "bad\nholder")
	assert.Equal(t, codes.InvalidArgument, code(err))
	p, err = setPinned(n.sysEnv, rp.Ref, false, "")
	require.NoError(t, err)
	assert.Empty(t, p.PinnedBy, "unpinning forgets who held it")
	_, err = setPinned(n.sysEnv, rp.Ref, true, "rollout:12")
	require.NoError(t, err)

	_, err = deleteRestorePoint(n.sysEnv, rp.Ref, func() bool { return true })
	assert.Equal(t, codes.FailedPrecondition, code(err), "a running package job may be using its files")
	assert.Len(t, listRestorePoints(n.sysEnv).Points, 1)
	d, err := deleteRestorePoint(n.sysEnv, rp.Ref, func() bool { return false })
	require.NoError(t, err)
	assert.Equal(t, rp.Ref, d.Ref)
	assert.Empty(t, listRestorePoints(n.sysEnv).Points)
	_, err = os.Stat(filepath.Join(n.fs.root, restoreDirDefault, rp.Ref))
	assert.True(t, errors.Is(err, os.ErrNotExist), "its files are gone")
	_, err = deleteRestorePoint(n.sysEnv, rp.Ref, func() bool { return false })
	assert.Equal(t, codes.NotFound, code(err))
	_, err = deleteRestorePoint(n.sysEnv, "../etc", func() bool { return false })
	assert.Equal(t, codes.InvalidArgument, code(err))
}

func TestABlockedSaveSaysWhichRestorePointsUseTheSpace(t *testing.T) {
	n := aptPkgNode(t)
	n.cache(t, "bigone", "1.0", strings.Repeat("x", 100))
	n.answ["dpkg-query"] = "bigone\t1.0\tarm64\tii \n"
	old := maxRestoreBytes
	maxRestoreBytes = 150
	defer func() { maxRestoreBytes = old }()
	first, err := saveRestorePoint(context.Background(), n.sysEnv, []string{"bigone"})
	require.NoError(t, err)
	_, err = setPinned(n.sysEnv, first.Ref, true, "rollout:7")
	require.NoError(t, err)
	second, err := saveRestorePoint(context.Background(), n.sysEnv, []string{"bigone"})
	require.NoError(t, err)
	reason := second.Entries[0].NotSavedReason
	assert.Contains(t, reason, "size limit")
	assert.Contains(t, reason, first.Ref)
	assert.Contains(t, reason, "held by rollout:7")
}
