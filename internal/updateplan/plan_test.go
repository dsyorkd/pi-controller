package updateplan

import (
	"strings"
	"testing"
)

func n(name string, role Role) Node {
	return Node{Name: name, Cluster: "lab", Role: role, Ready: true, EtcdHealthy: true, PkgManager: "apt",
		SecurityUpdates: 2, RestorePointOK: true, K3sVersion: "v1.34.1+k3s1", Arch: "arm64"}
}

func order(p Plan) []string {
	var out []string
	for _, b := range p.Batches {
		var names []string
		for _, s := range b.Steps {
			names = append(names, s.Node)
		}
		out = append(out, strings.Join(names, "+"))
	}
	return out
}

func refusalFor(p Plan, node string) string {
	for _, r := range p.Refusals {
		if r.Node == node {
			return r.Reason
		}
	}
	return ""
}

func TestWorkersBeforeServersServersOneAtATime(t *testing.T) {
	nodes := []Node{n("s1", RoleServer), n("s2", RoleServer), n("s3", RoleServer), n("w2", RoleWorker), n("w1", RoleWorker)}
	got := order(Build(nodes, DefaultOptions()))
	want := []string{"w1", "w2", "s1", "s2", "s3"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("got %v want %v", got, want)
	}
}

func TestMaxUnavailableBatchesWorkersOnly(t *testing.T) {
	o := DefaultOptions()
	o.MaxUnavailable = 2
	nodes := []Node{n("w1", RoleWorker), n("w2", RoleWorker), n("w3", RoleWorker), n("s1", RoleServer), n("s2", RoleServer), n("s3", RoleServer)}
	got := strings.Join(order(Build(nodes, o)), ",")
	if got != "w1+w2,w3,s1,s2,s3" {
		t.Fatalf("got %s", got)
	}
}

func TestAPIHostGoesLastAndAsks(t *testing.T) {
	a := n("s1", RoleServer)
	a.ServesAPI = true
	p := Build([]Node{a, n("s2", RoleServer), n("s3", RoleServer)}, DefaultOptions())
	if got := strings.Join(order(p), ","); got != "s2,s3,s1" {
		t.Fatalf("got %s", got)
	}
	last := p.Batches[2].Steps[0]
	if len(last.NeedsAsk) == 0 {
		t.Fatal("API host must need a confirmation")
	}
	o := DefaultOptions()
	o.ConfirmedAPIHost = true
	if len(Build([]Node{a, n("s2", RoleServer)}, o).Batches[1].Steps[0].NeedsAsk) != 0 {
		t.Fatal("confirmed API host should not ask")
	}
}

func TestUnhealthyEtcdBlocksWholeCluster(t *testing.T) {
	bad := n("s2", RoleServer)
	bad.EtcdHealthy = false
	p := Build([]Node{n("s1", RoleServer), bad, n("w1", RoleWorker)}, DefaultOptions())
	if len(p.Batches) != 0 {
		t.Fatalf("nothing should be planned, got %v", order(p))
	}
	if !strings.Contains(refusalFor(p, "s2"), "quorum") {
		t.Fatalf("refusal: %q", refusalFor(p, "s2"))
	}
}

func TestNotReadyBlocksCluster(t *testing.T) {
	w := n("w1", RoleWorker)
	w.Ready = false
	p := Build([]Node{n("s1", RoleServer), w}, DefaultOptions())
	if len(p.Batches) != 0 || refusalFor(p, "w1") == "" {
		t.Fatalf("plan %v refusals %v", order(p), p.Refusals)
	}
}

func TestSingleServerNeedsConfirm(t *testing.T) {
	p := Build([]Node{n("s1", RoleServer)}, DefaultOptions())
	if len(p.Batches) != 0 || !strings.Contains(refusalFor(p, "s1"), "API will be down") {
		t.Fatalf("plan %v refusals %v", order(p), p.Refusals)
	}
	o := DefaultOptions()
	o.AllowSingleServer = true
	if got := order(Build([]Node{n("s1", RoleServer)}, o)); len(got) != 1 {
		t.Fatalf("got %v", got)
	}
}

func TestScopeSecurityVersusAll(t *testing.T) {
	w := n("w1", RoleWorker)
	w.SecurityUpdates, w.OtherUpdates = 0, 5
	if len(Build([]Node{w, n("s1", RoleServer), n("s2", RoleServer)}, DefaultOptions()).Batches) != 2 {
		t.Fatal("security scope must skip a node with only other updates")
	}
	o := DefaultOptions()
	o.Scope = ScopeAll
	if got := strings.Join(order(Build([]Node{w, n("s1", RoleServer), n("s2", RoleServer)}, o)), ","); got != "w1,s1,s2" {
		t.Fatalf("got %s", got)
	}
}

func TestRebootAsksWhenAutoRebootOff(t *testing.T) {
	w := n("w1", RoleWorker)
	w.RebootRequired = true
	o := DefaultOptions()
	o.AutoReboot = false
	st := Build([]Node{w, n("s1", RoleServer), n("s2", RoleServer)}, o).Batches[0].Steps[0]
	if !st.Reboot || len(st.NeedsAsk) != 1 || st.NeedsAsk[0] != "reboot" {
		t.Fatalf("step %+v", st)
	}
}

func TestNetbootKernelAndMigratingPackagesAsk(t *testing.T) {
	w := n("w1", RoleWorker)
	w.Netboot, w.KernelUpdate, w.DataMigrating = true, true, []string{"postgresql-16"}
	p := Build([]Node{w, n("s1", RoleServer), n("s2", RoleServer)}, DefaultOptions())
	st := p.Batches[0].Steps[0]
	if len(st.NeedsAsk) != 2 {
		t.Fatalf("asks %v", st.NeedsAsk)
	}
	o := DefaultOptions()
	o.ConfirmedNetboot = map[string]bool{"w1": true}
	o.ConfirmedMigrations = map[string]bool{"w1": true}
	st = Build([]Node{w, n("s1", RoleServer), n("s2", RoleServer)}, o).Batches[0].Steps[0]
	if len(st.NeedsAsk) != 0 || len(st.NoRollback) != 1 {
		t.Fatalf("step %+v", st)
	}
}

func TestMinorK3sNeedsYesAndIsMarkedNotUndoable(t *testing.T) {
	o := DefaultOptions()
	o.TargetK3s = "v1.35.0+k3s1"
	w := n("w1", RoleWorker)
	w.SecurityUpdates = 0
	p := Build([]Node{w, n("s1", RoleServer), n("s2", RoleServer)}, o)
	if !strings.Contains(refusalFor(p, "w1"), "minor") {
		t.Fatalf("refusals %v", p.Refusals)
	}
	o.AllowMinorK3s = true
	p = Build([]Node{w, n("s1", RoleServer), n("s2", RoleServer)}, o)
	st := p.Batches[0].Steps[0]
	if !st.K3s || len(st.NoRollback) == 0 {
		t.Fatalf("step %+v", st)
	}
}

func TestK3sPatchAndDowngrade(t *testing.T) {
	o := DefaultOptions()
	o.TargetK3s = "v1.34.3+k3s1"
	w := n("w1", RoleWorker)
	w.SecurityUpdates = 0
	if st := Build([]Node{w, n("s1", RoleServer), n("s2", RoleServer)}, o).Batches[0].Steps[0]; !st.K3s || len(st.NoRollback) != 0 {
		t.Fatalf("patch step %+v", st)
	}
	o.TargetK3s = "v1.33.9+k3s1"
	if p := Build([]Node{w}, o); !strings.Contains(refusalFor(p, "w1"), "downgrade") {
		t.Fatalf("refusals %v", p.Refusals)
	}
	o.TargetK3s = "bogus"
	if p := Build([]Node{w}, o); !strings.Contains(refusalFor(p, "w1"), "cannot read") {
		t.Fatalf("refusals %v", p.Refusals)
	}
}

func TestNoRestorePointRefusedUntilAccepted(t *testing.T) {
	w := n("w1", RoleWorker)
	w.RestorePointOK = false
	nodes := []Node{w, n("s1", RoleServer), n("s2", RoleServer)}
	if refusalFor(Build(nodes, DefaultOptions()), "w1") == "" {
		t.Fatal("expected refusal")
	}
	o := DefaultOptions()
	o.AcceptNoRollback = map[string]bool{"w1": true}
	st := Build(nodes, o).Batches[0].Steps[0]
	if len(st.NoRollback) != 1 {
		t.Fatalf("step %+v", st)
	}
}

func TestLooseNodesAndMixedArch(t *testing.T) {
	a := Node{Name: "x86", Arch: "amd64", Ready: true, SecurityUpdates: 1, RestorePointOK: true, PkgManager: "dnf"}
	b := Node{Name: "pi", Arch: "arm64", Ready: true, SecurityUpdates: 1, RestorePointOK: true, PkgManager: "apt"}
	if got := strings.Join(order(Build([]Node{a, b}, DefaultOptions())), ","); got != "pi,x86" {
		t.Fatalf("got %s", got)
	}
}

func TestInputsNotChanged(t *testing.T) {
	nodes := []Node{n("b", RoleWorker), n("a", RoleWorker)}
	Build(nodes, DefaultOptions())
	if nodes[0].Name != "b" {
		t.Fatal("input order changed")
	}
}
