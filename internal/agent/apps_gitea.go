package agent

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// Gitea is a small Git server with a web page, for the Git project. What this app promises:
//   - The site address is set from the start, so the clone links and the sign-in page point at an address people can
//     reach (the WordPress lesson). The caller may give one; otherwise it is the node's own address and the web port.
//   - The first account is made here, an administrator with the password the caller gives (the page makes it and
//     shows it once). Gitea's install page is locked, so nobody can claim the server by opening it first.
//   - Open registration is off, and nothing can be seen without signing in (repositories are private to the server).
//   - Gitea Actions is off. There is no runner yet, and a job would otherwise wait for one forever.
//   - Git over SSH has its own port (2222 by default), never the node's own SSH port.
//   - Removing the app keeps the repositories; only a removal that asks to delete data removes them.
//
// It runs Gitea's rootless image as the user "git" (1000), with every capability dropped.
const (
	giteaImage = "gitea/gitea:28.5.0-rootless@sha256:90653821ae0010ec43d8cc186521dc4a967f24c48b28cece3200468e5409da06"
	giteaUID   = 1000
)

var (
	giteaUserCheck = checkPattern(regexp.MustCompile(`^[a-z][a-z0-9_-]{2,30}$`), "must be 3 to 31 lowercase letters, digits, - and _, starting with a letter")
	// giteaReservedUsers are names Gitea keeps for its own pages; it would refuse them.
	giteaReservedUsers = map[string]bool{"admin": true, "api": true, "assets": true, "attachments": true, "avatars": true, "explore": true, "issues": true, "login": true, "metrics": true, "notifications": true, "org": true, "pulls": true, "repo": true, "robots": true, "user": true, "devtest": true}
)

func checkGiteaUser(v string) error {
	if err := giteaUserCheck(v); err != nil {
		return err
	}
	if giteaReservedUsers[v] {
		return fmt.Errorf("%q is a name Gitea keeps for itself: pick another (owner works)", v)
	}
	return nil
}

// checkSiteURL accepts an empty value (the node's own address) or an http or https address with a host and no
// account, path, query or fragment.
func checkSiteURL(v string) error {
	if v == "" {
		return nil
	}
	u, err := url.Parse(v)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || !hostPattern.MatchString(u.Hostname()) {
		return fmt.Errorf("must be an address such as http://git.lan:3030/ , with no account, path or query")
	}
	return nil
}

// hostPattern allows a DNS name or an IP address.
var hostPattern = regexp.MustCompile(`^[A-Za-z0-9.:\[\]-]{1,253}$`)

// checkNotNodeSSH keeps Git's SSH off port 22: the node's own SSH lives there.
func checkGitSSHPort(v string) error {
	if err := checkPort(v); err != nil {
		return err
	}
	if n, _ := strconv.Atoi(v); n == 22 {
		return fmt.Errorf("22 is the node's own SSH port: use another, such as 2222")
	}
	return nil
}

// giteaSiteURL is the address people use: the caller's, or http://<node address>:<web port>/.
func giteaSiteURL(v map[string]string) string {
	if v["site_url"] != "" {
		return strings.TrimSuffix(v["site_url"], "/") + "/"
	}
	host := bindIP(v)
	if host == "" {
		host = primaryAddress()
	}
	// Built from parts so an IPv6 address gets its brackets. The address is plain HTTP on purpose: Gitea here has no
	// certificate to offer, so people who put it behind a TLS front give an https site_url themselves.
	return (&url.URL{Scheme: "http", Host: net.JoinHostPort(host, v["web_port"]), Path: "/"}).String()
}

func giteaEnv(v map[string]string) []string {
	site := giteaSiteURL(v)
	u, _ := url.Parse(site)
	return []string{
		"-e", "GITEA__server__ROOT_URL=" + site,
		"-e", "GITEA__server__DOMAIN=" + u.Hostname(),
		"-e", "GITEA__server__SSH_DOMAIN=" + u.Hostname(),
		"-e", "GITEA__server__SSH_PORT=" + v["ssh_port"],
		"-e", "GITEA__server__SSH_LISTEN_PORT=2222",
		"-e", "GITEA__server__START_SSH_SERVER=true",
		"-e", "GITEA__security__INSTALL_LOCK=true",
		"-e", "GITEA__service__DISABLE_REGISTRATION=true",
		"-e", "GITEA__service__REQUIRE_SIGNIN_VIEW=true",
		"-e", "GITEA__actions__ENABLED=" + v["actions"],
		"-e", "GITEA__log__MODE=console",
	}
}

func prepareGitea(v map[string]string, appDir string) error {
	for _, d := range []string{"config"} {
		if err := ensureOwned(filepath.Join(appDir, d), giteaUID); err != nil {
			return err
		}
	}
	return nil
}

// finishGitea makes the first administrator, or sets the password of the one that is there (a person who removed the
// app and deployed it again over kept repositories gets a new password this way). The password goes to the container
// as an environment value of the one command, never in the arguments of docker.
func finishGitea(ctx context.Context, m *AppManager, v map[string]string, _ int) error {
	var last error
	for {
		if _, err := m.runner.Run(ctx, nil, "docker", "exec", "gitea", "wget", "-q", "-O", "-", "http://127.0.0.1:3000/api/healthz"); err == nil {
			break
		} else {
			last = err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("Gitea did not start in time: %v", last)
		case <-time.After(m.setupPoll):
		}
	}
	// The program that makes the account is given one throwaway password in its arguments (Gitea's command takes
	// the password nowhere else), which any local user on the node could read from /proc while it runs. So that
	// password is random, lives for a moment, and is replaced through Gitea's API by the real one, which only ever
	// travels in the environment and in files only the container's user can read.
	env := []string{"GITEA_ADMIN_PASSWORD=" + v["admin_password"]}
	out, err := m.runner.Run(ctx, env, "docker", "exec", "-e", "GITEA_ADMIN_PASSWORD", "gitea", "sh", "-c", giteaAdminScript, "gitea", v["admin_user"], v["admin_email"])
	if err != nil {
		return fmt.Errorf("could not make the administrator: %s", oneLine(out))
	}
	return nil
}

// giteaAdminScript makes the administrator (or takes over the existing account of that name), sets the real password
// through the API, and checks that it signs in. It runs inside the container as the Gitea user, with the real
// password in GITEA_ADMIN_PASSWORD. Nothing secret is on a command line except the one-time password, which is gone
// a moment later. The temporary files are private to that user and removed on exit.
const giteaAdminScript = `set -eu
umask 077
user=$1; email=$2
d=$(mktemp -d); trap 'rm -rf "$d"' EXIT
tmp=$(head -c 96 /dev/urandom | base64 | tr -dc 'A-Za-z0-9' | head -c 24)
[ "${#tmp}" -ge 20 ] || { echo "could not make a one-time password"; exit 11; }
if ! out=$(gitea admin user create --admin --username "$user" --email "$email" --password "$tmp" --must-change-password=false 2>&1); then
  case "$out" in
    *"already exists"*|*"already used"*)
      gitea admin user change-password --username "$user" --password "$tmp" --must-change-password=false >/dev/null 2>&1 || { echo "could not take over the account $user"; exit 12; } ;;
    *) echo "$out"; exit 13 ;;
  esac
fi
esc=$(printf %s "$GITEA_ADMIN_PASSWORD" | sed 's/\\/\\\\/g; s/"/\\"/g')
printf '{"login_name":"%s","source_id":0,"password":"%s","must_change_password":false}' "$user" "$esc" > "$d/body"
printf 'user = "%s:%s"\nrequest = "PATCH"\nheader = "Content-Type: application/json"\ndata-binary = "@%s/body"\nurl = "http://127.0.0.1:3000/api/v1/admin/users/%s"\nsilent\nfail\noutput = "/dev/null"\n' "$user" "$tmp" "$d" "$user" > "$d/set"
curl -K "$d/set" || { echo "could not set the password"; exit 14; }
printf 'user = "%s:%s"\nurl = "http://127.0.0.1:3000/api/v1/user"\nsilent\nfail\noutput = "/dev/null"\n' "$user" "$esc" > "$d/check"
curl -K "$d/check" || { echo "the new password does not sign in"; exit 15; }
`

// oneLine shortens command output for a status message, and never carries more than the first lines.
func oneLine(b []byte) string {
	s := strings.Join(strings.Fields(string(b)), " ")
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}

func giteaSpec() *appSpec {
	return &appSpec{
		name: "gitea", container: "gitea", image: giteaImage, port: "web_port", uid: giteaUID,
		settings: []setting{
			webPortSetting("3030"),
			{name: "ssh_port", def: "2222", check: checkGitSSHPort},
			{name: "admin_user", def: "owner", check: checkGiteaUser},
			{name: "admin_password", required: true, check: passwordCheck},
			{name: "admin_email", def: "owner@example.com", check: emailCheck},
			{name: "site_url", def: "", check: checkSiteURL},
			// Gitea's CI (Actions). Off unless asked for: without it no runner can sign in, and with it a runner
			// that is turned on can take jobs. It is read when the container starts, so changing it means removing the
			// Git server, keeping its repositories, and starting it again.
			{name: "actions", def: "false", check: checkPattern(regexp.MustCompile(`^(true|false)$`), "must be true or false")},
			bindSetting(),
		},
		validate: func(v map[string]string) error {
			if v["web_port"] == v["ssh_port"] {
				return fmt.Errorf("the web port and the Git SSH port must differ (both are %s)", v["web_port"])
			}
			return nil
		},
		prepareData: prepareGitea,
		finish:      finishGitea,
		run: func(v map[string]string, dir string) []string {
			args := append(bindLabelArgs(v), "--label", extraPortLabel+"="+v["ssh_port"],
				"-p", publish(v, v["web_port"], "3000/tcp"),
				"-p", publish(v, v["ssh_port"], "2222/tcp"),
				"-v", filepath.Join(dir, "data")+":/var/lib/gitea",
				"-v", filepath.Join(dir, "config")+":/etc/gitea",
				"--cap-drop", "ALL", "--security-opt", "no-new-privileges",
			)
			return append(args, giteaEnv(v)...)
		},
		endpoints: func(web int) []*pb.AppEndpoint {
			return []*pb.AppEndpoint{{Name: "web", Port: int32(web), Protocol: "tcp"}}
		},
		endpointsExtra: func(web, ssh int) []*pb.AppEndpoint {
			out := []*pb.AppEndpoint{{Name: "web", Port: int32(web), Protocol: "tcp"}}
			if ssh > 0 {
				out = append(out, &pb.AppEndpoint{Name: "ssh", Port: int32(ssh), Protocol: "tcp"})
			}
			return out
		},
	}
}
