//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	mrand "math/rand/v2"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A fleet of three real pi-controller processes with shared state turned on: they enrol with single-use tokens, take
// writes through a follower, lose their leader, and are all restarted together. Nothing here needs K3s, Docker or
// root: the nodes are processes on 127.0.0.11-13, each with its own data directory.

type fleetNode struct {
	t       *testing.T
	id      string
	ip      string
	api     int
	raft    int
	dir     string
	cfgPath string
	bin     string
	client  *http.Client

	mu  sync.Mutex
	cmd *exec.Cmd
	log string
}

func (n *fleetNode) url(path string) string { return fmt.Sprintf("https://%s:%d%s", n.ip, n.api, path) }

// start runs the controller and returns at once.
func (n *fleetNode) start() {
	n.t.Helper()
	n.mu.Lock()
	defer n.mu.Unlock()
	logf, err := os.OpenFile(n.log, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	require.NoError(n.t, err)
	cmd := exec.Command(n.bin, "-c", n.cfgPath, "--log-format", "text")
	cmd.Stdout, cmd.Stderr = logf, logf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	require.NoError(n.t, cmd.Start())
	n.cmd = cmd
	go func() { _ = cmd.Wait(); _ = logf.Close() }()
}

// stop ends the process without a goodbye, as a power cut would.
func (n *fleetNode) stop() {
	n.mu.Lock()
	cmd := n.cmd
	n.cmd = nil
	n.mu.Unlock()
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	time.Sleep(200 * time.Millisecond)
}

func (n *fleetNode) waitReady(timeout time.Duration) {
	n.t.Helper()
	require.Eventually(n.t, func() bool {
		resp, err := n.client.Get(n.url("/health"))
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}, timeout, 300*time.Millisecond, "%s answers /health\n%s", n.id, n.tail())
}

func (n *fleetNode) logHas(text string) bool {
	b, _ := os.ReadFile(n.log)
	return strings.Contains(string(b), text)
}

func (n *fleetNode) tail() string {
	b, _ := os.ReadFile(n.log)
	if len(b) > 6000 {
		b = b[len(b)-6000:]
	}

	return string(b)
}

// call sends a JSON request and returns the status and body.
func (n *fleetNode) call(method, path, token string, body any) (int, []byte) {
	n.t.Helper()
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		require.NoError(n.t, err)
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, n.url(path), rd)
	require.NoError(n.t, err)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := n.client.Do(req)
	if err != nil {
		return 0, []byte(err.Error())
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, raw
}

// login signs in, retrying while the node is still catching up with the fleet (it answers 503, or 401 until the admin
// account has reached it).
func (n *fleetNode) login(password string) string {
	n.t.Helper()
	var raw []byte
	var code int
	require.Eventually(n.t, func() bool {
		code, raw = n.call(http.MethodPost, "/api/v1/auth/login", "", map[string]string{"username": "admin", "password": password})
		// 503: still catching up with the fleet. 401: the admin account has not reached this node yet.
		return code == http.StatusOK
	}, 90*time.Second, 500*time.Millisecond, "%s lets the admin sign in: %d %s\n%s", n.id, code, raw, n.tail())
	require.Equal(n.t, http.StatusOK, code, string(raw))
	var out struct {
		AccessToken string `json:"access_token"`
	}
	require.NoError(n.t, json.Unmarshal(raw, &out), string(raw))
	require.NotEmpty(n.t, out.AccessToken, string(raw))
	return out.AccessToken
}

func (n *fleetNode) usernames(token string) map[string]bool {
	code, raw := n.call(http.MethodGet, "/api/v1/users", token, nil)
	if code != http.StatusOK {
		return nil
	}
	var out struct {
		Users []struct {
			Username string `json:"username"`
		} `json:"users"`
	}
	if json.Unmarshal(raw, &out) != nil {
		return nil
	}
	names := map[string]bool{}
	for _, u := range out.Users {
		names[u.Username] = true
	}
	return names
}

// The fixed range the fleet tests pick their ports from. It lies below the system's range for outgoing connections
// (32768 and up on Linux): a port chosen from that range and released can be taken by someone's outgoing connection
// before the process that was meant to listen on it starts, which showed up as "address already in use" in CI.
// The range also stops below 30000, where K3s's NodePort range (30000-32767) begins: the real K3s in this job hands
// those ports to services, which made a restarted fleet member fail with "address already in use". The highest port
// a test can get is fleetPortHigh-1, and a pair's second port is one more, so both stay below 30000.
const (
	fleetPortLow  = 21000
	fleetPortHigh = 29999
)

// fleetNodeIPs are the loopback addresses the three real nodes listen on.
var fleetNodeIPs = []string{"127.0.0.1", "127.0.0.11", "127.0.0.12", "127.0.0.13"}

// freePorts returns n distinct ports that are free on every node address; with pair set, each is followed by a
// free port (Raft uses port and port+1). They come from a range the system does not hand out to outgoing connections.
func freePorts(t *testing.T, count int, pair bool) []int {
	t.Helper()
	handedOut.Lock()
	defer handedOut.Unlock()
	var ports []int
	for tries := 0; len(ports) < count; tries++ {
		require.Less(t, tries, 1000, "no free ports in %d-%d", fleetPortLow, fleetPortHigh)
		p := fleetPortLow + mrand.IntN(fleetPortHigh-fleetPortLow)
		if handedOut.ports[p] || (pair && handedOut.ports[p+1]) || !portFreeEverywhere(p) || (pair && !portFreeEverywhere(p+1)) {
			continue
		}
		handedOut.ports[p] = true
		if pair {
			handedOut.ports[p+1] = true
		}
		ports = append(ports, p)
	}
	return ports
}

// handedOut remembers every port freePorts gave out in this process, across calls. A port that is only handed out is not
// yet bound, so a later call could otherwise pick it again, or the second half of a pair (Raft's port+1), for another
// listener of the same fleet: pi-c's gRPC port was once Raft's port+1 and the node could not start.
var handedOut = struct {
	sync.Mutex
	ports map[int]bool
}{ports: map[int]bool{}}

// portFreeEverywhere says whether a port can be bound, over TCP and UDP (gossip uses both), on every address the fleet
// nodes use.
func portFreeEverywhere(p int) bool {
	for _, ip := range fleetNodeIPs {
		addr := net.JoinHostPort(ip, strconv.Itoa(p))
		l, err := net.Listen("tcp", addr)
		if err != nil {
			return false
		}
		_ = l.Close()
		u, err := net.ListenPacket("udp", addr)
		if err != nil {
			return false
		}
		_ = u.Close()
	}
	return true
}

// selfSignedFor makes a certificate for the loopback addresses and returns the files and a pool that trusts it.
func selfSignedFor(t *testing.T, dir string, ips ...string) (certFile, keyFile string, pool *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "fleet test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true, IsCA: true,
	}
	for _, ip := range ips {
		tpl.IPAddresses = append(tpl.IPAddresses, net.ParseIP(ip))
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	require.NoError(t, err)
	certFile, keyFile = filepath.Join(dir, "api.crt"), filepath.Join(dir, "api.key")
	require.NoError(t, os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
	kb, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), 0o600))
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	pool = x509.NewCertPool()
	pool.AddCert(cert)
	return certFile, keyFile, pool
}

func build(t *testing.T, out, pkg string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "build", "-o", out, pkg)
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	cmd.Dir = repoRoot(t)
	b, err := cmd.CombinedOutput()
	require.NoError(t, err, string(b))
}

func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	require.NoError(t, err)
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		require.NotEqual(t, dir, parent, "go.mod not found")
		dir = parent
	}
}

// realFleet is three real controllers that have enrolled and been admitted, each with its own copy of the fleet secret.
type realFleet struct {
	t        *testing.T
	root     string
	piBin    string
	certFile string
	password string
	nodes    []*fleetNode
	tokens   map[*fleetNode]string
}

// startRealFleet builds the binaries, starts three nodes with shared state on and enrols the second and third.
func startRealFleet(t *testing.T) *realFleet { return startRealFleetWith(t, false) }

// startRealFleetWith is startRealFleet, and with gossip on when asked: members then tell each other which sealed format
// they read, which the change of the stored-secrets key waits for.
func startRealFleetWith(t *testing.T, gossip bool) *realFleet {
	return startRealFleetOpts(t, fleetOptions{gossip: gossip})
}

// fleetOptions are the switches of a real fleet: gossip, and holder keys (only the first node then holds the root key).
type fleetOptions struct{ gossip, holderKeys bool }

func startRealFleetOpts(t *testing.T, opts fleetOptions) *realFleet {
	t.Helper()
	gossip := opts.gossip
	if testing.Short() {
		t.Skip("starts real processes")
	}
	root := t.TempDir()
	ctlBin, piBin := filepath.Join(root, "pi-controller"), filepath.Join(root, "pi")
	build(t, ctlBin, "./cmd/pi-controller")
	build(t, piBin, "./cmd/pi")

	ips := []string{"127.0.0.11", "127.0.0.12", "127.0.0.13"}
	certFile, keyFile, pool := selfSignedFor(t, root, ips...)
	apiPorts, raftPorts, grpcPorts := freePorts(t, 3, false), freePorts(t, 3, true), freePorts(t, 3, false)
	gossipPorts := freePorts(t, 3, false)

	nodes := make([]*fleetNode, 3)
	for i, id := range []string{"pi-a", "pi-b", "pi-c"} {
		dir := filepath.Join(root, id)
		require.NoError(t, os.MkdirAll(dir, 0o700))
		secret := filepath.Join(dir, "fleet.secret") // each member holds its own copy, as on real nodes
		require.NoError(t, os.WriteFile(secret, []byte("a-fleet-secret-for-the-test-0123456789"), 0o600))
		n := &fleetNode{
			t: t, id: id, ip: ips[i], api: apiPorts[i], raft: raftPorts[i], dir: dir, bin: ctlBin,
			cfgPath: filepath.Join(dir, "config.yaml"), log: filepath.Join(dir, "controller.log"),
			client: &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}},
		}
		nodes[i] = n
		cfg := fmt.Sprintf(`serve: true
local_node: false
app: {data_dir: %[1]s/data, environment: production}
database: {path: %[1]s/data/pi.db, max_open_conns: 1, max_idle_conns: 1, conn_max_lifetime: 5m, log_level: error}
api: {host: %[2]s, port: %[3]d, auth_enabled: true, tls_cert_file: %[4]s, tls_key_file: %[5]s}
grpc: {host: %[2]s, port: %[6]d}
log: {level: info, format: text, output: stdout}
fleet:
  enabled: %[12]t
  port: %[13]d
  seeds: [%[14]s]
  advertise_addr: %[2]s
  secret_file: %[7]s
  replication: {enabled: true, port: %[8]d, bootstrap: %[9]t, node_id: %[10]s%[11]s%[15]s}
`, dir, n.ip, n.api, certFile, keyFile, grpcPorts[i], secret, n.raft, i == 0, id, map[bool]string{true: "", false: ", join_via: pi-a"}[i == 0], gossip, gossipPorts[i], fmt.Sprintf("%s:%d", ips[0], gossipPorts[0]), map[bool]string{true: ", ca_holder_keys: true", false: ""}[opts.holderKeys])
		require.NoError(t, os.WriteFile(n.cfgPath, []byte(cfg), 0o600))
		t.Cleanup(func() {
			n.stop()
			if t.Failed() {
				t.Logf("---- %s log (tail)\n%s", n.id, n.tail())
			}
		})
	}
	a, b, c := nodes[0], nodes[1], nodes[2]

	// The first node makes the fleet; its first admin password is written to a file.
	a.start()
	a.waitReady(90 * time.Second)
	pw, err := os.ReadFile(filepath.Join(a.dir, "data", "initial-admin-password"))
	require.NoError(t, err)
	password := strings.TrimSpace(string(pw))
	token := a.login(password)

	// The other two enrol with single-use tokens, then are admitted by the leader.
	for _, n := range []*fleetNode{b, c} {
		code, raw := a.call(http.MethodPost, "/api/v1/fleet/enrol-tokens", token, map[string]any{"id": n.id, "address": n.ip})
		require.Equal(t, http.StatusOK, code, string(raw))
		var tok struct{ Token, Fingerprint string }
		require.NoError(t, json.Unmarshal(raw, &tok), string(raw))
		tokFile := filepath.Join(n.dir, "enrol.token")
		require.NoError(t, os.WriteFile(tokFile, []byte(tok.Token), 0o600))
		out, err := exec.Command(piBin, "fleet", "enrol", "--controller", a.url(""), "--fingerprint", tok.Fingerprint,
			"--token-file", tokFile, "--id", n.id, "--dir", filepath.Join(n.dir, "data", "raft-tls")).CombinedOutput()
		require.NoError(t, err, string(out))

		n.start()
		code, raw = a.call(http.MethodPost, "/api/v1/fleet/voters", token, map[string]any{"id": n.id, "addr": fmt.Sprintf("%s:%d", n.ip, n.raft)})
		require.Equal(t, http.StatusOK, code, string(raw))
		n.waitReady(90 * time.Second)
	}
	return &realFleet{t: t, root: root, piBin: piBin, certFile: certFile, password: password, nodes: nodes, tokens: map[*fleetNode]string{a: token}}
}

// tokenOf signs the admin in on a node. Each node signs the admin in itself: the account and the signing keys are shared state.
func (f *realFleet) tokenOf(n *fleetNode) string {
	t := f.t
	if f.tokens[n] == "" {
		// A token made before the node takes over the fleet's shared signing key would stop working, so wait for that.
		// (The first node made the key, so it has nothing to take over.)
		require.Eventually(t, func() bool { return n == f.nodes[0] || n.logHas("setting=fleet.jwt_secret") }, 60*time.Second, 300*time.Millisecond, "%s uses the shared signing key", n.id)
		f.tokens[n] = n.login(f.password)
	}
	return f.tokens[n]
}

// writeUser makes an account through one node, trying until the write is accepted.
func (f *realFleet) writeUser(via *fleetNode, name string) {
	t := f.t
	t.Helper()
	tok := f.tokenOf(via)
	require.Eventually(t, func() bool {
		code, raw := via.call(http.MethodPost, "/api/v1/users", tok, map[string]string{"username": name, "password": "A-Long-Passw0rd!", "role": "viewer"})
		if code != http.StatusCreated && code != http.StatusOK {
			t.Logf("write %s via %s: %d %s", name, via.id, code, raw)
			return false
		}
		return true
	}, 60*time.Second, time.Second, "the write via %s is accepted", via.id)
}

// seen waits until a node lists the account.
func (f *realFleet) seen(n *fleetNode, name string) {
	t := f.t
	t.Helper()
	tok := f.tokenOf(n)
	require.Eventually(t, func() bool { return n.usernames(tok)[name] }, 60*time.Second, 500*time.Millisecond, "%s sees %s (it has %v)\n%s", n.id, name, n.usernames(tok), n.tail())
}

func TestReplicatedFleetOfRealProcesses(t *testing.T) {
	f := startRealFleet(t)
	nodes := f.nodes
	a, b, c := nodes[0], nodes[1], nodes[2]
	tokenOf, writeUser, seen := f.tokenOf, f.writeUser, f.seen

	// A write sent to a follower reaches every node.
	writeUser(b, "via-follower")
	for _, n := range nodes {
		seen(n, "via-follower")
	}

	// The leader (the node that made the fleet) is stopped without warning; the others elect one and take writes.
	a.stop()
	writeUser(c, "after-leader-loss")
	seen(b, "after-leader-loss")

	// It comes back and catches up on what it missed.
	a.start()
	a.waitReady(90 * time.Second)
	seen(a, "after-leader-loss")

	// Everything stops, then starts together, in no order: nothing is lost and writes still work.
	for _, n := range nodes {
		n.stop()
	}
	for _, n := range nodes {
		n.start()
	}
	for _, n := range nodes {
		n.waitReady(120 * time.Second)
	}
	f.tokens = map[*fleetNode]string{} // sessions do not matter across a restart; sign in again
	writeUser(a, "after-full-restart")
	for _, n := range nodes {
		seen(n, "after-full-restart")
		assert.True(t, n.usernames(tokenOf(n))["via-follower"], "%s still has the first write", n.id)
		assert.True(t, n.usernames(tokenOf(n))["after-leader-loss"], "%s still has the second write", n.id)
	}

	// A node that joins gets an agent token. It is never in plain text on any member's disk: the log holds an envelope
	// and the database holds it sealed with that member's own key.
	agentToken := joinSealedNode(t, a, tokenOf(a))
	for _, n := range nodes {
		require.Eventually(t, func() bool { return n.hasNode(tokenOf(n), "pi-sealed") }, 60*time.Second, 500*time.Millisecond, "%s sees the joined node\n%s", n.id, n.tail())
	}
	for _, n := range nodes {
		n.assertSecretsSealed(agentToken)
	}
}

// hasNode reports whether the node list (as this member serves it) holds a node with this name.
func (n *fleetNode) hasNode(token, name string) bool {
	code, raw := n.call(http.MethodGet, "/api/v1/nodes", token, nil)
	return code == http.StatusOK && strings.Contains(string(raw), `"`+name+`"`)
}

// assertSecretsSealed checks the files this member keeps for shared state and for its own database: the secret is in
// none of them in plain text, the log carries it as an envelope, and the database holds it sealed with the local key.
func (n *fleetNode) assertSecretsSealed(secret string) {
	n.t.Helper()
	var sawEnvelope, sawLocal bool
	for _, dir := range []string{filepath.Join(n.dir, "data")} {
		require.NoError(n.t, filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
			if err != nil || !info.Mode().IsRegular() || strings.HasSuffix(p, ".log") || strings.HasSuffix(p, ".sock") {
				return err
			}
			data, rerr := os.ReadFile(p)
			if rerr != nil {
				return rerr
			}
			assert.False(n.t, bytes.Contains(data, []byte(secret)), "%s: %s holds the agent token in plain text", n.id, p)
			base := filepath.Base(p)
			if strings.HasPrefix(base, "raft.db") || strings.Contains(p, "snapshots") {
				sawEnvelope = sawEnvelope || bytes.Contains(data, []byte("sealed:fleet:v1:"))
			}
			if strings.HasPrefix(base, "pi.db") {
				sawLocal = sawLocal || bytes.Contains(data, []byte("sealed:v1:"))
			}
			return nil
		}))
	}
	assert.True(n.t, sawEnvelope, "%s: the log holds the token as an envelope", n.id)
	assert.True(n.t, sawLocal, "%s: the database holds it sealed with the member's own key", n.id)
}

// joinSealedNode joins a node called pi-sealed through the member and returns the agent token it was given. Every
// member then keeps that token sealed in its own database.
func joinSealedNode(t *testing.T, via *fleetNode, adminToken string) string {
	t.Helper()
	code, raw := via.call(http.MethodPost, "/api/v1/join-tokens", adminToken, map[string]any{"description": "sealed secrets check"})
	require.Equal(t, http.StatusCreated, code, string(raw))
	var jt struct {
		Token string `json:"token"`
	}
	require.NoError(t, json.Unmarshal(raw, &jt), string(raw))
	var joined struct {
		AgentToken string `json:"agent_token"`
	}
	require.Eventually(t, func() bool {
		code, raw := via.call(http.MethodPost, "/api/v1/join", "", map[string]any{
			"join_token": jt.Token, "name": "pi-sealed", "mac_address": "02:00:00:00:5e:a1", "ip_address": "10.77.0.9",
		})
		if code != http.StatusOK && code != http.StatusCreated {
			t.Logf("join: %d %s", code, raw)
			return false
		}
		return json.Unmarshal(raw, &joined) == nil && joined.AgentToken != ""
	}, 60*time.Second, time.Second, "the node joins and is given an agent token")
	return joined.AgentToken
}
