package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// The file server shares one folder over SMB (Samba), so Macs, Windows PCs and phones can use it as a network drive.
//
// What it will and will not do:
//   - There is no guest access. One account, named by the caller, with the password the caller gives (the page makes
//     it and shows it once). The share is not browsable by anyone who has not signed in.
//   - The container sees one folder and nothing else of the node. The folder is either the agent's own
//     "fileserver-files" folder, or one the caller names, which must sit under a place disks are mounted (/srv, /mnt
//     or /media), exist, and not be reached through a link that leads elsewhere. System paths are refused.
//   - Removing the app never touches the files. Removal deletes only the app's own folder (Samba's state); the shared
//     folder is a sibling the agent never deletes, and a folder the caller named is never changed except for being used.
//   - It listens on the node's own address by default (see bindSetting), and Samba itself only answers private networks.

const (
	fileServerImage = "crazymax/samba:4.23.15@sha256:d66989d317fcff49f28f8d88427db186fbe38162bb2ca2e08aba4ee125767801"
	// fileServerFolder is the shared folder the agent makes when the caller names none, next to the app's own folder.
	fileServerFolder = "fileserver-files"
)

var (
	shareNamePattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,31}$`)
	// A folder path may hold only plain characters: nothing that docker's -v syntax, a shell or a config file could read as more.
	sharePathPattern = regexp.MustCompile(`^/[A-Za-z0-9._@+/ -]{1,1000}$`)
	// shareRoots are the places a chosen folder may be: where disks and network drives are mounted.
	shareRoots = []string{"/srv", "/mnt", "/media"}
	// reservedUsers are names that already mean something inside the container or on a node.
	reservedUsers = map[string]bool{"root": true, "nobody": true, "guest": true, "daemon": true, "bin": true, "sys": true, "smb": true}
)

func checkShareName(v string) error {
	if !shareNamePattern.MatchString(v) {
		return fmt.Errorf("must start with a letter and use letters, digits, - and _ (32 at most)")
	}
	return nil
}

func checkShareUser(v string) error {
	if err := identCheck(v); err != nil {
		return err
	}
	if reservedUsers[v] {
		return fmt.Errorf("%q is a name the system already uses: pick another", v)
	}
	return nil
}

func checkYesNo(v string) error {
	if v != "yes" && v != "no" {
		return fmt.Errorf("must be yes or no")
	}
	return nil
}

func checkOwnerUID(v string) error {
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 || n > 65534 {
		return fmt.Errorf("must be a user number from 1 to 65534 (not 0: the files would belong to root)")
	}
	return nil
}

// checkShareFolder accepts an empty value (the agent's own folder) or the path of an existing folder under shareRoots.
// The folder is resolved through links first and the resolved path is the one that is checked, so a link inside /mnt
// that leads to /etc is refused.
func checkShareFolder(v string) error {
	_, err := resolveShareFolder(v)
	return err
}

func resolveShareFolder(v string) (string, error) {
	if v == "" {
		return "", nil
	}
	if !sharePathPattern.MatchString(v) || strings.Contains(v, "//") {
		return "", fmt.Errorf("must be the full path of a folder, with plain characters only")
	}
	if filepath.Clean(v) != v {
		return "", fmt.Errorf("must be a clean path, without . or .. parts or a trailing slash")
	}
	resolved, err := filepath.EvalSymlinks(v)
	if err != nil {
		return "", fmt.Errorf("%s is not there on this node", v)
	}
	if !underShareRoot(resolved) {
		return "", fmt.Errorf("must be a folder under %s, where disks are mounted: the file server never shares system folders", strings.Join(shareRoots, ", "))
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.IsDir() {
		return "", fmt.Errorf("%s is not a folder", v)
	}
	return resolved, nil
}

// underShareRoot reports whether path is inside one of the roots, and not a root itself.
func underShareRoot(path string) bool {
	for _, root := range shareRoots {
		if r, err := filepath.EvalSymlinks(root); err == nil {
			root = r
		}
		if rel, err := filepath.Rel(root, path); err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, "../") {
			return true
		}
	}
	return false
}

// agentDataDirs hold the node's token, keys and the apps' own data. A shared folder must never contain one of them.
var agentDataDirs = []string{"/var/lib/pi-agent"}

// recheckShareFolder resolves the folder again right before the container starts. It must still resolve to the very
// path that was accepted, and it must not contain (or sit inside) the agent's own data.
func recheckShareFolder(folder, appDir string) error {
	again, err := resolveShareFolder(folder)
	if err != nil {
		return err
	}
	if again != folder {
		return fmt.Errorf("has changed since it was checked (it now leads to %s): deploy again", again)
	}
	for _, d := range append([]string{appDir}, agentDataDirs...) {
		if r, err := filepath.EvalSymlinks(d); err == nil {
			d = r
		}
		if within(d, folder) || within(folder, d) {
			return fmt.Errorf("holds the agent's own data (%s), which has this node's token and keys: share another folder", d)
		}
	}
	return nil
}

// within reports whether path is dir or inside it.
func within(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
}

// shareFolderOf says which folder on the node the container gets: the caller's, or the agent's own next to the app's.
func shareFolderOf(v map[string]string, appDir string) string {
	if v["folder"] != "" {
		return v["folder"]
	}
	return filepath.Join(filepath.Dir(appDir), fileServerFolder)
}

// fileServerConfig is Samba's configuration for the one account and one share. The password is not in it: the config
// reads it from the SHARE_PASSWORD environment variable when the container starts.
func fileServerConfig(v map[string]string) string {
	var b strings.Builder
	// SMB1 has no protection against a changed message and is switched off by name, not left to the image's defaults.
	b.WriteString("global:\n  - \"server min protocol = SMB2_02\"\n")
	fmt.Fprintf(&b, "auth:\n  - user: %s\n    group: %s\n    uid: %s\n    gid: %s\n    password: ${SHARE_PASSWORD}\n", v["user"], v["user"], v["owner_uid"], v["owner_uid"])
	fmt.Fprintf(&b, "share:\n  - name: %s\n    path: /samba/%s\n    browsable: yes\n    readonly: %s\n    guestok: no\n    validusers: %s\n", v["share"], v["share"], v["read_only"], v["user"])
	if v["read_only"] == "no" {
		fmt.Fprintf(&b, "    writelist: %s\n", v["user"])
	}
	b.WriteString("    veto: no\n")
	return b.String()
}

// fileServerScript writes the config where Samba reads it, then starts Samba as the image does.
func fileServerScript(v map[string]string) string {
	return "cat > /data/config.yml <<'PICONF'\n" + fileServerConfig(v) + "PICONF\nexec /init\n"
}

// prepareFileServer makes the agent's own folder (when no other is named) and gives it to the account's user number,
// so the share can write. A folder the caller named is left exactly as it is.
func prepareFileServer(v map[string]string, appDir string) error {
	if v["folder"] != "" {
		// The deploy may have waited minutes (Docker installing) since the folder was checked: look again, and share
		// only what the first look showed.
		if err := recheckShareFolder(v["folder"], appDir); err != nil {
			return fmt.Errorf("folder %v", err)
		}
	}
	if err := os.MkdirAll(filepath.Join(appDir, "state"), 0o750); err != nil {
		return err
	}
	if v["folder"] != "" {
		return nil
	}
	uid, err := strconv.Atoi(v["owner_uid"])
	if err != nil {
		return err
	}
	return ensureOwned(shareFolderOf(v, appDir), uid)
}

// ensureOwned creates dir if needed and gives dir itself (not what is inside) to uid.
func ensureOwned(dir string, uid int) error {
	if err := os.MkdirAll(dir, 0o770); err != nil {
		return err
	}
	if os.Geteuid() != 0 {
		return nil
	}
	return os.Lchown(dir, uid, uid)
}

func fileServerSpec() *appSpec {
	return &appSpec{
		name: "fileserver", container: "fileserver", image: fileServerImage, port: "smb_port",
		settings: []setting{
			{name: "password", required: true, secretEnv: "SHARE_PASSWORD", check: passwordCheck},
			{name: "user", def: "share", check: checkShareUser},
			{name: "share", def: "files", check: checkShareName},
			{name: "folder", def: "", check: checkShareFolder},
			{name: "read_only", def: "no", check: checkYesNo},
			{name: "owner_uid", def: "1000", check: checkOwnerUID},
			{name: "smb_port", def: "445", check: checkPort},
			bindSetting(),
		},
		validate: func(v map[string]string) error {
			// Use the folder as resolved, so a link changed after this check cannot lead the container elsewhere.
			resolved, err := resolveShareFolder(v["folder"])
			if err != nil {
				return fmt.Errorf("folder %v", err)
			}
			v["folder"] = resolved
			return nil
		},
		prepareData: prepareFileServer,
		run: func(v map[string]string, dir string) []string {
			return append(bindLabelArgs(v), []string{
				"-p", publish(v, v["smb_port"], "445/tcp"),
				"-v", shareFolderOf(v, dir) + ":/samba/" + v["share"],
				"-v", filepath.Join(dir, "state") + ":/data",
				// Samba needs these to switch to the account's user and to write to the shared folder, and nothing else.
				"--cap-drop", "ALL", "--cap-add", "CHOWN", "--cap-add", "SETUID", "--cap-add", "SETGID", "--cap-add", "DAC_OVERRIDE", "--cap-add", "FOWNER",
				"--security-opt", "no-new-privileges",
				"--entrypoint", "sh",
			}...)
		},
		cmd: func(v map[string]string) []string { return []string{"-c", fileServerScript(v)} },
		endpoints: func(port int) []*pb.AppEndpoint {
			return []*pb.AppEndpoint{{Name: "smb", Port: int32(port), Protocol: "tcp"}}
		},
	}
}
