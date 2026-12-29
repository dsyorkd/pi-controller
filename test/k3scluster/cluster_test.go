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
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	"google.golang.org/protobuf/encoding/protojson"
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

// machine runs the commands the upgrade code asks for on one server container.
type machine struct {
	name    string
	bin     string // the server's binary, on this host
	snapDir string // where the upgrade code looks for the snapshots, on this host
}

func (m machine) Run(ctx context.Context, _ []string, name string, args ...string) ([]byte, error) {
	switch {
	case name == m.bin && len(args) == 1 && args[0] == "--version":
		return exec.CommandContext(ctx, m.bin, "--version").CombinedOutput()
	case name == m.bin && len(args) > 0 && args[0] == "etcd-snapshot":
		out, err := docker(ctx, append([]string{"exec", m.name, "k3s"}, args...)...)
		if err != nil {
			return out, err
		}
		// K3s wrote the snapshot inside the container: bring it where the upgrade code checks it
		if err := os.MkdirAll(m.snapDir, 0o755); err != nil {
			return out, err
		}
		if cout, err := docker(ctx, "cp", m.name+":/var/lib/rancher/k3s/server/db/snapshots/.", m.snapDir); err != nil {
			return cout, err
		}
		return out, nil
	case name == "systemctl" && len(args) == 2 && args[0] == "restart":
		// stop, put the binary on this host in place of the one in the container, start
		if out, err := docker(ctx, "stop", m.name); err != nil {
			return out, err
		}
		if out, err := docker(ctx, "cp", m.bin, m.name+":/bin/k3s"); err != nil {
			return out, err
		}
		return docker(ctx, "start", m.name)
	}
	return nil, fmt.Errorf("the container machine does not run %s %v", name, args)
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
	dir, oldVersion, newVersion string
	ups                         map[string]*agent.K3sUpgrader
	kube                        *adapters.Kube
	cs                          kubernetes.Interface
	engine                      *rollout.Engine
	store                       *memStore
}

func newRig(t *testing.T) *rig {
	t.Helper()
	dir := env(t, "K3SC_DIR")
	r := &rig{dir: dir, oldVersion: env(t, "K3SC_OLD"), newVersion: env(t, "K3SC_NEW"), ups: map[string]*agent.K3sUpgrader{}, store: &memStore{}}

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

	newBin, err := os.ReadFile(filepath.Join(dir, "k3s-new"))
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(newBin)
	hash := hex.EncodeToString(sum[:])
	fetch := func(_ context.Context, url string) (io.ReadCloser, error) {
		switch {
		case strings.HasSuffix(url, "/v"+strings.TrimPrefix(r.newVersion, "v")+"/k3s"), strings.HasSuffix(url, "/"+r.newVersion+"/k3s"):
			return io.NopCloser(bytes.NewReader(newBin)), nil
		case strings.Contains(url, "/"+r.newVersion+"/sha256sum-"):
			return io.NopCloser(strings.NewReader(hash + "  k3s\n" + hash + "  k3s-arm64\n" + hash + "  k3s-armhf\n")), nil
		}
		return nil, fmt.Errorf("no such download: %s", url)
	}
	for i, name := range nodes {
		nd := filepath.Join(dir, fmt.Sprintf("n%d", i+1))
		paths := agent.K3sUpgradePaths{
			K3sPaths:     agent.K3sPaths{Binary: filepath.Join(nd, "bin", "k3s"), ServerUnit: filepath.Join(nd, "k3s.service")},
			RestoreDir:   filepath.Join(nd, "restore"),
			DataDir:      filepath.Join(nd, "data"),
			DownloadBase: "https://releases.test",
		}
		r.ups[name] = agent.NewK3sUpgrader(paths, machine{name: name, bin: paths.Binary, snapDir: filepath.Join(paths.DataDir, "server", "db", "snapshots")}, fetch, "amd64")
	}

	r.kube = &adapters.Kube{Ops: ops, Etcd: etcdProbe{dir: dir, image: strings.TrimSpace(string(image))}, Poll: 2 * time.Second, ReadyTimeout: 8 * time.Minute, StableReads: 3}
	pk := &adapters.Packages{
		NodeVersion: func(ctx context.Context, n string) (string, error) {
			v, err := ops.NodeKubeletVersion(ctx, n)
			return v, err
		},
		Agent:     noPackages{},
		Resolve:   func(n string) (*models.Node, error) { return &models.Node{Name: n}, nil },
		K3s:       k3sAgent{up: r.ups},
		TargetK3s: r.newVersion,
	}
	r.engine = &rollout.Engine{Cluster: r.kube, Node: node{pk}, Maint: noMaintenance{}, Store: r.store, Soak: 5 * time.Second}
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
