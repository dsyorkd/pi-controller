package rollout

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/dsyorkd/pi-controller/internal/updateplan"
)

// dsFake answers the datastore steps, writing each into the shared fake's log so the order across calls is visible.
type dsFake struct {
	f       *fake
	version string
	snap    map[string]int64
	checkOn string            // node whose check fails
	noJoin  map[string]string // node -> why it cannot rejoin its cluster
}

func (d *dsFake) Step(ctx context.Context, node, _, step string) (DatastoreInfo, error) {
	if step == dsCheck && d.checkOn == node {
		return DatastoreInfo{}, errors.New("the saved snapshot does not match its checksum")
	}
	if step == dsCanRejoin {
		if why := d.noJoin[node]; why != "" {
			return DatastoreInfo{}, errors.New(why)
		}
		return DatastoreInfo{}, nil
	}
	if step != dsCheck {
		if err := d.f.recCtx(ctx, "ds-"+step, node); err != nil {
			return DatastoreInfo{}, err
		}
	}
	return DatastoreInfo{Version: d.version, Snapshot: "snap-" + node, SnapshotUnix: d.snap[node]}, nil
}

func minorRig(t *testing.T) (*MinorBackEngine, *fake, *dsFake, *memStore) {
	t.Helper()
	f := &fake{}
	st := &memStore{}
	ds := &dsFake{f: f, version: "v1.34.1+k3s1", snap: map[string]int64{"s1": 200, "s2": 100, "s3": 300, "w1": 0}}
	r := &Rollout{ID: "r1", Cluster: "lab", Status: StatusDone}
	for _, n := range []string{"s1", "s2", "s3", "w1"} {
		r.Nodes = append(r.Nodes, NodeState{
			Step:    updateplan.Step{Node: n, K3s: true, Irreversible: true},
			Changed: true,
			Restore: &RestorePoint{K3sRef: "r1", K3sVersion: "v1.34.1+k3s1"},
		})
	}
	must(t, st.Save(r))
	m := &MinorBackEngine{Cluster: f, Data: ds, Store: st, Maint: f,
		Servers: func(context.Context, string) ([]string, error) { return []string{"s1", "s2", "s3"}, nil }}
	return m, f, ds, st
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func confirmed(m *MinorBackEngine, t *testing.T) MinorBackConfirm {
	t.Helper()
	p, err := m.Plan(context.Background(), "r1")
	must(t, err)
	return MinorBackConfirm{Cluster: p.Cluster, SnapshotUnix: p.SnapshotUnix}
}

func TestMinorBackPlanPicksTheOldestSnapshotToRestore(t *testing.T) {
	m, f, _, _ := minorRig(t)
	p, err := m.Plan(context.Background(), "r1")
	must(t, err)
	if p.Restore != "s2" || p.SnapshotUnix != 100 || p.Version != "v1.34.1+k3s1" {
		t.Fatalf("plan %+v", p)
	}
	if strings.Join(p.Servers, ",") != "s2,s1,s3" || strings.Join(p.Workers, ",") != "w1" {
		t.Fatalf("nodes %+v", p)
	}
	if len(f.calls()) != 0 {
		t.Fatalf("a plan changed something: %v", f.calls())
	}
}

func TestMinorBackRunsInOrder(t *testing.T) {
	m, f, _, st := minorRig(t)
	must(t, m.Run(context.Background(), "r1", confirmed(m, t)))
	calls := f.calls()
	var plain []string
	for i, c := range calls {
		if strings.HasPrefix(c, "ds-") && (i == 0 || calls[i-1] != "maint-on "+strings.SplitN(c, " ", 2)[1]) {
			t.Fatalf("%s was not preceded by a refresh of the node's upgrade mode: %v", c, calls)
		}
		if !strings.HasPrefix(c, "maint-on") {
			plain = append(plain, c)
		}
	}
	got := strings.Join(plain, "\n")
	want := []string{
		"ds-stop w1", "ds-stop s1", "ds-stop s3", "ds-stop s2",
		"ds-move_aside s1", "ds-move_aside s3",
		"ds-restore s2", "ds-start s2", "ready s2",
		"ds-start s1", "ready s1", "ds-start s3", "ready s3",
		"ds-start w1", "ready w1", "healthy? ",
	}
	if !strings.HasPrefix(got, strings.Join(want, "\n")) {
		t.Fatalf("order:\n%s\nwant\n%s", got, strings.Join(want, "\n"))
	}
	r, _ := st.Load("r1")
	if r.MinorBack.Phase != MinorBackDone || !r.Nodes[0].RolledBack || r.Nodes[0].Changed {
		t.Fatalf("saved %+v node %+v", r.MinorBack, r.Nodes[0])
	}
	if err := m.Run(context.Background(), "r1", MinorBackConfirm{Cluster: "lab", SnapshotUnix: 100}); err == nil {
		t.Fatal("a finished rollback was run again")
	}
}

func TestMinorBackNeedsTheConfirmationThePersonWasShown(t *testing.T) {
	m, f, _, _ := minorRig(t)
	for _, c := range []MinorBackConfirm{{}, {Cluster: "lab"}, {Cluster: "other", SnapshotUnix: 100}, {Cluster: "lab", SnapshotUnix: 200}} {
		if err := m.Run(context.Background(), "r1", c); err == nil || !strings.Contains(err.Error(), "not confirmed") {
			t.Fatalf("%+v: %v", c, err)
		}
	}
	if len(f.calls()) != 0 {
		t.Fatalf("something ran: %v", f.calls())
	}
}

func TestMinorBackChecksEveryNodeBeforeStoppingTheFirst(t *testing.T) {
	m, f, ds, st := minorRig(t)
	c := confirmed(m, t)
	ds.checkOn = "w1" // the last one to be looked at
	err := m.Run(context.Background(), "r1", c)
	if err == nil || !strings.Contains(err.Error(), "w1 cannot be rolled back") {
		t.Fatalf("run: %v", err)
	}
	if len(f.calls()) != 0 {
		t.Fatalf("something was stopped: %v", f.calls())
	}
	if r, _ := st.Load("r1"); r.MinorBack != nil {
		t.Fatalf("progress was saved for a run that never started: %+v", r.MinorBack)
	}
}

func TestMinorBackRefusesWhatItCannotCoverWholly(t *testing.T) {
	m, _, ds, st := minorRig(t)
	// a server the update never held a restore point for
	m.Servers = func(context.Context, string) ([]string, error) { return []string{"s1", "s2", "s3", "s4"}, nil }
	if _, err := m.Plan(context.Background(), "r1"); err == nil || !strings.Contains(err.Error(), "s4") {
		t.Fatalf("a fourth server: %v", err)
	}
	m.Servers = func(context.Context, string) ([]string, error) { return []string{"s1", "s2", "s3"}, nil }
	// a restore point for another version
	ds.version = "v1.35.0+k3s1"
	if _, err := m.Plan(context.Background(), "r1"); err == nil || !strings.Contains(err.Error(), "restore point is for") {
		t.Fatalf("other version: %v", err)
	}
	ds.version = "v1.34.1+k3s1"
	// the update has not ended
	r, _ := st.Load("r1")
	r.Status = StatusRunning
	must(t, st.Save(r))
	if _, err := m.Plan(context.Background(), "r1"); err == nil || !strings.Contains(err.Error(), "has not ended") {
		t.Fatalf("running: %v", err)
	}
	// one server's point was let go of
	r.Status = StatusDone
	r.Nodes[1].Released = true
	must(t, st.Save(r))
	if _, err := m.Plan(context.Background(), "r1"); err == nil || !strings.Contains(err.Error(), "s2") {
		t.Fatalf("released: %v", err)
	}
}

func TestMinorBackStopsAtTheFirstFailureAndNeverCarriesOnBySelf(t *testing.T) {
	m, f, _, st := minorRig(t)
	c := confirmed(m, t)
	f.failOn = "ds-restore s2"
	err := m.Run(context.Background(), "r1", c)
	if err == nil || !strings.Contains(err.Error(), "restore on s2") {
		t.Fatalf("run: %v", err)
	}
	calls := f.calls()
	if calls[len(calls)-1] != "ds-restore s2" {
		t.Fatalf("it went on after the failure: %v", calls)
	}
	r, _ := st.Load("r1")
	if r.MinorBack.Phase != MinorBackFailed || !r.MinorBack.Moved || !strings.Contains(r.MinorBack.Err, "restore on s2") {
		t.Fatalf("saved %+v", r.MinorBack)
	}
	// nobody ran it again: nothing happens by itself
	n := len(f.calls())
	if len(f.calls()) != n {
		t.Fatal("calls kept coming")
	}
	// cancel is not possible once data moved
	if err := m.Cancel(context.Background(), "r1"); err == nil || !strings.Contains(err.Error(), "moved") {
		t.Fatalf("cancel after a move: %v", err)
	}
	// running it again (a new engine, as after a controller restart) finishes, skipping what finished
	m2 := &MinorBackEngine{Cluster: f, Data: m.Data, Store: st, Maint: f, Servers: m.Servers}
	f.reset()
	must(t, m2.Run(context.Background(), "r1", c))
	again := strings.Join(f.calls(), "\n")
	for _, skipped := range []string{"ds-stop", "ds-move_aside"} {
		if strings.Contains(again, skipped) {
			t.Fatalf("%s ran again:\n%s", skipped, again)
		}
	}
	if !strings.Contains(again, "ds-restore s2") || !strings.Contains(again, "ds-start w1") {
		t.Fatalf("it did not finish:\n%s", again)
	}
	if r, _ := st.Load("r1"); r.MinorBack.Phase != MinorBackDone {
		t.Fatalf("phase %s", r.MinorBack.Phase)
	}
}

func TestMinorBackAnInterruptedRunIsFoundAsRunningAndNotResumedByItself(t *testing.T) {
	m, f, _, st := minorRig(t)
	c := confirmed(m, t)
	stopAt := "ds-stop s3"
	f.hook = func(call string) {
		if call == stopAt {
			panic("controller died")
		}
	}
	func() {
		defer func() { _ = recover() }()
		_ = m.Run(context.Background(), "r1", c)
	}()
	f.hook = nil
	r, _ := st.Load("r1")
	if r.MinorBack == nil || r.MinorBack.Phase != MinorBackRunning || r.MinorBack.Moved {
		t.Fatalf("saved %+v", r.MinorBack)
	}
	// a fresh engine does nothing until asked
	f.reset()
	if len(f.calls()) != 0 {
		t.Fatal("something ran")
	}
	m2 := &MinorBackEngine{Cluster: f, Data: m.Data, Store: st, Maint: f, Servers: m.Servers}
	must(t, m2.Run(context.Background(), "r1", c))
}

func TestMinorBackCancelBringsStoppedNodesBackWhileNoDataMoved(t *testing.T) {
	m, f, _, st := minorRig(t)
	c := confirmed(m, t)
	f.failOn = "ds-stop s3" // w1, s1 are stopped; s3 fails; s2 never reached
	if err := m.Run(context.Background(), "r1", c); err == nil {
		t.Fatal("expected a failure")
	}
	f.reset()
	must(t, m.Cancel(context.Background(), "r1"))
	got := strings.Join(f.calls(), ",")
	for _, want := range []string{"ds-cancel w1", "ds-cancel s1", "ready s1", "ready s2", "ready s3", "ready w1", "maint-off s2"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in %s", want, got)
		}
	}
	r, _ := st.Load("r1")
	if r.MinorBack.Phase != MinorBackCancelled || r.Nodes[0].RolledBack {
		t.Fatalf("saved %+v", r.MinorBack)
	}
	if err := m.Cancel(context.Background(), "r1"); err == nil {
		t.Fatal("cancelled twice")
	}
	// the person may change their mind: a cancelled rollback can be run again, from the start
	f.reset()
	must(t, m.Run(context.Background(), "r1", c))
	if r, _ := st.Load("r1"); r.MinorBack.Phase != MinorBackDone || !r.Nodes[0].RolledBack {
		t.Fatalf("after running again: %+v", r.MinorBack)
	}
}

func TestMinorBackCancelFailsLoudlyWhenANodeDoesNotComeBack(t *testing.T) {
	m, f, _, st := minorRig(t)
	c := confirmed(m, t)
	f.failOn = "ds-stop s3"
	_ = m.Run(context.Background(), "r1", c)
	f.failOn = "ds-cancel s1"
	err := m.Cancel(context.Background(), "r1")
	if err == nil || !strings.Contains(err.Error(), "s1") || !strings.Contains(err.Error(), "run cancel again") {
		t.Fatalf("cancel: %v", err)
	}
	if r, _ := st.Load("r1"); r.MinorBack.Phase == MinorBackCancelled {
		t.Fatal("marked cancelled with a node still down")
	}
}

func TestMinorBackOnlyOneRunsAtATime(t *testing.T) {
	m, f, _, _ := minorRig(t)
	c := confirmed(m, t)
	f.entered = make(chan struct{}, 1)
	f.blockOn = "ds-stop w1"
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- m.Run(ctx, "r1", c) }()
	<-f.entered
	if err := m.Run(context.Background(), "r1", c); !errors.Is(err, ErrMinorBackBusy) {
		t.Fatalf("second run: %v", err)
	}
	cancel()
	if err := <-done; err == nil {
		t.Fatal("the cancelled run did not fail")
	}
}

func TestMinorBackAResumeUsesTheSavedNodesAndTheRestoringServer(t *testing.T) {
	m, f, _, st := minorRig(t)
	c := confirmed(m, t)
	f.failOn = "ds-restore s2"
	if err := m.Run(context.Background(), "r1", c); err == nil {
		t.Fatal("expected a failure")
	}
	f.reset()
	// the server list cannot be read: no panic, no run
	m.Servers = func(context.Context, string) ([]string, error) { return nil, errors.New("no api") }
	if err := m.Run(context.Background(), "r1", c); err == nil || !strings.Contains(err.Error(), "cannot list the cluster's servers") {
		t.Fatalf("unreadable list: %v", err)
	}
	// the restoring server dropped out of the list: another one must not restore
	m.Servers = func(context.Context, string) ([]string, error) { return []string{"s1", "s3"}, nil }
	if err := m.Run(context.Background(), "r1", c); err == nil {
		t.Fatal("ran without the restoring server")
	}
	// the rollout record lost the restoring server's restore point
	r, _ := st.Load("r1")
	r.Nodes[1].Released = true
	must(t, st.Save(r))
	m.Servers = func(context.Context, string) ([]string, error) { return []string{"s1", "s2", "s3"}, nil }
	if err := m.Run(context.Background(), "r1", c); err == nil {
		t.Fatal("ran with a node set that changed")
	}
	for _, call := range f.calls() {
		if strings.HasPrefix(call, "ds-") {
			t.Fatalf("a step ran: %v", f.calls())
		}
	}
	r.Nodes[1].Released = false
	must(t, st.Save(r))
	must(t, m.Run(context.Background(), "r1", c))
	if r, _ := st.Load("r1"); r.MinorBack.Phase != MinorBackDone || strings.Join(r.MinorBack.Servers, ",") != "s1,s2,s3" || strings.Join(r.MinorBack.Workers, ",") != "w1" {
		t.Fatalf("saved %+v", r.MinorBack)
	}
}

func TestMinorBackKeepsTheNodesInUpgradeModeAndRefusesPerNodeRollbacks(t *testing.T) {
	m, f, _, st := minorRig(t)
	c := confirmed(m, t)
	f.failOn = "ds-stop s3"
	if err := m.Run(context.Background(), "r1", c); err == nil {
		t.Fatal("expected a failure")
	}
	r, _ := st.Load("r1")
	if !r.MinorBack.Holds() {
		t.Fatalf("a failed rollback must still hold its nodes: %+v", r.MinorBack)
	}
	for i := range r.Nodes {
		if !r.Nodes[i].NeedsUpgradeMode() {
			t.Fatalf("%s would be let out of upgrade mode", r.Nodes[i].Step.Node)
		}
	}
	e := &Engine{Cluster: f, Node: f, Maint: f, Store: st}
	if err := e.Rollback(context.Background(), "r1", "s1", true); !errors.Is(err, ErrClusterRollback) {
		t.Fatalf("a per-node rollback during a cluster rollback: %v", err)
	}
	must(t, m.Cancel(context.Background(), "r1"))
	r, _ = st.Load("r1")
	if r.MinorBack.Holds() || r.Nodes[0].NeedsUpgradeMode() {
		t.Fatalf("a cancelled rollback still holds: %+v", r.MinorBack)
	}
}

func TestMinorBackRefusesWhenAServerThatMustSetItsDataAsideCannotRejoin(t *testing.T) {
	m, f, ds, _ := minorRig(t)
	c := confirmed(m, t)
	// s1 started the cluster but its snapshot is not the oldest: it would start a new cluster
	ds.noJoin = map[string]string{"s1": "this server started its cluster (--cluster-init)"}
	_, err := m.Plan(context.Background(), "r1")
	if err == nil || !strings.Contains(err.Error(), "s1 cannot be rolled back with the others") || !strings.Contains(err.Error(), "restores is s2") {
		t.Fatalf("plan: %v", err)
	}
	if err := m.Run(context.Background(), "r1", c); err == nil {
		t.Fatal("ran")
	}
	for _, call := range f.calls() {
		if strings.HasPrefix(call, "ds-") {
			t.Fatalf("a step ran: %v", f.calls())
		}
	}
	// when it is the one with the oldest snapshot it is the restorer and needs no rejoin
	ds.snap["s1"] = 10
	p, err := m.Plan(context.Background(), "r1")
	if err != nil || p.Restore != "s1" {
		t.Fatalf("plan %+v %v", p, err)
	}
	// and a server that cannot tell is refused too
	ds.noJoin = map[string]string{"s3": "cannot tell how this server joined its cluster"}
	if _, err := m.Plan(context.Background(), "r1"); err == nil || !strings.Contains(err.Error(), "s3") {
		t.Fatalf("unknown: %v", err)
	}
}

func TestMinorBackWaitsForTheServersToSettleBeforeTheFinalCheck(t *testing.T) {
	m, f, _, st := minorRig(t)
	m.Poll = time.Millisecond
	f.unhealthyAsks = 3 // the first three asks say no, as a server that has just rejoined does
	must(t, m.Run(context.Background(), "r1", confirmed(m, t)))
	if r, _ := st.Load("r1"); r.MinorBack.Phase != MinorBackDone {
		t.Fatalf("phase %s", r.MinorBack.Phase)
	}
	m2, f2, _, st2 := minorRig(t)
	m2.Poll, m2.Settle = time.Millisecond, 20*time.Millisecond
	f2.unhealthy = true // never
	if err := m2.Run(context.Background(), "r1", confirmed(m2, t)); err == nil || !strings.Contains(err.Error(), "final health check") {
		t.Fatalf("a cluster that never settles: %v", err)
	}
	if r, _ := st2.Load("r1"); r.MinorBack.Phase != MinorBackFailed {
		t.Fatalf("phase %s", r.MinorBack.Phase)
	}
}

type pinRecorder struct {
	released []string
	failOn   string
}

func (p *pinRecorder) ReleaseRestorePoints(_ context.Context, node string, rp *RestorePoint) error {
	if node == p.failOn {
		return errors.New("the agent did not answer")
	}
	p.released = append(p.released, node+":"+rp.K3sRef)
	return nil
}

func TestMinorBackLetsGoOfTheRestorePointsOnlyWhenTheWholeClusterIsBack(t *testing.T) {
	m, f, _, st := minorRig(t)
	pins := &pinRecorder{}
	m.Release = pins
	f.failOn = "ds-restore s2"
	if err := m.Run(context.Background(), "r1", confirmed(m, t)); err == nil {
		t.Fatal("the failing step did not stop the rollback")
	}
	if len(pins.released) != 0 {
		t.Fatalf("restore points were released while the rollback was unfinished: %v", pins.released)
	}
	must(t, m.Run(context.Background(), "r1", confirmed(m, t)))
	if strings.Join(sorted(pins.released), ",") != "s1:r1,s2:r1,s3:r1,w1:r1" {
		t.Fatalf("released %v", pins.released)
	}
	r, _ := st.Load("r1")
	if r.MinorBack.Phase != MinorBackDone {
		t.Fatalf("phase %s", r.MinorBack.Phase)
	}
}

func TestMinorBackFinishesEvenWhenARestorePointCannotBeReleased(t *testing.T) {
	m, _, _, st := minorRig(t)
	m.Release = &pinRecorder{failOn: "s3"}
	must(t, m.Run(context.Background(), "r1", confirmed(m, t)))
	r, _ := st.Load("r1")
	if r.MinorBack.Phase != MinorBackDone || !strings.Contains(r.Message, "s3") || !strings.Contains(r.Message, "stays pinned") {
		t.Fatalf("phase %s message %q", r.MinorBack.Phase, r.Message)
	}
}
