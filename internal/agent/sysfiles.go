package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/user"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// The node's file browser: a directory listing and one text file, read only. What it will not show is decided here,
// by the node, whatever the page sends: pseudo file systems (reading them can hang or change things), files that hold
// secrets, anything that is not plain text, and anything larger than a screenful of configuration.

const (
	maxFileListing = 1000
	maxFileText    = 256 << 10
	maxFilePath    = 4096
	fileOpWait     = 8 * time.Second
)

// filePseudoRoots are not browsed at all.
var filePseudoRoots = []string{"/proc", "/sys", "/dev"}

// fileSecretPrefixes hold secrets, or this program's own keys, tokens and data: listed as hidden, never read or written.
var fileSecretPrefixes = []string{
	"/etc/ssl/private", "/etc/NetworkManager/system-connections", "/etc/wpa_supplicant", "/etc/pi-controller", "/etc/pi/",
	"/var/lib/pi-agent", "/var/lib/pi-controller", "/var/lib/pi/",
}

// fileSecretBases are file names that hold secrets wherever they are.
var fileSecretBases = []string{"shadow", "shadow-", "gshadow", "gshadow-", ".pgpass", ".netrc", ".git-credentials"}

// fileSecretDirs are folders of secrets in a home directory: everything under one is hidden.
var fileSecretDirs = []string{".aws", ".kube", ".docker", ".gnupg", ".password-store"}

func underRoot(p, root string) bool {
	return p == root || strings.HasPrefix(p, strings.TrimSuffix(root, "/")+"/")
}

// cleanFilePath accepts an absolute path that is already clean.
func cleanFilePath(p string) (string, error) {
	switch {
	case p == "" || len(p) > maxFilePath:
		return "", status.Error(codes.InvalidArgument, "the path is empty or too long")
	case !strings.HasPrefix(p, "/") || strings.ContainsRune(p, 0) || path.Clean(p) != p:
		return "", status.Error(codes.InvalidArgument, "the path must be absolute and clean (no .., no //, no trailing /)")
	}
	for _, r := range filePseudoRoots {
		if underRoot(p, r) {
			return "", status.Error(codes.InvalidArgument, p+" is not browsed here: it is not made of files on a disk")
		}
	}
	return p, nil
}

// fileSecretReason says why a path is never shown or written, or "" when it may be.
func fileSecretReason(p string) string {
	for _, r := range fileSecretPrefixes {
		if underRoot(p, r) {
			return "this location holds secrets or this node's own keys and data"
		}
	}
	base := path.Base(p)
	for _, b := range fileSecretBases {
		if base == b {
			return "this file holds secrets"
		}
	}
	for _, comp := range strings.Split(p, "/") {
		for _, d := range fileSecretDirs {
			if comp == d {
				return "this location holds secrets"
			}
		}
	}
	dir := path.Base(path.Dir(p))
	switch {
	case strings.HasPrefix(base, "ssh_host_") && strings.HasSuffix(base, "_key"):
		return "this is an SSH host private key"
	case dir == ".ssh" && strings.HasPrefix(base, "id_") && !strings.HasSuffix(base, ".pub"):
		return "this is an SSH private key"
	case strings.HasSuffix(base, ".key") || strings.HasSuffix(base, ".pem") && strings.Contains(base, "key"):
		return "this looks like a private key"
	}
	return ""
}

// fileReal resolves the folders in front of the last name, so a link through a folder cannot reach a place that the
// path itself would be refused for. The last name is not followed.
func fileReal(e sysEnv, p string) (string, error) {
	dir, err := filepath.EvalSymlinks(e.fs.path(path.Dir(p)))
	if err != nil {
		return "", err
	}
	return inRoot(e, path.Join(dir, path.Base(p)))
}

// fileRealFull resolves every name in the path, the last one too: the folder a link leads to is the one listed.
func fileRealFull(e sysEnv, p string) (string, error) {
	full, err := filepath.EvalSymlinks(e.fs.path(p))
	if err != nil {
		return "", err
	}
	return inRoot(e, full)
}

// inRoot turns a resolved path back into the node's own path.
func inRoot(e sysEnv, resolved string) (string, error) {
	root, rerr := filepath.EvalSymlinks(e.fs.root)
	if rerr != nil {
		root = e.fs.root
	}
	rel := strings.TrimPrefix(resolved, strings.TrimSuffix(root, "/"))
	if rel == "" {
		rel = "/"
	}
	if !strings.HasPrefix(rel, "/") || (root != "/" && !strings.HasPrefix(resolved, root)) {
		return "", errors.New("it leads outside this node's file system")
	}
	return rel, nil
}

// fileGuard cleans the path and applies the refusals that hold for listing, reading and writing alike.
func fileGuard(e sysEnv, p string) (clean, real string, err error) {
	if clean, err = cleanFilePath(p); err != nil {
		return "", "", err
	}
	if clean == "/" {
		return "/", "/", nil
	}
	if real, err = fileReal(e, clean); err != nil {
		return "", "", status.Error(codes.NotFound, "no such folder: "+err.Error())
	}
	if _, perr := cleanFilePath(real); perr != nil {
		return "", "", status.Error(codes.InvalidArgument, p+" leads into a place that is not browsed here")
	}
	return clean, real, nil
}

var (
	nameCache  = map[string]string{}
	nameCacheM = make(chan struct{}, 1)
)

// ownerNames turns a numeric owner and group into names, with the number where there is no name.
func ownerNames(fi os.FileInfo) (owner, group string) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return "", ""
	}
	return nameOf("u", strconv.FormatUint(uint64(st.Uid), 10)), nameOf("g", strconv.FormatUint(uint64(st.Gid), 10))
}

func nameOf(kind, id string) string {
	nameCacheM <- struct{}{}
	defer func() { <-nameCacheM }()
	if n, ok := nameCache[kind+id]; ok {
		return n
	}
	n := id
	if kind == "u" {
		if u, err := user.LookupId(id); err == nil {
			n = u.Username
		}
	} else if g, err := user.LookupGroupId(id); err == nil {
		n = g.Name
	}
	if len(nameCache) < 4096 {
		nameCache[kind+id] = n
	}
	return n
}

func fileKind(m os.FileMode) string {
	switch {
	case m.IsRegular():
		return "file"
	case m.IsDir():
		return "dir"
	case m&os.ModeSymlink != 0:
		return "link"
	}
	return "other"
}

func fileEntry(e sysEnv, dirPath, name string, fi os.FileInfo) *pb.FileEntry {
	full := path.Join(dirPath, name)
	owner, group := ownerNames(fi)
	en := &pb.FileEntry{Name: cleanShown(name, 255), Kind: fileKind(fi.Mode()), Size: fi.Size(), Mode: uint32(fi.Mode().Perm()), Owner: owner, Group: group, MtimeUnix: fi.ModTime().Unix(), Hidden: fileSecretReason(full) != ""}
	if fi.Mode()&os.ModeSymlink != 0 {
		if t, err := os.Readlink(e.fs.path(full)); err == nil {
			en.LinkTarget = cleanShown(t, 512)
		}
	}
	return en
}

// withFileDeadline runs one file system call that could hang (a dead network share) and gives up after a while.
func withFileDeadline[T any](ctx context.Context, f func() (T, error)) (T, error) {
	type res struct {
		v   T
		err error
	}
	ch := make(chan res, 1)
	go func() { v, err := f(); ch <- res{v, err} }()
	ctx, cancel := context.WithTimeout(ctx, fileOpWait)
	defer cancel()
	select {
	case r := <-ch:
		return r.v, r.err
	case <-ctx.Done():
		var zero T
		return zero, errors.New("the file system did not answer in time")
	}
}

func listDir(e sysEnv, dirPath string) (*pb.ListFilesResponse, error) {
	des, err := os.ReadDir(e.fs.path(dirPath))
	if err != nil {
		return nil, err
	}
	out := &pb.ListFilesResponse{Path: dirPath}
	for _, de := range des {
		if len(out.Entries) >= maxFileListing {
			out.Truncated = true
			break
		}
		if fi, err := de.Info(); err == nil {
			out.Entries = append(out.Entries, fileEntry(e, dirPath, de.Name(), fi))
		}
	}
	return out, nil
}

// listFiles lists one folder.
func listFiles(ctx context.Context, e sysEnv, req *pb.ListFilesRequest) (*pb.ListFilesResponse, error) {
	clean, real, err := fileGuard(e, req.GetPath())
	if err != nil {
		return nil, err
	}
	if clean != "/" {
		var rerr error
		if real, rerr = fileRealFull(e, clean); rerr != nil {
			return nil, status.Error(codes.NotFound, "no such folder")
		}
		if _, perr := cleanFilePath(real); perr != nil {
			return nil, status.Error(codes.InvalidArgument, clean+" leads into a place that is not browsed here")
		}
		if fi, err := os.Stat(e.fs.path(real)); err != nil {
			return nil, status.Error(codes.NotFound, "no such folder")
		} else if !fi.IsDir() {
			return nil, status.Error(codes.InvalidArgument, clean+" is not a folder")
		}
	}
	if why := fileSecretReason(real); why != "" {
		return &pb.ListFilesResponse{Path: clean, Refused: why + "; its contents are not listed"}, nil
	}
	out, err := withFileDeadline(ctx, func() (*pb.ListFilesResponse, error) { return listDir(e, real) })
	if err != nil {
		return &pb.ListFilesResponse{Path: clean, Refused: "the folder could not be listed: " + err.Error()}, nil
	}
	out.Path = clean
	return out, nil
}

// readText reads a regular file without following a link in the last name or waiting on a pipe.
func readText(full string) ([]byte, error) {
	f, err := os.OpenFile(full, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, maxFileText+1))
}

// fileText says whether the bytes are text to show: valid UTF-8 without NUL bytes.
func fileText(b []byte) string {
	switch {
	case len(b) > maxFileText:
		return fmt.Sprintf("larger than %d KiB", maxFileText>>10)
	case strings.IndexByte(string(b), 0) >= 0:
		return "not text (it holds NUL bytes)"
	case !utf8.Valid(b):
		return "not text (it is not valid UTF-8)"
	}
	return ""
}

// readFile reads one file's text and says whether it could be edited.
func readFile(ctx context.Context, e sysEnv, req *pb.ReadFileRequest) (*pb.ReadFileResponse, error) {
	clean, real, err := fileGuard(e, req.GetPath())
	if err != nil {
		return nil, err
	}
	full := e.fs.path(real)
	fi, err := withFileDeadline(ctx, func() (os.FileInfo, error) { return os.Lstat(full) })
	if errors.Is(err, os.ErrNotExist) {
		return nil, status.Error(codes.NotFound, "no such file")
	}
	if err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	r := &pb.ReadFileResponse{Path: clean, Kind: fileKind(fi.Mode()), Size: fi.Size(), Mode: uint32(fi.Mode().Perm()), MtimeUnix: fi.ModTime().Unix(), Critical: fileCritical(real)}
	r.Owner, r.Group = ownerNames(fi)
	r.EditRefusal = fileEditRefusal(real, fi, nil)
	switch {
	case fi.Mode()&os.ModeSymlink != 0:
		t, _ := os.Readlink(full)
		r.LinkTarget = cleanShown(t, 512)
		r.Unreadable = "this is a link; open the file it points to"
	case !fi.Mode().IsRegular():
		r.Unreadable = "this is not a regular file"
	case fileSecretReason(real) != "":
		r.Unreadable = "hidden: " + fileSecretReason(real)
	default:
		b, err := withFileDeadline(ctx, func() ([]byte, error) { return readText(full) })
		switch {
		case err != nil:
			r.Unreadable = "could not be read: " + err.Error()
		case fileText(b) != "":
			r.Unreadable = fileText(b)
		default:
			sum := sha256.Sum256(b)
			r.Content, r.Sha256 = string(b), hex.EncodeToString(sum[:])
			r.Size = int64(len(b))
		}
	}
	r.CanEdit = r.EditRefusal == "" && r.Unreadable == ""
	return r, nil
}

// fileCritical says whether a file can stop the node or lock the person out when it is wrong.
func fileCritical(p string) bool {
	for _, pre := range []string{"/etc/fstab", "/etc/sudoers", "/etc/ssh/", "/etc/passwd", "/etc/group", "/etc/pam.d/", "/etc/security/", "/etc/systemd/", "/etc/default/grub", "/etc/network/", "/etc/netplan/", "/boot/"} {
		if p == strings.TrimSuffix(pre, "/") || strings.HasPrefix(p, pre) || (pre == "/etc/sudoers" && strings.HasPrefix(p, "/etc/sudoers.d/")) {
			return true
		}
	}
	return false
}

// fileEditRefusal is why a file is not edited from here, or "". text is the bytes about to be written, when there are some.
func fileEditRefusal(p string, fi os.FileInfo, text []byte) string {
	switch {
	case fileSecretReason(p) != "":
		return fileSecretReason(p) + ", so it is not edited here"
	case fi == nil:
		return ""
	case fi.Mode()&os.ModeSymlink != 0:
		return "this is a link; edit the file it points to"
	case !fi.Mode().IsRegular():
		return "only regular files are edited"
	case fi.Size() > maxFileText:
		return fmt.Sprintf("larger than %d KiB", maxFileText>>10)
	}
	if text != nil {
		return fileText(text)
	}
	return ""
}

// ListFiles lists one folder on the node.
func (s *AgentService) ListFiles(ctx context.Context, req *pb.ListFilesRequest) (*pb.ListFilesResponse, error) {
	return listFiles(ctx, realSysEnv(), req)
}

// ReadFile reads one text file on the node.
func (s *AgentService) ReadFile(ctx context.Context, req *pb.ReadFileRequest) (*pb.ReadFileResponse, error) {
	return readFile(ctx, realSysEnv(), req)
}
