package agent

import (
	"os"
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

// sudoNoPasswd says whether sudoers lets the account (or a group it is in) run anything without a password.
// readable is false when sudoers could not be read.
func sudoNoPasswd(e sysEnv, name string, groups []string) (yes, readable bool) {
	files := []string{"/etc/sudoers"}
	if ents, err := os.ReadDir(e.fs.path("/etc/sudoers.d")); err == nil {
		for _, ent := range ents {
			if !ent.IsDir() && !strings.ContainsAny(ent.Name(), ".~") {
				files = append(files, "/etc/sudoers.d/"+ent.Name())
			}
		}
	}
	readable = true
	for _, f := range files {
		b, err := os.ReadFile(e.fs.path(f))
		if err != nil {
			if !os.IsNotExist(err) {
				readable = false
			}
			continue
		}
		for _, l := range lines(b) {
			if strings.HasPrefix(l, "#") || strings.HasPrefix(l, "Defaults") || !strings.Contains(l, "NOPASSWD:") {
				continue
			}
			fs := strings.Fields(l)
			if len(fs) < 2 || fs[len(fs)-1] != "ALL" {
				continue
			}
			subj := fs[0]
			if subj == name || subj == "ALL" {
				return true, readable
			}
			for _, g := range groups {
				if g != "" && subj == "%"+g {
					return true, readable
				}
			}
		}
	}
	return false, readable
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
