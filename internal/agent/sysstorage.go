package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// Storage layout: partition tables, LVM and software RAID. Read only. Partition tables come from sfdisk's JSON,
// file systems from blkid's low-level probe (lsblk depends on udev, which a container or an early boot lacks),
// RAID from sysfs, and LVM from the LVM tools' own JSON reports. Nothing here writes to a disk.

const (
	sysBlockDir   = "/sys/block"
	sysClassBlock = "/sys/class/block"
	maxStorageDsk = 32
	maxPartitions = 128
	maxLvmRows    = 200
	minGapBytes   = 1 << 20
)

// sfdiskDoc is the part of `sfdisk --json` that is read.
type sfdiskDoc struct {
	Table struct {
		Label      string       `json:"label"`
		ID         string       `json:"id"`
		FirstLBA   int64        `json:"firstlba"`
		LastLBA    int64        `json:"lastlba"`
		SectorSize int64        `json:"sectorsize"`
		Partitions []sfdiskPart `json:"partitions"`
	} `json:"partitiontable"`
}

type sfdiskPart struct {
	Node     string `json:"node"`
	Start    int64  `json:"start"`
	Size     int64  `json:"size"`
	Type     string `json:"type"`
	Name     string `json:"name"`
	UUID     string `json:"uuid"` // a GPT partition's own GUID, which boot lines and fstab entries can name (PARTUUID)
	Bootable bool   `json:"bootable"`
}

var skipDisk = regexp.MustCompile(`^(loop|ram|zram|dm-|md|sr|nbd|fd)\d*`)
var trailingNumber = regexp.MustCompile(`(\d+)$`)

func sysfsInt(e sysEnv, path string) int64 {
	n, err := strconv.ParseInt(strings.TrimSpace(sysfsString(e, filepath.Dir(path), filepath.Base(path))), 10, 64)
	if err != nil {
		return 0
	}
	return n
}

// storageDiskNames lists the whole disks worth showing: no loop, RAM, zram, device-mapper, md, optical or network-block devices.
func storageDiskNames(e sysEnv) []string {
	ents, err := os.ReadDir(e.fs.path(sysBlockDir))
	if err != nil {
		return nil
	}
	var names []string
	for _, en := range ents {
		if !skipDisk.MatchString(en.Name()) && sysfsInt(e, filepath.Join(sysBlockDir, en.Name(), "size")) > 0 {
			names = append(names, en.Name())
		}
	}
	sort.Strings(names)
	return names
}

// probeFS reads the file system signature straight from the device.
func probeFS(ctx context.Context, e sysEnv, dev string) (fstype, label, uuid string) {
	if !e.has("blkid") {
		return "", "", ""
	}
	out, _ := e.run(ctx, "blkid", "-p", "-o", "export", dev)
	for _, l := range strings.Split(string(out), "\n") {
		k, v, _ := strings.Cut(strings.TrimSpace(l), "=")
		switch k {
		case "TYPE":
			fstype = cleanShown(v, 0)
		case "LABEL":
			label = cleanShown(v, 0)
		case "UUID":
			uuid = cleanShown(v, 0)
		}
	}
	return fstype, label, uuid
}

// storageNoTable says blkid looked at the whole disk and found no partition table on it. The disk may still carry a
// signature of its own (a file system or an LVM physical volume on the whole disk), which is returned. Any failure of
// blkid other than "found nothing" is not an answer.
func storageNoTable(ctx context.Context, e sysEnv, dev string) (noTable bool, fstype string) {
	if !e.has("blkid") {
		return false, ""
	}
	out, err := e.run(ctx, "blkid", "-p", "-o", "export", dev)
	if err != nil && !blkidFoundNothing(err) && len(out) == 0 {
		return false, ""
	}
	for _, l := range strings.Split(string(out), "\n") {
		k, v, _ := strings.Cut(strings.TrimSpace(l), "=")
		switch k {
		case "PTTYPE":
			return false, ""
		case "TYPE":
			fstype = cleanShown(v, 0)
		}
	}
	return true, fstype
}

// storageContext is what every disk's partitions are checked against.
type storageContext struct {
	mounts map[string][]string // device path -> mount points
	swaps  map[string]bool
	root   map[string]bool // names of the devices the root file system sits on
	lvm    bool            // a sign of LVM was seen: a physical volume signature, or a mapped device with an LVM uuid
}

func newStorageContext(e sysEnv) *storageContext {
	sc := &storageContext{mounts: map[string][]string{}, swaps: map[string]bool{}}
	ms, _ := parseMounts(e.fs)
	rootSrc := ""
	for _, m := range ms {
		if strings.HasPrefix(m.source, "/dev/") {
			sc.mounts[m.source] = append(sc.mounts[m.source], cleanShown(m.target, 0))
			if m.target == "/" {
				rootSrc = m.source
			}
		}
	}
	if b, err := os.ReadFile(e.fs.path("/proc/swaps")); err == nil {
		for _, l := range strings.Split(string(b), "\n")[1:] {
			if f := strings.Fields(l); len(f) > 0 {
				sc.swaps[f[0]] = true
			}
		}
	}
	sc.root = rootDevices(e, rootSrc)
	return sc
}

// resolveDev follows one device link such as /dev/mapper/vg-root -> ../dm-0 and returns the kernel name.
func resolveDev(e sysEnv, dev string) string {
	if t, err := os.Readlink(e.fs.path(dev)); err == nil {
		return filepath.Base(t)
	}
	return filepath.Base(dev)
}

// rootDevices is the set of kernel names the root file system rests on: the device itself, the disk a partition is
// on, and, through slaves, the devices under LVM and RAID.
func rootDevices(e sysEnv, src string) map[string]bool {
	seen := map[string]bool{}
	if src == "" {
		return seen
	}
	queue := []string{resolveDev(e, src)}
	for depth := 0; len(queue) > 0 && depth < 64; depth++ {
		n := queue[0]
		queue = queue[1:]
		if seen[n] {
			continue
		}
		seen[n] = true
		if t, err := os.Readlink(e.fs.path(filepath.Join(sysClassBlock, n))); err == nil && pathExists(e.fs.path(filepath.Join(sysClassBlock, n, "partition"))) {
			queue = append(queue, filepath.Base(filepath.Dir(t)))
		}
		ents, _ := os.ReadDir(e.fs.path(filepath.Join(sysClassBlock, n, "slaves")))
		for _, s := range ents {
			queue = append(queue, s.Name())
		}
	}
	return seen
}

// holderNames says what holds a device open from underneath: a mapped device by its name, an md array by its name.
func holderNames(e sysEnv, dev string) []string {
	ents, _ := os.ReadDir(e.fs.path(filepath.Join(sysClassBlock, dev, "holders")))
	var out []string
	for _, h := range ents {
		name := sysfsString(e, filepath.Join(sysClassBlock, h.Name(), "dm"), "name")
		if name == "" {
			name = cleanShown(h.Name(), 0)
		}
		out = append(out, name)
	}
	return out
}

func storagePartition(ctx context.Context, e sysEnv, sc *storageContext, sectorSize int64, p sfdiskPart) *pb.StoragePartition {
	out := &pb.StoragePartition{
		Path: cleanShown(p.Node, 0), StartBytes: p.Start * sectorSize, SizeBytes: p.Size * sectorSize,
		TypeId: cleanShown(p.Type, 0), Label: cleanShown(p.Name, 0), Bootable: p.Bootable,
		Mountpoints: sc.mounts[p.Node],
	}
	if m := trailingNumber.FindStringSubmatch(p.Node); m != nil {
		if n, err := strconv.ParseInt(m[1], 10, 32); err == nil {
			out.Number = int32(n)
		}
	}
	if !timeRanOut(ctx) {
		out.Fstype, out.FsLabel, out.FsUuid = probeFS(ctx, e, p.Node)
	}
	if sc.swaps[p.Node] {
		out.UsedBy = append(out.UsedBy, "swap")
	}
	switch out.Fstype {
	case "LVM2_member":
		sc.lvm = true
		out.UsedBy = append(out.UsedBy, "lvm")
	case "linux_raid_member":
		out.UsedBy = append(out.UsedBy, "raid")
	}
	for _, h := range holderNames(e, filepath.Base(p.Node)) {
		out.UsedBy = append(out.UsedBy, "held by "+h)
	}
	return out
}

// freeGaps lists the unused stretches of at least 1 MiB between partitions. An extended DOS partition counts as used
// in full; the free space inside it is not listed.
func freeGaps(d sfdiskDoc, sectorSize, totalSectors int64) []*pb.StorageGap {
	t := d.Table
	cursor, end := int64(2048), totalSectors
	if t.Label == "gpt" && t.FirstLBA > 0 {
		cursor, end = t.FirstLBA, t.LastLBA+1
	}
	type span struct{ s, e int64 }
	var used []span
	for _, p := range t.Partitions {
		used = append(used, span{p.Start, p.Start + p.Size})
	}
	sort.Slice(used, func(i, j int) bool { return used[i].s < used[j].s })
	var gaps []*pb.StorageGap
	add := func(from, to int64) {
		if (to-from)*sectorSize >= minGapBytes {
			gaps = append(gaps, &pb.StorageGap{StartBytes: from * sectorSize, SizeBytes: (to - from) * sectorSize})
		}
	}
	for _, u := range used {
		if u.s > cursor {
			add(cursor, u.s)
		}
		if u.e > cursor {
			cursor = u.e
		}
	}
	if end > cursor {
		add(cursor, end)
	}
	return gaps
}

// sectorSize32 narrows a sector size, which is 512 or 4096 on real disks, after checking it fits.
func sectorSize32(n int64) int32 {
	if n <= 0 || n > 1<<20 {
		return 512
	}
	return int32(n)
}

func readStorageDisk(ctx context.Context, e sysEnv, sc *storageContext, name string) *pb.StorageDisk {
	path := "/dev/" + name
	sector := sysfsInt(e, filepath.Join(sysBlockDir, name, "queue", "logical_block_size"))
	if sector <= 0 {
		sector = 512
	}
	total := sysfsInt(e, filepath.Join(sysBlockDir, name, "size")) // always in 512-byte units
	d := &pb.StorageDisk{Path: path, SizeBytes: total * 512, SectorSize: sectorSize32(sector), RootDisk: sc.root[name]}
	// A disk that is not running (an iSCSI or Fibre Channel disk whose link is down, or one being removed) can hold a
	// read for minutes that cannot be cancelled, so it is not touched.
	if st := sysfsString(e, filepath.Join(sysBlockDir, name, "device"), "state"); st != "" && st != "running" {
		d.Note = "not read: the device reports its state as " + st
		return d
	}
	if timeRanOut(ctx) {
		d.Note = "not read: the time for reading the layout ran out"
		return d
	}
	if !e.has("sfdisk") {
		d.Note = "sfdisk is not installed, so the partition table is not read"
		return d
	}
	out, err := e.run(ctx, "sfdisk", "--json", path)
	if err != nil {
		if none, fs := storageNoTable(ctx, e, path); none {
			d.TableKnown = true
			sc.lvm = sc.lvm || fs == "LVM2_member" // a physical volume on the whole disk
			return d
		}
		d.Note = fmt.Sprintf("sfdisk could not read the partition table (%v)", err)
		return d
	}
	var doc sfdiskDoc
	if err := json.Unmarshal(out, &doc); err != nil {
		d.Note = "sfdisk's answer could not be understood, so the partition table is not shown"
		return d
	}
	if doc.Table.SectorSize > 0 {
		sector = doc.Table.SectorSize
	}
	d.TableKnown, d.Table, d.TableId, d.SectorSize = true, cleanShown(doc.Table.Label, 0), cleanShown(doc.Table.ID, 0), sectorSize32(sector)
	for i, p := range doc.Table.Partitions {
		if i >= maxPartitions {
			d.Note = fmt.Sprintf("only the first %d partitions are shown", maxPartitions)
			break
		}
		d.Partitions = append(d.Partitions, storagePartition(ctx, e, sc, sector, p))
	}
	d.Free = freeGaps(doc, sector, d.SizeBytes/sector)
	// A file system probe that was skipped for lack of time leaves a partition looking empty; say so on the disk.
	if timeRanOut(ctx) && d.Note == "" {
		for _, p := range d.Partitions {
			if p.Fstype == "" {
				d.Note = "the time for reading the layout ran out, so some partitions were not checked for a file system"
				break
			}
		}
	}
	return d
}

func collectStorageLayout(ctx context.Context, e sysEnv) *pb.GetStorageLayoutResponse {
	ctx, cancel := withViewDeadline(ctx)
	defer cancel()
	r := &pb.GetStorageLayoutResponse{SfdiskInstalled: e.has("sfdisk"), LvmInstalled: e.has("pvs") && e.has("vgs") && e.has("lvs"), MdadmInstalled: e.has("mdadm")}
	sc := newStorageContext(e)
	names := storageDiskNames(e)
	if len(names) > maxStorageDsk {
		names, r.Truncated = names[:maxStorageDsk], true
	}
	for _, n := range names {
		r.Disks = append(r.Disks, readStorageDisk(ctx, e, sc, n))
	}
	for _, d := range r.Disks {
		if strings.HasPrefix(d.Note, "not read:") {
			r.Warnings = append(r.Warnings, d.Path+": "+d.Note)
		}
	}
	if !r.SfdiskInstalled {
		r.Warnings = append(r.Warnings, "sfdisk is not installed, so partition tables are not shown")
	}
	sc.lvm = sc.lvm || hasLvmMappedDevice(e)
	collectLvm(ctx, e, sc, r)
	collectRaid(e, sc, r)
	return r
}

// GetStorageLayout reads the node's partition tables, LVM volumes and software RAID arrays.
func (s *AgentService) GetStorageLayout(ctx context.Context, _ *pb.GetStorageLayoutRequest) (*pb.GetStorageLayoutResponse, error) {
	return collectStorageLayout(ctx, realSysEnv()), nil
}
