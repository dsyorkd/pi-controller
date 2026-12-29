package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pb "github.com/dsyorkd/pi-controller/proto"
)

func saveReq(p, text, base string, ack bool) *pb.SystemChange {
	return &pb.SystemChange{Kind: "file", FileAction: "write", FilePath: p, FileContent: text, FileBaseSha256: base, AckRisk: ack}
}

func readBack(t *testing.T, ce *changeEnv, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(ce.fs.root, rel))
	require.NoError(t, err)
	return string(b)
}

func TestAFileIsSavedKeepsItsModeAndCanBeConfirmed(t *testing.T) {
	ce := newChangeEnv(t)
	writeFile(t, ce.fs.root, "srv/notes.txt", "hello\n")
	require.NoError(t, os.Chmod(filepath.Join(ce.fs.root, "srv/notes.txt"), 0o640))
	c := newChanges(t)
	ctx := context.Background()

	p, err := c.plan(ctx, ce.sysEnv, saveReq("/srv/notes.txt", "hello world\n", sumOf([]byte("hello\n")), false))
	require.NoError(t, err)
	assert.Empty(t, p.Refused)
	assert.False(t, p.NeedsAck)
	assert.Contains(t, strings.Join(p.Warnings, " "), "restarts nothing")
	assert.Equal(t, "hello\n", readBack(t, ce, "srv/notes.txt"), "a plan changes nothing")

	st, err := c.apply(ctx, ce.sysEnv, saveReq("/srv/notes.txt", "hello world\n", sumOf([]byte("hello\n")), false), 60)
	require.NoError(t, err)
	assert.Equal(t, "hello world\n", readBack(t, ce, "srv/notes.txt"))
	fi, err := os.Stat(filepath.Join(ce.fs.root, "srv/notes.txt"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o640), fi.Mode().Perm())
	done, err := c.confirm(ce.sysEnv, st.ChangeId)
	require.NoError(t, err)
	assert.Equal(t, changeDone, done.State)
}

func TestAnUnconfirmedSaveIsRolledBackWithItsTextModeAndOwner(t *testing.T) {
	ce := newChangeEnv(t)
	writeFile(t, ce.fs.root, "srv/notes.txt", "hello\n")
	full := filepath.Join(ce.fs.root, "srv/notes.txt")
	require.NoError(t, os.Chmod(full, 0o600))
	owner := os.Getuid()
	if os.Geteuid() == 0 {
		owner = 12345 // only root can give a file to somebody else
		require.NoError(t, os.Chown(full, owner, owner))
	}
	c := newChanges(t)
	st, err := c.apply(context.Background(), ce.sysEnv, saveReq("/srv/notes.txt", "changed\n", sumOf([]byte("hello\n")), false), 1)
	require.NoError(t, err)
	if os.Geteuid() == 0 {
		fi, _ := os.Stat(full)
		assert.Equal(t, uint32(owner), fi.Sys().(*syscall.Stat_t).Uid, "the saved file has the old owner")
	}
	require.Eventually(t, func() bool { g, _ := c.get(ce.sysEnv, st.ChangeId); return g != nil && g.State == changeReverted }, 5*time.Second, 20*time.Millisecond)
	assert.Equal(t, "hello\n", readBack(t, ce, "srv/notes.txt"))
	fi, err := os.Stat(full)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), fi.Mode().Perm())
	assert.Equal(t, uint32(owner), fi.Sys().(*syscall.Stat_t).Uid, "and the old owner is back")
}

func TestANewFileIsMadeAndRemovedAgainByARollBack(t *testing.T) {
	ce := newChangeEnv(t)
	writeFile(t, ce.fs.root, "srv/notes.txt", "x\n")
	c := newChanges(t)
	st, err := c.apply(context.Background(), ce.sysEnv, saveReq("/srv/new.conf", "a=1\n", "", false), 1)
	require.NoError(t, err)
	assert.Equal(t, "a=1\n", readBack(t, ce, "srv/new.conf"))
	require.Eventually(t, func() bool { g, _ := c.get(ce.sysEnv, st.ChangeId); return g != nil && g.State == changeReverted }, 5*time.Second, 20*time.Millisecond)
	_, err = os.Stat(filepath.Join(ce.fs.root, "srv/new.conf"))
	assert.True(t, errors.Is(err, os.ErrNotExist), "the file this change made is gone again")
}

func TestASaveIsRefusedWhenItCouldLoseOrHideSomething(t *testing.T) {
	ce := newChangeEnv(t)
	root := ce.fs.root
	writeFile(t, root, "etc/motd", "hello\n")
	writeFile(t, root, "etc/shadow", "root:x\n")
	writeFile(t, root, "etc/blob", "a\x00b")
	writeFile(t, root, "home/pi/.ssh/id_ed25519", "private")
	writeFile(t, root, "home/pi/.ssh/known_hosts", "h")
	writeFile(t, root, "etc/ssl/private/x.txt", "x")
	writeFile(t, root, "etc/twice", "a\n")
	require.NoError(t, os.Link(filepath.Join(root, "etc/twice"), filepath.Join(root, "etc/twice2")))
	require.NoError(t, os.Symlink("motd", filepath.Join(root, "etc/motd.link")))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "proc"), 0o755))
	hello := sumOf([]byte("hello\n"))
	for name, tc := range map[string]struct {
		req  *pb.SystemChange
		want string
	}{
		"a hidden file":            {saveReq("/etc/shadow", "x\n", sumOf([]byte("root:x\n")), true), "holds secrets"},
		"a private key":            {saveReq("/home/pi/.ssh/id_ed25519", "x\n", sumOf([]byte("private")), true), ".ssh"},
		"a known_hosts file":       {saveReq("/home/pi/.ssh/known_hosts", "x\n", sumOf([]byte("h")), true), "only authorized_keys and config"},
		"a hidden folder":          {saveReq("/etc/ssl/private/y.txt", "x\n", "", true), "secrets"},
		"a pseudo file system":     {saveReq("/proc/sys/kernel/hostname", "x\n", "", false), "not browsed"},
		"a link":                   {saveReq("/etc/motd.link", "x\n", hello, false), "link"},
		"a file with two names":    {saveReq("/etc/twice", "b\n", sumOf([]byte("a\n")), false), "hard link"},
		"a binary file":            {saveReq("/etc/blob", "x\n", sumOf([]byte("a\x00b")), false), "not text"},
		"binary new text":          {saveReq("/etc/motd", "a\x00b", hello, false), "not text"},
		"no checksum for old file": {saveReq("/etc/motd", "x\n", "", false), "already exists"},
		"an old checksum":          {saveReq("/etc/motd", "x\n", sumOf([]byte("older\n")), false), "has changed since"},
		"the same text":            {saveReq("/etc/motd", "hello\n", hello, false), "same as"},
		"a vanished file":          {saveReq("/etc/gone", "x\n", hello, false), "is gone"},
		"a missing folder":         {saveReq("/etc/nope/x.conf", "x\n", "", false), "does not exist"},
		"a relative path":          {saveReq("etc/motd", "x\n", hello, false), "absolute"},
		"a parent step":            {saveReq("/etc/../etc/motd", "x\n", hello, false), "clean"},
	} {
		t.Run(name, func(t *testing.T) {
			c := newChanges(t)
			p, err := c.plan(context.Background(), ce.sysEnv, tc.req)
			if err != nil {
				assert.Contains(t, err.Error(), tc.want)
			} else {
				assert.Contains(t, p.Refused, tc.want)
			}
			_, err = c.apply(context.Background(), ce.sysEnv, tc.req, 60)
			require.Error(t, err)
			assert.Equal(t, "hello\n", readBack(t, ce, "etc/motd"), "nothing was written")
		})
	}
}

func TestASaveThroughAFolderLinkIntoAHiddenPlaceIsRefused(t *testing.T) {
	ce := newChangeEnv(t)
	writeFile(t, ce.fs.root, "etc/ssl/private/x.txt", "x")
	require.NoError(t, os.MkdirAll(filepath.Join(ce.fs.root, "srv"), 0o755))
	require.NoError(t, os.Symlink("../etc/ssl/private", filepath.Join(ce.fs.root, "srv/short")))
	c := newChanges(t)
	for _, req := range []*pb.SystemChange{saveReq("/srv/short/x.txt", "y", sumOf([]byte("x")), false), saveReq("/srv/short/new.txt", "y", "", false)} {
		_, err := c.apply(context.Background(), ce.sysEnv, req, 60)
		require.Error(t, err)
	}
	assert.Equal(t, "x", readBack(t, ce, "etc/ssl/private/x.txt"))
}

func TestAFileThatCanLockEveryoneOutNeedsAnAckAndAPassingCheck(t *testing.T) {
	ce := newChangeEnv(t, "findmnt", "visudo")
	writeFile(t, ce.fs.root, "etc/fstab", "# old\n")
	writeFile(t, ce.fs.root, "etc/sudoers.d/.keep", "")
	old := ce.run
	ce.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "visudo" {
			return []byte("syntax error near line 3"), errors.New("exit status 1")
		}
		return old(ctx, name, args...)
	}
	c := newChanges(t)
	ctx := context.Background()
	base := sumOf([]byte("# old\n"))

	p, err := c.plan(ctx, ce.sysEnv, saveReq("/etc/fstab", "# new\n", base, false))
	require.NoError(t, err)
	assert.True(t, p.NeedsAck)
	assert.Contains(t, strings.Join(p.Warnings, " "), "tick the box")
	_, err = c.apply(ctx, ce.sysEnv, saveReq("/etc/fstab", "# new\n", base, false), 60)
	require.Error(t, err, "no acknowledgement, no save")
	assert.Equal(t, "# old\n", readBack(t, ce, "etc/fstab"))

	st, err := c.apply(ctx, ce.sysEnv, saveReq("/etc/fstab", "# new\n", base, true), 60)
	require.NoError(t, err)
	assert.Equal(t, "# new\n", readBack(t, ce, "etc/fstab"))
	assert.Contains(t, strings.Join(ce.commands(), "\n"), "findmnt --verify --tab-file")
	_, err = c.confirm(ce.sysEnv, st.ChangeId)
	require.NoError(t, err)

	// a sudoers file that does not pass visudo is refused and not written
	p, err = c.plan(ctx, ce.sysEnv, saveReq("/etc/sudoers.d/ops", "bad\n", "", true))
	require.NoError(t, err)
	assert.Contains(t, p.Refused, "visudo says the new text is not valid")
	_, err = c.apply(ctx, ce.sysEnv, saveReq("/etc/sudoers.d/ops", "bad\n", "", true), 60)
	require.Error(t, err)
	_, err = os.Stat(filepath.Join(ce.fs.root, "etc/sudoers.d/ops"))
	assert.True(t, errors.Is(err, os.ErrNotExist))
}

func TestACriticalFileWhoseCheckerIsMissingIsNotSaved(t *testing.T) {
	ce := newChangeEnv(t) // no visudo, no sshd, no findmnt
	writeFile(t, ce.fs.root, "etc/ssh/sshd_config", "Port 22\n")
	c := newChanges(t)
	p, err := c.plan(context.Background(), ce.sysEnv, saveReq("/etc/ssh/sshd_config", "Port 2222\n", sumOf([]byte("Port 22\n")), true))
	require.NoError(t, err)
	assert.Contains(t, p.Refused, "sshd is not installed")
	assert.Equal(t, "Port 22\n", readBack(t, ce, "etc/ssh/sshd_config"))
}

func TestANewSudoersDropInIsMadeReadOnlyAndAuthorizedKeysNeedsAnAck(t *testing.T) {
	ce := newChangeEnv(t, "visudo")
	writeFile(t, ce.fs.root, "etc/sudoers.d/.keep", "")
	writeFile(t, ce.fs.root, "home/pi/.ssh/authorized_keys", "ssh-ed25519 AAAA pi\n")
	c := newChanges(t)
	ctx := context.Background()
	st, err := c.apply(ctx, ce.sysEnv, saveReq("/etc/sudoers.d/ops", "ops ALL=(ALL) ALL\n", "", true), 60)
	require.NoError(t, err)
	fi, err := os.Stat(filepath.Join(ce.fs.root, "etc/sudoers.d/ops"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o440), fi.Mode().Perm(), "sudo ignores a drop-in with other permissions")
	_, err = c.confirm(ce.sysEnv, st.ChangeId)
	require.NoError(t, err)

	keys := "ssh-ed25519 AAAA pi\nssh-ed25519 BBBB other\n"
	base := sumOf([]byte("ssh-ed25519 AAAA pi\n"))
	p, err := c.plan(ctx, ce.sysEnv, saveReq("/home/pi/.ssh/authorized_keys", keys, base, false))
	require.NoError(t, err)
	assert.True(t, p.NeedsAck)
	_, err = c.apply(ctx, ce.sysEnv, saveReq("/home/pi/.ssh/authorized_keys", keys, base, false), 60)
	require.Error(t, err)
}

func TestSaveVerifyNoticesWhenTheFileDoesNotHoldTheText(t *testing.T) {
	ce := newChangeEnv(t)
	writeFile(t, ce.fs.root, "etc/motd", "other\n")
	err := fileChange{}.verify(context.Background(), ce.sysEnv, saveReq("/etc/motd", "wanted\n", "", false))
	require.Error(t, err)
	writeFile(t, ce.fs.root, "etc/motd", "wanted\n")
	require.NoError(t, fileChange{}.verify(context.Background(), ce.sysEnv, saveReq("/etc/motd", "wanted\n", "", false)))
}

func TestABadSaveRequestIsRejectedBeforeAnythingIsLooked(t *testing.T) {
	ce := newChangeEnv(t)
	c := newChanges(t)
	for _, req := range []*pb.SystemChange{
		{Kind: "file", FileAction: "delete", FilePath: "/etc/motd"},
		{Kind: "file", FileAction: "write", FilePath: "/etc/motd", FileBaseSha256: "nothex"},
		saveReq("/etc/motd", strings.Repeat("x", maxFileText+1), "", false),
	} {
		_, err := c.plan(context.Background(), ce.sysEnv, req)
		assert.Error(t, err)
	}
}

func TestEverySystemFileNeedsTheWarningExceptThoseInHarmlessPlaces(t *testing.T) {
	for _, p := range []string{"/etc/cron.d/job", "/etc/crontab", "/etc/ld.so.preload", "/etc/profile.d/x.sh", "/etc/bash.bashrc", "/etc/rc.local", "/etc/init.d/x", "/usr/lib/systemd/system/x.service", "/etc/polkit-1/rules.d/x.rules", "/etc/udev/rules.d/x.rules", "/etc/modprobe.d/x.conf", "/etc/apt/apt.conf.d/x", "/etc/NetworkManager/dispatcher.d/x", "/usr/local/bin/x", "/etc/hostname", "/opt/x/run.sh", "/opt/app/config.yaml", "/root/.bashrc", "/home/pi/.bashrc", "/home/pi/.profile", "/home/pi/.ssh/authorized_keys"} {
		assert.True(t, fileCritical(p), p)
	}
	for _, p := range []string{"/srv/notes.txt", "/home/pi/notes.txt", "/mnt/data/x.txt", "/tmp/x", "/var/tmp/x"} {
		assert.False(t, fileCritical(p), p)
	}
}

func TestACronFileCannotBeSavedWithoutTheTick(t *testing.T) {
	ce := newChangeEnv(t)
	writeFile(t, ce.fs.root, "etc/cron.d/job", "* * * * * root true\n")
	c := newChanges(t)
	ctx := context.Background()
	req := func(ack bool) *pb.SystemChange {
		return saveReq("/etc/cron.d/job", "* * * * * root id\n", sumOf([]byte("* * * * * root true\n")), ack)
	}
	p, err := c.plan(ctx, ce.sysEnv, req(false))
	require.NoError(t, err)
	assert.True(t, p.NeedsAck)
	_, err = c.apply(ctx, ce.sysEnv, req(false), 60)
	require.Error(t, err)
	assert.Equal(t, "* * * * * root true\n", readBack(t, ce, "etc/cron.d/job"))
	_, err = c.apply(ctx, ce.sysEnv, req(true), 60)
	require.NoError(t, err)
}

func TestAFileWithAnAccessListOrExtendedAttributeIsNotEditedBecauseSavingWouldDropIt(t *testing.T) {
	ce := newChangeEnv(t)
	writeFile(t, ce.fs.root, "srv/acl.txt", "a\n")
	full := filepath.Join(ce.fs.root, "srv/acl.txt")
	if err := syscall.Setxattr(full, "user.pictl-test", []byte("1"), 0); err != nil {
		t.Skip("this file system has no extended attributes: " + err.Error())
	}
	assert.Equal(t, "user.pictl-test", fileExtraAttr(full))
	st := fileLoad(ce.sysEnv, fileWrite{path: "/srv/acl.txt", text: "b\n", baseSum: sumOf([]byte("a\n"))})
	assert.Contains(t, st.refused, "extended attribute")
}

func TestARolledBackFileGetsItsOwnOldLabelBackAndRestoreconOnlyWhenNoneWasSaved(t *testing.T) {
	ce := newChangeEnv(t, "restorecon")
	writeFile(t, ce.fs.root, "srv/notes.txt", "a\n")
	full := filepath.Join(ce.fs.root, "srv/notes.txt")
	step := func(label string) *changeRecord {
		return &changeRecord{ID: "x", Undo: []undoStep{{Op: "file", Path: "/srv/notes.txt", Content: []byte("a\n"), Mode: 0o644, Chown: true, Uid: uint32(os.Getuid()), Gid: uint32(os.Getgid()), Label: label}}}
	}
	// no label was saved: restorecon is the fallback
	_, err := revert(context.Background(), ce.sysEnv, step(""))
	require.NoError(t, err)
	assert.Contains(t, ce.commands(), "restorecon -F "+full)
	// a label was saved: it is set, and restorecon is not run
	ce.mu.Lock()
	ce.cmds = nil
	ce.mu.Unlock()
	notes, err := revert(context.Background(), ce.sysEnv, step("system_u:object_r:etc_t:s0"))
	require.NoError(t, err)
	assert.NotContains(t, strings.Join(ce.commands(), "\n"), "restorecon")
	if got := readLabel(full); got != "" {
		assert.Equal(t, "system_u:object_r:etc_t:s0", got)
	} else {
		assert.Contains(t, strings.Join(notes, " "), "SELinux label could not be set", "a file system without labels says so")
	}
}
