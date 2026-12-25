package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// lvmReport is the shape of `pvs|vgs|lvs --reportformat json`: every value is a string.
type lvmReport struct {
	Report []struct {
		PV []map[string]string `json:"pv"`
		VG []map[string]string `json:"vg"`
		LV []map[string]string `json:"lv"`
	} `json:"report"`
}

func lvmRows(ctx context.Context, e sysEnv, tool, fields string, pick func(r lvmReport) []map[string]string) ([]map[string]string, bool) {
	out, err := e.run(ctx, tool, "--readonly", "--reportformat", "json", "--units", "b", "--nosuffix", "-o", fields)
	if err != nil {
		return nil, false
	}
	var r lvmReport
	if json.Unmarshal(out, &r) != nil || len(r.Report) == 0 {
		return nil, false
	}
	return pick(r), true
}

func lvmBytes(s string) int64 {
	n, err := strconv.ParseInt(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(s), "B")), 10, 64)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

func lvmCount(s string) int32 {
	n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 32)
	if err != nil || n < 0 {
		return 0
	}
	return int32(n)
}

// mapperName is the device-mapper name of a logical volume: dashes inside the names are doubled.
func mapperName(vg, lv string) string {
	return "/dev/mapper/" + strings.ReplaceAll(vg, "-", "--") + "-" + strings.ReplaceAll(lv, "-", "--")
}

func lvmKind(segtype, attr string) string {
	switch {
	case strings.HasPrefix(attr, "V"):
		return "thin"
	case strings.HasPrefix(attr, "t"):
		return "thin-pool"
	case strings.HasPrefix(attr, "s") || strings.HasPrefix(attr, "S"):
		return "snapshot"
	}
	return cleanShown(segtype, 0)
}

// hasLvmMappedDevice is true when a mapped device is an LVM volume (its uuid starts with LVM-).
func hasLvmMappedDevice(e sysEnv) bool {
	ents, _ := os.ReadDir(e.fs.path(sysBlockDir))
	for _, en := range ents {
		if strings.HasPrefix(en.Name(), "dm-") && strings.HasPrefix(sysfsString(e, filepath.Join(sysBlockDir, en.Name(), "dm"), "uuid"), "LVM-") {
			return true
		}
	}
	return false
}

func collectLvm(ctx context.Context, e sysEnv, sc *storageContext, r *pb.GetStorageLayoutResponse) {
	// pvs, vgs and lvs read every block device, which wakes a disk that has spun down and can block on a dead one,
	// so they run only when something already shows LVM is in use on this node.
	if !r.LvmInstalled || !sc.lvm {
		return
	}
	if timeRanOut(ctx) {
		r.Warnings = append(r.Warnings, "LVM volumes were not read: the time for reading the layout ran out")
		return
	}
	pvs, ok1 := lvmRows(ctx, e, "pvs", "pv_name,vg_name,pv_size,pv_free", func(x lvmReport) []map[string]string { return x.Report[0].PV })
	vgs, ok2 := lvmRows(ctx, e, "vgs", "vg_name,vg_size,vg_free,pv_count,lv_count", func(x lvmReport) []map[string]string { return x.Report[0].VG })
	lvs, ok3 := lvmRows(ctx, e, "lvs", "lv_name,vg_name,lv_size,lv_attr,segtype,origin,pool_lv", func(x lvmReport) []map[string]string { return x.Report[0].LV })
	r.LvmKnown = ok1 && ok2 && ok3
	if !r.LvmKnown {
		r.Warnings = append(r.Warnings, "the LVM tools did not answer (they need root), so volumes are not shown")
		return
	}
	for i, p := range pvs {
		if i >= maxLvmRows {
			r.Truncated = true
			break
		}
		r.Pvs = append(r.Pvs, &pb.LvmPv{Name: cleanShown(p["pv_name"], 0), Vg: cleanShown(p["vg_name"], 0), SizeBytes: lvmBytes(p["pv_size"]), FreeBytes: lvmBytes(p["pv_free"])})
	}
	for i, v := range vgs {
		if i >= maxLvmRows {
			r.Truncated = true
			break
		}
		r.Vgs = append(r.Vgs, &pb.LvmVg{Name: cleanShown(v["vg_name"], 0), SizeBytes: lvmBytes(v["vg_size"]), FreeBytes: lvmBytes(v["vg_free"]), PvCount: lvmCount(v["pv_count"]), LvCount: lvmCount(v["lv_count"])})
	}
	for i, l := range lvs {
		if i >= maxLvmRows {
			r.Truncated = true
			break
		}
		attr := l["lv_attr"]
		lv := &pb.LvmLv{Name: cleanShown(l["lv_name"], 0), Vg: cleanShown(l["vg_name"], 0), SizeBytes: lvmBytes(l["lv_size"]), Kind: lvmKind(l["segtype"], attr),
			Origin: cleanShown(l["origin"], 0), Pool: cleanShown(l["pool_lv"], 0), Active: len(attr) > 4 && attr[4] == 'a', Open: len(attr) > 5 && attr[5] == 'o'}
		lv.Mountpoints = sc.mounts[mapperName(l["vg_name"], l["lv_name"])]
		r.Lvs = append(r.Lvs, lv)
	}
}

// raidSysfs reads one md attribute.
func raidSysfs(e sysEnv, name, attr string) string {
	return sysfsString(e, filepath.Join(sysBlockDir, name, "md"), attr)
}

func raidMembers(e sysEnv, name string) []*pb.RaidMember {
	ents, _ := os.ReadDir(e.fs.path(filepath.Join(sysBlockDir, name, "md")))
	var out []*pb.RaidMember
	for _, en := range ents {
		if !strings.HasPrefix(en.Name(), "dev-") {
			continue
		}
		dir := filepath.Join(sysBlockDir, name, "md", en.Name())
		slot := int32(-1)
		if n, err := strconv.ParseInt(sysfsString(e, dir, "slot"), 10, 32); err == nil && n >= 0 {
			slot = int32(n)
		}
		dev := strings.TrimPrefix(en.Name(), "dev-")
		if t, err := os.Readlink(e.fs.path(filepath.Join(dir, "block"))); err == nil {
			dev = filepath.Base(t)
		}
		out = append(out, &pb.RaidMember{Device: "/dev/" + cleanShown(dev, 0), State: sysfsString(e, dir, "state"), Slot: slot})
	}
	return out
}

// raidProgress is how far a resync, recovery or check has got, in percent; -1 when none is running.
func raidProgress(s string) float64 {
	a, b, ok := strings.Cut(s, "/")
	if !ok {
		return -1
	}
	x, err1 := strconv.ParseFloat(strings.TrimSpace(a), 64)
	y, err2 := strconv.ParseFloat(strings.TrimSpace(b), 64)
	if err1 != nil || err2 != nil || y <= 0 {
		return -1
	}
	return x / y * 100
}

func collectRaid(e sysEnv, sc *storageContext, r *pb.GetStorageLayoutResponse) {
	r.RaidKnown = pathExists(e.fs.path("/proc/mdstat"))
	r.MdadmConf = pathExists(e.fs.path("/etc/mdadm/mdadm.conf")) || pathExists(e.fs.path("/etc/mdadm.conf"))
	ents, _ := os.ReadDir(e.fs.path(sysBlockDir))
	for _, en := range ents {
		n := en.Name()
		if !strings.HasPrefix(n, "md") || !pathExists(e.fs.path(filepath.Join(sysBlockDir, n, "md"))) {
			continue
		}
		a := &pb.RaidArray{Name: cleanShown(n, 0), Level: raidSysfs(e, n, "level"), State: raidSysfs(e, n, "array_state"),
			SizeBytes: sysfsInt(e, filepath.Join(sysBlockDir, n, "size")) * 512, Members: raidMembers(e, n),
			SyncAction: raidSysfs(e, n, "sync_action"), SyncPercent: raidProgress(raidSysfs(e, n, "sync_completed")),
			Degraded: sysfsInt(e, filepath.Join(sysBlockDir, n, "md", "degraded")) > 0, Mountpoints: sc.mounts["/dev/"+n]}
		r.Raids = append(r.Raids, a)
	}
	if len(r.Raids) > 0 && !r.MdadmInstalled {
		r.Warnings = append(r.Warnings, "mdadm is not installed, so arrays are shown but cannot be managed from here")
	}
}
