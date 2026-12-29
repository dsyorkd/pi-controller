package agent

import (
	"context"
	"encoding/json"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// Firmware, read only: the board's BIOS or UEFI from DMI, a Raspberry Pi's bootloader from rpi-eeprom-update, and
// what fwupd lists. Nothing is flashed or staged from here.

const (
	rpiEepromUpdate = "rpi-eeprom-update"
	fwupdmgr        = "fwupdmgr"
	maxFwDevices    = 100
)

var (
	epochInParens = regexp.MustCompile(`\((\d{6,12})\)\s*$`)
	eepromField   = regexp.MustCompile(`^\s*(BOOTLOADER|CURRENT|LATEST|RELEASE):\s*(.*?)\s*$`)
)

func readDeviceTreeModel(e sysEnv) string {
	b, err := os.ReadFile(e.fs.path("/proc/device-tree/model"))
	if err != nil {
		return ""
	}
	return cleanShown(strings.TrimRight(string(b), "\x00\n "), 0)
}

// parseEepromStatus reads rpi-eeprom-update's status block. The tool prints the bootloader first and the VL805 USB
// chip's version after it; only the bootloader part is read. Its exit status says 1 for "update available", 2 for
// failed and 3 for frozen, with the text on stdout in every case.
func parseEepromStatus(out []byte, exit int) *pb.PiBootloader {
	p := &pb.PiBootloader{Installed: true, Frozen: exit == 3}
	seenStatus := false
	for _, line := range strings.Split(string(out), "\n") {
		if strings.Contains(line, "VL805") {
			break
		}
		m := eepromField.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		val := cleanShown(m[2], 0)
		switch m[1] {
		case "BOOTLOADER":
			seenStatus = true
			p.UpdateAvailable = strings.Contains(val, "update available")
		case "CURRENT":
			p.Current, p.CurrentEpoch = val, epochOf(val)
		case "LATEST":
			p.Latest, p.LatestEpoch = val, epochOf(val)
		case "RELEASE":
			p.Release, _, _ = strings.Cut(val, " ")
		}
	}
	p.Known = seenStatus
	if !seenStatus {
		p.Detail = "rpi-eeprom-update did not print a bootloader status"
	}
	return p
}

func epochOf(s string) int64 {
	m := epochInParens.FindStringSubmatch(s)
	if m == nil {
		return 0
	}
	n, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return 0
	}
	return n
}

func collectPiBootloader(ctx context.Context, e sysEnv) *pb.PiBootloader {
	if !e.has(rpiEepromUpdate) {
		return &pb.PiBootloader{}
	}
	if timeRanOut(ctx) {
		return &pb.PiBootloader{Installed: true, Detail: "not asked: the time for reading the firmware ran out"}
	}
	out, err := e.run(ctx, rpiEepromUpdate)
	if len(out) == 0 {
		return &pb.PiBootloader{Installed: true, Detail: "rpi-eeprom-update did not answer (it needs root): " + errText(err)}
	}
	p := parseEepromStatus(out, exitCodeOrZero(err))
	p.Staged = eepromStagedQuick(e)
	text, _ := readEepromDefaults(e)
	p.ImmediateUpdate = eepromImmediateUpdate(text)
	return p
}

func errText(err error) string {
	if err == nil {
		return "no output"
	}
	return err.Error()
}

func exitCodeOrZero(err error) int {
	if err == nil {
		return 0
	}
	return exitCode(err)
}

// firmwareThrottle takes the under-voltage bits from the sensors slice's throttle reader: bit 0 is under-voltage
// now, bit 16 is under-voltage since boot.
func firmwareThrottle(ctx context.Context, e sysEnv, r *pb.GetFirmwareResponse) {
	th := piThrottle(ctx, e)
	if !th.GetKnown() {
		return
	}
	r.ThrottleKnown = true
	for _, s := range th.GetNow() {
		r.UnderVoltageNow = r.UnderVoltageNow || strings.HasPrefix(s, "under-voltage")
	}
	for _, s := range th.GetSinceBoot() {
		r.UnderVoltageSeen = r.UnderVoltageSeen || strings.HasPrefix(s, "under-voltage")
	}
}

type fwupdDevice struct {
	Name     string   `json:"Name"`
	DeviceID string   `json:"DeviceId"`
	Version  string   `json:"Version"`
	Vendor   string   `json:"Vendor"`
	Flags    []string `json:"Flags"`
	Releases []struct {
		Version string `json:"Version"`
		Summary string `json:"Summary"`
	} `json:"Releases"`
}

func fwupdList(ctx context.Context, e sysEnv, verb string) (devs []fwupdDevice, ok bool) {
	// The two flags keep fwupdmgr from offering to refresh its metadata or report devices, which would contact the
	// internet: the page only reads what fwupd already has.
	out, err := e.run(ctx, fwupdmgr, verb, "--json", "--no-metadata-check", "--no-unreported-check")
	var doc struct {
		Devices []fwupdDevice `json:"Devices"`
	}
	if json.Unmarshal(out, &doc) == nil && (err == nil || len(doc.Devices) > 0) {
		return doc.Devices, true
	}
	// "No updates available" is exit status 2 and may print nothing readable: that is an answer, not a failure.
	return nil, verb == "get-updates" && err != nil && exitCode(err) == 2
}

// fwupdBudget is how long the page's read waits for fwupd. The controller gives the whole firmware read about five
// seconds, and fwupdmgr can hang for much longer than that (the first call starts the fwupd daemon over D-Bus, and
// where there is no system bus it waits for a timeout). So fwupd gets its own short budget and its two questions
// are asked together: when it does not answer in time the page says so, and every other part still shows.
var fwupdBudget = 2 * time.Second

func collectFwupd(ctx context.Context, e sysEnv, r *pb.GetFirmwareResponse) {
	if !e.has(fwupdmgr) {
		return
	}
	r.FwupdInstalled = true
	if timeRanOut(ctx) {
		r.Warnings = append(r.Warnings, "fwupd was not asked: the time for reading the firmware ran out")
		return
	}
	fctx, cancel := context.WithTimeout(ctx, fwupdBudget)
	defer cancel()
	var (
		devs, ups  []fwupdDevice
		ok1, ok2   bool
		inParallel sync.WaitGroup
	)
	inParallel.Add(2)
	go func() { defer inParallel.Done(); devs, ok1 = fwupdList(fctx, e, "get-devices") }()
	go func() { defer inParallel.Done(); ups, ok2 = fwupdList(fctx, e, "get-updates") }()
	inParallel.Wait()
	r.FwupdKnown = ok1 && ok2
	if !r.FwupdKnown {
		r.Warnings = append(r.Warnings, "fwupd did not answer in time, or at all, so device firmware is not listed")
		return
	}
	offer := map[string]struct{ version, summary string }{}
	for _, u := range ups {
		if len(u.Releases) > 0 {
			offer[u.DeviceID] = struct{ version, summary string }{u.Releases[0].Version, u.Releases[0].Summary}
		}
	}
	for _, d := range devs {
		if len(r.Devices) >= maxFwDevices {
			r.Truncated = true
			break
		}
		fd := &pb.FirmwareDevice{Name: cleanShown(d.Name, 0), Id: cleanShown(d.DeviceID, 0), Version: cleanShown(d.Version, 0), Vendor: cleanShown(d.Vendor, 0)}
		for _, f := range d.Flags {
			fd.Updatable = fd.Updatable || f == "updatable"
		}
		if o, ok := offer[d.DeviceID]; ok {
			fd.UpdateVersion, fd.UpdateSummary = cleanShown(o.version, 0), cleanShown(o.summary, 0)
			r.UpdatesAvailable++
		}
		r.Devices = append(r.Devices, fd)
	}
}

func collectFirmware(ctx context.Context, e sysEnv) *pb.GetFirmwareResponse {
	ctx, cancel := withViewDeadline(ctx)
	defer cancel()
	r := &pb.GetFirmwareResponse{Platform: "other"}
	dmi := func(n string) string { return sysfsString(e, "/sys/class/dmi/id", n) }
	r.BiosVendor, r.BiosVersion, r.BiosDate = dmi("bios_vendor"), dmi("bios_version"), dmi("bios_date")
	r.Vendor, r.Model = dmi("sys_vendor"), dmi("product_name")
	r.Efi = pathExists(e.fs.path("/sys/firmware/efi"))
	switch dt := readDeviceTreeModel(e); {
	case strings.HasPrefix(dt, "Raspberry Pi"):
		r.Platform, r.Model = "raspberry-pi", dt
		r.Pi = collectPiBootloader(ctx, e)
		firmwareThrottle(ctx, e, r)
		if !r.Pi.Installed {
			r.Warnings = append(r.Warnings, "rpi-eeprom-update is not installed, so the bootloader version is not shown")
		}
	case r.BiosVersion != "" && r.Efi:
		r.Platform = "x86-uefi"
	case r.BiosVersion != "":
		r.Platform = "x86-bios"
	default:
		if dt != "" {
			r.Model = dt
		}
	}
	collectFwupd(ctx, e, r)
	return r
}

// GetFirmware reads the node's firmware versions and the updates fwupd or the Raspberry Pi tool know of.
func (s *AgentService) GetFirmware(ctx context.Context, _ *pb.GetFirmwareRequest) (*pb.GetFirmwareResponse, error) {
	return collectFirmware(ctx, realSysEnv()), nil
}
