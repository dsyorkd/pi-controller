package services

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/ca"
)

func TestCAServiceApprovalFlow(t *testing.T) {
	_, db := newUnifiFixture(t)
	svc := NewCAService(db, t.TempDir())

	assert.False(t, svc.Ready())
	_, err := svc.Requests()
	require.NoError(t, err)
	_, err = svc.Submit([]byte("x"), "a", []string{"a.lan"}, nil, ca.UsageServer)
	assert.True(t, IsNotFound(err), "no CA yet")

	root, err := svc.Init("")
	require.NoError(t, err)
	assert.True(t, svc.Ready())

	key, err := ca.NewKey()
	require.NoError(t, err)
	csr, err := ca.NewCSR(key, "pi-03")
	require.NoError(t, err)

	r, err := svc.Submit(csr, "pi-03 UI", []string{"pi-03.fleet.lan"}, []string{"192.168.4.12"}, ca.UsageServer)
	require.NoError(t, err)
	assert.Equal(t, ca.StatePending, r.State)

	_, err = svc.Submit(csr, "bad", nil, nil, ca.UsageServer)
	assert.True(t, IsInvalidInput(err))

	got, err := svc.Request(r.ID)
	require.NoError(t, err)
	assert.Equal(t, "pi-03 UI", got.Label)
	assert.NotEmpty(t, got.CSR, "CSR survives storage")

	done, err := svc.Approve(r.ID, "1", 24*time.Hour)
	require.NoError(t, err)
	assert.Equal(t, ca.StateApproved, done.State)
	assert.Contains(t, done.Cert, "BEGIN CERTIFICATE")

	_, err = svc.Approve(r.ID, "1", 0)
	assert.True(t, IsInvalidInput(err), "already decided")

	r2, err := svc.Submit(csr, "other", []string{"o.lan"}, nil, ca.UsageBoth)
	require.NoError(t, err)
	d, err := svc.Deny(r2.ID, "1", "not mine")
	require.NoError(t, err)
	assert.Equal(t, ca.StateDenied, d.State)

	list, err := svc.Requests()
	require.NoError(t, err)
	require.Len(t, list, 2)
	assert.Equal(t, r2.ID, list[0].ID, "newest first")

	_, err = svc.Request("nope")
	assert.True(t, IsNotFound(err))

	// A second service over the same directory loads the same CA.
	again, err := NewCAService(db, svc.dir[:len(svc.dir)-3]).Get()
	require.NoError(t, err)
	assert.Equal(t, root.Fingerprint(), again.Fingerprint())
}

func TestCASharedRootAdoptedByAnotherNode(t *testing.T) {
	_, db := newUnifiFixture(t) // one database stands in for two replicated ones
	secret := []byte("fleet-secret-0123456789")
	a := NewCAService(db, t.TempDir())
	a.SetSealingSecret(secret)
	rootA, err := a.Init("")
	require.NoError(t, err)

	b := NewCAService(db, t.TempDir())
	assert.False(t, b.Ready(), "without the fleet secret the shared root is not usable")
	b.SetSealingSecret(secret)
	assert.True(t, b.Ready())
	rootB, err := b.Init("")
	require.NoError(t, err)
	assert.Equal(t, rootA.Fingerprint(), rootB.Fingerprint(), "the second node adopts the root, it does not make its own")

	// The shared setting holds only the sealed blob, not a readable key.
	var row struct{ Value string }
	require.NoError(t, db.DB().Raw("select value from settings where key = 'ca.root'").Scan(&row).Error)
	assert.NotContains(t, row.Value, "PRIVATE KEY")

	c := NewCAService(db, t.TempDir())
	c.SetSealingSecret([]byte("a-different-secret-0123"))
	_, err = c.Init("")
	assert.Error(t, err, "a node with another secret cannot open the CA")
}

// A root sealed by the earlier code (under the raw secret) still opens after an
// upgrade, and is sealed again under the new secret.
func TestCARootSealedByEarlierCodeOpensAndIsSealedAgain(t *testing.T) {
	_, db := newUnifiFixture(t)
	oldSecret := []byte("fleet-secret-0123456789\n")
	newSecret := []byte("derived-new-secret-0123456789")

	before := NewCAService(db, t.TempDir())
	before.SetSealingSecret(oldSecret)
	root, err := before.Init("")
	require.NoError(t, err)

	after := NewCAService(db, t.TempDir())
	after.SetSealingSecret(newSecret, oldSecret)
	got, err := after.Init("")
	require.NoError(t, err)
	assert.Equal(t, root.Fingerprint(), got.Fingerprint())

	// Sealed again: a node that only has the new secret can open it now.
	only := NewCAService(db, t.TempDir())
	only.SetSealingSecret(newSecret)
	again, err := only.Init("")
	require.NoError(t, err)
	assert.Equal(t, root.Fingerprint(), again.Fingerprint())
}

func TestAFailedResealIsReported(t *testing.T) {
	_, db := newUnifiFixture(t)
	oldSecret := []byte("fleet-secret-0123456789\n")
	newSecret := []byte("derived-new-secret-0123456789")
	before := NewCAService(db, t.TempDir())
	before.SetSealingSecret(oldSecret)
	_, err := before.Init("")
	require.NoError(t, err)

	after := NewCAService(db, t.TempDir())
	var got error
	after.SetWarn(func(_ string, err error) { got = err })
	after.SetSealingSecret(newSecret, oldSecret)
	require.NoError(t, db.DB().Exec("drop table settings").Error)
	after.resealRoot(mustRoot(t))
	assert.Error(t, got)
}

func mustRoot(t *testing.T) *ca.CA {
	t.Helper()
	c, err := ca.New(t.TempDir(), "test")
	require.NoError(t, err)
	return c
}

func TestOnlyOneNodeDecidesARequestAtATime(t *testing.T) {
	_, db := newUnifiFixture(t)
	svc := NewCAService(db, t.TempDir())
	repl := raftOn(t, db)
	svc.SetReplicator(repl)
	_, err := svc.Init("")
	require.NoError(t, err)
	key, err := ca.NewKey()
	require.NoError(t, err)
	csr, err := ca.NewCSR(key, "pi-03")
	require.NoError(t, err)
	r, err := svc.Submit(csr, "pi-03", []string{"pi-03.fleet.lan"}, nil, ca.UsageServer)
	require.NoError(t, err)

	// Another node holds the decision lease: this one must not decide.
	require.NoError(t, claimLease(repl, caDecidePrefix+r.ID, "other-node", time.Minute))
	_, err = svc.Approve(r.ID, "1", time.Hour)
	assert.True(t, errors.Is(err, ErrConflict), "got %v", err)
	_, err = svc.Deny(r.ID, "1", "no")
	assert.True(t, errors.Is(err, ErrConflict), "got %v", err)
	got, err := svc.Request(r.ID)
	require.NoError(t, err)
	assert.Equal(t, ca.StatePending, got.State, "nothing was decided")

	// Once the other node lets go, this one can decide, and gives the lease up.
	require.NoError(t, claimLease(repl, caDecidePrefix+r.ID, "other-node", 0))
	done, err := svc.Approve(r.ID, "1", time.Hour)
	require.NoError(t, err)
	assert.Equal(t, ca.StateApproved, done.State)
	assert.NoError(t, claimLease(repl, caDecidePrefix+r.ID, "other-node", time.Minute), "the lease was released")
}

func TestOldDecidedRequestsArePurged(t *testing.T) {
	_, db := newUnifiFixture(t)
	svc := NewCAService(db, t.TempDir())
	_, err := svc.Init("")
	require.NoError(t, err)
	key, err := ca.NewKey()
	require.NoError(t, err)
	csr, err := ca.NewCSR(key, "pi-03")
	require.NoError(t, err)
	submit := func() *ca.Request {
		r, err := svc.Submit(csr, "n", []string{"n.fleet.lan"}, nil, ca.UsageServer)
		require.NoError(t, err)
		return r
	}
	oldDone, pendingOld, fresh := submit(), submit(), submit()
	_, err = svc.Deny(oldDone.ID, "1", "no")
	require.NoError(t, err)
	_, err = svc.Deny(fresh.ID, "1", "no")
	require.NoError(t, err)

	// Age the first decision and the pending one past the keep time.
	for _, id := range []string{oldDone.ID, pendingOld.ID} {
		r, err := caStore{svc}.Get(id)
		require.NoError(t, err)
		r.CreatedAt = time.Now().Add(-2 * caRequestKeep)
		if r.State != ca.StatePending {
			r.DecidedAt = time.Now().Add(-2 * caRequestKeep)
		}
		require.NoError(t, caStore{svc}.Put(r))
	}
	submit() // purging runs on a new request
	_, err = svc.Request(oldDone.ID)
	assert.True(t, IsNotFound(err), "an old decided request is gone")
	_, err = svc.Request(pendingOld.ID)
	assert.NoError(t, err, "a pending request is never purged")
	_, err = svc.Request(fresh.ID)
	assert.NoError(t, err, "a recent decision is kept")
}
