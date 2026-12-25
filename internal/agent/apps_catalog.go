package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	pb "github.com/dsyorkd/pi-controller/proto"
)

var (
	appPasswordPattern = regexp.MustCompile(`^[\x21-\x7e]{8,128}$`)
	// The replication password is written inside a SQL string literal by
	// replicationScript, so it may not contain quotes, backslashes,
	// semicolons, backticks or shell/SQL expansion characters.
	appReplPasswordPattern = regexp.MustCompile(`^[A-Za-z0-9_.~!@#%^*+=:,-]{8,128}$`)
	appTimezonePattern     = regexp.MustCompile(`^[A-Za-z0-9_+\-/]{1,64}$`)
	appIdentPattern        = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
	appHostPattern         = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?$`)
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
	passwordCheck     = checkPattern(appPasswordPattern, "must be 8 to 128 printable characters without spaces")
	replPasswordCheck = checkPattern(appReplPasswordPattern, "must be 8 to 128 letters, digits or _.~!@#%^*+=:,- (no quotes, backslashes, semicolons or spaces)")
	timezoneCheck     = checkPattern(appTimezonePattern, "must be a name such as Europe/London")
	identCheck        = checkPattern(appIdentPattern, "must be lowercase letters, digits and underscores, starting with a letter (32 at most)")
	hostCheck         = checkPattern(appHostPattern, "must be a host name or IP address")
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
	// validate, when set, checks the settings together once each has passed its own check.
	validate func(v map[string]string) error
	// cmd, when set, is appended after the image: the command the container runs.
	cmd func(v map[string]string) []string
	// prepareData, when set, makes the folders the app needs on the node before its container starts. It gets the same
	// settings as run, with defaults filled in.
	prepareData func(v map[string]string, appDir string) error
	// uid, when not zero, is the user the container runs as; the app's data
	// directory is handed to it before the container starts.
	uid int
	// endpoints lists the ports the app listens on, given its main port.
	endpoints func(port int) []*pb.AppEndpoint
	// endpointsExtra, when set, is used instead of endpoints for an app with a second port, kept on a label.
	endpointsExtra func(port, extra int) []*pb.AppEndpoint
	// finish, when set, completes the app's own first-time setup once its container has started. It only runs when
	// the caller gave an admin_password, which is kept in memory and never reaches the container or a command line.
	finish func(ctx context.Context, m *AppManager, v map[string]string, web int) error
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

	if a.validate != nil {
		if err := a.validate(v); err != nil {
			return nil, nil, nil, 0, err
		}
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

func optional(check func(string) error) func(string) error {
	return func(v string) error {
		if v == "" {
			return nil
		}
		return check(v)
	}
}

func checkReplication(v string) error {
	if v != "" && v != "primary" && v != "replica" {
		return fmt.Errorf("must be primary, replica or empty")
	}
	return nil
}

// replicationScript is the shell the container runs instead of the image's default start: it writes an init
// script for the first start, then hands over to the image's own entrypoint. Every value was validated, so none can
// add commands. A primary keeps a binary log and a user the replica copies with; a replica replays the primary's
// log from its very first entry, which is how it gets the database and the app user without a dump.
func replicationScript(v map[string]string) string {
	var sql, flags string
	if v["replication"] == "primary" {
		sql = "CREATE USER 'repl'@'%' IDENTIFIED BY '${REPL_PASSWORD}';\nGRANT REPLICATION SLAVE ON *.* TO 'repl'@'%';"
		flags = "--server-id=1 --log-bin=mysql-bin --binlog-format=ROW"
	} else {
		sql = fmt.Sprintf("CHANGE MASTER TO MASTER_HOST='%s', MASTER_PORT=%s, MASTER_USER='repl', MASTER_PASSWORD='${REPL_PASSWORD}', MASTER_LOG_FILE='mysql-bin.000001', MASTER_LOG_POS=4;", v["primary_host"], v["primary_port"])
		flags = "--server-id=2 --relay-log=relay-bin --read-only=1"
	}
	return "cat > /docker-entrypoint-initdb.d/10-replication.sh <<'EOF'\ndocker_process_sql <<EOSQL\n" + sql + "\nEOSQL\nEOF\nexec docker-entrypoint.sh mariadbd " + flags + "\n"
}

var targetPattern = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?:[0-9]{1,5}$`)

// maxTargets caps how many nodes Prometheus is told to collect from.
const maxTargets = 64

// checkTargets accepts a comma-separated list of host:port metric sources.
func checkTargets(v string) error {
	parts := strings.Split(v, ",")
	if len(parts) > maxTargets {
		return fmt.Errorf("must list at most %d targets", maxTargets)
	}
	for _, t := range parts {
		if !targetPattern.MatchString(t) {
			return fmt.Errorf("must be host:port targets separated by commas")
		}
		if err := checkPort(t[strings.LastIndex(t, ":")+1:]); err != nil {
			return err
		}
	}
	return nil
}

var urlPattern = regexp.MustCompile(`^https?://[A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?(:[0-9]{1,5})?$`)

func checkBaseURL(v string) error {
	if !urlPattern.MatchString(v) {
		return fmt.Errorf("must be an address such as http://192.168.4.20:9090")
	}
	return nil
}

// checkDashboard accepts a Grafana dashboard as JSON, or nothing.
func checkDashboard(v string) error {
	if v == "" {
		return nil
	}
	if len(v) > 64*1024 {
		return fmt.Errorf("must be 64 KB or smaller")
	}
	if !json.Valid([]byte(v)) {
		return fmt.Errorf("must be valid JSON")
	}
	return nil
}

// prometheusConfig collects from the listed nodes every 30 seconds.
func prometheusConfig(targets string) string {
	var b strings.Builder
	b.WriteString("global:\n  scrape_interval: 30s\nscrape_configs:\n  - job_name: nodes\n    static_configs:\n      - targets:\n")
	for _, t := range strings.Split(targets, ",") {
		fmt.Fprintf(&b, "          - \"%s\"\n", t)
	}
	return b.String()
}

// grafanaScript writes Grafana's provisioning files from the environment, then starts Grafana as usual.
// The datasource points at Prometheus; the dashboard, when given, is loaded from a folder.
func grafanaScript(v map[string]string) string {
	return "mkdir -p /etc/grafana/provisioning/datasources /etc/grafana/provisioning/dashboards /var/lib/grafana/dashboards\n" +
		"printf '%s' \"$GF_DATASOURCE\" > /etc/grafana/provisioning/datasources/prometheus.yaml\n" +
		"printf 'apiVersion: 1\\nproviders:\\n  - name: nodes\\n    type: file\\n    options:\\n      path: /var/lib/grafana/dashboards\\n' > /etc/grafana/provisioning/dashboards/nodes.yaml\n" +
		"[ -n \"$GF_DASHBOARD\" ] && printf '%s' \"$GF_DASHBOARD\" > /var/lib/grafana/dashboards/nodes.json\n" +
		"exec /run.sh\n"
}

// bindSetting says which address of the node an app listens on. The monitoring
// apps have no login (node-exporter, Prometheus) or are meant for the node's own
// network, so by default they listen on this node's own address only, not on
// every interface (a VPN, a second network card, Docker's bridge).
//   - "auto": the node's own address, the one it uses to reach its network.
//   - "all": every interface, as before.
//   - an IP address: that one, such as 127.0.0.1 to keep it on the node.
func bindSetting() setting {
	return setting{name: "bind_address", def: "auto", check: func(v string) error {
		if v == "auto" || v == "all" || net.ParseIP(v) != nil {
			return nil
		}
		return fmt.Errorf("must be auto, all, or an IP address")
	}}
}

// primaryAddress finds the node's own address: the one the kernel would use to
// reach the network. It is a variable so tests can fix it. It sends nothing.
var primaryAddress = func() string {
	c, err := net.Dial("udp4", "192.0.2.1:9") // a documentation address; UDP connect only picks a route
	if err != nil {
		return "127.0.0.1"
	}
	defer c.Close()
	if a, ok := c.LocalAddr().(*net.UDPAddr); ok && !a.IP.IsUnspecified() {
		return a.IP.String()
	}
	return "127.0.0.1"
}

// bindIP turns the bind_address setting into the address to listen on; "" means every interface.
func bindIP(v map[string]string) string {
	switch b := v["bind_address"]; b {
	case "all":
		return ""
	case "auto":
		return primaryAddress()
	default:
		return b
	}
}

// bindLabelArgs records on the container which address the app listens on, so
// status can say so later.
func bindLabelArgs(v map[string]string) []string {
	ip := bindIP(v)
	if ip == "" {
		ip = "all"
	}
	return []string{"--label", bindLabel + "=" + ip}
}

// publish builds a docker -p value that listens on the chosen address only.
func publish(v map[string]string, hostPort, containerPort string) string {
	if ip := bindIP(v); ip != "" {
		if strings.Contains(ip, ":") {
			ip = "[" + ip + "]"
		}
		return ip + ":" + hostPort + ":" + containerPort
	}
	return hostPort + ":" + containerPort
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

// wordPressAddressFromRequest is added to wp-config.php of a new site. Without it WordPress writes the address the
// setup was done through (here 127.0.0.1 or a service name) into its settings, and every page then points visitors
// at a name their browser cannot reach. The address is taken from each request instead, so the site works through
// the node's own address, a name or a load balancer. The host is checked for plain host characters first.
const wordPressAddressFromRequest = "if (!empty($_SERVER['HTTP_HOST']) && preg_match('/^[A-Za-z0-9.:\\[\\]-]{1,255}$/', $_SERVER['HTTP_HOST'])) { " +
	"$pi_scheme = (!empty($_SERVER['HTTPS']) && $_SERVER['HTTPS'] !== 'off') ? 'https' : 'http'; " +
	"define('WP_HOME', $pi_scheme . '://' . $_SERVER['HTTP_HOST']); define('WP_SITEURL', WP_HOME); }"

var appCatalog = map[string]*appSpec{
	"pihole": {
		name: "pihole", container: "pihole", image: "pihole/pihole:latest@sha256:dfc42061ef48df869b8ac128ff7a5d4af021d113419ac1458995f100f870d026", port: "web_port",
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
		name: "mariadb", container: "mariadb", image: "mariadb:11@sha256:2b25eed044d8a905fc485627cd479a424b44561ae5f5a39b63cc3e89edbb20d8", port: "db_port",
		settings: []setting{
			{name: "password", required: true, secretEnv: "MARIADB_PASSWORD", check: passwordCheck},
			{name: "database", def: "app", check: identCheck},
			{name: "user", def: "app", check: identCheck},
			{name: "db_port", def: "3306", check: checkPort},
			// Replication: a "primary" keeps a log other databases copy from; a "replica" copies a primary.
			{name: "replication", def: "", check: checkReplication},
			{name: "primary_host", def: "", check: optional(hostCheck)},
			{name: "primary_port", def: "3306", check: checkPort},
			{name: "repl_password", def: "", secretEnv: "REPL_PASSWORD", check: optional(replPasswordCheck)},
		},
		validate: func(v map[string]string) error {
			if v["replication"] != "" && v["repl_password"] == "" {
				return fmt.Errorf("repl_password is required when replication is set")
			}
			if v["replication"] == "replica" && v["primary_host"] == "" {
				return fmt.Errorf("primary_host is required for a replica")
			}
			return nil
		},
		run: func(v map[string]string, dir string) []string {
			args := []string{"-p", v["db_port"] + ":3306/tcp", "-e", "MARIADB_RANDOM_ROOT_PASSWORD=1"} // nobody needs root
			if v["replication"] != "replica" {
				// A replica gets the database and its users by copying the primary, so it creates none itself.
				args = append(args, "-e", "MARIADB_DATABASE="+v["database"], "-e", "MARIADB_USER="+v["user"])
			}
			args = append(args, "-v", filepath.Join(dir, "data")+":/var/lib/mysql")
			if v["replication"] != "" {
				args = append(args, "--entrypoint", "sh") // writes the replication setup, then starts MariaDB as usual
			}
			return args
		},
		cmd: func(v map[string]string) []string {
			if v["replication"] == "" {
				return nil
			}
			return []string{"-c", replicationScript(v)}
		},
		endpoints: func(port int) []*pb.AppEndpoint {
			return []*pb.AppEndpoint{{Name: "database", Port: int32(port), Protocol: "tcp"}}
		},
	},
	"nodeexporter": {
		name: "nodeexporter", container: "nodeexporter", image: "prom/node-exporter:v1.8.2@sha256:4032c6d5bfd752342c3e631c2f1de93ba6b86c41db6b167b9a35372c139e7706", port: "web_port",
		settings: []setting{webPortSetting("19100"), bindSetting()}, // 9100 is often taken, so this stays clear of it
		run: func(v map[string]string, dir string) []string {
			// On the host's network and process list, so it reports the node and not the container.
			return append([]string{"--network", "host", "--pid", "host", "-v", "/:/host:ro,rslave"}, bindLabelArgs(v)...)
		},
		cmd: func(v map[string]string) []string {
			return []string{"--path.rootfs=/host", "--web.listen-address=" + net.JoinHostPort(bindIP(v), v["web_port"])}
		},
		endpoints: func(web int) []*pb.AppEndpoint {
			return []*pb.AppEndpoint{{Name: "metrics", Port: int32(web), Protocol: "tcp"}}
		},
	},
	"prometheus": {
		name: "prometheus", container: "prometheus", image: "prom/prometheus:v2.55.1@sha256:2659f4c2ebb718e7695cb9b25ffa7d6be64db013daba13e05c875451cf51b0d3", port: "web_port",
		settings: []setting{{name: "targets", required: true, check: checkTargets}, webPortSetting("9090"), bindSetting()},
		uid:      65534, // nobody, as the image runs it
		run: func(v map[string]string, dir string) []string {
			return append(bindLabelArgs(v), []string{
				"-p", publish(v, v["web_port"], "9090/tcp"), "--user", "65534",
				"-e", "PROM_CONF=" + prometheusConfig(v["targets"]),
				"-v", filepath.Join(dir, "data") + ":/prometheus",
				"--entrypoint", "sh",
			}...)
		},
		cmd: func(map[string]string) []string {
			return []string{"-c", `printf '%s' "$PROM_CONF" > /tmp/prometheus.yml && exec /bin/prometheus --config.file=/tmp/prometheus.yml --storage.tsdb.path=/prometheus --storage.tsdb.retention.time=7d`}
		},
		endpoints: func(web int) []*pb.AppEndpoint {
			return []*pb.AppEndpoint{{Name: "web", Port: int32(web), Protocol: "tcp"}}
		},
	},
	"grafana": {
		name: "grafana", container: "grafana", image: "grafana/grafana:11.3.0@sha256:a0f881232a6fb71a0554a47d0fe2203b6888fe77f4cefb7ea62bed7eb54e13c3", port: "web_port",
		settings: []setting{
			{name: "prometheus_url", required: true, check: checkBaseURL},
			{name: "password", required: true, secretEnv: "GF_SECURITY_ADMIN_PASSWORD", check: passwordCheck},
			{name: "dashboard", def: "", check: checkDashboard},
			webPortSetting("3000"),
			bindSetting(),
		},
		uid: 472, // grafana, as the image runs it
		run: func(v map[string]string, dir string) []string {
			ds := fmt.Sprintf("apiVersion: 1\ndatasources:\n  - name: Prometheus\n    type: prometheus\n    access: proxy\n    url: %s\n    isDefault: true\n", v["prometheus_url"])
			return append(bindLabelArgs(v), []string{
				"-p", publish(v, v["web_port"], "3000/tcp"), "--user", "472",
				"-e", "GF_USERS_ALLOW_SIGN_UP=false",
				"-e", "GF_DATASOURCE=" + ds,
				"-e", "GF_DASHBOARD=" + v["dashboard"],
				"-v", filepath.Join(dir, "data") + ":/var/lib/grafana",
				"--entrypoint", "sh",
			}...)
		},
		cmd: func(v map[string]string) []string { return []string{"-c", grafanaScript(v)} },
		endpoints: func(web int) []*pb.AppEndpoint {
			return []*pb.AppEndpoint{{Name: "web", Port: int32(web), Protocol: "tcp"}}
		},
	},
	"loadbalancer": {
		name: "loadbalancer", container: "loadbalancer", image: "nginx:alpine@sha256:25a0ee122bb000ec1286aa01f6dd34c8e01fb1a2c730e723398c513093cdc2c8", port: "web_port",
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
	"fileserver": fileServerSpec(),
	"gitea":      giteaSpec(),
	"wordpress": {
		name: "wordpress", container: "wordpress", image: "wordpress:latest@sha256:02ef7e6591ddaf2d34d17412c4b2119a49097a125739e59ff4cac4c7866e47e8", port: "web_port",
		settings: []setting{
			{name: "db_host", required: true, check: hostCheck},
			{name: "db_port", def: "3306", check: checkPort},
			{name: "db_name", def: "app", check: identCheck},
			{name: "db_user", def: "app", check: identCheck},
			{name: "db_password", required: true, secretEnv: "WORDPRESS_DB_PASSWORD", check: passwordCheck},
			webPortSetting("8082"), // 80 belongs to K3s's ingress on cluster nodes
			// The next four finish WordPress's first-time setup when an admin_password is given; see finishWordPress.
			{name: "admin_user", def: "admin", check: adminUserCheck},
			{name: "admin_password", check: allowEmpty(passwordCheck)},
			{name: "admin_email", def: "admin@example.com", check: emailCheck},
			{name: "site_title", def: "My site", check: titleCheck},
			// "skip" says another web server on the same database does the setup, so this one must not report the site as taken.
			{name: "site_setup", def: "auto", check: checkPattern(regexp.MustCompile(`^(auto|skip)$`), "must be auto or skip")},
		},
		finish: finishWordPress,
		run: func(v map[string]string, dir string) []string {
			return []string{
				"-p", v["web_port"] + ":80/tcp",
				"-e", "WORDPRESS_DB_HOST=" + v["db_host"] + ":" + v["db_port"],
				"-e", "WORDPRESS_DB_NAME=" + v["db_name"],
				"-e", "WORDPRESS_DB_USER=" + v["db_user"],
				"-e", "WORDPRESS_CONFIG_EXTRA=" + wordPressAddressFromRequest,
				"-v", filepath.Join(dir, "html") + ":/var/www/html",
			}
		},
		endpoints: func(web int) []*pb.AppEndpoint {
			return []*pb.AppEndpoint{{Name: "web", Port: int32(web), Protocol: "tcp"}}
		},
	},
}
