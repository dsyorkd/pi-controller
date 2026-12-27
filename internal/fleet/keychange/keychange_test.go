package keychange

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/fleet/staged"
)

// group is the state every member shares.
type group struct {
	rec     *Record
	acks    map[string]staged.Ack
	members []string
	leader  string
	next    bool // the new key is shared
	current string
	blocked string
	made    int
}

// member is one member's own state: which keys it accepts and signs with.
type member struct {
	g        *group
	id       string
	accepts  bool
	uses     bool
	dropOld  bool
	failUse  error
	settled  int
	resealed int
	finished int
}

func (m *member) Self() string                            { return m.id }
func (m *member) IsLeader() bool                          { return m.g.leader == m.id }
func (m *member) Now() time.Time                          { return time.Unix(1000, 0) }
func (m *member) Members() ([]string, error)              { return m.g.members, nil }
func (m *member) Blocked() (string, error)                { return m.g.blocked, nil }
func (m *member) Ack(id string) (staged.Ack, bool, error) { a, ok := m.g.acks[id]; return a, ok, nil }
func (m *member) PutAck(a staged.Ack) error               { m.g.acks[m.id] = a; return nil }
func (m *member) Record() (Record, bool, error) {
	if m.g.rec == nil {
		return Record{}, false, nil
	}
	return *m.g.rec, true, nil
}

func (m *member) ClaimRecord(old *Record, next Record) error {
	if (old == nil) != (m.g.rec == nil) || (old != nil && old.Nonce != m.g.rec.Nonce || old != nil && old.Phase != m.g.rec.Phase) {
		return ErrStale
	}
	m.g.rec = &next
	return nil
}

func (m *member) DeleteRecord(old Record) error {
	if m.g.rec == nil || m.g.rec.Nonce != old.Nonce {
		return ErrStale
	}
	m.g.rec = nil
	return nil
}

func (m *member) Barrier() error { return nil }
func (m *member) Reseal() error  { m.resealed++; return nil }
func (m *member) Make() error    { m.g.next = true; m.g.made++; return nil }
func (m *member) Accept() error  { m.accepts = true; return nil }
func (m *member) Use(drop bool) error {
	if m.failUse != nil {
		return m.failUse
	}
	m.uses, m.dropOld = true, drop
	return nil
}
func (m *member) Finish() error {
	m.g.next, m.g.current = false, "new"
	m.finished++
	return nil
}
func (m *member) Settle() error {
	m.settled++
	m.accepts, m.uses = false, false
	if m.IsLeader() {
		m.g.next = false
	}
	return nil
}

func fleet(t *testing.T, ids ...string) (*group, map[string]*member, map[string]*Engine) {
	t.Helper()
	g := &group{acks: map[string]staged.Ack{}, members: ids, leader: ids[0], current: "old"}
	ms, es := map[string]*member{}, map[string]*Engine{}
	for _, id := range ids {
		ms[id] = &member{g: g, id: id}
		es[id] = New(ms[id])
	}
	return g, ms, es
}

func stepAll(t *testing.T, es map[string]*Engine, ids []string, rounds int) {
	t.Helper()
	for i := 0; i < rounds; i++ {
		for _, id := range ids {
			if err := es[id].Step(); err != nil {
				t.Fatalf("step %s: %v", id, err)
			}
		}
	}
}

func TestAChangeWalksEveryMemberThroughBothPhases(t *testing.T) {
	g, ms, es := fleet(t, "a", "b", "c")
	require.NoError(t, es["a"].Start(StartOptions{}))
	require.ErrorIs(t, es["a"].Start(StartOptions{}), ErrRunning)
	stepAll(t, es, []string{"b", "c"}, 1)
	require.Equal(t, PhasePrepare, g.rec.Phase, "moved on before the leader saw every member")
	for _, m := range ms {
		require.False(t, m.uses, "a member used the new key before the switch")
	}
	stepAll(t, es, []string{"a", "b", "c"}, 1)
	require.Equal(t, PhaseSwitch, g.rec.Phase)
	stepAll(t, es, []string{"b", "c"}, 1)
	for _, id := range []string{"b", "c"} {
		require.True(t, ms[id].uses, id)
		require.False(t, ms[id].dropOld, "%s: the old key must stay accepted until the end", id)
	}
	stepAll(t, es, []string{"a"}, 1)
	require.Nil(t, g.rec)
	require.Equal(t, "new", g.current)
	require.False(t, g.next)
	stepAll(t, es, []string{"a", "b", "c"}, 1)
	for id, m := range ms {
		require.False(t, m.accepts || m.uses, "%s kept keys after the end", id)
		require.NotZero(t, m.settled, id)
	}
}

func TestNowDropsTheOldKeyAtTheSwitch(t *testing.T) {
	_, ms, es := fleet(t, "a", "b")
	if err := es["a"].Start(StartOptions{Now: true}); err != nil {
		t.Fatal(err)
	}
	stepAll(t, es, []string{"a", "b"}, 3)
	if !ms["b"].dropOld {
		t.Fatal("the old key was kept although the change was started with Now")
	}
}

func TestAMemberThatHasNotAnsweredHoldsTheChangeAndWithoutReleasesIt(t *testing.T) {
	g, _, es := fleet(t, "a", "b", "c")
	if err := es["a"].Start(StartOptions{}); err != nil {
		t.Fatal(err)
	}
	stepAll(t, es, []string{"a", "b"}, 4)
	if g.rec == nil || g.rec.Phase != PhasePrepare {
		t.Fatal("went on without c")
	}
	st, err := es["a"].Status()
	if err != nil || len(st.Late) != 1 || st.Late[0] != "c" {
		t.Fatalf("status: %+v %v", st, err)
	}
	if err := es["b"].Without("c"); !errors.Is(err, ErrNotLeader) {
		t.Fatalf("without on a follower: %v", err)
	}
	if err := es["a"].Without("a"); err == nil {
		t.Fatal("the leader was left out of its own change")
	}
	if err := es["a"].Without("c"); err != nil {
		t.Fatal(err)
	}
	stepAll(t, es, []string{"a", "b"}, 5)
	if g.rec != nil || g.current != "new" {
		t.Fatalf("not finished after c was left out: %+v", g.rec)
	}
}

func TestAbortWorksOnlyBeforeTheSwitch(t *testing.T) {
	g, ms, es := fleet(t, "a", "b")
	if err := es["a"].Abort(); !errors.Is(err, ErrNoChange) {
		t.Fatalf("abort with none: %v", err)
	}
	if err := es["a"].Start(StartOptions{}); err != nil {
		t.Fatal(err)
	}
	stepAll(t, es, []string{"a", "b"}, 1)
	if err := es["a"].Abort(); err != nil {
		t.Fatal(err)
	}
	if g.rec != nil || g.next || g.current != "old" {
		t.Fatalf("abort left state: %+v next=%v", g.rec, g.next)
	}
	stepAll(t, es, []string{"b"}, 1)
	if ms["b"].accepts {
		t.Fatal("b still accepts the abandoned key")
	}
	if err := es["a"].Start(StartOptions{}); err != nil {
		t.Fatal(err)
	}
	stepAll(t, es, []string{"a", "b"}, 2)
	if g.rec.Phase != PhaseSwitch {
		t.Fatalf("phase %s", g.rec.Phase)
	}
	if err := es["a"].Abort(); !errors.Is(err, ErrTooLate) {
		t.Fatalf("abort after the switch: %v", err)
	}
}

func TestAChangeDoesNotStartWhileBlockedOrOnAFollower(t *testing.T) {
	g, _, es := fleet(t, "a", "b")
	g.blocked = "a node was removed as compromised and the fleet secret has not been changed since"
	if err := es["a"].Start(StartOptions{}); err == nil || g.made != 0 || g.rec != nil {
		t.Fatalf("started while blocked: %v", err)
	}
	g.blocked = ""
	if err := es["b"].Start(StartOptions{}); !errors.Is(err, ErrNotLeader) {
		t.Fatalf("start on a follower: %v", err)
	}
}

func TestAMemberThatCannotSwitchHoldsTheChangeAndIsRetried(t *testing.T) {
	g, ms, es := fleet(t, "a", "b")
	if err := es["a"].Start(StartOptions{}); err != nil {
		t.Fatal(err)
	}
	stepAll(t, es, []string{"a", "b", "a"}, 1)
	if g.rec.Phase != PhaseSwitch {
		t.Fatalf("phase %s", g.rec.Phase)
	}
	ms["b"].failUse = errors.New("disk full")
	if err := es["b"].Step(); err == nil {
		t.Fatal("the failure was swallowed")
	}
	stepAll(t, es, []string{"a"}, 3)
	if g.rec == nil {
		t.Fatal("finished without b")
	}
	ms["b"].failUse = nil
	stepAll(t, es, []string{"b", "a"}, 2)
	if g.rec != nil {
		t.Fatal("did not finish after b recovered")
	}
}

func TestAnAcknowledgementOfAnEarlierAttemptCountsForNothing(t *testing.T) {
	g, _, es := fleet(t, "a", "b")
	g.acks["b"] = staged.Ack{Nonce: "old-attempt", Level: LevelSwitched}
	if err := es["a"].Start(StartOptions{}); err != nil {
		t.Fatal(err)
	}
	stepAll(t, es, []string{"a"}, 2)
	if g.rec.Phase != PhasePrepare {
		t.Fatal("an old attempt's acknowledgement was counted")
	}
}

func TestTheLeaderCatchesUpBeforeItLooksAtWhatBlocksAChange(t *testing.T) {
	g, ms, _ := fleet(t, "a", "b")
	order := &orderEnv{member: ms["a"]}
	require.NoError(t, New(order).Start(StartOptions{}))
	require.Equal(t, []string{"barrier", "blocked"}, order.calls[:2], "the barrier comes before the check")
	require.NotNil(t, g.rec)
}

type orderEnv struct {
	*member
	calls []string
}

func (o *orderEnv) Barrier() error           { o.calls = append(o.calls, "barrier"); return nil }
func (o *orderEnv) Blocked() (string, error) { o.calls = append(o.calls, "blocked"); return "", nil }

func TestAKeyThatProtectsStoredValuesIsSealedAgainBeforeTheOldOneIsDropped(t *testing.T) {
	g, ms, es := fleet(t, "a", "b")
	for id := range es {
		es[id] = NewWith(ms[id], Options{Reseal: true})
	}
	require.NoError(t, es["a"].Start(StartOptions{}))
	var phases []Phase
	for i := 0; i < 12 && g.rec != nil; i++ {
		stepAll(t, es, []string{"a", "b"}, 1)
		if g.rec != nil && (len(phases) == 0 || phases[len(phases)-1] != g.rec.Phase) {
			phases = append(phases, g.rec.Phase)
		}
		if g.rec != nil && g.rec.Phase != PhaseReseal {
			require.Zero(t, ms["a"].resealed+ms["b"].resealed, "no member seals again before every member has switched")
		}
	}
	require.Nil(t, g.rec)
	require.Equal(t, []Phase{PhasePrepare, PhaseSwitch, PhaseReseal}, phases)
	require.Equal(t, "new", g.current)
	require.NotZero(t, ms["a"].resealed)
	require.NotZero(t, ms["b"].resealed)
	require.ErrorIs(t, es["a"].Abort(), ErrNoChange)
}

func TestAnAbortAfterTheSwitchIsRefusedAlsoInTheResealPhase(t *testing.T) {
	g, ms, es := fleet(t, "a", "b")
	for id := range es {
		es[id] = NewWith(ms[id], Options{Reseal: true})
	}
	require.NoError(t, es["a"].Start(StartOptions{}))
	for g.rec == nil || g.rec.Phase != PhaseReseal {
		stepAll(t, es, []string{"a", "b"}, 1)
	}
	require.ErrorIs(t, es["a"].Abort(), ErrTooLate)
}
