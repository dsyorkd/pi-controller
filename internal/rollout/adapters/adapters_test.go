package adapters

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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
	if err := p.UpgradePackages(context.Background(), "w1"); err != nil || !strings.HasPrefix(p.Agent.(*fakeAgent).calls[0], "job install curl") {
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
}

func (k *fakeKube) CordonNode(context.Context, string) error   { return nil }
func (k *fakeKube) UncordonNode(context.Context, string) error { return nil }
func (k *fakeKube) DrainNode(context.Context, string) error    { return nil }
func (k *fakeKube) NodeNotReady(context.Context, string) (bool, error) {
	i := int(k.n.Add(1)) - 1
	if i < len(k.notReady) {
		return k.notReady[i], nil
	}
	return false, nil
}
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

func TestServersHealthy(t *testing.T) {
	servers := []k8s.ServerNode{{Name: "s1", Ready: true}, {Name: "s2", Ready: false}, {Name: "s3", Ready: true}}
	k := &Kube{Ops: &fakeKube{servers: servers}}
	if err := k.ServersHealthy(context.Background(), ""); err == nil || !strings.Contains(err.Error(), "s2") {
		t.Fatalf("err %v", err)
	}
	if err := k.ServersHealthy(context.Background(), "s2"); err != nil {
		t.Fatalf("the node under change is excluded: %v", err)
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
