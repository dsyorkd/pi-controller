package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// Swap: what the node swaps to (files, partitions, zram), and one swap file of ours that can be made and taken
// away again. The file is always the same path, so nothing a person types ever becomes a path. Only a swap file
// made from here (its line in /etc/fstab ends with a marker) is taken away from here.

const (
	swapFile     = "/var/lib/pi-controller/swap"
	fstabFile    = "/etc/fstab"
	swapMarker   = "# pi-controller"
	swapMinMB    = 64
	swapMaxMB    = 16384
	procSwaps    = "/proc/swaps"
	procMeminfo  = "/proc/meminfo"
	swapSafeFS   = "ext2 ext3 ext4 xfs"
	swapKeepFree = 0.5 // at most half of the free space is used
)

type swapItem struct {
	name      string
	kind      string
	sizeKB    int64
	usedKB    int64
	priority  int32
	zram      bool
	nameClean string
}

func readSwaps(e sysEnv) []swapItem {
	b, err := os.ReadFile(e.fs.path(procSwaps))
	if err != nil {
		return nil
	}
	var out []swapItem
	for i, l := range strings.Split(string(b), "\n") {
		f := strings.Fields(l)
		if i == 0 || len(f) < 5 {
			continue
		}
		size, _ := strconv.ParseInt(f[2], 10, 64)
		used, _ := strconv.ParseInt(f[3], 10, 64)
		prio, _ := strconv.ParseInt(f[4], 10, 32)
		out = append(out, swapItem{name: f[0], kind: f[1], sizeKB: size, usedKB: used, priority: int32(prio), zram: strings.Contains(f[0], "zram")})
	}
	return out
}

// meminfoKB reads one number from /proc/meminfo, in kB.
func meminfoKB(e sysEnv, key string) int64 {
	b, err := os.ReadFile(e.fs.path(procMeminfo))
	if err != nil {
		return 0
	}
	for _, l := range strings.Split(string(b), "\n") {
		if k, v, ok := strings.Cut(l, ":"); ok && k == key {
			f := strings.Fields(v)
			if len(f) > 0 {
				n, _ := strconv.ParseInt(f[0], 10, 64)
				return n
			}
		}
	}
	return 0
}

type swapFstabRow struct {
	raw    string
	ending string
	spec   string
	vfs    string
	ours   bool
}

func readFstab(e sysEnv) (lines []swapFstabRow, ok bool, problem string) {
	p := e.fs.path(fstabFile)
	fi, err := os.Lstat(p)
	if err != nil {
		return nil, false, fstabFile + " could not be read: " + err.Error()
	}
	if !fi.Mode().IsRegular() {
		return nil, false, fstabFile + " is a link or not a plain file"
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, false, fstabFile + " could not be read: " + err.Error()
	}
	rest := string(b)
	for rest != "" {
		i := strings.IndexByte(rest, '\n')
		var raw, end string
		if i < 0 {
			raw, rest = rest, ""
		} else {
			raw, end, rest = rest[:i], "\n", rest[i+1:]
		}
		l := swapFstabRow{raw: raw, ending: end}
		body, comment, _ := strings.Cut(raw, "#")
		if f := strings.Fields(body); len(f) >= 3 {
			l.spec, l.vfs = f[0], f[2]
			l.ours = strings.TrimSpace(comment) == strings.TrimPrefix(swapMarker, "# ") && l.vfs == "swap"
		}
		lines = append(lines, l)
	}
	return lines, true, ""
}

func swapTools(e sysEnv) bool {
	return e.has("mkswap") && e.has("swapon") && e.has("swapoff") && e.has("fallocate")
}

// swapFS is the filesystem type that would hold the swap file (the mount with the longest path that contains it)
// and the free bytes there.
func swapFS(e sysEnv) (fstype string, free int64) {
	best := -1
	if m, err := parseMounts(e.fs); err == nil {
		for _, x := range m {
			t := strings.TrimSuffix(x.target, "/")
			if (swapFile == t || strings.HasPrefix(swapFile, t+"/") || x.target == "/") && len(t) > best {
				best, fstype = len(t), x.fstype
			}
		}
	}
	if _, _, avail, err := e.statfs(filepath.Dir(filepath.Dir(swapFile))); err == nil {
		free = avail
	} else if _, _, avail, err := e.statfs("/"); err == nil {
		free = avail
	}
	return fstype, free
}

func collectSwap(_ context.Context, e sysEnv) *pb.GetSwapResponse {
	r := &pb.GetSwapResponse{MemoryKb: meminfoKB(e, "MemTotal"), AvailableKb: meminfoKB(e, "MemAvailable")}
	for _, s := range readSwaps(e) {
		r.Devices = append(r.Devices, &pb.SwapDevice{Name: clip(s.name, 255), Kind: clip(s.kind, 20), SizeKb: s.sizeKB, UsedKb: s.usedKB, Priority: s.priority, Zram: s.zram, Ours: s.name == swapFile})
	}
	lines, ok, problem := readFstab(e)
	if !ok {
		r.Warnings = append(r.Warnings, problem)
	}
	for _, l := range lines {
		if l.vfs == "swap" {
			r.Saved = append(r.Saved, &pb.SwapSaved{Spec: clip(l.spec, 255), Ours: l.ours})
		}
	}
	r.FsType, r.FreeBytes = swapFS(e)
	if netboot, why := detectNetboot(e.fs); netboot {
		r.Netboot = true
		r.Warnings = append(r.Warnings, "this node boots from the network ("+why+"), so a swap file is not offered")
	}
	for _, p := range []string{"/etc/systemd/zram-generator.conf", "/etc/default/zramswap", "/usr/lib/systemd/zram-generator.conf"} {
		if pathExists(e.fs.path(p)) {
			r.ZramConfig = p
			break
		}
	}
	r.CanChange = ok && swapTools(e) && !r.Netboot
	if !swapTools(e) {
		r.Warnings = append(r.Warnings, "fallocate, mkswap, swapon or swapoff is missing, so swap is only listed")
	}
	return r
}

func (s *AgentService) GetSwap(ctx context.Context, _ *pb.GetSwapRequest) (*pb.GetSwapResponse, error) {
	return collectSwap(ctx, realSysEnv()), nil
}

type swapChange struct{}

type swapWanted struct {
	remove bool
	mb     int64
}

func cleanSwap(c *pb.SystemChange) (swapWanted, error) {
	var w swapWanted
	switch c.GetSwapAction() {
	case "create_file":
		w.mb = int64(c.GetSwapMb())
		if w.mb < swapMinMB || w.mb > swapMaxMB {
			return w, status.Errorf(codes.InvalidArgument, "the size must be between %d and %d MB", swapMinMB, swapMaxMB)
		}
	case "remove_file":
		w.remove = true
	default:
		return w, status.Error(codes.InvalidArgument, `the action must be "create_file" or "remove_file"`)
	}
	return w, nil
}

func swapActive(e sysEnv) bool {
	for _, s := range readSwaps(e) {
		if s.name == swapFile {
			return true
		}
	}
	return false
}

func swapCheck(e sysEnv, w swapWanted) (refused string, warnings []string) {
	lines, ok, problem := readFstab(e)
	if !ok {
		return problem, nil
	}
	if !swapTools(e) {
		return "fallocate, mkswap, swapon or swapoff is not installed on this node", nil
	}
	ours := false
	for _, l := range lines {
		if l.ours && l.spec == swapFile {
			ours = true
		}
	}
	if w.remove {
		if !ours && !swapActive(e) {
			return "this page has not made a swap file here, so there is none to take away. Swap that the system set up is left alone", nil
		}
		for _, s := range readSwaps(e) {
			if s.name == swapFile {
				avail := meminfoKB(e, "MemAvailable")
				if avail > 0 && avail < s.usedKB+s.usedKB/10+32*1024 {
					return fmt.Sprintf("%d MB of this swap is in use and only %d MB of memory is free, so turning it off could run the node out of memory", s.usedKB/1024, avail/1024), nil
				}
			}
		}
		return "", []string{"The swap file is switched off and deleted."}
	}
	if ours || swapActive(e) || pathExists(e.fs.path(swapFile)) {
		return "a swap file from this page already exists. Take it away first to change its size", nil
	}
	if netboot, why := detectNetboot(e.fs); netboot {
		return "this node boots from the network (" + why + "), so a swap file is not made", nil
	}
	fstype, free := swapFS(e)
	if !strings.Contains(" "+swapSafeFS+" ", " "+fstype+" ") {
		return "the filesystem for " + filepath.Dir(swapFile) + " is " + fstype + ", which is not one swap files are made on from here (ext4 and xfs are)", nil
	}
	need := w.mb << 20
	if free > 0 && float64(need) > float64(free)*swapKeepFree {
		return fmt.Sprintf("%d MB would take more than half of the %d MB that is free", w.mb, free>>20), nil
	}
	if mem := meminfoKB(e, "MemTotal"); mem > 0 && w.mb*1024 > mem*4 {
		warnings = append(warnings, "This is more than four times the node's memory. Swapping that much is very slow.")
	}
	warnings = append(warnings, "Swap on an SD card wears it out faster. Use it sparingly there.")
	return "", warnings
}

func (swapChange) plan(_ context.Context, e sysEnv, c *pb.SystemChange) (*pb.SystemChangePlan, error) {
	w, err := cleanSwap(c)
	if err != nil {
		return nil, err
	}
	p := &pb.SystemChangePlan{Before: fmt.Sprintf("%d swap area(s) in use", len(readSwaps(e)))}
	if w.remove {
		p.Summary, p.After = "Take away the swap file made from here", "the swap file is off and deleted"
		p.Steps = []string{"swapoff " + swapFile, "delete it", "remove its line from " + fstabFile}
	} else {
		p.Summary = fmt.Sprintf("Make a %d MB swap file", w.mb)
		p.After = fmt.Sprintf("%s is %d MB of swap, now and after a restart", swapFile, w.mb)
		p.Steps = []string{"make " + swapFile + " (fallocate), allow only root to use it, mkswap", "add a line to " + fstabFile, "swapon " + swapFile}
	}
	p.Refused, p.Warnings = swapCheck(e, w)
	return p, nil
}

func (swapChange) apply(ctx context.Context, e sysEnv, c *pb.SystemChange, s *stepper) error {
	w, err := cleanSwap(c)
	if err != nil {
		return err
	}
	if refused, _ := swapCheck(e, w); refused != "" {
		return fmt.Errorf("%s", refused)
	}
	lines, _, _ := readFstab(e)
	var b strings.Builder
	for _, l := range lines {
		if w.remove && l.ours && l.spec == swapFile {
			continue
		}
		b.WriteString(l.raw + l.ending)
	}
	mode := os.FileMode(0o644)
	if fi, err := os.Stat(e.fs.path(fstabFile)); err == nil {
		mode = fi.Mode().Perm()
	}
	if w.remove {
		if swapActive(e) {
			if err := s.run(ctx, []string{"swapon", swapFile}, "swapoff", swapFile); err != nil {
				return err
			}
		}
		if err := s.writeFile(fstabFile, []byte(b.String()), mode); err != nil {
			return err
		}
		// Deleting the file cannot be undone by itself, so the steps that make a file of the same size are
		// journalled first. A roll back runs them last to first: make it, allow only root, mkswap, then the
		// fstab line and swapon recorded above.
		if fi, err := os.Stat(e.fs.path(swapFile)); err == nil && fi.Mode().IsRegular() {
			s.record([]string{"mkswap", swapFile})
			s.record([]string{"chmod", "600", swapFile})
			s.record([]string{"fallocate", "-l", strconv.FormatInt(fi.Size(), 10), swapFile})
		}
		return s.run(ctx, nil, "rm", "-f", swapFile)
	}
	if n := len(lines); n > 0 && lines[n-1].ending == "" {
		b.WriteString("\n")
	}
	b.WriteString(swapFile + " none swap sw 0 0 " + swapMarker + "\n")
	if err := s.run(ctx, nil, "mkdir", "-p", filepath.Dir(swapFile)); err != nil {
		return err
	}
	if err := s.run(ctx, []string{"rm", "-f", swapFile}, "fallocate", "-l", strconv.FormatInt(w.mb, 10)+"M", swapFile); err != nil {
		return err
	}
	if err := s.run(ctx, nil, "chmod", "600", swapFile); err != nil {
		return err
	}
	if err := s.run(ctx, nil, "mkswap", swapFile); err != nil {
		return err
	}
	if err := s.writeFile(fstabFile, []byte(b.String()), mode); err != nil {
		return err
	}
	return s.run(ctx, []string{"swapoff", swapFile}, "swapon", swapFile)
}

func (swapChange) verify(_ context.Context, e sysEnv, c *pb.SystemChange) error {
	w, err := cleanSwap(c)
	if err != nil {
		return err
	}
	lines, ok, problem := readFstab(e)
	if !ok {
		return fmt.Errorf("%s", problem)
	}
	saved := false
	for _, l := range lines {
		if l.ours && l.spec == swapFile {
			saved = true
		}
	}
	active := swapActive(e)
	if w.remove {
		if active || saved {
			return fmt.Errorf("the swap file is still in use or still in %s", fstabFile)
		}
		return nil
	}
	if !active {
		return fmt.Errorf("%s is not in use as swap", swapFile)
	}
	if !saved {
		return fmt.Errorf("%s does not hold the swap file", fstabFile)
	}
	return nil
}

// swapUndoSkippable says whether an undo of swapon or swapoff has nothing to do: the swap is already in the state
// the undo would bring about. The tools say so only on the error stream, which is not kept, and swapoff's
// status is the same for a swap that is not on and for one that cannot be switched off.
func swapUndoSkippable(e sysEnv, argv []string) bool {
	if len(argv) != 2 {
		return false
	}
	on := false
	for _, s := range readSwaps(e) {
		if s.name == argv[1] {
			on = true
		}
	}
	switch filepath.Base(argv[0]) {
	case "swapoff":
		return !on
	case "swapon":
		return on
	}
	return false
}
