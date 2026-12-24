package agent

import (
	"bytes"
	"context"
	"crypto/rsa"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"golang.org/x/crypto/ssh"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// Authorized keys: add or remove one public key for one account. Only public keys are accepted, never shown
// back as anything but a fingerprint, and the file is reached one folder at a time without following links,
// so an account cannot point its own .ssh at another place and have this agent write there.

const (
	sshKeyAdd    = "add_key"
	sshKeyRemove = "remove_key"
	maxKeyLine   = 8192
	sshKeyFile   = "authorized_keys"
	keyDirName   = ".ssh"
)

var fingerprintRe = regexp.MustCompile(`^SHA256:[A-Za-z0-9+/]{43}$`)

// parseNewKey accepts one plain public key line. A private key, key options, a certificate, an old DSA key or a
// short RSA key is refused, and the text of a refused line is never repeated back.
func parseNewKey(line string) (ssh.PublicKey, string, error) {
	line = strings.TrimSpace(line)
	if line == "" {
		return nil, "", status.Error(codes.InvalidArgument, "no key was given")
	}
	if len(line) > maxKeyLine || strings.ContainsAny(line, "\r\n\x00") {
		return nil, "", status.Error(codes.InvalidArgument, "give one key on one line")
	}
	if strings.HasPrefix(line, "-----") || strings.Contains(line, "PRIVATE KEY") {
		return nil, "", status.Error(codes.InvalidArgument, "that looks like a private key. A private key must never be pasted here: give the public key (the .pub file)")
	}
	pub, comment, opts, _, err := ssh.ParseAuthorizedKey([]byte(line))
	if err != nil {
		return nil, "", status.Error(codes.InvalidArgument, "that is not a public key line (it should start with ssh-ed25519, ssh-rsa or ecdsa-sha2-)")
	}
	if len(opts) > 0 {
		return nil, "", status.Error(codes.InvalidArgument, "keys with options (a forced command, a source limit) are not added from here")
	}
	t := pub.Type()
	if strings.Contains(t, "-cert-v01@openssh.com") {
		return nil, "", status.Error(codes.InvalidArgument, "a certificate is not a key; add the key it was made for")
	}
	if t == ssh.KeyAlgoDSA {
		return nil, "", status.Error(codes.InvalidArgument, "ssh-dss keys are too weak and current sshd ignores them")
	}
	if t == ssh.KeyAlgoRSA {
		if ck, ok := pub.(ssh.CryptoPublicKey); ok {
			if rk, ok := ck.CryptoPublicKey().(*rsa.PublicKey); ok && rk.N.BitLen() < 2048 {
				return nil, "", status.Error(codes.InvalidArgument, "RSA keys shorter than 2048 bits are too weak")
			}
		}
	}
	var b strings.Builder
	for _, r := range comment {
		if r >= 0x20 && r != 0x7f {
			b.WriteRune(r)
		}
	}
	return pub, clip(strings.TrimSpace(b.String()), 100), nil
}

func keyLine(pub ssh.PublicKey, comment string) string {
	l := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub)))
	if comment != "" {
		l += " " + comment
	}
	return l
}

// openKeyDir reaches the account's .ssh folder: the home may be a link an administrator made, nothing below it
// may be. With create it makes the folder (0700, owned by the account) when it is missing.
func openKeyDir(e sysEnv, u passwdEntry, create bool) (fd int, created bool, err error) {
	uid, gid, err := ownerIDs(u.uid, u.gid)
	if err != nil {
		return -1, false, err
	}
	hfd, err := unix.Open(e.fs.path(u.home), sshOpenDir&^unix.O_NOFOLLOW, 0)
	if err != nil {
		return -1, false, err
	}
	defer unix.Close(hfd)
	d, err := unix.Openat(hfd, keyDirName, sshOpenDir, 0)
	if errors.Is(err, unix.ENOENT) && create {
		if err := unix.Mkdirat(hfd, keyDirName, 0o700); err != nil {
			return -1, false, err
		}
		created = true
		if d, err = unix.Openat(hfd, keyDirName, sshOpenDir, 0); err != nil {
			return -1, created, err
		}
		if err := unix.Fchown(d, uid, gid); err != nil {
			_ = unix.Close(d)
			return -1, created, err
		}
		var mst unix.Stat_t
		if err := unix.Fstat(d, &mst); err != nil || int(mst.Uid) != uid || int(mst.Gid) != gid {
			_ = unix.Close(d)
			return -1, created, fmt.Errorf("the new .ssh folder did not end up owned by the account")
		}
		if err := unix.Fchmod(d, 0o700); err != nil {
			_ = unix.Close(d)
			return -1, created, err
		}
	}
	if err != nil {
		if err == unix.ELOOP || err == unix.ENOTDIR {
			return -1, false, errUnsafe
		}
		return -1, false, err
	}
	var st unix.Stat_t
	if err := unix.Fstat(d, &st); err != nil {
		_ = unix.Close(d)
		return -1, created, err
	}
	self := os.Getuid()
	if !(st.Uid == 0 || st.Uid == u.uid || int(st.Uid) == self && e.fs.root != "/") || st.Mode&0o022 != 0 {
		_ = unix.Close(d)
		return -1, created, errUnsafe
	}
	return d, created, nil
}

// readKeyFileAt reads the file in an open .ssh folder; exists is false when there is none.
func readKeyFileAt(dfd int) (data []byte, exists bool, err error) {
	ffd, err := unix.Openat(dfd, sshKeyFile, sshOpenFile, 0)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil, false, nil
		}
		return nil, false, errUnsafe // a link, or not readable
	}
	f := os.NewFile(uintptr(ffd), sshKeyFile)
	defer f.Close()
	var st unix.Stat_t
	if err := unix.Fstat(ffd, &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 {
		return nil, false, errUnsafe // not a plain file, or the same file is also reachable under another name
	}
	b, err := io.ReadAll(io.LimitReader(f, maxSSHKeyFile+1))
	if err != nil {
		return nil, true, err
	}
	if len(b) > maxSSHKeyFile {
		return nil, true, fmt.Errorf("the key file is longer than can be edited here")
	}
	return b, true, nil
}

// writeKeyFileAt replaces the file with a new one made in the same folder (0600, owned by the account).
func writeKeyFileAt(dfd int, u passwdEntry, data []byte) error {
	const tmp = ".authorized_keys.pi-new"
	uid, gid, err := ownerIDs(u.uid, u.gid)
	if err != nil {
		return err
	}
	_ = unix.Unlinkat(dfd, tmp, 0)
	fd, err := unix.Openat(dfd, tmp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(fd), tmp)
	fail := func(err error) error {
		_ = f.Close()
		_ = unix.Unlinkat(dfd, tmp, 0)
		return err
	}
	if err := unix.Fchown(fd, uid, gid); err != nil {
		return fail(err)
	}
	var wst unix.Stat_t
	if err := unix.Fstat(fd, &wst); err != nil || int(wst.Uid) != uid || int(wst.Gid) != gid {
		return fail(fmt.Errorf("the new key file did not end up owned by the account"))
	}
	if err := unix.Fchmod(fd, 0o600); err != nil {
		return fail(err)
	}
	if _, err := f.Write(data); err != nil {
		return fail(err)
	}
	if err := f.Sync(); err != nil {
		return fail(err)
	}
	if err := f.Close(); err != nil {
		_ = unix.Unlinkat(dfd, tmp, 0)
		return err
	}
	if err := unix.Renameat(dfd, tmp, dfd, sshKeyFile); err != nil {
		_ = unix.Unlinkat(dfd, tmp, 0)
		return err
	}
	return nil
}

// revertKeyFile puts a key file back as it was. A file that was changed after this change is left alone.
func revertKeyFile(e sysEnv, u undoStep) (note string, err error) {
	pe := passwdEntry{home: u.Home, uid: u.Uid, gid: u.Gid}
	dfd, _, err := openKeyDir(e, pe, !u.Absent)
	if err != nil {
		if u.Absent && (errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR)) {
			return "", nil // the folder is gone, and so is the file
		}
		return "", fmt.Errorf("%s: %w", u.Path, err)
	}
	defer unix.Close(dfd)
	cur, exists, err := readKeyFileAt(dfd)
	if err != nil {
		return "", fmt.Errorf("%s: %w", u.Path, err)
	}
	if exists && u.WroteData != nil && !bytes.Equal(cur, u.WroteData) && (u.Absent || !bytes.Equal(cur, u.Content)) {
		return u.Path + " was edited after this change, so it was left as it is", nil
	}
	if u.Absent {
		if err := unix.Unlinkat(dfd, sshKeyFile, 0); err != nil && !errors.Is(err, unix.ENOENT) {
			return "", err
		}
		if u.Made {
			// The folder this change made goes too, unless something else has been put in it.
			if hfd, err := unix.Open(e.fs.path(u.Home), sshOpenDir&^unix.O_NOFOLLOW, 0); err == nil {
				_ = unix.Unlinkat(hfd, keyDirName, unix.AT_REMOVEDIR)
				_ = unix.Close(hfd)
			}
		}
		return "", nil
	}
	if exists && bytes.Equal(cur, u.Content) {
		return "", nil
	}
	return "", writeKeyFileAt(dfd, pe, u.Content)
}

type keyPlan struct {
	plan    *pb.SystemChangePlan
	user    passwdEntry
	path    string
	old     []byte
	exists  bool
	noDir   bool
	selinux bool
	data    []byte
	fp      string
}

// planKeys works out a key change and refuses what it cannot be sure about.
func planKeys(ctx context.Context, e sysEnv, w sshWanted) *keyPlan {
	kp := &keyPlan{plan: &pb.SystemChangePlan{}}
	p := kp.plan
	refuse := func(format string, a ...any) *keyPlan {
		p.Refused = fmt.Sprintf(format, a...)
		return kp
	}
	var pub ssh.PublicKey
	var comment string
	if w.action == sshKeyAdd {
		var err error
		if pub, comment, err = parseNewKey(w.key); err != nil {
			return refuse("%s", status.Convert(err).Message())
		}
		kp.fp = ssh.FingerprintSHA256(pub)
	} else {
		kp.fp = w.fingerprint
	}
	p.Summary = map[string]string{sshKeyAdd: "Add key " + kp.fp + " for " + w.user, sshKeyRemove: "Remove key " + kp.fp + " from " + w.user}[w.action]
	if sshdBinary(e) == "" {
		return refuse("no SSH server is installed on this node")
	}
	r := collectSSH(ctx, e)
	if !r.SettingsKnown {
		return refuse("sshd would not say what it does (it needs root and a readable configuration), so who can log in cannot be checked")
	}
	var su *pb.SSHUser
	for _, x := range r.Users {
		if x.Name == w.user {
			su = x
		}
	}
	for _, x := range readPasswd(e) {
		if x.name == w.user && loginShell(x.shell) {
			kp.user = x
		}
	}
	for _, x := range readPasswd(e) {
		if x.name == w.user && loginShell(x.shell) && x.uid != 0 && (x.uid < 1000 || x.uid >= 60000) {
			return refuse("%s is a system account (user id %d), not a person's login, so keys are not added or removed for it here", w.user, x.uid)
		}
	}
	if su == nil || kp.user.name == "" {
		return refuse("%s is not an account with a login shell on this node", w.user)
	}
	if _, _, err := ownerIDs(kp.user.uid, kp.user.gid); err != nil {
		return refuse("%s: %v", w.user, err)
	}
	if kp.user.home == "" || !filepath.IsAbs(kp.user.home) || filepath.Clean(kp.user.home) == "/" {
		return refuse("%s has no home folder of its own", w.user)
	}
	if fs := onNetworkFS(e, kp.user.home); fs != "" {
		return refuse("the home folder of %s is on a network or FUSE filesystem (%s), so its keys are not touched", w.user, fs)
	}
	if fi, err := os.Stat(e.fs.path(kp.user.home)); err != nil || !fi.IsDir() {
		return refuse("the home folder of %s (%s) does not exist", w.user, kp.user.home)
	}
	kp.path = filepath.Join(kp.user.home, keyDirName, sshKeyFile)
	// sshd must read exactly this file for the change to mean anything.
	files := sshKeyFiles(sshSettingOf(r, "authorizedkeysfile"), kp.user)
	if len(files) == 0 || files[0] != kp.path {
		return refuse("sshd reads %q for %s, not %s, so this page does not edit it", strings.Join(files, " "), w.user, kp.path)
	}
	if kp.selinux = selinuxOn(e); kp.selinux && !e.has("restorecon") {
		return refuse("SELinux is on and restorecon is not installed, so a new .ssh folder could not be labelled for sshd")
	}
	dfd, _, err := openKeyDir(e, kp.user, false)
	switch {
	case err == nil:
		defer unix.Close(dfd)
		var rerr error
		kp.old, kp.exists, rerr = readKeyFileAt(dfd)
		if rerr != nil {
			return refuse("%s cannot be read safely (%v): it may be a link or not a regular file", kp.path, rerr)
		}
	case errors.Is(err, unix.ENOENT):
		kp.noDir = true // no .ssh folder yet: it is made with the key
	case errors.Is(err, errUnsafe):
		return refuse("%s is a link, belongs to someone else or can be written by others, so sshd would ignore it and this page does not write there", filepath.Join(kp.user.home, keyDirName))
	default:
		return refuse("the .ssh folder of %s could not be opened: %v", w.user, err)
	}
	lines := strings.Split(strings.TrimRight(string(kp.old), "\n"), "\n")
	if len(kp.old) == 0 {
		lines = nil
	}
	var kept []string
	removed := 0
	for _, l := range lines {
		t := strings.TrimSpace(l)
		if t != "" && !strings.HasPrefix(t, "#") {
			if k, _, _, _, err := ssh.ParseAuthorizedKey([]byte(t)); err == nil && ssh.FingerprintSHA256(k) == kp.fp {
				removed++
				continue
			}
		}
		kept = append(kept, l)
	}
	switch w.action {
	case sshKeyAdd:
		if removed > 0 {
			return refuse("that key is already there for %s", w.user)
		}
		kept = append(kept, keyLine(pub, comment))
		if !su.Allowed {
			p.Warnings = append(p.Warnings, "sshd's allow and deny lists do not let "+w.user+" in, so this key will not give it a login")
		}
		if su.Sudo {
			p.Warnings = append(p.Warnings, w.user+" can use sudo, so this key gives root-level access")
		}
		switch {
		case w.user == "root":
			rl := firstNonEmpty(su.RootLogin, sshSettingOf(r, "permitrootlogin"))
			if rl == "no" || rl == "" {
				p.Warnings = append(p.Warnings, "this key is for root, but sshd's PermitRootLogin is "+firstNonEmpty(rl, "unknown")+", so it will not give a login until that is changed. A key for root is full access to the node")
			} else {
				p.Warnings = append(p.Warnings, "this key is for root and PermitRootLogin is "+rl+", so the key gives a root login to the node")
			}
		}
	case sshKeyRemove:
		if removed == 0 {
			return refuse("no key with that fingerprint is in %s", kp.path)
		}
		for _, k := range su.Keys {
			if k.Fingerprint == kp.fp && k.File != "" && k.File != kp.path {
				return refuse("the same key is also in %s, which sshd reads too, so removing it from %s would not take the login away. Remove it there as well, or by hand", k.File, kp.path)
			}
		}
		if why := keyRemovalLocksOut(r, w.user, kp.fp); why != "" {
			return refuse("%s", why)
		}
	}
	kp.data = []byte(strings.Join(kept, "\n") + "\n")
	if len(kept) == 0 {
		kp.data = nil
	}
	if len(kp.data) > maxSSHKeyFile {
		return refuse("the key file would be longer than can be edited here")
	}
	p.Before = fmt.Sprintf("%d line(s) in %s", len(lines), kp.path)
	p.After = fmt.Sprintf("%d line(s)", len(kept))
	p.Steps = []string{"write " + kp.path + " (0600, owned by " + w.user + ", links are not followed)"}
	if w.action == sshKeyAdd && kp.noDir {
		p.Steps = append([]string{"make " + filepath.Join(kp.user.home, keyDirName) + " (0700, owned by " + w.user + ")"}, p.Steps...)
	}
	p.Steps = append(p.Steps, "sshd reads this file at each login, so no reload is needed")
	return kp
}

// keyRemovalLocksOut says why a removal is refused: it would leave nobody who can log in by key and use sudo,
// while passwords cannot be relied on. Anything sshd could not tell counts against the removal.
func keyRemovalLocksOut(r *pb.GetSSHResponse, user, fp string) string {
	before := sshWayIn(r, "", true)
	if len(before) == 0 {
		return "" // nobody depends on keys now, so this removal changes no way in
	}
	cp := &pb.GetSSHResponse{}
	for _, u := range r.Users {
		c := proto.Clone(u).(*pb.SSHUser)
		if u.Name == user {
			c.Keys = nil
			for _, k := range u.Keys {
				if k.Fingerprint != fp {
					c.Keys = append(c.Keys, k)
				}
			}
		}
		cp.Users = append(cp.Users, c)
	}
	if len(sshWayIn(cp, "", true)) > 0 {
		return ""
	}
	if !r.SettingsKnown {
		return "sshd would not say what it does, so it cannot be checked that someone can still log in"
	}
	for _, u := range r.Users {
		// The same test as the way-in check: a password only counts for an account that is not locked or expired
		// and whose sudo works without a password it lacks.
		if u.CanLogin && u.Allowed && u.Answered && u.PasswordAuth == "yes" && !u.AddressDependent && u.AccountState == "ok" && (u.SudoBasis == "nopasswd" || u.SudoBasis == "password") {
			return "" // a password still lets a user who can use sudo in
		}
	}
	return "this is the last working key of an account that can use sudo, and passwords do not let anyone in, so removing it could leave nobody able to log in. Add another key first"
}

func (kp *keyPlan) apply(e sysEnv, s *stepper) error {
	// The undo is on disk before anything is made; when the folder is new, the undo takes it away again.
	step := undoStep{Op: "keyfile", Path: kp.path, Home: kp.user.home, Uid: kp.user.uid, Gid: kp.user.gid, Absent: !kp.exists, Content: kp.old, Mode: 0o600, Made: kp.noDir, WroteData: append([]byte{}, kp.data...)}
	s.rec.Undo = append(s.rec.Undo, step)
	s.save()
	dfd, _, err := openKeyDir(e, kp.user, true)
	if err != nil {
		return fmt.Errorf("the .ssh folder of %s could not be opened safely: %w", kp.user.name, err)
	}
	defer unix.Close(dfd)
	if len(kp.data) == 0 {
		if err := unix.Unlinkat(dfd, sshKeyFile, 0); err != nil && !errors.Is(err, unix.ENOENT) {
			return err
		}
		return nil
	}
	if err := writeKeyFileAt(dfd, kp.user, kp.data); err != nil {
		return err
	}
	if kp.selinux && kp.noDir {
		// A folder made here gets the label of the home folder; sshd may only read one labelled ssh_home_t.
		if out, err := s.e.run(context.Background(), "restorecon", "-R", e.fs.path(filepath.Join(kp.user.home, keyDirName))); err != nil {
			return fmt.Errorf("restorecon: %w %s", err, firstLine(string(out), nil))
		}
	}
	return nil
}

func selinuxOn(e sysEnv) bool {
	_, err := os.Stat(e.fs.path("/sys/fs/selinux/enforce"))
	return err == nil
}

// verifyKeys reads the account again: the key is there (or gone), the files are still ones sshd accepts, and
// the way-in check still passes.
func verifyKeys(ctx context.Context, e sysEnv, w sshWanted, fp string) error {
	r := collectSSH(ctx, e)
	if !r.SettingsKnown {
		return fmt.Errorf("sshd would not say what it does afterwards")
	}
	var su *pb.SSHUser
	for _, u := range r.Users {
		if u.Name == w.user {
			su = u
		}
	}
	if su == nil {
		return fmt.Errorf("%s is no longer listed", w.user)
	}
	has := false
	for _, k := range su.Keys {
		has = has || k.Fingerprint == fp
	}
	if w.action == sshKeyAdd && !has {
		return fmt.Errorf("the key is not listed for %s afterwards", w.user)
	}
	if w.action == sshKeyRemove && has {
		return fmt.Errorf("the key is still listed for %s", w.user)
	}
	if w.action == sshKeyAdd {
		for _, warn := range su.Warnings {
			if strings.Contains(warn, "written by others") || strings.Contains(warn, "belongs to someone else") {
				return fmt.Errorf("sshd would ignore the key file: %s", warn)
			}
		}
	}
	return nil
}

func isKeyAction(a string) bool { return a == sshKeyAdd || a == sshKeyRemove }

// ownerIDs turns the ids read from /etc/passwd into the ints chown wants. An id above the largest int on this
// platform is not a real account; chown reads -1 as "leave unchanged", so it is refused here, before anything is written.
func ownerIDs(uid, gid uint32) (int, int, error) {
	if uid > math.MaxInt32 || gid > math.MaxInt32 {
		return 0, 0, fmt.Errorf("the account's user or group id is outside the range this node can set")
	}
	return int(uid), int(gid), nil
}
