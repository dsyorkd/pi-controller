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
	"slices"
	"sort"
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
	// cluster, VPN and certificate secrets
	"/etc/rancher", "/var/lib/rancher", "/etc/kubernetes", "/etc/wireguard", "/etc/openvpn", "/etc/letsencrypt", "/etc/samba/private", "/etc/ppp/chap-secrets", "/etc/ppp/pap-secrets",
	// first-boot and cloud-init files that can hold passwords and Wi-Fi passphrases; netplan keeps Wi-Fi passphrases in plain text
	"/etc/cloud", "/var/lib/cloud", "/etc/netplan",
	"/boot/firmware/user-data", "/boot/user-data", "/boot/firmware/wpa_supplicant.conf", "/boot/wpa_supplicant.conf",
	"/boot/firmware/custom.toml", "/boot/custom.toml", "/boot/firmware/firstrun.sh", "/boot/firstrun.sh",
}

// fileSecretBases are file names that hold secrets wherever they are.
var fileSecretBases = []string{
	"shadow", "shadow-", "gshadow", "gshadow-", ".pgpass", ".netrc", ".git-credentials", ".htpasswd",
	"k3s.yaml", "node-token", "agent-token", "kubeconfig",
	".bash_history", ".zsh_history", ".sh_history", ".python_history", ".mysql_history", ".psql_history", ".node_repl_history", ".lesshst", ".viminfo",
}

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
	if r := secretPlace(p); r != "" {
		return r
	}
	return secretName(p, path.Base(p))
}

// secretPlace judges the folder part of a path: hidden prefixes, names and folders.
func secretPlace(p string) string {
	for _, r := range fileSecretPrefixes {
		if underRoot(p, r) {
			return "this location holds secrets or this node's own keys and data"
		}
	}
	if slices.Contains(fileSecretBases, path.Base(p)) {
		return "this file holds secrets"
	}
	for _, comp := range strings.Split(p, "/") {
		if slices.Contains(fileSecretDirs, comp) {
			return "this location holds secrets"
		}
	}
	return ""
}

// secretName judges the last name of a path: keys, environment files and key stores.
func secretName(p, base string) string {
	switch {
	case strings.HasPrefix(base, "ssh_host_") && strings.HasSuffix(base, "_key"):
		return "this is an SSH host private key"
	case inSSHDir(p) && !sshPublicName(base):
		return "this is in an .ssh folder and is not a public key, a known-hosts list or a client config, so it may be a private key"
	case base == ".env" || strings.HasPrefix(base, ".env.") || strings.HasSuffix(base, ".env"):
		return "this is an environment file, which usually holds passwords and tokens"
	case strings.HasSuffix(base, ".key") || strings.HasSuffix(base, ".pem") && strings.Contains(base, "key"):
		return "this looks like a private key"
	case strings.HasSuffix(base, ".pfx") || strings.HasSuffix(base, ".p12") || strings.HasSuffix(base, ".jks"):
		return "this is a key store"
	}
	return ""
}

// inSSHDir says a path is inside a folder called .ssh (the folder itself may be listed).
func inSSHDir(p string) bool {
	parts := strings.Split(p, "/")
	for _, c := range parts[:len(parts)-1] {
		if c == ".ssh" {
			return true
		}
	}
	return false
}

// sshPublicName says a file in an .ssh folder is one that is shown: the allow-list, not a list of private key names,
// because a key can be called anything.
func sshPublicName(base string) bool {
	switch base {
	case "authorized_keys", "authorized_keys2", "known_hosts", "config":
		return true
	}
	return strings.HasSuffix(base, ".pub")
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
func fileGuard(e sysEnv, p string) (clean, resolved string, err error) {
	if clean, err = cleanFilePath(p); err != nil {
		return "", "", err
	}
	if clean == "/" {
		return "/", "/", nil
	}
	if resolved, err = fileReal(e, clean); err != nil {
		return "", "", status.Error(codes.NotFound, "no such folder: "+err.Error())
	}
	if _, perr := cleanFilePath(resolved); perr != nil {
		return "", "", status.Error(codes.InvalidArgument, p+" leads into a place that is not browsed here")
	}
	if why := bindRefusal(e, resolved); why != "" {
		return "", "", status.Error(codes.InvalidArgument, why)
	}
	return clean, resolved, nil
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

func fileEntry(e sysEnv, mounts []mountRow, dirPath, name string, fi os.FileInfo) *pb.FileEntry {
	full := path.Join(dirPath, name)
	owner, group := ownerNames(fi)
	en := &pb.FileEntry{Name: cleanShown(name, 255), Kind: fileKind(fi.Mode()), Size: fi.Size(), Mode: uint32(fi.Mode().Perm()), Owner: owner, Group: group, MtimeUnix: fi.ModTime().Unix(), Hidden: fileSecretReason(full) != "" || bindReasonIn(mounts, full) != ""}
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
	d, err := openChecked(e, dirPath, true)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	des, err := d.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	sort.Slice(des, func(i, j int) bool { return des[i].Name() < des[j].Name() })
	out := &pb.ListFilesResponse{Path: dirPath}
	mounts, merr := readMounts(e)
	if merr != nil {
		mounts = nil // an unreadable table already refused the folder itself
	}
	for _, de := range des {
		if len(out.Entries) >= maxFileListing {
			out.Truncated = true
			break
		}
		if fi, err := de.Info(); err == nil {
			out.Entries = append(out.Entries, fileEntry(e, mounts, dirPath, de.Name(), fi))
		}
	}
	return out, nil
}

// listFiles lists one folder.
func listFiles(ctx context.Context, e sysEnv, req *pb.ListFilesRequest) (*pb.ListFilesResponse, error) {
	clean, resolved, err := fileGuard(e, req.GetPath())
	if err != nil {
		return nil, err
	}
	if clean != "/" {
		var rerr error
		if resolved, rerr = fileRealFull(e, clean); rerr != nil {
			return nil, status.Error(codes.NotFound, "no such folder")
		}
		if _, perr := cleanFilePath(resolved); perr != nil {
			return nil, status.Error(codes.InvalidArgument, clean+" leads into a place that is not browsed here")
		}
		if fi, err := os.Stat(e.fs.path(resolved)); err != nil {
			return nil, status.Error(codes.NotFound, "no such folder")
		} else if !fi.IsDir() {
			return nil, status.Error(codes.InvalidArgument, clean+" is not a folder")
		}
	}
	if why := fileSecretReason(resolved); why != "" {
		return &pb.ListFilesResponse{Path: clean, Refused: why + "; its contents are not listed"}, nil
	}
	out, err := withFileDeadline(ctx, func() (*pb.ListFilesResponse, error) { return listDir(e, resolved) })
	if err != nil {
		return &pb.ListFilesResponse{Path: clean, Refused: "the folder could not be listed: " + err.Error()}, nil
	}
	out.Path = clean
	return out, nil
}

// afterFileCheck is called between the path checks and the open; a test uses it to swap a folder for a link.
var afterFileCheck = func() { /* nothing to do outside tests */ }

// openChecked opens a path without following a link in the last name or waiting on a pipe, and then asks the
// kernel what was really opened (/proc/self/fd): the folder that was checked can have been swapped for a link in
// between, so the pseudo-root and secret rules are applied again to the result. A file with more than one hard
// link is refused, because a link to a hidden file looks just like any other name.
func openChecked(e sysEnv, resolved string, wantDir bool) (*os.File, error) {
	afterFileCheck()
	flags := os.O_RDONLY | syscall.O_NOFOLLOW | syscall.O_NONBLOCK
	if wantDir {
		flags |= syscall.O_DIRECTORY
	}
	f, err := os.OpenFile(e.fs.path(resolved), flags, 0)
	if err != nil {
		return nil, err
	}
	opened, err := os.Readlink("/proc/self/fd/" + strconv.Itoa(int(f.Fd())))
	if err == nil {
		opened, err = inRoot(e, opened)
	}
	if err != nil {
		f.Close()
		return nil, errors.New("what was opened could not be confirmed")
	}
	if _, perr := cleanFilePath(opened); perr != nil || fileSecretReason(opened) != "" || bindRefusal(e, opened) != "" {
		f.Close()
		return nil, errors.New("the path led somewhere that is not shown, so nothing was read")
	}
	if fi, serr := f.Stat(); serr == nil && !wantDir {
		if st, ok := fi.Sys().(*syscall.Stat_t); ok && st.Nlink > 1 {
			f.Close()
			return nil, errors.New("the file has more than one hard link, so it is not shown: a link to a hidden file looks the same")
		}
	}
	return f, nil
}

// readText reads a regular file that openChecked accepts.
func readText(e sysEnv, resolved string) ([]byte, error) {
	f, err := openChecked(e, resolved, false)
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
	clean, resolved, err := fileGuard(e, req.GetPath())
	if err != nil {
		return nil, err
	}
	full := e.fs.path(resolved)
	fi, err := withFileDeadline(ctx, func() (os.FileInfo, error) { return os.Lstat(full) })
	if errors.Is(err, os.ErrNotExist) {
		return nil, status.Error(codes.NotFound, "no such file")
	}
	if err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	r := &pb.ReadFileResponse{Path: clean, Kind: fileKind(fi.Mode()), Size: fi.Size(), Mode: uint32(fi.Mode().Perm()), MtimeUnix: fi.ModTime().Unix(), Critical: fileCritical(resolved)}
	r.Owner, r.Group = ownerNames(fi)
	r.EditRefusal = fileEditRefusal(resolved, fi, nil)
	switch {
	case fi.Mode()&os.ModeSymlink != 0:
		t, _ := os.Readlink(full)
		r.LinkTarget = cleanShown(t, 512)
		r.Unreadable = "this is a link; open the file it points to"
	case !fi.Mode().IsRegular():
		r.Unreadable = "this is not a regular file"
	case fileSecretReason(resolved) != "":
		r.Unreadable = "hidden: " + fileSecretReason(resolved)
	default:
		b, err := withFileDeadline(ctx, func() ([]byte, error) { return readText(e, resolved) })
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

// fileHarmlessPlaces are folders whose files no part of the system runs as root or reads at start-up: a mistake there
// costs only that file. Everything else on the node is treated as critical, because a list of dangerous places always
// misses one (/opt, where root services often run programs from; cron.d, ld.so.preload, profile.d, rc.local, polkit, udev, modprobe.d, apt hooks, dispatcher scripts ...).
var fileHarmlessPlaces = []string{"/home/", "/srv/", "/mnt/", "/media/", "/tmp/", "/var/tmp/"}

// fileShellStartup are the files in a home folder that the person's shell runs at login; they are not harmless.
var fileShellStartup = map[string]bool{".bashrc": true, ".profile": true, ".bash_profile": true, ".bash_login": true, ".bash_logout": true, ".zshrc": true, ".zprofile": true, ".zshenv": true, ".zlogin": true, ".pam_environment": true, ".xprofile": true, ".xinitrc": true}

// fileCritical says whether a file can stop the node, lock the person out, or run code as root when it is wrong or
// changed by someone else. It is true for every file except those in a place known to be harmless.
func fileCritical(p string) bool {
	if inSSHDir(p) {
		return true
	}
	for _, pre := range fileHarmlessPlaces {
		if strings.HasPrefix(p, pre) {
			return strings.HasPrefix(pre, "/home/") && fileShellStartup[path.Base(p)]
		}
	}
	return true
}

// fileEditRefusal is why a file is not edited from here, or "". text is the bytes about to be written, when there are some.
func fileEditRefusal(p string, fi os.FileInfo, text []byte) string {
	switch {
	case fileSecretReason(p) != "":
		return fileSecretReason(p) + ", so it is not edited here"
	case inSSHDir(p) && path.Base(p) != "authorized_keys" && path.Base(p) != "config":
		return "only authorized_keys and config are edited in an .ssh folder"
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
