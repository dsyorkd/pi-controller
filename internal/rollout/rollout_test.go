package rollout

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dsyorkd/pi-controller/internal/updateplan"
)

type memStore struct {
	mu   sync.Mutex
	data map[string][]byte
}

func (m *memStore) Save(r *Rollout) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, err := json.Marshal(r)
	if m.data == nil {
		m.data = map[string][]byte{}
	}
	m.data[r.ID] = b
	return err
}

func (m *memStore) Load(id string) (*Rollout, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.data[id]
	if !ok {
		return nil, ErrNotFound
	}
	var r Rollout
	return &r, json.Unmarshal(b, &r)
}

// fake implements Cluster, Node and Maintenance and records every call.
type fake struct {
	mu        sync.Mutex
	log       []string
	failOn    string // "<call> <node>" that fails once
	unhealthy bool
	// unhealthyAsks is how many more asks of ServersHealthy say no, before it says yes.
	unhealthyAsks int
	// blockOn is "<call> <node>": that call waits for its context to end.
	blockOn string
	entered chan struct{}
	// hook runs on every call, before it is answered.
	hook func(call string)
}

func (f *fake) rec(call, node string) error {
	return f.recCtx(context.Background(), call, node)
}

func (f *fake) recCtx(ctx context.Context, call, node string) error {
	if f.hook != nil {
		f.hook(call + " " + node)
	}
	f.mu.Lock()
	f.log = append(f.log, call+" "+node)
	fail := f.failOn == call+" "+node
	if fail {
		f.failOn = ""
	}
	block := f.blockOn == call+" "+node
	f.mu.Unlock()
	if block {
		f.entered <- struct{}{}
		<-ctx.Done()
		return ctx.Err()
	}
	if fail {
		return errors.New("boom")
	}
	return nil
}

func (f *fake) calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.log...)
}

func (f *fake) reset() {
	f.mu.Lock()
	f.log = nil
	f.mu.Unlock()
}
func (f *fake) Cordon(_ context.Context, n string) error   { return f.rec("cordon", n) }
func (f *fake) Uncordon(_ context.Context, n string) error { return f.rec("uncordon", n) }
func (f *fake) Drain(_ context.Context, n string) error    { return f.rec("drain", n) }
func (f *fake) WaitReady(_ context.Context, n string) error {
	return f.rec("ready", n)
}
func (f *fake) ServersHealthy(_ context.Context, except string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log = append(f.log, "healthy? "+except)
	if f.unhealthy {
		return errors.New("etcd member down")
	}
	if f.unhealthyAsks > 0 {
		f.unhealthyAsks--
		return errors.New("etcd member not yet healthy")
	}
	return nil
}
func (f *fake) SaveRestorePoint(_ context.Context, n, _ string, _ updateplan.Step) (*RestorePoint, error) {
	return &RestorePoint{Ref: "rp-" + n, Packages: []string{"curl 1->2"}}, f.rec("save", n)
}
func (f *fake) UpgradePackages(c context.Context, n string) error { return f.recCtx(c, "pkgs", n) }
func (f *fake) UpgradeK3s(c context.Context, n string) error      { return f.recCtx(c, "k3s", n) }
func (f *fake) Reboot(c context.Context, n string) error          { return f.recCtx(c, "reboot", n) }
func (f *fake) WaitAgent(c context.Context, n string) error       { return f.recCtx(c, "agent", n) }
func (f *fake) RollbackPackages(_ context.Context, n string, _ *RestorePoint) error {
	return f.rec("undo-pkgs", n)
}
func (f *fake) RollbackK3s(_ context.Context, n string, _ *RestorePoint) error {
	return f.rec("undo-k3s", n)
}
func (f *fake) Start(n string) error { return f.rec("maint-on", n) }
func (f *fake) End(n string) error   { return f.rec("maint-off", n) }

func setup(t *testing.T, names ...string) (*Engine, *fake, *memStore) {
	t.Helper()
	f := &fake{}
	st := &memStore{}
	e := &Engine{Cluster: f, Node: f, Maint: f, Store: st, Sleep: func(context.Context, time.Duration) {}}
	var steps []updateplan.Step
	for _, n := range names {
		steps = append(steps, updateplan.Step{Node: n, Packages: true, Reboot: true})
	}
	var batches []updateplan.Batch
	for _, s := range steps {
		batches = append(batches, updateplan.Batch{Steps: []updateplan.Step{s}})
	}
	r, err := New("r1", "lab", updateplan.Plan{Batches: batches})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Save(r); err != nil {
		t.Fatal(err)
	}
	return e, f, st
}

func index(log []string, call string) int {
	for i, l := range log {
		if l == call {
			return i
		}
	}
	return -1
}

func TestHappyPathOrderPerNode(t *testing.T) {
	e, f, st := setup(t, "w1", "s1")
	if err := e.Run(context.Background(), "r1"); err != nil {
		t.Fatal(err)
	}
	r, _ := st.Load("r1")
	if r.Status != StatusDone {
		t.Fatalf("status %s", r.Status)
	}
	want := []string{"save w1", "maint-on w1", "cordon w1", "drain w1", "pkgs w1", "reboot w1", "agent w1", "ready w1", "uncordon w1", "maint-off w1", "save s1"}
	last := -1
	for _, w := range want {
		i := index(f.calls(), w)
		if i <= last {
			t.Fatalf("%q out of order in %v", w, f.calls())
		}
		last = i
	}
	if index(f.calls(), "maint-off w1") > index(f.calls(), "save s1") {
		t.Fatal("second node started before the first finished")
	}
}

func TestRestorePointFirst(t *testing.T) {
	e, f, _ := setup(t, "w1")
	f.failOn = "save w1"
	if err := e.Run(context.Background(), "r1"); err == nil {
		t.Fatal("expected failure")
	}
	for _, c := range f.calls() {
		if strings.HasPrefix(c, "pkgs") || strings.HasPrefix(c, "reboot") || strings.HasPrefix(c, "cordon") {
			t.Fatalf("node changed without a restore point: %v", f.calls())
		}
	}
}

func TestFailurePausesAndResumeContinues(t *testing.T) {
	e, f, st := setup(t, "w1", "w2")
	f.failOn = "pkgs w1"
	if err := e.Run(context.Background(), "r1"); err == nil {
		t.Fatal("expected failure")
	}
	r, _ := st.Load("r1")
	if r.Status != StatusPaused || r.Nodes[0].Err == "" {
		t.Fatalf("rollout %+v", r)
	}
	for _, c := range f.calls() {
		if strings.HasSuffix(c, " w2") {
			t.Fatalf("second node touched after a failure: %v", f.calls())
		}
	}
	if index(f.calls(), "uncordon w1") >= 0 || index(f.calls(), "maint-off w1") >= 0 {
		t.Fatal("failed node must stay cordoned and in upgrade mode")
	}
	f.reset()
	if err := e.Run(context.Background(), "r1"); err != nil {
		t.Fatal(err)
	}
	if index(f.calls(), "save w1") >= 0 || index(f.calls(), "drain w1") >= 0 {
		t.Fatalf("resume repeated finished steps: %v", f.calls())
	}
	if index(f.calls(), "pkgs w1") < 0 || index(f.calls(), "maint-off w2") < 0 {
		t.Fatalf("resume incomplete: %v", f.calls())
	}
}

func TestResumeAfterRestartFromStore(t *testing.T) {
	e, f, st := setup(t, "w1")
	f.failOn = "reboot w1"
	_ = e.Run(context.Background(), "r1")
	e2 := &Engine{Cluster: f, Node: f, Maint: f, Store: st, Sleep: e.Sleep}
	f.reset()
	if err := e2.Run(context.Background(), "r1"); err != nil {
		t.Fatal(err)
	}
	if index(f.calls(), "pkgs w1") >= 0 {
		t.Fatalf("packages upgraded twice: %v", f.calls())
	}
}

func TestUnhealthyServersStopBeforeAnyChange(t *testing.T) {
	e, f, _ := setup(t, "s1")
	f.unhealthy = true
	if err := e.Run(context.Background(), "r1"); err == nil {
		t.Fatal("expected failure")
	}
	if len(f.calls()) != 1 {
		t.Fatalf("calls %v", f.calls())
	}
}

func TestSkipAndAbortRelease(t *testing.T) {
	e, f, st := setup(t, "w1", "w2")
	f.failOn = "pkgs w1"
	_ = e.Run(context.Background(), "r1")
	f.reset()
	if err := e.Skip(context.Background(), "r1"); err != nil {
		t.Fatal(err)
	}
	if index(f.calls(), "uncordon w1") < 0 || index(f.calls(), "maint-off w1") < 0 {
		t.Fatalf("skip did not release: %v", f.calls())
	}
	f.failOn = "pkgs w2"
	_ = e.Run(context.Background(), "r1")
	f.reset()
	if err := e.Abort(context.Background(), "r1"); err != nil {
		t.Fatal(err)
	}
	r, _ := st.Load("r1")
	if r.Status != StatusAborted || index(f.calls(), "uncordon w2") < 0 {
		t.Fatalf("abort: %v %v", r.Status, f.calls())
	}
	if err := e.Run(context.Background(), "r1"); err == nil {
		t.Fatal("an aborted rollout must not run")
	}
}

func TestRollbackFromRestorePoint(t *testing.T) {
	e, f, st := setup(t, "w1")
	f.failOn = "ready w1"
	_ = e.Run(context.Background(), "r1")
	f.reset()
	if err := e.Rollback(context.Background(), "r1", "w1", false); err != nil {
		t.Fatal(err)
	}
	if index(f.calls(), "undo-pkgs w1") < 0 || index(f.calls(), "uncordon w1") < 0 {
		t.Fatalf("log %v", f.calls())
	}
	r, _ := st.Load("r1")
	if !r.Nodes[0].RolledBack {
		t.Fatal("not marked rolled back")
	}
	if err := e.Rollback(context.Background(), "r1", "w1", false); err == nil {
		t.Fatal("second rollback should say nothing changed")
	}
}

func TestAutoRollbackOnlyWhenEnabled(t *testing.T) {
	e, f, _ := setup(t, "w1")
	e.AutoRollbackFailing = true
	f.failOn = "ready w1"
	_ = e.Run(context.Background(), "r1")
	if index(f.calls(), "undo-pkgs w1") < 0 {
		t.Fatalf("auto rollback missing: %v", f.calls())
	}
	e2, f2, _ := setup(t, "w1")
	f2.failOn = "ready w1"
	_ = e2.Run(context.Background(), "r1")
	if index(f2.calls(), "undo-pkgs w1") >= 0 {
		t.Fatal("auto rollback ran while disabled")
	}
}

func TestNoRestorePointAcceptedAndRollbackRefused(t *testing.T) {
	f := &fake{}
	st := &memStore{}
	e := &Engine{Cluster: f, Node: f, Maint: f, Store: st, Sleep: func(context.Context, time.Duration) {}}
	p := updateplan.Plan{Batches: []updateplan.Batch{{Steps: []updateplan.Step{{Node: "w1", Packages: true, NoRestorePoint: true}}}}}
	r, err := New("r2", "lab", p)
	if err != nil {
		t.Fatal(err)
	}
	_ = st.Save(r)
	if err := e.Run(context.Background(), "r2"); err != nil {
		t.Fatal(err)
	}
	if index(f.calls(), "save w1") >= 0 {
		t.Fatal("restore point saved although declined")
	}
	if err := e.Rollback(context.Background(), "r2", "w1", false); err == nil || !strings.Contains(err.Error(), "restore point") {
		t.Fatalf("err %v", err)
	}
}

func TestNewRefusesOpenAsksAndEmptyPlans(t *testing.T) {
	p := updateplan.Plan{Batches: []updateplan.Batch{{Steps: []updateplan.Step{{Node: "w1", NeedsAsk: []string{"reboot"}}}}}}
	if _, err := New("x", "c", p); !errors.Is(err, ErrNeedsAnswers) {
		t.Fatalf("err %v", err)
	}
	if _, err := New("x", "c", updateplan.Plan{}); err == nil {
		t.Fatal("empty plan accepted")
	}
}

func TestCancelledContextStopsWithoutChange(t *testing.T) {
	e, f, _ := setup(t, "w1")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := e.Run(ctx, "r1"); err == nil {
		t.Fatal("expected error")
	}
	if fmt.Sprint(f.calls()) != "[]" {
		t.Fatalf("calls %v", f.calls())
	}
}

func setupSteps(t *testing.T, steps ...updateplan.Step) (*Engine, *fake, *memStore) {
	t.Helper()
	f := &fake{entered: make(chan struct{}, 4)}
	st := &memStore{}
	e := &Engine{Cluster: f, Node: f, Maint: f, Store: st, Sleep: func(context.Context, time.Duration) {}}
	var batches []updateplan.Batch
	for _, s := range steps {
		batches = append(batches, updateplan.Batch{Steps: []updateplan.Step{s}})
	}
	r, err := New("r1", "lab", updateplan.Plan{Batches: batches})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Save(r); err != nil {
		t.Fatal(err)
	}
	return e, f, st
}

func hasCall(f *fake, call string) bool { return index(f.calls(), call) >= 0 }

// 1. A cancelled run must not start an automatic rollback.
func TestCancelDoesNotRollBackAutomatically(t *testing.T) {
	e, f, st := setupSteps(t, updateplan.Step{Node: "w1", Packages: true})
	e.AutoRollbackFailing = true
	f.blockOn = "pkgs w1"
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- e.Run(ctx, "r1") }()
	<-f.entered
	cancel()
	if err := <-done; err == nil {
		t.Fatal("expected an error")
	}
	if hasCall(f, "undo-pkgs w1") || hasCall(f, "uncordon w1") {
		t.Fatalf("a cancel changed the node: %v", f.calls())
	}
	r, _ := st.Load("r1")
	if r.Status != StatusPaused {
		t.Fatalf("status %s", r.Status)
	}
}

// Automatic rollback only follows the node's own health gate, not another failure.
func TestAutoRollbackNotForOtherFailures(t *testing.T) {
	e, f, _ := setupSteps(t, updateplan.Step{Node: "w1", Packages: true})
	e.AutoRollbackFailing = true
	f.failOn = "pkgs w1"
	_ = e.Run(context.Background(), "r1")
	if hasCall(f, "undo-pkgs w1") {
		t.Fatalf("rolled back after a package failure: %v", f.calls())
	}
}

// 2. Irreversible parts are never rolled back automatically and need a confirm.
func TestIrreversibleNeedsConfirm(t *testing.T) {
	e, f, st := setupSteps(t, updateplan.Step{Node: "w1", K3s: true, Irreversible: true})
	e.AutoRollbackFailing = true
	f.failOn = "ready w1"
	_ = e.Run(context.Background(), "r1")
	if hasCall(f, "undo-k3s w1") {
		t.Fatalf("auto rollback of an irreversible step: %v", f.calls())
	}
	if err := e.Rollback(context.Background(), "r1", "w1", false); !errors.Is(err, ErrNeedsConfirm) {
		t.Fatalf("err %v", err)
	}
	if hasCall(f, "undo-k3s w1") {
		t.Fatal("rolled back without a confirm")
	}
	if err := e.Rollback(context.Background(), "r1", "w1", true); err != nil {
		t.Fatal(err)
	}
	r, _ := st.Load("r1")
	if !r.Nodes[0].RolledBack || !hasCall(f, "undo-k3s w1") {
		t.Fatalf("confirmed rollback did not run: %v", f.calls())
	}
}

// 3. Changed and the in-flight step are saved before the node is touched, and an
// interrupted rollout comes back paused instead of repeating the step.
func TestInterruptedRolloutComesBackPaused(t *testing.T) {
	e, f, st := setupSteps(t, updateplan.Step{Node: "w1", Packages: true, Reboot: true})
	f.blockOn = "pkgs w1"
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- e.Run(ctx, "r1") }()
	<-f.entered
	// the saved state while the package step runs is what a crash would leave
	snap, _ := st.Load("r1")
	cancel()
	<-done
	if snap.Status != StatusRunning || !snap.Nodes[0].Changed || snap.Nodes[0].InFlight != "package upgrade" {
		t.Fatalf("saved state during the step: %+v", snap)
	}
	// a new process finds the snapshot
	st2 := &memStore{}
	_ = st2.Save(snap)
	f2 := &fake{entered: make(chan struct{}, 4)}
	e2 := &Engine{Cluster: f2, Node: f2, Maint: f2, Store: st2, Sleep: e.Sleep}
	err := e2.Run(context.Background(), "r1")
	if err == nil || !strings.Contains(err.Error(), "interrupted during package upgrade") {
		t.Fatalf("err %v", err)
	}
	if hasCall(f2, "pkgs w1") || hasCall(f2, "reboot w1") {
		t.Fatalf("an interrupted step was repeated silently: %v", f2.calls())
	}
	r, _ := st2.Load("r1")
	if r.Status != StatusPaused {
		t.Fatalf("status %s", r.Status)
	}
	// and a rollback is possible: the change is on record
	if err := e2.Rollback(context.Background(), "r1", "w1", false); err != nil {
		t.Fatalf("rollback after a crash: %v", err)
	}
}

// 4. A half-done rollback is recorded; a retry skips what finished.
func TestFailedRollbackIsRecorded(t *testing.T) {
	e, f, st := setupSteps(t, updateplan.Step{Node: "w1", Packages: true, K3s: true})
	f.failOn = "ready w1"
	_ = e.Run(context.Background(), "r1")
	f.reset()
	f.failOn = "undo-pkgs w1"
	if err := e.Rollback(context.Background(), "r1", "w1", false); err == nil {
		t.Fatal("expected a failure")
	}
	r, _ := st.Load("r1")
	n := r.Nodes[0]
	if n.RolledBack || n.RollbackErr == "" || !strings.Contains(strings.Join(n.RollbackDone, ","), "K3s") {
		t.Fatalf("state not recorded: %+v", n)
	}
	if hasCall(f, "uncordon w1") || hasCall(f, "maint-off w1") {
		t.Fatalf("a failed rollback released the node: %v", f.calls())
	}
	f.reset()
	if err := e.Rollback(context.Background(), "r1", "w1", false); err != nil {
		t.Fatal(err)
	}
	if hasCall(f, "undo-k3s w1") {
		t.Fatalf("a retry repeated a finished rollback step: %v", f.calls())
	}
	r, _ = st.Load("r1")
	if !r.Nodes[0].RolledBack || r.Nodes[0].RollbackErr != "" {
		t.Fatalf("state %+v", r.Nodes[0])
	}
}

// 5. Server health is asked again after a resume and before a rollback.
func TestHealthAskedAgainOnResumeAndRollback(t *testing.T) {
	e, f, _ := setupSteps(t, updateplan.Step{Node: "s1", Packages: true, Reboot: true})
	f.failOn = "pkgs s1"
	_ = e.Run(context.Background(), "r1")
	f.reset()
	f.unhealthy = true
	if err := e.Run(context.Background(), "r1"); err == nil {
		t.Fatal("a resume with unhealthy servers must stop")
	}
	for _, c := range f.calls() {
		if strings.HasPrefix(c, "pkgs") || strings.HasPrefix(c, "reboot") || strings.HasPrefix(c, "uncordon") {
			t.Fatalf("the resumed node was changed with unhealthy servers: %v", f.calls())
		}
	}
	f.reset()
	if err := e.Rollback(context.Background(), "r1", "s1", false); err == nil {
		t.Fatal("a rollback with unhealthy servers must stop")
	}
	if hasCall(f, "undo-pkgs s1") || hasCall(f, "drain s1") {
		t.Fatalf("rollback went ahead: %v", f.calls())
	}
	if index(f.calls(), "healthy? s1") < 0 {
		t.Fatalf("health must exclude the node under change: %v", f.calls())
	}
}

// 6. Abort cancels a run in progress instead of waiting behind it.
func TestAbortCancelsARunningRollout(t *testing.T) {
	e, f, st := setupSteps(t, updateplan.Step{Node: "w1", Packages: true})
	f.blockOn = "pkgs w1"
	done := make(chan error, 1)
	go func() { done <- e.Run(context.Background(), "r1") }()
	<-f.entered
	if err := e.Skip(context.Background(), "r1"); !errors.Is(err, ErrBusy) {
		t.Fatalf("skip during a run: %v", err)
	}
	if err := e.Rollback(context.Background(), "r1", "w1", false); !errors.Is(err, ErrBusy) {
		t.Fatalf("rollback during a run: %v", err)
	}
	aborted := make(chan error, 1)
	go func() { aborted <- e.Abort(context.Background(), "r1") }()
	select {
	case err := <-aborted:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("abort waited behind the run")
	}
	<-done
	r, _ := st.Load("r1")
	if r.Status != StatusAborted || !hasCall(f, "uncordon w1") || !hasCall(f, "maint-off w1") {
		t.Fatalf("status %s calls %v", r.Status, f.calls())
	}
}

// Run must not carry on with a node whose rollback failed or was interrupted.
func TestRunRefusesNodeWithUnfinishedRollback(t *testing.T) {
	e, f, st := setupSteps(t, updateplan.Step{Node: "w1", Packages: true, K3s: true})
	f.failOn = "ready w1"
	_ = e.Run(context.Background(), "r1")
	f.failOn = "undo-pkgs w1"
	_ = e.Rollback(context.Background(), "r1", "w1", false) // fails half way
	f.reset()
	err := e.Run(context.Background(), "r1")
	if err == nil || !strings.Contains(err.Error(), "rollback") {
		t.Fatalf("err %v", err)
	}
	if len(f.calls()) != 0 {
		t.Fatalf("a node with a failed rollback was touched: %v", f.calls())
	}
	// interrupted rollback: the saved mark alone is enough
	r, _ := st.Load("r1")
	r.Nodes[0].RollbackErr, r.Nodes[0].RollbackDone, r.Nodes[0].RollbackActive = "", nil, true
	_ = st.Save(r)
	if err := e.Run(context.Background(), "r1"); err == nil || len(f.calls()) != 0 {
		t.Fatalf("err %v calls %v", err, f.calls())
	}
	// the person can still skip it
	if err := e.Skip(context.Background(), "r1"); err != nil {
		t.Fatal(err)
	}
	if err := e.Run(context.Background(), "r1"); err != nil {
		t.Fatalf("after the skip the rollout finishes: %v", err)
	}
}

func TestPausedMessageSaysTheNodeStaysCordoned(t *testing.T) {
	e, f, st := setupSteps(t, updateplan.Step{Node: "w1", Packages: true})
	f.failOn = "pkgs w1"
	_ = e.Run(context.Background(), "r1")
	r, _ := st.Load("r1")
	if !strings.Contains(r.Message, "stays cordoned") {
		t.Fatalf("message %q", r.Message)
	}
}

func TestRolloutActive(t *testing.T) {
	st := &memStore{}
	e := &Engine{Store: st}
	ctx := context.Background()
	if a, k := e.RolloutActive(ctx, "none"); a || k {
		t.Fatalf("unknown rollout: active %v known %v", a, k)
	}
	for status, want := range map[Status]bool{StatusRunning: true, StatusPaused: true, StatusDone: false, StatusAborted: false} {
		if err := st.Save(&Rollout{ID: "r", Status: status}); err != nil {
			t.Fatal(err)
		}
		if a, k := e.RolloutActive(ctx, "r"); a != want || !k {
			t.Fatalf("%s: active %v known %v", status, a, k)
		}
	}
	// an aborted rollout is active while a changed node has not been rolled back
	if err := st.Save(&Rollout{ID: "r", Status: StatusAborted, Nodes: []NodeState{{Changed: true}}}); err != nil {
		t.Fatal(err)
	}
	if a, k := e.RolloutActive(ctx, "r"); !a || !k {
		t.Fatalf("aborted with a changed node: active %v known %v", a, k)
	}
	if err := st.Save(&Rollout{ID: "r", Status: StatusAborted, Nodes: []NodeState{{Changed: true, RolledBack: true}}}); err != nil {
		t.Fatal(err)
	}
	if a, _ := e.RolloutActive(ctx, "r"); a {
		t.Fatal("aborted and rolled back: not active")
	}
	// a record that cannot be read is not "gone": known stays false
	st.data["bad"] = []byte("{")
	if a, k := e.RolloutActive(ctx, "bad"); a || k {
		t.Fatalf("unreadable: active %v known %v", a, k)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, k := e.RolloutActive(cctx, "r"); k {
		t.Fatal("a cancelled call must not claim to know")
	}
}

// releaser is a Node that also lets go of what it keeps for a rollout.
type releaser struct {
	*fake
	err error
}

func (r releaser) ReleaseRestorePoints(_ context.Context, n string, rp *RestorePoint) error {
	if rp == nil {
		return errors.New("released a node that has no restore point")
	}
	if err := r.rec("release", n); err != nil {
		return err
	}
	return r.err
}

func TestPinsAreReleasedWhenTheRolloutEnds(t *testing.T) {
	// done: a changed node keeps its pin, so it can still be rolled back; the pin goes
	// when that rollback finishes
	e, f, st := setup(t, "w1", "s1")
	e.Node = releaser{fake: f}
	if err := e.Run(context.Background(), "r1"); err != nil {
		t.Fatal(err)
	}
	if index(f.calls(), "release w1") >= 0 || index(f.calls(), "release s1") >= 0 {
		t.Fatalf("a finished update lost its restore points: %v", f.calls())
	}
	done, _ := st.Load("r1")
	if done.Status != StatusDone || !done.KeepsRestorePoints() {
		t.Fatalf("%s keeps=%v", done.Status, done.KeepsRestorePoints())
	}
	if active, known := e.RolloutActive(context.Background(), "r1"); !active || !known {
		t.Fatal("a done rollout that holds restore points must count as active")
	}
	if err := e.Rollback(context.Background(), "r1", "w1", false); err != nil {
		t.Fatal(err)
	}
	if index(f.calls(), "release w1") < 0 || index(f.calls(), "release s1") >= 0 {
		t.Fatalf("only the rolled back node lets go: %v", f.calls())
	}
	// a release that fails does not fail the rollback, and is said
	e2, f2, st2 := setup(t, "w1")
	e2.Node = releaser{fake: f2, err: errors.New("agent gone")}
	if err := e2.Run(context.Background(), "r1"); err != nil {
		t.Fatal(err)
	}
	if err := e2.Rollback(context.Background(), "r1", "w1", false); err != nil {
		t.Fatal(err)
	}
	r2, _ := st2.Load("r1")
	if r2.Status != StatusDone || !strings.Contains(r2.Message, "stays pinned") {
		t.Fatalf("%s %q", r2.Status, r2.Message)
	}
	// a node whose restore point was let go of cannot be rolled back
	r2.Nodes[0].Released, r2.Nodes[0].RolledBack, r2.Nodes[0].Changed = true, false, true
	_ = st2.Save(r2)
	if err := e2.Rollback(context.Background(), "r1", "w1", false); err == nil {
		t.Fatal("a released node must refuse a rollback")
	}
	// aborted after a node was changed: its pin stays, because a rollback is still allowed
	e3, f3, st3 := setup(t, "w1", "s1")
	f3.failOn = "pkgs w1"
	e3.Node = releaser{fake: f3}
	if err := e3.Run(context.Background(), "r1"); err == nil {
		t.Fatal("expected a pause")
	}
	if index(f3.calls(), "release w1") >= 0 {
		t.Fatalf("released while paused: %v", f3.calls())
	}
	if err := e3.Abort(context.Background(), "r1"); err != nil {
		t.Fatal(err)
	}
	if index(f3.calls(), "release w1") >= 0 {
		t.Fatalf("a changed node lost its pin on abort: %v", f3.calls())
	}
	// its rollback after the abort finishes: now the pin is released
	if err := e3.Rollback(context.Background(), "r1", "w1", false); err != nil {
		t.Fatal(err)
	}
	if index(f3.calls(), "release w1") < 0 {
		t.Fatalf("pin kept after the rollback finished: %v", f3.calls())
	}
	_ = st3
	// aborted before anything was changed: the saved point is released at once
	e4, f4, _ := setup(t, "w1", "s1")
	f4.failOn = "maint-on w1"
	e4.Node = releaser{fake: f4}
	if err := e4.Run(context.Background(), "r1"); err == nil {
		t.Fatal("expected a pause")
	}
	if err := e4.Abort(context.Background(), "r1"); err != nil {
		t.Fatal(err)
	}
	if index(f4.calls(), "release w1") < 0 || index(f4.calls(), "release s1") >= 0 {
		t.Fatalf("calls %v", f4.calls())
	}
}

// A rollback that started and did not finish keeps its pin through an abort; the retry that finishes releases it.
func TestUnfinishedRollbackKeepsItsPinThroughAnAbort(t *testing.T) {
	e, f, _ := setup(t, "w1")
	f.failOn = "pkgs w1"
	e.Node = releaser{fake: f}
	if err := e.Run(context.Background(), "r1"); err == nil {
		t.Fatal("expected a pause")
	}
	f.failOn = "undo-pkgs w1"
	if err := e.Rollback(context.Background(), "r1", "w1", false); err == nil {
		t.Fatal("expected the rollback to fail")
	}
	if err := e.Abort(context.Background(), "r1"); err != nil {
		t.Fatal(err)
	}
	if index(f.calls(), "release w1") >= 0 {
		t.Fatalf("pin released with a rollback unfinished: %v", f.calls())
	}
	if err := e.Rollback(context.Background(), "r1", "w1", false); err != nil {
		t.Fatal(err)
	}
	if index(f.calls(), "release w1") < 0 {
		t.Fatalf("pin kept after the rollback finished: %v", f.calls())
	}
}

func TestPauseStopsAfterTheCurrentNodeAndResumeGoesOn(t *testing.T) {
	e, f, st := setup(t, "w1", "w2", "w3")
	if err := e.Pause("r1"); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("pausing a rollout that is not running: %v", err)
	}
	f.hook = func(call string) {
		if call == "pkgs w1" {
			if err := e.Pause("r1"); err != nil {
				t.Errorf("pause: %v", err)
			}
		}
	}
	if err := e.Run(context.Background(), "r1"); err != nil {
		t.Fatalf("a requested pause is not a failure: %v", err)
	}
	r, _ := st.Load("r1")
	if r.Status != StatusPaused || !strings.Contains(r.Message, "paused by a person after w1") || !strings.Contains(r.Message, "w2") {
		t.Fatalf("status %s message %q", r.Status, r.Message)
	}
	// the node it was on was finished, uncordoned and verified; the next one was not touched
	for _, c := range []string{"reboot w1", "uncordon w1", "maint-off w1"} {
		if !hasCall(f, c) {
			t.Fatalf("%q missing: %v", c, f.calls())
		}
	}
	for _, c := range f.calls() {
		if strings.HasSuffix(c, " w2") || strings.HasSuffix(c, " w3") {
			t.Fatalf("a node after the pause was touched: %v", f.calls())
		}
	}
	if e.PauseRequested() {
		t.Fatal("the request is used up")
	}
	f.hook = nil
	if err := e.Run(context.Background(), "r1"); err != nil {
		t.Fatal(err)
	}
	r, _ = st.Load("r1")
	if r.Status != StatusDone || !hasCall(f, "maint-off w3") {
		t.Fatalf("resume must finish the rollout, status %s calls %v", r.Status, f.calls())
	}
}

func TestPauseDuringTheLastNodeJustFinishes(t *testing.T) {
	e, f, st := setup(t, "w1")
	f.hook = func(call string) {
		if call == "pkgs w1" {
			_ = e.Pause("r1")
		}
	}
	if err := e.Run(context.Background(), "r1"); err != nil {
		t.Fatal(err)
	}
	if r, _ := st.Load("r1"); r.Status != StatusDone {
		t.Fatalf("nothing is left to pause before, status %s", r.Status)
	}
}

// bootFake is a node that knows its boot, as the real power adapter does.
type bootFake struct {
	*fake
	boot      string
	readErr   error
	crashNext bool // the next Reboot restarts the node, then the "controller" dies
	expected  string
}

func (b *bootFake) CurrentBoot(context.Context, string) (string, error) { return b.boot, b.readErr }
func (b *bootFake) ExpectNewBoot(_, before string)                      { b.expected = before }
func (b *bootFake) Reboot(ctx context.Context, n string) error {
	err := b.fake.Reboot(ctx, n)
	if b.crashNext {
		b.crashNext = false
		b.boot += "+" // the node did restart
		return errors.New("the controller stopped")
	}
	return err
}

func bootSetup(t *testing.T) (*Engine, *bootFake, *memStore) {
	e, f, st := setupSteps(t, updateplan.Step{Node: "w1", Packages: true, Reboot: true})
	b := &bootFake{fake: f, boot: "boot-1"}
	e.Node = b
	return e, b, st
}

func countCalls(f *fake, call string) int {
	n := 0
	for _, c := range f.calls() {
		if c == call {
			n++
		}
	}
	return n
}

func TestResumeDoesNotAskForASecondRestartOfANodeThatAlreadyRestarted(t *testing.T) {
	e, b, st := bootSetup(t)
	b.crashNext = true
	if err := e.Run(context.Background(), "r1"); err == nil {
		t.Fatal("the first run is cut short")
	}
	if r, _ := st.Load("r1"); r.Nodes[0].BootBefore != "boot-1" {
		t.Fatalf("the boot before the restart must be saved before it is asked for: %+v", r.Nodes[0])
	}
	if err := e.Run(context.Background(), "r1"); err != nil {
		t.Fatal(err)
	}
	if n := countCalls(b.fake, "reboot w1"); n != 1 {
		t.Fatalf("the node was asked to restart %d times", n)
	}
	if b.expected != "boot-1" || !hasCall(b.fake, "agent w1") {
		t.Fatalf("resume must wait for a boot other than boot-1, expected %q calls %v", b.expected, b.fake.calls())
	}
	r, _ := st.Load("r1")
	if r.Status != StatusDone || r.Nodes[0].BootBefore != "" {
		t.Fatalf("status %s node %+v", r.Status, r.Nodes[0])
	}
}

func TestResumeAsksAgainWhenTheNodeIsStillOnTheSameBoot(t *testing.T) {
	e, b, _ := bootSetup(t)
	b.failOn = "reboot w1" // the request never reached the node
	if err := e.Run(context.Background(), "r1"); err == nil {
		t.Fatal("expected a failure")
	}
	if err := e.Run(context.Background(), "r1"); err != nil {
		t.Fatal(err)
	}
	if n := countCalls(b.fake, "reboot w1"); n != 2 {
		t.Fatalf("a node that never restarted must be asked again, asked %d times", n)
	}
}

func TestNoRestartWhenTheBootCannotBeRead(t *testing.T) {
	e, b, st := bootSetup(t)
	b.readErr = errors.New("agent unreachable")
	if err := e.Run(context.Background(), "r1"); err == nil {
		t.Fatal("expected a pause")
	}
	if hasCall(b.fake, "reboot w1") {
		t.Fatal("a node whose boot is unknown must not be restarted")
	}
	if r, _ := st.Load("r1"); r.Status != StatusPaused {
		t.Fatalf("status %s", r.Status)
	}
}

func TestTheRestorePointHookRunsAfterThePointIsSavedAndBeforeTheNodeChanges(t *testing.T) {
	e, f, st := setup(t, "w1")
	var told []string
	e.OnRestorePointSaved = func(_ context.Context, id, node string) {
		r, _ := st.Load(id)
		told = append(told, node)
		if r.Nodes[0].Restore == nil || r.Nodes[0].Phase < PhaseRestorePoint || r.Nodes[0].Changed {
			t.Errorf("the hook must see the saved point and an unchanged node: %+v", r.Nodes[0])
		}
		f.rec("hook", node) //nolint:errcheck // the fake records only
	}
	if err := e.Run(context.Background(), "r1"); err != nil {
		t.Fatal(err)
	}
	c := f.calls()
	if len(told) != 1 || index(c, "hook w1") < 0 || index(c, "hook w1") > index(c, "pkgs w1") || index(c, "save w1") > index(c, "hook w1") {
		t.Fatalf("told %v, calls %v", told, c)
	}

	// no point saved because the first health check failed: the hook is not called
	e2, f2, _ := setup(t, "w1")
	f2.unhealthy = true
	called := false
	e2.OnRestorePointSaved = func(context.Context, string, string) { called = true }
	if err := e2.Run(context.Background(), "r1"); err == nil || called {
		t.Fatalf("err %v called %v", err, called)
	}
}
