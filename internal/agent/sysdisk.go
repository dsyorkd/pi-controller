package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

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
	if h.TemperatureC >= hotCelsius {
		warn("warning", fmt.Sprintf("the disk is at %d °C", h.TemperatureC))
	}
	return h
}

// collectDiskHealth reads SMART data from each whole disk, without waking one
// that is asleep.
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
	for _, dev := range disks {
		cctx, cancel := context.WithTimeout(ctx, diskReadTimeout)
		// smartctl's exit status is a bit mask that is non-zero for a disk with
		// problems, so the output matters more than the error.
		out, runErr := e.run(cctx, smartctl, "-j", "-a", "-n", "standby", dev)
		cancel()
		h := parseDiskHealth(dev, out)
		if len(out) == 0 && runErr != nil {
			h.Notes = []string{"smartctl could not read this disk: " + runErr.Error()}
		} else if strings.Contains(string(out), "STANDBY") || strings.Contains(strings.ToLower(string(out)), "in standby") {
			h.Verdict, h.Notes = "asleep", []string{"the disk is asleep; it was not woken to read it"}
		}
		res.Disks = append(res.Disks, h)
	}
	return res
}

// GetDiskHealth reads the SMART health of the node's disks.
func (s *AgentService) GetDiskHealth(ctx context.Context, _ *pb.GetDiskHealthRequest) (*pb.GetDiskHealthResponse, error) {
	return collectDiskHealth(ctx, realSysEnv()), nil
}
