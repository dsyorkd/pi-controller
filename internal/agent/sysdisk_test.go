package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pb "github.com/dsyorkd/pi-controller/proto"
)

const smartOK = `{"device":{"protocol":"ATA"},"model_name":"Samsung SSD 860","smart_status":{"passed":true},"temperature":{"current":34},"power_on_time":{"hours":1234},
"ata_smart_attributes":{"table":[{"id":5,"name":"Reallocated_Sector_Ct","raw":{"value":0,"string":"0"}},{"id":197,"raw":{"value":0}},{"id":198,"raw":{"value":0}}]}}`

const smartBad = `{"device":{"protocol":"ATA"},"model_name":"Old Disk","smart_status":{"passed":true},"temperature":{"current":72},
"ata_smart_attributes":{"table":[{"id":5,"raw":{"value":12}},{"id":197,"raw":{"value":3}}]}}`

const smartFailed = `{"device":{"protocol":"ATA"},"smart_status":{"passed":false}}`

const smartNVMe = `{"device":{"protocol":"NVMe"},"model_name":"WD Blue SN570","smart_status":{"passed":true},"temperature":{"current":41},"power_on_time":{"hours":99},
"nvme_smart_health_information_log":{"critical_warning":0,"percentage_used":93,"media_errors":0}}`

const smartNone = `{"device":{"protocol":"SCSI"},"model_name":"USB bridge","messages":[{"string":"SMART support is: Unavailable - device lacks SMART capability.","severity":"error"}]}`

func TestDiskHealthVerdicts(t *testing.T) {
	h := parseDiskHealth("/dev/sda", []byte(smartOK))
	assert.Equal(t, "ok", h.Verdict)
	assert.Equal(t, "ata", h.Protocol)
	assert.EqualValues(t, 34, h.TemperatureC)
	assert.EqualValues(t, 1234, h.PowerOnHours)
	assert.EqualValues(t, -1, h.PercentUsed)

	h = parseDiskHealth("/dev/sdb", []byte(smartBad))
	assert.Equal(t, "warning", h.Verdict)
	assert.EqualValues(t, 12, h.ReallocatedSectors)
	assert.EqualValues(t, 3, h.PendingSectors)
	assert.Len(t, h.Notes, 3, "pending sectors, remapped sectors and the temperature")

	assert.Equal(t, "failing", parseDiskHealth("/dev/sdc", []byte(smartFailed)).Verdict)

	h = parseDiskHealth("/dev/nvme0n1", []byte(smartNVMe))
	assert.Equal(t, "warning", h.Verdict)
	assert.EqualValues(t, 93, h.PercentUsed)

	h = parseDiskHealth("/dev/sdd", []byte(smartNone))
	assert.Equal(t, "unknown", h.Verdict, "a disk that reports no health is never called ok")
	assert.Contains(t, h.Notes[0], "lacks SMART")

	assert.Equal(t, "unknown", parseDiskHealth("/dev/sde", []byte("garbage")).Verdict)
	assert.Equal(t, "failing", parseDiskHealth("x", []byte(`{"smart_status":{"passed":true},"nvme_smart_health_information_log":{"critical_warning":4}}`)).Verdict)
	assert.Equal(t, "failing", parseDiskHealth("x", []byte(`{"smart_status":{"passed":true},"nvme_smart_health_information_log":{"percentage_used":100}}`)).Verdict)
}

const lsblkTwoDisks = `{"blockdevices":[{"name":"sda","path":"/dev/sda","type":"disk","size":1000},{"name":"zram0","path":"/dev/zram0","type":"disk","size":10},{"name":"sdb","path":"/dev/sdb","type":"disk","size":1000}]}`

func TestDiskHealthReadsEachDiskAndNeverWakesOne(t *testing.T) {
	var askedMu sync.Mutex
	var asked []string
	e := fakeEnv(t, []string{"smartctl", "lsblk"}, nil)
	e.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "lsblk" {
			return []byte(lsblkTwoDisks), nil
		}
		askedMu.Lock()
		asked = append(asked, name+" "+args[len(args)-1]+" "+args[len(args)-3]+args[len(args)-2])
		askedMu.Unlock()
		if args[len(args)-1] == "/dev/sdb" {
			return []byte(`{"messages":[{"string":"Device is in STANDBY mode, exit(2)"}]}`), errors.New("exit status 2")
		}
		return []byte(smartBad), errors.New("exit status 64") // a disk with problems exits non-zero
	}
	res := collectDiskHealth(context.Background(), e)
	require.Len(t, res.Disks, 2, "zram is not a disk to check")
	assert.Equal(t, "warning", res.Disks[0].Verdict, "output is used even when smartctl exits non-zero")
	assert.Equal(t, "asleep", res.Disks[1].Verdict)
	assert.ElementsMatch(t, []string{"smartctl /dev/sda -nstandby", "smartctl /dev/sdb -nstandby"}, asked)
}

func TestDiskHealthSaysWhyNothingWasRead(t *testing.T) {
	e := fakeEnv(t, []string{"lsblk"}, map[string]string{})
	e.run = func(_ context.Context, name string, _ ...string) ([]byte, error) {
		if name == "lsblk" {
			return []byte(lsblkTwoDisks), nil
		}
		return nil, errors.New("not run")
	}
	res := collectDiskHealth(context.Background(), e)
	assert.False(t, res.SmartctlInstalled)
	assert.Contains(t, res.Message, "smartmontools")
	assert.Empty(t, res.Disks)
}

func TestAHardwareRAIDVolumeIsNeverReportedOk(t *testing.T) {
	cases := map[string]string{
		"megaraid device type": `{"device":{"type":"megaraid,0","protocol":"SCSI"},"model_name":"X","smart_status":{"passed":true}}`,
		"cciss device type":    `{"device":{"type":"cciss,1"},"model_name":"X","smart_status":{"passed":true}}`,
		"areca device type":    `{"device":{"type":"areca,1"},"smart_status":{"passed":true}}`,
		"PERC model":           `{"model_name":"PERC H730P Mini","smart_status":{"passed":true}}`,
		"MegaRAID vendor":      `{"vendor":"LSI","product":"MegaRAID SAS 9361","smart_status":{"passed":true}}`,
		"logical volume":       `{"scsi_vendor":"HP","scsi_product":"LOGICAL VOLUME","smart_status":{"passed":true}}`,
		"virtual disk":         `{"model_name":"Dell Virtual Disk","smart_status":{"passed":true}}`,
		"smart array":          `{"scsi_vendor":"HPE","scsi_product":"Smart Array P408i","smart_status":{"passed":true}}`,
		"raid in the name":     `{"model_name":"Adaptec RAID 5405","smart_status":{"passed":true}}`,
	}
	for name, js := range cases {
		h := parseDiskHealth("/dev/sda", []byte(js))
		assert.Equal(t, "unknown", h.Verdict, name)
		assert.Contains(t, h.Notes[0], "RAID controller's volume", name)
		assert.Contains(t, h.Notes[0], "member disks cannot be read from here", name)
	}
	// An ordinary disk is still ok, and one with no health status is still unknown.
	assert.Equal(t, "ok", parseDiskHealth("/dev/sda", []byte(smartOK)).Verdict)
	assert.Equal(t, "unknown", parseDiskHealth("/dev/sda", []byte(`{"model_name":"Some Disk"}`)).Verdict)
}

func diskEnv(t *testing.T, run func(dev string) ([]byte, error)) sysEnv {
	e := fakeEnv(t, []string{"smartctl", "lsblk"}, nil)
	var b strings.Builder
	b.WriteString(`{"blockdevices":[`)
	for i := 0; i < 6; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `{"name":"sd%c","path":"/dev/sd%c","type":"disk","size":1000}`, 'a'+i, 'a'+i)
	}
	b.WriteString(`]}`)
	e.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "lsblk" {
			return []byte(b.String()), nil
		}
		return run(args[len(args)-1])
	}
	return e
}

func fastLimits(t *testing.T, total time.Duration) {
	ow, ot, oc := diskReadWorkers, diskReadTotal, diskCacheTTL
	diskReadTotal = total
	t.Cleanup(func() { diskReadWorkers, diskReadTotal, diskCacheTTL = ow, ot, oc })
}

// The reads block until four of them have started, so the test does not depend
// on how fast the machine is: the fifth read is given time to start (it must
// not), then all are released.
func TestAtMostFourDisksAreReadAtOnce(t *testing.T) {
	fastLimits(t, 30*time.Second)
	var now, peak atomic.Int32
	fourStarted := make(chan struct{})
	var once sync.Once
	release := make(chan struct{})
	e := diskEnv(t, func(string) ([]byte, error) {
		n := now.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		if n >= 4 {
			once.Do(func() { close(fourStarted) })
		}
		<-release
		now.Add(-1)
		return []byte(smartOK), nil
	})
	done := make(chan *pb.GetDiskHealthResponse, 1)
	go func() { done <- collectDiskHealth(context.Background(), e) }()

	select {
	case <-fourStarted: // they are read together, not one after another
	case <-time.After(20 * time.Second):
		t.Fatal("four reads never ran at the same time")
	}
	time.Sleep(200 * time.Millisecond) // a fifth, if it were going to start, has had its chance
	assert.Equal(t, int32(4), now.Load(), "only four reads run while the other two wait")
	close(release)

	res := <-done
	require.Len(t, res.Disks, 6)
	for _, d := range res.Disks {
		assert.Equal(t, "ok", d.Verdict)
	}
	assert.Equal(t, int32(4), peak.Load(), "never more than four at once, and four did run together")
}

func TestOneHungDiskDoesNotTakeTheOthersDownAndIsNotStartedTwice(t *testing.T) {
	fastLimits(t, 150*time.Millisecond)
	release := make(chan struct{})
	var starts sync.Map
	var sdcRuns atomic.Int32
	e := diskEnv(t, func(dev string) ([]byte, error) {
		if dev == "/dev/sdc" {
			sdcRuns.Add(1)
			<-release // stuck in the kernel: cannot be killed
			return nil, errors.New("late")
		}
		starts.Store(dev, true)
		return []byte(smartOK), nil
	})
	res := collectDiskHealth(context.Background(), e)
	require.Len(t, res.Disks, 6)
	for _, d := range res.Disks {
		if d.Device == "/dev/sdc" {
			assert.Equal(t, "unknown", d.Verdict)
			assert.Contains(t, d.Notes[0], "did not answer in time")
		} else {
			assert.Equal(t, "ok", d.Verdict, d.Device)
		}
	}
	// A second read while the first smartctl is still stuck does not start another for that disk.
	res = collectDiskHealth(context.Background(), e)
	for _, d := range res.Disks {
		if d.Device == "/dev/sdc" {
			assert.Contains(t, d.Notes[0], "still running")
		}
	}
	assert.EqualValues(t, 1, sdcRuns.Load())
	close(release)
	require.Eventually(t, func() bool { return claimDisk("/dev/sdc") }, 2*time.Second, 5*time.Millisecond)
	releaseDisk("/dev/sdc")
}

func TestTheReadingIsCachedSharedAndRefreshedAtMostOncePerMinute(t *testing.T) {
	fastLimits(t, 5*time.Second)
	var reads atomic.Int32
	gate := make(chan struct{})
	e := diskEnv(t, func(dev string) ([]byte, error) {
		if dev == "/dev/sda" {
			reads.Add(1)
			<-gate
		}
		return []byte(smartOK), nil
	})
	c := &diskCache{}
	// Viewers who ask at the same time share one run.
	var wg sync.WaitGroup
	got := make([]*pb.GetDiskHealthResponse, 5)
	for i := range got {
		wg.Add(1)
		go func(i int) { defer wg.Done(); got[i] = c.get(context.Background(), e, false) }(i)
	}
	require.Eventually(t, func() bool { return reads.Load() == 1 }, 5*time.Second, time.Millisecond, "one read is running")
	close(gate)
	wg.Wait()
	assert.EqualValues(t, 1, reads.Load())
	for _, r := range got {
		assert.Len(t, r.Disks, 6)
	}
	// Later asks come from the cache, with an age.
	r := c.get(context.Background(), e, false)
	assert.EqualValues(t, 1, reads.Load())
	assert.LessOrEqual(t, r.AgeSeconds, int64(2))
	// A refresh reads again; one right after it is answered from the cache.
	c.mu.Lock()
	c.forcedAt = time.Time{}
	c.mu.Unlock()
	c.get(context.Background(), e, true)
	assert.EqualValues(t, 2, reads.Load())
	c.get(context.Background(), e, true)
	assert.EqualValues(t, 2, reads.Load(), "a second refresh within a minute is not run")
	// An old reading is read again.
	c.mu.Lock()
	c.at = time.Now().Add(-11 * time.Minute)
	c.mu.Unlock()
	c.get(context.Background(), e, false)
	assert.EqualValues(t, 3, reads.Load())
}
