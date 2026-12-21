package agent

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	pb "github.com/dsyorkd/pi-controller/proto"
)

var (
	appPasswordPattern = regexp.MustCompile(`^[\x21-\x7e]{8,128}$`)
	appTimezonePattern = regexp.MustCompile(`^[A-Za-z0-9_+\-/]{1,64}$`)
	appIdentPattern    = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
	appHostPattern     = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?$`)
)

// setting describes one value a caller may give an app.
type setting struct {
	name     string
	def      string // used when the caller leaves it out
	required bool   // no default: the caller must give it
	// secretEnv, when set, names the environment variable that carries the
	// value into the container. Secrets never appear on a command line.
	secretEnv string
	check     func(string) error
}

func checkPattern(re *regexp.Regexp, what string) func(string) error {
	return func(v string) error {
		if !re.MatchString(v) {
			return fmt.Errorf("%s", what)
		}
		return nil
	}
}

func checkPort(v string) error {
	p, err := strconv.Atoi(v)
	if err != nil || p < 1 || p > 65535 {
		return fmt.Errorf("must be a port number from 1 to 65535")
	}
	return nil
}

var (
	passwordCheck = checkPattern(appPasswordPattern, "must be 8 to 128 printable characters without spaces")
	timezoneCheck = checkPattern(appTimezonePattern, "must be a name such as Europe/London")
	identCheck    = checkPattern(appIdentPattern, "must be lowercase letters, digits and underscores, starting with a letter (32 at most)")
	hostCheck     = checkPattern(appHostPattern, "must be a host name or IP address")
)

// appSpec describes one app the agent knows how to run as a container. The
// catalog is fixed in code, so a controller can never ask for an arbitrary image.
type appSpec struct {
	name      string
	container string
	image     string
	settings  []setting
	// port is the setting that holds the app's main port on the host.
	port string
	// run builds the docker run arguments from the validated settings and the
	// app's data directory. Secrets are added separately.
	run func(v map[string]string, dataDir string) []string
	// cmd, when set, is appended after the image: the command the container runs.
	cmd func(v map[string]string) []string
	// endpoints lists the ports the app listens on, given its main port.
	endpoints func(port int) []*pb.AppEndpoint
}

// prepare checks the caller's settings against the spec, fills in defaults,
// and returns the docker run arguments, the environment carrying secrets, and
// the command to run after the image, and the main port.
func (a *appSpec) prepare(given map[string]string, dataDir string) (args, env, cmd []string, port int, err error) {
	known := map[string]bool{}
	for _, st := range a.settings {
		known[st.name] = true
	}
	for k := range given {
		if !known[k] {
			return nil, nil, nil, 0, fmt.Errorf("unknown setting %q for %s", k, a.name)
		}
	}

	v := map[string]string{}
	for _, st := range a.settings {
		val := given[st.name]
		if val == "" {
			if st.required {
				return nil, nil, nil, 0, fmt.Errorf("%s is required", st.name)
			}
			val = st.def
		}
		if err := st.check(val); err != nil {
			return nil, nil, nil, 0, fmt.Errorf("%s %v", st.name, err)
		}
		v[st.name] = val
	}

	args = a.run(v, dataDir)
	if a.cmd != nil {
		cmd = a.cmd(v)
	}
	for _, st := range a.settings {
		if st.secretEnv != "" {
			args = append(args, "-e", st.secretEnv) // value comes from the environment
			env = append(env, st.secretEnv+"="+v[st.name])
		}
	}
	port, _ = strconv.Atoi(v[a.port])
	return args, env, cmd, port, nil
}

// maxBackends caps how many servers a load balancer spreads over.
const maxBackends = 8

var backendPattern = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?:[0-9]{1,5}$`)

// checkBackends accepts a comma-separated list of host:port servers.
func checkBackends(v string) error {
	parts := strings.Split(v, ",")
	if len(parts) > maxBackends {
		return fmt.Errorf("must list at most %d servers", maxBackends)
	}
	for _, b := range parts {
		if !backendPattern.MatchString(b) {
			return fmt.Errorf("must be host:port servers separated by commas, such as 192.168.1.20:8082,192.168.1.21:8082")
		}
		if err := checkPort(b[strings.LastIndex(b, ":")+1:]); err != nil {
			return err
		}
	}
	return nil
}

// loadBalancerConfig is an nginx config that spreads requests round-robin over the servers.
// Every value was validated, so none of it can add directives.
func loadBalancerConfig(backends string) string {
	var b strings.Builder
	b.WriteString("upstream app {\n")
	for _, s := range strings.Split(backends, ",") {
		fmt.Fprintf(&b, "  server %s max_fails=2 fail_timeout=5s;\n", s)
	}
	b.WriteString("}\nserver {\n  listen 80;\n  location / {\n    proxy_pass http://app;\n    proxy_next_upstream error timeout http_502 http_503;\n    proxy_connect_timeout 2s;\n")
	b.WriteString("    proxy_set_header Host $http_host;\n    proxy_set_header X-Real-IP $remote_addr;\n    proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;\n  }\n}\n")
	return b.String()
}

var webPortSetting = func(def string) setting {
	return setting{name: "web_port", def: def, check: func(v string) error {
		if err := checkPort(v); err != nil {
			return err
		}
		if v == "53" {
			return fmt.Errorf("must not be 53 (that is DNS)")
		}
		return nil
	}}
}

var appCatalog = map[string]*appSpec{
	"pihole": {
		name: "pihole", container: "pihole", image: "pihole/pihole:latest", port: "web_port",
		settings: []setting{
			{name: "password", required: true, secretEnv: "FTLCONF_webserver_api_password", check: passwordCheck},
			{name: "timezone", def: "UTC", check: timezoneCheck},
			webPortSetting("8081"), // so port 80 stays free
		},
		run: func(v map[string]string, dir string) []string {
			return []string{
				"-p", "53:53/tcp", "-p", "53:53/udp", "-p", v["web_port"] + ":80/tcp",
				"-e", "TZ=" + v["timezone"],
				"-e", "FTLCONF_dns_listeningMode=ALL",
				"-v", filepath.Join(dir, "etc-pihole") + ":/etc/pihole",
			}
		},
		endpoints: func(web int) []*pb.AppEndpoint {
			return []*pb.AppEndpoint{
				{Name: "web", Port: int32(web), Protocol: "tcp"},
				{Name: "dns", Port: 53, Protocol: "udp"},
				{Name: "dns", Port: 53, Protocol: "tcp"},
			}
		},
	},
	"mariadb": {
		name: "mariadb", container: "mariadb", image: "mariadb:11", port: "db_port",
		settings: []setting{
			{name: "password", required: true, secretEnv: "MARIADB_PASSWORD", check: passwordCheck},
			{name: "database", def: "app", check: identCheck},
			{name: "user", def: "app", check: identCheck},
			{name: "db_port", def: "3306", check: checkPort},
		},
		run: func(v map[string]string, dir string) []string {
			return []string{
				"-p", v["db_port"] + ":3306/tcp",
				"-e", "MARIADB_RANDOM_ROOT_PASSWORD=1", // nobody needs root; the app user owns the database
				"-e", "MARIADB_DATABASE=" + v["database"],
				"-e", "MARIADB_USER=" + v["user"],
				"-v", filepath.Join(dir, "data") + ":/var/lib/mysql",
			}
		},
		endpoints: func(port int) []*pb.AppEndpoint {
			return []*pb.AppEndpoint{{Name: "database", Port: int32(port), Protocol: "tcp"}}
		},
	},
	"loadbalancer": {
		name: "loadbalancer", container: "loadbalancer", image: "nginx:alpine", port: "web_port",
		settings: []setting{
			{name: "backends", required: true, check: checkBackends},
			webPortSetting("8085"),
		},
		run: func(v map[string]string, dir string) []string {
			return []string{
				"-p", v["web_port"] + ":80/tcp",
				// The config is written from the environment at start, so nothing needs mounting.
				"-e", "LB_CONF=" + loadBalancerConfig(v["backends"]),
				"--entrypoint", "sh",
			}
		},
		cmd: func(map[string]string) []string {
			return []string{"-c", `printf '%s' "$LB_CONF" > /etc/nginx/conf.d/default.conf && exec nginx -g 'daemon off;'`}
		},
		endpoints: func(web int) []*pb.AppEndpoint {
			return []*pb.AppEndpoint{{Name: "web", Port: int32(web), Protocol: "tcp"}}
		},
	},
	"wordpress": {
		name: "wordpress", container: "wordpress", image: "wordpress:latest", port: "web_port",
		settings: []setting{
			{name: "db_host", required: true, check: hostCheck},
			{name: "db_port", def: "3306", check: checkPort},
			{name: "db_name", def: "app", check: identCheck},
			{name: "db_user", def: "app", check: identCheck},
			{name: "db_password", required: true, secretEnv: "WORDPRESS_DB_PASSWORD", check: passwordCheck},
			webPortSetting("8082"), // 80 belongs to K3s's ingress on cluster nodes
		},
		run: func(v map[string]string, dir string) []string {
			return []string{
				"-p", v["web_port"] + ":80/tcp",
				"-e", "WORDPRESS_DB_HOST=" + v["db_host"] + ":" + v["db_port"],
				"-e", "WORDPRESS_DB_NAME=" + v["db_name"],
				"-e", "WORDPRESS_DB_USER=" + v["db_user"],
				"-v", filepath.Join(dir, "html") + ":/var/www/html",
			}
		},
		endpoints: func(web int) []*pb.AppEndpoint {
			return []*pb.AppEndpoint{{Name: "web", Port: int32(web), Protocol: "tcp"}}
		},
	},
}
