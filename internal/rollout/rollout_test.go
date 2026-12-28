package rollout

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/dsyorkd/pi-controller/internal/updateplan"
)

type memStore struct{ data map[string][]byte }

func (m *memStore) Save(r *Rollout) error {
	b, err := json.Marshal(r)
	if m.data == nil {
		m.data = map[string][]byte{}
	}
	m.data[r.ID] = b
	return err
}

func (m *memStore) Load(id string) (*Rollout, error) {
	var r Rollout
	return &r, json.Unmarshal(m.data[id], &r)
}

// fake implements Cluster, Node and Maintenance and records every call.
type fake struct {
	log       []string
	failOn    string // "<call> <node>" that fails once
	unhealthy bool
}

func (f *fake) rec(call, node string) error {
	f.log = append(f.log, call+" "+node)
	if f.failOn == call+" "+node {
		f.failOn = ""
		return errors.New("boom")
	}
	return nil
}
func (f *fake) Cordon(_ context.Context, n string) error   { return f.rec("cordon", n) }
func (f *fake) Uncordon(_ context.Context, n string) error { return f.rec("uncordon", n) }
func (f *fake) Drain(_ context.Context, n string) error    { return f.rec("drain", n) }
func (f *fake) WaitReady(_ context.Context, n string) error {
	return f.rec("ready", n)
}
func (f *fake) ServersHealthy(context.Context) error {
	f.log = append(f.log, "healthy?")
	if f.unhealthy {
		return errors.New("etcd member down")
	}
	return nil
}
func (f *fake) SaveRestorePoint(_ context.Context, n, _ string, _ updateplan.Step) (*RestorePoint, error) {
	return &RestorePoint{Ref: "rp-" + n, Packages: []string{"curl 1->2"}}, f.rec("save", n)
}
func (f *fake) UpgradePackages(_ context.Context, n string) error { return f.rec("pkgs", n) }
func (f *fake) UpgradeK3s(_ context.Context, n string) error      { return f.rec("k3s", n) }
func (f *fake) Reboot(_ context.Context, n string) error          { return f.rec("reboot", n) }
func (f *fake) WaitAgent(_ context.Context, n string) error       { return f.rec("agent", n) }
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
	r, err := New("r1", "lab", updateplan.Plan{Batches: batches}, nil)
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
		i := index(f.log, w)
		if i <= last {
			t.Fatalf("%q out of order in %v", w, f.log)
		}
		last = i
	}
	if index(f.log, "maint-off w1") > index(f.log, "save s1") {
		t.Fatal("second node started before the first finished")
	}
}

func TestRestorePointFirst(t *testing.T) {
	e, f, _ := setup(t, "w1")
	f.failOn = "save w1"
	if err := e.Run(context.Background(), "r1"); err == nil {
		t.Fatal("expected failure")
	}
	for _, c := range f.log {
		if strings.HasPrefix(c, "pkgs") || strings.HasPrefix(c, "reboot") || strings.HasPrefix(c, "cordon") {
			t.Fatalf("node changed without a restore point: %v", f.log)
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
	for _, c := range f.log {
		if strings.HasSuffix(c, " w2") {
			t.Fatalf("second node touched after a failure: %v", f.log)
		}
	}
	if index(f.log, "uncordon w1") >= 0 || index(f.log, "maint-off w1") >= 0 {
		t.Fatal("failed node must stay cordoned and in upgrade mode")
	}
	f.log = nil
	if err := e.Run(context.Background(), "r1"); err != nil {
		t.Fatal(err)
	}
	if index(f.log, "save w1") >= 0 || index(f.log, "drain w1") >= 0 {
		t.Fatalf("resume repeated finished steps: %v", f.log)
	}
	if index(f.log, "pkgs w1") < 0 || index(f.log, "maint-off w2") < 0 {
		t.Fatalf("resume incomplete: %v", f.log)
	}
}

func TestResumeAfterRestartFromStore(t *testing.T) {
	e, f, st := setup(t, "w1")
	f.failOn = "reboot w1"
	_ = e.Run(context.Background(), "r1")
	e2 := &Engine{Cluster: f, Node: f, Maint: f, Store: st, Sleep: e.Sleep}
	f.log = nil
	if err := e2.Run(context.Background(), "r1"); err != nil {
		t.Fatal(err)
	}
	if index(f.log, "pkgs w1") >= 0 {
		t.Fatalf("packages upgraded twice: %v", f.log)
	}
}

func TestUnhealthyServersStopBeforeAnyChange(t *testing.T) {
	e, f, _ := setup(t, "s1")
	f.unhealthy = true
	if err := e.Run(context.Background(), "r1"); err == nil {
		t.Fatal("expected failure")
	}
	if len(f.log) != 1 {
		t.Fatalf("calls %v", f.log)
	}
}

func TestSkipAndAbortRelease(t *testing.T) {
	e, f, st := setup(t, "w1", "w2")
	f.failOn = "pkgs w1"
	_ = e.Run(context.Background(), "r1")
	f.log = nil
	if err := e.Skip(context.Background(), "r1"); err != nil {
		t.Fatal(err)
	}
	if index(f.log, "uncordon w1") < 0 || index(f.log, "maint-off w1") < 0 {
		t.Fatalf("skip did not release: %v", f.log)
	}
	f.failOn = "pkgs w2"
	_ = e.Run(context.Background(), "r1")
	f.log = nil
	if err := e.Abort(context.Background(), "r1"); err != nil {
		t.Fatal(err)
	}
	r, _ := st.Load("r1")
	if r.Status != StatusAborted || index(f.log, "uncordon w2") < 0 {
		t.Fatalf("abort: %v %v", r.Status, f.log)
	}
	if err := e.Run(context.Background(), "r1"); err == nil {
		t.Fatal("an aborted rollout must not run")
	}
}

func TestRollbackFromRestorePoint(t *testing.T) {
	e, f, st := setup(t, "w1")
	f.failOn = "ready w1"
	_ = e.Run(context.Background(), "r1")
	f.log = nil
	if err := e.Rollback(context.Background(), "r1", "w1"); err != nil {
		t.Fatal(err)
	}
	if index(f.log, "undo-pkgs w1") < 0 || index(f.log, "uncordon w1") < 0 {
		t.Fatalf("log %v", f.log)
	}
	r, _ := st.Load("r1")
	if !r.Nodes[0].RolledBack {
		t.Fatal("not marked rolled back")
	}
	if err := e.Rollback(context.Background(), "r1", "w1"); err == nil {
		t.Fatal("second rollback should say nothing changed")
	}
}

func TestAutoRollbackOnlyWhenEnabled(t *testing.T) {
	e, f, _ := setup(t, "w1")
	e.AutoRollbackFailing = true
	f.failOn = "ready w1"
	_ = e.Run(context.Background(), "r1")
	if index(f.log, "undo-pkgs w1") < 0 {
		t.Fatalf("auto rollback missing: %v", f.log)
	}
	e2, f2, _ := setup(t, "w1")
	f2.failOn = "ready w1"
	_ = e2.Run(context.Background(), "r1")
	if index(f2.log, "undo-pkgs w1") >= 0 {
		t.Fatal("auto rollback ran while disabled")
	}
}

func TestNoRestorePointAcceptedAndRollbackRefused(t *testing.T) {
	f := &fake{}
	st := &memStore{}
	e := &Engine{Cluster: f, Node: f, Maint: f, Store: st, Sleep: func(context.Context, time.Duration) {}}
	p := updateplan.Plan{Batches: []updateplan.Batch{{Steps: []updateplan.Step{{Node: "w1", Packages: true}}}}}
	r, err := New("r2", "lab", p, map[string]bool{"w1": true})
	if err != nil {
		t.Fatal(err)
	}
	_ = st.Save(r)
	if err := e.Run(context.Background(), "r2"); err != nil {
		t.Fatal(err)
	}
	if index(f.log, "save w1") >= 0 {
		t.Fatal("restore point saved although declined")
	}
	if err := e.Rollback(context.Background(), "r2", "w1"); err == nil || !strings.Contains(err.Error(), "restore point") {
		t.Fatalf("err %v", err)
	}
}

func TestNewRefusesOpenAsksAndEmptyPlans(t *testing.T) {
	p := updateplan.Plan{Batches: []updateplan.Batch{{Steps: []updateplan.Step{{Node: "w1", NeedsAsk: []string{"reboot"}}}}}}
	if _, err := New("x", "c", p, nil); !errors.Is(err, ErrNeedsAnswers) {
		t.Fatalf("err %v", err)
	}
	if _, err := New("x", "c", updateplan.Plan{}, nil); err == nil {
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
	if fmt.Sprint(f.log) != "[]" {
		t.Fatalf("calls %v", f.log)
	}
}
