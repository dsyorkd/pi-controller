package agent

import (
	"context"
	"fmt"
	"math"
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

// fail2ban jail settings: how long a ban lasts, how far back failures are counted, and how many are allowed. Set in
// one file of our own (jail.d/zz-pictl.local); the person's own files are never edited. The config is tested before
// fail2ban is asked to read it again, and a change that is not confirmed is put back.

const (
	secF2BSet    = "fail2ban_set"
	secF2BReset  = "fail2ban_reset"
	f2bOurFile   = "/etc/fail2ban/jail.d/zz-pictl.local"
	f2bOurMarker = "# Managed by Pi Controller. Change these on the node's page; a hand edit may be put back."
)

type f2bSettingDef struct {
	min, max int64
	unit     string
}

var f2bSettings = map[string]f2bSettingDef{
	"bantime":  {60, 2592000, "seconds"}, // up to 30 days; a permanent ban (-1) is not offered
	"findtime": {60, 604800, "seconds"},
	"maxretry": {1, 50, "failures"},
}

func isF2BJailAction(c *pb.SystemChange) bool {
	a := strings.TrimSpace(c.GetSecurityAction())
	return a == secF2BSet || a == secF2BReset
}

type f2bJailWanted struct {
	reset   bool
	jail    string
	setting string
	value   int64
}

func cleanF2BJail(c *pb.SystemChange) (f2bJailWanted, error) {
	w := f2bJailWanted{reset: strings.TrimSpace(c.GetSecurityAction()) == secF2BReset, jail: strings.TrimSpace(c.GetSecurityJail()), setting: strings.TrimSpace(c.GetJailSetting())}
	if !reJailName.MatchString(w.jail) {
		return w, status.Error(codes.InvalidArgument, "name the jail (letters, digits, dot, dash and underscore)")
	}
	def, ok := f2bSettings[w.setting]
	if !ok {
		return w, status.Error(codes.InvalidArgument, "the setting must be bantime, findtime or maxretry")
	}
	if w.reset {
		return w, nil
	}
	v, err := strconv.ParseInt(strings.TrimSpace(c.GetJailValue()), 10, 64)
	if err != nil || v < def.min || v > def.max {
		return w, status.Errorf(codes.InvalidArgument, "give %s as a whole number from %d to %d %s", w.setting, def.min, def.max, def.unit)
	}
	w.value = v
	return w, nil
}

// f2bOurSettings reads our file: jail -> setting -> number. ok is false when the file is not ours.
func f2bOurSettings(e sysEnv) (map[string]map[string]int64, bool) {
	out := map[string]map[string]int64{}
	b, err := os.ReadFile(e.fs.path(f2bOurFile))
	if err != nil {
		return out, os.IsNotExist(err)
	}
	if !strings.HasPrefix(string(b), f2bOurMarker) {
		return out, false
	}
	jail := ""
	for _, l := range strings.Split(string(b), "\n") {
		l = strings.TrimSpace(l)
		switch {
		case l == "" || strings.HasPrefix(l, "#"):
		case strings.HasPrefix(l, "[") && strings.HasSuffix(l, "]"):
			jail = strings.Trim(l, "[]")
		case jail != "":
			k, v, ok := strings.Cut(l, "=")
			if n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); ok && err == nil {
				if out[jail] == nil {
					out[jail] = map[string]int64{}
				}
				out[jail][strings.TrimSpace(k)] = n
			}
		}
	}
	return out, true
}

func f2bOurBody(m map[string]map[string]int64) string {
	var jails []string
	for j, s := range m {
		if len(s) > 0 {
			jails = append(jails, j)
		}
	}
	sort.Strings(jails)
	var b strings.Builder
	b.WriteString(f2bOurMarker + "\n")
	for _, j := range jails {
		b.WriteString("\n[" + j + "]\n")
		keys := make([]string, 0, len(m[j]))
		for k := range m[j] {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			b.WriteString(k + " = " + strconv.FormatInt(m[j][k], 10) + "\n")
		}
	}
	return b.String()
}

var reJailGetNum = regexp.MustCompile(`^\s*(-?\d+)\s*$`)

// f2bGet asks fail2ban for one number of one jail.
func f2bGet(ctx context.Context, e sysEnv, jail, key string) (int64, bool) {
	out, err := fwRun(ctx, e, "fail2ban-client", "get", jail, key)
	if err != nil {
		return 0, false
	}
	m := reJailGetNum.FindStringSubmatch(string(out))
	if m == nil {
		return 0, false
	}
	n, err := strconv.ParseInt(m[1], 10, 64)
	return n, err == nil
}

// f2bJailSettings fills a jail's three numbers and which of them our file sets.
func f2bJailSettings(ctx context.Context, e sysEnv, j *pb.SecurityJail) {
	b, ok1 := f2bGet(ctx, e, j.Name, "bantime")
	f, ok2 := f2bGet(ctx, e, j.Name, "findtime")
	r, ok3 := f2bGet(ctx, e, j.Name, "maxretry")
	if ok1 && ok2 && ok3 && r >= 0 && r <= math.MaxInt32 {
		j.BanSeconds, j.FindSeconds, j.MaxRetry, j.SettingsKnown = b, f, int32(r), true
	}
	ours, _ := f2bOurSettings(e)
	for k := range ours[j.Name] {
		j.SettingsOurs = append(j.SettingsOurs, k)
	}
	sort.Strings(j.SettingsOurs)
}

// f2bAlsoSetIn lists other files that set the same key in the same jail; the one fail2ban reads last wins.
func f2bAlsoSetIn(e sysEnv, jail, key string) []string {
	var found []string
	files, _ := filepath.Glob(e.fs.path("/etc/fail2ban/jail.d/*"))
	files = append(files, e.fs.path("/etc/fail2ban/jail.local"), e.fs.path("/etc/fail2ban/jail.conf"))
	for _, f := range files {
		if filepath.Base(f) == filepath.Base(f2bOurFile) {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		cur := ""
		for _, l := range strings.Split(string(b), "\n") {
			l = strings.TrimSpace(l)
			if strings.HasPrefix(l, "[") && strings.HasSuffix(l, "]") {
				cur = strings.Trim(l, "[]")
			} else if cur == jail && strings.HasPrefix(l, key) && strings.HasPrefix(strings.TrimSpace(strings.TrimPrefix(l, key)), "=") {
				found = append(found, strings.TrimPrefix(f, e.fs.root))
				break
			}
		}
	}
	return found
}

func f2bJailProblem(ctx context.Context, e sysEnv, jail string) (cur *pb.SecurityJail, why string) {
	f := securityFail2ban(ctx, e)
	switch {
	case !f.GetInstalled():
		return nil, "fail2ban is not installed on this node"
	case !f.GetActive():
		return nil, "fail2ban is not running on this node"
	case !f.GetKnown():
		return nil, "fail2ban did not answer, so nothing is changed blind"
	}
	for _, j := range f.GetJails() {
		if j.GetName() == jail {
			return j, ""
		}
	}
	return nil, "fail2ban has no jail named " + jail
}

func f2bJailCurrent(j *pb.SecurityJail, setting string) int64 {
	switch setting {
	case "bantime":
		return j.GetBanSeconds()
	case "findtime":
		return j.GetFindSeconds()
	}
	return int64(j.GetMaxRetry())
}

// f2bLongBan is the longest ban time that needs no tick: above a day, a few mistyped passwords lock someone out for days.
const f2bLongBan = 86400

func f2bNeedsAck(w f2bJailWanted) bool {
	return !w.reset && ((w.setting == "maxretry" && w.value <= 2) || (w.setting == "bantime" && w.value > f2bLongBan))
}

func f2bJailPlan(ctx context.Context, e sysEnv, c *pb.SystemChange) (*pb.SystemChangePlan, error) {
	w, err := cleanF2BJail(c)
	if err != nil {
		return nil, err
	}
	p := &pb.SystemChangePlan{}
	cur, why := f2bJailProblem(ctx, e, w.jail)
	ours, oursOK := f2bOurSettings(e)
	_, set := ours[w.jail][w.setting]
	switch {
	case why != "":
		p.Refused = why
	case !oursOK:
		p.Refused = f2bOurFile + " exists but was not written by Pi Controller, so it is left alone"
	case !cur.GetSettingsKnown():
		p.Refused = "fail2ban did not say what " + w.jail + " has now, so nothing is changed blind"
	case w.reset && !set:
		p.Refused = w.setting + " in " + w.jail + " is not set from here, so there is nothing to take out"
	case !w.reset && f2bJailCurrent(cur, w.setting) == w.value && set:
		p.Refused = w.setting + " in " + w.jail + " is already " + strconv.FormatInt(w.value, 10)
	}
	if w.reset {
		p.Summary = "Stop setting " + w.setting + " in " + w.jail + " from here"
		p.After = "what fail2ban's other files say"
		p.Warnings = []string{"The jail goes back to the value in fail2ban's own files, which may be different from before this page changed it."}
	} else {
		p.Summary = "Set " + w.setting + " in " + w.jail + " to " + strconv.FormatInt(w.value, 10)
		p.After = strconv.FormatInt(w.value, 10) + " " + f2bSettings[w.setting].unit
	}
	if cur != nil {
		p.Before = strconv.FormatInt(f2bJailCurrent(cur, w.setting), 10) + " " + f2bSettings[w.setting].unit
	}
	p.Steps = []string{"write " + f2bOurFile, "run fail2ban-client -t to test the configuration", "run fail2ban-client reload"}
	if !w.reset {
		if also := f2bAlsoSetIn(e, w.jail, w.setting); len(also) > 0 {
			p.Warnings = append(p.Warnings, w.setting+" is also set for "+w.jail+" in "+strings.Join(also, ", ")+". The file fail2ban reads last wins; if it is not this one, the change is checked afterwards and put back.")
		}
		if f2bNeedsAck(w) {
			p.NeedsAck = p.Refused == ""
			if w.setting == "bantime" {
				p.Warnings = append(p.Warnings, "A ban of more than a day can lock out someone who mistypes a few passwords, including you, for that long. The controller's own address is never banned from here, but yours may be.")
			} else {
				p.Warnings = append(p.Warnings, "A limit of one or two failures can ban the person who mistypes a password, including you. The controller's own address is never banned from here, but yours may be.")
			}
			if p.Refused == "" && !c.GetAckRisk() {
				p.Warnings = append(p.Warnings, "Read the warning above and tick the box to go on.")
			}
		}
	}
	p.Warnings = append(p.Warnings, "fail2ban re-reads all its settings. Bans in force are kept.")
	return p, nil
}

func f2bJailApply(ctx context.Context, e sysEnv, c *pb.SystemChange, s *stepper) error {
	w, err := cleanF2BJail(c)
	if err != nil {
		return err
	}
	p, err := f2bJailPlan(ctx, e, c)
	if err != nil {
		return err
	}
	if p.Refused != "" {
		return fmt.Errorf("%s", p.Refused)
	}
	if f2bNeedsAck(w) && !c.GetAckRisk() {
		return status.Error(codes.FailedPrecondition, "this value has a warning; confirm that you have read it")
	}
	ours, _ := f2bOurSettings(e)
	if w.reset {
		delete(ours[w.jail], w.setting)
	} else {
		if ours[w.jail] == nil {
			ours[w.jail] = map[string]int64{}
		}
		ours[w.jail][w.setting] = w.value
	}
	s.record([]string{"fail2ban-client", "reload"}) // rolled back last: the file is put back first, then fail2ban reads it again
	if err := s.writeFile(f2bOurFile, []byte(f2bOurBody(ours)), 0o644); err != nil {
		return err
	}
	if err := s.run(ctx, nil, "fail2ban-client", "-t"); err != nil {
		return fmt.Errorf("fail2ban does not accept the new configuration: %w", err)
	}
	return s.run(ctx, nil, "fail2ban-client", "reload")
}

func f2bJailVerify(ctx context.Context, e sysEnv, c *pb.SystemChange) error {
	w, err := cleanF2BJail(c)
	if err != nil {
		return err
	}
	ours, _ := f2bOurSettings(e)
	_, set := ours[w.jail][w.setting]
	if w.reset {
		if set {
			return fmt.Errorf("%s in %s is still set from here", w.setting, w.jail)
		}
		return nil
	}
	got, ok := f2bGet(ctx, e, w.jail, w.setting)
	switch {
	case !ok:
		return fmt.Errorf("fail2ban did not say what %s is in %s", w.setting, w.jail)
	case got != w.value:
		return fmt.Errorf("fail2ban reports %s in %s as %d, not %d (another file may set it after ours)", w.setting, w.jail, got, w.value)
	}
	return nil
}
