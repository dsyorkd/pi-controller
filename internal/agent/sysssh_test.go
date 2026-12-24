package agent

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	pb "github.com/dsyorkd/pi-controller/proto"
)

func newPubKey(t *testing.T, comment string) (line, fp string) {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	k, err := ssh.NewPublicKey(pub)
	require.NoError(t, err)
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(k))) + " " + comment, ssh.FingerprintSHA256(k)
}

const sshMain = "Include /etc/ssh/sshd_config.d/*.conf\nPort 22\nPasswordAuthentication yes\nPermitRootLogin prohibit-password\nAuthorizedKeysFile .ssh/authorized_keys\nMatch User deploy\n  PasswordAuthentication no\n"

const sshEff = "port 22\nlistenaddress 0.0.0.0:22\npermitrootlogin without-password\npasswordauthentication no\npubkeyauthentication yes\nauthorizedkeysfile .ssh/authorized_keys\nhostkey /etc/ssh/ssh_host_ed25519_key\nallowusers pi deploy\nauthenticationmethods any\n"

func sshNode(t *testing.T) (sysEnv, map[string]string, string, string) {
	t.Helper()
	uid := os.Getuid()
	cmds := map[string]string{
		"sshd -t": "", "sshd -T": sshEff,
		"sshd -T -C user=pi,host=localhost,addr=127.0.0.1":          sshEff,
		"sshd -T -C user=deploy,host=localhost,addr=127.0.0.1":      strings.Replace(sshEff, "passwordauthentication no", "passwordauthentication no", 1),
		"sshd -T -C user=root,host=localhost,addr=127.0.0.1":        sshEff,
		"sshd -T -C user=pi,host=remote.example.net,addr=192.0.2.1": sshEff, "sshd -T -C user=deploy,host=remote.example.net,addr=192.0.2.1": sshEff, "sshd -T -C user=root,host=remote.example.net,addr=192.0.2.1": sshEff,
		"systemctl list-unit-files --no-legend --no-pager ssh.service sshd.service ssh.socket sshd.socket": "ssh.service enabled enabled\nssh.socket disabled enabled\n",
		"systemctl is-active ssh.service ssh.socket":                                                       "active\ninactive\n",
		"ss -H -tulnp": "tcp LISTEN 0 128 0.0.0.0:22 0.0.0.0:* users:((\"sshd\",pid=812,fd=3))\n",
		"ss -H -tnp":   "ESTAB 0 0 192.168.4.20:22 192.168.4.5:50122 users:((\"sshd\",pid=1200,fd=4))\n",
	}
	e := fakeEnv(t, []string{"sshd", "systemctl", "ss"}, cmds)
	root := e.fs.root
	writeFile(t, root, "etc/passwd", fmt.Sprintf("root:x:0:0:root:/root:/bin/bash\npi:x:%d:%d:pi:/home/pi:/bin/bash\ndeploy:x:%d:%d::/home/deploy:/bin/sh\nwww:x:33:33::/var/www:/usr/sbin/nologin\n", uid, os.Getgid(), uid, os.Getgid()))
	writeFile(t, root, "etc/group", "root:x:0:\nsudo:x:27:pi\npi:x:1000:\ndeploy:x:1001:\n")
	writeFile(t, root, "etc/shadow", "root:*:19000:0:99999:7:::\npi:$6$salt$hash:19000:0:99999:7:::\ndeploy:*:19000:0:99999:7:::\nwww:*:19000:0:99999:7:::\n")
	writeFile(t, root, "etc/ssh/sshd_config", sshMain)
	writeFile(t, root, "etc/ssh/sshd_config.d/10-ours.conf", "PasswordAuthentication no\n")
	writeFile(t, root, "etc/ssh/ssh_host_ed25519_key.pub", func() string { l, _ := newPubKey(t, "host"); return l + "\n" }())
	piKey, piFP := newPubKey(t, "pi@laptop")
	writeFile(t, root, "home/pi/.ssh/authorized_keys", "# mine\n"+piKey+"\nnot a key\n")
	require.NoError(t, os.Chmod(filepath.Join(root, "home/pi/.ssh"), 0o700))
	require.NoError(t, os.Chmod(filepath.Join(root, "home/pi/.ssh/authorized_keys"), 0o600))
	return e, cmds, piKey, piFP
}

func TestTheSSHViewShowsWhatSshdDoesAndWhoCanLogIn(t *testing.T) {
	e, _, _, piFP := sshNode(t)
	r := collectSSH(context.Background(), e)
	require.True(t, r.Installed)
	assert.True(t, r.SettingsKnown)
	assert.True(t, r.ConfigValid)
	assert.True(t, r.DropinsRead, "the main file includes the drop-in folder")
	assert.True(t, r.MatchBlocks)
	assert.Equal(t, "ssh.service", r.Service)
	assert.Equal(t, "active", r.ServiceState)
	assert.False(t, r.SocketActivated)
	assert.Equal(t, []int32{22}, r.Ports)
	assert.Equal(t, int32(1), r.Sessions)
	assert.Len(t, r.HostKeys, 1)

	var pw *struct{ value, source, note string }
	for _, s := range r.Settings {
		if s.Name == "passwordauthentication" {
			pw = &struct{ value, source, note string }{s.Value, s.Source, s.Note}
		}
	}
	require.NotNil(t, pw)
	assert.Equal(t, "no", pw.value, "what sshd uses, not the first line in the main file")
	assert.Equal(t, "/etc/ssh/sshd_config.d/10-ours.conf:1", pw.source, "the drop-in is read first and wins")
	assert.Contains(t, pw.note, "also sets it")

	var pi *int
	for i, u := range r.Users {
		if u.Name == "pi" {
			pi = &i
		}
	}
	require.NotNil(t, pi)
	u := r.Users[*pi]
	assert.True(t, u.Sudo)
	assert.True(t, u.Allowed)
	require.Len(t, u.Keys, 1)
	assert.Equal(t, piFP, u.Keys[0].Fingerprint)
	assert.Equal(t, "pi@laptop", u.Keys[0].Comment)
	assert.Equal(t, "ssh-ed25519", u.Keys[0].Type)
	assert.Contains(t, strings.Join(u.Warnings, "|"), "1 lines that are not public keys")
	for _, x := range r.Users {
		assert.NotEqual(t, "www", x.Name, "an account without a login shell is not listed")
	}
}

func TestAKeyIsNeverShownAsAnythingButItsFingerprint(t *testing.T) {
	e, _, piKey, _ := sshNode(t)
	cmdKey, _ := newPubKey(t, "ci")
	writeFile(t, e.fs.root, "home/deploy/.ssh/authorized_keys", `command="/usr/bin/backup --secret=hunter2",from="10.0.0.0/8",no-pty `+cmdKey+"\n-----BEGIN OPENSSH "+"PRIVATE KEY-----\nAAAA\n")
	require.NoError(t, os.Chmod(filepath.Join(e.fs.root, "home/deploy/.ssh"), 0o700))
	require.NoError(t, os.Chmod(filepath.Join(e.fs.root, "home/deploy/.ssh/authorized_keys"), 0o600))
	r := collectSSH(context.Background(), e)
	all := fmt.Sprint(r)
	assert.NotContains(t, all, "hunter2", "a forced command is named, never shown")
	assert.NotContains(t, all, strings.Fields(piKey)[1], "the key material is not returned")
	assert.NotContains(t, all, "AAAA")
	for _, u := range r.Users {
		if u.Name == "deploy" {
			require.Len(t, u.Keys, 1)
			assert.Contains(t, u.Keys[0].Restrictions, "forced command")
			assert.Contains(t, u.Keys[0].Restrictions, "from=10.0.0.0/8")
			assert.Contains(t, strings.Join(u.Warnings, "|"), "private key")
		}
	}
}

func TestASymbolicLinkInAHomeIsNotFollowed(t *testing.T) {
	e, _, _, _ := sshNode(t)
	secret := filepath.Join(t.TempDir(), "elsewhere")
	require.NoError(t, os.MkdirAll(secret, 0o700))
	line, _ := newPubKey(t, "stolen")
	require.NoError(t, os.WriteFile(filepath.Join(secret, "authorized_keys"), []byte(line+"\n"), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(e.fs.root, "home/deploy"), 0o755))
	require.NoError(t, os.Symlink(secret, filepath.Join(e.fs.root, "home/deploy/.ssh")))
	r := collectSSH(context.Background(), e)
	for _, u := range r.Users {
		if u.Name == "deploy" {
			assert.Empty(t, u.Keys, "the folder is a link, so nothing is read through it")
			assert.Contains(t, strings.Join(u.Warnings, "|"), "symbolic link")
		}
	}
	// A key file that is itself a link.
	require.NoError(t, os.Remove(filepath.Join(e.fs.root, "home/deploy/.ssh")))
	require.NoError(t, os.MkdirAll(filepath.Join(e.fs.root, "home/deploy/.ssh"), 0o700))
	require.NoError(t, os.Symlink(filepath.Join(secret, "authorized_keys"), filepath.Join(e.fs.root, "home/deploy/.ssh/authorized_keys")))
	r = collectSSH(context.Background(), e)
	for _, u := range r.Users {
		if u.Name == "deploy" {
			assert.Empty(t, u.Keys)
		}
	}
}

func TestPermissionsThatSshdWouldRefuseAreSaid(t *testing.T) {
	e, _, _, _ := sshNode(t)
	require.NoError(t, os.Chmod(filepath.Join(e.fs.root, "home/pi/.ssh/authorized_keys"), 0o666))
	r := collectSSH(context.Background(), e)
	for _, u := range r.Users {
		if u.Name == "pi" {
			assert.Contains(t, strings.Join(u.Warnings, "|"), "written by others")
		}
	}
}

func TestWithoutRootOrABrokenConfigTheViewSaysSo(t *testing.T) {
	e, cmds, _, _ := sshNode(t)
	delete(cmds, "sshd -T")
	inner := e.run
	e.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "sshd" && len(args) == 1 && args[0] == "-t" {
			return []byte("/etc/ssh/sshd_config line 3: Bad configuration option: Foo\n"), errors.New("exit 255")
		}
		return inner(ctx, name, args...)
	}
	r := collectSSH(context.Background(), e)
	assert.False(t, r.SettingsKnown)
	assert.False(t, r.ConfigValid)
	assert.Contains(t, r.ConfigError, "Bad configuration option")
	w := strings.Join(r.Warnings, "|")
	assert.Contains(t, w, "would not say what it does")
	assert.Contains(t, w, "does not accept its configuration")
	assert.NotEmpty(t, r.Settings, "the settings come from the files, marked with where")
}

func TestAMainFileThatDoesNotIncludeTheDropInFolderIsFlaggedAndSocketsAreNoticed(t *testing.T) {
	e, cmds, _, _ := sshNode(t)
	writeFile(t, e.fs.root, "etc/ssh/sshd_config", "Port 22\n")
	cmds["systemctl is-active ssh.service ssh.socket"] = "active\nactive\n"
	cmds["systemctl show ssh.socket -p Listen"] = "Listen=[::]:2222 (Stream)\nListen=0.0.0.0:2222 (Stream)\n"
	r := collectSSH(context.Background(), e)
	assert.False(t, r.DropinsRead)
	assert.True(t, r.SocketActivated)
	w := strings.Join(r.Warnings, "|")
	assert.Contains(t, w, "does not include /etc/ssh/sshd_config.d")
	assert.Contains(t, w, "ssh.socket owns the port")
	assert.Contains(t, r.Ports, int32(2222), "the socket's port counts")
}

func TestAllowAndDenyListsDecideWhoIsAllowed(t *testing.T) {
	eff := map[string][]string{"allowusers": {"pi dep*"}, "denygroups": {"banned"}}
	assert.True(t, sshAllowed(eff, "pi", []string{"pi"}))
	assert.True(t, sshAllowed(eff, "deploy", []string{"deploy"}))
	assert.False(t, sshAllowed(eff, "bob", []string{"bob"}))
	assert.False(t, sshAllowed(eff, "pi", []string{"pi", "banned"}))
	assert.True(t, sshAllowed(map[string][]string{}, "anyone", nil))
	assert.False(t, sshAllowed(map[string][]string{"denyusers": {"anyone"}}, "anyone", nil))
}

func TestNothingInstalledIsSaidPlainly(t *testing.T) {
	e := fakeEnv(t, nil, nil)
	r := collectSSH(context.Background(), e)
	assert.False(t, r.Installed)
	assert.Empty(t, r.Users)
}

func userNamed(r *pb.GetSSHResponse, name string) *pb.SSHUser {
	for _, u := range r.Users {
		if u.Name == name {
			return u
		}
	}
	return nil
}

func TestKeysFromACommandOrACertificateAuthorityAreSaidNotDenied(t *testing.T) {
	e, cmds, _, _ := sshNode(t)
	cmds["sshd -T"] = sshEff + "authorizedkeyscommand /usr/local/bin/keys %u\ntrustedusercakeys /etc/ssh/ca.pub\nauthorizedprincipalsfile none\n"
	r := collectSSH(context.Background(), e)
	assert.Len(t, r.OtherLoginSources, 2)
	w := strings.Join(r.Warnings, "|")
	assert.Contains(t, w, "may also come from")
	assert.NotContains(t, w, "nobody can log in")
	names := ""
	for _, s := range r.Settings {
		names += s.Name + " "
	}
	assert.Contains(t, names, "authorizedkeyscommand")
	assert.Contains(t, names, "trustedusercakeys")
}

func TestWhenSshdDoesNotAnswerNoUserRowLooksLikeAnAnswer(t *testing.T) {
	e, cmds, _, _ := sshNode(t)
	delete(cmds, "sshd -T")
	r := collectSSH(context.Background(), e)
	require.NotEmpty(t, r.Users)
	for _, u := range r.Users {
		assert.False(t, u.Answered, u.Name)
		assert.False(t, u.Allowed, "not allowed is not claimed either way: the row says could not tell")
		assert.Empty(t, u.PasswordAuth)
	}
	assert.NotContains(t, strings.Join(r.Warnings, "|"), "nobody can log in")
}

func TestAMatchRuleForOtherAddressesIsNoticed(t *testing.T) {
	e, cmds, _, _ := sshNode(t)
	cmds["sshd -T -C user=pi,host=remote.example.net,addr=192.0.2.1"] = strings.Replace(sshEff, "passwordauthentication no", "passwordauthentication yes", 1)
	r := collectSSH(context.Background(), e)
	pi := userNamed(r, "pi")
	require.NotNil(t, pi)
	assert.True(t, pi.AddressDependent)
	assert.Contains(t, strings.Join(pi.Warnings, "|"), "other addresses differently")
	assert.False(t, userNamed(r, "deploy").AddressDependent)
	assert.Contains(t, strings.Join(r.Warnings, "|"), "for a connection from the node itself")
}

func TestAFifoInPlaceOfTheKeyFileIsNotOpenedForGood(t *testing.T) {
	e, _, _, _ := sshNode(t)
	fifo := filepath.Join(e.fs.root, "home/pi/.ssh/authorized_keys")
	require.NoError(t, os.Remove(fifo))
	require.NoError(t, syscall.Mkfifo(fifo, 0o600))
	done := make(chan *pb.GetSSHResponse, 1)
	go func() { done <- collectSSH(context.Background(), e) }()
	select {
	case r := <-done:
		pi := userNamed(r, "pi")
		assert.Empty(t, pi.Keys)
		assert.Contains(t, strings.Join(pi.Warnings, "|"), "not a regular file")
	case <-time.After(10 * time.Second):
		t.Fatal("the view hung on a FIFO")
	}
}

func TestAFolderThatIsALinkInTheMiddleIsNotFollowed(t *testing.T) {
	e, _, _, _ := sshNode(t)
	elsewhere := t.TempDir()
	line, _ := newPubKey(t, "elsewhere")
	require.NoError(t, os.WriteFile(filepath.Join(elsewhere, "authorized_keys"), []byte(line+"\n"), 0o600))
	require.NoError(t, os.RemoveAll(filepath.Join(e.fs.root, "home/pi/.ssh")))
	require.NoError(t, os.Symlink(elsewhere, filepath.Join(e.fs.root, "home/pi/.ssh")))
	r := collectSSH(context.Background(), e)
	pi := userNamed(r, "pi")
	assert.Empty(t, pi.Keys)
	assert.Contains(t, strings.Join(pi.Warnings, "|"), "symbolic link")
}

func TestAHomeOnANetworkFilesystemIsNotTouched(t *testing.T) {
	e, _, _, _ := sshNode(t)
	writeFile(t, e.fs.root, "proc/self/mountinfo", "30 1 0:40 / /home rw - nfs4 server:/home rw\n25 1 8:1 / / rw - ext4 /dev/sda1 rw\n")
	r := collectSSH(context.Background(), e)
	for _, u := range r.Users {
		if strings.HasPrefix(u.Home, "/home/") {
			assert.Empty(t, u.Keys, u.Name)
			assert.Contains(t, strings.Join(u.Warnings, "|"), "network or FUSE filesystem (nfs4)")
		}
	}
}

func TestAUserNameThatCouldChangeTheOtherFieldsIsNeverPassedToSshd(t *testing.T) {
	e, cmds, _, _ := sshNode(t)
	writeFile(t, e.fs.root, "etc/passwd", fmt.Sprintf("root:x:0:0:root:/root:/bin/bash\nevil,host=x:x:%d:1000::/home/evil:/bin/bash\npi:x:%d:1000::/home/pi:/bin/bash\n", os.Getuid(), os.Getuid()))
	inner := e.run
	e.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		for _, a := range args {
			assert.NotContains(t, a, "evil", "the name never reaches sshd")
		}
		return inner(ctx, name, args...)
	}
	_ = cmds
	r := collectSSH(context.Background(), e)
	assert.Nil(t, userNamed(r, "evil,host=x"))
	assert.NotNil(t, userNamed(r, "pi"))
	assert.Contains(t, strings.Join(r.Warnings, "|"), "unusual name")
}
