package agent

import (
	"context"
	"io"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// Scheduled jobs: what systemd timers and cron will run, read from the node's own files and from systemd. Nothing
// here changes anything. A command line can hold a password a person typed into it, so the view is for
// administrators and clips every command.

const (
	maxJobTimers  = 300
	maxJobCron    = 400
	maxCronFile   = 256 << 10
	maxCronLine   = 200
	maxPeriodic   = 60
	cronSpoolOne  = "/var/spool/cron/crontabs"
	cronSpoolTwo  = "/var/spool/cron"
	timerShowProp = "Id,Description,Unit,UnitFileState,ActiveState,NextElapseUSecRealtime,LastTriggerUSec"
)

var cronEnvLine = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*\s*=`)
var timerUnit = regexp.MustCompile(`^[A-Za-z0-9:_.\\@-]+\.timer$`)

func collectJobs(ctx context.Context, e sysEnv) *pb.GetJobsResponse {
	r := &pb.GetJobsResponse{}
	jobTimers(ctx, e, r)
	jobCron(e, r)
	r.Journal = collectJournalInfo(ctx, e)
	return r
}

func jobTimers(ctx context.Context, e sysEnv, r *pb.GetJobsResponse) {
	if !e.has("systemctl") {
		r.Warnings = append(r.Warnings, "systemd is not on this node, so it has no timers")
		return
	}
	out, err := e.run(ctx, "systemctl", "list-units", "--type=timer", "--all", "--no-legend", "--plain", "--no-pager")
	if err != nil && len(out) == 0 {
		r.Warnings = append(r.Warnings, "systemd's timers could not be listed")
		return
	}
	var units []string
	for _, l := range lines(out) {
		if f := strings.Fields(l); len(f) > 0 && timerUnit.MatchString(f[0]) {
			units = append(units, f[0])
		}
	}
	// A timer whose unit file is installed but never loaded is not in that list, so the unit files are listed too.
	if fo, err := e.run(ctx, "systemctl", "list-unit-files", "--type=timer", "--no-legend", "--plain", "--no-pager"); err == nil {
		for _, l := range lines(fo) {
			if f := strings.Fields(l); len(f) > 0 && timerUnit.MatchString(f[0]) && !containsStr(units, f[0]) {
				units = append(units, f[0])
			}
		}
	}
	sort.Strings(units)
	if len(units) > maxJobTimers {
		units, r.Truncated = units[:maxJobTimers], true
	}
	r.TimersKnown = true
	if len(units) == 0 {
		return
	}
	args := append([]string{"show", "--timestamp=utc", "--property=" + timerShowProp}, units...)
	so, err := e.run(ctx, "systemctl", args...)
	if err != nil && len(so) == 0 {
		// An older systemd does not know --timestamp: the timers are listed without times.
		args = append([]string{"show", "--property=" + timerShowProp}, units...)
		if so, err = e.run(ctx, "systemctl", args...); err != nil && len(so) == 0 {
			r.TimersKnown = false
			r.Warnings = append(r.Warnings, "systemd's timers could not be read")
			return
		}
		r.Warnings = append(r.Warnings, "this systemd is too old to give run times, so they are not shown")
	}
	for _, blk := range strings.Split(strings.ReplaceAll(string(so), "\r", ""), "\n\n") {
		kv := map[string]string{}
		for _, l := range strings.Split(blk, "\n") {
			if k, v, ok := strings.Cut(l, "="); ok {
				kv[k] = v
			}
		}
		if kv["Id"] == "" {
			continue
		}
		r.Timers = append(r.Timers, &pb.JobTimer{Unit: clip(kv["Id"], 80), Activates: clip(kv["Unit"], 80), Description: clip(kv["Description"], 120),
			Enabled: clip(kv["UnitFileState"], 20), Active: clip(kv["ActiveState"], 20), NextUnix: unixTime(kv["NextElapseUSecRealtime"]), LastUnix: unixTime(kv["LastTriggerUSec"])})
	}
	sort.SliceStable(r.Timers, func(i, j int) bool {
		a, b := r.Timers[i], r.Timers[j]
		if (a.NextUnix == 0) != (b.NextUnix == 0) {
			return a.NextUnix != 0
		}
		if a.NextUnix != b.NextUnix {
			return a.NextUnix < b.NextUnix
		}
		return a.Unit < b.Unit
	})
}

// unixTime reads systemd's date in UTC ("Fri 2026-12-25 00:00:00 UTC", what --timestamp=utc prints) and nothing else:
// an empty value means the timer has no such time, and anything odd is shown as no time.
func unixTime(s string) int64 {
	tm, err := time.Parse("Mon 2006-01-02 15:04:05 MST", strings.TrimSpace(s))
	if err != nil || tm.Location().String() != "UTC" || tm.Unix() <= 0 || tm.Year() > 2200 {
		return 0
	}
	return tm.Unix()
}

// readCronFile reads a regular file (never through a link) up to a size limit.
func readCronFile(path string) ([]byte, bool) {
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return nil, false
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxCronFile))
	return b, err == nil
}

func jobCron(e sysEnv, r *pb.GetJobsResponse) {
	add := func(j *pb.JobCron) bool {
		if len(r.Cron) >= maxJobCron {
			r.Truncated = true
			return false
		}
		r.Cron = append(r.Cron, j)
		return true
	}
	files := []string{"/etc/crontab"}
	if ents, err := os.ReadDir(e.fs.path("/etc/cron.d")); err == nil {
		r.CronKnown = true
		for _, d := range ents {
			n := d.Name()
			if strings.HasPrefix(n, ".") || strings.HasSuffix(n, "~") || strings.Contains(n, ".dpkg-") || strings.HasSuffix(n, ".orig") || strings.HasSuffix(n, ".rpmsave") {
				continue
			}
			files = append(files, "/etc/cron.d/"+n)
		}
	}
	for _, f := range files {
		b, ok := readCronFile(e.fs.path(f))
		if !ok {
			continue
		}
		r.CronKnown = true
		if !cronLines(b, f, true, false, add) {
			return
		}
	}
	spool := cronSpoolOne
	if _, err := os.Stat(e.fs.path(spool)); err != nil {
		spool = cronSpoolTwo
	}
	if ents, err := os.ReadDir(e.fs.path(spool)); err == nil {
		r.CronKnown = true
		for _, d := range ents {
			if d.IsDir() || strings.HasPrefix(d.Name(), ".") {
				continue
			}
			b, ok := readCronFile(e.fs.path(spool + "/" + d.Name()))
			if !ok {
				continue
			}
			if !cronLines(b, spool+"/"+d.Name(), false, true, func(j *pb.JobCron) bool { j.User = clip(d.Name(), 40); return add(j) }) {
				return
			}
		}
	}
	for _, p := range []string{"hourly", "daily", "weekly", "monthly"} {
		ents, err := os.ReadDir(e.fs.path("/etc/cron." + p))
		if err != nil {
			continue
		}
		r.CronKnown = true
		pj := &pb.JobPeriodic{Folder: p}
		for _, d := range ents {
			if strings.HasPrefix(d.Name(), ".") {
				continue
			}
			if len(pj.Scripts) >= maxPeriodic {
				r.Truncated = true
				break
			}
			pj.Scripts = append(pj.Scripts, clip(d.Name(), 80))
		}
		r.Periodic = append(r.Periodic, pj)
	}
	if !r.CronKnown {
		r.Warnings = append(r.Warnings, "no cron files were found on this node")
	}
}

// cronLines parses one crontab. withUser says the line holds a user field (system crontabs do).
func cronLines(b []byte, file string, withUser, user bool, add func(*pb.JobCron) bool) bool {
	for i, l := range strings.Split(string(b), "\n") {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "#") || cronEnvLine.MatchString(l) {
			continue
		}
		f := strings.Fields(l)
		n := 5
		if strings.HasPrefix(f[0], "@") {
			n = 1
		}
		need := n + 1
		if withUser {
			need++
		}
		if len(f) < need {
			continue
		}
		j := &pb.JobCron{Schedule: clip(strings.Join(f[:n], " "), 60), File: clip(file, 120), Line: toInt32(i + 1), UserCrontab: user}
		rest := f[n:]
		if withUser {
			j.User, rest = clip(rest[0], 40), rest[1:]
		}
		j.Command = clip(strings.Join(rest, " "), maxCronLine)
		if !add(j) {
			return false
		}
	}
	return true
}

// GetJobs lists the node's scheduled jobs. It only reads.
func (s *AgentService) GetJobs(ctx context.Context, _ *pb.GetJobsRequest) (*pb.GetJobsResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	return collectJobs(ctx, realSysEnv()), nil
}
