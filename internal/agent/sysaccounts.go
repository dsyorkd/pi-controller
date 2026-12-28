package agent

import (
	"context"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// Users and groups: what /etc/passwd, /etc/group, /etc/shadow and sudoers say. A password hash is read to tell
// "has a password" from "key only" and is never kept or sent.

const (
	maxAccountUsers  = 400
	maxAccountGroups = 400
	firstHumanUID    = 1000
	endHumanUID      = 60000
)

// accountSudoGroups are the groups that give sudo on the common systems, in the order they are preferred.
var accountSudoGroups = []string{"sudo", "wheel", "admin"}

type groupEntry struct {
	name    string
	gid     uint32
	members []string
}

func acctGroupByGID(groups []groupEntry, gid uint32) (groupEntry, bool) {
	for _, g := range groups {
		if g.gid == gid {
			return g, true
		}
	}
	return groupEntry{}, false
}

func readGroups(e sysEnv) ([]groupEntry, bool) {
	b, err := os.ReadFile(e.fs.path("/etc/group"))
	if err != nil {
		return nil, false
	}
	var out []groupEntry
	for _, l := range lines(b) {
		f := strings.Split(l, ":")
		if len(f) < 4 {
			continue
		}
		gid, err := strconv.ParseUint(f[2], 10, 32)
		if err != nil {
			continue
		}
		g := groupEntry{name: f[0], gid: uint32(gid)}
		for _, m := range strings.Split(f[3], ",") {
			if m != "" {
				g.members = append(g.members, m)
			}
		}
		out = append(out, g)
	}
	return out, true
}

// managedUser says whether the page may change an account: root (only to switch it off or on) and the ordinary
// accounts. System accounts belong to the packages that made them.
func managedUser(uid uint32) bool { return uid == 0 || (uid >= firstHumanUID && uid < endHumanUID) }

// nodeSudoGroup is the group that gives sudo here: the first of sudo, wheel and admin that exists and that
// sudoers gives full rights to. When sudoers cannot be read in full, the first that exists is used, as the rest
// of this page does.
func nodeSudoGroup(e sysEnv, groups []groupEntry) (name string, sudoersRead bool) {
	have := map[string]bool{}
	for _, g := range groups {
		have[g.name] = true
	}
	sd := readSudoers(e)
	if sd.complete() {
		for _, c := range accountSudoGroups {
			if have[c] {
				if full, _ := sudoFullFor(e, sd.rules, "", []string{c}); full {
					return c, true
				}
			}
		}
		return "", true
	}
	for _, c := range accountSudoGroups {
		if have[c] {
			return c, false
		}
	}
	return "", false
}

// listedShells are the shells in /etc/shells that exist, with the ones that refuse a login.
func listedShells(e sysEnv) []string {
	b, err := os.ReadFile(e.fs.path("/etc/shells"))
	if err != nil {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, l := range lines(b) {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "#") || !strings.HasPrefix(l, "/") || seen[l] {
			continue
		}
		if fi, err := os.Stat(e.fs.path(l)); err != nil || fi.IsDir() {
			continue
		}
		seen[l] = true
		out = append(out, l)
	}
	// nologin is often not in the file, yet it is the usual way to switch a login off.
	for _, l := range []string{"/usr/sbin/nologin", "/sbin/nologin", "/usr/bin/nologin"} {
		if fi, err := os.Stat(e.fs.path(l)); err == nil && !fi.IsDir() && !seen[l] {
			seen[l] = true
			out = append(out, l)
		}
	}
	sort.Strings(out)
	return out
}

func accountTools(e sysEnv) bool {
	for _, b := range []string{"useradd", "usermod", "userdel", "groupadd", "groupdel", "gpasswd", "chage"} {
		if !e.has(b) {
			return false
		}
	}
	return true
}

func passwordState(sh shadowEntry, found bool) string {
	switch {
	case !found:
		return "unknown"
	case sh.hash == "":
		return "empty"
	case sh.hash == "!" || sh.hash == "*" || sh.hash == "!!" || sh.hash == "!*":
		return "none"
	case strings.HasPrefix(sh.hash, "!"):
		return "locked"
	case strings.HasPrefix(sh.hash, "*"):
		return "none"
	}
	return "set"
}

func collectAccounts(_ context.Context, e sysEnv) *pb.GetAccountsResponse {
	r := &pb.GetAccountsResponse{}
	groups, gok := readGroups(e)
	users := readPasswd(e)
	if !gok || len(users) == 0 {
		return r
	}
	r.Known = true
	r.CanChange = accountTools(e)
	r.Shells = listedShells(e)
	sg, sudoersRead := nodeSudoGroup(e, groups)
	r.SudoGroup = sg
	if !sudoersRead {
		r.Warnings = append(r.Warnings, "sudoers could not be read in full, so who can use sudo is a guess from the group names")
	}
	if sg == "" && sudoersRead {
		r.Warnings = append(r.Warnings, "no group (sudo, wheel or admin) is given sudo rights in sudoers, so putting an account in one does not give it sudo")
	}
	now := time.Now()
	today := now.Unix() / 86400
	primary := map[uint32][]string{}
	for _, u := range users {
		primary[u.gid] = append(primary[u.gid], u.name)
	}
	_, shadowOK := readShadow(e, "root")
	if !shadowOK {
		r.Warnings = append(r.Warnings, "/etc/shadow could not be read, so passwords and expiry are not shown")
	}
	for _, u := range users {
		if len(r.Users) >= maxAccountUsers {
			r.Truncated = true
			break
		}
		sh, found := readShadow(e, u.name)
		gl := groupsOf(e, u)
		for i, g := range gl { // the main group first
			if pg, ok := acctGroupByGID(groups, u.gid); ok && g == pg.name {
				gl[0], gl[i] = gl[i], gl[0]
				break
			}
		}
		a := &pb.AccountUser{Name: clip(u.name, 40), Uid: u.uid, Gid: u.gid, Comment: clip(u.comment, 100), Home: clip(u.home, 120),
			Shell: clip(u.shell, 60), Groups: gl, Password: passwordState(sh, found), Login: loginShell(u.shell),
			Sudo: canSudo(e, u, gl) || u.name == "root", System: !managedUser(u.uid)}
		a.Disabled = found && sh.expr >= 0 && sh.expr < today
		if fi, err := os.Stat(e.fs.path(u.home)); err == nil && fi.IsDir() {
			a.HomeExists = true
		}
		if a.Password == "empty" {
			a.Warnings = append(a.Warnings, "no password is needed to log in with it where passwords are allowed")
		}
		if u.uid == 0 && u.name != "root" {
			a.Warnings = append(a.Warnings, "it has the same rights as root")
		}
		r.Users = append(r.Users, a)
	}
	for _, g := range groups {
		if len(r.Groups) >= maxAccountGroups {
			r.Truncated = true
			break
		}
		r.Groups = append(r.Groups, &pb.AccountGroup{Name: clip(g.name, 40), Gid: g.gid, Members: g.members, PrimaryOf: primary[g.gid], System: g.gid < firstHumanUID || g.gid >= endHumanUID})
	}
	return r
}

// GetAccounts lists the node's users and groups. It only reads.
func (s *AgentService) GetAccounts(ctx context.Context, _ *pb.GetAccountsRequest) (*pb.GetAccountsResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	return collectAccounts(ctx, realSysEnv()), nil
}
