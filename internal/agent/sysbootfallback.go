package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// Whether a node has another way to start if its normal boot fails, read only. On a Raspberry Pi this is the
// bootloader's BOOT_ORDER plus a check that a second disk or card in that order really holds the files a Pi starts
// from. The answer is "yes" only when that was seen; a way that cannot be checked (a network server) or a disk that
// cannot be read gives "unknown", and a node with nothing else to start from gives "no". Other kinds of node say
// "unknown" with the reason: their firmware's boot order is not read yet.

const (
	bootYes = "yes"
	bootNo  = "no"
)

var (
	bootOrderLine = regexp.MustCompile(`(?m)^\s*BOOT_ORDER\s*=\s*(0[xX][0-9a-fA-F]+)\s*$`)
	// A Pi starts from a first partition that has cmdline.txt and a kernel (Raspberry Pi OS: kernel8.img,
	// kernel_2712.img; Ubuntu: vmlinuz).
	bootKernelName = regexp.MustCompile(`(?i)^(kernel[^/]*\.img|vmlinuz[^/]*|image(\.gz)?)$`)
	partSuffix     = regexp.MustCompile(`^(mmcblk\d+|nvme\d+n\d+|sd[a-z]+)p?\d+$`)
)

// bootModeNames are the BOOT_ORDER digits the agent knows. 0 is skipped by the bootloader, e stops and f starts again.
var bootModeNames = map[byte]string{'1': "sd", '2': "network", '3': "rpiboot", '4': "usb", '5': "usb", '6': "nvme", '7': "http"}

// parseBootOrder reads the digits from the right, which is the order the bootloader tries them in, until a stop or a
// restart. A digit it does not know is an error rather than a guess.
func parseBootOrder(hex string) ([]string, error) {
	digits := strings.ToLower(strings.TrimPrefix(strings.ToLower(hex), "0x"))
	var order []string
	seen := map[string]bool{}
	for i := len(digits) - 1; i >= 0; i-- {
		c := digits[i]
		if c == '0' {
			continue
		}
		if c == 'e' || c == 'f' {
			break
		}
		name, ok := bootModeNames[c]
		if !ok {
			return nil, fmt.Errorf("the boot order %s has a mode (%c) that is not known here", hex, c)
		}
		if !seen[name] {
			seen[name] = true
			order = append(order, name)
		}
	}
	if len(order) == 0 {
		return nil, fmt.Errorf("the boot order %s names no way to start", hex)
	}
	return order, nil
}

func collectBootFallback(ctx context.Context, e sysEnv) *pb.BootFallbackInfo {
	b, err := os.ReadFile(e.fs.path("/proc/device-tree/model"))
	if err != nil || !strings.Contains(string(b), "Raspberry Pi") {
		return &pb.BootFallbackInfo{State: secUnknown, Platform: "other",
			Reason: "the boot order of this kind of node is not read yet, so whether it has another way to start is not known"}
	}
	info := &pb.BootFallbackInfo{State: secUnknown, Platform: "raspberry-pi"}
	hex, why := piBootOrder(ctx, e)
	if why != "" {
		info.Reason = why
		return info
	}
	info.BootOrder = hex
	order, err := parseBootOrder(hex)
	if err != nil {
		info.Reason = err.Error()
		return info
	}
	info.Order = order
	from, disk, why := startedFrom(e)
	info.StartedFrom = from
	if why != "" {
		info.Reason = why
		return info
	}
	judgeFallback(e, info, from, disk)
	return info
}

// piBootOrder reads the bootloader's BOOT_ORDER from the running firmware.
func piBootOrder(ctx context.Context, e sysEnv) (string, string) {
	if timeRanOut(ctx) {
		return "", "not asked: the time for reading the firmware ran out"
	}
	if !e.has("vcgencmd") {
		return "", "vcgencmd is not installed, so the bootloader's boot order cannot be read"
	}
	out, err := e.run(ctx, "vcgencmd", "bootloader_config")
	if err != nil {
		return "", "the bootloader's configuration could not be read (" + errText(err) + "); boards before the Pi 4 have no boot order to read"
	}
	m := bootOrderLine.FindSubmatch(out)
	if m == nil {
		return "", "the bootloader's configuration does not set BOOT_ORDER, so its built-in default applies, which is not looked up here"
	}
	return string(m[1]), ""
}

// startedFrom says where this start came from: the disk the boot partition is mounted from, or the network.
func startedFrom(e sysEnv) (mode, disk, why string) {
	mounts, err := parseMounts(e.fs)
	if err != nil {
		return "", "", "the mounts could not be read, so where this node started from is not known"
	}
	for _, dir := range []string{"/boot/firmware", "/boot"} {
		for _, m := range mounts {
			if m.target != dir {
				continue
			}
			name := strings.TrimPrefix(m.source, "/dev/")
			if name == m.source || strings.Contains(name, "/") {
				break
			}
			d := diskOf(e, name)
			if d == "" {
				return "", "", "the disk behind " + m.source + " could not be found, so where this node started from is not known"
			}
			return diskMode(e, d), d, ""
		}
	}
	if netboot, _ := detectNetboot(e.fs); netboot {
		return "network", "", ""
	}
	return "", "", "no boot partition is mounted, so where this node started from is not known"
}

// diskOf finds the whole disk a block device belongs to from its place in /sys.
func diskOf(e sysEnv, name string) string {
	link, err := os.Readlink(e.fs.path("/sys/class/block/" + name))
	if err != nil {
		return ""
	}
	parts := strings.Split(link, "/")
	for i, p := range parts {
		if p == "block" && i+1 < len(parts) {
			return parts[i+1]
		}
	}
	return ""
}

func diskMode(e sysEnv, disk string) string {
	switch {
	case strings.HasPrefix(disk, "mmcblk"):
		return "sd"
	case strings.HasPrefix(disk, "nvme"):
		return "nvme"
	}
	if link, err := os.Readlink(e.fs.path("/sys/block/" + disk)); err == nil && strings.Contains(link, "/usb") {
		return "usb"
	}
	return "other"
}

// judgeFallback looks at every other disk of a kind the boot order tries and decides yes, no or unknown.
func judgeFallback(e sysEnv, info *pb.BootFallbackInfo, from, startDisk string) {
	var found []string
	var unreadable, unchecked []string
	for _, mode := range info.Order {
		switch mode {
		case "network", "http":
			if mode != from {
				unchecked = append(unchecked, mode)
			}
			continue
		case "rpiboot":
			continue // needs another computer to serve it
		}
		for _, d := range disksOfMode(e, mode) {
			if d == startDisk {
				continue
			}
			ok, err := diskHasBootFilesWithin(e, d)
			switch {
			case errors.Is(err, errBootReadSlow):
				unreadable = append(unreadable, d+" (could not be read in time)")
			case err != nil:
				unreadable = append(unreadable, d)
			case ok:
				found = append(found, mode+" "+d)
			}
		}
	}
	sort.Strings(found)
	info.Fallbacks = found
	switch {
	case len(found) > 0:
		info.State = bootYes
		info.Reason = "the boot order also tries " + strings.Join(found, ", ") + ", which holds boot files (cmdline.txt and a kernel; what is in them was not checked)"
	case len(unreadable) > 0:
		info.Reason = "the disk " + strings.Join(unreadable, ", ") + " could not be read, so it is not known whether it can start the node"
	case len(unchecked) > 0:
		info.Reason = "the boot order also tries the network, and from here there is no telling whether a server answers; no other disk with boot files was found"
	default:
		info.State = bootNo
		info.Reason = "the boot order is " + strings.Join(info.Order, ", then ") + " and no other disk or card with boot files was found"
	}
}

// disksOfMode lists the whole disks of one kind that are present.
func disksOfMode(e sysEnv, mode string) []string {
	ents, err := os.ReadDir(e.fs.path("/sys/block"))
	if err != nil {
		return nil
	}
	var out []string
	for _, ent := range ents {
		n := ent.Name()
		if strings.Contains(n, "boot") || strings.Contains(n, "rpmb") {
			continue
		}
		if !(strings.HasPrefix(n, "mmcblk") || strings.HasPrefix(n, "nvme") || strings.HasPrefix(n, "sd")) {
			continue
		}
		if diskMode(e, n) == mode {
			out = append(out, n)
		}
	}
	return out
}

// errBootReadSlow says a disk did not answer in time, or an earlier read of it is still stuck.
var errBootReadSlow = errors.New("the disk did not answer in time")

// bootReadInflight holds the disks with a read that has not returned: a stuck read is never joined by another one,
// so repeated inventory calls cannot pile up readers on a failing disk.
var bootReadInflight sync.Map

// diskHasBootFilesWithin reads a disk in a goroutine and gives up after the same time as a mount's size, so a pulled or
// failing USB stick or SD card cannot hang the inventory that every node page and the update planner read.
func diskHasBootFilesWithin(e sysEnv, disk string) (bool, error) {
	key := e.fs.root + "|" + disk
	if _, busy := bootReadInflight.LoadOrStore(key, true); busy {
		return false, errBootReadSlow
	}
	type result struct {
		ok  bool
		err error
	}
	read := e.readBoot
	if read == nil {
		read = diskHasBootFiles
	}
	ch := make(chan result, 1)
	go func() {
		defer bootReadInflight.Delete(key)
		ok, err := read(e, disk)
		ch <- result{ok, err}
	}()
	select {
	case r := <-ch:
		return r.ok, r.err
	case <-time.After(cmp.Or(e.statWait, statTimeout)):
		return false, errBootReadSlow
	}
}

// diskHasBootFiles reads the top folder of each partition of a disk. A partition that is not FAT is not an error;
// one that cannot be read is.
func diskHasBootFiles(e sysEnv, disk string) (bool, error) {
	ents, err := os.ReadDir(e.fs.path("/sys/block/" + disk))
	if err != nil {
		return false, err
	}
	for _, ent := range ents {
		n := ent.Name()
		if !strings.HasPrefix(n, disk) || !partSuffix.MatchString(n) {
			continue
		}
		f, err := os.Open(e.fs.path(filepath.Join("/dev", n)))
		if err != nil {
			return false, err
		}
		names, err := fatTopNames(f)
		_ = f.Close()
		if errors.Is(err, errNotFAT) {
			continue
		}
		if err != nil {
			return false, err
		}
		if hasBootFiles(names) {
			return true, nil
		}
	}
	return false, nil
}

func hasBootFiles(names []string) bool {
	var cmdline, kernel bool
	for _, n := range names {
		switch {
		case strings.EqualFold(n, "cmdline.txt"):
			cmdline = true
		case bootKernelName.MatchString(n):
			kernel = true
		}
	}
	return cmdline && kernel
}
