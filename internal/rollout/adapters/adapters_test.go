package adapters

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/dsyorkd/pi-controller/internal/agentclient"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/rollout"
	"github.com/dsyorkd/pi-controller/internal/updateplan"
	"github.com/dsyorkd/pi-controller/pkg/k8s"
	pb "github.com/dsyorkd/pi-controller/proto"
)

type fakeAgent struct {
	rp        *pb.RestorePoint
	preview   *pb.PackagePreview
	previewEr error
	jobStates []string // state per poll
	polls     int
	calls     []string
	jobErr    string
	pinErr    error
}

func (f *fakeAgent) PackageVersions(context.Context, *models.Node, []string) (*pb.PackageVersionsResponse, error) {
	return nil, nil
}
func (f *fakeAgent) SaveRestorePoint(context.Context, *models.Node, []string) (*pb.RestorePoint, error) {
	f.calls = append(f.calls, "save")
	return f.rp, nil
}
func (f *fakeAgent) StartPackageJob(_ context.Context, _ *models.Node, action string, pkgs []string, _ bool) (string, error) {
	f.calls = append(f.calls, "job "+action+" "+strings.Join(pkgs, ","))
	return "j1", nil
}
func (f *fakeAgent) StartPackageRestore(_ context.Context, _ *models.Node, ref string, names []string) (string, error) {
	f.calls = append(f.calls, "restore "+ref+" "+strings.Join(names, ","))
	return "j2", nil
}
func (f *fakeAgent) PreviewPackageRestore(context.Context, *models.Node, string, []string) (*pb.PackagePreview, error) {
	return f.preview, f.previewEr
}
func (f *fakeAgent) PackageJob(context.Context, *models.Node, string, int) (*pb.PackageJobStatus, error) {
	st := "succeeded"
	if f.polls < len(f.jobStates) {
		st = f.jobStates[f.polls]
	}
	f.polls++
	return &pb.PackageJobStatus{State: st, Error: f.jobErr, ExitCode: 100}, nil
}

func (f *fakeAgent) PinRestorePoint(_ context.Context, _ *models.Node, ref, holder string) (*pb.RestorePoint, error) {
	f.calls = append(f.calls, "pin "+ref+" "+holder)
	if f.pinErr != nil {
		return nil, f.pinErr
	}
	return &pb.RestorePoint{Ref: ref}, nil
}

func pk(f *fakeAgent) *Packages {
	return &Packages{Agent: f, Poll: time.Millisecond, Resolve: func(n string) (*models.Node, error) { return &models.Node{Name: n}, nil }}
}

func goodRP() *pb.RestorePoint {
	return &pb.RestorePoint{Ref: "rp-1-1", Supported: true, Entries: []*pb.RestorePointEntry{
		{Name: "curl", OldVersion: "1", NewVersion: "2", Saved: true},
		{Name: "vim", OldVersion: "3", Saved: true}, // nothing waiting
	}}
}

func TestSaveRestorePointMapsPackagesAndRefusesGaps(t *testing.T) {
	f := &fakeAgent{rp: goodRP()}
	rp, err := pk(f).SaveRestorePoint(context.Background(), "w1", "r", updateplan.Step{})
	if err != nil || rp.Ref != "rp-1-1" || len(rp.Packages) != 1 || rp.Packages[0] != "curl 1->2" {
		t.Fatalf("rp %+v err %v", rp, err)
	}
	f.rp = &pb.RestorePoint{Supported: false, UnsupportedReason: "apk"}
	if _, err := pk(f).SaveRestorePoint(context.Background(), "w1", "r", updateplan.Step{}); err == nil || !strings.Contains(err.Error(), "apk") {
		t.Fatalf("err %v", err)
	}
	f.rp = &pb.RestorePoint{Ref: "x", Supported: true, Entries: []*pb.RestorePointEntry{{Name: "curl", NewVersion: "2", NotSavedReason: "gone"}}}
	if _, err := pk(f).SaveRestorePoint(context.Background(), "w1", "r", updateplan.Step{}); err == nil || !strings.Contains(err.Error(), "curl") {
		t.Fatalf("an unsaved package must fail the restore point: %v", err)
	}
	f.rp = &pb.RestorePoint{Supported: true}
	if _, err := pk(f).SaveRestorePoint(context.Background(), "w1", "r", updateplan.Step{}); err == nil {
		t.Fatal("an empty ref must fail")
	}
}

func TestUpgradeWaitsForTheJobAndReportsFailure(t *testing.T) {
	f := &fakeAgent{jobStates: []string{"running", "running", "succeeded"}}
	if err := pk(f).UpgradePackages(context.Background(), "w1"); err != nil || f.polls != 3 || f.calls[0] != "job upgrade_all " {
		t.Fatalf("err %v polls %d calls %v", err, f.polls, f.calls)
	}
	f = &fakeAgent{jobStates: []string{"failed"}, jobErr: "dpkg broke"}
	if err := pk(f).UpgradePackages(context.Background(), "w1"); err == nil || !strings.Contains(err.Error(), "dpkg broke") {
		t.Fatalf("err %v", err)
	}
	p := pk(&fakeAgent{})
	p.Names = func(string) []string { return []string{"curl"} }
	if err := p.UpgradePackages(context.Background(), "w1"); err != nil || !strings.HasPrefix(p.Agent.(*fakeAgent).calls[0], "job upgrade_only curl") {
		t.Fatalf("named upgrade: %v %v", err, p.Agent.(*fakeAgent).calls)
	}
}

func TestRollbackThatDidNotHappenSaysSo(t *testing.T) {
	rp := &rollout.RestorePoint{Ref: "rp-1-1", Packages: []string{"curl 1->2", "libfoo 4->5"}}
	cases := map[string]*fakeAgent{
		"refused":      {preview: &pb.PackagePreview{Simulated: true, Refused: "protected: libc6"}},
		"unreadable":   {preview: &pb.PackagePreview{Simulated: false}},
		"removes":      {preview: &pb.PackagePreview{Simulated: true, Removals: []*pb.PackageRemoval{{Name: "other"}}}},
		"preview fail": {previewEr: errors.New("agent down")},
	}
	for name, f := range cases {
		err := pk(f).RollbackPackages(context.Background(), "w1", rp)
		if err == nil || !strings.Contains(err.Error(), "did not happen") {
			t.Fatalf("%s: err %v", name, err)
		}
		for _, c := range f.calls {
			if strings.HasPrefix(c, "restore") {
				t.Fatalf("%s: the downgrade was started anyway", name)
			}
		}
	}
	ok := &fakeAgent{preview: &pb.PackagePreview{Simulated: true}, jobStates: []string{"running", "succeeded"}}
	if err := pk(ok).RollbackPackages(context.Background(), "w1", rp); err != nil || ok.calls[0] != "restore rp-1-1 curl,libfoo" {
		t.Fatalf("err %v calls %v", err, ok.calls)
	}
	failed := &fakeAgent{preview: &pb.PackagePreview{Simulated: true}, jobStates: []string{"failed"}, jobErr: "also changed foo"}
	if err := pk(failed).RollbackPackages(context.Background(), "w1", rp); err == nil || !strings.Contains(err.Error(), "also changed foo") {
		t.Fatalf("err %v", err)
	}
}

func TestFactsFromVersions(t *testing.T) {
	r := &pb.PackageVersionsResponse{RestoreSupported: true, Packages: []*pb.PackageVersionInfo{
		{Name: "curl", InstalledVersion: "1", CandidateVersion: "2", OldSource: "saved"},
		{Name: "linux-image", InstalledVersion: "1", CandidateVersion: "2", OldSource: "repo", KernelOrFirmware: true},
		{Name: "postgresql", InstalledVersion: "1", CandidateVersion: "2", OldSource: "cache", MigratesData: true},
		{Name: "idle", InstalledVersion: "1", CandidateVersion: "1", OldSource: "none"},
	}}
	f := FactsFromVersions(r)
	if !f.RestorePointOK || !f.KernelUpdate || len(f.DataMigrating) != 1 {
		t.Fatalf("%+v", f)
	}
	r.Packages = append(r.Packages, &pb.PackageVersionInfo{Name: "gone", InstalledVersion: "1", CandidateVersion: "2", OldSource: "none"})
	if f = FactsFromVersions(r); f.RestorePointOK || !strings.Contains(f.Reason, "gone") {
		t.Fatalf("%+v", f)
	}
	if f = FactsFromVersions(&pb.PackageVersionsResponse{UnsupportedReason: "apk"}); f.RestorePointOK || f.Reason != "apk" {
		t.Fatalf("%+v", f)
	}
}

type fakeKube struct {
	notReady []bool // per NodeNotReady call
	n        atomic.Int32
	servers  []k8s.ServerNode
	listErr  error
	etcdErr  error
}

func (k *fakeKube) CordonForRollout(context.Context, string, string) error   { return nil }
func (k *fakeKube) UncordonForRollout(context.Context, string, string) error { return nil }
func (k *fakeKube) EtcdHealthy(context.Context) error                        { return k.etcdErr }
func (k *fakeKube) DrainNode(context.Context, string) error                  { return nil }
func (k *fakeKube) NodeNotReady(context.Context, string) (bool, error) {
	i := int(k.n.Add(1)) - 1
	if i < len(k.notReady) {
		return k.notReady[i], nil
	}
	return false, nil
}
func (k *fakeKube) NodeKubeletVersion(context.Context, string) (string, error) { return "", nil }
func (k *fakeKube) ListServerNodes(context.Context) ([]k8s.ServerNode, error) {
	return k.servers, k.listErr
}

func TestWaitReadyNeedsStableReadsAndTimesOut(t *testing.T) {
	k := &fakeKube{notReady: []bool{false, true, false, false}} // a blip before the reboot is noticed
	w := &Kube{Ops: k, Poll: time.Millisecond}
	if err := w.WaitReady(context.Background(), "w1"); err != nil || k.n.Load() != 4 {
		t.Fatalf("err %v reads %d", err, k.n.Load())
	}
	never := &Kube{Ops: &fakeKube{notReady: allNotReady(100)}, Poll: time.Millisecond, ReadyTimeout: 20 * time.Millisecond}
	if err := never.WaitReady(context.Background(), "w1"); err == nil || !strings.Contains(err.Error(), "did not become Ready") {
		t.Fatalf("err %v", err)
	}
}

func allNotReady(n int) []bool {
	out := make([]bool, n)
	for i := range out {
		out[i] = true
	}
	return out
}

// fakeEtcd answers per server; a missing server cannot be asked.
type fakeEtcd struct {
	by   map[string]*pb.EtcdHealth
	errs map[string]error
}

func (f *fakeEtcd) EtcdHealth(_ context.Context, node string) (*pb.EtcdHealth, error) {
	if err := f.errs[node]; err != nil {
		return nil, err
	}
	h, ok := f.by[node]
	if !ok {
		return nil, errors.New("agent unreachable")
	}
	return h, nil
}

func members(ids ...string) []*pb.EtcdMember {
	var out []*pb.EtcdMember
	for _, id := range ids {
		out = append(out, &pb.EtcdMember{Id: id})
	}
	return out
}

func healthy(ids ...string) *pb.EtcdHealth {
	return &pb.EtcdHealth{Applicable: true, Healthy: true, Members: members(ids...)}
}

// healthyAs is a healthy member with the given id that knows the listed members.
func healthyAs(self string, ids ...string) *pb.EtcdHealth {
	h := healthy(ids...)
	h.MemberId = self
	return h
}

func threeMembers() *fakeEtcd {
	return &fakeEtcd{by: map[string]*pb.EtcdHealth{"s1": healthyAs("a", "a", "b", "c"), "s2": healthyAs("b", "a", "b", "c"), "s3": healthyAs("c", "a", "b", "c")}}
}

func threeReady() []k8s.ServerNode {
	return []k8s.ServerNode{{Name: "s1", Ready: true}, {Name: "s2", Ready: true}, {Name: "s3", Ready: true}}
}

// With three servers and one etcd member stopped, taking a second one down would
// lose quorum: every way of not knowing that member is healthy must refuse.
func TestOneEtcdMemberStoppedRefusesTheNextServer(t *testing.T) {
	bad := map[string]*pb.EtcdHealth{
		"stopped member": {Applicable: true, Healthy: false, Error: "connection refused"},
		"unreadable":     nil, // the agent does not answer
		"disagree":       healthyAs("b", "a", "b"),
		"member extra":   healthyAs("b", "a", "b", "c", "d"),
		"no own member":  healthy("a", "b", "c"),
		"own not listed": healthyAs("z", "a", "b", "c"),
		"same as s1":     healthyAs("a", "a", "b", "c"),
		"not applicable": {Applicable: false, Reason: "no embedded etcd"},
	}
	for name, h := range bad {
		e := threeMembers()
		if h == nil {
			delete(e.by, "s2")
		} else {
			e.by["s2"] = h
		}
		// s3 is the next server: s2's member is the one that is broken
		err := (&Kube{Ops: &fakeKube{servers: threeReady()}, Etcd: e}).ServersHealthy(context.Background(), "s3")
		if err == nil {
			t.Fatalf("%s: the next server would be taken down", name)
		}
	}
	// all healthy: the next server may go
	if err := (&Kube{Ops: &fakeKube{servers: threeReady()}, Etcd: threeMembers()}).ServersHealthy(context.Background(), "s3"); err != nil {
		t.Fatal(err)
	}
	// no way to ask at all: unknown is not healthy
	if err := (&Kube{Ops: &fakeKube{servers: threeReady()}}).ServersHealthy(context.Background(), "s3"); err == nil {
		t.Fatal("unknown etcd health counted as healthy")
	}
	// the member list must match the Kubernetes server nodes
	short := threeMembers()
	for _, n := range []string{"s1", "s2"} {
		short.by[n] = healthyAs(map[string]string{"s1": "a", "s2": "b"}[n], "a", "b")
	}
	if err := (&Kube{Ops: &fakeKube{servers: threeReady()}, Etcd: short}).ServersHealthy(context.Background(), "s3"); err == nil {
		t.Fatal("two members for three server nodes must not count as healthy")
	}
	// a leftover member of a removed server hides behind an equal count: s3 is the
	// node under change, but the list names "old" and no server owns it
	left := threeMembers()
	for n, self := range map[string]string{"s1": "a", "s2": "b"} {
		left.by[n] = healthyAs(self, "a", "old", "b")
	}
	if err := (&Kube{Ops: &fakeKube{servers: threeReady()}, Etcd: left}).ServersHealthy(context.Background(), "s3"); err != nil {
		t.Fatalf("the node under change owns the third member: %v", err)
	}
	for _, n := range []string{"s1", "s2"} {
		left.by[n] = healthyAs(map[string]string{"s1": "a", "s2": "b"}[n], "a", "b", "old")
	}
	// the same list is fine when s3's member is "old"; now ask for s1 too
	if err := (&Kube{Ops: &fakeKube{servers: threeReady()}, Etcd: left}).ServersHealthy(context.Background(), ""); err == nil {
		t.Fatal("s3 is asked, but its member is not in the list: a leftover member must refuse")
	}
	// an agent too old for the call says so
	old := threeMembers()
	old.errs = map[string]error{"s2": status.Error(codes.Unimplemented, "unknown method GetEtcdHealth")}
	err := (&Kube{Ops: &fakeKube{servers: threeReady()}, Etcd: old}).ServersHealthy(context.Background(), "s3")
	if err == nil || !strings.Contains(err.Error(), "too old") || strings.Contains(err.Error(), "Unimplemented") {
		t.Fatalf("old agent: %v", err)
	}
	// a single server without etcd members is judged by the API check alone
	one := &fakeEtcd{by: map[string]*pb.EtcdHealth{"s1": {Applicable: false}}}
	if err := (&Kube{Ops: &fakeKube{servers: threeReady()[:1]}, Etcd: one}).ServersHealthy(context.Background(), ""); err != nil {
		t.Fatalf("single server: %v", err)
	}
}

func TestServersHealthy(t *testing.T) {
	servers := []k8s.ServerNode{{Name: "s1", Ready: true}, {Name: "s2", Ready: false}, {Name: "s3", Ready: true}}
	k := &Kube{Ops: &fakeKube{servers: servers}, Etcd: threeMembers()}
	if err := k.ServersHealthy(context.Background(), ""); err == nil || !strings.Contains(err.Error(), "s2") {
		t.Fatalf("err %v", err)
	}
	if err := k.ServersHealthy(context.Background(), "s2"); err != nil {
		t.Fatalf("the node under change is excluded: %v", err)
	}
	if err := (&Kube{Ops: &fakeKube{servers: servers[:1], etcdErr: errors.New("etcd unknown")}}).ServersHealthy(context.Background(), ""); err == nil {
		t.Fatal("a Ready server with an unhealthy or unknown etcd must not count as healthy")
	}
	if err := (&Kube{Ops: &fakeKube{}}).ServersHealthy(context.Background(), ""); err == nil {
		t.Fatal("no servers must not count as healthy")
	}
	if err := (&Kube{Ops: &fakeKube{listErr: errors.New("api down")}}).ServersHealthy(context.Background(), ""); err == nil {
		t.Fatal("an unreadable cluster must not count as healthy")
	}
}

// compile-time: the real clients satisfy the interfaces.
var (
	_ KubeOps      = (*k8s.Client)(nil)
	_ PackageAgent = (*agentclient.Client)(nil)
)

// The adapter passes the rollout id, so a node cordoned by someone else is not ours.
type ownerKube struct {
	fakeKube
	cordoned, uncordoned []string
}

func (k *ownerKube) CordonForRollout(_ context.Context, n, o string) error {
	k.cordoned = append(k.cordoned, n+"/"+o)
	return nil
}
func (k *ownerKube) UncordonForRollout(_ context.Context, n, o string) error {
	k.uncordoned = append(k.uncordoned, n+"/"+o)
	return nil
}

func TestCordonAndUncordonCarryTheRolloutID(t *testing.T) {
	o := &ownerKube{}
	k := &Kube{Ops: o, Owner: "r7"}
	if err := k.Cordon(context.Background(), "w1"); err != nil {
		t.Fatal(err)
	}
	if err := k.Uncordon(context.Background(), "w1"); err != nil {
		t.Fatal(err)
	}
	if len(o.cordoned) != 1 || o.cordoned[0] != "w1/r7" || len(o.uncordoned) != 1 || o.uncordoned[0] != "w1/r7" {
		t.Fatalf("%v %v", o.cordoned, o.uncordoned)
	}
}

// stateKube models the Kubernetes node state with the semantics of
// k8s.Client.CordonForRollout / UncordonForRollout (tested in pkg/k8s).
type stateKube struct {
	fakeKube
	unsched map[string]bool
	mark    map[string]string
}

func (k *stateKube) CordonForRollout(_ context.Context, n, o string) error {
	if k.unsched[n] {
		return nil
	}
	k.unsched[n], k.mark[n] = true, o
	return nil
}
func (k *stateKube) UncordonForRollout(_ context.Context, n, o string) error {
	if k.mark[n] == o {
		k.unsched[n] = false
		delete(k.mark, n)
	}
	return nil
}

// nopNode and nopMaint satisfy the rest of the engine's interfaces.
type nopNode struct{ failPkgs bool }

func (nopNode) SaveRestorePoint(context.Context, string, string, updateplan.Step) (*rollout.RestorePoint, error) {
	return &rollout.RestorePoint{Ref: "rp"}, nil
}
func (n nopNode) UpgradePackages(context.Context, string) error {
	if n.failPkgs {
		return errors.New("boom")
	}
	return nil
}
func (nopNode) UpgradeK3s(context.Context, string) error                              { return nil }
func (nopNode) Reboot(context.Context, string) error                                  { return nil }
func (nopNode) WaitAgent(context.Context, string) error                               { return nil }
func (nopNode) RollbackPackages(context.Context, string, *rollout.RestorePoint) error { return nil }
func (nopNode) RollbackK3s(context.Context, string, *rollout.RestorePoint) error      { return nil }

type nopMaint struct{}

func (nopMaint) Start(string) error { return nil }
func (nopMaint) End(string) error   { return nil }

type memRollouts struct{ r *rollout.Rollout }

func (m *memRollouts) Save(r *rollout.Rollout) error {
	c := *r
	c.Nodes = append([]rollout.NodeState(nil), r.Nodes...)
	m.r = &c
	return nil
}
func (m *memRollouts) Load(string) (*rollout.Rollout, error) {
	c := *m.r
	c.Nodes = append([]rollout.NodeState(nil), m.r.Nodes...)
	return &c, nil
}

// A node someone cordoned on purpose stays cordoned after a run, a skip and a
// rollback; a node the rollout cordoned is schedulable again, with the mark gone.
func TestAlreadyCordonedNodeStaysCordoned(t *testing.T) {
	servers := []k8s.ServerNode{{Name: "s1", Ready: true}}
	build := func(failPkgs bool) (*rollout.Engine, *stateKube, *memRollouts) {
		sk := &stateKube{fakeKube: fakeKube{servers: servers}, unsched: map[string]bool{"held": true}, mark: map[string]string{}}
		store := &memRollouts{}
		plan := updateplan.Plan{Batches: []updateplan.Batch{
			{Steps: []updateplan.Step{{Node: "held", Packages: true}}},
			{Steps: []updateplan.Step{{Node: "free", Packages: true}}},
		}}
		r, err := rollout.New("r1", "lab", plan)
		if err != nil {
			t.Fatal(err)
		}
		_ = store.Save(r)
		e := &rollout.Engine{Cluster: &Kube{Ops: sk, Owner: "r1", Poll: time.Millisecond, Etcd: &fakeEtcd{by: map[string]*pb.EtcdHealth{"s1": {Applicable: false}}}}, Node: nopNode{failPkgs: failPkgs}, Maint: nopMaint{}, Store: store,
			Sleep: func(context.Context, time.Duration) {}}
		return e, sk, store
	}
	// a full run
	e, sk, _ := build(false)
	if err := e.Run(context.Background(), "r1"); err != nil {
		t.Fatal(err)
	}
	if !sk.unsched["held"] || sk.unsched["free"] || len(sk.mark) != 0 {
		t.Fatalf("after a run: %v %v", sk.unsched, sk.mark)
	}
	// a failure on the cordoned node, then a skip
	e, sk, _ = build(true)
	_ = e.Run(context.Background(), "r1")
	if err := e.Skip(context.Background(), "r1"); err != nil {
		t.Fatal(err)
	}
	if !sk.unsched["held"] {
		t.Fatalf("a skip uncordoned a node someone else cordoned: %v", sk.unsched)
	}
	// a failure, then a rollback of the cordoned node
	e, sk, _ = build(true)
	_ = e.Run(context.Background(), "r1")
	if err := e.Rollback(context.Background(), "r1", "held", false); err != nil {
		t.Fatal(err)
	}
	if !sk.unsched["held"] {
		t.Fatalf("a rollback uncordoned a node someone else cordoned: %v", sk.unsched)
	}
}

type fakeK3s struct {
	pinErr  error
	saved   map[string]*pb.K3SRestorePoint // by restore id: what the agent keeps
	running string
	calls   []string
	err     error
}

func (f *fakeK3s) SaveK3sRestorePoint(_ context.Context, _ *models.Node, id string) (*pb.K3SRestorePoint, error) {
	f.calls = append(f.calls, "save "+id)
	if f.err != nil {
		return nil, f.err
	}
	if rp, ok := f.saved[id]; ok { // the agent keeps a point that exists
		return rp, nil
	}
	if f.saved == nil {
		f.saved = map[string]*pb.K3SRestorePoint{}
	}
	f.saved[id] = &pb.K3SRestorePoint{Version: f.running, Snapshot: "pc-" + id}
	return f.saved[id], nil
}

func (f *fakeK3s) UpgradeK3s(_ context.Context, _ *models.Node, v string) error {
	f.calls = append(f.calls, "upgrade "+v)
	f.running = v
	return f.err
}

func (f *fakeK3s) PinK3sRestorePoint(_ context.Context, _ *models.Node, id, holder string) error {
	f.calls = append(f.calls, "pin "+id+" "+holder)
	return f.pinErr
}

func (f *fakeK3s) UnpinK3sRestorePoint(_ context.Context, _ *models.Node, id string) error {
	f.calls = append(f.calls, "unpin "+id)
	return f.err
}

func (f *fakeK3s) RollbackK3s(_ context.Context, _ *models.Node, id string) error {
	f.calls = append(f.calls, "rollback "+id)
	return f.err
}

func pkK3s(a *fakeAgent, k *fakeK3s) *Packages {
	p := pk(a)
	p.K3s, p.TargetK3s = k, "v1.34.2+k3s1"
	return p
}

func TestK3sRestorePointIsNamedByTheRolloutAndNeverStale(t *testing.T) {
	ctx := context.Background()
	k := &fakeK3s{running: "v1.34.1+k3s1"}
	p := pkK3s(&fakeAgent{rp: goodRP()}, k)
	rp, err := p.SaveRestorePoint(ctx, "s1", "rollout-1", updateplan.Step{K3s: true})
	if err != nil || !rp.K3sBinary || rp.K3sRef != "rollout-1" || rp.K3sVersion != "v1.34.1+k3s1" || rp.Snapshot != "pc-rollout-1" {
		t.Fatalf("rp %+v err %v", rp, err)
	}
	if err := p.UpgradeK3s(ctx, "s1"); err != nil {
		t.Fatal(err)
	}
	if err := p.RollbackK3s(ctx, "s1", rp); err != nil || k.calls[len(k.calls)-1] != "rollback rollout-1" {
		t.Fatalf("calls %v err %v", k.calls, err)
	}
	// the same id again after the upgrade: the agent hands back the first point, the
	// running version is the target, and nothing here is mistaken for a fresh point
	k.saved["rollout-1"] = &pb.K3SRestorePoint{Version: "v1.34.2+k3s1"}
	if _, err := p.SaveRestorePoint(ctx, "s1", "rollout-1", updateplan.Step{K3s: true}); err == nil || !strings.Contains(err.Error(), "already holds the target") {
		t.Fatalf("err %v", err)
	}
	// a rollout id that cannot name a directory
	for _, id := range []string{"", "../x", "a/b"} {
		if _, err := p.SaveRestorePoint(ctx, "s1", id, updateplan.Step{K3s: true}); err == nil {
			t.Fatalf("id %q accepted", id)
		}
	}
	// a failed K3s save stops the update before anything is changed
	k.err = errors.New("disk full")
	if _, err := p.SaveRestorePoint(ctx, "s1", "rollout-2", updateplan.Step{K3s: true}); err == nil {
		t.Fatal("a failed K3s save counted as saved")
	}
}

func TestK3sStepsNeedAnAgentAndAPoint(t *testing.T) {
	ctx := context.Background()
	p := pk(&fakeAgent{rp: goodRP()}) // no K3s side
	if _, err := p.SaveRestorePoint(ctx, "s1", "r1", updateplan.Step{K3s: true}); err == nil {
		t.Fatal("K3s step saved with no K3s agent")
	}
	if err := p.UpgradeK3s(ctx, "s1"); err == nil {
		t.Fatal("upgrade with no K3s agent")
	}
	p2 := pkK3s(&fakeAgent{rp: goodRP()}, &fakeK3s{running: "v1.34.1+k3s1"})
	if err := p2.RollbackK3s(ctx, "s1", &rollout.RestorePoint{}); err == nil {
		t.Fatal("rolled back K3s without a saved point")
	}
	// a package-only step saves no K3s point
	rp, err := p2.SaveRestorePoint(ctx, "s1", "r1", updateplan.Step{Packages: true})
	if err != nil || rp.K3sBinary {
		t.Fatalf("%+v %v", rp, err)
	}
}

var _ K3sAgent = (*agentclient.Client)(nil)

// The restore points are pinned before anything is changed, under the rollout's name,
// and a pin that fails stops the update.
func TestRestorePointsArePinnedByTheRollout(t *testing.T) {
	ctx := context.Background()
	a := &fakeAgent{rp: goodRP()}
	k := &fakeK3s{running: "v1.34.1+k3s1"}
	p := pkK3s(a, k)
	rp, err := p.SaveRestorePoint(ctx, "s1", "r9", updateplan.Step{Packages: true, K3s: true})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(a.calls, ";"), "pin rp-1-1 rollout:r9") || !strings.Contains(strings.Join(k.calls, ";"), "pin r9 rollout:r9") {
		t.Fatalf("agent %v k3s %v", a.calls, k.calls)
	}
	// ended: the K3s point is released, the package point stays for the node page
	if err := p.ReleaseRestorePoints(ctx, "s1", rp); err != nil || k.calls[len(k.calls)-1] != "unpin r9" {
		t.Fatalf("calls %v err %v", k.calls, err)
	}
	for _, c := range a.calls {
		if strings.Contains(c, "unpin") {
			t.Fatalf("package point released by the rollout: %v", a.calls)
		}
	}
	if err := p.ReleaseRestorePoints(ctx, "s1", &rollout.RestorePoint{}); err != nil {
		t.Fatalf("nothing to release: %v", err)
	}
	// a pin that fails: the update does not go on
	a2 := &fakeAgent{rp: goodRP(), pinErr: errors.New("no space")}
	if _, err := pkK3s(a2, &fakeK3s{running: "v1.34.1+k3s1"}).SaveRestorePoint(ctx, "s1", "r9", updateplan.Step{Packages: true}); err == nil {
		t.Fatal("unpinned package point accepted")
	}
	if _, err := pkK3s(&fakeAgent{rp: goodRP()}, &fakeK3s{running: "v1.34.1+k3s1", pinErr: errors.New("x")}).SaveRestorePoint(ctx, "s1", "r9", updateplan.Step{K3s: true}); err == nil {
		t.Fatal("unpinned K3s point accepted")
	}
}

// A node that has not noticed its own restart still reports the old version and Ready:
// an upgrade or rollback only counts once the node reports the wanted one.
func TestK3sStepsWaitForTheNodeToReportTheVersion(t *testing.T) {
	ctx := context.Background()
	k := &fakeK3s{running: "v1.34.1+k3s1"}
	p := pkK3s(&fakeAgent{rp: goodRP()}, k)
	p.Poll = time.Millisecond
	var reads int
	reports := []string{"v1.34.1+k3s1", "v1.34.1+k3s1", "", "v1.34.2+k3s1"} // old, old, API unreachable, new
	p.NodeVersion = func(context.Context, string) (string, error) {
		v := reports[min(reads, len(reports)-1)]
		reads++
		if v == "" {
			return "", errors.New("api unreachable")
		}
		return v, nil
	}
	if err := p.UpgradeK3s(ctx, "s1"); err != nil || reads != 4 {
		t.Fatalf("err %v after %d reads", err, reads)
	}
	// rollback waits for the saved version
	reads, reports = 0, []string{"v1.34.2+k3s1", "v1.34.1+k3s1"}
	rp := &rollout.RestorePoint{K3sBinary: true, K3sRef: "r1", K3sVersion: "v1.34.1+k3s1"}
	if err := p.RollbackK3s(ctx, "s1", rp); err != nil || reads != 2 {
		t.Fatalf("err %v after %d reads", err, reads)
	}
	// a node that never reports it: the step fails, naming what it saw
	p.VersionTimeout = 20 * time.Millisecond
	p.NodeVersion = func(context.Context, string) (string, error) { return "v1.34.1+k3s1", nil }
	if err := p.UpgradeK3s(ctx, "s1"); err == nil || !strings.Contains(err.Error(), "v1.34.1+k3s1") {
		t.Fatalf("err %v", err)
	}
	// without a way to read it, nothing is waited for (as before)
	p.NodeVersion = nil
	if err := p.UpgradeK3s(ctx, "s1"); err != nil {
		t.Fatal(err)
	}
}

func TestPackagesValidateRequiresNodeVersionForK3s(t *testing.T) {
	agent := &fakeAgent{}
	resolve := func(name string) (*models.Node, error) { return &models.Node{Name: name}, nil }
	if err := (&Packages{Agent: agent, Resolve: resolve}).Validate(); err != nil {
		t.Fatalf("packages only: %v", err)
	}
	err := (&Packages{Agent: agent, Resolve: resolve, K3s: &fakeK3s{}}).Validate()
	if err == nil || !strings.Contains(err.Error(), "NodeVersion") {
		t.Fatalf("K3s without NodeVersion must be refused, got %v", err)
	}
	ok := &Packages{Agent: agent, Resolve: resolve, K3s: &fakeK3s{}, NodeVersion: func(context.Context, string) (string, error) { return "v1", nil }}
	if err := ok.Validate(); err != nil {
		t.Fatalf("complete: %v", err)
	}
	if err := (&Packages{}).Validate(); err == nil {
		t.Fatal("no agent must be refused")
	}
}

type fakePower struct {
	plans   []*pb.PowerPlan // answered per PlanPower call; the last one repeats
	planErr []error
	calls   []string
	applied *pb.PowerRequest
	st      *pb.PowerStatus
	netboot bool
	invErr  error
}

func (f *fakePower) SystemInventory(context.Context, *models.Node) (*pb.GetSystemInventoryResponse, error) {
	if f.invErr != nil {
		return nil, f.invErr
	}
	return &pb.GetSystemInventoryResponse{Netboot: f.netboot}, nil
}

func (f *fakePower) PlanPower(context.Context, *models.Node, *pb.PowerRequest) (*pb.PowerPlan, error) {
	f.calls = append(f.calls, "plan")
	i := len(f.calls) - 1
	var err error
	if i < len(f.planErr) {
		err = f.planErr[i]
	}
	if err != nil {
		return nil, err
	}
	if i >= len(f.plans) {
		i = len(f.plans) - 1
	}
	return f.plans[i], nil
}

func (f *fakePower) ApplyPower(_ context.Context, _ *models.Node, req *pb.PowerRequest) (*pb.PowerStatus, error) {
	f.calls = append(f.calls, "apply")
	f.applied = req
	return f.st, nil
}

func powerFor(f *fakePower) *Power {
	return &Power{Agent: f, Resolve: func(n string) (*models.Node, error) { return &models.Node{Name: n}, nil },
		Poll: time.Millisecond, BackTimeout: 200 * time.Millisecond}
}

func TestPowerRebootAndWaitForANewBoot(t *testing.T) {
	f := &fakePower{
		plans:   []*pb.PowerPlan{{BootId: "b1", Digest: "d1", Warnings: []string{"runs pods"}}, {BootId: "b1"}, {BootId: "b2"}},
		planErr: []error{nil, nil, errors.New("connection refused")},
		st:      &pb.PowerStatus{BootId: "b1"},
	}
	p := powerFor(f)
	if err := p.WaitAgent(context.Background(), "n1"); err == nil {
		t.Fatal("waiting without having asked for a restart must fail")
	}
	f.calls = nil
	if err := p.Reboot(context.Background(), "n1"); err != nil {
		t.Fatal(err)
	}
	if f.applied == nil || !f.applied.Acknowledge || f.applied.Action != "reboot" || f.applied.PlanDigest != "d1" {
		t.Fatalf("apply request: %+v", f.applied)
	}
	// the node still shows boot b1, then does not answer, then answers from boot b2
	if err := p.WaitAgent(context.Background(), "n1"); err != nil {
		t.Fatal(err)
	}
	if err := p.WaitAgent(context.Background(), "n1"); err == nil {
		t.Fatal("the wait is spent once the node is back")
	}
}

func TestPowerRebootRefusalsAndTimeout(t *testing.T) {
	refused := powerFor(&fakePower{plans: []*pb.PowerPlan{{BootId: "b1", Refused: "an installer is running"}}})
	if err := refused.Reboot(context.Background(), "n1"); err == nil || !strings.Contains(err.Error(), "an installer is running") {
		t.Fatalf("a refusal must stop the reboot, got %v", err)
	}
	noBoot := powerFor(&fakePower{plans: []*pb.PowerPlan{{}}})
	if err := noBoot.Reboot(context.Background(), "n1"); err == nil {
		t.Fatal("a node that does not report its boot cannot be waited for, so it is not restarted")
	}
	f := &fakePower{plans: []*pb.PowerPlan{{BootId: "b1"}}, st: &pb.PowerStatus{BootId: "b1"}}
	stuck := powerFor(f)
	if err := stuck.Reboot(context.Background(), "n1"); err != nil {
		t.Fatal(err)
	}
	err := stuck.WaitAgent(context.Background(), "n1")
	if err == nil || !strings.Contains(err.Error(), "did not come back") || !strings.Contains(err.Error(), "still the same boot") {
		t.Fatalf("a node that never restarts must time out and say what it saw, got %v", err)
	}
}

func TestPowerRefusesANetworkBootNodeUntilAPersonConfirmedIt(t *testing.T) {
	ctx := context.Background()
	f := &fakePower{plans: []*pb.PowerPlan{{BootId: "b1", Digest: "d1"}}, st: &pb.PowerStatus{BootId: "b1"}, netboot: true}
	p := powerFor(f)
	err := p.Reboot(ctx, "pi-01")
	if err == nil || !strings.Contains(err.Error(), "pi-01") || !strings.Contains(err.Error(), "network") || !strings.Contains(err.Error(), "someone at the machine") {
		t.Fatalf("an unconfirmed network boot node must be refused by name, got %v", err)
	}
	if f.applied != nil || len(f.calls) != 0 {
		t.Fatalf("nothing may reach the node: calls %v applied %v", f.calls, f.applied)
	}
	// confirming another node does not cover this one
	p.AllowNetboot = func(n string) bool { return n == "pi-02" }
	if err := p.Reboot(ctx, "pi-01"); err == nil || f.applied != nil {
		t.Fatalf("the confirmation is per node, got %v", err)
	}
	p.AllowNetboot = func(n string) bool { return n == "pi-01" }
	if err := p.Reboot(ctx, "pi-01"); err != nil || f.applied == nil {
		t.Fatalf("a confirmed node restarts, got %v", err)
	}
	// a node that boots from its own disk needs no confirmation
	f2 := &fakePower{plans: []*pb.PowerPlan{{BootId: "b1"}}, st: &pb.PowerStatus{BootId: "b1"}}
	if err := powerFor(f2).Reboot(ctx, "w1"); err != nil || f2.applied == nil {
		t.Fatalf("a local-boot node restarts, got %v", err)
	}
}

func TestPowerFailsClosedWhenTheBootTypeCannotBeRead(t *testing.T) {
	f := &fakePower{plans: []*pb.PowerPlan{{BootId: "b1"}}, st: &pb.PowerStatus{BootId: "b1"}, invErr: errors.New("unknown method")}
	p := powerFor(f)
	p.AllowNetboot = func(string) bool { return true }
	if err := p.Reboot(context.Background(), "n1"); err == nil || !strings.Contains(err.Error(), "boot type") {
		t.Fatalf("an unreadable boot type must refuse, got %v", err)
	}
	if f.applied != nil || len(f.calls) != 0 {
		t.Fatalf("nothing may reach the node, calls %v", f.calls)
	}
}

func TestPowerCurrentBootAndExpectNewBootSurviveAControllerRestart(t *testing.T) {
	ctx := context.Background()
	f := &fakePower{plans: []*pb.PowerPlan{{BootId: "b2"}}}
	p := powerFor(f)
	got, err := p.CurrentBoot(ctx, "n1")
	if err != nil || got != "b2" {
		t.Fatalf("boot %q err %v", got, err)
	}
	// a fresh adapter (the controller restarted) knows nothing of the restart it waits for
	if err := p.WaitAgent(ctx, "n1"); err == nil {
		t.Fatal("nothing is known about a restart yet")
	}
	p.ExpectNewBoot("n1", "b1") // the saved boot from before the restart
	if err := p.WaitAgent(ctx, "n1"); err != nil {
		t.Fatalf("the node is on b2, not b1, so it has restarted: %v", err)
	}
	if _, err := powerFor(&fakePower{plans: []*pb.PowerPlan{{}}}).CurrentBoot(ctx, "n1"); err == nil {
		t.Fatal("a node that does not report its boot cannot be told apart from one that did not restart")
	}
}
