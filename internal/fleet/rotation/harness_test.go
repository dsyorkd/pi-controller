package rotation

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/ca"
	"github.com/dsyorkd/pi-controller/internal/fleetsecret"
)

var errCrash = errors.New("crash injected")

// world is what the members share: the record, the acknowledgements, the certificate list and the member keys.
type world struct {
	mu       sync.Mutex
	rec      *Record
	acks     map[string]Ack
	certs    map[string]bool
	keys     map[string][]byte
	revoked  []string
	now      time.Time
	leader   string
	ops      int // mutating calls so far, across every member
	crashAt  int // the op that crashes (1-based), 0 for none
	crashAft bool
	crashed  bool
	resealed int
}

// member is one member's own state: what survives a restart is ks and the key file.
type member struct {
	w         *world
	id        string
	key       *ca.HolderKey
	ks        *fleetsecret.Keyset // the keyset file
	applied   *fleetsecret.Keyset // what the keyrings hold
	learned   bool                // has heard of the revocations
	snapshots int
	online    bool
	eng       *Engine
}

const oldSecret = "an-old-fleet-secret-for-the-tests"

func newWorld(t *testing.T, ids ...string) (*world, map[string]*member) {
	t.Helper()
	w := &world{acks: map[string]Ack{}, certs: map[string]bool{}, keys: map[string][]byte{}, now: time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC), leader: ids[0]}
	ms := map[string]*member{}
	for _, id := range ids {
		k, err := ca.LoadOrCreateHolderKey(t.TempDir())
		require.NoError(t, err)
		ks := &fleetsecret.Keyset{Gens: []fleetsecret.Generation{{N: 0, Secret: []byte(oldSecret)}}}
		m := &member{w: w, id: id, key: k, ks: ks, applied: ks, online: true}
		m.restart()
		ms[id] = m
		w.certs[id] = true
		w.keys[id] = k.Public()
	}
	return w, ms
}

// restart is what a crash does: the engine and the keyrings are gone, the files stay.
func (m *member) restart() {
	m.applied = m.ks
	m.eng = New(&env{m: m})
}

// env is the Env of one member. Every call that changes something can crash, before it happens or after.
type env struct{ m *member }

func (e *env) op() (crashAfter bool, err error) {
	w := e.m.w
	w.ops++
	if w.crashAt != 0 && w.ops == w.crashAt && !w.crashed {
		w.crashed = true
		if !w.crashAft {
			return false, errCrash
		}
		return true, nil
	}
	return false, nil
}

// do runs a change, with the crash before it or after it.
func (e *env) do(f func() error) error {
	after, err := e.op()
	if err != nil {
		return err
	}
	if err := f(); err != nil {
		return err
	}
	if after {
		return errCrash
	}
	return nil
}

func (e *env) Self() string   { return e.m.id }
func (e *env) IsLeader() bool { return e.m.w.leader == e.m.id }
func (e *env) Now() time.Time { return e.m.w.now }
func (e *env) Record() (Record, bool, error) {
	if e.m.w.rec == nil {
		return Record{}, false, nil
	}
	return clone(*e.m.w.rec), true, nil
}

func clone(r Record) Record {
	out := r
	out.Members = append([]string(nil), r.Members...)
	out.Revoke = append([]string(nil), r.Revoke...)
	out.Wraps = map[string][]byte{}
	for k, v := range r.Wraps {
		out.Wraps[k] = append([]byte(nil), v...)
	}
	return out
}

func same(a *Record, b Record) bool {
	return a != nil && a.Epoch == b.Epoch && a.Nonce == b.Nonce && a.Phase == b.Phase
}

func (e *env) ClaimRecord(old *Record, next Record) error {
	return e.do(func() error {
		cur := e.m.w.rec
		switch {
		case old == nil && cur != nil, old != nil && !same(cur, *old):
			return ErrStale
		}
		c := clone(next)
		e.m.w.rec = &c
		return nil
	})
}

func (e *env) DeleteRecord(old Record) error {
	return e.do(func() error {
		if !same(e.m.w.rec, old) {
			return ErrStale
		}
		e.m.w.rec = nil
		return nil
	})
}

func (e *env) Ack(id string) (Ack, bool, error) { a, ok := e.m.w.acks[id]; return a, ok, nil }
func (e *env) PutAck(a Ack) error {
	return e.do(func() error { e.m.w.acks[e.m.id] = a; return nil })
}

func (e *env) Certificates() ([]string, error) {
	var out []string
	for id, ok := range e.m.w.certs {
		if ok {
			out = append(out, id)
		}
	}
	return out, nil
}
func (e *env) MemberKey(id string) ([]byte, bool, error) { k, ok := e.m.w.keys[id]; return k, ok, nil }
func (e *env) Revoke(ids []string) error {
	return e.do(func() error {
		for _, id := range ids {
			e.m.w.certs[id] = false
		}
		e.m.w.revoked = append(e.m.w.revoked, ids...)
		return nil
	})
}
func (e *env) RevocationInForce(ids []string) (bool, error) { return e.m.learned, nil }

func (e *env) Keyset() (*fleetsecret.Keyset, error) { return e.m.ks, nil }
func (e *env) SaveKeyset(ks *fleetsecret.Keyset) error {
	return e.do(func() error { e.m.ks = ks; return nil })
}
func (e *env) Apply(ks *fleetsecret.Keyset) error {
	return e.do(func() error { e.m.applied = ks; return nil })
}
func (e *env) Reseal() error {
	return e.do(func() error { e.m.w.resealed++; return nil })
}
func (e *env) Snapshot() error {
	return e.do(func() error { e.m.snapshots++; return nil })
}

func wrapContext(epoch int, id string) []byte {
	return []byte(fmt.Sprintf("fleet-secret-wrap|%d|%s", epoch, id))
}

func (e *env) Wrap(pub []byte, epoch int, id string, secret []byte) ([]byte, error) {
	return ca.SealToPublic(pub, wrapContext(epoch, id), secret)
}
func (e *env) Unwrap(epoch int, blob []byte) ([]byte, error) {
	return e.m.key.OpenSealed(wrapContext(epoch, e.m.id), blob)
}

// round steps every online member once, in order, and returns the first error.
func round(ms map[string]*member, order []string) error {
	for _, id := range order {
		m := ms[id]
		if !m.online {
			continue
		}
		if err := m.eng.Step(); err != nil {
			return err
		}
	}
	return nil
}

// run steps until no change is running or the limit is hit. A crash restarts the member that hit it.
func run(t *testing.T, w *world, ms map[string]*member, order []string, limit int, each func()) {
	t.Helper()
	for i := 0; i < limit; i++ {
		for _, id := range order {
			m := ms[id]
			if !m.online {
				continue
			}
			if err := m.eng.Step(); err != nil {
				require.ErrorIs(t, err, errCrash)
				m.restart()
			}
			if each != nil {
				each()
			}
		}
		if w.rec == nil {
			return
		}
	}
	t.Fatalf("the change did not finish in %d rounds (phase %v)", limit, w.rec)
}
