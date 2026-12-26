package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	pb "github.com/dsyorkd/pi-controller/proto"
)

const (
	smartctl        = "smartctl"
	maxHealthDisks  = 16
	diskReadTimeout = 20 * time.Second
	hotCelsius      = 70
)

// smartJSON is the part of `smartctl -j -a` this reads. Missing fields stay zero.
type smartJSON struct {
	ModelName   string                          `json:"model_name"`
	Vendor      string                          `json:"vendor"`
	Product     string                          `json:"product"`
	ScsiVendor  string                          `json:"scsi_vendor"`
	ScsiProduct string                          `json:"scsi_product"`
	Device      struct{ Protocol, Type string } `json:"device"`
	SmartStatus *struct{ Passed bool }          `json:"smart_status"`
	Temperature struct{ Current int }           `json:"temperature"`
	PowerOnTime struct{ Hours int64 }           `json:"power_on_time"`
	ATA         struct {
		Table []struct {
			ID  int                   `json:"id"`
			Raw struct{ Value int64 } `json:"raw"`
		} `json:"table"`
	} `json:"ata_smart_attributes"`
	NVMe *struct {
		CriticalWarning int64 `json:"critical_warning"`
		PercentageUsed  int   `json:"percentage_used"`
		MediaErrors     int64 `json:"media_errors"`
	} `json:"nvme_smart_health_information_log"`
	Messages []struct {
		String   string `json:"string"`
		Severity string `json:"severity"`
	} `json:"messages"`
	smartSelfTestJSON
}

var raidWords = regexp.MustCompile(`(?i)PERC|MegaRAID|LOGICAL VOLUME|Virtual Disk|RAID|Smart Array`)

func firstNonEmpty(v ...string) string {
	for _, x := range v {
		if x != "" {
			return x
		}
	}
	return ""
}

// isRAIDVolume spots a volume made by a hardware RAID controller, from the
// device type smartctl was given or from what the volume calls itself.
func isRAIDVolume(j smartJSON) bool {
	t := strings.ToLower(j.Device.Type)
	for _, p := range []string{"megaraid", "cciss", "areca", "3ware", "hpt", "aacraid"} {
		if strings.HasPrefix(t, p) {
			return true
		}
	}
	return raidWords.MatchString(strings.Join([]string{j.ModelName, j.Vendor, j.Product, j.ScsiVendor, j.ScsiProduct}, " "))
}

// parseDiskHealth turns smartctl's JSON into a verdict. Anything unreadable
// is "unknown" with the reason, never "ok".
func parseDiskHealth(dev string, out []byte) *pb.DiskHealth {
	h := &pb.DiskHealth{Device: dev, Verdict: "unknown", PercentUsed: -1}
	var j smartJSON
	if err := json.Unmarshal(out, &j); err != nil {
		h.Notes = []string{"smartctl did not print anything readable"}
		return h
	}
	h.Model, h.Protocol = j.ModelName, strings.ToLower(j.Device.Protocol)
	if h.Model == "" {
		h.Model = strings.TrimSpace(firstNonEmpty(j.Vendor, j.ScsiVendor) + " " + firstNonEmpty(j.Product, j.ScsiProduct))
	}
	h.TemperatureC, h.PowerOnHours = int32(j.Temperature.Current), j.PowerOnTime.Hours
	for _, a := range j.ATA.Table {
		switch a.ID {
		case 5:
			h.ReallocatedSectors = a.Raw.Value
		case 197:
			h.PendingSectors = a.Raw.Value
		case 198:
			h.UncorrectableSectors = a.Raw.Value
		}
	}
	if isRAIDVolume(j) {
		// The controller reports one status for the whole volume, so a failing disk inside it can still read "passed".
		h.Notes = []string{"this is a RAID controller's volume; its member disks cannot be read from here, so its health is not known"}
		return h
	}
	fillSelfTest(h, &j.smartSelfTestJSON)
	critical := int64(0)
	if j.NVMe != nil {
		h.PercentUsed, h.MediaErrors, critical = int32(j.NVMe.PercentageUsed), j.NVMe.MediaErrors, j.NVMe.CriticalWarning
	}
	if j.SmartStatus == nil {
		for _, m := range j.Messages {
			h.Notes = append(h.Notes, m.String)
		}
		if len(h.Notes) == 0 {
			h.Notes = []string{"the disk does not report SMART health (USB bridges and some controllers hide it)"}
		}
		return h
	}
	h.Verdict = "ok"
	warn := func(v, why string) {
		if h.Verdict != "failing" {
			h.Verdict = v
		}
		h.Notes = append(h.Notes, why)
	}
	switch {
	case !j.SmartStatus.Passed:
		warn("failing", "the disk's own health check failed; back it up and replace it")
	}
	if critical != 0 {
		warn("failing", fmt.Sprintf("the drive reports a critical warning (flags %#x)", critical))
	}
	if h.PercentUsed >= 100 {
		warn("failing", "the drive has used up its rated life")
	} else if h.PercentUsed >= 90 {
		warn("warning", fmt.Sprintf("the drive has used %d%% of its rated life", h.PercentUsed))
	}
	if h.PendingSectors > 0 || h.UncorrectableSectors > 0 {
		warn("warning", "sectors are waiting to be remapped or cannot be read")
	}
	if h.ReallocatedSectors > 0 {
		warn("warning", fmt.Sprintf("%d sectors have been remapped", h.ReallocatedSectors))
	}
	if h.MediaErrors > 0 {
		warn("warning", fmt.Sprintf("%d media errors", h.MediaErrors))
	}
	if h.LastSelfTestFailed {
		warn("failing", "the disk's last self-test found a problem ("+h.LastSelfTest+")")
	}
	if h.TemperatureC >= hotCelsius {
		warn("warning", fmt.Sprintf("the disk is at %d °C", h.TemperatureC))
	}
	return h
}

// Limits for reading disks: a few at a time, and one overall time limit, so one disk that hangs cannot take the whole card down.
var (
	diskReadWorkers = 4
	diskReadTotal   = 25 * time.Second
	diskCacheTTL    = 10 * time.Minute
	diskRefreshGap  = time.Minute
)

// diskBusy marks disks whose smartctl has not returned. A smartctl stuck in
// the kernel cannot be killed, so none is started for that disk again while
// the first is still running.
var diskBusy = struct {
	sync.Mutex
	m map[string]bool
}{m: map[string]bool{}}

func claimDisk(dev string) bool {
	diskBusy.Lock()
	defer diskBusy.Unlock()
	if diskBusy.m[dev] {
		return false
	}
	diskBusy.m[dev] = true
	return true
}

func releaseDisk(dev string) {
	diskBusy.Lock()
	delete(diskBusy.m, dev)
	diskBusy.Unlock()
}

func unknownDisk(dev, why string) *pb.DiskHealth {
	return &pb.DiskHealth{Device: dev, Verdict: "unknown", PercentUsed: -1, Notes: []string{why}}
}

// readDisk reads one disk without waking it.
func readDisk(ctx context.Context, e sysEnv, dev string) *pb.DiskHealth {
	cctx, cancel := context.WithTimeout(ctx, diskReadTimeout)
	defer cancel()
	// smartctl's exit status is a bit mask that is non-zero for a disk with
	// problems, so the output matters more than the error.
	out, runErr := e.run(cctx, smartctl, "-j", "-a", "-n", "standby", dev)
	h := parseDiskHealth(dev, out)
	if len(out) == 0 && runErr != nil {
		h.Notes = []string{"smartctl could not read this disk: " + runErr.Error()}
	} else if strings.Contains(string(out), "STANDBY") || strings.Contains(strings.ToLower(string(out)), "in standby") {
		h.Verdict, h.Notes = "asleep", []string{"the disk is asleep; it was not woken to read it"}
	}
	return h
}

// collectDiskHealth reads SMART data from each whole disk, up to four at a
// time and within one overall limit. A disk that has not answered by then is
// "unknown" and the others still come back.
func collectDiskHealth(ctx context.Context, e sysEnv) *pb.GetDiskHealthResponse {
	res := &pb.GetDiskHealthResponse{SmartctlInstalled: e.has(smartctl)}
	devs, err := collectBlockDevices(ctx, e)
	if err != nil {
		res.Message = "the node's disks could not be listed: " + err.Error()
		return res
	}
	var disks []string
	for _, d := range devs {
		if d.Type == "disk" && !strings.HasPrefix(d.Name, "zram") && !strings.HasPrefix(d.Name, "ram") && len(disks) < maxHealthDisks {
			disks = append(disks, d.Path)
		}
	}
	if len(disks) == 0 {
		res.Message = "no physical disks were found"
		return res
	}
	if !res.SmartctlInstalled {
		res.Message = "smartctl (the smartmontools package) is not installed, so disk health cannot be read; install smartmontools from the Updates tab"
		return res
	}
	total, cancel := context.WithTimeout(ctx, diskReadTotal)
	defer cancel()
	type result struct {
		i int
		h *pb.DiskHealth
	}
	out := make(chan result, len(disks)) // large enough that a late goroutine never blocks
	sem := make(chan struct{}, diskReadWorkers)
	got := make([]*pb.DiskHealth, len(disks))
	pending := 0
	for i, dev := range disks {
		if !claimDisk(dev) {
			got[i] = unknownDisk(dev, "an earlier read of this disk is still running and has not answered, so it was not started again")
			continue
		}
		pending++
		go func(i int, dev string) {
			select {
			case sem <- struct{}{}:
			case <-total.Done():
				releaseDisk(dev)
				return
			}
			h := readDisk(total, e, dev)
			<-sem
			// Give the disk back before the answer is delivered: the caller may
			// start the next read as soon as it has every answer, and must not
			// find the disk still claimed by this one.
			releaseDisk(dev)
			out <- result{i, h}
		}(i, dev)
	}
	for ; pending > 0; pending-- {
		select {
		case r := <-out:
			got[r.i] = r.h
		case <-total.Done():
			pending = 1 // leave the loop; what has not answered is filled in below
		}
	}
	for i, dev := range disks {
		if got[i] == nil {
			got[i] = unknownDisk(dev, "did not answer in time")
		}
	}
	res.Disks = got
	return res
}

// diskCache keeps the last reading so that page opens, window focus and
// polling by several viewers do not each run smartctl on every disk.
type diskCache struct {
	mu       sync.Mutex
	res      *pb.GetDiskHealthResponse
	at       time.Time
	forcedAt time.Time
	running  chan struct{} // closed when the read in progress ends
}

var agentDiskCache = &diskCache{}

// get returns the cached reading when it is fresh. refresh skips the cache,
// but a refresh within a minute of the last one is answered from the cache
// too. Viewers who ask while a read is running share it.
func (c *diskCache) get(ctx context.Context, e sysEnv, refresh bool) *pb.GetDiskHealthResponse {
	for {
		c.mu.Lock()
		fresh := c.res != nil && time.Since(c.at) < diskCacheTTL
		if refresh && time.Since(c.forcedAt) < diskRefreshGap {
			refresh = false
		}
		if fresh && !refresh {
			r := c.snapshot()
			c.mu.Unlock()
			return r
		}
		if c.running != nil {
			wait := c.running
			c.mu.Unlock()
			select {
			case <-wait:
				refresh = false // the read that just ended is as fresh as a refresh would be
				continue
			case <-ctx.Done():
				return &pb.GetDiskHealthResponse{SmartctlInstalled: true, Message: "the disks are still being read; try again in a moment"}
			}
		}
		c.running = make(chan struct{})
		if refresh {
			c.forcedAt = time.Now()
		}
		c.mu.Unlock()

		res := collectDiskHealth(context.WithoutCancel(ctx), e)

		c.mu.Lock()
		if len(res.Disks) > 0 || res.Message != "" {
			c.res, c.at = res, time.Now()
		}
		done := c.running
		c.running = nil
		c.mu.Unlock()
		close(done)
		return res
	}
}

// forget drops the cached reading, so that the next read goes to the disks (after a self-test was started or stopped).
func (c *diskCache) forget() {
	c.mu.Lock()
	c.at, c.forcedAt = time.Time{}, time.Time{}
	c.mu.Unlock()
}

// snapshot is the cached reading with its age; c.mu must be held.
func (c *diskCache) snapshot() *pb.GetDiskHealthResponse {
	r := proto.Clone(c.res).(*pb.GetDiskHealthResponse) // a copy, so the age does not change what is cached
	r.AgeSeconds = int64(time.Since(c.at).Seconds())
	return r
}

// GetDiskHealth reads the SMART health of the node's disks, from the cache when it is fresh.
func (s *AgentService) GetDiskHealth(ctx context.Context, req *pb.GetDiskHealthRequest) (*pb.GetDiskHealthResponse, error) {
	return agentDiskCache.get(ctx, realSysEnv(), req.GetRefresh()), nil
}
