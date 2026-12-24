package agent

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
	var asked []string
	e := fakeEnv(t, []string{"smartctl", "lsblk"}, nil)
	e.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "lsblk" {
			return []byte(lsblkTwoDisks), nil
		}
		asked = append(asked, name+" "+args[len(args)-1]+" "+args[len(args)-3]+args[len(args)-2])
		if args[len(args)-1] == "/dev/sdb" {
			return []byte(`{"messages":[{"string":"Device is in STANDBY mode, exit(2)"}]}`), errors.New("exit status 2")
		}
		return []byte(smartBad), errors.New("exit status 64") // a disk with problems exits non-zero
	}
	res := collectDiskHealth(context.Background(), e)
	require.Len(t, res.Disks, 2, "zram is not a disk to check")
	assert.Equal(t, "warning", res.Disks[0].Verdict, "output is used even when smartctl exits non-zero")
	assert.Equal(t, "asleep", res.Disks[1].Verdict)
	assert.Equal(t, []string{"smartctl /dev/sda -nstandby", "smartctl /dev/sdb -nstandby"}, asked)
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
