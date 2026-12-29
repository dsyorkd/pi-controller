package updateplan

import (
	"fmt"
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
	if len(Build([]Node{a, n("s2", RoleServer), n("s3", RoleServer)}, o).Batches[2].Steps[0].NeedsAsk) != 0 {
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
	o.AllowLowQuorum = true
	if got := order(Build([]Node{n("s1", RoleServer)}, o)); len(got) != 1 {
		t.Fatalf("got %v", got)
	}
}

func TestScopeSecurityVersusAll(t *testing.T) {
	w := n("w1", RoleWorker)
	w.SecurityUpdates, w.OtherUpdates = 0, 5
	if len(Build([]Node{w, n("s1", RoleServer), n("s2", RoleServer), n("s3", RoleServer)}, DefaultOptions()).Batches) != 3 {
		t.Fatal("security scope must skip a node with only other updates")
	}
	o := DefaultOptions()
	o.Scope = ScopeAll
	if got := strings.Join(order(Build([]Node{w, n("s1", RoleServer), n("s2", RoleServer), n("s3", RoleServer)}, o)), ","); got != "w1,s1,s2,s3" {
		t.Fatalf("got %s", got)
	}
}

func TestRebootAsksWhenAutoRebootOff(t *testing.T) {
	w := n("w1", RoleWorker)
	w.RebootRequired = true
	o := DefaultOptions()
	o.AutoReboot = false
	st := Build([]Node{w, n("s1", RoleServer), n("s2", RoleServer), n("s3", RoleServer)}, o).Batches[0].Steps[0]
	if !st.Reboot || len(st.NeedsAsk) != 1 || st.NeedsAsk[0] != "reboot" {
		t.Fatalf("step %+v", st)
	}
}

func TestNetbootKernelAndMigratingPackagesAsk(t *testing.T) {
	w := n("w1", RoleWorker)
	w.Netboot, w.KernelUpdate, w.DataMigrating = true, true, []string{"postgresql-16"}
	w.SecurityKernel, w.SecurityDataMigrating = true, []string{"postgresql-16"}
	w.SecurityPackages, w.SecurityKernelPackages = []string{"linux-image-6", "postgresql-16"}, []string{"linux-image-6"}
	p := Build([]Node{w, n("s1", RoleServer), n("s2", RoleServer), n("s3", RoleServer)}, DefaultOptions())
	st := p.Batches[0].Steps[0]
	if len(st.NeedsAsk) != 1 || !st.SkipKernel {
		t.Fatalf("netboot must skip the kernel and migrations must ask: %+v", st)
	}
	o := DefaultOptions()
	o.ConfirmedNetboot = map[string]bool{"w1": true}
	o.ConfirmedMigrations = map[string]bool{"w1": true}
	st = Build([]Node{w, n("s1", RoleServer), n("s2", RoleServer), n("s3", RoleServer)}, o).Batches[0].Steps[0]
	if len(st.NeedsAsk) != 0 || len(st.NoRollback) != 1 || st.SkipKernel {
		t.Fatalf("step %+v", st)
	}
}

func TestMinorK3sNeedsYesAndIsMarkedNotUndoable(t *testing.T) {
	o := DefaultOptions()
	o.TargetK3s = "v1.35.0+k3s1"
	w := n("w1", RoleWorker)
	w.SecurityUpdates = 0
	p := Build([]Node{w, n("s1", RoleServer), n("s2", RoleServer), n("s3", RoleServer)}, o)
	if !strings.Contains(refusalFor(p, "s1"), "minor") {
		t.Fatalf("refusals %v", p.Refusals)
	}
	o.AllowMinorK3s = true
	p = Build([]Node{w, n("s1", RoleServer), n("s2", RoleServer), n("s3", RoleServer)}, o)
	st := p.Batches[0].Steps[0]
	if !st.K3s || len(st.NoRollback) == 0 {
		t.Fatalf("step %+v", st)
	}
}

func TestK3sSkippingAMinorIsRefusedEvenWithYes(t *testing.T) {
	o := DefaultOptions()
	o.AllowMinorK3s = true
	o.TargetK3s = "v1.36.0+k3s1" // the nodes run 1.34: 1.35 is skipped
	w := n("w1", RoleWorker)
	w.SecurityUpdates = 0
	nodes := []Node{w, n("s1", RoleServer), n("s2", RoleServer), n("s3", RoleServer)}
	p := Build(nodes, o)
	if !strings.Contains(refusalFor(p, "s1"), "one minor version at a time") {
		t.Fatalf("refusals %v", p.Refusals)
	}
	for _, b := range p.Batches {
		for _, st := range b.Steps {
			if st.K3s {
				t.Fatalf("K3s planned that skips a minor: %+v", st)
			}
		}
	}
	o.TargetK3s = "v2.0.0+k3s1"
	if p := Build(nodes, o); !strings.Contains(refusalFor(p, "s1"), "one minor version at a time") {
		t.Fatalf("major bump: %v", p.Refusals)
	}
	o.TargetK3s = "v1.35.0+k3s1" // the next minor is fine
	if p := Build(nodes, o); refusalFor(p, "s1") != "" {
		t.Fatalf("next minor refused: %v", p.Refusals)
	}
}

func TestK3sPatchAndDowngrade(t *testing.T) {
	o := DefaultOptions()
	o.TargetK3s = "v1.34.3+k3s1"
	w := n("w1", RoleWorker)
	w.SecurityUpdates = 0
	if st := Build([]Node{w, n("s1", RoleServer), n("s2", RoleServer), n("s3", RoleServer)}, o).Batches[0].Steps[0]; !st.K3s || len(st.NoRollback) != 0 {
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
	nodes := []Node{w, n("s1", RoleServer), n("s2", RoleServer), n("s3", RoleServer)}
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

func TestTwoServersLoseQuorum(t *testing.T) {
	nodes := []Node{n("s1", RoleServer), n("s2", RoleServer)}
	p := Build(nodes, DefaultOptions())
	if len(p.Batches) != 0 || !strings.Contains(refusalFor(p, "s1"), "quorum") || !strings.Contains(refusalFor(p, "s2"), "quorum") {
		t.Fatalf("plan %v refusals %v", order(p), p.Refusals)
	}
	o := DefaultOptions()
	o.AllowLowQuorum = true
	if got := strings.Join(order(Build(nodes, o)), ","); got != "s1,s2" {
		t.Fatalf("got %s", got)
	}
	// three servers are fine
	if got := order(Build(append(nodes, n("s3", RoleServer)), DefaultOptions())); len(got) != 3 {
		t.Fatalf("got %v", got)
	}
}

func TestK3sUpdatesGoServersFirst(t *testing.T) {
	o := DefaultOptions()
	o.TargetK3s = "v1.34.3+k3s1"
	nodes := []Node{n("w1", RoleWorker), n("s1", RoleServer), n("s2", RoleServer), n("s3", RoleServer)}
	if got := strings.Join(order(Build(nodes, o)), ","); got != "s1,s2,s3,w1" {
		t.Fatalf("patch bump: got %s", got)
	}
	// a package-only worker next to nodes with a K3s step: the cluster still goes servers first
	w2 := n("w2", RoleWorker)
	w2.K3sVersion = o.TargetK3s
	if got := strings.Join(order(Build(append(nodes, w2), o)), ","); got != "s1,s2,s3,w1,w2" {
		t.Fatalf("mixed: got %s", got)
	}
	// without any K3s step it stays workers first
	if got := strings.Join(order(Build(nodes, DefaultOptions())), ","); got != "w1,s1,s2,s3" {
		t.Fatalf("packages only: got %s", got)
	}
}

func TestAPIHostIsLastOfTheWholePlan(t *testing.T) {
	api := n("w1", RoleWorker)
	api.ServesAPI = true
	nodes := []Node{api, n("s1", RoleServer), n("s2", RoleServer), n("s3", RoleServer)}
	if got := strings.Join(order(Build(nodes, DefaultOptions())), ","); got != "s1,s2,s3,w1" {
		t.Fatalf("worker API host: got %s", got)
	}
	a := n("a1", RoleWorker)
	a.Cluster, a.ServesAPI = "a", true
	b := n("b1", RoleWorker)
	b.Cluster = "b"
	if got := strings.Join(order(Build([]Node{a, b}, DefaultOptions())), ","); got != "b1,a1" {
		t.Fatalf("two clusters: got %s", got)
	}
	// inside a wide batch it is split out
	o := DefaultOptions()
	o.MaxUnavailable = 3
	x := n("w3", RoleWorker)
	if got := strings.Join(order(Build([]Node{api, n("w2", RoleWorker), x}, o)), ","); got != "w2+w3,w1" {
		t.Fatalf("wide batch: got %s", got)
	}
}

func TestK3sBuildDowngradeAndDuplicates(t *testing.T) {
	o := DefaultOptions()
	o.TargetK3s = "v1.34.1+k3s1"
	w := n("w1", RoleWorker)
	w.K3sVersion = "v1.34.1+k3s2"
	w.SecurityUpdates = 0
	if p := Build([]Node{w}, o); !strings.Contains(refusalFor(p, "w1"), "downgrade") {
		t.Fatalf("refusals %v", p.Refusals)
	}
	a, b := n("w1", RoleWorker), n("w1", RoleWorker)
	b.Cluster = "other"
	p := Build([]Node{a, b}, DefaultOptions())
	if len(p.Warnings) != 1 || len(order(p)) != 1 {
		t.Fatalf("plan %v warnings %v", order(p), p.Warnings)
	}
}

func TestWorkersGetNoK3sWhileAServerIsRefused(t *testing.T) {
	o := DefaultOptions()
	o.TargetK3s = "v1.34.3+k3s1"
	// two servers: both refused (quorum), the worker must not move ahead on K3s
	p := Build([]Node{n("w1", RoleWorker), n("s1", RoleServer), n("s2", RoleServer)}, o)
	for _, b := range p.Batches {
		for _, st := range b.Steps {
			if st.K3s {
				t.Fatalf("%s got a K3s step while the servers are refused", st.Node)
			}
		}
	}
	if len(p.Warnings) == 0 {
		t.Fatal("expected a warning")
	}
	// one of three servers refused (no restore point): workers get packages only
	s3 := n("s3", RoleServer)
	s3.RestorePointOK = false
	p = Build([]Node{n("w1", RoleWorker), n("s1", RoleServer), n("s2", RoleServer), s3}, o)
	if got := strings.Join(order(p), ","); got != "s1,s2,w1" {
		t.Fatalf("got %s", got)
	}
	for _, b := range p.Batches {
		for _, st := range b.Steps {
			if st.Node == "w1" && st.K3s {
				t.Fatal("worker got K3s although s3 is held")
			}
		}
	}
	if refusalFor(p, "s3") == "" || len(p.Warnings) == 0 {
		t.Fatalf("refusals %v warnings %v", p.Refusals, p.Warnings)
	}
}

func TestAPIServerStaysAheadOfWorkersInK3sUpdate(t *testing.T) {
	o := DefaultOptions()
	o.TargetK3s = "v1.34.3+k3s1"
	api := n("s1", RoleServer)
	api.ServesAPI = true
	p := Build([]Node{n("w1", RoleWorker), api, n("s2", RoleServer), n("s3", RoleServer)}, o)
	if got := strings.Join(order(p), ","); got != "s2,s3,s1,w1" {
		t.Fatalf("got %s", got)
	}
	if len(p.Warnings) != 1 || !strings.Contains(p.Warnings[0], "handed to another node") {
		t.Fatalf("warnings %v", p.Warnings)
	}
	// packages only: the API server can still be the last step of the plan
	if got := strings.Join(order(Build([]Node{n("w1", RoleWorker), api, n("s2", RoleServer), n("s3", RoleServer)}, DefaultOptions())), ","); got != "w1,s2,s3,s1" {
		t.Fatalf("packages only: got %s", got)
	}
}

func TestSecurityScopeLeavesUnclassedUpdatesOutAndSaysSo(t *testing.T) {
	n := func(name string, sec, other, unknown int) Node {
		return Node{Name: name, Role: RoleWorker, Ready: true, RestorePointOK: true, SecurityUpdates: sec, OtherUpdates: other, UnknownUpdates: unknown,
			SecurityPackages: []string{"sec-" + name}}
	}
	nodes := []Node{n("a", 1, 3, 0), n("b", 0, 2, 0), n("c", 0, 0, 4), n("d", 2, 0, 1)}
	p := Build(nodes, Options{Scope: ScopeSecurity, MaxUnavailable: 1, AutoReboot: true})
	got := map[string][]string{}
	for _, b := range p.Batches {
		for _, s := range b.Steps {
			got[s.Node] = s.PackageNames
		}
	}
	if len(got) != 2 || got["a"][0] != "sec-a" || got["d"][0] != "sec-d" {
		t.Fatalf("only nodes with a security update, limited to those packages: %v", got)
	}
	w := strings.Join(p.Warnings, "\n")
	if !strings.Contains(w, "5 updates could not be classed") || !strings.Contains(w, "c (4)") || !strings.Contains(w, "d (1)") || !strings.Contains(w, "not fully patched") {
		t.Fatalf("warnings: %q", w)
	}
	all := Build(nodes, Options{Scope: ScopeAll, MaxUnavailable: 1, AutoReboot: true})
	count := 0
	for _, b := range all.Batches {
		for _, s := range b.Steps {
			count++
			if len(s.PackageNames) != 0 {
				t.Fatalf("scope all upgrades everything: %v", s)
			}
		}
	}
	if count != 4 {
		t.Fatalf("every node with any update is in a scope-all plan, got %d", count)
	}
	if strings.Contains(strings.Join(all.Warnings, "\n"), "could not be classed") {
		t.Fatal("nothing is left out of a scope-all plan")
	}
}

func TestSecurityScopeLooksOnlyAtTheSecurityKernelAndMigrations(t *testing.T) {
	base := Node{Name: "w", Role: RoleWorker, Ready: true, RestorePointOK: true, SecurityUpdates: 1, SecurityPackages: []string{"openssl"},
		KernelUpdate: true, DataMigrating: []string{"postgresql-16"}}
	p := Build([]Node{base}, Options{Scope: ScopeSecurity, MaxUnavailable: 1, AutoReboot: true})
	s := p.Batches[0].Steps[0]
	if s.Reboot || len(s.NeedsAsk) != 0 {
		t.Fatalf("the kernel and database updates are not security updates here: %+v", s)
	}
	base.SecurityKernel, base.SecurityDataMigrating = true, []string{"postgresql-16"}
	s = Build([]Node{base}, Options{Scope: ScopeSecurity, MaxUnavailable: 1, AutoReboot: true}).Batches[0].Steps[0]
	if !s.Reboot || len(s.NeedsAsk) == 0 {
		t.Fatalf("a security kernel restarts the node and a migrating package asks: %+v", s)
	}
}

func TestSecurityStepOnAnUnconfirmedNetbootNodeDropsTheKernelPackages(t *testing.T) {
	w := n("w1", RoleWorker)
	w.Netboot, w.SecurityUpdates = true, 2
	w.SecurityKernel = true
	w.SecurityPackages, w.SecurityKernelPackages = []string{"linux-image-6", "openssl"}, []string{"linux-image-6"}
	o := Options{Scope: ScopeSecurity, MaxUnavailable: 1, AutoReboot: true}
	st := Build([]Node{w, n("s1", RoleServer), n("s2", RoleServer), n("s3", RoleServer)}, o).Batches[0].Steps[0]
	if !st.SkipKernel || len(st.PackageNames) != 1 || st.PackageNames[0] != "openssl" {
		t.Fatalf("the kernel must not be among the names: %+v", st)
	}
	// only a kernel was waiting: there is nothing left to do on this node
	w.SecurityPackages = []string{"linux-image-6"}
	p := Build([]Node{w}, o)
	if len(p.Batches) != 0 && len(p.Batches[0].Steps) != 0 {
		t.Fatalf("a node that may only take a kernel update it may not take has no step: %+v", p.Batches)
	}
	// confirmed: the kernel package stays
	o.ConfirmedNetboot = map[string]bool{"w1": true}
	w.SecurityPackages = []string{"linux-image-6", "openssl"}
	st = Build([]Node{w, n("s1", RoleServer), n("s2", RoleServer), n("s3", RoleServer)}, o).Batches[0].Steps[0]
	if st.SkipKernel || len(st.PackageNames) != 2 {
		t.Fatalf("a confirmed node takes the kernel too: %+v", st)
	}
}

func TestSecurityStepWithMoreNamesThanOneStepTakesIsRefused(t *testing.T) {
	w := n("w1", RoleWorker)
	w.SecurityUpdates = MaxNamedPackages + 1
	for i := 0; i <= MaxNamedPackages; i++ {
		w.SecurityPackages = append(w.SecurityPackages, fmt.Sprintf("pkg%d", i))
	}
	p := Build([]Node{w}, Options{Scope: ScopeSecurity, MaxUnavailable: 1, AutoReboot: true})
	if len(p.Refusals) != 1 || !strings.Contains(p.Refusals[0].Reason, "choose all updates") {
		t.Fatalf("refusals %+v batches %+v", p.Refusals, p.Batches)
	}
	if got := Build([]Node{w}, Options{Scope: ScopeAll, MaxUnavailable: 1, AutoReboot: true}); len(got.Refusals) != 0 {
		t.Fatalf("all updates has no list of names: %+v", got.Refusals)
	}
}

func TestRestartUnknownWarningIsTrueForANodeThatGetsAKernel(t *testing.T) {
	a := n("a", RoleWorker)
	a.SecurityUpdates, a.RestartUnknown = 1, true
	b := n("b", RoleWorker)
	b.SecurityUpdates, b.RestartUnknown, b.SecurityKernel = 1, true, true
	w := strings.Join(Build([]Node{a, b}, Options{Scope: ScopeSecurity, MaxUnavailable: 1, AutoReboot: true}).Warnings, "\n")
	if !strings.Contains(w, "not restarted by this plan: a") || !strings.Contains(w, "restarted anyway because a kernel update is among the updates: b") {
		t.Fatalf("warnings: %q", w)
	}
}

func TestSecurityStepNamesWhatItPullsInAndSaysSo(t *testing.T) {
	w := n("w1", RoleWorker)
	w.SecurityUpdates = 1
	w.SecurityPackages = []string{"openssl", "libssl3"}
	w.PulledIn = []string{"libssl3"}
	p := Build([]Node{w}, Options{Scope: ScopeSecurity, MaxUnavailable: 1, AutoReboot: true})
	if len(p.Batches) != 1 || len(p.Batches[0].Steps) != 1 || strings.Join(p.Batches[0].Steps[0].PackageNames, ",") != "openssl,libssl3" {
		t.Fatalf("the step takes the pulled-in package too: %+v", p.Batches)
	}
	if !strings.Contains(strings.Join(p.Warnings, "\n"), "w1: upgrading its security packages also upgrades 1 package they need (libssl3). They are in the plan and in the restore point.") {
		t.Fatalf("warnings: %q", p.Warnings)
	}
	if got := Build([]Node{w}, Options{Scope: ScopeAll, MaxUnavailable: 1, AutoReboot: true}); strings.Contains(strings.Join(got.Warnings, "\n"), "pulled") || strings.Contains(strings.Join(got.Warnings, "\n"), "they need") {
		t.Fatalf("all updates takes everything, so there is nothing to say: %q", got.Warnings)
	}
}

func TestSecurityStepThatWouldInstallNewPackagesIsRefusedWithTheirNames(t *testing.T) {
	w := n("w1", RoleWorker)
	w.SecurityUpdates = 1
	w.SecurityPackages = []string{"openssl"}
	w.PulledInInstalls = []string{"libnew1", "libnew2"}
	p := Build([]Node{w}, Options{Scope: ScopeSecurity, MaxUnavailable: 1, AutoReboot: true})
	if len(p.Refusals) != 1 || !strings.Contains(p.Refusals[0].Reason, "libnew1, libnew2") || !strings.Contains(p.Refusals[0].Reason, "choose all updates") {
		t.Fatalf("refusals %+v batches %+v", p.Refusals, p.Batches)
	}
}

func minorServers(initName string) []Node {
	var ns []Node
	for _, name := range []string{"s1", "s2", "s3"} {
		s := n(name, RoleServer)
		s.JoinKnown = true
		s.ClusterInit = name == initName
		ns = append(ns, s)
	}
	return ns
}

func TestAMinorK3sUpgradeUpdatesTheServerThatStartedTheClusterFirst(t *testing.T) {
	o := DefaultOptions()
	o.AllowMinorK3s = true
	o.TargetK3s = "v1.35.0+k3s1"
	p := Build(minorServers("s3"), o)
	if got := strings.Join(order(p), ","); got != "s3,s1,s2" {
		t.Fatalf("order %s (warnings %v)", got, p.Warnings)
	}
	if !strings.Contains(strings.Join(p.Warnings, "\n"), "s3 started the cluster, so it is updated first") {
		t.Fatalf("warnings %v", p.Warnings)
	}
	// already first: nothing to say
	if p := Build(minorServers("s1"), o); len(p.Warnings) != 0 || strings.Join(order(p), ",") != "s1,s2,s3" {
		t.Fatalf("order %v warnings %v", order(p), p.Warnings)
	}
	// without a minor change the order stays as it was
	o.TargetK3s = "v1.34.2+k3s1"
	if got := strings.Join(order(Build(minorServers("s3"), o)), ","); got != "s1,s2,s3" {
		t.Fatalf("patch order %s", got)
	}
}

func TestAMinorK3sPlanSaysWhenTheClusterCouldNotBeRolledBackWhole(t *testing.T) {
	o := DefaultOptions()
	o.AllowMinorK3s = true
	o.TargetK3s = "v1.35.0+k3s1"
	ns := minorServers("s1")
	ns[1].JoinKnown = false
	if w := strings.Join(Build(ns, o).Warnings, "\n"); !strings.Contains(w, "server s2 could not say how it joined") {
		t.Fatalf("warnings %s", w)
	}
	ns = minorServers("s1")
	ns[2].ClusterInit = true
	if w := strings.Join(Build(ns, o).Warnings, "\n"); !strings.Contains(w, "2 servers say they started the cluster") {
		t.Fatalf("warnings %s", w)
	}
}

func TestTheServerThatStartedTheClusterStaysFirstEvenOnTheAPIHostWithNoWorkers(t *testing.T) {
	o := DefaultOptions()
	o.AllowMinorK3s = true
	o.ConfirmedAPIHost = true
	o.TargetK3s = "v1.35.0+k3s1"
	ns := minorServers("s3")
	ns[2].ServesAPI = true
	p := Build(ns, o)
	if got := strings.Join(order(p), ","); got != "s3,s1,s2" {
		t.Fatalf("order %s", got)
	}
	w := strings.Join(p.Warnings, "\n")
	if !strings.Contains(w, "s3 serves this UI and started the cluster, so it is updated first") {
		t.Fatalf("warnings %s", w)
	}
	// with workers the same server still leads the servers, and says so
	wk := n("w1", RoleWorker)
	p = Build(append(ns, wk), o)
	if got := strings.Join(order(p), ","); !strings.HasPrefix(got, "s3,s1,s2") {
		t.Fatalf("order with a worker %s", got)
	}
	if w := strings.Join(p.Warnings, "\n"); !strings.Contains(w, "and the other servers (it started the cluster)") {
		t.Fatalf("warnings %s", w)
	}
	// an API host that did not start the cluster still goes last
	ns = minorServers("s1")
	ns[0].ServesAPI = true
	if got := strings.Join(order(Build(ns, o)), ","); got != "s1,s2,s3" {
		t.Fatalf("API host that started it: %s", got)
	}
	ns = minorServers("s2")
	ns[2].ServesAPI = true
	if got := strings.Join(order(Build(ns, o)), ","); got != "s2,s1,s3" {
		t.Fatalf("API host last: %s", got)
	}
}
