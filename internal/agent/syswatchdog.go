package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// The hardware watchdog. systemd keeps it fed while the system runs, and the hardware restarts the node when the
// system stops answering it. That is what makes an unattended node recover from a hang, and also what makes a
// wrong setting dangerous: a timeout that is too short, or an init system that stalls (a slow network root, a
// stuck disk), restarts the node again and again. So the timeout has a lower limit, nodes that boot from the
// network are refused, and the change needs the box ticked. The setting is one drop-in file of our own, read by
// systemd after `daemon-reexec`; it lasts across restarts.

const changeKindWatchdog = "watchdog"

const (
	watchdogDir      = "/etc/systemd/system.conf.d"
	watchdogDropin   = watchdogDir + "/60-pictl-watchdog.conf"
	watchdogSysfs    = "/sys/class/watchdog/watchdog0"
	watchdogMinSecs  = 10 // shorter than this a busy or slow-starting node can be restarted for nothing
	watchdogMaxSecs  = 3600
	watchdogOwnMark  = "# Written by Pi Controller"
	watchdogDevice   = "/dev/watchdog"
	watchdogOtherSvc = "watchdog" // the Debian watchdog daemon; two programs cannot both feed the device
)

var watchdogKeys = regexp.MustCompile(`(?i)^\s*(RuntimeWatchdogSec|WatchdogDevice)\s*=`)

type watchdogChange struct{}

type watchdogWanted struct {
	remove  bool
	seconds int32
}

func cleanWatchdog(c *pb.SystemChange) (watchdogWanted, error) {
	var w watchdogWanted
	switch c.GetWatchdogAction() {
	case "remove":
		w.remove = true
		return w, nil
	case "set":
	default:
		return w, status.Error(codes.InvalidArgument, `the action must be "set" or "remove"`)
	}
	w.seconds = c.GetWatchdogSeconds()
	if w.seconds < watchdogMinSecs || w.seconds > watchdogMaxSecs {
		return w, status.Errorf(codes.InvalidArgument, "the timeout is between %d and %d seconds", watchdogMinSecs, watchdogMaxSecs)
	}
	return w, nil
}

func watchdogFile(w watchdogWanted) []byte {
	return []byte(fmt.Sprintf("%s. Remove the watchdog from the node page to delete this file.\n[Manager]\nRuntimeWatchdogSec=%d\n", watchdogOwnMark, w.seconds))
}

// watchdogOurs reads the timeout back from our drop-in. ok is false when it is not there or not ours.
func watchdogOurs(e sysEnv) (secs int32, ok bool) {
	b, err := os.ReadFile(e.fs.path(watchdogDropin))
	if err != nil || !strings.HasPrefix(string(b), watchdogOwnMark) {
		return 0, false
	}
	for _, l := range strings.Split(string(b), "\n") {
		if k, v, found := strings.Cut(strings.TrimSpace(l), "="); found && k == "RuntimeWatchdogSec" {
			n, _ := strconv.ParseInt(strings.TrimSuffix(v, "s"), 10, 32)
			secs = int32(n)
		}
	}
	return secs, true
}

// watchdogConfFiles lists the files systemd reads its manager settings from, in the order it reads them.
func watchdogConfFiles(e sysEnv) []string {
	files := []string{"/etc/systemd/system.conf"}
	for _, d := range []string{watchdogDir, "/run/systemd/system.conf.d", "/usr/lib/systemd/system.conf.d"} {
		m, _ := filepath.Glob(e.fs.path(d) + "/*.conf")
		for _, f := range m {
			files = append(files, "/"+strings.TrimPrefix(strings.TrimPrefix(f, e.fs.root), "/"))
		}
	}
	sort.Strings(files)
	return files
}

// setsWatchdog says whether a settings file (a small one) has a watchdog line.
func setsWatchdog(e sysEnv, f string) bool {
	b, err := os.ReadFile(e.fs.path(f))
	if err != nil || len(b) > 256<<10 {
		return false
	}
	for _, l := range strings.Split(string(b), "\n") {
		if watchdogKeys.MatchString(l) {
			return true
		}
	}
	return false
}

// watchdogOthers lists the other files that set the watchdog, and those that sort after ours and so win.
func watchdogOthers(e sysEnv) (all, later []string) {
	for _, f := range watchdogConfFiles(e) {
		if f == watchdogDropin || !setsWatchdog(e, f) {
			continue
		}
		all = append(all, f)
		if strings.HasPrefix(f, watchdogDir+"/") && filepath.Base(f) > filepath.Base(watchdogDropin) {
			later = append(later, f)
		}
	}
	return all, later
}

func watchdogSysfsInt(e sysEnv, name string) int32 {
	n, err := strconv.ParseInt(readTrimmed(e.fs.path(watchdogSysfs+"/"+name)), 10, 32)
	if err != nil || n < 0 {
		return 0
	}
	return int32(n)
}

// collectWatchdog reads what the node has and what is set. It only reads files.
func collectWatchdog(e sysEnv) *pb.WatchdogInfo {
	r := &pb.WatchdogInfo{}
	r.Present = pathExists(e.fs.path(watchdogSysfs)) && pathExists(e.fs.path(watchdogDevice))
	r.CanChange = r.Present && e.has("systemctl") && pathExists(e.fs.path("/run/systemd/system"))
	if r.Present {
		r.Identity = clip(readTrimmed(e.fs.path(watchdogSysfs+"/identity")), 80)
		r.TimeoutSeconds, r.MinSeconds, r.MaxSeconds = watchdogSysfsInt(e, "timeout"), watchdogSysfsInt(e, "min_timeout"), watchdogSysfsInt(e, "max_timeout")
		r.Active = readTrimmed(e.fs.path(watchdogSysfs+"/state")) == "active"
		r.Nowayout = readTrimmed(e.fs.path(watchdogSysfs+"/nowayout")) == "1"
	}
	if secs, ok := watchdogOurs(e); ok {
		r.Ours, r.SetSeconds = true, secs
	}
	all, _ := watchdogOthers(e)
	r.OtherFiles = clipAll(all, 255)
	return r
}

// watchdogRefusal says why the watchdog cannot be set or removed, or "".
func watchdogRefusal(ctx context.Context, e sysEnv, w watchdogWanted) string {
	info := collectWatchdog(e)
	cur, ours := watchdogOurs(e)
	_, exists := os.Stat(e.fs.path(watchdogDropin))
	switch {
	case !e.has("systemctl") || !pathExists(e.fs.path("/run/systemd/system")):
		return "this node does not run systemd, which is what feeds the watchdog"
	case w.remove && !ours && exists == nil:
		return watchdogDropin + " was not written from here, so it is not removed from here"
	case w.remove && !ours:
		return "no watchdog was set from here"
	case w.remove && info.Nowayout && info.Active:
		return "this node's watchdog cannot be stopped once it has started (nowayout). Remove " + watchdogDropin + " by hand and restart the node"
	case w.remove:
		return ""
	case !info.Present:
		return "this node has no hardware watchdog device"
	}
	return watchdogSetRefusal(ctx, e, w, info, cur, ours, exists == nil)
}

// rootKnown says whether this node's root filesystem can be found in its mount list.
func rootKnown(e sysEnv) bool {
	entries, err := parseMounts(e.fs)
	if err != nil {
		return false
	}
	for _, m := range entries {
		if m.target == "/" {
			return true
		}
	}
	return false
}

// watchdogHeldElsewhere says whether another program feeds the device, and a reason when that cannot be told.
func watchdogHeldElsewhere(ctx context.Context, e sysEnv) (held bool, unknown string) {
	out, err := e.run(ctx, "systemctl", "is-active", watchdogOtherSvc)
	switch strings.TrimSpace(string(out)) {
	case "active":
		return true, ""
	case "inactive", "failed", "unknown":
		return false, "" // systemctl answers with a non-zero status for a service that is not running
	}
	if err != nil {
		return false, "could not check whether the " + watchdogOtherSvc + " service is running: " + err.Error()
	}
	return false, ""
}

func watchdogSetRefusal(ctx context.Context, e sysEnv, w watchdogWanted, info *pb.WatchdogInfo, cur int32, ours, exists bool) string {
	if netboot, _ := detectNetboot(e.fs); netboot {
		return "this node boots from the network: a slow or lost network root can stall the system long enough to look like a hang, and the node would restart again and again. The watchdog is not offered on a node like this"
	}
	if !rootKnown(e) {
		return "could not tell where this node's root filesystem is, so it is not known whether it boots from the network; the watchdog is not offered until that is clear"
	}
	held, unknown := watchdogHeldElsewhere(ctx, e)
	if held {
		return "the " + watchdogOtherSvc + " service already feeds the watchdog; two programs cannot share it. Stop that service first"
	}
	if unknown != "" {
		return unknown
	}
	if info.MaxSeconds > 0 && w.seconds > info.MaxSeconds {
		return fmt.Sprintf("this hardware accepts at most %d seconds", info.MaxSeconds)
	}
	if info.MinSeconds > 0 && w.seconds < info.MinSeconds {
		return fmt.Sprintf("this hardware needs at least %d seconds", info.MinSeconds)
	}
	if exists && !ours {
		return watchdogDropin + " exists and was not written from here, so it is not replaced from here"
	}
	if ours && cur == w.seconds {
		return "that timeout is already set"
	}
	if _, later := watchdogOthers(e); len(later) > 0 {
		return "a later file, " + strings.Join(later, ", ") + ", also sets the watchdog and would override this one. Change that file by hand"
	}
	return ""
}

func watchdogWarnings(info *pb.WatchdogInfo, w watchdogWanted) []string {
	if w.remove {
		return []string{"The node stops feeding the watchdog and no longer restarts itself when the system hangs."}
	}
	out := []string{
		fmt.Sprintf("From now on the node restarts by itself when the system does not answer the watchdog for %d seconds. A node that hangs recovers without anyone there.", w.seconds),
		fmt.Sprintf("A wrong setting can restart the node again and again: the system must be able to answer within %d seconds even when it is busy or a disk is slow. That is why the shortest timeout offered is %d seconds.", w.seconds, watchdogMinSecs),
		"It is kept across restarts. If the node does not confirm in time, the old setting is put back by itself.",
	}
	if info.Nowayout {
		out = append(out, "This watchdog cannot be stopped once it has started, so it cannot be removed from here afterwards: only by editing the file and restarting the node.")
		if !info.Active {
			out = append(out, "If the node does not confirm this change in time, putting the old setting back cannot stop a watchdog that has already started: the node restarts once after the timeout with nothing feeding it, and then comes back without the setting.")
		}
	}
	return out
}

func watchdogText(info *pb.WatchdogInfo, ours bool, secs int32) string {
	switch {
	case !info.Present:
		return "no hardware watchdog"
	case ours:
		return fmt.Sprintf("set from here: restart after %d seconds without an answer", secs)
	case info.Active:
		return fmt.Sprintf("running, set elsewhere (%d seconds)", info.TimeoutSeconds)
	}
	return "not running"
}

func (watchdogChange) plan(ctx context.Context, e sysEnv, c *pb.SystemChange) (*pb.SystemChangePlan, error) {
	w, err := cleanWatchdog(c)
	if err != nil {
		return nil, err
	}
	info := collectWatchdog(e)
	p := &pb.SystemChangePlan{Before: "watchdog: " + watchdogText(info, info.Ours, info.SetSeconds), Refused: watchdogRefusal(ctx, e, w)}
	p.Warnings = watchdogWarnings(info, w)
	if w.remove {
		p.Summary, p.After = "Remove the watchdog set from here", "watchdog: not set from here"
		p.Steps = []string{"remove " + watchdogDropin, "tell systemd to read its settings again (daemon-reexec)"}
		return p, nil
	}
	p.Summary = fmt.Sprintf("Restart the node by itself when it hangs for %d seconds", w.seconds)
	p.After = fmt.Sprintf("watchdog: restart after %d seconds without an answer", w.seconds)
	p.Steps = []string{"write the timeout to " + watchdogDropin, "tell systemd to read its settings again (daemon-reexec)", "read the watchdog's state back"}
	p.NeedsAck = p.Refused == ""
	if p.NeedsAck && !c.GetAckRisk() {
		p.Warnings = append(p.Warnings, "Read the warning above and tick the box to go on.")
	}
	return p, nil
}

func (watchdogChange) apply(ctx context.Context, e sysEnv, c *pb.SystemChange, s *stepper) error {
	w, err := cleanWatchdog(c)
	if err != nil {
		return err
	}
	pl, err := watchdogChange{}.plan(ctx, e, c)
	if err != nil {
		return err
	}
	if pl.Refused != "" {
		return fmt.Errorf("%s", pl.Refused)
	}
	if !w.remove && !c.GetAckRisk() {
		return status.Error(codes.FailedPrecondition, "this change can restart the node over and over; confirm that you have read the warning")
	}
	reexec := []string{"systemctl", "daemon-reexec"}
	s.record(reexec) // rolling back puts the file back first and then reads it, so the old setting is in force again
	if w.remove {
		s.snapshot(watchdogDropin)
		if err := os.Remove(e.fs.path(watchdogDropin)); err != nil {
			return err
		}
		return s.run(ctx, nil, reexec...)
	}
	if err := os.MkdirAll(e.fs.path(watchdogDir), 0o755); err != nil {
		return err
	}
	if err := s.writeFile(watchdogDropin, watchdogFile(w), 0o644); err != nil {
		return err
	}
	return s.run(ctx, nil, reexec...)
}

func (watchdogChange) verify(_ context.Context, e sysEnv, c *pb.SystemChange) error {
	w, err := cleanWatchdog(c)
	if err != nil {
		return err
	}
	got, ours := watchdogOurs(e)
	info := collectWatchdog(e)
	if w.remove {
		if _, err := os.Stat(e.fs.path(watchdogDropin)); err == nil {
			return fmt.Errorf("%s is still there", watchdogDropin)
		}
		return nil
	}
	if !ours || got != w.seconds {
		return fmt.Errorf("%s does not hold the new timeout", watchdogDropin)
	}
	// The hardware must be counting, with the timeout asked for (a driver may round it by a second or two).
	if !info.Active {
		return fmt.Errorf("the watchdog is not running after systemd read its settings")
	}
	if d := info.TimeoutSeconds - w.seconds; d < -2 || d > 2 {
		return fmt.Errorf("the watchdog runs a timeout of %d seconds, not %d", info.TimeoutSeconds, w.seconds)
	}
	return nil
}
