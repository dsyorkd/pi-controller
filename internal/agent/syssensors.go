package agent

import (
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/dsyorkd/pi-controller/proto"
)

const maxSensorReadings = 200

// sensorsHotWarn is where a temperature with no limit of its own is called hot, in degrees C.
const sensorsHotWarn = 80.0

var reSensorIndex = regexp.MustCompile(`^(temp|fan|in|curr|power)(\d+)_input$`)

// readNum reads a whole number from a sysfs file; ok is false when the file is missing or not a number.
func readNum(path string) (int64, bool) {
	n, err := strconv.ParseInt(strings.TrimSpace(readTrimmed(path)), 10, 64)
	return n, err == nil
}

func normName(s string) string {
	return strings.ToLower(strings.ReplaceAll(strings.TrimSpace(s), "_", "-"))
}

// thermalReadings reads /sys/class/thermal, which every Linux kernel with a temperature sensor has.
func thermalReadings(e sysEnv) []*pb.SensorReading {
	var out []*pb.SensorReading
	zones, _ := filepath.Glob(e.fs.path("/sys/class/thermal/thermal_zone*"))
	sort.Strings(zones)
	for _, z := range zones {
		milli, ok := readNum(z + "/temp")
		if !ok || milli <= -100000 { // some drivers report -274000 or fail
			continue
		}
		r := &pb.SensorReading{Source: filepath.Base(z), Name: readTrimmed(z + "/type"), Kind: "temperature", Value: float64(milli) / 1000, Unit: "°C"}
		trips, _ := filepath.Glob(z + "/trip_point_*_type")
		for _, t := range trips {
			temp, ok := readNum(strings.TrimSuffix(t, "_type") + "_temp")
			if !ok || temp <= 0 {
				continue
			}
			switch readTrimmed(t) {
			case "critical":
				r.Critical = float64(temp) / 1000
			case "hot", "passive":
				if r.High == 0 || float64(temp)/1000 < r.High {
					r.High = float64(temp) / 1000
				}
			}
		}
		out = append(out, r)
	}
	return out
}

// hwmonReadings reads /sys/class/hwmon: temperatures, fans, voltages, currents and power from chips and drivers.
func hwmonReadings(e sysEnv) []*pb.SensorReading {
	var out []*pb.SensorReading
	chips, _ := filepath.Glob(e.fs.path("/sys/class/hwmon/hwmon*"))
	sort.Strings(chips)
	for _, c := range chips {
		chip := readTrimmed(c + "/name")
		if chip == "" {
			chip = filepath.Base(c)
		}
		files, _ := filepath.Glob(c + "/*_input")
		sort.Strings(files)
		for _, f := range files {
			m := reSensorIndex.FindStringSubmatch(filepath.Base(f))
			if m == nil {
				continue
			}
			raw, ok := readNum(f)
			if !ok {
				continue
			}
			prefix := strings.TrimSuffix(f, "_input")
			label := readTrimmed(prefix + "_label")
			if label == "" {
				label = chip + " " + m[1] + m[2]
			}
			r := &pb.SensorReading{Source: filepath.Base(c) + " (" + chip + ")", Name: label}
			switch m[1] {
			case "temp":
				if raw <= -100000 {
					continue
				}
				r.Kind, r.Value, r.Unit = "temperature", float64(raw)/1000, "°C"
				if v, ok := readNum(prefix + "_max"); ok && v > 0 {
					r.High = float64(v) / 1000
				}
				if v, ok := readNum(prefix + "_crit"); ok && v > 0 {
					r.Critical = float64(v) / 1000
				}
			case "fan":
				r.Kind, r.Value, r.Unit = "fan", float64(raw), "RPM"
			case "in":
				r.Kind, r.Value, r.Unit = "voltage", float64(raw)/1000, "V"
			case "curr":
				r.Kind, r.Value, r.Unit = "current", float64(raw)/1000, "A"
			case "power":
				r.Kind, r.Value, r.Unit = "power", float64(raw)/1e6, "W"
			}
			out = append(out, r)
		}
	}
	return out
}

// throttleBits are the flags of a Raspberry Pi's get_throttled value.
var throttleNow = []struct {
	bit  uint
	text string
}{
	{0, "under-voltage: the power supply is too weak"},
	{1, "the CPU speed is capped"},
	{2, "the CPU is throttled"},
	{3, "the temperature limit is reached"},
}

// piThrottle reads the firmware's flags from vcgencmd, or from the kernel's copy of them.
func piThrottle(ctx context.Context, e sysEnv) *pb.ThrottleState {
	t := &pb.ThrottleState{}
	var raw string
	if e.has("vcgencmd") {
		out, err := e.run(ctx, "vcgencmd", "get_throttled")
		if err == nil {
			raw = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(out)), "throttled="))
		} else {
			t.Detail = "vcgencmd get_throttled failed: " + err.Error()
		}
	}
	if raw == "" {
		for _, p := range []string{"/sys/devices/platform/soc/soc:firmware/get_throttled", "/sys/devices/platform/soc/soc:firmware/raspberrypi-hwmon/hwmon/get_throttled"} {
			if v := readTrimmed(e.fs.path(p)); v != "" {
				raw = v
				break
			}
		}
	}
	if raw == "" {
		if t.Detail == "" {
			t.Detail = "the firmware's throttle flags could not be read (vcgencmd is not installed and the kernel does not show them)"
		}
		return t
	}
	v, err := strconv.ParseUint(strings.TrimPrefix(strings.ToLower(raw), "0x"), 16, 32)
	if err != nil {
		t.Detail = "the throttle value " + strconv.Quote(raw) + " was not understood"
		return t
	}
	t.Known, t.Raw = true, fmt.Sprintf("0x%x", v)
	for _, f := range throttleNow {
		if v&(1<<f.bit) != 0 {
			t.Now = append(t.Now, f.text)
		}
		if v&(1<<(f.bit+16)) != 0 {
			t.SinceBoot = append(t.SinceBoot, f.text)
		}
	}
	return t
}

func cpuFreq(e sysEnv) *pb.CpuFreq {
	base := e.fs.path("/sys/devices/system/cpu/cpu0/cpufreq")
	f := &pb.CpuFreq{Governor: readTrimmed(base + "/scaling_governor")}
	f.AvailableGovernors = strings.Fields(readTrimmed(base + "/scaling_available_governors"))
	if v, ok := readNum(base + "/scaling_cur_freq"); ok {
		f.CurrentKhz, f.Known = v, true
	}
	if v, ok := readNum(base + "/cpuinfo_min_freq"); ok {
		f.MinKhz = v
	}
	if v, ok := readNum(base + "/cpuinfo_max_freq"); ok {
		f.MaxKhz = v
	}
	return f
}

func powerSupplies(e sysEnv) []*pb.PowerSupplyInfo {
	var out []*pb.PowerSupplyInfo
	dirs, _ := filepath.Glob(e.fs.path("/sys/class/power_supply/*"))
	sort.Strings(dirs)
	for _, d := range dirs {
		p := &pb.PowerSupplyInfo{Name: filepath.Base(d), Type: readTrimmed(d + "/type"), Status: readTrimmed(d + "/status"), CapacityPercent: -1}
		if v, ok := readNum(d + "/capacity"); ok && v >= 0 && v <= 100 {
			p.CapacityPercent = int32(v) //nolint:gosec // checked to be 0..100
		}
		if v, ok := readNum(d + "/online"); ok {
			p.Online, p.OnlineKnown = v == 1, true
		}
		out = append(out, p)
	}
	return out
}

func isPi(e sysEnv) bool {
	m := readTrimmed(e.fs.path("/proc/device-tree/model"))
	return strings.Contains(m, "Raspberry Pi")
}

// chipOf is the chip name inside a hwmon reading's source, "hwmon0 (cpu_thermal)".
func chipOf(source string) string {
	if i := strings.Index(source, "("); i >= 0 {
		return strings.TrimSuffix(source[i+1:], ")")
	}
	return source
}

func collectSensors(ctx context.Context, e sysEnv) *pb.GetSensorsResponse {
	r := &pb.GetSensorsResponse{Pi: isPi(e)}
	all := thermalReadings(e)
	seen := map[string]bool{}
	for _, t := range all {
		seen[normName(t.Name)+fmt.Sprintf("%.1f", t.Value)] = true
	}
	for _, h := range hwmonReadings(e) {
		// The same temperature often shows both as a thermal zone and as a hwmon chip of the same name.
		if h.Kind == "temperature" && seen[normName(chipOf(h.Source))+fmt.Sprintf("%.1f", h.Value)] {
			continue
		}
		all = append(all, h)
	}
	if len(all) > maxSensorReadings {
		all, r.Truncated = all[:maxSensorReadings], true
	}
	r.Readings = all
	r.Cpu = cpuFreq(e)
	r.Supplies = powerSupplies(e)
	if r.Pi {
		r.Throttle = piThrottle(ctx, e)
		if r.Throttle.Known {
			for _, n := range r.Throttle.Now {
				r.Warnings = append(r.Warnings, "Right now: "+n+".")
			}
			if len(r.Throttle.Now) == 0 && len(r.Throttle.SinceBoot) > 0 {
				r.Warnings = append(r.Warnings, "Since the node started: "+strings.Join(r.Throttle.SinceBoot, "; ")+".")
			}
		}
	}
	for _, s := range r.Readings {
		if s.Kind != "temperature" {
			continue
		}
		switch {
		case s.Critical > 0 && s.Value >= s.Critical-5:
			r.Warnings = append(r.Warnings, fmt.Sprintf("%s is %.0f °C, close to its shut-down level of %.0f °C.", s.Name, s.Value, s.Critical))
		case s.High > 0 && s.Value >= s.High:
			r.Warnings = append(r.Warnings, fmt.Sprintf("%s is %.0f °C, at or over its warning level of %.0f °C.", s.Name, s.Value, s.High))
		case s.High == 0 && s.Critical == 0 && s.Value >= sensorsHotWarn:
			r.Warnings = append(r.Warnings, fmt.Sprintf("%s is %.0f °C, which is hot.", s.Name, s.Value))
		}
	}
	return r
}

// sensorsRunning lets one read of the sensors run at a time: a sysfs read of a dead sensor can block for good, and
// the timeout cannot stop it, so a new request must not start another one behind it.
var sensorsRunning atomic.Bool

// Variables so tests can stand in for a stuck read and a short wait.
var (
	sensorsCollect = collectSensors
	sensorsWait    = 10 * time.Second
)

// GetSensors reports temperatures, fans, voltages, power and throttling. It only reads. The read runs in its own
// goroutine so that a stuck sensor costs one blocked goroutine, not one per request.
func (s *AgentService) GetSensors(ctx context.Context, _ *pb.GetSensorsRequest) (*pb.GetSensorsResponse, error) {
	if !sensorsRunning.CompareAndSwap(false, true) {
		return nil, status.Error(codes.Unavailable, "an earlier read of the sensors has not finished; a sensor may be stuck")
	}
	done := make(chan *pb.GetSensorsResponse, 1)
	go func() {
		defer sensorsRunning.Store(false)
		rctx, cancel := context.WithTimeout(context.Background(), sensorsWait)
		defer cancel()
		done <- sensorsCollect(rctx, realSysEnv())
	}()
	select {
	case r := <-done:
		return r, nil
	case <-time.After(sensorsWait):
		return nil, status.Error(codes.DeadlineExceeded, "reading the sensors took too long; a sensor may be stuck")
	case <-ctx.Done():
		return nil, status.FromContextError(ctx.Err()).Err()
	}
}
