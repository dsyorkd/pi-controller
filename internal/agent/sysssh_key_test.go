package agent

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	pb "github.com/dsyorkd/pi-controller/proto"
)

func addKey(user, line string) *pb.SystemChange {
	return &pb.SystemChange{Kind: "ssh", SshAction: sshKeyAdd, SshUser: user, SshKey: line}
}

func removeKey(user, fp string) *pb.SystemChange {
	return &pb.SystemChange{Kind: "ssh", SshAction: sshKeyRemove, SshUser: user, SshFingerprint: fp}
}

func TestOnlyAPlainPublicKeyIsAccepted(t *testing.T) {
	good, fp := newPubKey(t, "me@laptop")
	pub, comment, err := parseNewKey(good)
	require.NoError(t, err)
	assert.Equal(t, fp, ssh.FingerprintSHA256(pub))
	assert.Equal(t, "me@laptop", comment)

	rk, err := rsa.GenerateKey(rand.Reader, 1024)
	require.NoError(t, err)
	short, err := ssh.NewPublicKey(&rk.PublicKey)
	require.NoError(t, err)
	for name, line := range map[string]string{
		"empty":    "",
		"private":  "-----BEGIN OPENSSH " + "PRIVATE KEY-----\nAAAA\n",
		"two":      good + "\n" + good,
		"options":  `command="/bin/true" ` + good,
		"nonsense": "ssh-ed25519 AAAA",
		"short":    strings.TrimSpace(string(ssh.MarshalAuthorizedKey(short))),
	} {
		_, _, err := parseNewKey(line)
		require.Error(t, err, name)
		assert.NotContains(t, err.Error(), "AAAA", name+": a refused line is never repeated")
	}
}

func TestAddingAKeyMakesTheFolderAndTheFileAndRollsBackToNothing(t *testing.T) {
	e, _, _, _ := sshNode(t)
	require.NoError(t, os.MkdirAll(filepath.Join(e.fs.root, "home/deploy"), 0o755))
	line, fp := newPubKey(t, "deploy@ci")
	c := newChanges(t)
	p := planOf(t, e, addKey("deploy", line))
	require.Empty(t, p.Refused)
	assert.Contains(t, strings.Join(p.Steps, "|"), "0700")
	st, err := c.apply(context.Background(), e, addKey("deploy", line), 1)
	require.NoError(t, err)
	dir := filepath.Join(e.fs.root, "home/deploy/.ssh")
	di, err := os.Stat(dir)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), di.Mode().Perm())
	fi, err := os.Stat(filepath.Join(dir, "authorized_keys"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), fi.Mode().Perm())
	require.NoError(t, sshChange{}.verify(context.Background(), e, addKey("deploy", line)))
	u := userNamed(collectSSH(context.Background(), e), "deploy")
	require.Len(t, u.Keys, 1)
	assert.Equal(t, fp, u.Keys[0].Fingerprint)
	// Nobody confirms: it goes back, and the folder it made goes too.
	require.Eventually(t, func() bool { g, _ := c.get(e, st.ChangeId); return g != nil && g.State == changeReverted }, 10*time.Second, 20*time.Millisecond)
	_, err = os.Stat(dir)
	assert.True(t, os.IsNotExist(err))
}

func TestAKeyThatIsAlreadyThereIsRefusedAndOthersAreKept(t *testing.T) {
	e, _, piKey, piFP := sshNode(t)
	assert.Contains(t, planOf(t, e, addKey("pi", piKey)).Refused, "already there")
	line, _ := newPubKey(t, "second")
	c := newChanges(t)
	_, err := c.apply(context.Background(), e, addKey("pi", line), 60)
	require.NoError(t, err)
	b, _ := os.ReadFile(filepath.Join(e.fs.root, "home/pi/.ssh/authorized_keys"))
	assert.Contains(t, string(b), "# mine", "comments and other lines stay")
	assert.Contains(t, string(b), "not a key")
	u := userNamed(collectSSH(context.Background(), e), "pi")
	assert.Len(t, u.Keys, 2)
	assert.Equal(t, piFP, u.Keys[0].Fingerprint)
}

func TestTheLastWorkingKeyCannotBeRemovedWhilePasswordsAreOff(t *testing.T) {
	e, _, _, piFP := sshNode(t)
	p := planOf(t, e, removeKey("pi", piFP))
	assert.Contains(t, p.Refused, "last working key")
	// With a second key it goes.
	line, _ := newPubKey(t, "second")
	c := newChanges(t)
	_, err := c.apply(context.Background(), e, addKey("pi", line), 60)
	require.NoError(t, err)
	_, err = c.confirmFrom(context.WithValue(context.Background(), peerAddrKey, "192.168.4.5:41000"), e, c.load()[0].ID)
	require.NoError(t, err)
	p = planOf(t, e, removeKey("pi", piFP))
	require.Empty(t, p.Refused)
	_, err = c.apply(context.Background(), e, removeKey("pi", piFP), 60)
	require.NoError(t, err)
	require.NoError(t, sshChange{}.verify(context.Background(), e, removeKey("pi", piFP)))
	assert.Len(t, userNamed(collectSSH(context.Background(), e), "pi").Keys, 1)
}

func TestAKeyThatIsNotThereCannotBeRemoved(t *testing.T) {
	e, _, _, _ := sshNode(t)
	_, fp := newPubKey(t, "other")
	assert.Contains(t, planOf(t, e, removeKey("pi", fp)).Refused, "no key with that fingerprint")
}

func TestASymbolicLinkInPlaceOfTheSshFolderIsNeverWrittenThrough(t *testing.T) {
	e, _, _, _ := sshNode(t)
	target := filepath.Join(e.fs.root, "elsewhere")
	require.NoError(t, os.MkdirAll(target, 0o700))
	require.NoError(t, os.MkdirAll(filepath.Join(e.fs.root, "home/deploy"), 0o755))
	require.NoError(t, os.Symlink(target, filepath.Join(e.fs.root, "home/deploy/.ssh")))
	line, _ := newPubKey(t, "x")
	p := planOf(t, e, addKey("deploy", line))
	assert.Contains(t, p.Refused, "link")
	c := newChanges(t)
	_, err := c.apply(context.Background(), e, addKey("deploy", line), 60)
	require.Error(t, err)
	entries, _ := os.ReadDir(target)
	assert.Empty(t, entries, "nothing was written where the link points")
}

func TestKeysCanOnlyBeAddedToRealLoginAccounts(t *testing.T) {
	e, _, _, _ := sshNode(t)
	line, _ := newPubKey(t, "x")
	assert.Contains(t, planOf(t, e, addKey("deploy", line)).Refused, "does not exist", "no home folder, no key file")
	assert.Contains(t, planOf(t, e, addKey("www", line)).Refused, "not an account with a login shell")
	_, err := cleanSSH(addKey("a b; rm", line))
	assert.Error(t, err)
	_, err = cleanSSH(removeKey("pi", "SHA256:short"))
	assert.Error(t, err)
}

func TestPuttingAKeyFileBackIsSafeTwiceAndLeavesLaterEditsAlone(t *testing.T) {
	e, _, _, _ := sshNode(t)
	line, _ := newPubKey(t, "second")
	c := newChanges(t)
	st, err := c.apply(context.Background(), e, addKey("pi", line), 60)
	require.NoError(t, err)
	c.mu.Lock()
	var step undoStep
	for _, u := range c.find(st.ChangeId).Undo {
		if u.Op == "keyfile" {
			step = u
		}
	}
	c.mu.Unlock()
	file := filepath.Join(e.fs.root, "home/pi/.ssh/authorized_keys")
	// Someone adds a line after the change: the roll back leaves the file alone and says so.
	cur, _ := os.ReadFile(file)
	require.NoError(t, os.WriteFile(file, append(cur, []byte("# later\n")...), 0o600))
	note, err := revertKeyFile(e, step)
	require.NoError(t, err)
	assert.Contains(t, note, "edited after this change")
	b, _ := os.ReadFile(file)
	assert.Contains(t, string(b), "# later")
	// Put the file as the change left it: it goes back, and going back again changes nothing.
	require.NoError(t, os.WriteFile(file, cur, 0o600))
	for i := 0; i < 2; i++ {
		_, err = revertKeyFile(e, step)
		require.NoError(t, err)
	}
	b, _ = os.ReadFile(file)
	assert.Equal(t, string(step.Content), string(b))
}

func TestANewSshFolderOnASELinuxNodeIsLabelledOrRefused(t *testing.T) {
	e, _, _, _ := sshNode(t)
	require.NoError(t, os.MkdirAll(filepath.Join(e.fs.root, "home/deploy"), 0o755))
	writeFile(t, e.fs.root, "sys/fs/selinux/enforce", "1")
	line, _ := newPubKey(t, "x")
	assert.Contains(t, planOf(t, e, addKey("deploy", line)).Refused, "restorecon")

	e2, cmds, _, _ := sshNode(t)
	require.NoError(t, os.MkdirAll(filepath.Join(e2.fs.root, "home/deploy"), 0o755))
	writeFile(t, e2.fs.root, "sys/fs/selinux/enforce", "1")
	e2.has = func(b string) bool { return b == "restorecon" || b == "sshd" || b == "systemctl" || b == "ss" }
	var ran []string
	inner := e2.run
	e2.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "restorecon" {
			ran = append(ran, strings.Join(append([]string{name}, args...), " "))
			return nil, nil
		}
		return inner(ctx, name, args...)
	}
	_ = cmds
	c := newChanges(t)
	_, err := c.apply(context.Background(), e2, addKey("deploy", line), 60)
	require.NoError(t, err)
	require.Len(t, ran, 1)
	assert.Contains(t, ran[0], "restorecon -R ")
	assert.True(t, strings.HasSuffix(ran[0], "/home/deploy/.ssh"))
}

func TestAnAccountIdTooBigToSetIsRefusedBeforeAnythingIsWritten(t *testing.T) {
	e, _, _, _ := sshNode(t)
	writeFile(t, e.fs.root, "etc/passwd", "root:x:0:0:root:/root:/bin/bash\npi:x:4294967000:1000::/home/pi:/bin/bash\n")
	line, _ := newPubKey(t, "second")
	before, _ := os.ReadFile(filepath.Join(e.fs.root, "home/pi/.ssh/authorized_keys"))
	p := planOf(t, e, addKey("pi", line))
	assert.NotEmpty(t, p.Refused)
	_, _, idErr := ownerIDs(4294967000, 1000)
	require.ErrorContains(t, idErr, "outside the range")
	_, _, idErr = ownerIDs(1000, 1000)
	require.NoError(t, idErr)
	_, err := newChanges(t).apply(context.Background(), e, addKey("pi", line), 60)
	require.Error(t, err)
	after, _ := os.ReadFile(filepath.Join(e.fs.root, "home/pi/.ssh/authorized_keys"))
	assert.Equal(t, string(before), string(after))
	_, err = os.Stat(filepath.Join(e.fs.root, "home/pi/.ssh/.authorized_keys.pi-new"))
	assert.True(t, os.IsNotExist(err))
}

func TestAKeyFileWithAnotherNameForItIsRefused(t *testing.T) {
	e, _, _, piFP := sshNode(t)
	require.NoError(t, os.Link(filepath.Join(e.fs.root, "home/pi/.ssh/authorized_keys"), filepath.Join(e.fs.root, "other-name")))
	line, _ := newPubKey(t, "second")
	assert.Contains(t, planOf(t, e, addKey("pi", line)).Refused, "cannot be read safely")
	assert.Contains(t, planOf(t, e, removeKey("pi", piFP)).Refused, "cannot be read safely")
}

func TestARemovalIsNotLetThroughByAPasswordThatCannotWork(t *testing.T) {
	mk := func(state, basis string, known bool) *pb.GetSSHResponse {
		return &pb.GetSSHResponse{SettingsKnown: known, Users: []*pb.SSHUser{
			{Name: "pi", CanLogin: true, Allowed: true, Answered: true, Sudo: true, PubkeyAuth: "yes", PasswordAuth: "no", AccountState: "ok", SudoBasis: "nopasswd", Keys: []*pb.SSHKey{{Fingerprint: "SHA256:one"}}},
			{Name: "bob", CanLogin: true, Allowed: true, Answered: true, Sudo: true, PubkeyAuth: "yes", PasswordAuth: "yes", AccountState: state, SudoBasis: basis},
		}}
	}
	assert.Contains(t, keyRemovalLocksOut(mk("locked", "password", true), "pi", "SHA256:one"), "last working key", "a locked account's password does not count")
	assert.Contains(t, keyRemovalLocksOut(mk("expired", "password", true), "pi", "SHA256:one"), "last working key")
	assert.Contains(t, keyRemovalLocksOut(mk("ok", "", true), "pi", "SHA256:one"), "last working key", "sudo that would need a password it lacks does not count")
	assert.Empty(t, keyRemovalLocksOut(mk("ok", "password", true), "pi", "SHA256:one"))
	assert.NotEmpty(t, keyRemovalLocksOut(mk("ok", "password", false), "pi", "SHA256:one"), "when sshd could not say, refuse")
}

func TestAKeyForRootOrASystemAccountGetsItsOwnWarningOrIsRefused(t *testing.T) {
	e, _, _, _ := sshNode(t)
	line, _ := newPubKey(t, "x")
	require.NoError(t, os.MkdirAll(filepath.Join(e.fs.root, "root"), 0o700))
	p := planOf(t, e, addKey("root", line))
	require.Empty(t, p.Refused)
	assert.Contains(t, strings.Join(p.Warnings, "|"), "key is for root")
	b, _ := os.ReadFile(filepath.Join(e.fs.root, "etc/passwd"))
	writeFile(t, e.fs.root, "etc/passwd", string(b)+"svc:x:500:500::/home/svc:/bin/bash\n")
	require.NoError(t, os.MkdirAll(filepath.Join(e.fs.root, "home/svc"), 0o755))
	p = planOf(t, e, addKey("svc", line))
	assert.Contains(t, p.Refused, "system account", "a system account is refused outright")
}
