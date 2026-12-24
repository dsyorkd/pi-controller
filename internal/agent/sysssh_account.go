package agent

import (
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// What /etc/shadow and sudoers say about an account decides whether a key really is a way in: a locked or
// expired account is turned away, and sudo asks for a password a key-only account does not have unless
// sudoers says NOPASSWD. What cannot be read or understood counts as "not a way in".

type shadowEntry struct {
	hash                         string
	lastchg, max, inactive, expr int64 // days since 1970; -1 when empty
}

func readShadow(e sysEnv, name string) (shadowEntry, bool) {
	b, err := os.ReadFile(e.fs.path("/etc/shadow"))
	if err != nil {
		return shadowEntry{}, false
	}
	for _, l := range lines(b) {
		f := strings.Split(l, ":")
		if len(f) < 8 || f[0] != name {
			continue
		}
		num := func(s string) int64 {
			if s == "" {
				return -1
			}
			n, err := strconv.ParseInt(s, 10, 64)
			if err != nil {
				return -1
			}
			return n
		}
		return shadowEntry{hash: f[1], lastchg: num(f[2]), max: num(f[4]), inactive: num(f[6]), expr: num(f[7])}, true
	}
	return shadowEntry{}, false
}

func (s shadowEntry) hasPassword() bool {
	return s.hash != "" && !strings.HasPrefix(s.hash, "!") && !strings.HasPrefix(s.hash, "*")
}

// accountState says whether sshd would let the account in at all. A hash that starts with ! or * is a locked
// (or key-only) account: sshd with PAM lets keys through, without PAM it does not.
func accountState(s shadowEntry, found, usePAM bool, now time.Time) string {
	if !found {
		return "unknown"
	}
	today := now.Unix() / 86400
	if s.expr >= 0 && s.expr < today {
		return "expired"
	}
	if s.hasPassword() {
		if s.lastchg == 0 {
			return "password_expired"
		}
		if s.max >= 0 && s.max < 99999 && s.lastchg > 0 {
			end := s.lastchg + s.max
			if s.inactive >= 0 {
				end += s.inactive
			}
			if end < today {
				return "password_expired"
			}
		}
		return "ok"
	}
	if (strings.HasPrefix(s.hash, "!") || strings.HasPrefix(s.hash, "*")) && !usePAM {
		return "locked"
	}
	return "ok"
}

// sudoRule is one line of sudoers that names who may run what as whom.
type sudoRule struct {
	who, host, runAs string
	nopasswd         bool // the tag in force for the last command is NOPASSWD
	all              bool // the commands are exactly ALL (tags aside)
	negated          bool // the commands or hosts hold a "!", so what the rule allows is not simply what it lists
}

// fullRoot says whether the rule lets its subject run anything as root: the "(user:group)" part is empty, root
// or ALL, and the commands are ALL. A rule limited to another user such as (postgres) is not root.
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

var sudoRuleRe = regexp.MustCompile(`^(\S+)\s+(\S+)\s*=\s*(?:\(([^)]*)\)\s*)?(.*)$`)

// readSudoRules reads /etc/sudoers and /etc/sudoers.d. complete is false when a file could not be read or holds
// something that is not followed here (aliases, includes of other places), so a rule may have been missed.
func readSudoRules(e sysEnv) (rules []sudoRule, complete bool) {
	files := []string{"/etc/sudoers"}
	if ents, err := os.ReadDir(e.fs.path("/etc/sudoers.d")); err == nil {
		for _, ent := range ents {
			if !ent.IsDir() && !strings.ContainsAny(ent.Name(), ".~") {
				files = append(files, "/etc/sudoers.d/"+ent.Name())
			}
		}
	}
	complete = true
	read := 0
	for _, f := range files {
		b, err := os.ReadFile(e.fs.path(f))
		if err != nil {
			if !os.IsNotExist(err) {
				complete = false
			}
			continue
		}
		read++
		for _, line := range strings.Split(strings.ReplaceAll(string(b), "\\\n", " "), "\n") {
			line = strings.TrimSpace(line)
			low := strings.ToLower(line)
			switch {
			case line == "":
				continue
			case strings.HasPrefix(low, "@includedir") || strings.HasPrefix(low, "#includedir"):
				if strings.TrimSpace(line[len("@includedir"):]) != "/etc/sudoers.d" {
					complete = false
				}
				continue
			case strings.HasPrefix(low, "@include") || strings.HasPrefix(low, "#include"):
				complete = false
				continue
			case strings.HasPrefix(line, "#") || strings.HasPrefix(line, "Defaults"):
				continue
			case strings.Contains(line, "_Alias ") || strings.Contains(line, "_Alias\t"):
				complete = false
				continue
			}
			m := sudoRuleRe.FindStringSubmatch(line)
			if m == nil {
				continue
			}
			cmds := strings.TrimSpace(m[4])
			r := sudoRule{who: m[1], host: m[2], runAs: m[3], negated: strings.Contains(cmds, "!") || strings.Contains(m[2], "!")}
			// Each command carries the tag written last before it ("NOPASSWD: /bin/ls, PASSWD: ALL" asks a password for ALL).
			tag := false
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
					r.all, r.nopasswd = true, tag
				}
			}
			rules = append(rules, r)
		}
	}
	if read == 0 {
		complete = false
	}
	return rules, complete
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
			full, noPasswd = true, r.nopasswd
		}
	}
	return full, noPasswd
}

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

// sudoNoPasswd says whether sudoers lets the account (or a group it is in) run anything as root without a
// password. readable is false when sudoers could not be fully read; then nothing is counted.
func sudoNoPasswd(e sysEnv, name string, groups []string) (yes, readable bool) {
	rules, complete := readSudoRules(e)
	if !complete {
		return false, false
	}
	full, nopw := sudoFullFor(e, rules, name, groups)
	return full && nopw, true
}

// sudoBasis says how an account could use sudo with no password typed ("" when it could not).
func sudoBasis(e sysEnv, u passwdEntry, groups []string, sh shadowEntry, found bool) string {
	if u.name == "root" {
		return "root"
	}
	if yes, _ := sudoNoPasswd(e, u.name, groups); yes {
		return "nopasswd"
	}
	if found && sh.hasPassword() {
		return "password"
	}
	return ""
}
