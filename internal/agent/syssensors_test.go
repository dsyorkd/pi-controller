package agent

import (
	"context"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/dsyorkd/pi-controller/proto"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func sensorNode(t *testing.T, bins []string, cmds map[string]string) sysEnv {
	e := fakeEnv(t, bins, cmds)
	writeFile(t, e.fs.root, "proc/device-tree/model", "Raspberry Pi 5 Model B Rev 1.0\x00")
	writeFile(t, e.fs.root, "sys/class/thermal/thermal_zone0/type", "cpu-thermal\n")
	writeFile(t, e.fs.root, "sys/class/thermal/thermal_zone0/temp", "52500\n")
	writeFile(t, e.fs.root, "sys/class/thermal/thermal_zone0/trip_point_0_type", "passive\n")
	writeFile(t, e.fs.root, "sys/class/thermal/thermal_zone0/trip_point_0_temp", "85000\n")
	writeFile(t, e.fs.root, "sys/class/thermal/thermal_zone0/trip_point_1_type", "critical\n")
	writeFile(t, e.fs.root, "sys/class/thermal/thermal_zone0/trip_point_1_temp", "110000\n")
	// The same temperature again as a hwmon chip, a fan, a voltage, and a chip that reports nonsense.
	writeFile(t, e.fs.root, "sys/class/hwmon/hwmon0/name", "cpu_thermal\n")
	writeFile(t, e.fs.root, "sys/class/hwmon/hwmon0/temp1_input", "52500\n")
	writeFile(t, e.fs.root, "sys/class/hwmon/hwmon1/name", "pwmfan\n")
	writeFile(t, e.fs.root, "sys/class/hwmon/hwmon1/fan1_input", "3100\n")
	writeFile(t, e.fs.root, "sys/class/hwmon/hwmon2/name", "rpi_volt\n")
	writeFile(t, e.fs.root, "sys/class/hwmon/hwmon2/in0_input", "5100\n")
	writeFile(t, e.fs.root, "sys/class/hwmon/hwmon2/in0_label", "ext5v\n")
	writeFile(t, e.fs.root, "sys/class/hwmon/hwmon3/name", "broken\n")
	writeFile(t, e.fs.root, "sys/class/hwmon/hwmon3/temp1_input", "-274000\n")
	writeFile(t, e.fs.root, "sys/class/hwmon/hwmon3/temp2_input", "not a number\n")
	writeFile(t, e.fs.root, "sys/devices/system/cpu/cpu0/cpufreq/scaling_cur_freq", "1500000\n")
	writeFile(t, e.fs.root, "sys/devices/system/cpu/cpu0/cpufreq/cpuinfo_min_freq", "600000\n")
	writeFile(t, e.fs.root, "sys/devices/system/cpu/cpu0/cpufreq/cpuinfo_max_freq", "2400000\n")
	writeFile(t, e.fs.root, "sys/devices/system/cpu/cpu0/cpufreq/scaling_governor", "ondemand\n")
	writeFile(t, e.fs.root, "sys/class/power_supply/BAT0/type", "Battery\n")
	writeFile(t, e.fs.root, "sys/class/power_supply/BAT0/status", "Discharging\n")
	writeFile(t, e.fs.root, "sys/class/power_supply/BAT0/capacity", "87\n")
	return e
}

func TestSensorsReadTemperaturesFansVoltagesAndLimits(t *testing.T) {
	e := sensorNode(t, nil, nil)
	r := collectSensors(context.Background(), e)
	byName := map[string]float64{}
	for _, s := range r.Readings {
		byName[s.Name] = s.Value
	}
	assert.Equal(t, 52.5, byName["cpu-thermal"])
	assert.Equal(t, 3100.0, byName["pwmfan fan1"])
	assert.Equal(t, 5.1, byName["ext5v"])
	assert.Len(t, r.Readings, 3, "the repeated temperature and the nonsense readings are left out")
	assert.Equal(t, 85.0, r.Readings[0].High)
	assert.Equal(t, 110.0, r.Readings[0].Critical)
	assert.Equal(t, int64(2400000), r.Cpu.MaxKhz)
	assert.Equal(t, "ondemand", r.Cpu.Governor)
	require.Len(t, r.Supplies, 1)
	assert.Equal(t, int32(87), r.Supplies[0].CapacityPercent)
	assert.Empty(t, r.Warnings)
}

func TestSensorsSayWhatTheFirmwareReportsAboutPowerAndHeat(t *testing.T) {
	e := sensorNode(t, []string{"vcgencmd"}, map[string]string{"vcgencmd get_throttled": "throttled=0x50005\n"})
	r := collectSensors(context.Background(), e)
	require.True(t, r.Throttle.Known)
	assert.Equal(t, "0x50005", r.Throttle.Raw)
	assert.Len(t, r.Throttle.Now, 2)
	assert.Len(t, r.Throttle.SinceBoot, 2)
	assert.Contains(t, r.Warnings[0], "Right now: under-voltage")

	// Only the past: said as history, not as a present problem.
	e = sensorNode(t, []string{"vcgencmd"}, map[string]string{"vcgencmd get_throttled": "throttled=0x50000\n"})
	r = collectSensors(context.Background(), e)
	assert.Empty(t, r.Throttle.Now)
	assert.Contains(t, r.Warnings[0], "Since the node started")

	// No vcgencmd: the kernel's copy; neither: it says it could not tell.
	e = sensorNode(t, nil, nil)
	writeFile(t, e.fs.root, "sys/devices/platform/soc/soc:firmware/get_throttled", "0x0\n")
	r = collectSensors(context.Background(), e)
	assert.True(t, r.Throttle.Known)
	e = sensorNode(t, nil, nil)
	r = collectSensors(context.Background(), e)
	assert.False(t, r.Throttle.Known)
	assert.NotEmpty(t, r.Throttle.Detail)
	e = sensorNode(t, []string{"vcgencmd"}, map[string]string{"vcgencmd get_throttled": "throttled=zzz\n"})
	assert.Contains(t, collectSensors(context.Background(), e).Throttle.Detail, "not understood")
}

func TestSensorsWarnAboutHeat(t *testing.T) {
	e := sensorNode(t, nil, nil)
	writeFile(t, e.fs.root, "sys/class/thermal/thermal_zone0/temp", "108000\n")
	r := collectSensors(context.Background(), e)
	assert.Contains(t, r.Warnings[0], "close to its shut-down level")
	writeFile(t, e.fs.root, "sys/class/thermal/thermal_zone0/temp", "90000\n")
	assert.Contains(t, collectSensors(context.Background(), e).Warnings[0], "warning level")
	// A sensor with no limits of its own is called hot at 80.
	e = fakeEnv(t, nil, nil)
	writeFile(t, e.fs.root, "sys/class/hwmon/hwmon0/name", "nvme\n")
	writeFile(t, e.fs.root, "sys/class/hwmon/hwmon0/temp1_input", "81000\n")
	r = collectSensors(context.Background(), e)
	assert.False(t, r.Pi)
	assert.Nil(t, r.Throttle, "the firmware's flags are for a Raspberry Pi only")
	assert.Contains(t, r.Warnings[0], "which is hot")
}

func TestSensorsOnANodeWithNothingToReadAreEmptyNotAnError(t *testing.T) {
	r := collectSensors(context.Background(), fakeEnv(t, nil, nil))
	assert.Empty(t, r.Readings)
	assert.Empty(t, r.Warnings)
}

func TestAStuckSensorReadIsNotStackedUpBehind(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{}, 4)
	oldCollect, oldWait := sensorsCollect, sensorsWait
	sensorsCollect = func(context.Context, sysEnv) *pb.GetSensorsResponse {
		started <- struct{}{}
		<-release // a read that never comes back
		return &pb.GetSensorsResponse{}
	}
	sensorsWait = 50 * time.Millisecond
	t.Cleanup(func() {
		close(release)
		require.Eventually(t, func() bool { return !sensorsRunning.Load() }, time.Second, 5*time.Millisecond)
		sensorsCollect, sensorsWait = oldCollect, oldWait
	})
	s := &AgentService{}
	_, err := s.GetSensors(context.Background(), &pb.GetSensorsRequest{})
	assert.Equal(t, codes.DeadlineExceeded, status.Code(err), "the request returns on time")
	_, err = s.GetSensors(context.Background(), &pb.GetSensorsRequest{})
	assert.Equal(t, codes.Unavailable, status.Code(err), "and no second read is started behind the stuck one")
	assert.Len(t, started, 1)
}

func TestAPowerSupplyWhoseFlagCannotBeReadIsUnknownNotUnplugged(t *testing.T) {
	e := fakeEnv(t, nil, nil)
	writeFile(t, e.fs.root, "sys/class/power_supply/AC/type", "Mains\n")
	writeFile(t, e.fs.root, "sys/class/power_supply/AC/online", "garbage\n")
	writeFile(t, e.fs.root, "sys/class/power_supply/USB/type", "USB\n")
	writeFile(t, e.fs.root, "sys/class/power_supply/USB/online", "0\n")
	writeFile(t, e.fs.root, "sys/class/power_supply/BAT1/type", "Battery\n")
	writeFile(t, e.fs.root, "sys/class/power_supply/BAT1/online", "1\n")
	got := map[string]*pb.PowerSupplyInfo{}
	for _, p := range powerSupplies(e) {
		got[p.Name] = p
	}
	assert.False(t, got["AC"].OnlineKnown)
	assert.False(t, got["AC"].Online)
	assert.True(t, got["USB"].OnlineKnown)
	assert.False(t, got["USB"].Online)
	assert.True(t, got["BAT1"].OnlineKnown && got["BAT1"].Online)
}
