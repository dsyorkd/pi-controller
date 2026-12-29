package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// Restore points for packages: before an upgrade the installed versions are written down, with a copy of each old
// package where one can be had, so a package can be put back to the version it had. Only apt and dnf are supported;
// on any other package manager the answer is "not supported", so a plan can mark the node "no rollback".
const (
	restoreDirDefault = "/var/lib/pi-controller/rollback/packages"
	restoreKeep       = 2         // restore points kept per node; older ones are deleted
	restoreMargin     = 256 << 20 // free space that must stay free after a download
	maxVersionNames   = 500
	maxDowngradeNames = 500
)

// maxRestoreBytes caps what one restore point keeps on the node. A variable so tests can lower it.
var maxRestoreBytes = int64(1 << 30)

var (
	restoreRefPattern = regexp.MustCompile(`^rp-[0-9]+-[0-9]+$`)
	// versionPattern is what Debian and RPM versions are made of; it cannot start with a dash, so it is never an option.
	versionPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.+~:_-]{0,100}$`)
	archPattern    = regexp.MustCompile(`^[A-Za-z0-9_]{1,20}$`)
)

type restoreEntry struct {
	Name   string `json:"name"`
	Old    string `json:"old"`
	New    string `json:"new,omitempty"`
	Arch   string `json:"arch,omitempty"`
	File   string `json:"file,omitempty"` // the saved package, relative to the restore point's folder
	Repo   bool   `json:"repo,omitempty"` // the old version was still in the repository when this was saved
	Bytes  int64  `json:"bytes,omitempty"`
	Sum    string `json:"sha256,omitempty"` // SHA-256 of the saved file, checked again before it is installed
	Reason string `json:"reason,omitempty"`
}

type restoreManifest struct {
	Ref       string         `json:"ref"`
	Manager   string         `json:"manager"`
	Created   time.Time      `json:"created"`
	Pinned    bool           `json:"pinned,omitempty"`     // pruning never deletes a pinned restore point
	PinnedBy  string         `json:"pinned_by,omitempty"`  // who holds it, as given when it was pinned
	HistoryID string         `json:"history_id,omitempty"` // dnf: the newest transaction when this was saved
	Entries   []restoreEntry `json:"entries"`
}

var restoreMu sync.Mutex

func restoreDir(e sysEnv) string { return e.fs.path(restoreDirDefault) }

// restoreSupport says whether this package manager can make a restore point, and why not.
func restoreSupport(mgr string) (bool, string) {
	switch mgr {
	case "apt", "dnf":
		return true, ""
	case "":
		return false, "no package manager was found on this node, so restore points are not supported"
	}
	return false, "restore points are not supported with " + mgr + ", so an upgrade on this node cannot be rolled back"
}

var kernelFirmwarePatterns = []string{
	"linux-image*", "linux-modules*", "linux-headers*", "linux-firmware*", "linux-rpi*", "kernel", "kernel-*", "raspberrypi-kernel*",
	"raspberrypi-bootloader*", "raspi-firmware", "rpi-eeprom*", "firmware-*", "grub*", "u-boot*", "shim*", "intel-microcode", "amd64-microcode",
}

var migratesDataPatterns = []string{
	"postgresql*", "mariadb*", "mysql*", "percona*", "mongodb*", "docker*", "containerd*", "etcd*", "influxdb*", "couchdb*", "cassandra*", "rabbitmq*",
	"timescaledb*", "elasticsearch*", "opensearch*",
}

func matchesAny(patterns []string, name string) bool {
	n := strings.ToLower(name)
	for _, p := range patterns {
		if ok, _ := path.Match(p, n); ok {
			return true
		}
	}
	return false
}

// pkgFact is what the node's package database says about one installed package.
type pkgFact struct{ version, arch string }

// installedVersions reads the installed version of each named package. A package that is not installed is absent.
func installedVersions(ctx context.Context, e sysEnv, mgr string, names []string) map[string]pkgFact {
	out := map[string]pkgFact{}
	var raw []byte
	switch mgr {
	case "apt":
		raw, _ = e.run(ctx, "dpkg-query", append([]string{"-W", "-f", "${Package}\t${Version}\t${Architecture}\t${db:Status-Abbrev}\n"}, names...)...)
	case "dnf":
		raw, _ = e.run(ctx, "rpm", append([]string{"-q", "--qf", "%{NAME}\t%{VERSION}-%{RELEASE}\t%{ARCH}\tii\n"}, names...)...)
	}
	for _, line := range strings.Split(string(raw), "\n") {
		f := strings.Split(line, "\t")
		if len(f) < 4 || !strings.HasPrefix(f[3], "ii") || !packageName.MatchString(f[0]) || !versionPattern.MatchString(f[1]) {
			continue
		}
		if _, dup := out[f[0]]; dup { // a package for two architectures: the first is the one a name alone means
			continue
		}
		out[f[0]] = pkgFact{version: f[1], arch: f[2]}
	}
	return out
}

// repoVersions says which of the versions the package manager can still fetch from its repositories, from its own
// cache of the lists (nothing is refreshed). The result is keyed by name and version.
func repoVersions(ctx context.Context, e sysEnv, mgr string, names []string) map[string]bool {
	out := map[string]bool{}
	for len(names) > 0 {
		n := names
		if len(n) > 50 {
			n = n[:50]
		}
		names = names[len(n):]
		switch mgr {
		case "apt":
			raw, _ := e.run(ctx, "apt-cache", append([]string{"madison"}, n...)...)
			for _, line := range strings.Split(string(raw), "\n") {
				if f := strings.Split(line, "|"); len(f) >= 3 {
					out[strings.TrimSpace(f[0])+"="+strings.TrimSpace(f[1])] = true
				}
			}
		case "dnf":
			raw, _ := e.run(ctx, "dnf", append([]string{"-q", "repoquery", "--cacheonly", "--showduplicates", "--qf", "%{name}\t%{version}-%{release}\n"}, n...)...)
			for _, line := range strings.Split(string(raw), "\n") {
				if f := strings.Split(line, "\t"); len(f) == 2 {
					out[strings.TrimSpace(f[0])+"="+strings.TrimSpace(f[1])] = true
				}
			}
		}
	}
	return out
}

// aptFileName is how apt names a package in its cache: a colon in the version becomes %3a.
func aptFileName(name, version, arch string) string {
	return name + "_" + strings.ReplaceAll(version, ":", "%3a") + "_" + arch + ".deb"
}

func cachedDeb(e sysEnv, name string, f pkgFact) string {
	p := path.Join("/var/cache/apt/archives", aptFileName(name, f.version, f.arch))
	if fi, err := os.Stat(e.fs.path(p)); err == nil && fi.Mode().IsRegular() {
		return p
	}
	return ""
}

// manifests lists the restore points on the node, newest first.
func manifests(e sysEnv) []restoreManifest {
	ents, err := os.ReadDir(restoreDir(e))
	if err != nil {
		return nil
	}
	var out []restoreManifest
	for _, d := range ents {
		if !d.IsDir() || !restoreRefPattern.MatchString(d.Name()) {
			continue
		}
		b, err := os.ReadFile(filepath.Join(restoreDir(e), d.Name(), "manifest.json"))
		if err != nil {
			continue
		}
		var m restoreManifest
		if json.Unmarshal(b, &m) != nil || m.Ref != d.Name() {
			continue
		}
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created.After(out[j].Created) })
	return out
}

// savedCopy is a kept package file for the name and version, in any restore point, or "".
func savedCopy(e sysEnv, name, version string) string {
	for _, m := range manifests(e) {
		for _, en := range m.Entries {
			if en.Name == name && en.Old == version && en.File != "" {
				p := filepath.Join(restoreDir(e), m.Ref, en.File)
				if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() {
					return p
				}
			}
		}
	}
	return ""
}

// versionTargets is the list of packages a request is about: the names given, or every upgradable package.
func versionTargets(ctx context.Context, e sysEnv, mgr string, names []string) (list []string, newer, kinds map[string]string, truncated bool, err error) {
	newer, kinds = map[string]string{}, map[string]string{}
	ups, uerr := collectUpdates(ctx, e, mgr)
	for _, u := range ups {
		newer[u.GetName()] = u.GetNewVersion()
		kinds[u.GetName()] = u.GetSecurity()
	}
	if len(names) == 0 {
		if uerr != nil {
			return nil, nil, nil, false, status.Errorf(codes.FailedPrecondition, "the upgradable packages could not be listed: %v", uerr)
		}
		for _, u := range ups {
			names = append(names, u.GetName())
		}
	}
	seen := map[string]bool{}
	for _, n := range names {
		if !packageName.MatchString(n) {
			return nil, nil, nil, false, status.Errorf(codes.InvalidArgument, "%q is not a valid package name", n)
		}
		if seen[n] {
			continue
		}
		seen[n] = true
		list = append(list, n)
	}
	sort.Strings(list)
	if len(list) > maxVersionNames {
		list, truncated = list[:maxVersionNames], true
	}
	return list, newer, kinds, truncated, nil
}

// packageVersions answers GetPackageVersions.
func packageVersions(ctx context.Context, e sysEnv, names []string) (*pb.PackageVersionsResponse, error) {
	mgr := detectPackageManager(e.has)
	ok, why := restoreSupport(mgr)
	res := &pb.PackageVersionsResponse{PackageManager: mgr, RestoreSupported: ok, UnsupportedReason: why, Restart: collectRestart(ctx, e, mgr)}
	if !ok {
		return res, nil
	}
	list, newer, kinds, truncated, err := versionTargets(ctx, e, mgr, names)
	if err != nil {
		return nil, err
	}
	res.Truncated = truncated
	have := installedVersions(ctx, e, mgr, list)
	repo := repoVersions(ctx, e, mgr, list)
	pc := newProtectCtx(e)
	for _, n := range list {
		f, installed := have[n]
		if !installed {
			continue
		}
		info := &pb.PackageVersionInfo{
			Name: n, InstalledVersion: f.version, CandidateVersion: f.version,
			KernelOrFirmware: matchesAny(kernelFirmwarePatterns, n), MigratesData: matchesAny(migratesDataPatterns, n),
			ProtectedReason: pc.protectedReason(n, f.version), OldSource: "none",
		}
		if v := newer[n]; v != "" {
			info.CandidateVersion = v
			info.Security = kinds[n]
		}
		switch {
		case savedCopy(e, n, f.version) != "":
			info.OldSource = "saved"
		case mgr == "apt" && cachedDeb(e, n, f) != "":
			info.OldSource = "cache"
		case repo[n+"="+f.version]:
			info.OldSource = "repo"
		}
		res.Packages = append(res.Packages, info)
	}
	return res, nil
}

// freeBytes is the space left where the restore points are kept (or the nearest folder above that exists).
func freeBytes(e sysEnv, dir string) (int64, error) {
	for p := dir; ; p = filepath.Dir(p) {
		if _, err := os.Stat(p); err == nil {
			_, _, avail, err := e.statfs(p)
			return avail, err
		}
		if p == "/" || p == "." || p == e.fs.root {
			return 0, os.ErrNotExist
		}
	}
}

func copyFile(src, dst string) (int64, error) {
	in, err := os.Open(src)
	if err != nil {
		return 0, err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(out, in)
	if err == nil {
		err = out.Sync()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(dst)
	}
	return n, err
}

// fileSum is the SHA-256 and size of a file, and makes sure its data is on disk.
func fileSum(p string) (sum string, size int64, err error) {
	f, err := os.Open(p)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	size, err = io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	if err = f.Sync(); err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), size, nil
}

// printedSize reads the size a repository gives for a package from "apt-get download --print-uris", whose line is
// 'uri' file size hash. It is 0 when the line cannot be read.
func printedSize(out []byte, wantName string) int64 {
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) >= 3 && strings.HasPrefix(f[0], "'") && strings.HasSuffix(f[1], ".deb") && strings.HasPrefix(f[1], wantName+"_") {
			if n, err := strconv.ParseInt(f[2], 10, 64); err == nil && n > 0 {
				return n
			}
		}
	}
	return 0
}

// roomFor checks that size more bytes fit under the restore point's limit and leave the margin free on the disk.
func roomFor(e sysEnv, dir string, used, size int64) string {
	if used+size > maxRestoreBytes {
		return "the restore points kept on this node would grow past their size limit"
	}
	if free, err := freeBytes(e, dir); err != nil || free < size+restoreMargin {
		return "there is not enough free disk space to keep a copy"
	}
	return ""
}

// keepOldPackage puts a copy of the installed package in the restore point's folder where one can be had: from the
// package cache, or downloaded (the repository may no longer have it). The size is known before anything is
// copied or downloaded, the free space is checked again afterwards, and the file is synced to disk. It returns the
// file name, size and SHA-256, or why nothing was kept.
func keepOldPackage(ctx context.Context, e sysEnv, dir, name string, f pkgFact, used int64, repo bool) (file string, size int64, sum, reason string) {
	if !archPattern.MatchString(f.arch) {
		return "", 0, "", "its architecture could not be read"
	}
	file = aptFileName(name, f.version, f.arch)
	dst := filepath.Join(dir, file)
	if src := cachedDeb(e, name, f); src != "" {
		fi, err := os.Stat(e.fs.path(src))
		if err != nil {
			return "", 0, "", "the cached package could not be read"
		}
		if why := roomFor(e, dir, used, fi.Size()); why != "" {
			return "", 0, "", why
		}
		if _, err := copyFile(e.fs.path(src), dst); err != nil {
			return "", 0, "", "the copy failed: " + err.Error()
		}
	} else {
		if !repo {
			return "", 0, "", "the old version is not in the package cache or the repository"
		}
		// The repository says how big the package is before it is downloaded.
		out, err := e.run(ctx, "apt-get", "download", "--print-uris", name+"="+f.version)
		want := printedSize(out, name)
		if err != nil || want == 0 {
			return "", 0, "", "the size of the old package could not be found, so it was not downloaded"
		}
		if why := roomFor(e, dir, used, want); why != "" {
			return "", 0, "", why
		}
		out, err = e.run(ctx, "sh", "-c", `cd "$1" && exec apt-get download "$2"`, "sh", dir, name+"="+f.version)
		if err != nil {
			_ = os.Remove(dst)
			return "", 0, "", "it could not be downloaded: " + firstLine(string(out), err)
		}
		if fi, err := os.Stat(dst); err != nil || fi.Size() != want {
			_ = os.Remove(dst)
			return "", 0, "", "the download is not the size the repository gave"
		}
	}
	sum, size, err := fileSum(dst)
	if err == nil {
		err = syncDir(dir)
	}
	if err != nil {
		_ = os.Remove(dst)
		return "", 0, "", "the copy could not be written to disk: " + err.Error()
	}
	// The disk may have filled while the copy was made: look again, and give the copy up rather than leave no room.
	if free, ferr := freeBytes(e, dir); ferr != nil || free < restoreMargin {
		_ = os.Remove(dst)
		return "", 0, "", "the disk would be left too full"
	}
	if used+size > maxRestoreBytes {
		_ = os.Remove(dst)
		return "", 0, "", "the restore points kept on this node would grow past their size limit"
	}
	return file, size, sum, ""
}

// savedFileProblem checks a kept package before it is given to the package manager as root: its size and SHA-256
// are those written down when it was saved, and the package inside is the one, at the version and architecture,
// that the restore point says. It returns what is wrong, or "".
func savedFileProblem(ctx context.Context, e sysEnv, mgr, p string, en restoreEntry) string {
	fi, err := os.Stat(p)
	if err != nil || !fi.Mode().IsRegular() {
		return "the saved package file is gone"
	}
	if en.Sum == "" || en.Bytes <= 0 {
		return "the saved package has no recorded size and checksum"
	}
	if fi.Size() != en.Bytes {
		return fmt.Sprintf("the saved package is %d bytes, not the %d bytes that were saved", fi.Size(), en.Bytes)
	}
	sum, _, err := fileSum(p)
	if err != nil || sum != en.Sum {
		return "the saved package does not match its checksum"
	}
	var args []string
	var tool string
	switch mgr {
	case "apt":
		tool, args = "dpkg-deb", []string{"-f", p, "Package", "Version", "Architecture"}
	case "dnf":
		tool, args = "rpm", []string{"-qp", "--qf", "%{NAME}\n%{VERSION}-%{RELEASE}\n%{ARCH}\n", p}
	default:
		return "restore points are not supported with " + mgr
	}
	if !e.has(tool) {
		return tool + " is not installed, so the saved package cannot be checked"
	}
	out, err := e.run(ctx, tool, args...)
	if err != nil {
		return "the saved package could not be read: " + firstLine(string(out), err)
	}
	var name, version, arch string
	if mgr == "apt" {
		for _, line := range strings.Split(string(out), "\n") {
			k, v, ok := strings.Cut(line, ": ")
			if !ok {
				continue
			}
			switch k {
			case "Package":
				name = strings.TrimSpace(v)
			case "Version":
				version = strings.TrimSpace(v)
			case "Architecture":
				arch = strings.TrimSpace(v)
			}
		}
	} else if f := strings.Split(strings.TrimSpace(string(out)), "\n"); len(f) == 3 {
		name, version, arch = f[0], f[1], f[2]
	}
	if name != en.Name || version != en.Old || (en.Arch != "" && arch != en.Arch && arch != "all" && arch != "noarch") {
		return fmt.Sprintf("the saved package is %s %s (%s), not %s %s (%s)", name, version, arch, en.Name, en.Old, en.Arch)
	}
	return ""
}

// dnfHistoryID is the id of the newest transaction in dnf's history, or "".
func dnfHistoryID(ctx context.Context, e sysEnv) string {
	out, _ := e.run(ctx, "dnf", "-q", "history", "list")
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) > 0 {
			if _, err := strconv.Atoi(f[0]); err == nil {
				return f[0]
			}
		}
	}
	return ""
}

// saveRestorePoint writes down the installed versions of the packages and keeps what it can of the old packages.
func saveRestorePoint(ctx context.Context, e sysEnv, names []string) (*pb.RestorePoint, error) {
	mgr := detectPackageManager(e.has)
	ok, why := restoreSupport(mgr)
	res := &pb.RestorePoint{PackageManager: mgr, Supported: ok, UnsupportedReason: why}
	if !ok {
		return res, nil
	}
	restoreMu.Lock()
	defer restoreMu.Unlock()
	list, newer, _, _, err := versionTargets(ctx, e, mgr, names)
	if err != nil {
		return nil, err
	}
	have := installedVersions(ctx, e, mgr, list)
	repo := repoVersions(ctx, e, mgr, list)
	ref := fmt.Sprintf("rp-%d-%d", time.Now().Unix(), time.Now().Nanosecond()%1000000)
	dir := filepath.Join(restoreDir(e), ref)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, status.Errorf(codes.Internal, "the restore point's folder could not be made: %v", err)
	}
	m := restoreManifest{Ref: ref, Manager: mgr, Created: time.Now().UTC()}
	if mgr == "dnf" {
		m.HistoryID = dnfHistoryID(ctx, e)
	}
	// The restore points that stay (pinned ones, and the newest unpinned one when this makes another) count together
	// against the size limit and the free space.
	base := survivingBytes(e, restoreKeep-1)
	var used int64
	for _, n := range list {
		f, installed := have[n]
		if !installed {
			continue
		}
		en := restoreEntry{Name: n, Old: f.version, New: newer[n], Arch: f.arch, Repo: repo[n+"="+f.version]}
		if mgr == "apt" {
			file, size, sum, reason := keepOldPackage(ctx, e, dir, n, f, base+used, en.Repo)
			if reason != "" && (strings.Contains(reason, "size limit") || strings.Contains(reason, "free disk space") || strings.Contains(reason, "too full")) {
				reason += spaceUsers(e)
			}
			en.File, en.Bytes, en.Sum, en.Reason = file, size, sum, reason
			used += size
		} else if !en.Repo {
			en.Reason = "the old version is no longer in the repository"
		}
		m.Entries = append(m.Entries, en)
	}
	if err := writeManifest(dir, m); err != nil {
		_ = os.RemoveAll(dir)
		return nil, status.Errorf(codes.Internal, "the restore point could not be written: %v", err)
	}
	pruneRestorePoints(e, restoreKeep)
	res.Ref, res.Bytes, res.CreatedAt = ref, used, timestamppb.New(m.Created)
	res.Entries = restoreEntriesPB(m.Entries)
	return res, nil
}

// restoreEntriesPB is a restore point's entries as the API shows them.
func restoreEntriesPB(entries []restoreEntry) []*pb.RestorePointEntry {
	var out []*pb.RestorePointEntry
	for _, en := range entries {
		re := &pb.RestorePointEntry{Name: en.Name, OldVersion: en.Old, NewVersion: en.New, Bytes: en.Bytes, NotSavedReason: en.Reason}
		switch {
		case en.File != "":
			re.Saved, re.Source = true, "file"
		case en.Repo:
			// No copy was kept (the reason is given), but the repository still has the old version.
			re.Saved, re.Source = true, "repo"
		}
		out = append(out, re)
	}
	return out
}

// listRestorePoints is the restore points kept on the node, newest first. It only reads.
func listRestorePoints(e sysEnv) *pb.ListRestorePointsResponse {
	mgr := detectPackageManager(e.has)
	ok, why := restoreSupport(mgr)
	res := &pb.ListRestorePointsResponse{PackageManager: mgr, Supported: ok, UnsupportedReason: why}
	for _, m := range manifests(e) {
		if m.Manager != mgr {
			continue // made with another package manager: it cannot be used here
		}
		p := restorePointPB(m, ok, "")
		res.Points = append(res.Points, p)
	}
	return res
}

// ListRestorePoints lists the restore points kept on the node.
func (s *AgentService) ListRestorePoints(_ context.Context, _ *pb.ListRestorePointsRequest) (*pb.ListRestorePointsResponse, error) {
	return listRestorePoints(realSysEnv()), nil
}

// pruneRestorePoints deletes all but the newest keep restore points that are not pinned. A pinned one is never
// deleted, and does not count among the newest.
func pruneRestorePoints(e sysEnv, keep int) {
	kept := 0
	for _, m := range manifests(e) {
		if m.Pinned {
			continue
		}
		if kept++; kept > keep {
			_ = os.RemoveAll(filepath.Join(restoreDir(e), m.Ref))
		}
	}
}

// writeManifest writes a restore point's manifest to disk, replacing the old one all at once.
func writeManifest(dir string, m restoreManifest) error {
	b, err := json.MarshalIndent(m, "", " ")
	if err != nil {
		return err
	}
	return atomicWrite(filepath.Join(dir, "manifest.json"), b, 0o600)
}

// setPinned pins or unpins a restore point. Doing it again changes nothing.
func setPinned(e sysEnv, ref string, pinned bool, holder string) (*pb.RestorePoint, error) {
	if len(holder) > 100 || strings.ContainsAny(holder, "\r\n\x00") {
		return nil, status.Error(codes.InvalidArgument, "the holder is not a short single line")
	}
	if !restoreRefPattern.MatchString(ref) {
		return nil, status.Error(codes.InvalidArgument, "give the restore point")
	}
	restoreMu.Lock()
	defer restoreMu.Unlock()
	for _, m := range manifests(e) {
		if m.Ref != ref {
			continue
		}
		if holder = strings.TrimSpace(holder); m.Pinned != pinned || (pinned && m.PinnedBy != holder) {
			m.Pinned = pinned
			m.PinnedBy = ""
			if pinned {
				m.PinnedBy = holder
			}
			if err := writeManifest(filepath.Join(restoreDir(e), ref), m); err != nil {
				return nil, status.Errorf(codes.Internal, "the restore point could not be updated: %v", err)
			}
		}
		return restorePointPB(m, true, ""), nil
	}
	return nil, status.Errorf(codes.NotFound, "the restore point %s is not on this node", ref)
}

// restorePointPB is a stored restore point as the API shows it.
func restorePointPB(m restoreManifest, supported bool, why string) *pb.RestorePoint {
	p := &pb.RestorePoint{Ref: m.Ref, PackageManager: m.Manager, Supported: supported, UnsupportedReason: why,
		Entries: restoreEntriesPB(m.Entries), CreatedAt: timestamppb.New(m.Created), Pinned: m.Pinned, PinnedBy: m.PinnedBy}
	for _, en := range m.Entries {
		p.Bytes += en.Bytes
	}
	return p
}

// PinRestorePoint keeps a restore point from being pruned.
func (s *AgentService) PinRestorePoint(_ context.Context, req *pb.RestorePointRef) (*pb.RestorePoint, error) {
	return setPinned(realSysEnv(), req.GetRef(), true, req.GetHolder())
}

// UnpinRestorePoint lets a restore point be pruned again.
func (s *AgentService) UnpinRestorePoint(_ context.Context, req *pb.RestorePointRef) (*pb.RestorePoint, error) {
	return setPinned(realSysEnv(), req.GetRef(), false, "")
}

// DeleteRestorePoint deletes a restore point, pinned or not.
func (s *AgentService) DeleteRestorePoint(_ context.Context, req *pb.RestorePointRef) (*pb.RestorePoint, error) {
	return deleteRestorePoint(realSysEnv(), req.GetRef(), packageJobRunning)
}

// packageJobRunning says whether a package job is running here: it may be reading a saved package file.
func packageJobRunning() bool {
	agentJobs.mu.Lock()
	defer agentJobs.mu.Unlock()
	return agentJobs.runningMessage() != ""
}

// deleteRestorePoint removes a restore point and its saved files. A person asked for it, so a pinned one goes too; it
// is refused only while a package job runs, which may be going back to it.
func deleteRestorePoint(e sysEnv, ref string, jobRunning func() bool) (*pb.RestorePoint, error) {
	if !restoreRefPattern.MatchString(ref) {
		return nil, status.Error(codes.InvalidArgument, "give the restore point")
	}
	restoreMu.Lock()
	defer restoreMu.Unlock()
	for _, m := range manifests(e) {
		if m.Ref != ref {
			continue
		}
		if jobRunning() {
			return nil, status.Error(codes.FailedPrecondition, "a package job is running on this node and may be using this restore point; wait for it to finish")
		}
		if err := os.RemoveAll(filepath.Join(restoreDir(e), ref)); err != nil {
			return nil, status.Errorf(codes.Internal, "the restore point could not be deleted: %v", err)
		}
		return restorePointPB(m, true, ""), nil
	}
	return nil, status.Errorf(codes.NotFound, "the restore point %s is not on this node", ref)
}

// spaceUsers names the restore points on the node with their sizes and who holds them, for the reason a copy could
// not be kept: a person can then see what to delete.
func spaceUsers(e sysEnv) string {
	var parts []string
	for _, m := range manifests(e) {
		var n int64
		for _, en := range m.Entries {
			n += en.Bytes
		}
		p := fmt.Sprintf("%s (%s", m.Ref, restoreSize(n))
		if m.Pinned {
			p += ", held"
			if m.PinnedBy != "" {
				p += " by " + m.PinnedBy
			}
		}
		parts = append(parts, p+")")
		if len(parts) == 5 {
			parts = append(parts, "…")
			break
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return "; the restore points on this node are " + strings.Join(parts, ", ")
}

func restoreSize(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	default:
		return fmt.Sprintf("%d KiB", (n+1023)/1024)
	}
}

// restoreTokens turns the names to put back into what the package manager is given: a saved package file where one
// is kept, otherwise the name with the old version. It refuses a name the restore point does not hold.
func restoreTokens(ctx context.Context, e sysEnv, mgr, ref string, names []string) ([]string, error) {
	if ok, why := restoreSupport(mgr); !ok {
		return nil, status.Error(codes.FailedPrecondition, why)
	}
	if !restoreRefPattern.MatchString(ref) {
		return nil, status.Error(codes.InvalidArgument, "give the restore point to go back to")
	}
	var m *restoreManifest
	for _, c := range manifests(e) {
		if c.Ref == ref {
			cc := c
			m = &cc
		}
	}
	if m == nil {
		return nil, status.Errorf(codes.NotFound, "the restore point %s is not on this node (only the newest %d are kept)", ref, restoreKeep)
	}
	if m.Manager != mgr {
		return nil, status.Errorf(codes.FailedPrecondition, "the restore point was made with %s, not %s", m.Manager, mgr)
	}
	byName := map[string]restoreEntry{}
	for _, en := range m.Entries {
		byName[en.Name] = en
	}
	var tokens []string
	for _, n := range names {
		en, ok := byName[n]
		if !ok {
			return nil, status.Errorf(codes.NotFound, "%s is not in restore point %s", n, ref)
		}
		if !versionPattern.MatchString(en.Old) {
			return nil, status.Errorf(codes.FailedPrecondition, "the saved version of %s is not one that can be installed", n)
		}
		switch {
		case en.File != "":
			p := filepath.Join(restoreDir(e), ref, en.File)
			// A saved file is installed as root, so it is checked first, and one bad file refuses the whole request.
			if why := savedFileProblem(ctx, e, mgr, p, en); why != "" {
				return nil, status.Errorf(codes.FailedPrecondition, "%s: %s, so nothing was put back", n, why)
			}
			tokens = append(tokens, path.Join(restoreDirDefault, ref, en.File)) // the path as the package manager sees it
		case !en.Repo:
			return nil, status.Errorf(codes.FailedPrecondition, "the old version of %s was not kept and is not in the repository: %s", n, en.Reason)
		case mgr == "apt":
			tokens = append(tokens, n+"="+en.Old)
		default:
			tokens = append(tokens, n+"-"+en.Old)
		}
	}
	return tokens, nil
}

// GetPackageVersions says what is installed, what an upgrade would bring and whether the old version can be had again.
func (s *AgentService) GetPackageVersions(ctx context.Context, req *pb.GetPackageVersionsRequest) (*pb.PackageVersionsResponse, error) {
	return packageVersions(ctx, realSysEnv(), req.GetPackages())
}

// SaveRestorePoint records the installed versions of packages and keeps copies of the old packages where it can.
func (s *AgentService) SaveRestorePoint(ctx context.Context, req *pb.SaveRestorePointRequest) (*pb.RestorePoint, error) {
	return saveRestorePoint(ctx, realSysEnv(), req.GetPackages())
}

var (
	// aptAction is the shape of a line of apt's dry run that names a package and what happens to it.
	aptAction = regexp.MustCompile(`^([A-Z][a-z]{3}) (\S+) [\[(]`)
	// dnfHeading is a table section title of dnf's dry run (dnf 4 and 5): "Downgrading:", "Installing dependencies:" ...
	dnfHeading = regexp.MustCompile(`^[A-Z][A-Za-z ]*:$`)
)

// dnfKnownHeadings are the section titles whose rows are packages the change touches. Any other title is refused,
// because a dependent could be listed under it while the requested packages look fine.
var dnfKnownHeadings = map[string]bool{
	"Installing:": true, "Installing dependencies:": true, "Installing weak dependencies:": true,
	"Upgrading:": true, "Downgrading:": true, "Reinstalling:": true, "Replacing:": true,
	"Removing:": true, "Removing dependent packages:": true, "Removing unused dependencies:": true,
}

// touchedPackages reads a dry run of a downgrade and returns every package it would install, upgrade, downgrade or
// remove. A line or section it does not recognise, or a dry run in which a requested package does not appear, is
// "unreadable": the result says why, and the request is then refused rather than guessed at.
func touchedPackages(mgr string, out []byte) (names map[string]bool, unreadable string) {
	names = map[string]bool{}
	switch mgr {
	case "apt":
		for _, l := range strings.Split(string(out), "\n") {
			m := aptAction.FindStringSubmatch(l)
			if m == nil {
				continue
			}
			switch m[1] {
			case "Inst", "Remv":
				names[m[2]] = true
			case "Conf": // configuring a package that is already counted
			default:
				return nil, "the dry run has an action it does not know (" + strings.TrimSpace(l) + ")"
			}
		}
	case "dnf":
		section, wrapped, summary := false, false, false
		for _, l := range strings.Split(string(out), "\n") {
			t := strings.TrimSpace(l)
			switch {
			case strings.HasPrefix(t, "Transaction Summary"):
				section, wrapped, summary = false, false, true
				continue
			case summary || t == "" || strings.HasPrefix(t, "="):
				if t == "" {
					section, wrapped = false, false
				}
				continue
			case dnfHeading.MatchString(t):
				if !dnfKnownHeadings[t] {
					return nil, "the dry run has a section it does not know (" + t + ")"
				}
				section, wrapped = true, false
				continue
			}
			if !section || strings.HasPrefix(t, "Package ") || strings.HasPrefix(t, "replacing") {
				continue
			}
			if wrapped { // the rest of a row whose long name had a line to itself
				wrapped = false
				continue
			}
			f := strings.Fields(t)
			names[f[0]] = true
			wrapped = len(f) == 1
		}
	default:
		return nil, "restore points are not supported with " + mgr
	}
	return names, ""
}

// otherChanges checks a dry run against the packages a request names: it returns the sorted list of other packages
// the change would touch, or why the dry run cannot be trusted (it does not show every requested package, or has
// something this code does not recognise).
func otherChanges(mgr string, out []byte, allowed []string) (extra []string, unreadable string) {
	touched, why := touchedPackages(mgr, out)
	if why != "" {
		return nil, why
	}
	ok := map[string]bool{}
	for _, n := range allowed {
		ok[n] = true
		if !touched[n] {
			return nil, "the dry run does not show " + n + " being put back, so it cannot be checked"
		}
	}
	for n := range touched {
		if !ok[n] {
			extra = append(extra, n)
		}
	}
	sort.Strings(extra)
	return extra, ""
}

// extraChanges lists what a dry run would change besides the allowed packages. Unlike otherChanges it does not need
// every allowed package to show up: one that an earlier upgrade already brought in is simply not touched again.
func extraChanges(mgr string, out []byte, allowed []string) (extra []string, unreadable string) {
	touched, why := touchedPackages(mgr, out)
	if why != "" {
		return nil, why
	}
	ok := map[string]bool{}
	for _, n := range allowed {
		ok[n] = true
	}
	for n := range touched {
		if !ok[n] {
			extra = append(extra, n)
		}
	}
	sort.Strings(extra)
	return extra, ""
}

// allInstalled is every installed package with its version, keyed by name and architecture; ok is false when the
// list could not be read.
func allInstalled(ctx context.Context, e sysEnv, mgr string) (map[string]string, bool) {
	var raw []byte
	var err error
	switch mgr {
	case "apt":
		raw, err = e.run(ctx, "dpkg-query", "-W", "-f", "${Package}\t${Version}\t${Architecture}\t${db:Status-Abbrev}\n")
	case "dnf":
		raw, err = e.run(ctx, "rpm", "-qa", "--qf", "%{NAME}\t%{VERSION}-%{RELEASE}\t%{ARCH}\tii\n")
	}
	out := map[string]string{}
	for _, line := range strings.Split(string(raw), "\n") {
		if f := strings.Split(line, "\t"); len(f) >= 4 && strings.HasPrefix(f[3], "ii") {
			out[f[0]+":"+f[2]] = f[1]
		}
	}
	return out, err == nil && len(out) > 0
}

// movedBesides lists (sorted, at most 10) the packages other than named whose version differs between two lists,
// or that were added or removed.
func movedBesides(before, after map[string]string, named []string) []string {
	skip := map[string]bool{}
	for _, n := range named {
		skip[n] = true
	}
	seen := map[string]bool{}
	for k, v := range before {
		if a, ok := after[k]; !ok || a != v {
			seen[strings.SplitN(k, ":", 2)[0]] = true
		}
	}
	for k := range after {
		if _, ok := before[k]; !ok {
			seen[strings.SplitN(k, ":", 2)[0]] = true
		}
	}
	var moved []string
	for n := range seen {
		if !skip[n] {
			moved = append(moved, n)
		}
	}
	sort.Strings(moved)
	if len(moved) > 10 {
		moved = append(moved[:10], "…")
	}
	return moved
}

// stillToPutBack is the part of names that is not already at the version the restore point has. A request for
// packages that are all back already has nothing to do, and the dry run of one that is partly done shows only the rest.
func stillToPutBack(ctx context.Context, e sysEnv, mgr, ref string, names []string) []string {
	old := map[string]string{}
	for _, m := range manifests(e) {
		if m.Ref == ref {
			for _, en := range m.Entries {
				old[en.Name] = en.Old
			}
		}
	}
	have := installedVersions(ctx, e, mgr, names)
	var left []string
	for _, n := range names {
		if v, ok := have[n]; !ok || v.version != old[n] {
			left = append(left, n)
		}
	}
	return left
}

const alreadyBackMessage = "these packages are already at the version in this restore point, so there is nothing to put back"

// survivingBytes is the size of the restore points pruning would keep if keep unpinned ones are kept besides the pinned ones.
func survivingBytes(e sysEnv, keep int) int64 {
	var total int64
	kept := 0
	for _, m := range manifests(e) {
		if !m.Pinned {
			if kept++; kept > keep {
				continue
			}
		}
		for _, en := range m.Entries {
			total += en.Bytes
		}
	}
	return total
}
