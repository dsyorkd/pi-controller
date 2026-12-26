package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// A disk's own read test (SMART self-test). The disk runs it by itself and keeps serving the node, only more slowly,
// and it writes nothing. A test that was started stays running if nobody hears from the node afterwards: that does
// no harm, so there is no undo for starting one, and a test that was stopped cannot be taken back.

const changeKindSmart = "smart"

var reSmartDev = regexp.MustCompile(`^/dev/(sd[a-z]{1,3}|nvme[0-9]{1,3}n[0-9]{1,3})$`)
var reTestBegun = regexp.MustCompile(`(?i)(testing|self-test) has begun`)
var reTestAborted = regexp.MustCompile(`(?i)abort`)

// smartTestEntry is one line of the disk's own test log.
type smartTestEntry struct {
	Type struct {
		String string `json:"string"`
	} `json:"type"`
	Status struct {
		String    string `json:"string"`
		Passed    *bool  `json:"passed"`
		Remaining *int32 `json:"remaining_percent"`
	} `json:"status"`
	Hours int64 `json:"lifetime_hours"`
}

// running says whether this log line is the test that is running now. smartctl gives such a line a "passed" of true,
// so it has to be recognised by its own words and its percent left.
func (t smartTestEntry) running() bool {
	return t.Status.Remaining != nil || strings.Contains(strings.ToLower(t.Status.String), "in progress")
}

type nvmeTestEntry struct {
	Code struct {
		String string `json:"string"`
	} `json:"self_test_code"`
	Result struct {
		Value  int    `json:"value"`
		String string `json:"string"`
	} `json:"self_test_result"`
	Hours int64 `json:"power_on_hours"`
}

// smartSelfTestJSON is the part of `smartctl -j -a` that tells about the disk's own tests.
type smartSelfTestJSON struct {
	ATAData struct {
		SelfTest struct {
			Status struct {
				String    string `json:"string"`
				Remaining *int32 `json:"remaining_percent"`
			} `json:"status"`
			Minutes struct {
				Short    int `json:"short"`
				Extended int `json:"extended"`
			} `json:"polling_minutes"`
		} `json:"self_test"`
		Capabilities struct {
			Supported bool `json:"self_tests_supported"`
		} `json:"capabilities"`
	} `json:"ata_smart_data"`
	ATALog struct {
		Standard struct {
			Table []smartTestEntry `json:"table"`
		} `json:"standard"`
	} `json:"ata_smart_self_test_log"`
	NVMeAdmin *struct {
		SelfTest bool `json:"self_test"`
	} `json:"nvme_optional_admin_commands"`
	NVMeLog *struct {
		Current struct {
			Value int `json:"value"`
		} `json:"current_self_test_operation"`
		Done  *int32          `json:"current_self_test_completion_percent"`
		Table []nvmeTestEntry `json:"table"`
	} `json:"nvme_self_test_log"`
}

// fillSelfTest copies what the disk says about its own tests onto the health reading.
func fillSelfTest(h *pb.DiskHealth, j *smartSelfTestJSON) {
	h.SelfTestPercentLeft = -1
	if j.NVMeAdmin != nil || j.NVMeLog != nil {
		fillNVMeSelfTest(h, j)
		return
	}
	d := j.ATAData
	h.SelfTestSupported = d.Capabilities.Supported
	if d.SelfTest.Status.Remaining != nil {
		h.SelfTestRunning, h.SelfTestPercentLeft = true, *d.SelfTest.Status.Remaining
	}
	for _, t := range j.ATALog.Standard.Table {
		// Only a test that ran to its end says anything about the disk: the newest of those is the last one. A running
		// test has no result yet, and an aborted or interrupted one (no verdict from the disk) must not hide an older failure.
		if t.Status.Passed == nil || t.running() {
			continue
		}
		h.LastSelfTest = fmt.Sprintf("%s, %s, at %d power-on hours", t.Type.String, strings.ToLower(t.Status.String), t.Hours)
		h.LastSelfTestFailed = !*t.Status.Passed
		break
	}
}

func fillNVMeSelfTest(h *pb.DiskHealth, j *smartSelfTestJSON) {
	h.SelfTestSupported = j.NVMeAdmin != nil && j.NVMeAdmin.SelfTest
	l := j.NVMeLog
	if l == nil {
		return
	}
	if l.Current.Value != 0 {
		h.SelfTestRunning = true
		if l.Done != nil {
			h.SelfTestPercentLeft = 100 - *l.Done
		}
	}
	for _, t := range l.Table {
		if t.Code.String == "" {
			continue // an unused slot comes back empty
		}
		if nvmeTestAborted(t.Result.Value) {
			continue // an aborted test must not hide an older one that failed
		}
		h.LastSelfTest = fmt.Sprintf("%s, %s, at %d power-on hours", t.Code.String, strings.ToLower(t.Result.String), t.Hours)
		h.LastSelfTestFailed = t.Result.Value >= 5 && t.Result.Value <= 7 // 5 fatal, 6 and 7 failed segments; 0 completed
		return
	}
}

// nvmeTestAborted says whether an NVMe self-test result means the test was stopped (1 by a command, 2 by a reset, 3 namespace
// removed, 4 format, 8 unknown reason, 9 sanitize) rather than finished.
func nvmeTestAborted(result int) bool {
	switch result {
	case 1, 2, 3, 4, 8, 9:
		return true
	}
	return false
}

type smartTestChange struct{}

type smartWanted struct{ action, dev string }

func cleanSmart(c *pb.SystemChange) (smartWanted, error) {
	w := smartWanted{c.GetSmartAction(), strings.TrimSpace(c.GetSmartDev())}
	switch w.action {
	case "start_short", "start_long", "abort":
	default:
		return w, status.Error(codes.InvalidArgument, `the action must be "start_short", "start_long" or "abort"`)
	}
	if !reSmartDev.MatchString(w.dev) {
		return w, status.Error(codes.InvalidArgument, "give a whole disk such as /dev/sda or /dev/nvme0n1")
	}
	return w, nil
}

// readForTest reads one disk's own test state, waking it if it sleeps. ok is false when it could not be read.
func readForTest(ctx context.Context, e sysEnv, dev string) (h *pb.DiskHealth, minutes [2]int, ok bool) {
	cctx, cancel := context.WithTimeout(ctx, diskReadTimeout)
	defer cancel()
	out, _ := e.run(cctx, smartctl, "-j", "-a", dev) // the exit status is a bit mask; the output is what counts
	h = parseDiskHealth(dev, out)
	var j smartJSON
	if len(out) == 0 || json.Unmarshal(out, &j) != nil {
		return h, minutes, false
	}
	return h, [2]int{j.ATAData.SelfTest.Minutes.Short, j.ATAData.SelfTest.Minutes.Extended}, true
}

// smartRefusal says why the test cannot be started or stopped, or "".
func smartRefusal(e sysEnv, w smartWanted, h *pb.DiskHealth, read, listed bool) string {
	switch {
	case !e.has(smartctl):
		return "smartctl (the smartmontools package) is not installed; install it from the Updates tab"
	case !listed:
		return w.dev + " is not a disk this node lists"
	case !read:
		return "the disk's own test state could not be read, so it is not known whether it can run a test"
	case h.Verdict == "unknown" && !h.SelfTestSupported:
		return "this disk does not report SMART data (USB bridges and RAID controllers often hide it), so it cannot be tested from here"
	case !h.SelfTestSupported:
		return "this disk does not support self-tests"
	case w.action == "abort" && !h.SelfTestRunning:
		return "no self-test is running on this disk"
	case w.action != "abort" && h.SelfTestRunning:
		return "a self-test is already running on this disk; stop it first if another is wanted"
	}
	return ""
}

func isListedDisk(ctx context.Context, e sysEnv, dev string) bool {
	devs, err := collectBlockDevices(ctx, e)
	if err != nil {
		return false
	}
	for _, d := range devs {
		if d.Type == "disk" && d.Path == dev {
			return true
		}
	}
	return false
}

func smartStateText(h *pb.DiskHealth) string {
	switch {
	case h.SelfTestRunning && h.SelfTestPercentLeft >= 0:
		return fmt.Sprintf("a self-test is running, %d%% left", h.SelfTestPercentLeft)
	case h.SelfTestRunning:
		return "a self-test is running"
	case h.LastSelfTest != "":
		return "no test running; the last one: " + h.LastSelfTest
	}
	return "no test running; none on record"
}

// smartDuration says how long a test takes, from the disk's own estimate when it gives one.
func smartDuration(action string, minutes [2]int) string {
	m := minutes[0]
	if action == "start_long" {
		m = minutes[1]
	}
	switch {
	case m <= 0 && action == "start_long":
		return "a long test reads the whole disk and can take hours"
	case m <= 0:
		return "a short test takes a few minutes"
	case m >= 120:
		return fmt.Sprintf("the disk says about %.1f hours", float64(m)/60)
	}
	return fmt.Sprintf("the disk says about %d minutes", m)
}

func (smartTestChange) plan(ctx context.Context, e sysEnv, c *pb.SystemChange) (*pb.SystemChangePlan, error) {
	w, err := cleanSmart(c)
	if err != nil {
		return nil, err
	}
	p := &pb.SystemChangePlan{}
	var h *pb.DiskHealth
	var minutes [2]int
	read := false
	listed := e.has(smartctl) && isListedDisk(ctx, e, w.dev) // a path the node does not list is never given to smartctl
	if listed {
		h, minutes, read = readForTest(ctx, e, w.dev)
	}
	p.Refused = smartRefusal(e, w, h, read, listed)
	if read {
		p.Before = w.dev + ": " + smartStateText(h)
	}
	if w.action == "abort" {
		p.Summary, p.After = "Stop the self-test on "+w.dev, w.dev+": no test running"
		p.Steps = []string{"tell " + w.dev + " to stop its test"}
		p.Warnings = []string{"A test that is stopped cannot be continued; a new one starts from the beginning."}
		return p, nil
	}
	kind := map[string]string{"start_short": "short", "start_long": "long"}[w.action]
	p.Summary, p.After = fmt.Sprintf("Start a %s self-test on %s", kind, w.dev), w.dev+": a "+kind+" self-test running"
	p.Steps = []string{"tell " + w.dev + " to start a " + kind + " test", "read its state back"}
	p.Warnings = []string{
		"The test only reads: it writes nothing and the node keeps working, but the disk answers more slowly while it runs (" + smartDuration(w.action, minutes) + ").",
		"The result shows in the disk's health once the test has finished. Refresh the health to see how far it has got.",
	}
	return p, nil
}

func (smartTestChange) apply(ctx context.Context, e sysEnv, c *pb.SystemChange, s *stepper) error {
	w, err := cleanSmart(c)
	if err != nil {
		return err
	}
	pl, err := smartTestChange{}.plan(ctx, e, c)
	if err != nil {
		return err
	}
	if pl.Refused != "" {
		return fmt.Errorf("%s", pl.Refused)
	}
	arg := map[string]string{"start_short": "short", "start_long": "long", "abort": "-X"}[w.action]
	argv := []string{"-t", arg, w.dev}
	if w.action == "abort" {
		argv = []string{"-X", w.dev}
	}
	out, runErr := e.run(ctx, smartctl, argv...)
	agentDiskCache.forget() // the next health read must show the new state
	text := string(out)
	ok := reTestBegun.MatchString(text)
	if w.action == "abort" {
		ok = reTestAborted.MatchString(text)
	}
	if !ok {
		why := firstLine(text, nil)
		if runErr != nil {
			why = runErr.Error() + " " + why
		}
		return fmt.Errorf("the disk did not take the command: %s", strings.TrimSpace(why))
	}
	return nil
}

func (smartTestChange) verify(ctx context.Context, e sysEnv, c *pb.SystemChange) error {
	w, err := cleanSmart(c)
	if err != nil {
		return err
	}
	h, _, ok := readForTest(ctx, e, w.dev)
	if !ok {
		return fmt.Errorf("%s could not be read after the command", w.dev)
	}
	// A short test can be over by the time it is read back, so only a stop is checked for what it should have done.
	if w.action == "abort" && h.SelfTestRunning {
		return fmt.Errorf("%s still reports a self-test running", w.dev)
	}
	return nil
}
