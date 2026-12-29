package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/dsyorkd/pi-controller/proto"
)

func filesNode(t *testing.T) sysEnv {
	t.Helper()
	e := fakeEnv(t, nil, nil)
	writeFile(t, e.fs.root, "etc/hostname", "pi-04\n")
	writeFile(t, e.fs.root, "etc/fstab", "# fstab\n")
	writeFile(t, e.fs.root, "etc/shadow", "root:$6$x:1:::::\n")
	writeFile(t, e.fs.root, "etc/ssh/ssh_host_ed25519_key", "private")
	writeFile(t, e.fs.root, "etc/ssh/ssh_host_ed25519_key.pub", "public")
	writeFile(t, e.fs.root, "home/pi/.ssh/id_ed25519", "private")
	writeFile(t, e.fs.root, "home/pi/.aws/credentials", "secret")
	writeFile(t, e.fs.root, "var/lib/pi-agent/token", "secret")
	writeFile(t, e.fs.root, "etc/blob", "a\x00b")
	writeFile(t, e.fs.root, "etc/latin", "caf\xe9")
	writeFile(t, e.fs.root, "etc/big", strings.Repeat("x", maxFileText+1))
	require.NoError(t, os.MkdirAll(filepath.Join(e.fs.root, "proc"), 0o755))
	require.NoError(t, os.Symlink("hostname", filepath.Join(e.fs.root, "etc/hostname.link")))
	require.NoError(t, os.Symlink("../proc", filepath.Join(e.fs.root, "etc/p")))
	require.NoError(t, syscall.Mkfifo(filepath.Join(e.fs.root, "etc/pipe"), 0o600))
	return e
}

func TestOnlyCleanAbsolutePathsOutsideThePseudoFileSystemsAreAccepted(t *testing.T) {
	for _, ok := range []string{"/", "/etc", "/etc/hostname", "/home/pi/.bashrc"} {
		_, err := cleanFilePath(ok)
		assert.NoError(t, err, ok)
	}
	for _, bad := range []string{"", "etc", "/etc/", "/etc//hostname", "/etc/../shadow", "/etc/./x", "/proc", "/proc/1/environ", "/sys/class", "/dev/sda", "/etc/a\x00b", "/" + strings.Repeat("a", maxFilePath)} {
		_, err := cleanFilePath(bad)
		assert.Error(t, err, bad)
		assert.Equal(t, codes.InvalidArgument, status.Code(err), bad)
	}
}

func TestSecretsAreRecognisedByNameAndByPlace(t *testing.T) {
	for _, secret := range []string{"/etc/shadow", "/etc/gshadow-", "/etc/ssh/ssh_host_rsa_key", "/home/pi/.ssh/id_ed25519", "/etc/ssl/private/site.key", "/etc/ssl/private", "/etc/NetworkManager/system-connections/home.nmconnection", "/etc/wpa_supplicant/wpa_supplicant.conf", "/var/lib/pi-agent/token", "/etc/pi-controller/tls/server.key", "/home/pi/.aws/credentials", "/home/pi/.netrc", "/srv/site/server.key"} {
		assert.NotEmpty(t, fileSecretReason(secret), secret)
	}
	for _, fine := range []string{"/etc/hostname", "/etc/ssh/ssh_host_rsa_key.pub", "/home/pi/.ssh/id_ed25519.pub", "/home/pi/.ssh/authorized_keys", "/var/lib/pi-agentx/y", "/etc/pi-controllerx"} {
		assert.Empty(t, fileSecretReason(fine), fine)
	}
}

func TestAFolderListsKindsOwnersLinksAndHidesWhatHoldsSecrets(t *testing.T) {
	e := filesNode(t)
	r, err := listFiles(context.Background(), e, &pb.ListFilesRequest{Path: "/etc"})
	require.NoError(t, err)
	got := map[string]*pb.FileEntry{}
	for _, en := range r.Entries {
		got[en.Name] = en
	}
	assert.Equal(t, "file", got["hostname"].Kind)
	assert.EqualValues(t, 6, got["hostname"].Size)
	assert.NotEmpty(t, got["hostname"].Owner)
	assert.NotZero(t, got["hostname"].MtimeUnix)
	assert.Equal(t, "dir", got["ssh"].Kind)
	assert.Equal(t, "link", got["hostname.link"].Kind)
	assert.Equal(t, "hostname", got["hostname.link"].LinkTarget)
	assert.Equal(t, "other", got["pipe"].Kind)
	assert.True(t, got["shadow"].Hidden)
	assert.False(t, got["hostname"].Hidden)
	assert.False(t, r.Truncated)
}

func TestAListingIsCutAtTheLimitAndSaysSo(t *testing.T) {
	e := fakeEnv(t, nil, nil)
	for i := 0; i < maxFileListing+5; i++ {
		writeFile(t, e.fs.root, fmt.Sprintf("srv/f%04d", i), "")
	}
	r, err := listFiles(context.Background(), e, &pb.ListFilesRequest{Path: "/srv"})
	require.NoError(t, err)
	assert.Len(t, r.Entries, maxFileListing)
	assert.True(t, r.Truncated)
}

func TestAFolderOfSecretsIsNotListedAndBadFoldersAreRefused(t *testing.T) {
	e := filesNode(t)
	writeFile(t, e.fs.root, "etc/ssl/private/site.key", "k")
	r, err := listFiles(context.Background(), e, &pb.ListFilesRequest{Path: "/etc/ssl/private"})
	require.NoError(t, err)
	assert.Contains(t, r.Refused, "secrets")
	assert.Empty(t, r.Entries)
	for path, code := range map[string]codes.Code{"/nope": codes.NotFound, "/etc/hostname": codes.InvalidArgument, "/proc": codes.InvalidArgument, "/etc/p": codes.InvalidArgument, "etc": codes.InvalidArgument} {
		_, err := listFiles(context.Background(), e, &pb.ListFilesRequest{Path: path})
		assert.Equal(t, code, status.Code(err), path)
	}
}

func TestATextFileIsReadWithItsDigestAndCanBeEdited(t *testing.T) {
	e := filesNode(t)
	r, err := readFile(context.Background(), e, &pb.ReadFileRequest{Path: "/etc/hostname"})
	require.NoError(t, err)
	assert.Equal(t, "pi-04\n", r.Content)
	assert.Equal(t, "file", r.Kind)
	assert.Len(t, r.Sha256, 64)
	assert.Empty(t, r.Unreadable)
	assert.True(t, r.CanEdit)
	assert.True(t, r.Critical, "a system file is critical unless it is in a harmless place")
	f, _ := readFile(context.Background(), e, &pb.ReadFileRequest{Path: "/etc/fstab"})
	assert.True(t, f.Critical, "a file that can stop the node is marked")
}

func TestWhatIsNotShownSaysWhy(t *testing.T) {
	e := filesNode(t)
	for path, want := range map[string]string{
		"/etc/shadow":                   "hidden",
		"/etc/ssh/ssh_host_ed25519_key": "hidden",
		"/home/pi/.ssh/id_ed25519":      "hidden",
		"/home/pi/.aws/credentials":     "hidden",
		"/var/lib/pi-agent/token":       "hidden",
		"/etc/blob":                     "NUL",
		"/etc/latin":                    "UTF-8",
		"/etc/big":                      "larger than 256 KiB",
		"/etc/hostname.link":            "link",
		"/etc/pipe":                     "not a regular file",
	} {
		r, err := readFile(context.Background(), e, &pb.ReadFileRequest{Path: path})
		require.NoError(t, err, path)
		assert.Contains(t, r.Unreadable, want, path)
		assert.Empty(t, r.Content, path+": nothing is shown")
		assert.Empty(t, r.Sha256, path)
		assert.False(t, r.CanEdit, path)
	}
	l, _ := readFile(context.Background(), e, &pb.ReadFileRequest{Path: "/etc/hostname.link"})
	assert.Equal(t, "hostname", l.LinkTarget)
	pub, _ := readFile(context.Background(), e, &pb.ReadFileRequest{Path: "/etc/ssh/ssh_host_ed25519_key.pub"})
	assert.Equal(t, "public", pub.Content, "the public half is plain text")
}

func TestAFileReachedThroughALinkedFolderIsHeldToTheSameRules(t *testing.T) {
	e := filesNode(t)
	_, err := readFile(context.Background(), e, &pb.ReadFileRequest{Path: "/etc/p/1/environ"})
	assert.Error(t, err, "a link into /proc is refused")
	_, err = readFile(context.Background(), e, &pb.ReadFileRequest{Path: "/etc/nothing"})
	assert.Equal(t, codes.NotFound, status.Code(err))
	_, err = readFile(context.Background(), e, &pb.ReadFileRequest{Path: "/proc/cpuinfo"})
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
}

func TestWhatAClusterNodeHoldsIsHiddenAndAnSshFolderIsAnAllowList(t *testing.T) {
	for _, secret := range []string{
		"/etc/rancher/k3s/k3s.yaml", "/var/lib/rancher/k3s/server/token", "/var/lib/rancher/k3s/server/node-token", "/home/pi/k3s.yaml",
		"/etc/wireguard/wg0.conf", "/etc/openvpn/client.conf", "/etc/letsencrypt/live/x/privkey.pem",
		"/boot/firmware/user-data", "/boot/firmware/wpa_supplicant.conf", "/boot/firmware/firstrun.sh", "/etc/cloud/cloud.cfg.d/90_dpkg.cfg", "/var/lib/cloud/instance/user-data.txt", "/etc/netplan/50-cloud-init.yaml",
		"/home/pi/.ssh/github", "/home/pi/.ssh/id_custom", "/home/pi/.ssh/anything_else", "/root/.ssh/deploy",
		"/home/pi/.bash_history", "/root/.zsh_history", "/home/pi/.mysql_history", "/srv/app/.env", "/srv/app/.env.production", "/srv/app/prod.env", "/etc/ssl/site.pfx",
	} {
		assert.NotEmpty(t, fileSecretReason(secret), secret)
	}
	for _, fine := range []string{"/home/pi/.ssh/authorized_keys", "/home/pi/.ssh/known_hosts", "/home/pi/.ssh/config", "/home/pi/.ssh/github.pub", "/home/pi/.ssh", "/etc/rancherx/y", "/etc/netplanx", "/boot/firmware/config.txt", "/boot/firmware/cmdline.txt"} {
		assert.Empty(t, fileSecretReason(fine), fine)
	}
}

func TestAHardLinkToAFileIsNotReadBecauseItCouldBeAHiddenOne(t *testing.T) {
	e := filesNode(t)
	require.NoError(t, os.Link(filepath.Join(e.fs.root, "etc/shadow"), filepath.Join(e.fs.root, "etc/innocent.txt")))
	r, err := readFile(context.Background(), e, &pb.ReadFileRequest{Path: "/etc/innocent.txt"})
	require.NoError(t, err)
	assert.Contains(t, r.Unreadable, "more than one hard link")
	assert.Empty(t, r.Content)
	assert.False(t, r.CanEdit)
}

func TestALinkedFolderThatLeadsToAHiddenFolderIsRefusedForListingAndReading(t *testing.T) {
	e := filesNode(t)
	writeFile(t, e.fs.root, "etc/ssl/private/site.key", "k")
	writeFile(t, e.fs.root, "etc/ssl/private/notes.txt", "n")
	require.NoError(t, os.MkdirAll(filepath.Join(e.fs.root, "srv"), 0o755))
	require.NoError(t, os.Symlink("../etc/ssl/private", filepath.Join(e.fs.root, "srv/shortcut")))
	l, err := listFiles(context.Background(), e, &pb.ListFilesRequest{Path: "/srv/shortcut"})
	require.NoError(t, err)
	assert.NotEmpty(t, l.Refused)
	assert.Empty(t, l.Entries)
	r, err := readFile(context.Background(), e, &pb.ReadFileRequest{Path: "/srv/shortcut/notes.txt"})
	require.NoError(t, err)
	assert.Empty(t, r.Content, "a plain name in a hidden folder is still not shown")
	assert.NotEmpty(t, r.Unreadable)
}

func TestAFolderSwappedForALinkAfterTheChecksIsCaughtWhenTheFileIsOpened(t *testing.T) {
	e := filesNode(t)
	writeFile(t, e.fs.root, "etc/ssl/private/key.txt", "private")
	writeFile(t, e.fs.root, "srv/data/key.txt", "harmless")
	afterFileCheck = func() {
		dir := filepath.Join(e.fs.root, "srv/data")
		_ = os.RemoveAll(dir)
		_ = os.Symlink("../etc/ssl/private", dir)
	}
	t.Cleanup(func() { afterFileCheck = func() {} })
	r, err := readFile(context.Background(), e, &pb.ReadFileRequest{Path: "/srv/data/key.txt"})
	require.NoError(t, err)
	assert.Empty(t, r.Content, "the swapped folder is not read")
	assert.Contains(t, r.Unreadable, "not shown")

	afterFileCheck = func() {} // and the same swap on a listing
	writeFile(t, e.fs.root, "srv/other/x", "x")
	afterFileCheck = func() {
		dir := filepath.Join(e.fs.root, "srv/other")
		_ = os.RemoveAll(dir)
		_ = os.Symlink("../etc/ssl/private", dir)
	}
	l, err := listFiles(context.Background(), e, &pb.ListFilesRequest{Path: "/srv/other"})
	require.NoError(t, err)
	assert.Empty(t, l.Entries)
	assert.NotEmpty(t, l.Refused)
}
