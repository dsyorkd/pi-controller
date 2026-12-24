package agent

import (
	"os"
	"regexp"
	"strings"
)

// One reading of sudoers, used by the SSH way-in check and by the security view, so a fix lands once.

// sudoRule is one line of sudoers that names who may run what, where, as whom.
type sudoRule struct {
	who, host, runAs string
	commands         string // as written, with the PASSWD and SETENV tags taken out
	file             string
	line             int
	nopasswd         bool // some command in the rule skips the password (what is shown)
	allNoPasswd      bool // the tag in force for ALL is NOPASSWD
	all              bool // ALL is among the commands
	negated          bool // the commands or hosts hold a "!", so what the rule allows is not simply what it lists
}

// fullRoot says whether the rule lets its subject run anything as root: the "(user:group)" part is empty, root
// or ALL, and the commands include ALL. A rule limited to another user such as (postgres) is not root.
func (r sudoRule) fullRoot() bool {
	if !r.all {
		return false
	}
	runAs := strings.TrimSpace(r.runAs)
	if runAs == "" {
		return true
	}
	user := strings.TrimSpace(strings.SplitN(runAs, ":", 2)[0])
	for _, u := range strings.Split(user, ",") {
		if u = strings.TrimSpace(u); u == "ALL" || u == "root" {
			return true
		}
	}
	return false
}

// sudoersRead is what was read from /etc/sudoers and /etc/sudoers.d, in the order sudo reads them.
type sudoersRead struct {
	rules []sudoRule
	gaps  []string // why the rules may not be everything: unreadable files, aliases, includes that are not followed
	files int      // how many files were read
}

// complete says whether the rules can be taken as the whole answer.
func (s sudoersRead) complete() bool { return s.files > 0 && len(s.gaps) == 0 }

// detail says in words why the rules are not the whole answer ("" when they are).
func (s sudoersRead) detail() string {
	gaps := s.gaps
	if s.files == 0 {
		gaps = append([]string{"sudoers could not be read (it needs root)"}, gaps...)
	}
	return strings.Join(gaps, "; ")
}

var sudoRuleRe = regexp.MustCompile(`^(\S+)\s+(\S+)\s*=\s*(?:\(([^)]*)\)\s*)?(.*)$`)

func (s *sudoersRead) gap(why string) {
	for _, g := range s.gaps {
		if g == why {
			return
		}
	}
	s.gaps = append(s.gaps, why)
}

func readSudoers(e sysEnv) sudoersRead {
	var out sudoersRead
	files := []string{"/etc/sudoers"}
	if ents, err := os.ReadDir(e.fs.path("/etc/sudoers.d")); err == nil {
		for _, ent := range ents { // ReadDir sorts by name, which is the order sudo reads them in
			if !ent.IsDir() && !strings.ContainsAny(ent.Name(), ".~") {
				files = append(files, "/etc/sudoers.d/"+ent.Name())
			}
		}
	}
	for _, f := range files {
		b, err := os.ReadFile(e.fs.path(f))
		if err != nil {
			if !os.IsNotExist(err) {
				out.gap(f + " could not be read")
			}
			continue
		}
		out.files++
		raw := strings.Split(string(b), "\n")
		for i := 0; i < len(raw); i++ {
			start := i + 1
			line := strings.TrimSpace(raw[i])
			for strings.HasSuffix(line, "\\") && i+1 < len(raw) { // a line continued with a backslash
				i++
				line = strings.TrimSpace(strings.TrimSuffix(line, "\\") + " " + strings.TrimSpace(raw[i]))
			}
			low := strings.ToLower(line)
			switch {
			case line == "":
				continue
			case strings.HasPrefix(low, "@includedir") || strings.HasPrefix(low, "#includedir"):
				if dir := strings.TrimSpace(line[len("@includedir"):]); dir != "/etc/sudoers.d" {
					out.gap(f + " includes another folder (" + clip(dir, 60) + "), which is not read here")
				}
				continue
			case strings.HasPrefix(low, "@include") || strings.HasPrefix(low, "#include"):
				out.gap(f + " includes another file, which is not read here")
				continue
			case strings.HasPrefix(line, "#") || strings.HasPrefix(line, "Defaults"):
				continue
			case strings.Contains(line, "_Alias ") || strings.Contains(line, "_Alias\t"):
				out.gap(f + " defines aliases, so rules that use them may be missed or misread")
				continue
			}
			m := sudoRuleRe.FindStringSubmatch(line)
			if m == nil {
				continue
			}
			r := sudoRule{who: m[1], host: m[2], runAs: m[3], file: f, line: start}
			cmds := strings.TrimSpace(m[4])
			r.negated = strings.Contains(cmds, "!") || strings.Contains(m[2], "!")
			// Each command carries the tag written last before it ("NOPASSWD: /bin/ls, PASSWD: ALL" asks a password for ALL).
			tag, anyNoPasswd := false, false
			var kept []string
			for _, item := range strings.Split(cmds, ",") {
				item = strings.TrimSpace(item)
				for {
					switch {
					case strings.HasPrefix(item, "NOPASSWD:"):
						tag, item = true, strings.TrimSpace(item[len("NOPASSWD:"):])
						continue
					case strings.HasPrefix(item, "PASSWD:"):
						tag, item = false, strings.TrimSpace(item[len("PASSWD:"):])
						continue
					case strings.HasPrefix(item, "SETENV:"), strings.HasPrefix(item, "NOSETENV:"):
						item = strings.TrimSpace(item[strings.Index(item, ":")+1:])
						continue
					}
					break
				}
				if item == "ALL" {
					r.all, r.allNoPasswd = true, tag
				}
				anyNoPasswd = anyNoPasswd || tag
				kept = append(kept, item)
			}
			r.nopasswd = anyNoPasswd
			r.commands = strings.Join(kept, ", ")
			out.rules = append(out.rules, r)
		}
	}
	return out
}

// sudoHostApplies says whether a rule's host part covers this node: ALL, or a name list that holds the node's own
// (short or full) name.
func sudoHostApplies(e sysEnv, host string) bool {
	me, _ := e.hostname()
	short := strings.SplitN(me, ".", 2)[0]
	for _, h := range strings.Split(host, ",") {
		h = strings.TrimSpace(h)
		if h == "ALL" || (me != "" && (h == me || h == short)) {
			return true
		}
	}
	return false
}

// sudoFullFor says what sudo would do for an account asking to run anything as root: it decides from the last
// rule that applies to the account on this node and covers ALL as root, which is how sudo reads rules (later
// ones win, files in the order sudo reads them). A rule with a "!" anywhere that applies to the account
// makes the answer "do not count it", since what it allows is no longer simply everything.
func sudoFullFor(e sysEnv, rules []sudoRule, name string, groups []string) (full, noPasswd bool) {
	for _, r := range rules {
		if !sudoRuleApplies(r.who, name, groups) {
			continue
		}
		if r.negated {
			return false, false
		}
		if !sudoHostApplies(e, r.host) {
			continue
		}
		if r.fullRoot() {
			full, noPasswd = true, r.allNoPasswd
		}
	}
	return full, noPasswd
}

// sudoRuleApplies says whether a rule's subject is this account, one of its groups, or everyone.
func sudoRuleApplies(who, name string, groups []string) bool {
	if who == "ALL" || who == name {
		return true
	}
	for _, g := range groups {
		if g != "" && who == "%"+g {
			return true
		}
	}
	return false
}

// sudoLimitedFor says whether some rule on this node applies to the account without making it a full
// administrator: a few commands, or another user. Tools such as rsync, editors, find or less can still reach root.
func sudoLimitedFor(e sysEnv, rules []sudoRule, name string, groups []string) bool {
	for _, r := range rules {
		if sudoRuleApplies(r.who, name, groups) && sudoHostApplies(e, r.host) {
			return true
		}
	}
	return false
}
