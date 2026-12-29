package agent

import (
	"errors"
	"os"
	"path"
	"strings"
)

// A bind mount shows a folder of one place under another name, so a hidden folder (a K3s token folder, /proc) can
// be reached through a name that looks harmless. The browser and the editor therefore look at the node's mount
// table and judge a path by where it really comes from as well as by its name.

// mountRow is one line of /proc/self/mountinfo that matters here.
type mountRow struct {
	dev   string // major:minor of the file system
	root  string // the folder of that file system that is mounted
	point string // where it is mounted
	fs    string // the file system type (proc, sysfs, ext4 ...)
}

// bindPseudoFS are file systems that show the kernel's own state, never files: wherever one is mounted it is not browsed.
var bindPseudoFS = map[string]bool{"proc": true, "sysfs": true, "devtmpfs": true, "devpts": true, "cgroup": true, "cgroup2": true, "securityfs": true, "debugfs": true, "tracefs": true, "configfs": true, "fusectl": true, "pstore": true, "bpf": true}

// maxBindHops bounds how many mounts of mounts are followed.
const maxBindHops = 4

// readMounts reads the mount table. A node without one (a test root, a system with no /proc) has no bind mounts to
// worry about; a table that is there but cannot be read is an error, because then nothing can be ruled out.
func readMounts(e sysEnv) ([]mountRow, error) {
	b, err := os.ReadFile(e.fs.path("/proc/self/mountinfo"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var rows []mountRow
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) < 5 {
			continue
		}
		row := mountRow{dev: f[2], root: unescapeMount(f[3]), point: unescapeMount(f[4])}
		for i, w := range f {
			if w == "-" && i+1 < len(f) {
				row.fs = f[i+1]
				break
			}
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// maxBindPaths bounds the other names that are followed, so a crowded mount table cannot make a request slow.
const maxBindPaths = 64

// aliasesOf are the names under which every other mount of the same file system shows the files at p, one hop:
// the mount that holds p shows a folder of its file system, and any other mount that shows a folder above it shows
// the same files again.
func aliasesOf(rows []mountRow, p string) []string {
	best := -1
	for j, m := range rows {
		if m.point != "/" && under(p, m.point) && (best < 0 || len(m.point) > len(rows[best].point)) {
			best = j
		}
	}
	if best < 0 {
		return nil
	}
	m := rows[best]
	rest := strings.TrimPrefix(p, m.point)
	var out []string
	for _, o := range rows {
		if o.dev != m.dev || o.point == m.point || !under(m.root, o.root) {
			continue
		}
		out = append(out, path.Join(o.point, strings.TrimPrefix(m.root, o.root), rest))
	}
	return out
}

// bindPaths are the other names under which p is reached, following bind mounts of bind mounts a few hops deep.
func bindPaths(rows []mountRow, p string) []string {
	seen := map[string]bool{p: true}
	var out []string
	frontier := []string{p}
	for hop := 0; hop < maxBindHops && len(frontier) > 0; hop++ {
		var next []string
		for _, cur := range frontier {
			for _, a := range aliasesOf(rows, cur) {
				if seen[a] || len(out) >= maxBindPaths {
					continue
				}
				seen[a] = true
				out = append(out, a)
				next = append(next, a)
			}
		}
		frontier = next
	}
	return out
}

// bindReasonIn says why a path is not shown because a bind mount leads to a place that is hidden, or "".
func bindReasonIn(rows []mountRow, p string) string {
	for _, m := range rows {
		if bindPseudoFS[m.fs] && m.point != "/" && under(p, m.point) {
			return "this is on a " + m.fs + " file system, which shows the kernel's state and is not browsed here"
		}
	}
	for _, c := range bindPaths(rows, p) {
		if _, err := cleanFilePath(c); err != nil || fileSecretReason(c) != "" {
			return "this is a bind mount of a place that is not shown (" + c + ")"
		}
	}
	return ""
}

// bindRefusal is bindReasonIn for the live mount table; an unreadable table refuses, since nothing can be ruled out.
func bindRefusal(e sysEnv, p string) string {
	rows, err := readMounts(e)
	if err != nil {
		return "the node's mount table could not be read, so bind mounts of hidden places cannot be ruled out"
	}
	return bindReasonIn(rows, p)
}
