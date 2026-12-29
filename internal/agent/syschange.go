package agent

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// A system change (hostname, timezone, time servers, DNS) is applied in four
// steps so that a mistake cannot cost the node:
//
//  1. Plan: work out what would happen and refuse what must not happen.
//  2. Apply: write down how to undo every step before doing it, then do it.
//  3. The change stays "pending_confirm" with a deadline. The agent rolls it
//     back by itself at the deadline unless it is confirmed.
//  4. Confirm: the controller reads the node again over the normal connection
//     and, if the new settings are in effect and the node answers, confirms.
//
// The journal is a file, so an agent that restarts in the middle of any step
// rolls back what was done, or carries on waiting for the deadline.
// watchCap is the longest a change is ever waited on after it is picked up; a variable for tests.
var watchCap = time.Duration(maxConfirmSecs) * time.Second

// minConfirmSecs is the shortest time a person is given to confirm; a variable for tests.
var minConfirmSecs = 30

const (
	changeApplying  = "applying"
	changePending   = "pending_confirm"
	changeReverting = "reverting"
	changeDone      = "confirmed"
	changeReverted  = "reverted"
	changeFailed    = "failed"

	defaultChangeDir      = "/var/lib/pi-agent/changes"
	defaultConfirmSecs    = 120
	maxConfirmSecs        = 600
	keepChanges           = 10
	revertStepTimeout     = 30 * time.Second
	systemctl             = "systemctl"
	maxChangeNameLen      = 253
	changeKindHostname    = "hostname"
	changeKindTimezone    = "timezone"
	changeKindNTP         = "ntp"
	changeKindDNS         = "dns"
	changeKindAccount     = "account"
	changeKindHosts       = "hosts"
	changeKindFile        = "file"
	changeKindSwap        = "swap"
	changeKindLocale      = "locale"
	changeKindModule      = "module"
	changeKindCertificate = "certificate"
	changeKindMac         = "mac"
	changeKindFirmware    = "firmware"
	changeKindCPU         = "cpu"
	changeKindJournald    = "journald"
	changeKindRoute       = "route"
	netbootRefusedReason  = "this node boots from the network; a change like this can cut it off from its boot server, so it has to be confirmed as allowed for a node like this"
)

// undoStep is one thing that puts a step of a change back.
type undoStep struct {
	Op        string   `json:"op"`                   // file, link, keyfile, sysfs or cmd
	Path      string   `json:"path,omitempty"`       // file and link
	Content   []byte   `json:"content,omitempty"`    // file: what it held
	Absent    bool     `json:"absent,omitempty"`     // file or link: it did not exist
	Mode      uint32   `json:"mode,omitempty"`       // file
	Target    string   `json:"target,omitempty"`     // link: where it pointed
	Argv      []string `json:"argv,omitempty"`       // cmd
	Wrote     string   `json:"wrote,omitempty"`      // file: SHA-256 of what this change wrote (journals from older versions, and files a tool wrote), so a later edit is not undone over
	WroteData []byte   `json:"wrote_data,omitempty"` // file: what this change wrote, compared byte for byte
	Uid       uint32   `json:"uid,omitempty"`        // keyfile: the owner it gets
	Gid       uint32   `json:"gid,omitempty"`        // keyfile
	Made      bool     `json:"made,omitempty"`       // keyfile: this change made the .ssh folder
	Home      string   `json:"home,omitempty"`       // keyfile: the account's home, from which the file is reached without following links
	Chown     bool     `json:"chown,omitempty"`      // file: put the owner in Uid and Gid back as well (a file written from the editor keeps its owner)
}

// changeRecord is the journal of one change.
type changeRecord struct {
	ID       string     `json:"id"`
	Kind     string     `json:"kind"`
	Summary  string     `json:"summary"`
	State    string     `json:"state"`
	Detail   string     `json:"detail,omitempty"`
	Started  time.Time  `json:"started"`
	Deadline time.Time  `json:"deadline,omitempty"`
	Finished time.Time  `json:"finished,omitempty"`
	Undo     []undoStep `json:"undo"`
	Why      string     `json:"why,omitempty"`   // what a roll back is for, kept while it is retried
	Final    string     `json:"final,omitempty"` // the state it ends in once rolled back
	Since    time.Time  `json:"since,omitempty"` // when the first roll back began
	Tries    int        `json:"tries,omitempty"` // how many roll backs have failed
	Scope    string     `json:"scope,omitempty"` // what the change is about beyond its kind (the interface of a network change), to tell whether a newer change overlaps it
	Stuck    bool       `json:"stuck,omitempty"` // the last roll back did not finish; it can be tried again
	Conns    []string   `json:"conns,omitempty"` // firewall changes: the connections that were used while it waits, none of which may confirm it
	Kept     []string   `json:"kept,omitempty"`  // edited copies saved beside restored files, removed with the record
}

// stepper is how a change records an undo and then does its step.
type stepper struct {
	e      sysEnv
	rec    *changeRecord
	save   func()
	failed error
}

// writeFile replaces a file, remembering what it held. The undo is saved
// before the file is touched.
func (s *stepper) writeFile(p string, data []byte, mode os.FileMode) error {
	full := s.e.fs.path(p)
	step := undoStep{Op: "file", Path: p}
	if old, err := os.ReadFile(full); err == nil {
		step.Content = old
		if fi, err := os.Stat(full); err == nil {
			step.Mode = uint32(fi.Mode().Perm())
		}
	} else {
		step.Absent = true
	}
	// What this change wrote is kept as it is and compared byte for byte, so a later hand edit is noticed exactly.
	step.WroteData = append([]byte{}, data...)
	s.rec.Undo = append(s.rec.Undo, step)
	s.save()
	return atomicWrite(full, data, mode)
}

// writeSysfs writes a kernel setting (a sysfs attribute) in place. Such a file is not replaced by a rename, and it is
// never created: a setting the kernel does not have is an error.
func writeSysfs(full string, data []byte) error {
	f, err := os.OpenFile(full, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// setSysfs sets a kernel setting that is a file, remembering what it held. The undo is saved before the write, and
// writing the old value back is safe to repeat.
func (s *stepper) setSysfs(p, value string) error {
	full := s.e.fs.path(p)
	old, err := os.ReadFile(full)
	if err != nil {
		return err
	}
	s.rec.Undo = append(s.rec.Undo, undoStep{Op: "sysfs", Path: p, Content: old})
	s.save()
	return writeSysfs(full, []byte(value))
}

// setLink points a symlink somewhere else, remembering where it pointed.
func (s *stepper) setLink(p, target string) error {
	full := s.e.fs.path(p)
	step := undoStep{Op: "link", Path: p}
	if old, err := os.Readlink(full); err == nil {
		step.Target = old
	} else {
		step.Absent = true
	}
	s.rec.Undo = append(s.rec.Undo, step)
	s.save()
	tmp := full + ".pi-new"
	_ = os.Remove(tmp)
	if err := os.Symlink(target, tmp); err != nil {
		return err
	}
	return os.Rename(tmp, full)
}

// run runs a command and remembers the command that undoes it (nil for none).
func (s *stepper) run(ctx context.Context, undo []string, argv ...string) error {
	if undo != nil {
		s.rec.Undo = append(s.rec.Undo, undoStep{Op: "cmd", Argv: undo})
		s.save()
	}
	out, err := s.e.run(ctx, argv[0], argv[1:]...)
	if err != nil {
		return fmt.Errorf("%s: %w %s", strings.Join(argv, " "), err, firstLine(string(out), nil))
	}
	return nil
}

// record saves an undo command in the journal without running anything, so a
// change that takes several steps has all its undos on disk before the first.
func (s *stepper) record(undo []string) {
	s.rec.Undo = append(s.rec.Undo, undoStep{Op: "cmd", Argv: undo})
	s.save()
}

// snapshot saves what a file holds now, to be put back by the roll back, without changing it.
// The file's tool changes it itself; markWritten then notes what it holds, so a hand edit made
// after the change is kept as a copy beside the restored file instead of being lost.
func (s *stepper) snapshot(p string) {
	full := s.e.fs.path(p)
	step := undoStep{Op: "file", Path: p}
	if old, err := os.ReadFile(full); err == nil {
		step.Content = old
		if fi, err := os.Stat(full); err == nil {
			step.Mode = uint32(fi.Mode().Perm())
		}
	} else {
		step.Absent = true
	}
	s.rec.Undo = append(s.rec.Undo, step)
	s.save()
}

// markWritten notes what the snapshotted files hold after the change.
func (s *stepper) markWritten(paths ...string) {
	for i := range s.rec.Undo {
		u := &s.rec.Undo[i]
		if u.Op != "file" || u.Wrote != "" || u.WroteData != nil || !containsStr(paths, u.Path) {
			continue
		}
		if now, err := os.ReadFile(s.e.fs.path(u.Path)); err == nil {
			sum := sha256.Sum256(now)
			u.Wrote = hex.EncodeToString(sum[:])
		}
	}
	s.save()
}

// atomicWrite writes a file by writing a new one beside it and renaming.
func atomicWrite(path string, data []byte, mode os.FileMode) error {
	return atomicWriteOwned(path, data, mode, false, 0, 0)
}

// atomicWriteOwned is atomicWrite that also gives the new file an owner and group before it is renamed into place.
func atomicWriteOwned(path string, data []byte, mode os.FileMode, chown bool, uid, gid int) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".pi-new"
	_ = os.Remove(tmp)
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	if chown {
		if err = f.Chown(uid, gid); err == nil {
			err = f.Chmod(mode) // the mode as it was, whatever the umask or the owner change left
		}
	}
	if err == nil {
		_, err = f.Write(data)
	}
	if err == nil {
		err = f.Sync() // the data is on disk before the name points at it
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

// syncDir makes a rename in a folder survive a power cut.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// changeApplier is one kind of change.
type changeApplier interface {
	// plan describes the change without making it.
	plan(ctx context.Context, e sysEnv, c *pb.SystemChange) (*pb.SystemChangePlan, error)
	// apply makes the change, recording every undo before its step.
	apply(ctx context.Context, e sysEnv, c *pb.SystemChange, s *stepper) error
	// verify checks that the change is in effect and that the node still works.
	verify(ctx context.Context, e sysEnv, c *pb.SystemChange) error
}

func applierFor(kind string) (changeApplier, error) {
	switch kind {
	case changeKindHostname:
		return hostnameChange{}, nil
	case changeKindTimezone:
		return timezoneChange{}, nil
	case changeKindNTP:
		return ntpChange{}, nil
	case changeKindDNS:
		return dnsChange{}, nil
	case changeKindNetwork:
		return networkChange{}, nil
	case changeKindMount:
		return mountChange{}, nil
	case changeKindFirewall:
		return firewallChange{}, nil
	case changeKindSSH:
		return sshChange{}, nil
	case changeKindSecurity:
		return securityChange{}, nil
	case changeKindSysctl:
		return sysctlChange{}, nil
	case changeKindWifi:
		return wifiChange{}, nil
	case changeKindAccount:
		return accountChange{}, nil
	case changeKindHosts:
		return hostsChange{}, nil
	case changeKindSwap:
		return swapChange{}, nil
	case changeKindLocale:
		return localeChange{}, nil
	case changeKindModule:
		return moduleChange{}, nil
	case changeKindCertificate:
		return certChange{}, nil
	case changeKindMac:
		return macChange{}, nil
	case changeKindFirmware:
		return firmwareChange{}, nil
	case changeKindCPU:
		return cpuChange{}, nil
	case changeKindJournald:
		return journaldChange{}, nil
	case changeKindRoute:
		return routeChange{}, nil
	case changeKindSmart:
		return smartTestChange{}, nil
	case changeKindWatchdog:
		return watchdogChange{}, nil
	case changeKindFile:
		return fileChange{}, nil
	}
	return nil, status.Errorf(codes.InvalidArgument, "unknown change %q", kind)
}

// changes keeps the journals.
type changes struct {
	mu        sync.Mutex
	dir       string
	recovered sync.Once
	timers    map[string]*time.Timer
	// retryEvery and giveUpAfter are how long a roll back waits between tries and
	// when it is given up; zero means the defaults. They live here, not in
	// package variables, so that tests running side by side do not share them.
	retryEvery  time.Duration
	giveUpAfter time.Duration
	closed      bool           // shutdown has begun: no new timers, no new background work
	bg          sync.WaitGroup // timer callbacks and retries that are running
}

// shutdown stops every timer and waits for background work that is already running.
// The agent never calls it; tests do, so nothing outlives them.
func (c *changes) shutdown() {
	c.mu.Lock()
	c.closed = true
	for id, t := range c.timers {
		t.Stop()
		delete(c.timers, id)
	}
	c.mu.Unlock()
	c.bg.Wait()
}

// enter marks the start of background work; false once shutdown has begun.
func (c *changes) enter() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return false
	}
	c.bg.Add(1)
	return true
}

func (c *changes) retryDelay() time.Duration {
	if c.retryEvery > 0 {
		return c.retryEvery
	}
	return revertRetry
}

func (c *changes) giveUpDelay() time.Duration {
	if c.giveUpAfter > 0 {
		return c.giveUpAfter
	}
	return revertGiveUp
}

var agentChanges = &changes{dir: defaultChangeDir, timers: map[string]*time.Timer{}}

func (c *changes) path(id string) string { return filepath.Join(c.dir, id+".json") }

func (c *changes) save(rec *changeRecord) {
	b, err := json.Marshal(rec)
	if err != nil {
		return
	}
	_ = atomicWrite(c.path(rec.ID), b, 0o600)
}

// load reads every journal, newest first.
func (c *changes) load() []*changeRecord {
	files, _ := filepath.Glob(filepath.Join(c.dir, "*.json"))
	var recs []*changeRecord
	for _, f := range files {
		var r changeRecord
		if b, err := os.ReadFile(f); err == nil && json.Unmarshal(b, &r) == nil && r.ID != "" {
			rr := r
			recs = append(recs, &rr)
		}
	}
	sort.Slice(recs, func(i, j int) bool { return recs[i].Started.After(recs[j].Started) })
	return recs
}

func (c *changes) prune(keep int) {
	recs := c.load()
	for i := keep; i < len(recs); i++ {
		if recs[i].State == changeApplying || recs[i].State == changePending || recs[i].State == changeReverting {
			continue
		}
		for _, k := range recs[i].Kept {
			_ = os.Remove(k)
		}
		_ = os.Remove(c.path(recs[i].ID))
	}
}

func status2pb(r *changeRecord) *pb.SystemChangeStatus {
	st := &pb.SystemChangeStatus{ChangeId: r.ID, Kind: r.Kind, Summary: r.Summary, State: r.State, Detail: r.Detail, StartedAt: timestamppb.New(r.Started)}
	if !r.Deadline.IsZero() {
		st.Deadline = timestamppb.New(r.Deadline)
	}
	st.CanRetryRollback = r.Stuck && (r.State == changeFailed || r.State == changeReverted)
	if !r.Finished.IsZero() {
		st.FinishedAt = timestamppb.New(r.Finished)
	}
	return st
}

// revert puts back what a change did, last step first. It keeps going past a
// step that fails, because putting back as much as possible is better than
// stopping, and reports what failed. It can be run again: every step sets
// something to a known value. A file that was edited after the change is still
// put back, because the node needs the old one; the edited copy is kept beside
// it and named in the notes.
func revert(ctx context.Context, e sysEnv, rec *changeRecord) (notes []string, err error) {
	var errs []error
	for i := len(rec.Undo) - 1; i >= 0; i-- {
		u := rec.Undo[i]
		sctx, cancel := context.WithTimeout(ctx, revertStepTimeout)
		switch u.Op {
		case "file":
			full := e.fs.path(u.Path)
			if note, kept := keepEditedCopy(full, u, rec.ID); note != "" {
				notes = append(notes, note)
				if kept != "" && !containsStr(rec.Kept, kept) {
					rec.Kept = append(rec.Kept, kept)
				}
			}
			if u.Absent {
				if err := os.Remove(full); err != nil && !errors.Is(err, os.ErrNotExist) {
					errs = append(errs, err)
				}
			} else if err := atomicWriteOwned(full, u.Content, os.FileMode(u.Mode), u.Chown, int(u.Uid), int(u.Gid)); err != nil {
				errs = append(errs, err)
			} else if u.Chown && e.has("restorecon") {
				// The put-back file is a new one to the kernel: give it the label its place expects, so SELinux
				// can stay on. A failure is reported, not hidden.
				if out, err := e.run(sctx, "restorecon", "-F", full); err != nil {
					notes = append(notes, fmt.Sprintf("%s was put back, but restorecon could not set its SELinux label: %s", u.Path, firstLine(string(out), err)))
				}
			}
		case "sysfs":
			// A kernel setting that is a file: written in place (it cannot be replaced by a rename), never created.
			if err := writeSysfs(e.fs.path(u.Path), u.Content); err != nil && !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, err)
			}
		case "keyfile":
			if note, err := revertKeyFile(e, u); err != nil {
				errs = append(errs, err)
			} else if note != "" {
				notes = append(notes, note)
			}
		case "link":
			full := e.fs.path(u.Path)
			_ = os.Remove(full)
			if !u.Absent {
				if err := os.Symlink(u.Target, full); err != nil {
					errs = append(errs, err)
				}
			}
		case "cmd":
			if swapUndoSkippable(e, u.Argv) || moduleUndoSkippable(e, u.Argv) {
				break
			}
			if out, err := e.run(sctx, u.Argv[0], u.Argv[1:]...); err != nil && !alreadyUndone(u.Argv, string(out)) && !undoneByExit(u.Argv, err) {
				errs = append(errs, fmt.Errorf("%s: %w %s", strings.Join(u.Argv, " "), err, firstLine(string(out), nil)))
			}
		}
		cancel()
	}
	return notes, errors.Join(errs...)
}

// undoneByExit is alreadyUndone for tools that print their reason to the error stream, which is not kept: the
// shadow tools say it with their exit status (6: no such user or group; 9: the name is already taken; 3 from
// gpasswd: the user is not in the group, or is gone).
func undoneByExit(argv []string, err error) bool {
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		return false
	}
	switch filepath.Base(argv[0]) {
	case "userdel", "groupdel":
		return ee.ExitCode() == 6
	case "useradd", "groupadd":
		return ee.ExitCode() == 9
	case "gpasswd":
		return ee.ExitCode() == 3
	}
	return false
}

// alreadyUndone says whether a failed undo command failed only because what it
// puts back is already back, as when an earlier pass stopped part way: a roll
// back has to be safe to run again.
func alreadyUndone(argv []string, out string) bool {
	out = strings.ToLower(out)
	switch filepath.Base(argv[0]) {
	case "umount":
		return strings.Contains(out, "not mounted") || strings.Contains(out, "no mount point specified")
	case "mount":
		return strings.Contains(out, "already mounted")
	case "rmdir", "rm":
		return strings.Contains(out, "no such file or directory")
	case "nmcli":
		// Taking a profile away or a device down twice is not a failure; anything else NetworkManager refuses is.
		if len(argv) >= 3 && argv[1] == "connection" && argv[2] == "delete" {
			return strings.Contains(out, "unknown connection")
		}
		if len(argv) >= 3 && argv[1] == "device" && argv[2] == "disconnect" {
			return strings.Contains(out, "not active") || strings.Contains(out, "not an active")
		}
	case "userdel", "groupdel":
		return strings.Contains(out, "does not exist")
	case "useradd", "groupadd":
		return strings.Contains(out, "already exists")
	case "gpasswd":
		return strings.Contains(out, "is not a member")
	}
	return false
}

// keepEditedCopy saves a file that someone or something changed after this
// change wrote it, before the old one is put back. A file that already holds
// what is about to be restored (an earlier pass) needs no copy.
func keepEditedCopy(full string, u undoStep, id string) (note, kept string) {
	if u.Wrote == "" && u.WroteData == nil {
		return "", ""
	}
	cur, err := os.ReadFile(full)
	if err != nil {
		return "", ""
	}
	if u.WroteData != nil {
		if bytes.Equal(cur, u.WroteData) {
			return "", ""
		}
	} else if sum := sha256.Sum256(cur); hex.EncodeToString(sum[:]) == u.Wrote {
		return "", ""
	}
	if !u.Absent && string(cur) == string(u.Content) {
		return "", ""
	}
	keep := full + ".pi-edited-" + id
	if err := atomicWrite(keep, cur, 0o600); err != nil {
		return u.Path + " was edited after this change and could not be saved before it was put back: " + err.Error(), ""
	}
	return u.Path + " was edited after this change; the old one was put back and your version is kept at " + u.Path + ".pi-edited-" + id, keep
}

// revertRetry is how long to wait before trying a roll back again.
const revertRetry = 15 * time.Second

// revertGiveUp is how long a roll back is retried before it is called failed
// and stops blocking other changes.
const revertGiveUp = 10 * time.Minute

// retryRevert says whether a roll back that failed is tried again. For network
// and DNS changes the usual cause is NetworkManager not being up yet (at boot),
// and giving up would leave the node on a setting that was never confirmed.
//
// A firewall change is retried too: the usual cause of a failed undo is the
// firewall's lock being held or the tool reloading, and giving up would leave the
// node on rules that were never confirmed.
func retryRevert(kind string) bool {
	return kind == changeKindNetwork || kind == changeKindWifi || kind == changeKindDNS || kind == changeKindFirewall || kind == changeKindSSH || kind == changeKindAccount
}

// settleRevert rolls a change back and records how that went. c.mu must not be held.
func (c *changes) settleRevert(e sysEnv, rec *changeRecord, why string, finalState string) {
	notes, err := revert(context.Background(), e, rec)
	c.mu.Lock()
	defer c.mu.Unlock()
	detail := why
	for _, n := range notes {
		detail += "; " + n
	}
	if rec.Since.IsZero() {
		rec.Since = time.Now()
	}
	if err != nil {
		rec.Tries++
	}
	rec.Stuck = false
	if err != nil && retryRevert(rec.Kind) && time.Since(rec.Since) >= c.giveUpDelay() {
		rec.State, rec.Why, rec.Final, rec.Finished, rec.Stuck = changeFailed, "", "", time.Now(), true
		rec.Detail = fmt.Sprintf("%s; rolling back could not be finished after %d tries over %s (%s). The node may still be on the new setting; check it and put the old one back by hand",
			detail, rec.Tries, time.Since(rec.Since).Round(time.Second), err.Error())
		c.save(rec)
		delete(c.timers, rec.ID)
		return
	}
	if err != nil && retryRevert(rec.Kind) {
		rec.State, rec.Why, rec.Final = changeReverting, why, finalState
		rec.Detail = detail + "; rolling back is not finished (" + err.Error() + "), trying again in " + c.retryDelay().String()
		c.save(rec)
		if c.closed {
			return
		}
		t := time.AfterFunc(c.retryDelay(), func() {
			if !c.enter() {
				return
			}
			defer c.bg.Done()
			c.settleRevert(e, rec, why, finalState)
		})
		if old := c.timers[rec.ID]; old != nil {
			old.Stop()
		}
		c.timers[rec.ID] = t
		return
	}
	rec.Finished = time.Now()
	rec.State, rec.Why, rec.Final = finalState, "", ""
	rec.Detail = detail
	if err != nil {
		rec.Detail = detail + "; rolling back did not finish cleanly: " + err.Error()
		rec.Stuck = true
	}
	c.save(rec)
	delete(c.timers, rec.ID)
}

// watch rolls the change back at its deadline unless it was confirmed.
func (c *changes) watch(e sysEnv, rec *changeRecord) {
	id := rec.ID
	// The deadline is a wall-clock time, which means nothing after a restart on
	// a node whose clock starts at an old date. So the wait never exceeds the
	// longest confirm window, and a timer (which runs on the monotonic clock)
	// does the waiting.
	wait := time.Until(rec.Deadline)
	if wait < 0 {
		wait = 0
	}
	if wait > watchCap {
		wait = watchCap
	}
	t := time.AfterFunc(wait, func() {
		if !c.enter() {
			return
		}
		defer c.bg.Done()
		c.mu.Lock()
		delete(c.timers, id)
		cur := c.find(id)
		pending := cur != nil && cur.State == changePending
		if pending {
			// Taken under the lock, so a confirm that arrives from here on is
			// refused instead of being undone after it was accepted.
			cur.State = changeReverting
			c.save(cur)
		}
		c.mu.Unlock()
		if pending {
			c.settleRevert(e, cur, "it was not confirmed in time, so it was rolled back", changeReverted)
		}
	})
	c.mu.Lock()
	if c.closed {
		t.Stop()
	} else {
		c.timers[id] = t
	}
	c.mu.Unlock()
}

func (c *changes) find(id string) *changeRecord {
	for _, r := range c.load() {
		if r.ID == id {
			return r
		}
	}
	return nil
}

// recoverAll runs once after a start: a change caught mid-apply is rolled
// back, and one waiting for its deadline carries on waiting.
func (c *changes) recoverAll(e sysEnv) {
	c.recovered.Do(func() {
		for _, r := range c.load() {
			switch {
			case r.State == changeApplying:
				c.settleRevert(e, r, "the agent stopped while this was being applied, so it was rolled back", changeFailed)
			case r.State == changeReverting:
				why, final := r.Why, r.Final
				if why == "" {
					why = "the agent stopped while this was being rolled back, so it was rolled back again"
				}
				if final == "" {
					final = changeReverted
				}
				c.settleRevert(e, r, why, final)
			case r.State == changePending && time.Now().After(r.Deadline):
				c.settleRevert(e, r, "it was not confirmed before the agent restarted, so it was rolled back", changeReverted)
			case r.State == changePending:
				c.watch(e, r)
			}
		}
	})
}

// plan works out a change.
func (c *changes) plan(ctx context.Context, e sysEnv, ch *pb.SystemChange) (*pb.SystemChangePlan, error) {
	a, err := applierFor(ch.GetKind())
	if err != nil {
		return nil, err
	}
	return a.plan(ctx, e, ch)
}

// apply makes a change and leaves it waiting for confirmation.
func (c *changes) apply(ctx context.Context, e sysEnv, ch *pb.SystemChange, confirmSecs int) (*pb.SystemChangeStatus, error) {
	c.recoverAll(e)
	a, err := applierFor(ch.GetKind())
	if err != nil {
		return nil, err
	}
	plan, err := a.plan(ctx, e, ch)
	if err != nil {
		return nil, err
	}
	if plan.Refused != "" {
		return nil, status.Error(codes.FailedPrecondition, plan.Refused)
	}
	switch {
	case confirmSecs == 0:
		confirmSecs = defaultConfirmSecs
	case confirmSecs < minConfirmSecs || confirmSecs > maxConfirmSecs:
		return nil, status.Errorf(codes.InvalidArgument, "confirm_seconds must be between %d and %d", minConfirmSecs, maxConfirmSecs)
	}
	if err := ensureJobDir(c.dir); err != nil {
		return nil, status.Errorf(codes.Internal, "cannot keep a record to roll back from: %v", err)
	}
	if msg := packageWorkBusy(e); msg != "" {
		return nil, status.Errorf(codes.FailedPrecondition, "%s; wait for it to finish before changing settings", msg)
	}
	// Checking for another change and recording this one happen together, and not while a disk is being formatted
	// or its partition table written: those take the same lock, then look for a change in flight.
	releaseDisk, busyDisk := diskWorkStart("a settings change")
	if busyDisk != "" {
		return nil, status.Errorf(codes.FailedPrecondition, "%s is running; wait for it to finish before changing settings", busyDisk)
	}
	c.mu.Lock()
	for _, r := range c.load() {
		if r.State == changeApplying || r.State == changePending || r.State == changeReverting {
			c.mu.Unlock()
			releaseDisk()
			return nil, status.Errorf(codes.FailedPrecondition, "another change (%s) is still waiting to be confirmed or rolled back", r.Summary)
		}
	}
	var idb [6]byte
	_, _ = rand.Read(idb[:])
	rec := &changeRecord{ID: fmt.Sprintf("%d-%s", time.Now().Unix(), hex.EncodeToString(idb[:])), Kind: ch.GetKind(), Scope: scopeOf(ch), Summary: plan.Summary, State: changeApplying, Started: time.Now(), Undo: []undoStep{}}
	if freshConnKind(rec.Kind) {
		rec.Conns = appendConn(rec.Conns, peerAddress(ctx))
	}
	c.prune(keepChanges - 1)
	c.save(rec)
	c.mu.Unlock()
	releaseDisk()

	s := &stepper{e: e, rec: rec, save: func() { c.mu.Lock(); c.save(rec); c.mu.Unlock() }}
	if err := a.apply(ctx, e, ch, s); err != nil {
		c.settleRevert(e, rec, "applying it failed ("+err.Error()+"), so it was rolled back", changeFailed)
		return nil, status.Errorf(codes.Internal, "%s", rec.Detail)
	}
	// Something that is not there is no use: check the change took, and that the node still works.
	if err := a.verify(ctx, e, ch); err != nil {
		c.settleRevert(e, rec, "it did not work ("+err.Error()+"), so it was rolled back", changeFailed)
		return nil, status.Errorf(codes.FailedPrecondition, "%s", rec.Detail)
	}
	c.mu.Lock()
	rec.State, rec.Deadline = changePending, time.Now().Add(time.Duration(confirmSecs)*time.Second)
	c.save(rec)
	c.mu.Unlock()
	c.watch(e, rec)
	return status2pb(rec), nil
}

// packageWorkBusy says why a settings change must wait: package work changes
// files, services and the network at the same time.
func packageWorkBusy(e sysEnv) string {
	agentJobs.recoverLatest(e)
	agentJobs.mu.Lock()
	msg := agentJobs.runningMessage()
	agentJobs.mu.Unlock()
	if msg != "" {
		return msg
	}
	if mgr := detectPackageManager(e.has); mgr != "" && packageManagerBusy(e, mgr) {
		return busyMessage
	}
	return ""
}

// inFlight says whether a change is being applied, waited on or rolled back.
func (c *changes) inFlight() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.inFlightLocked()
}

// inFlightLocked is inFlight for a caller that already holds c.mu.
func (c *changes) inFlightLocked() string {
	for _, r := range c.load() {
		if r.State == changeApplying || r.State == changePending || r.State == changeReverting {
			return "a settings change (" + r.Summary + ") is still waiting to be confirmed or rolled back"
		}
	}
	return ""
}

// confirm keeps a change: the node was reached after it, so it is safe.
func (c *changes) confirm(e sysEnv, id string) (*pb.SystemChangeStatus, error) {
	c.recoverAll(e)
	c.mu.Lock()
	defer c.mu.Unlock()
	rec := c.find(id)
	if rec == nil {
		return nil, status.Error(codes.NotFound, "no such change")
	}
	if rec.State == changeReverting {
		return nil, status.Error(codes.FailedPrecondition, "this change ran out of time and is being rolled back")
	}
	if rec.State != changePending {
		return nil, status.Errorf(codes.FailedPrecondition, "this change is %s, not waiting to be confirmed", rec.State)
	}
	if t := c.timers[id]; t != nil {
		t.Stop()
		delete(c.timers, id)
	}
	rec.State, rec.Finished = changeDone, time.Now()
	c.save(rec)
	return status2pb(rec), nil
}

// retryRollback runs the saved undo steps again for a change whose roll back
// ended without finishing, so a person can try once the cause (a service that
// was down, a link that was cut) has been put right. Only one change at a time.
func (c *changes) retryRollback(e sysEnv, id string) (*pb.SystemChangeStatus, error) {
	c.recoverAll(e)
	// One lock from the checks to the state change, so an apply cannot slip in beside the retry.
	c.mu.Lock()
	if busy := c.inFlightLocked(); busy != "" {
		c.mu.Unlock()
		return nil, status.Error(codes.FailedPrecondition, busy)
	}
	rec := c.find(id)
	if rec == nil {
		c.mu.Unlock()
		return nil, status.Error(codes.NotFound, "no such change")
	}
	if !rec.Stuck || (rec.State != changeFailed && rec.State != changeReverted) {
		c.mu.Unlock()
		return nil, status.Errorf(codes.FailedPrecondition, "this change is %s and its roll back did not fail, so there is nothing to try again", rec.State)
	}
	// Putting back an old value over a newer change would undo that change.
	for _, other := range c.load() {
		if other.ID != rec.ID && other.Started.After(rec.Started) && overlaps(rec, other) && holdsSetting(other) {
			c.mu.Unlock()
			return nil, status.Errorf(codes.FailedPrecondition, "a newer change (%s) on the same setting is %s; trying this roll back again would put the old value over it", other.Summary, other.State)
		}
	}
	why := "rolling back was tried again by request"
	rec.State, rec.Why, rec.Final = changeReverting, why, changeReverted
	rec.Since, rec.Tries, rec.Stuck, rec.Finished = time.Now(), 0, false, time.Time{}
	rec.Detail = why
	c.save(rec)
	st := status2pb(rec)
	started := !c.closed
	if started {
		c.bg.Add(1)
	}
	c.mu.Unlock()
	if started {
		go func() {
			defer c.bg.Done()
			c.settleRevert(e, rec, why, changeReverted)
		}()
	}
	return st, nil
}

// holdsSetting says whether a change is, or may still be, what the node runs on.
func holdsSetting(r *changeRecord) bool {
	switch r.State {
	case changeApplying, changePending, changeDone, changeReverting:
		return true
	}
	return r.Stuck // a roll back that did not finish may have left it in place
}

// overlaps says whether two changes touch the same setting: the same kind and
// scope (the interface of a network change, the mount point of a mount), or a
// file they both wrote. A mount's roll back also counts any change that wrote
// /etc/fstab.
func overlaps(a, b *changeRecord) bool {
	if a.Kind == b.Kind && a.Scope == b.Scope {
		return true
	}
	if d := netDevice(a); d != "" && d == netDevice(b) {
		return true // a Wi-Fi join and an address change are both about the same device
	}
	pa, pb := undoPaths(a), undoPaths(b)
	for p := range pa {
		if pb[p] {
			return true
		}
	}
	return a.Kind == changeKindMount && pb[fstabPath] || b.Kind == changeKindMount && pa[fstabPath]
}

// netDevice is the interface a network or Wi-Fi change is about, or empty for any other change.
func netDevice(r *changeRecord) string {
	switch r.Kind {
	case changeKindNetwork:
		return r.Scope
	case changeKindWifi:
		return strings.TrimPrefix(r.Scope, changeKindWifi+":")
	}
	return ""
}

func undoPaths(r *changeRecord) map[string]bool {
	m := map[string]bool{}
	for _, u := range r.Undo {
		if (u.Op == "file" || u.Op == "link" || u.Op == "keyfile") && u.Path != "" {
			m[u.Path] = true
		}
	}
	return m
}

// get reports one change, or the latest.
func (c *changes) get(e sysEnv, id string) (*pb.SystemChangeStatus, error) {
	c.recoverAll(e)
	c.mu.Lock()
	defer c.mu.Unlock()
	if id != "" {
		if r := c.find(id); r != nil {
			return status2pb(r), nil
		}
		return nil, status.Error(codes.NotFound, "no such change")
	}
	if recs := c.load(); len(recs) > 0 {
		return status2pb(recs[0]), nil
	}
	return nil, status.Error(codes.NotFound, "no change has been made on this node")
}

// PlanSystemChange shows what a change would do, changing nothing.
func (s *AgentService) PlanSystemChange(ctx context.Context, req *pb.SystemChange) (*pb.SystemChangePlan, error) {
	return agentChanges.plan(ctx, realSysEnv(), req)
}

// ApplySystemChange applies a change and leaves it to be confirmed.
func (s *AgentService) ApplySystemChange(ctx context.Context, req *pb.ApplySystemChangeRequest) (*pb.SystemChangeStatus, error) {
	return agentChanges.apply(ctx, realSysEnv(), req.GetChange(), int(req.GetConfirmSeconds()))
}

// ConfirmSystemChange keeps an applied change.
func (s *AgentService) ConfirmSystemChange(ctx context.Context, req *pb.ConfirmSystemChangeRequest) (*pb.SystemChangeStatus, error) {
	return agentChanges.confirmFrom(ctx, realSysEnv(), req.GetChangeId())
}

// RetrySystemChangeRollback runs a stuck change's roll back again.
func (s *AgentService) RetrySystemChangeRollback(_ context.Context, req *pb.ConfirmSystemChangeRequest) (*pb.SystemChangeStatus, error) {
	return agentChanges.retryRollback(realSysEnv(), req.GetChangeId())
}

// GetSystemChange reports a change, or the latest.
func (s *AgentService) GetSystemChange(ctx context.Context, req *pb.GetSystemChangeRequest) (*pb.SystemChangeStatus, error) {
	return agentChanges.getFrom(ctx, realSysEnv(), req.GetChangeId())
}

// StartChangeRecovery rolls back changes a restart interrupted. It is called as the agent starts.
func StartChangeRecovery() {
	go agentChanges.recoverAll(realSysEnv())
}

// scopeOf names what a change is about beyond its kind.
func scopeOf(ch *pb.SystemChange) string {
	switch ch.GetKind() {
	case changeKindNetwork:
		return ch.GetInterface()
	case changeKindMount:
		return ch.GetMountpoint()
	case changeKindFirewall:
		return changeKindFirewall
	case changeKindSSH:
		return changeKindSSH
	case changeKindSecurity:
		return changeKindSecurity
	case changeKindSysctl:
		return changeKindSysctl + ":" + ch.GetSysctlKey()
	case changeKindWifi:
		return changeKindWifi + ":" + ch.GetInterface()
	case changeKindAccount:
		return changeKindAccount + ":" + ch.GetAccountName()
	case changeKindHosts:
		return changeKindHosts
	case changeKindSwap:
		return changeKindSwap
	case changeKindLocale:
		return changeKindLocale
	case changeKindModule:
		return changeKindModule + ":" + moduleKey(ch.GetModuleName())
	case changeKindCertificate:
		return changeKindCertificate
	case changeKindMac:
		if isSelinuxAction(ch.GetMacAction()) {
			return changeKindMac + ":selinux:" + ch.GetMacName()
		}
		return changeKindMac + ":" + ch.GetMacName()
	case changeKindFirmware:
		return changeKindFirmware
	case changeKindCPU:
		return changeKindCPU
	case changeKindJournald:
		return changeKindJournald
	case changeKindRoute:
		return ch.GetRouteDev()
	case changeKindSmart:
		return changeKindSmart + ":" + ch.GetSmartDev()
	case changeKindWatchdog:
		return changeKindWatchdog
	case changeKindFile:
		return changeKindFile + ":" + ch.GetFilePath()
	}
	return ""
}

// appendConn remembers a connection (its address and port) once.
func appendConn(conns []string, addr string) []string {
	if addr == "" {
		return conns
	}
	for _, c := range conns {
		if c == addr {
			return conns
		}
	}
	return append(conns, addr)
}

// getFrom reports a change. A firewall change that is waiting remembers who
// asked: a connection that was used before the change was confirmed may have
// survived a rule that blocks new ones, so it is not allowed to confirm.
func (c *changes) getFrom(ctx context.Context, e sysEnv, id string) (*pb.SystemChangeStatus, error) {
	st, err := c.get(e, id)
	if err == nil && freshConnKind(st.Kind) && st.State == changePending {
		c.mu.Lock()
		if rec := c.find(st.ChangeId); rec != nil && rec.State == changePending {
			n := len(rec.Conns)
			rec.Conns = appendConn(rec.Conns, peerAddress(ctx))
			if len(rec.Conns) != n {
				c.save(rec)
			}
		}
		c.mu.Unlock()
	}
	return st, err
}

// confirmFrom keeps a change. A firewall change must be confirmed over a
// connection that was opened after the rules changed, because proving that new
// connections work is the point of confirming it.
func (c *changes) confirmFrom(ctx context.Context, e sysEnv, id string) (*pb.SystemChangeStatus, error) {
	c.recoverAll(e)
	c.mu.Lock()
	rec := c.find(id)
	if rec != nil && freshConnKind(rec.Kind) && rec.State == changePending {
		addr := peerAddress(ctx)
		if addr == "" {
			c.mu.Unlock()
			return nil, status.Error(codes.FailedPrecondition, "a firewall change is confirmed from a new connection, and this one cannot be identified")
		}
		for _, used := range rec.Conns {
			if used == addr {
				c.mu.Unlock()
				return nil, status.Error(codes.FailedPrecondition, "a firewall change is confirmed from a new connection: this connection was already open while the change waited, and it may have survived a rule that blocks new ones")
			}
		}
	}
	c.mu.Unlock()
	return c.confirm(e, id)
}

// freshConnKind says whether a change is confirmed only from a connection opened after it was applied: a rule
// or a port change can leave an old connection working while new ones are refused.
func freshConnKind(kind string) bool { return kind == changeKindFirewall || kind == changeKindSSH }
