package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pb "github.com/dsyorkd/pi-controller/proto"
)

const bindTable = `22 1 8:1 / / rw,relatime - ext4 /dev/sda1 rw
40 22 8:1 /etc/ssl/private /srv/open rw,relatime - ext4 /dev/sda1 rw
41 22 8:1 /etc/ssl/private /srv/with\040space rw,relatime - ext4 /dev/sda1 rw
42 22 8:1 /srv/open /srv/again rw,relatime - ext4 /dev/sda1 rw
43 22 8:1 /var/lib/rancher /srv/cluster rw,relatime - ext4 /dev/sda1 rw
44 22 8:1 /home/pi/docs /srv/docs rw,relatime - ext4 /dev/sda1 rw
45 22 0:5 / /srv/procview rw - proc proc rw
`

func bindNode(t *testing.T) sysEnv {
	t.Helper()
	e := filesNode(t)
	for _, f := range []string{"etc/ssl/private/x.txt", "var/lib/rancher/token", "srv/open/x.txt", "srv/with space/x.txt", "srv/again/x.txt", "srv/cluster/token", "srv/docs/a.txt", "home/pi/docs/a.txt", "etc/plain.txt"} {
		writeFile(t, e.fs.root, f, "data")
	}
	writeFile(t, e.fs.root, "proc/self/mountinfo", bindTable)
	return e
}

func TestWhereAPathReallyComesFromIsWorkedOutFromTheMountTable(t *testing.T) {
	rows, err := readMounts(bindNode(t))
	require.NoError(t, err)
	assert.Contains(t, bindPaths(rows, "/srv/open/x.txt"), "/etc/ssl/private/x.txt")
	assert.Contains(t, bindPaths(rows, "/srv/with space/x.txt"), "/etc/ssl/private/x.txt", "the kernel's \\040 is a space")
	assert.Contains(t, bindPaths(rows, "/srv/again/x.txt"), "/srv/open/x.txt")
	assert.Contains(t, bindPaths(rows, "/srv/again/x.txt"), "/etc/ssl/private/x.txt", "a bind of a bind is followed")
	assert.Contains(t, bindPaths(rows, "/srv/docs/a.txt"), "/home/pi/docs/a.txt")
	assert.Empty(t, bindPaths(rows, "/etc/plain.txt"))
	assert.Empty(t, bindPaths(rows, "/"))
}

func TestABindMountOfAHiddenPlaceIsNotListedReadOrEdited(t *testing.T) {
	e := bindNode(t)
	ctx := context.Background()
	for _, dir := range []string{"/srv/open", "/srv/with space", "/srv/again", "/srv/cluster"} {
		l, err := listFiles(ctx, e, &pb.ListFilesRequest{Path: dir})
		assert.Error(t, err, dir)
		if err == nil {
			assert.Empty(t, l.Entries, dir)
		}
	}
	for _, f := range []string{"/srv/open/x.txt", "/srv/with space/x.txt", "/srv/again/x.txt", "/srv/cluster/token"} {
		r, err := readFile(ctx, e, &pb.ReadFileRequest{Path: f})
		if err == nil {
			assert.Empty(t, r.Content, f)
			assert.NotEmpty(t, r.Unreadable, f)
		}
	}
	// the folder that holds the mount points marks them hidden
	l, err := listFiles(ctx, e, &pb.ListFilesRequest{Path: "/srv"})
	require.NoError(t, err)
	hidden := map[string]bool{}
	for _, en := range l.Entries {
		hidden[en.Name] = en.Hidden
	}
	assert.True(t, hidden["open"])
	assert.True(t, hidden["with space"])
	assert.True(t, hidden["again"])
	assert.True(t, hidden["cluster"])
	assert.False(t, hidden["docs"], "a bind mount of an ordinary folder is shown")
}

func TestAPseudoFileSystemMountedAnywhereIsNotBrowsed(t *testing.T) {
	e := bindNode(t)
	writeFile(t, e.fs.root, "srv/procview/version", "Linux")
	_, err := listFiles(context.Background(), e, &pb.ListFilesRequest{Path: "/srv/procview"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "proc file system")
	assert.Contains(t, fileLoad(e, fileWrite{path: "/srv/procview/version", text: "x", baseSum: sumOf([]byte("Linux"))}).refused, "proc file system")
}

func TestABindMountOfAnOrdinaryFolderStillWorksForReadingAndTheEditor(t *testing.T) {
	e := bindNode(t)
	r, err := readFile(context.Background(), e, &pb.ReadFileRequest{Path: "/srv/docs/a.txt"})
	require.NoError(t, err)
	assert.Equal(t, "data", r.Content)
	ce := &changeEnv{sysEnv: e}
	st := fileLoad(ce.sysEnv, fileWrite{path: "/srv/docs/a.txt", text: "new", baseSum: sumOf([]byte("data"))})
	assert.Empty(t, st.refused)
}

func TestTheEditorRefusesAFileOnABindMountOfAHiddenPlaceAndWritesNothing(t *testing.T) {
	e := bindNode(t)
	for _, p := range []string{"/srv/open/x.txt", "/srv/open/new.txt", "/srv/cluster/token", "/srv/again/x.txt"} {
		st := fileLoad(e, fileWrite{path: p, text: "changed", baseSum: sumOf([]byte("data"))})
		assert.Contains(t, st.refused, "bind mount", p)
	}
	b, err := os.ReadFile(filepath.Join(e.fs.root, "etc/ssl/private/x.txt"))
	require.NoError(t, err)
	assert.Equal(t, "data", string(b))
}

func TestAMountTableThatCannotBeReadRefusesInsteadOfGuessing(t *testing.T) {
	e := filesNode(t)
	require.NoError(t, os.MkdirAll(filepath.Join(e.fs.root, "proc/self/mountinfo"), 0o755)) // reading a folder fails
	_, err := readFile(context.Background(), e, &pb.ReadFileRequest{Path: "/etc/hostname"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "mount table")
	assert.Contains(t, fileLoad(e, fileWrite{path: "/etc/hostname", text: "x\n", baseSum: sumOf([]byte("pi-04\n"))}).refused, "mount table")
}

func TestANodeWithNoMountTableHasNoBindMountsToWorryAbout(t *testing.T) {
	e := filesNode(t)
	r, err := readFile(context.Background(), e, &pb.ReadFileRequest{Path: "/etc/hostname"})
	require.NoError(t, err)
	assert.Equal(t, "pi-04\n", r.Content)
}
