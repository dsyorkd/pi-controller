package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path"
	"regexp"
	"strings"
	"syscall"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// The file editor saves one whole text file as a system change: the old text is journaled so the change can be
// rolled back, the owner, group and permissions are kept, and a file that can stop the node or lock the person out
// needs the warning acknowledged and a syntax check by the node's own tool. It never deletes, renames or changes
// permissions, and it never touches the places the browser hides.

const fileActionWrite = "write"

var reSHA256 = regexp.MustCompile(`^[0-9a-f]{64}$`)

// fileChange is the file editor's change kind.
type fileChange struct{}

// fileWrite is a cleaned save request.
type fileWrite struct {
	path    string
	text    string
	baseSum string
}

func cleanFileWrite(c *pb.SystemChange) (fileWrite, error) {
	var w fileWrite
	if c.GetFileAction() != fileActionWrite {
		return w, status.Error(codes.InvalidArgument, `the action must be "write"`)
	}
	p, err := cleanFilePath(c.GetFilePath())
	if err != nil {
		return w, err
	}
	w.path, w.text = p, c.GetFileContent()
	if why := fileText([]byte(w.text)); why != "" {
		return w, status.Error(codes.InvalidArgument, "the new text is "+why)
	}
	if b := c.GetFileBaseSha256(); b != "" && !reSHA256.MatchString(b) {
		return w, status.Error(codes.InvalidArgument, "the base checksum is not a SHA-256")
	}
	w.baseSum = c.GetFileBaseSha256()
	return w, nil
}

// fileState is what the node holds now at the path, and whether the save is allowed.
type fileState struct {
	resolved string // the path with the folders in front of the last name resolved
	exists   bool
	old      []byte
	mode     os.FileMode
	uid, gid uint32
	sum      string // SHA-256 of the old text
	critical bool
	refused  string
}

func sumOf(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// fileLoad looks at the file as it is now and applies every refusal that does not depend on a tool.
func fileLoad(e sysEnv, w fileWrite) fileState {
	var st fileState
	resolved, err := fileReal(e, w.path)
	if err != nil {
		st.refused = "the folder does not exist or leads outside this node's file system"
		return st
	}
	st.resolved = resolved
	if _, perr := cleanFilePath(resolved); perr != nil {
		st.refused = w.path + " leads into a place that is not edited here"
		return st
	}
	if why := bindRefusal(e, resolved); why != "" {
		st.refused = why
		return st
	}
	st.critical = fileCritical(resolved)
	full := e.fs.path(resolved)
	fi, err := os.Lstat(full)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return fileLoadNew(e, w, st)
	case err != nil:
		st.refused = "the file could not be looked at: " + err.Error()
		return st
	}
	if st.refused = fileEditRefusal(resolved, fi, []byte(w.text)); st.refused != "" {
		return st
	}
	if sys, ok := fi.Sys().(*syscall.Stat_t); ok {
		if sys.Nlink > 1 {
			st.refused = "the file has more than one hard link, so it is not edited here"
			return st
		}
		st.uid, st.gid = sys.Uid, sys.Gid
	}
	if name := fileExtraAttr(full); name != "" {
		st.refused = "the file has an access list or extended attribute (" + name + ") that saving would drop, so it is not edited here"
		return st
	}
	old, err := readText(e, resolved)
	if err != nil {
		st.refused = "the file could not be read: " + err.Error()
		return st
	}
	if why := fileText(old); why != "" {
		st.refused = "the file is " + why
		return st
	}
	st.exists, st.old, st.mode, st.sum = true, old, fi.Mode().Perm(), sumOf(old)
	switch {
	case w.baseSum == "":
		st.refused = "the file already exists: open it again to edit it"
	case w.baseSum != st.sum:
		st.refused = "the file has changed since it was opened: open it again, so nothing written by someone else is lost"
	case st.sum == sumOf([]byte(w.text)):
		st.refused = "the text is the same as the file's"
	}
	return st
}

// fileLoadNew checks that a file that does not exist yet can be made.
func fileLoadNew(e sysEnv, w fileWrite, st fileState) fileState {
	dir, err := os.Lstat(e.fs.path(path.Dir(st.resolved)))
	switch {
	case w.baseSum != "":
		st.refused = "the file is gone: it was removed after it was opened"
	case err != nil || !dir.IsDir():
		st.refused = "the folder does not exist, and folders are not made from here"
	default:
		st.refused = fileEditRefusal(st.resolved, nil, []byte(w.text))
	}
	st.mode = 0o644
	if strings.HasPrefix(st.resolved, "/etc/sudoers.d/") {
		st.mode = 0o440
	}
	return st
}

// fileChecker is the node's own tool that checks the syntax of a kind of file that can lock the person out.
type fileChecker struct {
	tool string
	argv func(tmp string) []string
	what string
}

func fileCheckerFor(p string) *fileChecker {
	switch {
	case p == "/etc/sudoers" || strings.HasPrefix(p, "/etc/sudoers.d/"):
		return &fileChecker{"visudo", func(t string) []string { return []string{"visudo", "-c", "-f", t} }, "sudoers"}
	case p == "/etc/ssh/sshd_config" || strings.HasPrefix(p, "/etc/ssh/sshd_config.d/"):
		return &fileChecker{"sshd", func(t string) []string { return []string{"sshd", "-t", "-f", t} }, "sshd"}
	case p == "/etc/fstab":
		return &fileChecker{"findmnt", func(t string) []string { return []string{"findmnt", "--verify", "--tab-file", t} }, "fstab"}
	}
	return nil
}

// fileSyntax runs the checker on the new text. It returns why the text must not be saved, or "".
func fileSyntax(ctx context.Context, e sysEnv, p, text string) string {
	ck := fileCheckerFor(p)
	if ck == nil {
		return ""
	}
	if !e.has(ck.tool) {
		return fmt.Sprintf("%s is not installed, so this %s file cannot be checked before it is saved, and it is not saved from here", ck.tool, ck.what)
	}
	tmp, err := os.CreateTemp("", "pictl-check-*")
	if err != nil {
		return "the text could not be put aside to be checked: " + err.Error()
	}
	defer os.Remove(tmp.Name())
	if _, err = tmp.WriteString(text); err == nil {
		err = tmp.Close()
	}
	if err != nil {
		return "the text could not be put aside to be checked: " + err.Error()
	}
	argv := ck.argv(tmp.Name())
	out, err := e.run(ctx, argv[0], argv[1:]...)
	// findmnt exits with 64 when it only has warnings.
	if err != nil && !(ck.tool == "findmnt" && exitCode(err) == 64) {
		return fmt.Sprintf("%s says the new text is not valid: %s", ck.tool, firstLine(string(out), err))
	}
	return ""
}

func (fileChange) plan(ctx context.Context, e sysEnv, c *pb.SystemChange) (*pb.SystemChangePlan, error) {
	w, err := cleanFileWrite(c)
	if err != nil {
		return nil, err
	}
	st := fileLoad(e, w)
	p := &pb.SystemChangePlan{Summary: "Save " + w.path}
	if st.exists {
		p.Before = fmt.Sprintf("%s, %d bytes, checksum %s", w.path, len(st.old), st.sum[:12])
	} else {
		p.Before = w.path + " does not exist"
	}
	p.After = fmt.Sprintf("%s holds the new text, %d bytes, checksum %s", w.path, len(w.text), sumOf([]byte(w.text))[:12])
	p.Refused = st.refused
	if p.Refused == "" && st.critical {
		p.Refused = fileSyntax(ctx, e, st.resolved, w.text)
	}
	p.Steps = []string{"keep the old text of " + w.path + " so the change can be rolled back", "write the new text beside the file and rename it into place", "keep the owner, group and permissions"}
	p.Warnings = []string{"Saving a file restarts nothing. The program that reads it sees the new text the next time it reads the file."}
	if st.critical && p.Refused == "" {
		p.NeedsAck = true
		p.Warnings = append(p.Warnings, "A mistake in "+w.path+" can stop the node from starting or lock everyone out of it.")
		if ck := fileCheckerFor(st.resolved); ck != nil {
			p.Warnings = append(p.Warnings, "The node's own "+ck.tool+" checked the new text and found no error.")
		} else {
			p.Warnings = append(p.Warnings, "Nothing on the node can check this file's syntax before it is saved.")
		}
		if !c.GetAckRisk() {
			p.Warnings = append(p.Warnings, "Read the warnings above and tick the box to go on.")
		}
	}
	return p, nil
}

func (fileChange) apply(ctx context.Context, e sysEnv, c *pb.SystemChange, s *stepper) error {
	w, err := cleanFileWrite(c)
	if err != nil {
		return err
	}
	st := fileLoad(e, w)
	if st.refused != "" {
		return errors.New(st.refused)
	}
	if st.critical {
		if !c.GetAckRisk() {
			return errors.New("the warning for this file was not acknowledged")
		}
		if why := fileSyntax(ctx, e, st.resolved, w.text); why != "" {
			return errors.New(why)
		}
	}
	if err := s.writeFileOwned(st.resolved, []byte(w.text), st.mode, st.exists, st.uid, st.gid); err != nil {
		return err
	}
	if !st.exists && e.has("restorecon") {
		// A new file gets the label its place expects. Best effort: a node without SELinux labels does not undo a
		// saved file. An existing file got its old label back inside writeFileOwned.
		_, _ = e.run(ctx, "restorecon", "-F", e.fs.path(st.resolved))
	}
	return nil
}

func (fileChange) verify(ctx context.Context, e sysEnv, c *pb.SystemChange) error {
	w, err := cleanFileWrite(c)
	if err != nil {
		return err
	}
	resolved, err := fileReal(e, w.path)
	if err != nil {
		return err
	}
	got, err := readText(e, resolved)
	if err != nil {
		return fmt.Errorf("%s could not be read back: %w", w.path, err)
	}
	if string(got) != w.text {
		return fmt.Errorf("%s does not hold the new text", w.path)
	}
	if fileCritical(resolved) {
		if why := fileSyntax(ctx, e, resolved, string(got)); why != "" {
			return errors.New(why)
		}
	}
	return nil
}

// writeFileOwned replaces (or makes) a file the way the editor saves it: the old text, mode and owner are
// journaled before anything is written, so a roll back puts all three back. A new file is owned by whoever the
// agent runs as and its undo removes it.
func (s *stepper) writeFileOwned(p string, data []byte, mode os.FileMode, existed bool, uid, gid uint32) error {
	full := s.e.fs.path(p)
	step := undoStep{Op: "file", Path: p, Absent: !existed, WroteData: append([]byte{}, data...)}
	if existed {
		old, err := os.ReadFile(full)
		if err != nil {
			return err
		}
		step.Content, step.Mode, step.Uid, step.Gid, step.Chown = old, uint32(mode), uid, gid, true
		step.Label = readLabel(full)
	}
	s.rec.Undo = append(s.rec.Undo, step)
	s.save()
	if err := atomicWriteOwned(full, data, mode, existed, int(uid), int(gid)); err != nil {
		return err
	}
	if step.Label != "" {
		// The new file is a new inode with the default label: put the old one back, so a label set on purpose stays.
		if err := syscall.Setxattr(full, selinuxAttr, []byte(step.Label), 0); err != nil {
			return fmt.Errorf("the SELinux label of %s could not be kept: %w", p, err)
		}
	}
	return nil
}

const selinuxAttr = "security.selinux"

// readLabel is the SELinux label of a file, or "" when it has none or the file system has no labels.
func readLabel(full string) string {
	buf := make([]byte, 256)
	n, err := syscall.Getxattr(full, selinuxAttr, buf)
	if err != nil || n <= 0 {
		return ""
	}
	return strings.TrimRight(string(buf[:n]), "\x00")
}

// putBackLabel gives a file put back by a roll back the label it had. Only when none was saved is restorecon
// used, because it would reset a label someone set on purpose. It returns a note when it could not.
func putBackLabel(ctx context.Context, e sysEnv, full string, u undoStep) string {
	if u.Label != "" {
		if err := syscall.Setxattr(full, selinuxAttr, []byte(u.Label), 0); err != nil {
			return fmt.Sprintf("%s was put back, but its SELinux label could not be set: %v", u.Path, err)
		}
		return ""
	}
	if e.has("restorecon") {
		if out, err := e.run(ctx, "restorecon", "-F", full); err != nil {
			return fmt.Sprintf("%s was put back, but restorecon could not set its SELinux label: %s", u.Path, firstLine(string(out), err))
		}
	}
	return ""
}

// fileExtraAttr is the name of an extended attribute (an ACL, a capability, a user attribute) that a save would lose,
// or "". The SELinux label is not one: it is set again after the save.
func fileExtraAttr(full string) string {
	n, err := syscall.Listxattr(full, nil)
	if err != nil || n <= 0 {
		return "" // not supported on this file system, or none
	}
	buf := make([]byte, n)
	if n, err = syscall.Listxattr(full, buf); err != nil {
		return ""
	}
	for _, name := range strings.Split(strings.TrimRight(string(buf[:n]), "\x00"), "\x00") {
		if name != "" && name != "security.selinux" {
			return name
		}
	}
	return ""
}
