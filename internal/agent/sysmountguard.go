package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// checkMountFolder refuses a mount point that is, or sits behind, a symbolic
// link: /mnt/data linked to /etc would put the mount over /etc. The folder
// (or, if it is not made yet, the folder it goes in) has to resolve to itself.
func checkMountFolder(e sysEnv, mp string) error {
	rootReal, err := filepath.EvalSymlinks(e.fs.path("/"))
	if err != nil {
		return err
	}
	same := func(p string) error {
		got, err := filepath.EvalSymlinks(e.fs.path(p))
		if err != nil {
			return err
		}
		if want := filepath.Join(rootReal, p); got != want {
			return fmt.Errorf("%s is a link to %s; pick a real folder", p, strings.TrimPrefix(got, strings.TrimSuffix(rootReal, "/")))
		}
		return nil
	}
	if _, err := os.Lstat(e.fs.path(mp)); err == nil {
		return same(mp)
	}
	return same(path.Dir(mp))
}

// sharedKind says how a disk is reached when that way lets another machine
// use it too: iSCSI, Fibre Channel or a network block device. "" for a local disk.
func sharedKind(e sysEnv, dev string) string {
	base := path.Base(wholeDisk(dev))
	if strings.HasPrefix(base, "nbd") {
		return "network block device (NBD)"
	}
	dir := e.fs.path("/dev/disk/by-path")
	ents, _ := os.ReadDir(dir)
	for _, ent := range ents {
		target, err := os.Readlink(filepath.Join(dir, ent.Name()))
		if err != nil || path.Base(wholeDisk(path.Join("/dev/disk/by-path", target))) != base {
			continue
		}
		n := ent.Name()
		switch {
		case strings.Contains(n, "iscsi-"):
			return "iSCSI disk"
		case strings.Contains(n, "-fc-") || strings.HasPrefix(n, "fc-"):
			return "Fibre Channel disk"
		}
	}
	// The kernel's own device path names the transport too.
	if real, err := filepath.EvalSymlinks(e.fs.path("/sys/block/" + base)); err == nil {
		switch {
		case strings.Contains(real, "/session"):
			return "iSCSI disk"
		case strings.Contains(real, "/rport-"):
			return "Fibre Channel disk"
		}
	}
	return ""
}

// under says whether p is dir or inside it.
func under(p, dir string) bool {
	dir = strings.TrimSuffix(dir, "/")
	return p == dir || strings.HasPrefix(p, dir+"/")
}

// inUseBy says what, besides a person's files, depends on a mount, or "".
func inUseBy(ctx context.Context, e sysEnv, target, source string) string {
	swaps := readLines(e.fs.path("/proc/swaps"))
	if len(swaps) > 0 {
		swaps = swaps[1:] // the header
	}
	for _, l := range swaps {
		if f := strings.Fields(l); len(f) > 0 && under(unescapeMount(f[0]), target) {
			return "swap is in use on it (" + f[0] + ")"
		}
	}
	for _, p := range exportedPaths(ctx, e) {
		if under(p, target) || under(target, p) {
			return "it is shared over NFS (" + p + ")"
		}
	}
	for name, dir := range dataFolders(e) {
		if under(dir, target) || under(target, dir) {
			return name + " keeps its data in " + dir
		}
	}
	if h := holders(e, source); h != "" {
		return source + " is in use by " + h
	}
	return ""
}

// exportedPaths are the folders the node shares over NFS, from /etc/exports*
// and, where it exists, exportfs.
func exportedPaths(ctx context.Context, e sysEnv) []string {
	var out []string
	files := []string{e.fs.path("/etc/exports")}
	if m, _ := filepath.Glob(e.fs.path("/etc/exports.d/*.exports")); m != nil {
		files = append(files, m...)
	}
	for _, f := range files {
		for _, l := range readLines(f) {
			if f := strings.Fields(strings.SplitN(l, "#", 2)[0]); len(f) > 0 && strings.HasPrefix(f[0], "/") {
				out = append(out, path.Clean(f[0]))
			}
		}
	}
	if e.has("exportfs") {
		cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if b, err := e.run(cctx, "exportfs", "-s"); err == nil {
			for _, l := range strings.Split(string(b), "\n") {
				if f := strings.Fields(l); len(f) > 0 && strings.HasPrefix(f[0], "/") {
					out = append(out, path.Clean(f[0]))
				}
			}
		}
	}
	sort.Strings(out)
	return out
}

var (
	tomlRoot    = regexp.MustCompile(`(?m)^\s*root\s*=\s*["']([^"']+)["']`)
	yamlDataDir = regexp.MustCompile(`(?m)^\s*data-dir:\s*["']?([^"'\s#]+)`)
)

// dataFolders are where Docker, containerd and K3s keep their data, from their
// own configuration as well as their usual places.
func dataFolders(e sysEnv) map[string]string {
	out := map[string]string{"Docker": "/var/lib/docker", "containerd": "/var/lib/containerd", "K3s": "/var/lib/rancher", "the kubelet": "/var/lib/kubelet"}
	var d struct {
		DataRoot string `json:"data-root"`
	}
	if b, err := os.ReadFile(e.fs.path("/etc/docker/daemon.json")); err == nil && json.Unmarshal(b, &d) == nil && strings.HasPrefix(d.DataRoot, "/") {
		out["Docker"+" (configured)"] = path.Clean(d.DataRoot)
	}
	if b, err := os.ReadFile(e.fs.path("/etc/containerd/config.toml")); err == nil {
		if m := tomlRoot.FindSubmatch(b); m != nil && strings.HasPrefix(string(m[1]), "/") {
			out["containerd (configured)"] = path.Clean(string(m[1]))
		}
	}
	cfgs := []string{e.fs.path("/etc/rancher/k3s/config.yaml")}
	if m, _ := filepath.Glob(e.fs.path("/etc/rancher/k3s/config.yaml.d/*.yaml")); m != nil {
		cfgs = append(cfgs, m...)
	}
	for _, f := range cfgs {
		if b, err := os.ReadFile(f); err == nil {
			if m := yamlDataDir.FindSubmatch(b); m != nil && strings.HasPrefix(string(m[1]), "/") {
				out["K3s (configured)"] = path.Clean(string(m[1]))
			}
		}
	}
	return out
}

// holders names what sits on top of a block device (an LVM or RAID volume, a
// mapped device), from the kernel's own list.
func holders(e sysEnv, dev string) string {
	name := path.Base(dev)
	if real, err := filepath.EvalSymlinks(e.fs.path(dev)); err == nil && strings.HasPrefix(path.Base(real), "dm-") {
		name = path.Base(real)
	}
	ents, err := os.ReadDir(e.fs.path("/sys/class/block/" + name + "/holders"))
	if err != nil || len(ents) == 0 {
		return ""
	}
	var names []string
	for _, ent := range ents {
		names = append(names, ent.Name())
	}
	return strings.Join(names, ", ")
}

// fuserWait is how long to wait for fuser; a variable for tests.
var fuserWait = 5 * time.Second

// openFiles names the processes that have files open on a mount. A second
// result says why it could not be checked (fuser missing, or no answer in time).
func openFiles(ctx context.Context, e sysEnv, target string) (procs []string, unchecked string) {
	if !e.has("fuser") {
		return nil, "fuser (the psmisc package) is not installed, so whether anything has files open there was not checked"
	}
	cctx, cancel := context.WithTimeout(ctx, fuserWait)
	defer cancel()
	out, err := e.run(cctx, "fuser", "-m", target)
	if cctx.Err() != nil {
		return nil, "fuser did not answer in time, so whether anything has files open there was not checked"
	}
	if err != nil && len(strings.TrimSpace(string(out))) == 0 {
		return nil, "" // fuser exits 1 when nothing is using the mount
	}
	for _, f := range strings.Fields(string(out)) {
		if pid, err := strconv.Atoi(strings.TrimRight(f, "cefFrmk")); err == nil {
			name := "a process"
			if b, err := os.ReadFile(e.fs.path("/proc/" + strconv.Itoa(pid) + "/comm")); err == nil {
				name = strings.TrimSpace(string(b))
			}
			procs = append(procs, fmt.Sprintf("%s (pid %d)", name, pid))
		}
	}
	return procs, ""
}

// mountReadWait is how long verify waits to read a new mount; a pulled disk
// can hang a read for ever, and that must not hold up every later change.
var mountReadWait = 5 * time.Second

var mountReadDir = os.ReadDir

func readMountedFolder(dir string) error {
	done := make(chan error, 1)
	read := mountReadDir // taken here, so the goroutine does not read the variable
	go func() { _, err := read(dir); done <- err }()
	select {
	case err := <-done:
		return err
	case <-time.After(mountReadWait):
		return fmt.Errorf("reading it took longer than %s; the disk may not be answering", mountReadWait)
	}
}
