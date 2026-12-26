package agent

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// A fake disk that follows smartctl's commands: -t starts a test, -X stops it, -a reports the state.
type fakeSmartDisk struct {
	mu        sync.Mutex
	supported bool
	running   bool
	failLast  bool
	refuse    bool // the disk does not take the start command
}

func (d *fakeSmartDisk) report() string {
	status := `{"value":0,"string":"completed without error","passed":true}`
	if d.running {
		status = `{"value":249,"string":"in progress, 90% remaining","remaining_percent":90}`
	}
	last := `{"type":{"string":"Short offline"},"status":{"string":"Completed without error","passed":true},"lifetime_hours":1200}`
	if d.failLast {
		last = `{"type":{"string":"Extended offline"},"status":{"string":"Completed: read failure","passed":false},"lifetime_hours":1300}`
	}
	return fmt.Sprintf(`{"model_name":"Disk","device":{"protocol":"ATA"},"smart_status":{"passed":true},
	 "ata_smart_data":{"self_test":{"status":%s,"polling_minutes":{"short":2,"extended":180}},"capabilities":{"self_tests_supported":%t}},
	 "ata_smart_self_test_log":{"standard":{"table":[%s]}}}`, status, d.supported, last)
}

func smartNode(t *testing.T, d *fakeSmartDisk) *changeEnv {
	t.Helper()
	ce := newChangeEnv(t, "smartctl", "lsblk")
	inner := ce.run
	ce.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		key := strings.Join(append([]string{name}, args...), " ")
		d.mu.Lock()
		defer d.mu.Unlock()
		switch key {
		case "lsblk --json --bytes --output NAME,PATH,TYPE,SIZE,MODEL,FSTYPE,LABEL,MOUNTPOINT,RO,RM":
			return []byte(lsblkTwoDisks), nil
		case "smartctl -j -a /dev/sda":
			return []byte(d.report()), nil
		case "smartctl -t short /dev/sda", "smartctl -t long /dev/sda":
			if d.refuse {
				return []byte("Invalid command"), fmt.Errorf("exit 4")
			}
			d.running = true
			ce.mu.Lock()
			ce.cmds = append(ce.cmds, key)
			ce.mu.Unlock()
			return []byte("Drive command successful.\nTesting has begun.\n"), nil
		case "smartctl -X /dev/sda":
			d.running = false
			ce.mu.Lock()
			ce.cmds = append(ce.cmds, key)
			ce.mu.Unlock()
			return []byte("Self-testing aborted!\n"), nil
		}
		return inner(ctx, name, args...)
	}
	return ce
}

func smartReq(action string) *pb.SystemChange {
	return &pb.SystemChange{Kind: "smart", SmartAction: action, SmartDev: "/dev/sda"}
}

func TestSelfTestRequestsAreChecked(t *testing.T) {
	ce := smartNode(t, &fakeSmartDisk{supported: true})
	for _, c := range []*pb.SystemChange{
		{Kind: "smart", SmartAction: "format", SmartDev: "/dev/sda"},
		{Kind: "smart", SmartAction: "start_short", SmartDev: "/dev/sda1"},
		{Kind: "smart", SmartAction: "start_short", SmartDev: "sda"},
		{Kind: "smart", SmartAction: "start_short", SmartDev: "/dev/sda; rm -rf /"},
		{Kind: "smart", SmartAction: "start_short", SmartDev: "-t"},
	} {
		_, err := smartTestChange{}.plan(context.Background(), ce.sysEnv, c)
		assert.Error(t, err, c.String())
	}
	assert.Empty(t, ce.commands(), "nothing is run for a request that is not valid")
}

func TestASelfTestIsPlannedWithItsLengthAndStartedOnce(t *testing.T) {
	d := &fakeSmartDisk{supported: true}
	ce := smartNode(t, d)
	p, err := smartTestChange{}.plan(context.Background(), ce.sysEnv, smartReq("start_long"))
	require.NoError(t, err)
	assert.Empty(t, p.Refused)
	assert.Contains(t, strings.Join(p.Warnings, " "), "about 3.0 hours")
	assert.Contains(t, p.Before, "Short offline, completed without error, at 1200 power-on hours")
	assert.False(t, p.NeedsAck, "a read-only test needs no tick")
	assert.Empty(t, ce.commands(), "a plan starts nothing")

	c := newChanges(t)
	st, err := c.apply(context.Background(), ce.sysEnv, smartReq("start_long"), 60)
	require.NoError(t, err)
	assert.Equal(t, []string{"smartctl -t long /dev/sda"}, ce.commands())
	require.NoError(t, smartTestChange{}.verify(context.Background(), ce.sysEnv, smartReq("start_long")))
	_, err = c.confirm(ce.sysEnv, st.ChangeId)
	require.NoError(t, err)

	// the health now says it is running, and a second start is refused
	h, _, ok := readForTest(context.Background(), ce.sysEnv, "/dev/sda")
	require.True(t, ok)
	assert.True(t, h.SelfTestRunning)
	assert.EqualValues(t, 90, h.SelfTestPercentLeft)
	p, _ = smartTestChange{}.plan(context.Background(), ce.sysEnv, smartReq("start_short"))
	assert.Contains(t, p.Refused, "already running")
}

func TestAnAbortStopsTheTestAndIsRefusedWhenNoneRuns(t *testing.T) {
	d := &fakeSmartDisk{supported: true}
	ce := smartNode(t, d)
	p, _ := smartTestChange{}.plan(context.Background(), ce.sysEnv, smartReq("abort"))
	assert.Contains(t, p.Refused, "no self-test is running")
	d.running = true
	_, err := newChanges(t).apply(context.Background(), ce.sysEnv, smartReq("abort"), 60)
	require.NoError(t, err)
	assert.False(t, d.running)
	assert.Equal(t, []string{"smartctl -X /dev/sda"}, ce.commands())
}

func TestSelfTestsAreRefusedWhereTheDiskCannotRunThem(t *testing.T) {
	ce := smartNode(t, &fakeSmartDisk{supported: false})
	p, _ := smartTestChange{}.plan(context.Background(), ce.sysEnv, smartReq("start_short"))
	assert.Contains(t, p.Refused, "does not support self-tests")
	_, err := newChanges(t).apply(context.Background(), ce.sysEnv, smartReq("start_short"), 60)
	assert.Error(t, err)

	other := smartReq("start_short")
	other.SmartDev = "/dev/sdc" // the node does not list it
	ce = smartNode(t, &fakeSmartDisk{supported: true})
	p, _ = smartTestChange{}.plan(context.Background(), ce.sysEnv, other)
	assert.NotEmpty(t, p.Refused)
	assert.Empty(t, ce.commands())

	bare := fakeEnv(t, []string{"lsblk"}, nil)
	p, _ = smartTestChange{}.plan(context.Background(), bare, smartReq("start_short"))
	assert.Contains(t, p.Refused, "not installed")
}

func TestADiskThatTakesNoCommandFailsTheChange(t *testing.T) {
	ce := smartNode(t, &fakeSmartDisk{supported: true, refuse: true})
	_, err := newChanges(t).apply(context.Background(), ce.sysEnv, smartReq("start_short"), 60)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "did not take the command")
}

func TestAFailedSelfTestMakesTheDiskFailing(t *testing.T) {
	d := &fakeSmartDisk{supported: true, failLast: true}
	h, _, ok := readForTest(context.Background(), smartNode(t, d).sysEnv, "/dev/sda")
	require.True(t, ok)
	assert.True(t, h.LastSelfTestFailed)
	assert.Equal(t, "failing", h.Verdict)
	assert.Contains(t, strings.Join(h.Notes, " "), "last self-test found a problem")
}

func TestNVMeSelfTestStateIsRead(t *testing.T) {
	out := []byte(`{"model_name":"N","device":{"protocol":"NVMe"},"smart_status":{"passed":true},
	 "nvme_optional_admin_commands":{"self_test":true},
	 "nvme_self_test_log":{"current_self_test_operation":{"value":2,"string":"Extended self-test in progress"},"current_self_test_completion_percent":30,
	 "table":[null,{"self_test_code":{"string":"Short"},"self_test_result":{"value":0,"string":"Completed without error"},"power_on_hours":99}]}}`)
	h := parseDiskHealth("/dev/nvme0n1", out)
	assert.True(t, h.SelfTestSupported)
	assert.True(t, h.SelfTestRunning)
	assert.EqualValues(t, 70, h.SelfTestPercentLeft)
	assert.Equal(t, "Short, completed without error, at 99 power-on hours", h.LastSelfTest)
	assert.False(t, h.LastSelfTestFailed)
}

func TestAnAbortedTestDoesNotHideAnOlderFailedOne(t *testing.T) {
	ata := []byte(`{"model_name":"D","device":{"protocol":"ATA"},"smart_status":{"passed":true},
	 "ata_smart_data":{"capabilities":{"self_tests_supported":true}},
	 "ata_smart_self_test_log":{"standard":{"table":[
	  {"type":{"string":"Extended offline"},"status":{"string":"Aborted by host"},"lifetime_hours":1400},
	  {"type":{"string":"Short offline"},"status":{"string":"Interrupted (host reset)"},"lifetime_hours":1390},
	  {"type":{"string":"Extended offline"},"status":{"string":"Completed: read failure","passed":false},"lifetime_hours":1300},
	  {"type":{"string":"Short offline"},"status":{"string":"Completed without error","passed":true},"lifetime_hours":1200}]}}}`)
	h := parseDiskHealth("/dev/sda", ata)
	assert.True(t, h.LastSelfTestFailed)
	assert.Contains(t, h.LastSelfTest, "read failure")
	assert.Equal(t, "failing", h.Verdict)

	nvme := []byte(`{"model_name":"N","device":{"protocol":"NVMe"},"smart_status":{"passed":true},
	 "nvme_optional_admin_commands":{"self_test":true},
	 "nvme_self_test_log":{"current_self_test_operation":{"value":0},"table":[
	  {"self_test_code":{"string":"Extended"},"self_test_result":{"value":1,"string":"Aborted: Self-test command"},"power_on_hours":50},
	  {"self_test_code":{"string":"Short"},"self_test_result":{"value":7,"string":"Completed: failed segments"},"power_on_hours":40}]}}`)
	h = parseDiskHealth("/dev/nvme0n1", nvme)
	assert.True(t, h.LastSelfTestFailed)
	assert.Contains(t, h.LastSelfTest, "failed segments")
}

func TestOnlyAbortedTestsLeaveNoLastResult(t *testing.T) {
	ata := []byte(`{"model_name":"D","device":{"protocol":"ATA"},"smart_status":{"passed":true},
	 "ata_smart_data":{"capabilities":{"self_tests_supported":true}},
	 "ata_smart_self_test_log":{"standard":{"table":[{"type":{"string":"Short offline"},"status":{"string":"Aborted by host"},"lifetime_hours":1}]}}}`)
	h := parseDiskHealth("/dev/sda", ata)
	assert.Empty(t, h.LastSelfTest)
	assert.False(t, h.LastSelfTestFailed)
	assert.Equal(t, "ok", h.Verdict)
}

func TestARunningTestDoesNotHideAnOlderFailedOne(t *testing.T) {
	// smartctl marks the line of a running test "passed": true, with the percent left
	ata := []byte(`{"model_name":"D","device":{"protocol":"ATA"},"smart_status":{"passed":true},
	 "ata_smart_data":{"self_test":{"status":{"value":249,"string":"in progress, 90% remaining","remaining_percent":90}},"capabilities":{"self_tests_supported":true}},
	 "ata_smart_self_test_log":{"standard":{"table":[
	  {"type":{"string":"Extended offline"},"status":{"string":"Self-test routine in progress","passed":true,"remaining_percent":90},"lifetime_hours":1400},
	  {"type":{"string":"Short offline"},"status":{"string":"Completed: read failure","passed":false},"lifetime_hours":1300}]}}}`)
	h := parseDiskHealth("/dev/sda", ata)
	assert.True(t, h.SelfTestRunning)
	assert.True(t, h.LastSelfTestFailed)
	assert.Contains(t, h.LastSelfTest, "read failure")
	assert.Equal(t, "failing", h.Verdict)

	// the same by its words alone, when the percent is not given
	words := strings.Replace(string(ata), `,"remaining_percent":90},"lifetime_hours":1400`, `},"lifetime_hours":1400`, 1)
	h = parseDiskHealth("/dev/sda", []byte(words))
	assert.True(t, h.LastSelfTestFailed)
	assert.Contains(t, h.LastSelfTest, "read failure")
}
