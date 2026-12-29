//go:build k3scluster

// Package k3scluster proves the rolling update on three real K3s servers with
// embedded etcd, running as containers (run.sh starts them). It drives the real
// rollout engine, the real Kubernetes and etcd adapters and the real K3s upgrade
// code; only the machine underneath is a container, so "restart the service" is
// "restart the container with the new binary copied in".
package k3scluster

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	"google.golang.org/protobuf/encoding/protojson"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/dsyorkd/pi-controller/internal/agent"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/rollout"
	"github.com/dsyorkd/pi-controller/internal/rollout/adapters"
	"github.com/dsyorkd/pi-controller/internal/updateplan"
	"github.com/dsyorkd/pi-controller/pkg/k8s"
	pb "github.com/dsyorkd/pi-controller/proto"
)

var nodes = []string{"pc-k3s-1", "pc-k3s-2", "pc-k3s-3"}

func env(t *testing.T, key string) string {
	t.Helper()
	v := os.Getenv(key)
	if v == "" {
		t.Skipf("%s is not set: run test/k3scluster/run.sh", key)
	}
	return v
}

func docker(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "docker", args...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	if err != nil {
		err = fmt.Errorf("docker %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(out.String()))
	}
	return out.Bytes(), err
}

// etcdProbe runs the agent's etcd check beside a server: in a container that shares
// its network and files. A stopped server cannot be asked, and says so as an error.
type etcdProbe struct{ dir, image string }

func (p etcdProbe) EtcdHealth(ctx context.Context, node string) (*pb.EtcdHealth, error) {
	out, err := docker(ctx, "run", "--rm", "--network", "container:"+node, "--volumes-from", node,
		"-v", filepath.Join(p.dir, "etcdprobe")+":/probe:ro", "--entrypoint", "/probe", p.image)
	if err != nil {
		return nil, err
	}
	h := &pb.EtcdHealth{}
	if err := protojson.Unmarshal(bytes.TrimSpace(out), h); err != nil {
		return nil, fmt.Errorf("etcd probe on %s: %w: %s", node, err, out)
	}
	return h, nil
}

// machine runs the commands the upgrade code asks for on one server container. K3s's server folder is the host's own
// (a bind mount, as on a node), so the datastore steps work on the real files.
type machine struct {
	name     string
	bin      string // the server's binary, on this host
	dataDir  string // the K3s data dir on this host: its "server" folder is the container's /var/lib/rancher/k3s/server
	ip       string
	image    string // the image the cluster started from
	token    string
	hostBase string // where the restore folders live: shown to the container read-only at the same path
}

const containerServerDir = "/var/lib/rancher/k3s/server"

func (m machine) Run(ctx context.Context, _ []string, name string, args ...string) ([]byte, error) {
	switch {
	case name == m.bin && len(args) == 1 && args[0] == "--version":
		return exec.CommandContext(ctx, m.bin, "--version").CombinedOutput()
	case name == m.bin && len(args) > 0 && args[0] == "etcd-snapshot":
		return docker(ctx, append([]string{"exec", m.name, "k3s"}, args...)...)
	case name == m.bin && len(args) > 0 && args[0] == "server":
		// the datastore restore: K3s runs once, with the binary and folders of this server, and exits
		in := []string{"run", "--rm", "--privileged", "--network", "pc-k3s-net", "--ip", m.ip, "--hostname", m.name,
			"-e", "K3S_TOKEN=" + m.token, "-v", m.bin + ":/pc-k3s:ro", "-v", filepath.Join(m.dataDir, "server") + ":" + containerServerDir,
			"-v", m.hostBase + ":" + m.hostBase + ":ro", "--entrypoint", "/pc-k3s", m.image}
		for _, a := range args {
			in = append(in, strings.Replace(a, filepath.Join(m.dataDir, "server"), containerServerDir, 1))
		}
		return docker(ctx, in...)
	case name == "systemctl" && len(args) == 2 && args[0] == "restart":
		if out, err := docker(ctx, "stop", m.name); err != nil {
			return out, err
		}
		return m.start(ctx)
	case name == "systemctl" && len(args) == 2 && args[0] == "stop":
		return docker(ctx, "stop", m.name)
	case name == "systemctl" && len(args) == 2 && args[0] == "start":
		return m.start(ctx)
	case name == "systemctl" && len(args) == 3 && args[0] == "is-active":
		out, err := docker(ctx, "inspect", "-f", "{{.State.Running}}", m.name)
		if err == nil && strings.TrimSpace(string(out)) != "true" {
			err = errors.New("not active")
		}
		return out, err
	}
	return nil, fmt.Errorf("the container machine does not run %s %v", name, args)
}

// start puts the binary on this host in place of the one in the container, then starts it: a service start reads the
// installed binary.
func (m machine) start(ctx context.Context) ([]byte, error) {
	if out, err := docker(ctx, "cp", m.bin, m.name+":/bin/k3s"); err != nil {
		return out, err
	}
	return docker(ctx, "start", m.name)
}

// k3sAgent is the agent side of the K3s steps, over the real upgrade code.
type k3sAgent struct{ up map[string]*agent.K3sUpgrader }

func (a k3sAgent) SaveK3sRestorePoint(ctx context.Context, n *models.Node, id string) (*pb.K3SRestorePoint, error) {
	rp, err := a.up[n.Name].Save(ctx, id)
	if err != nil {
		return nil, err
	}
	return &pb.K3SRestorePoint{Version: rp.Version, Snapshot: rp.Snapshot}, nil
}
func (a k3sAgent) UpgradeK3s(ctx context.Context, n *models.Node, v string) error {
	return a.up[n.Name].Upgrade(ctx, v)
}
func (a k3sAgent) RollbackK3s(ctx context.Context, n *models.Node, id string) error {
	return a.up[n.Name].Rollback(ctx, id)
}
func (a k3sAgent) PinK3sRestorePoint(_ context.Context, n *models.Node, id, holder string) error {
	_, err := a.up[n.Name].Pin(id, holder)
	return err
}
func (a k3sAgent) UnpinK3sRestorePoint(_ context.Context, n *models.Node, id string) error {
	_, err := a.up[n.Name].Unpin(id)
	return err
}

// noPackages stands in for the package side: these steps change no packages.
type noPackages struct{ adapters.PackageAgent }

func (noPackages) SaveRestorePoint(context.Context, *models.Node, []string) (*pb.RestorePoint, error) {
	return &pb.RestorePoint{Ref: "no-packages", Supported: true}, nil
}
func (noPackages) PinRestorePoint(context.Context, *models.Node, string, string) (*pb.RestorePoint, error) {
	return &pb.RestorePoint{Ref: "no-packages"}, nil
}

// node is the rollout's Node: the real adapter, plus the two calls these steps never make.
type node struct{ *adapters.Packages }

func (node) Reboot(context.Context, string) error { return errors.New("not used by a K3s-only step") }
func (node) WaitAgent(context.Context, string) error {
	return errors.New("not used by a K3s-only step")
}

type noMaintenance struct{}

func (noMaintenance) Start(string) error { return nil }
func (noMaintenance) End(string) error   { return nil }

type memStore struct {
	mu sync.Mutex
	m  map[string]rollout.Rollout
}

func (s *memStore) Save(r *rollout.Rollout) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m == nil {
		s.m = map[string]rollout.Rollout{}
	}
	s.m[r.ID] = *r
	return nil
}

func (s *memStore) Load(id string) (*rollout.Rollout, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.m[id]
	if !ok {
		return nil, rollout.ErrNotFound
	}
	return &r, nil
}

// proxy is a plain TCP front for the three API servers: it dials the first one that
// answers. Like a load balancer, it keeps the API reachable as long as one server is up.
func proxy(t *testing.T, backends []string) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	var next atomic.Uint32
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				start := int(next.Add(1))
				for i := range backends {
					b, err := net.DialTimeout("tcp", backends[(start+i)%len(backends)], 2*time.Second)
					if err != nil {
						continue
					}
					defer b.Close()
					done := make(chan struct{}, 2)
					go func() { _, _ = io.Copy(b, c); done <- struct{}{} }()
					go func() { _, _ = io.Copy(c, b); done <- struct{}{} }()
					<-done
					return
				}
			}()
		}
	}()
	return l.Addr().String()
}

type rig struct {
	dir, oldVersion, newVersion, minorVersion string
	ups                                       map[string]*agent.K3sUpgrader
	pk                                        *adapters.Packages
	image                                     string // the image the cluster started from
	kube                                      *adapters.Kube
	cs                                        kubernetes.Interface
	engine                                    *rollout.Engine
	store                                     *memStore
}

func newRig(t *testing.T) *rig {
	t.Helper()
	dir := env(t, "K3SC_DIR")
	r := &rig{dir: dir, oldVersion: env(t, "K3SC_OLD"), newVersion: env(t, "K3SC_NEW"), minorVersion: env(t, "K3SC_MINOR"), ups: map[string]*agent.K3sUpgrader{}, store: &memStore{}}

	kc, err := os.ReadFile(filepath.Join(dir, "kubeconfig.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	addr := proxy(t, []string{"127.0.0.1:16441", "127.0.0.1:16442", "127.0.0.1:16443"})
	kc = []byte(strings.ReplaceAll(string(kc), "https://127.0.0.1:6443", "https://"+addr))
	rc, err := clientcmd.RESTConfigFromKubeConfig(kc)
	if err != nil {
		t.Fatal(err)
	}
	rc.Timeout = 5 * time.Second
	if r.cs, err = kubernetes.NewForConfig(rc); err != nil {
		t.Fatal(err)
	}
	log := logrus.New()
	log.SetLevel(logrus.WarnLevel)
	ops, err := k8s.NewClientFromKubeconfig(kc, log)
	if err != nil {
		t.Fatal(err)
	}
	image, err := os.ReadFile(filepath.Join(dir, "old-image"))
	if err != nil {
		t.Fatal(err)
	}

	// the downloads the upgrade code asks for: the new patch release and the next minor, from the files up.sh took out of their images
	type release struct {
		bin  []byte
		hash string
	}
	releases := map[string]release{}
	for version, file := range map[string]string{r.newVersion: "k3s-new", r.minorVersion: "k3s-minor"} {
		bin, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(bin)
		releases[version] = release{bin, hex.EncodeToString(sum[:])}
	}
	fetch := func(_ context.Context, url string) (io.ReadCloser, error) {
		for version, rel := range releases {
			switch {
			case strings.HasSuffix(url, "/"+version+"/k3s"):
				return io.NopCloser(bytes.NewReader(rel.bin)), nil
			case strings.Contains(url, "/"+version+"/sha256sum-"):
				return io.NopCloser(strings.NewReader(rel.hash + "  k3s\n" + rel.hash + "  k3s-arm64\n" + rel.hash + "  k3s-armhf\n")), nil
			}
		}
		return nil, fmt.Errorf("no such download: %s", url)
	}
	for i, name := range nodes {
		nd := filepath.Join(dir, fmt.Sprintf("n%d", i+1))
		paths := agent.K3sUpgradePaths{
			K3sPaths:     agent.K3sPaths{Binary: filepath.Join(nd, "bin", "k3s"), ServerUnit: filepath.Join(nd, "k3s.service"), ConfigDir: filepath.Join(nd, "config")},
			RestoreDir:   filepath.Join(nd, "restore"),
			DataDir:      filepath.Join(nd, "data"),
			DownloadBase: "https://releases.test",
		}
		m := machine{name: name, bin: paths.Binary, dataDir: paths.DataDir, ip: fmt.Sprintf("172.29.0.1%d", i+1), image: strings.TrimSpace(string(image)), token: "pcproof", hostBase: paths.RestoreDir}
		r.ups[name] = agent.NewK3sUpgrader(paths, m, fetch, "amd64")
	}

	r.image = strings.TrimSpace(string(image))
	r.kube = &adapters.Kube{Ops: ops, Etcd: etcdProbe{dir: dir, image: r.image}, Poll: 2 * time.Second, ReadyTimeout: 8 * time.Minute, StableReads: 3}
	r.pk = &adapters.Packages{
		NodeVersion: func(ctx context.Context, n string) (string, error) {
			v, err := ops.NodeKubeletVersion(ctx, n)
			return v, err
		},
		Agent:     noPackages{},
		Resolve:   func(n string) (*models.Node, error) { return &models.Node{Name: n}, nil },
		K3s:       k3sAgent{up: r.ups},
		TargetK3s: r.newVersion,
	}
	r.engine = &rollout.Engine{Cluster: r.kube, Node: node{r.pk}, Maint: noMaintenance{}, Store: r.store, Soak: 5 * time.Second}
	return r
}

func (r *rig) plan(t *testing.T, id string, names ...string) {
	t.Helper()
	var batches []updateplan.Batch
	for _, n := range names {
		batches = append(batches, updateplan.Batch{Cluster: "proof", Steps: []updateplan.Step{{Node: n, K3s: true}}})
	}
	ro, err := rollout.New(id, "proof", updateplan.Plan{Batches: batches})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.store.Save(ro); err != nil {
		t.Fatal(err)
	}
}

// run starts a rollout with the id the Kube adapter marks its cordons with.
func (r *rig) run(ctx context.Context, id string) error {
	r.kube.Owner = id
	return r.engine.Run(ctx, id)
}

func (r *rig) nodeVersions(ctx context.Context) (map[string]string, error) {
	list, err := r.cs.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, n := range list.Items {
		out[n.Name] = n.Status.NodeInfo.KubeletVersion
	}
	return out, nil
}

// waitHealthy waits, with no fixed sleep, until every server is Ready and every etcd member answers.
func (r *rig) waitHealthy(ctx context.Context, t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(6 * time.Minute)
	var err error
	for time.Now().Before(deadline) {
		if err = r.kube.ServersHealthy(ctx, ""); err == nil {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(3 * time.Second):
		}
	}
	t.Fatalf("the cluster did not become healthy: %v", err)
}

func TestThreeServerRollout(t *testing.T) {
	r := newRig(t)
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Minute)
	defer cancel()
	r.waitHealthy(ctx, t)
	if v, err := r.nodeVersions(ctx); err != nil || len(v) != 3 {
		t.Fatalf("nodes %v err %v", v, err)
	}

	// Case 1: one etcd member is stopped. The next server must not be taken down.
	t.Run("a stopped etcd member refuses the next server", func(t *testing.T) {
		if out, err := docker(ctx, "stop", "pc-k3s-3"); err != nil {
			t.Fatal(err, string(out))
		}
		// at once, before Kubernetes has noticed: the refusal comes from etcd, not from a NotReady node
		err := r.kube.ServersHealthy(ctx, "pc-k3s-1")
		if err == nil || !strings.Contains(err.Error(), "etcd") {
			t.Fatalf("with one member stopped the next server could go: %v", err)
		}
		r.plan(t, "r-refused", "pc-k3s-1", "pc-k3s-2")
		if err := r.run(ctx, "r-refused"); err == nil {
			t.Fatal("the rollout ran with a member down")
		}
		ro, _ := r.store.Load("r-refused")
		if ro.Status != rollout.StatusPaused || !strings.Contains(ro.Nodes[0].Err, "etcd") {
			t.Fatalf("status %s, error %q", ro.Status, ro.Nodes[0].Err)
		}
		if v, err := r.nodeVersions(ctx); err != nil || v["pc-k3s-1"] != r.oldVersion || v["pc-k3s-2"] != r.oldVersion {
			t.Fatalf("a server was changed: %v %v", v, err)
		}
		if err := r.engine.Abort(ctx, "r-refused"); err != nil {
			t.Fatal(err)
		}
		if out, err := docker(ctx, "start", "pc-k3s-3"); err != nil {
			t.Fatal(err, string(out))
		}
		r.waitHealthy(ctx, t)
	})

	// Case 2: one node is updated, then rolled back from its restore point.
	t.Run("one node rolls back", func(t *testing.T) {
		r.plan(t, "r-back", "pc-k3s-3")
		if err := r.run(ctx, "r-back"); err != nil {
			t.Fatal(err)
		}
		if v, _ := r.nodeVersions(ctx); v["pc-k3s-3"] != r.newVersion {
			t.Fatalf("the node was not updated: %v", v)
		}
		if err := r.engine.Rollback(ctx, "r-back", "pc-k3s-3", false); err != nil {
			t.Fatal(err)
		}
		if v, _ := r.nodeVersions(ctx); v["pc-k3s-3"] != r.oldVersion || v["pc-k3s-1"] != r.oldVersion {
			t.Fatalf("after the rollback: %v", v)
		}
		r.waitHealthy(ctx, t)
	})

	// Case 3: a patch update across all three servers, with the API answering throughout.
	t.Run("a patch update across all three keeps the API answering", func(t *testing.T) {
		var last atomic.Int64
		last.Store(time.Now().UnixNano())
		var maxGap atomic.Int64
		stop := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				case <-time.After(500 * time.Millisecond):
				}
				if _, err := r.cs.Discovery().ServerVersion(); err == nil {
					now := time.Now().UnixNano()
					if gap := now - last.Swap(now); gap > maxGap.Load() {
						maxGap.Store(gap)
					}
				}
			}
		}()
		r.plan(t, "r-all", nodes...)
		err := r.run(ctx, "r-all")
		close(stop)
		wg.Wait()
		if err != nil {
			t.Fatal(err)
		}
		ro, _ := r.store.Load("r-all")
		if ro.Status != rollout.StatusDone {
			t.Fatalf("status %s: %s", ro.Status, ro.Message)
		}
		v, err := r.nodeVersions(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range nodes {
			if v[n] != r.newVersion {
				t.Fatalf("%s is on %s: %v", n, v[n], v)
			}
		}
		if gap := time.Duration(maxGap.Load()); gap > 20*time.Second {
			t.Fatalf("the API did not answer for %s", gap)
		} else {
			t.Logf("longest time without an answer from the API: %s", gap)
		}
		r.waitHealthy(ctx, t)
	})
}

// dsAgent is the agent side of the datastore steps, over the real upgrade code.
type dsAgent struct{ up map[string]*agent.K3sUpgrader }

func (a dsAgent) RestoreK3sDatastore(ctx context.Context, n *models.Node, id, step string) (*pb.RestoreK3SDatastoreResponse, error) {
	info, err := a.up[n.Name].RestoreDatastore(ctx, id, step)
	if err != nil {
		return nil, err
	}
	return &pb.RestoreK3SDatastoreResponse{Version: info.Version, Snapshot: info.Snapshot, SnapshotUnix: info.SnapshotUnix}, nil
}

// failStep makes one datastore step fail where the test says, like a node whose agent stops answering at that point.
type failStep struct {
	rollout.Datastore
	mu         sync.Mutex
	node, step string
}

func (f *failStep) failAt(node, step string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.node, f.step = node, step
}

func (f *failStep) Step(ctx context.Context, node, id, step string) (rollout.DatastoreInfo, error) {
	f.mu.Lock()
	hit := f.node == node && f.step == step
	f.mu.Unlock()
	if hit {
		return rollout.DatastoreInfo{}, fmt.Errorf("the test stopped %s here", step)
	}
	return f.Datastore.Step(ctx, node, id, step)
}

// eventually retries a call to the API until it answers: while a server restarts, some calls are refused.
func eventually(ctx context.Context, t *testing.T, what string, f func() error) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Minute)
	var err error
	for time.Now().Before(deadline) {
		if err = f(); err == nil {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(2 * time.Second):
		}
	}
	t.Fatalf("%s: %v", what, err)
}

// members asks every server's etcd for the cluster's member list and checks they all see the same three members.
func (r *rig) members(ctx context.Context, t *testing.T) {
	t.Helper()
	probe := etcdProbe{dir: r.dir, image: r.image}
	var first []string
	for _, n := range nodes {
		var h *pb.EtcdHealth
		eventually(ctx, t, "etcd member list from "+n, func() error {
			var err error
			if h, err = probe.EtcdHealth(ctx, n); err != nil {
				return err
			}
			if !h.GetHealthy() || len(h.GetMembers()) != 3 {
				return fmt.Errorf("healthy=%v, %d members: %v", h.GetHealthy(), len(h.GetMembers()), h.GetError())
			}
			return nil
		})
		var names []string
		for _, m := range h.GetMembers() {
			names = append(names, m.GetName())
		}
		sort.Strings(names)
		if first == nil {
			first = names
			t.Logf("etcd members, as %s sees them: %v", n, names)
		} else if strings.Join(first, ",") != strings.Join(names, ",") {
			t.Fatalf("%s sees members %v, the first server saw %v", n, names, first)
		}
	}
	for i, n := range nodes {
		if !strings.HasPrefix(first[i], n+"-") {
			t.Fatalf("the member list %v is not the three servers", first)
		}
	}
}

func (r *rig) hasConfigMap(ctx context.Context, name string) (bool, error) {
	_, err := r.cs.CoreV1().ConfigMaps("default").Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	return err == nil, err
}

func (r *rig) putConfigMap(ctx context.Context, t *testing.T, name string) {
	t.Helper()
	eventually(ctx, t, "create "+name, func() error {
		_, err := r.cs.CoreV1().ConfigMaps("default").Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name}, Data: map[string]string{"made": time.Now().UTC().Format(time.RFC3339)}}, metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(err) {
			return nil
		}
		return err
	})
}

func (r *rig) expectConfigMap(ctx context.Context, t *testing.T, name string, want bool) {
	t.Helper()
	eventually(ctx, t, "read "+name, func() error {
		got, err := r.hasConfigMap(ctx, name)
		if err != nil {
			return err
		}
		if got != want {
			t.Fatalf("config map %s present=%v, want %v", name, got, want)
		}
		return nil
	})
}

func (r *rig) allOn(ctx context.Context, t *testing.T, version string) {
	t.Helper()
	eventually(ctx, t, "node versions", func() error {
		v, err := r.nodeVersions(ctx)
		if err != nil {
			return err
		}
		for _, n := range nodes {
			if v[n] != version {
				return fmt.Errorf("%s is on %q, not %s (%v)", n, v[n], version, v)
			}
		}
		return nil
	})
}

// TestMinorUpgradeAndBack updates all three servers to the next minor K3s, changes something in the cluster, and then
// rolls the whole cluster back with the cluster-wide rollback: every server, the old data and the cluster's own
// (etcd) member list have to be what they were before the update, and the later change has to be gone. Before that, a
// rollback that stops before any data moved is cancelled, and the servers run what they ran.
func TestMinorUpgradeAndBack(t *testing.T) {
	r := newRig(t)
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Minute)
	defer cancel()
	r.waitHealthy(ctx, t)
	v, err := r.nodeVersions(ctx)
	if err != nil || len(v) != 3 {
		t.Fatalf("nodes %v err %v", v, err)
	}
	from := v[nodes[0]]
	r.allOn(ctx, t, from)

	// the cluster as it is before the update: this must be there after the rollback
	r.putConfigMap(ctx, t, "before-upgrade")
	r.members(ctx, t)

	// The minor update, the first server first: it started the cluster, and only it can restore the datastore.
	r.pk.TargetK3s = r.minorVersion
	r.plan(t, "r-minor", nodes...)
	if err := r.run(ctx, "r-minor"); err != nil {
		t.Fatal(err)
	}
	r.allOn(ctx, t, r.minorVersion)
	r.waitHealthy(ctx, t)
	t.Logf("all three servers run %s", r.minorVersion)

	// something done after the update: the rollback must take it away
	r.putConfigMap(ctx, t, "after-upgrade")
	r.members(ctx, t)

	data := &failStep{Datastore: &adapters.Datastore{Agent: dsAgent{r.ups}, Resolve: func(n string) (*models.Node, error) { return &models.Node{Name: n}, nil }}}
	mb := &rollout.MinorBackEngine{Cluster: r.kube, Data: data, Store: r.store, Maint: noMaintenance{},
		Servers: func(context.Context, string) ([]string, error) { return nodes, nil }}

	plan, err := mb.Plan(ctx, "r-minor")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("plan: restore on %s from the snapshot of %s, servers %v, back to %s", plan.Restore, time.Unix(plan.SnapshotUnix, 0).UTC().Format(time.RFC3339), plan.Servers, plan.Version)
	if plan.Restore != nodes[0] || len(plan.Servers) != 3 || plan.Version != from || plan.SnapshotUnix == 0 || plan.SnapshotUnix > time.Now().Unix() {
		t.Fatalf("plan %+v", plan)
	}
	confirm := rollout.MinorBackConfirm{Cluster: plan.Cluster, SnapshotUnix: plan.SnapshotUnix}

	t.Run("nothing starts without the confirmation", func(t *testing.T) {
		if err := mb.Run(ctx, "r-minor", rollout.MinorBackConfirm{Cluster: plan.Cluster, SnapshotUnix: plan.SnapshotUnix + 60}); err == nil {
			t.Fatal("the rollback ran with the wrong snapshot time")
		}
		r.allOn(ctx, t, r.minorVersion)
		r.expectConfigMap(ctx, t, "after-upgrade", true)
	})

	// A rollback that stops after two servers were stopped and before any data moved: cancel puts them back.
	t.Run("a cancel before any data moves", func(t *testing.T) {
		data.failAt(plan.Restore, "stop") // the other two are stopped by then; the restoring server is not
		err := mb.Run(ctx, "r-minor", confirm)
		data.failAt("", "")
		if err == nil {
			t.Fatal("the rollback did not stop where the test made it")
		}
		ro, _ := r.store.Load("r-minor")
		if ro.MinorBack == nil || ro.MinorBack.Phase != rollout.MinorBackFailed || ro.MinorBack.Moved {
			t.Fatalf("saved progress %+v", ro.MinorBack)
		}
		for _, n := range nodes[1:] {
			if out, _ := docker(ctx, "inspect", "-f", "{{.State.Running}}", n); strings.TrimSpace(string(out)) != "false" {
				t.Fatalf("%s should be stopped by now", n)
			}
		}
		if err := mb.Cancel(ctx, "r-minor"); err != nil {
			t.Fatal(err)
		}
		ro, _ = r.store.Load("r-minor")
		if ro.MinorBack.Phase != rollout.MinorBackCancelled {
			t.Fatalf("phase %s", ro.MinorBack.Phase)
		}
		r.allOn(ctx, t, r.minorVersion) // they run what they ran
		r.waitHealthy(ctx, t)
		r.members(ctx, t)
		r.expectConfigMap(ctx, t, "before-upgrade", true)
		r.expectConfigMap(ctx, t, "after-upgrade", true) // nothing was rolled back
		for _, n := range nodes {
			if _, err := os.Stat(filepath.Join(r.dir, "n"+n[len(n)-1:], "data", "server", "db", "etcd")); err != nil {
				t.Fatalf("%s lost its datastore: %v", n, err)
			}
		}
	})

	// The rollback itself, on the cancelled one: the person changed their mind again.
	t.Run("the whole cluster goes back", func(t *testing.T) {
		if err := mb.Run(ctx, "r-minor", confirm); err != nil {
			t.Fatal(err)
		}
		ro, _ := r.store.Load("r-minor")
		if ro.MinorBack.Phase != rollout.MinorBackDone {
			t.Fatalf("phase %s: %s", ro.MinorBack.Phase, ro.MinorBack.Err)
		}
		r.allOn(ctx, t, from)
		r.waitHealthy(ctx, t)
		r.members(ctx, t)
		r.expectConfigMap(ctx, t, "before-upgrade", true) // the older data is back
		r.expectConfigMap(ctx, t, "after-upgrade", false) // the later change is gone

		// what was there is kept, not deleted: the two that rejoined set their datastore aside, the restoring one keeps K3s's own copy
		for _, n := range nodes[1:] {
			kept, _ := filepath.Glob(filepath.Join(r.dir, "n"+n[len(n)-1:], "data", "server", "db.pictl-*"))
			if len(kept) == 0 {
				t.Fatalf("%s did not keep its datastore", n)
			}
		}
		if kept, _ := filepath.Glob(filepath.Join(r.dir, "n1", "data", "server", "db", "etcd-old*")); len(kept) == 0 {
			t.Fatal("the restoring server did not keep its old datastore")
		}
	})
}
