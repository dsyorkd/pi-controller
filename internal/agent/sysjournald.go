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

// The system journal's size and age limits. They are written to one drop-in file of our own, so nothing the
// distribution or the owner wrote is edited, and removing the limits removes that file. systemd-journald is
// restarted to read it. Entries the new limits cut off are deleted by journald and cannot be brought back, which
// the plan says and which needs the box ticked; putting the old limit file back does not restore them.

const (
	journaldDir     = "/etc/systemd/journald.conf.d"
	journaldDropin  = journaldDir + "/60-pictl.conf"
	journaldService = "systemd-journald"
	journalMinMB    = 16
	journalMaxMB    = 1 << 20
	journalMaxDays  = 3650
)

var journaldKeys = regexp.MustCompile(`(?i)^\s*(SystemMaxUse|RuntimeMaxUse|MaxRetentionSec)\s*=`)
var reDiskUsage = regexp.MustCompile(`take up ([0-9.]+)([KMGT]?)\b`)

type journaldChange struct{}

type journaldWanted struct {
	clear   bool
	maxMB   int32
	maxDays int32
}

func cleanJournald(c *pb.SystemChange) (journaldWanted, error) {
	var w journaldWanted
	switch c.GetJournaldAction() {
	case "clear_limits":
		w.clear = true
		return w, nil
	case "set_limits":
	default:
		return w, status.Error(codes.InvalidArgument, `the action must be "set_limits" or "clear_limits"`)
	}
	w.maxMB, w.maxDays = c.GetJournaldMaxUseMb(), c.GetJournaldMaxAgeDays()
	if w.maxMB == 0 && w.maxDays == 0 {
		return w, status.Error(codes.InvalidArgument, "give a size limit, an age limit or both")
	}
	if w.maxMB != 0 && (w.maxMB < journalMinMB || w.maxMB > journalMaxMB) {
		return w, status.Errorf(codes.InvalidArgument, "the size limit is between %d and %d megabytes", journalMinMB, journalMaxMB)
	}
	if w.maxDays < 0 || w.maxDays > journalMaxDays {
		return w, status.Errorf(codes.InvalidArgument, "the age limit is between 1 and %d days", journalMaxDays)
	}
	if w.maxMB < 0 {
		return w, status.Error(codes.InvalidArgument, "the size limit cannot be negative")
	}
	return w, nil
}

// journaldFile is the text of our drop-in.
func journaldFile(w journaldWanted) []byte {
	var b strings.Builder
	b.WriteString("# Written by Pi Controller. Remove the limits from the node page to delete this file.\n[Journal]\n")
	if w.maxMB > 0 {
		fmt.Fprintf(&b, "SystemMaxUse=%dM\nRuntimeMaxUse=%dM\n", w.maxMB, w.maxMB)
	}
	if w.maxDays > 0 {
		fmt.Fprintf(&b, "MaxRetentionSec=%dday\n", w.maxDays)
	}
	return []byte(b.String())
}

// journaldOurs reads the limits back from our drop-in. ok is false when it is not there or not ours.
func journaldOurs(e sysEnv) (w journaldWanted, ok bool) {
	b, err := os.ReadFile(e.fs.path(journaldDropin))
	if err != nil || !strings.HasPrefix(string(b), "# Written by Pi Controller") {
		return w, false
	}
	for _, l := range strings.Split(string(b), "\n") {
		k, v, found := strings.Cut(strings.TrimSpace(l), "=")
		if !found {
			continue
		}
		switch k {
		case "SystemMaxUse":
			n, _ := strconv.ParseInt(strings.TrimSuffix(v, "M"), 10, 32)
			w.maxMB = int32(n)
		case "MaxRetentionSec":
			n, _ := strconv.ParseInt(strings.TrimSuffix(v, "day"), 10, 32)
			w.maxDays = int32(n)
		}
	}
	return w, true
}

// journaldOthers lists the other files that set a size or age limit, and which of them sort after ours and so win.
func journaldOthers(e sysEnv) (all, later []string) {
	files := []string{"/etc/systemd/journald.conf"}
	for _, d := range []string{journaldDir, "/run/systemd/journald.conf.d", "/usr/lib/systemd/journald.conf.d"} {
		m, _ := filepath.Glob(e.fs.path(d) + "/*.conf")
		for _, f := range m {
			files = append(files, "/"+strings.TrimPrefix(strings.TrimPrefix(f, e.fs.root), "/"))
		}
	}
	sort.Strings(files)
	for _, f := range files {
		if f == journaldDropin {
			continue
		}
		b, err := os.ReadFile(e.fs.path(f))
		if err != nil || len(b) > 256<<10 {
			continue
		}
		for _, l := range strings.Split(string(b), "\n") {
			if journaldKeys.MatchString(l) {
				all = append(all, f)
				if strings.HasPrefix(f, journaldDir+"/") && filepath.Base(f) > filepath.Base(journaldDropin) {
					later = append(later, f)
				}
				break
			}
		}
	}
	return all, later
}

// journalDiskBytes is what journalctl says the journal files take, 0 when it cannot be told.
func journalDiskBytes(ctx context.Context, e sysEnv) int64 {
	if !e.has("journalctl") {
		return 0
	}
	out, err := e.run(ctx, "journalctl", "--disk-usage")
	if err != nil {
		return 0
	}
	m := reDiskUsage.FindStringSubmatch(string(out))
	if m == nil {
		return 0
	}
	f, err := strconv.ParseFloat(m[1], 64)
	if err != nil || f < 0 {
		return 0
	}
	mult := map[string]float64{"": 1, "K": 1 << 10, "M": 1 << 20, "G": 1 << 30, "T": 1 << 40}[m[2]]
	return int64(f * mult)
}

func journaldPersistent(e sysEnv) bool {
	fi, err := os.Stat(e.fs.path("/var/log/journal"))
	return err == nil && fi.IsDir()
}

func collectJournalInfo(ctx context.Context, e sysEnv) *pb.JournalInfo {
	r := &pb.JournalInfo{CanChange: e.has("systemctl") && e.has("journalctl")}
	r.DiskBytes = journalDiskBytes(ctx, e)
	r.Known = r.DiskBytes > 0
	r.Persistent = journaldPersistent(e)
	if w, ok := journaldOurs(e); ok {
		r.Ours, r.MaxUseMb, r.MaxAgeDays = true, w.maxMB, w.maxDays
	}
	all, _ := journaldOthers(e)
	r.OtherFiles = clipAll(all, 255)
	return r
}

// journaldRefusal says why the limits cannot be changed, or "".
func journaldRefusal(e sysEnv, w journaldWanted) string {
	if !e.has("systemctl") || !e.has("journalctl") {
		return "this node has no systemd journal to limit"
	}
	if _, err := os.Stat(e.fs.path("/etc/systemd")); err != nil {
		return "/etc/systemd is not here, so the journal's settings cannot be written"
	}
	cur, ours := journaldOurs(e)
	_, exists := os.Stat(e.fs.path(journaldDropin))
	if w.clear {
		switch {
		case ours:
			return ""
		case exists == nil:
			return journaldDropin + " was not written from here, so it is not removed from here"
		}
		return "no journal limits were set from here"
	}
	if exists == nil && !ours {
		return journaldDropin + " exists and was not written from here, so it is not replaced from here"
	}
	if ours && cur == w {
		return "those limits are already set"
	}
	if _, later := journaldOthers(e); len(later) > 0 {
		return "a later file, " + strings.Join(later, ", ") + ", also sets the journal's limits and would override this one. Change that file by hand"
	}
	return ""
}

func journalLimitsText(w journaldWanted, set bool) string {
	if !set || (w.maxMB == 0 && w.maxDays == 0) {
		return "none set from here"
	}
	var parts []string
	if w.maxMB > 0 {
		parts = append(parts, fmt.Sprintf("at most %d MB", w.maxMB))
	}
	if w.maxDays > 0 {
		parts = append(parts, fmt.Sprintf("at most %d days old", w.maxDays))
	}
	return strings.Join(parts, ", ")
}

// journaldWarnings is what a set of limits does to the entries already there.
func journaldWarnings(e sysEnv, w journaldWanted, used int64) []string {
	out := []string{"Restarting the journal service is quick and the node keeps running, but logging stops for a moment. Entries over the limit are deleted when it starts, oldest first, and putting the old limit back does not bring them back."}
	if !journaldPersistent(e) {
		out = append(out, "This node keeps its journal in memory (there is no /var/log/journal), so it is lost at every restart anyway and the limit only caps the memory it uses.")
	}
	if w.maxMB > 0 && used > int64(w.maxMB)<<20 {
		out = append(out, fmt.Sprintf("The journal takes %d MB now, more than the %d MB limit, so about %d MB of the oldest entries are deleted at once.", used>>20, w.maxMB, (used>>20)-int64(w.maxMB)))
	}
	if w.maxDays > 0 {
		out = append(out, fmt.Sprintf("Entries older than %d days are deleted.", w.maxDays))
	}
	if all, _ := journaldOthers(e); len(all) > 0 {
		out = append(out, "These files also set journal limits, and for the keys set here they are overridden: "+strings.Join(all, ", ")+".")
	}
	return out
}

func (journaldChange) plan(ctx context.Context, e sysEnv, c *pb.SystemChange) (*pb.SystemChangePlan, error) {
	w, err := cleanJournald(c)
	if err != nil {
		return nil, err
	}
	used := journalDiskBytes(ctx, e)
	cur, ours := journaldOurs(e)
	p := &pb.SystemChangePlan{Before: "journal limits: " + journalLimitsText(cur, ours), Refused: journaldRefusal(e, w)}
	if used > 0 {
		p.Before += fmt.Sprintf("; the journal takes %d MB", used>>20)
	}
	if w.clear {
		p.Summary, p.After = "Remove the journal limits set from here", "journal limits: none set from here"
		p.Steps = []string{"remove " + journaldDropin, "restart " + journaldService}
		p.Warnings = []string{"Removing the limits lets the journal grow to the distribution's own limit. It does not bring back anything that was deleted."}
		return p, nil
	}
	p.Summary, p.After = "Limit the journal to "+journalLimitsText(w, true), "journal limits: "+journalLimitsText(w, true)
	p.Steps = []string{"write the limits to " + journaldDropin, "restart " + journaldService + " so that it reads them"}
	p.Warnings = journaldWarnings(e, w, used)
	p.NeedsAck = p.Refused == ""
	if p.NeedsAck && !c.GetAckRisk() {
		p.Warnings = append(p.Warnings, "Read the warning above and tick the box to go on.")
	}
	return p, nil
}

func (journaldChange) apply(ctx context.Context, e sysEnv, c *pb.SystemChange, s *stepper) error {
	w, err := cleanJournald(c)
	if err != nil {
		return err
	}
	pl, err := journaldChange{}.plan(ctx, e, c)
	if err != nil {
		return err
	}
	if pl.Refused != "" {
		return fmt.Errorf("%s", pl.Refused)
	}
	if !w.clear && !c.GetAckRisk() {
		return status.Error(codes.FailedPrecondition, "this change deletes log entries; confirm that you have read the warning")
	}
	restart := []string{"systemctl", "restart", journaldService}
	s.record(restart) // rolling back puts the file back first and then restarts, so the old limits are read
	if w.clear {
		s.snapshot(journaldDropin)
		if err := os.Remove(e.fs.path(journaldDropin)); err != nil {
			return err
		}
		return s.run(ctx, nil, restart...)
	}
	if err := os.MkdirAll(e.fs.path(journaldDir), 0o755); err != nil {
		return err
	}
	if err := s.writeFile(journaldDropin, journaldFile(w), 0o644); err != nil {
		return err
	}
	return s.run(ctx, nil, restart...)
}

func (journaldChange) verify(ctx context.Context, e sysEnv, c *pb.SystemChange) error {
	w, err := cleanJournald(c)
	if err != nil {
		return err
	}
	got, ours := journaldOurs(e)
	if w.clear {
		if _, err := os.Stat(e.fs.path(journaldDropin)); err == nil {
			return fmt.Errorf("%s is still there", journaldDropin)
		}
	} else if !ours || got != w {
		return fmt.Errorf("%s does not hold the new limits", journaldDropin)
	}
	out, err := e.run(ctx, "systemctl", "is-active", journaldService)
	if err != nil || strings.TrimSpace(string(out)) != "active" {
		return fmt.Errorf("%s is not running", journaldService)
	}
	return nil
}
