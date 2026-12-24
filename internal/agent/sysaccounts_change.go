package agent

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// Account changes: make or remove a user or group, switch an account off or on, change its shell, its groups
// and whether it has sudo. The node's own tools (useradd, usermod, userdel, groupadd, groupdel, gpasswd, chage)
// do the work, so locking and file formats stay theirs. No password is ever set or shown here: a new account has
// none and logs in by key. A change that would leave nobody able to log in by key and use sudo is refused.

const (
	acCreateUser  = "create_user"
	acDeleteUser  = "delete_user"
	acDisableUser = "disable_user"
	acEnableUser  = "enable_user"
	acSetShell    = "set_shell"
	acAddGroup    = "add_to_group"
	acRemoveGroup = "remove_from_group"
	acSetSudo     = "set_sudo"
	acCreateGroup = "create_group"
	acDeleteGroup = "delete_group"

	maxNewGroups = 20
)

var accountName = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)

// powerfulGroups give what amounts to root: joining one needs the person to have read that.
var powerfulGroups = map[string]bool{"root": true, "shadow": true, "disk": true, "docker": true, "lxd": true, "libvirt": true, "incus-admin": true, "sudo": true, "wheel": true, "admin": true}

type acctWanted struct {
	action, name, group, shell, comment, sudo string
	groups                                    []string
	ack                                       bool
}

func cleanAccount(c *pb.SystemChange) (acctWanted, error) {
	w := acctWanted{action: strings.TrimSpace(c.GetAccountAction()), name: strings.TrimSpace(c.GetAccountName()), group: strings.TrimSpace(c.GetAccountGroup()),
		shell: strings.TrimSpace(c.GetAccountShell()), comment: strings.TrimSpace(c.GetAccountComment()), sudo: strings.TrimSpace(c.GetAccountSudo()), ack: c.GetAckRisk()}
	bad := func(f string, a ...any) (acctWanted, error) { return w, status.Errorf(codes.InvalidArgument, f, a...) }
	switch w.action {
	case acCreateUser, acDeleteUser, acDisableUser, acEnableUser, acSetShell, acAddGroup, acRemoveGroup, acSetSudo, acCreateGroup, acDeleteGroup:
	default:
		return bad("unknown account action %q", w.action)
	}
	if !accountName.MatchString(w.name) {
		return bad("a user or group name uses lower case letters, digits, - and _, starts with a letter or _, and is at most 32 long")
	}
	if w.action == acAddGroup || w.action == acRemoveGroup {
		if !accountName.MatchString(w.group) {
			return bad("give the group's name")
		}
	}
	if w.sudo != "" && w.sudo != "yes" && w.sudo != "no" {
		return bad("sudo is yes or no")
	}
	if w.action == acSetSudo && w.sudo == "" {
		return bad("say whether the account gets sudo (yes) or loses it (no)")
	}
	if len(w.comment) > 100 || strings.ContainsAny(w.comment, ":,=\\\r\n\x00") {
		return bad("the full name is at most 100 characters and has no : , = or backslash")
	}
	for _, r := range w.comment {
		if r < 0x20 || r == 0x7f {
			return bad("the full name has a control character")
		}
	}
	if len(c.GetAccountGroups()) > maxNewGroups {
		return bad("too many groups")
	}
	seen := map[string]bool{}
	for _, g := range c.GetAccountGroups() {
		g = strings.TrimSpace(g)
		if !accountName.MatchString(g) {
			return bad("%q is not a group name", clip(g, 40))
		}
		if !seen[g] {
			seen[g] = true
			w.groups = append(w.groups, g)
		}
	}
	if w.shell != "" && (!strings.HasPrefix(w.shell, "/") || len(w.shell) > 60 || strings.ContainsAny(w.shell, " \t:\r\n\x00")) {
		return bad("give a shell as a path from /etc/shells")
	}
	if w.action == acSetShell && w.shell == "" {
		return bad("give the shell")
	}
	return w, nil
}

// acctOp is one command and what puts it back. undo lists are recorded in order, so they run last first.
type acctOp struct {
	do   []string
	undo [][]string
}

type acctPlanned struct {
	plan *pb.SystemChangePlan
	ops  []acctOp
}

type accountChange struct{}

func (accountChange) plan(ctx context.Context, e sysEnv, c *pb.SystemChange) (*pb.SystemChangePlan, error) {
	w, err := cleanAccount(c)
	if err != nil {
		return nil, err
	}
	return planAccount(ctx, e, w).plan, nil
}

func acctFind(users []passwdEntry, name string) (passwdEntry, bool) {
	for _, u := range users {
		if u.name == name {
			return u, true
		}
	}
	return passwdEntry{}, false
}

func acctGroup(groups []groupEntry, name string) (groupEntry, bool) {
	for _, g := range groups {
		if g.name == name {
			return g, true
		}
	}
	return groupEntry{}, false
}

func (a *acctPlanned) refuse(f string, args ...any) *acctPlanned {
	a.plan.Refused = fmt.Sprintf(f, args...)
	return a
}

// acctLockout says why a change is refused when it would leave nobody who can log in by key and use sudo,
// judged on what sshd itself says. keep decides what becomes of each account; false drops it.
func acctLockout(ctx context.Context, e sysEnv, keep func(u *pb.SSHUser) bool) string {
	r := collectSSH(ctx, e)
	before := sshWayIn(r, "", true)
	if len(before) == 0 {
		return "" // nobody depends on a key now, so this takes no way in away
	}
	cp := &pb.GetSSHResponse{}
	for _, u := range r.Users {
		c := proto.Clone(u).(*pb.SSHUser)
		if keep(c) {
			cp.Users = append(cp.Users, c)
		}
	}
	if len(sshWayIn(cp, "", true)) > 0 {
		return ""
	}
	if !r.SettingsKnown {
		return "sshd would not say what it does, so it cannot be checked that someone can still log in"
	}
	return "this would leave nobody who can log in by key and use sudo: " + strings.Join(before, "; ") + ". Add a key for another account with sudo first"
}

func planAccount(ctx context.Context, e sysEnv, w acctWanted) *acctPlanned {
	a := &acctPlanned{plan: &pb.SystemChangePlan{Summary: acctSummary(w)}}
	view := collectAccounts(ctx, e)
	if !view.Known {
		return a.refuse("the node's users and groups could not be read")
	}
	if !view.CanChange {
		return a.refuse("this node has no useradd, usermod, userdel, groupadd, groupdel, gpasswd and chage, so accounts cannot be changed from here")
	}
	users := readPasswd(e)
	groups, _ := readGroups(e)
	u, haveUser := acctFind(users, w.name)
	g, haveGroup := acctGroup(groups, w.name)
	sh, shFound := readShadow(e, w.name)
	needUser := func() bool {
		switch {
		case !haveUser:
			a.refuse("there is no account named %s", w.name)
		case !managedUser(u.uid):
			a.refuse("%s is a system account, which belongs to the packages that made it", w.name)
		}
		return a.plan.Refused == ""
	}
	switch w.action {
	case acCreateUser:
		planCreateUser(e, w, a, view, users, groups)
	case acCreateGroup:
		switch {
		case haveGroup:
			a.refuse("a group named %s already exists", w.name)
		default:
			a.ops = []acctOp{{do: []string{"groupadd", w.name}, undo: [][]string{{"groupdel", w.name}}}}
			a.plan.After = "group " + w.name
			a.plan.Steps = []string{"groupadd " + w.name}
		}
	case acDeleteGroup:
		planDeleteGroup(w, a, g, haveGroup, users)
	case acDeleteUser:
		if needUser() {
			planDeleteUser(ctx, e, w, a, u, groups, sh, shFound)
		}
	case acDisableUser, acEnableUser:
		if haveUser && u.uid != 0 && !managedUser(u.uid) {
			needUser()
		} else if !haveUser {
			needUser()
		} else {
			planDisable(ctx, e, w, a, u, sh, shFound)
		}
	case acSetShell:
		if needUser() && u.uid != 0 {
			planShell(ctx, e, w, a, u, view)
		} else if a.plan.Refused == "" {
			a.refuse("the shell of root is not changed from here")
		}
	case acAddGroup, acRemoveGroup, acSetSudo:
		if needUser() {
			if u.uid == 0 {
				a.refuse("root's groups are not changed from here")
			} else {
				planMembership(ctx, e, w, a, u, view, groups)
			}
		}
	}
	return a
}

// runningWarning says when programs run as the account (a K3s or an app service, say): switching the account
// off, removing it or taking its shell does not stop them, and removing it makes them fail at their next start.
func (a *acctPlanned) runningWarning(e sysEnv, u passwdEntry) {
	names := procNamesOf(e, u.uid)
	if len(names) == 0 {
		return
	}
	extra := ""
	for _, n := range names {
		if strings.HasPrefix(n, "k3s") || n == "containerd" || n == "dockerd" {
			extra = " This account runs the cluster or container software of this node."
		}
	}
	a.plan.Warnings = append(a.plan.Warnings, u.name+" is running programs now ("+strings.Join(names, ", ")+"), and a service that starts as it will fail once the account is gone or cannot be used."+extra)
}

// procNamesOf lists the names of the programs running as a user number, up to six, from /proc.
func procNamesOf(e sysEnv, uid uint32) []string {
	ents, err := os.ReadDir(e.fs.path("/proc"))
	if err != nil {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, d := range ents {
		if _, err := strconv.Atoi(d.Name()); err != nil {
			continue
		}
		st, err := os.ReadFile(e.fs.path("/proc/" + d.Name() + "/status"))
		if err != nil {
			continue
		}
		real := ""
		for _, l := range strings.Split(string(st), "\n") {
			if strings.HasPrefix(l, "Uid:") {
				if f := strings.Fields(l); len(f) > 1 {
					real = f[1]
				}
				break
			}
		}
		if real != strconv.FormatUint(uint64(uid), 10) {
			continue
		}
		name := ""
		if b, err := os.ReadFile(e.fs.path("/proc/" + d.Name() + "/comm")); err == nil {
			name = clip(strings.TrimSpace(string(b)), 30)
		}
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		if len(out) == 6 {
			out = append(out, "…")
			break
		}
		out = append(out, name)
	}
	return out
}

// homeOwner is the owner number of a folder; a variable so tests can stand in for chown.
var homeOwner = func(path string) (uint32, bool) {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		return 0, false
	}
	return st.Uid, true
}

// freeUID picks the user number for a new account: above every number in use and above the owner of every
// folder under /home, so a kept home of a removed account is never inherited. orphans lists those folders.
func freeUID(e sysEnv, users []passwdEntry) (uid uint32, orphans []string) {
	used := map[uint32]bool{}
	top := uint32(firstHumanUID - 1)
	for _, u := range users {
		used[u.uid] = true
		if u.uid >= firstHumanUID && u.uid < endHumanUID && u.uid > top {
			top = u.uid
		}
	}
	ents, _ := os.ReadDir(e.fs.path("/home"))
	for _, d := range ents {
		if !d.IsDir() {
			continue
		}
		o, ok := homeOwner(e.fs.path("/home/" + d.Name()))
		if !ok || used[o] || o < firstHumanUID || o >= endHumanUID {
			continue
		}
		orphans = append(orphans, fmt.Sprintf("/home/%s (owner number %d)", d.Name(), o))
		if o > top {
			top = o
		}
	}
	return top + 1, orphans
}

func acctHasGroup(r *pb.GetAccountsResponse, name string, want bool) error {
	for _, g := range r.Groups {
		if g.Name == name {
			if want {
				return nil
			}
			return fmt.Errorf("the group %s is still there", name)
		}
	}
	if want {
		return fmt.Errorf("the group %s was not made", name)
	}
	return nil
}

func acctUserIn(r *pb.GetAccountsResponse, name string) *pb.AccountUser {
	for _, u := range r.Users {
		if u.Name == name {
			return u
		}
	}
	return nil
}

func acctSummary(w acctWanted) string {
	switch w.action {
	case acCreateUser:
		return "make the account " + w.name
	case acDeleteUser:
		return "remove the account " + w.name + " (its home folder stays)"
	case acDisableUser:
		return "switch off the account " + w.name
	case acEnableUser:
		return "switch on the account " + w.name
	case acSetShell:
		return "give " + w.name + " the shell " + w.shell
	case acAddGroup:
		return "add " + w.name + " to " + w.group
	case acRemoveGroup:
		return "take " + w.name + " out of " + w.group
	case acSetSudo:
		if w.sudo == "yes" {
			return "give " + w.name + " sudo"
		}
		return "take sudo from " + w.name
	case acCreateGroup:
		return "make the group " + w.name
	case acDeleteGroup:
		return "remove the group " + w.name
	}
	return "change an account"
}

func planCreateUser(e sysEnv, w acctWanted, a *acctPlanned, view *pb.GetAccountsResponse, users []passwdEntry, groups []groupEntry) {
	if _, ok := acctFind(users, w.name); ok {
		a.refuse("an account named %s already exists", w.name)
		return
	}
	if _, ok := acctGroup(groups, w.name); ok {
		a.refuse("a group named %s already exists, and the new account needs a group of its own with that name", w.name)
		return
	}
	shell := w.shell
	if shell == "" {
		for _, c := range []string{"/bin/bash", "/usr/bin/bash", "/bin/sh"} {
			if containsStr(view.Shells, c) {
				shell = c
				break
			}
		}
	}
	if shell == "" || !containsStr(view.Shells, shell) {
		a.refuse("the shell must be one listed in /etc/shells that exists on this node")
		return
	}
	home := "/home/" + w.name
	if fi, err := os.Stat(e.fs.path("/home")); err != nil || !fi.IsDir() {
		a.refuse("this node has no /home folder to put the new home in")
		return
	}
	if _, err := os.Lstat(e.fs.path(home)); err == nil {
		a.refuse("%s already exists, and a new account does not take over an existing folder", home)
		return
	}
	extra := append([]string{}, w.groups...)
	for _, g := range extra {
		if _, ok := acctGroup(groups, g); !ok {
			a.refuse("there is no group named %s", g)
			return
		}
		if powerfulGroups[g] && !w.ack {
			a.refuse("%s gives what amounts to root. Read the warning and confirm it", g)
			return
		}
	}
	if w.sudo == "yes" {
		if view.SudoGroup == "" {
			a.refuse("no group on this node gives sudo, so the account cannot be given it from here")
			return
		}
		if !w.ack {
			a.refuse("sudo lets the account run anything as root. Read the warning and confirm it")
			return
		}
		if !containsStr(extra, view.SudoGroup) {
			extra = append(extra, view.SudoGroup)
		}
		if yes, read := sudoNoPasswd(e, w.name, []string{view.SudoGroup}); read && !yes {
			a.plan.Warnings = append(a.plan.Warnings, "the account has no password, and sudo asks for one unless sudoers says NOPASSWD, which it does not for this group. Set a password on the node, or a NOPASSWD rule, before relying on it")
		}
	}
	uid, orphans := freeUID(e, users)
	if len(orphans) > 0 {
		a.plan.Warnings = append(a.plan.Warnings, fmt.Sprintf("folders of accounts that were removed are still in /home (%s). The new account gets the number %d, which none of them uses, so it does not own their files", strings.Join(orphans, ", "), uid))
	}
	argv := []string{"useradd", "-m", "-d", home, "-s", shell, "-u", strconv.FormatUint(uint64(uid), 10), "-U"}
	if w.comment != "" {
		argv = append(argv, "-c", w.comment)
	}
	if len(extra) > 0 {
		argv = append(argv, "-G", strings.Join(extra, ","))
	}
	argv = append(argv, w.name)
	a.ops = []acctOp{{do: argv, undo: [][]string{{"userdel", "-r", w.name}}}}
	a.plan.Before = "no account " + w.name
	a.plan.After = fmt.Sprintf("account %s, shell %s, home %s, groups %s", w.name, shell, home, strings.Join(append([]string{w.name}, extra...), ", "))
	a.plan.Steps = []string{strings.Join(argv, " ")}
	a.plan.Warnings = append(a.plan.Warnings, "the account has no password: it logs in by key, which can be added from the SSH card afterwards")
}

func planDeleteGroup(w acctWanted, a *acctPlanned, g groupEntry, have bool, users []passwdEntry) {
	switch {
	case !have:
		a.refuse("there is no group named %s", w.name)
		return
	case g.gid < firstHumanUID || g.gid >= endHumanUID:
		a.refuse("%s is a system group, which belongs to the packages that made it", w.name)
		return
	case len(g.members) > 0:
		a.refuse("%s still has members (%s); take them out first", w.name, strings.Join(g.members, ", "))
		return
	}
	for _, u := range users {
		if u.gid == g.gid {
			a.refuse("%s is the main group of the account %s", w.name, u.name)
			return
		}
	}
	a.ops = []acctOp{{do: []string{"groupdel", w.name}, undo: [][]string{{"groupadd", "-g", strconv.FormatUint(uint64(g.gid), 10), w.name}}}}
	a.plan.Before, a.plan.After = "group "+w.name+" (gid "+strconv.FormatUint(uint64(g.gid), 10)+")", "no group "+w.name
	a.plan.Steps = []string{"groupdel " + w.name}
	a.plan.Warnings = append(a.plan.Warnings, "files that belong to this group keep its number and show it as a number until a group with it is made again")
}

func planDeleteUser(ctx context.Context, e sysEnv, w acctWanted, a *acctPlanned, u passwdEntry, groups []groupEntry, sh shadowEntry, shFound bool) {
	if u.uid == 0 {
		a.refuse("root is never removed")
		return
	}
	if !w.ack {
		a.refuse("removing an account cannot be fully undone: read the warnings and confirm")
		return
	}
	if msg := acctLockout(ctx, e, func(c *pb.SSHUser) bool { return c.Name != w.name }); msg != "" {
		a.refuse("%s", msg)
		return
	}
	uid, gid := strconv.FormatUint(uint64(u.uid), 10), strconv.FormatUint(uint64(u.gid), 10)
	var memberOf []string
	primary := ""
	for _, g := range groups {
		if g.gid == u.gid {
			primary = g.name
		}
		if containsStr(g.members, u.name) {
			memberOf = append(memberOf, g.name)
		}
	}
	// Run last first: the group, the account, its memberships, then its expiry date.
	var undo [][]string
	if shFound && sh.expr >= 0 {
		undo = append(undo, []string{"chage", "-E", strconv.FormatInt(sh.expr, 10), u.name})
	}
	for i := len(memberOf) - 1; i >= 0; i-- {
		undo = append(undo, []string{"gpasswd", "-a", u.name, memberOf[i]})
	}
	ua := []string{"useradd", "-u", uid, "-g", gid, "-d", u.home, "-M", "-s", u.shell}
	if u.comment != "" {
		ua = append(ua, "-c", u.comment)
	}
	undo = append(undo, append(ua, u.name))
	if primary != "" {
		undo = append(undo, []string{"groupadd", "-g", gid, primary})
	}
	a.ops = []acctOp{{do: []string{"userdel", u.name}, undo: undo}}
	a.plan.Before, a.plan.After = "account "+u.name+" (uid "+uid+")", "no account "+u.name
	a.plan.Steps = []string{"userdel " + u.name + " (the home folder is kept)"}
	a.plan.Warnings = append(a.plan.Warnings,
		"the home folder "+u.home+" and every file in it stay, owned by user number "+uid+": an account made later could get the same number and own them",
		"if this is rolled back the account comes back with its password locked (the password is not kept), so it needs a new one or a key",
		"the node refuses when the account is logged in or still runs processes")
	a.runningWarning(e, u)
}

func planDisable(ctx context.Context, e sysEnv, w acctWanted, a *acctPlanned, u passwdEntry, sh shadowEntry, found bool) {
	if !found {
		a.refuse("the account's password file entry could not be read")
		return
	}
	today := time.Now().Unix() / 86400
	disabled := sh.expr >= 0 && sh.expr < today
	locked := strings.HasPrefix(sh.hash, "!") && len(sh.hash) > 1 && sh.hash != "!!" && sh.hash != "!*"
	prev := "-1"
	if sh.expr >= 0 {
		prev = strconv.FormatInt(sh.expr, 10)
	}
	if w.action == acDisableUser {
		if u.uid == 0 {
			a.refuse("root is not switched off: its expiry date would stop every login that uses it, including the console and recovery. Lock its password or turn off its SSH login instead")
			return
		}
		if disabled {
			a.refuse("%s is already switched off", w.name)
			return
		}
		groups := groupsOf(e, u)
		sudoCapable := canSudo(e, u, groups) || u.uid == 0
		if sudoCapable {
			if msg := acctLockout(ctx, e, func(c *pb.SSHUser) bool {
				if c.Name == w.name {
					c.AccountState = "expired"
				}
				return true
			}); msg != "" {
				a.refuse("%s", msg)
				return
			}
		}
		if sh.hasPassword() {
			a.ops = append(a.ops, acctOp{do: []string{"usermod", "-L", w.name}, undo: [][]string{{"usermod", "-U", w.name}}})
		}
		a.ops = append(a.ops, acctOp{do: []string{"chage", "-E", "0", w.name}, undo: [][]string{{"chage", "-E", prev, w.name}}})
		a.plan.Before, a.plan.After = "can log in", "cannot log in (account expired, password locked)"
		a.plan.Warnings = append(a.plan.Warnings, "programs the account already runs keep running, and an open session stays open until it ends")
		a.runningWarning(e, u)
	} else {
		if !disabled && !locked {
			a.refuse("%s is not switched off", w.name)
			return
		}
		if locked {
			a.ops = append(a.ops, acctOp{do: []string{"usermod", "-U", w.name}, undo: [][]string{{"usermod", "-L", w.name}}})
		}
		if disabled {
			a.ops = append(a.ops, acctOp{do: []string{"chage", "-E", "-1", w.name}, undo: [][]string{{"chage", "-E", prev, w.name}}})
		}
		a.plan.Before, a.plan.After = "switched off", "can log in again"
	}
	for _, o := range a.ops {
		a.plan.Steps = append(a.plan.Steps, strings.Join(o.do, " "))
	}
}

func planShell(ctx context.Context, e sysEnv, w acctWanted, a *acctPlanned, u passwdEntry, view *pb.GetAccountsResponse) {
	if !containsStr(view.Shells, w.shell) {
		a.refuse("the shell must be one listed in /etc/shells that exists on this node")
		return
	}
	if w.shell == u.shell {
		a.refuse("%s already has that shell", w.name)
		return
	}
	if !loginShell(w.shell) && canSudo(e, u, groupsOf(e, u)) {
		if msg := acctLockout(ctx, e, func(c *pb.SSHUser) bool { return c.Name != w.name }); msg != "" {
			a.refuse("%s", msg)
			return
		}
	}
	a.ops = []acctOp{{do: []string{"usermod", "-s", w.shell, w.name}, undo: [][]string{{"usermod", "-s", u.shell, w.name}}}}
	a.plan.Before, a.plan.After = u.shell, w.shell
	a.plan.Steps = []string{"usermod -s " + w.shell + " " + w.name}
	if !loginShell(w.shell) {
		a.runningWarning(e, u)
		a.plan.Warnings = append(a.plan.Warnings, "with this shell the account cannot log in with a shell, though services that run as it keep working")
	}
}

func planMembership(ctx context.Context, e sysEnv, w acctWanted, a *acctPlanned, u passwdEntry, view *pb.GetAccountsResponse, groups []groupEntry) {
	group, add := w.group, w.action == acAddGroup
	if w.action == acSetSudo {
		group, add = view.SudoGroup, w.sudo == "yes"
		if group == "" {
			a.refuse("no group on this node gives sudo, so it cannot be given from here")
			return
		}
	}
	g, ok := acctGroup(groups, group)
	if !ok {
		a.refuse("there is no group named %s", group)
		return
	}
	member := containsStr(g.members, u.name)
	if g.gid == u.gid {
		a.refuse("%s is the main group of %s; it cannot be added or taken away here", group, w.name)
		return
	}
	switch {
	case add && member:
		a.refuse("%s is already in %s", w.name, group)
		return
	case !add && !member:
		a.refuse("%s is not in %s", w.name, group)
		return
	}
	risky := powerfulGroups[group] || group == view.SudoGroup
	if add && risky && !w.ack {
		a.refuse("%s gives what amounts to root. Read the warning and confirm it", group)
		return
	}
	if add && risky {
		a.plan.Warnings = append(a.plan.Warnings, group+" gives what amounts to root on this node")
	}
	if !add && group == view.SudoGroup {
		without := []string{}
		for _, x := range groupsOf(e, u) {
			if x != group {
				without = append(without, x)
			}
		}
		if canSudo(e, u, without) {
			a.plan.Warnings = append(a.plan.Warnings, w.name+" keeps sudo through a rule in sudoers; this only takes it out of "+group)
		} else if msg := acctLockout(ctx, e, func(c *pb.SSHUser) bool {
			if c.Name == w.name {
				c.Sudo = false
			}
			return true
		}); msg != "" {
			a.refuse("%s", msg)
			return
		}
	}
	flag, back := "-a", "-d"
	if !add {
		flag, back = "-d", "-a"
	}
	a.ops = []acctOp{{do: []string{"gpasswd", flag, w.name, group}, undo: [][]string{{"gpasswd", back, w.name, group}}}}
	a.plan.Before, a.plan.After = map[bool]string{true: "not in " + group, false: "in " + group}[add], map[bool]string{true: "in " + group, false: "not in " + group}[add]
	a.plan.Steps = []string{"gpasswd " + flag + " " + w.name + " " + group}
	a.plan.Warnings = append(a.plan.Warnings, "a group change reaches programs the account starts after its next login")
}

func (accountChange) apply(ctx context.Context, e sysEnv, c *pb.SystemChange, s *stepper) error {
	w, err := cleanAccount(c)
	if err != nil {
		return err
	}
	p := planAccount(ctx, e, w)
	if p.plan.Refused != "" {
		return fmt.Errorf("%s", p.plan.Refused)
	}
	for _, op := range p.ops {
		for _, u := range op.undo {
			s.record(u)
		}
		if out, err := s.e.run(ctx, op.do[0], op.do[1:]...); err != nil {
			return fmt.Errorf("%s: %w %s", strings.Join(op.do, " "), err, firstLine(string(out), nil))
		}
	}
	return nil
}

func (accountChange) verify(ctx context.Context, e sysEnv, c *pb.SystemChange) error {
	w, err := cleanAccount(c)
	if err != nil {
		return err
	}
	// The plan is made on the state before the change, which is gone, so what is checked is the end state the
	// change was meant to reach, read again from the node.
	r := collectAccounts(ctx, e)
	if !r.Known {
		return fmt.Errorf("the node's users and groups could not be read after the change")
	}
	return acctVerify(w, r, e)
}

// acctVerify checks the end state of one change from a fresh reading.
func acctVerify(w acctWanted, r *pb.GetAccountsResponse, e sysEnv) error {
	x := acctUserIn(r, w.name)
	switch w.action {
	case acCreateUser:
		if x == nil {
			return fmt.Errorf("the account %s was not made", w.name)
		}
		if w.sudo == "yes" && !x.Sudo {
			return fmt.Errorf("the account %s does not have sudo", w.name)
		}
		if _, err := os.Stat(e.fs.path(x.Home)); err != nil {
			return fmt.Errorf("the home folder %s was not made", x.Home)
		}
	case acDeleteUser:
		if x != nil {
			return fmt.Errorf("the account %s is still there", w.name)
		}
	case acDisableUser, acEnableUser:
		if x == nil || x.Disabled != (w.action == acDisableUser) {
			return fmt.Errorf("the account %s is not %s", w.name, map[bool]string{true: "switched off", false: "switched on"}[w.action == acDisableUser])
		}
	case acSetShell:
		if x == nil || x.Shell != w.shell {
			return fmt.Errorf("the shell was not changed")
		}
	case acAddGroup, acRemoveGroup:
		if x == nil || containsStr(x.Groups, w.group) != (w.action == acAddGroup) {
			return fmt.Errorf("the group membership is not as asked")
		}
	case acSetSudo:
		if x == nil || x.Sudo != (w.sudo == "yes") {
			// A rule in sudoers can still give sudo after the group is gone: that was warned about.
			if !(w.sudo == "no" && x != nil) {
				return fmt.Errorf("sudo is not as asked")
			}
		}
	case acCreateGroup:
		return acctHasGroup(r, w.name, true)
	case acDeleteGroup:
		return acctHasGroup(r, w.name, false)
	}
	return nil
}
