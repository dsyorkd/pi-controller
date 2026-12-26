package rotation

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var order = []string{"pi-a", "pi-b", "pi-c"}

// safe is the property the phases exist for: nobody seals with a new generation before every listed member holds it,
// and nobody has dropped the old one before every listed member has the new one in use.
func safe(t *testing.T, w *world, ms map[string]*member) func() {
	return func() {
		if w.rec == nil || w.rec.Phase == PhaseRevoke {
			return
		}
		for _, m := range ms {
			if m.ks.Current().N != w.rec.Epoch {
				continue
			}
			if id := firstWithout(w.rec, ms); id != "" {
				t.Fatalf("%s seals with generation %d before %s holds it", m.id, w.rec.Epoch, id)
			}
		}
	}
}

// firstWithout names a listed member that does not hold the record's generation yet, or "".
func firstWithout(rec *Record, ms map[string]*member) string {
	for _, id := range rec.Members {
		if !ms[id].ks.Has(rec.Epoch) {
			return id
		}
	}
	return ""
}

func finished(t *testing.T, w *world, ms map[string]*member, ids ...string) {
	t.Helper()
	require.Nil(t, w.rec, "the record is gone")
	var keyID string
	for _, id := range ids {
		m := ms[id]
		require.Len(t, m.ks.Gens, 1, "%s keeps only the new generation", id)
		require.Equal(t, 1, m.ks.Current().N)
		require.Equal(t, m.ks.Gens, m.applied.Gens, "%s: the keyrings follow the file", id)
		if keyID == "" {
			keyID = m.ks.Current().ID()
		}
		require.Equal(t, keyID, m.ks.Current().ID(), "every member holds the same secret")
		require.NotEqual(t, oldSecret, string(m.ks.Current().Secret))
		require.GreaterOrEqual(t, m.snapshots, 1, "%s took its snapshot (twice when it crashed before saying so)", id)
	}
}

func TestAChangeRunsThroughEveryPhaseAndEveryoneEndsOnTheNewSecret(t *testing.T) {
	w, ms := newWorld(t, order...)
	require.NoError(t, ms["pi-a"].eng.Start(StartOptions{}))
	require.Equal(t, PhasePrepare, w.rec.Phase)
	run(t, w, ms, order, 20, safe(t, w, ms))
	finished(t, w, ms, order...)
	assert.Equal(t, 1, w.resealed)
}

func TestTheSecretIsNeverInTheRecordOrTheStatusInThePlain(t *testing.T) {
	w, ms := newWorld(t, order...)
	require.NoError(t, ms["pi-a"].eng.Start(StartOptions{}))
	require.NoError(t, round(ms, order))
	require.Contains(t, w.rec.Wraps, "pi-b")
	var secret []byte
	for _, g := range ms["pi-b"].ks.Gens {
		if g.N == 1 {
			secret = g.Secret
		}
	}
	require.NotEmpty(t, secret, "pi-b unwrapped the new generation")
	raw, err := json.Marshal(w.rec)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), string(secret))
	st, err := ms["pi-a"].eng.Status()
	require.NoError(t, err)
	assert.NotContains(t, fmt.Sprintf("%+v", st), string(secret))
}

// A crash at any point, before or after any change, and a restart of that member, still ends in the same place.
func TestACrashAtAnyPointStillEndsOnTheNewSecret(t *testing.T) {
	var total int
	{
		w, ms := newWorld(t, order...)
		require.NoError(t, ms["pi-a"].eng.Start(StartOptions{}))
		run(t, w, ms, order, 20, nil)
		total = w.ops
	}
	require.Greater(t, total, 10)
	for crashAt := 1; crashAt <= total+1; crashAt++ {
		for _, after := range []bool{false, true} {
			t.Run(fmt.Sprintf("op%d-after%t", crashAt, after), func(t *testing.T) {
				w, ms := newWorld(t, order...)
				w.crashAt, w.crashAft = crashAt, after
				if err := ms["pi-a"].eng.Start(StartOptions{}); err != nil {
					require.ErrorIs(t, err, errCrash)
					ms["pi-a"].restart()
					if w.rec == nil {
						require.NoError(t, ms["pi-a"].eng.Start(StartOptions{})) // nothing happened: run it again
					}
				}
				run(t, w, ms, order, 40, safe(t, w, ms))
				finished(t, w, ms, order...)
			})
		}
	}
}

func TestANewLeaderCarriesOnAndNeverStartsAnotherGeneration(t *testing.T) {
	w, ms := newWorld(t, order...)
	require.NoError(t, ms["pi-a"].eng.Start(StartOptions{}))
	require.NoError(t, round(ms, order))
	first := w.rec.Nonce

	ms["pi-a"].online = false
	w.leader = "pi-b"
	assert.ErrorIs(t, ms["pi-b"].eng.Start(StartOptions{}), ErrRunning)
	assert.ErrorIs(t, ms["pi-c"].eng.Start(StartOptions{}), ErrNotLeader)
	assert.Equal(t, first, w.rec.Nonce)

	w.certs["pi-a"] = false // the old leader is lost for good
	run(t, w, ms, order, 20, safe(t, w, ms))
	finished(t, w, ms, "pi-b", "pi-c")
}

func TestAMemberThatIsOfflineHoldsTheChangeBackAndCatchesUpInOneStep(t *testing.T) {
	w, ms := newWorld(t, order...)
	ms["pi-c"].online = false
	require.NoError(t, ms["pi-a"].eng.Start(StartOptions{}))
	for i := 0; i < 10; i++ {
		require.NoError(t, round(ms, order))
	}
	require.NotNil(t, w.rec)
	assert.Equal(t, PhasePrepare, w.rec.Phase, "the others wait for it")
	st, err := ms["pi-a"].eng.Status()
	require.NoError(t, err)
	assert.Equal(t, []string{"pi-c"}, st.Late)
	assert.False(t, st.Overdue)

	w.now = w.now.Add(25 * time.Hour)
	st, err = ms["pi-a"].eng.Status()
	require.NoError(t, err)
	assert.True(t, st.Overdue, "after 24 hours the status says so; nothing decides for the operator")
	assert.Equal(t, PhasePrepare, w.rec.Phase)

	ms["pi-c"].online = true
	run(t, w, ms, order, 20, safe(t, w, ms))
	finished(t, w, ms, order...)
}

func TestDroppingALateMemberBeforeTheSwitchLetsTheRestFinishAndLeavesItsCertificateAlone(t *testing.T) {
	w, ms := newWorld(t, order...)
	ms["pi-c"].online = false
	require.NoError(t, ms["pi-a"].eng.Start(StartOptions{}))
	for i := 0; i < 3; i++ {
		require.NoError(t, round(ms, order))
	}
	require.Equal(t, PhasePrepare, w.rec.Phase)
	require.NoError(t, ms["pi-a"].eng.Without("pi-c"))
	assert.True(t, w.certs["pi-c"], "before the switch it only misses the change; it can rejoin with the new secret later")
	run(t, w, ms, order, 20, safe(t, w, ms))
	finished(t, w, ms, "pi-a", "pi-b")
	assert.Equal(t, 0, ms["pi-c"].ks.Current().N, "the dropped member never got the new secret")
	assert.Len(t, ms["pi-c"].ks.Gens, 1)
	ms["pi-c"].online = true
	require.NoError(t, ms["pi-c"].eng.Step(), "when it comes back it is not listed and does nothing")
	assert.Equal(t, 0, ms["pi-c"].ks.Current().N)
}

func TestAfterTheSwitchDroppingAMemberRevokesItsCertificateInTheSameStep(t *testing.T) {
	w, ms := newWorld(t, order...)
	require.NoError(t, ms["pi-a"].eng.Start(StartOptions{}))
	for w.rec.Phase != PhaseSwitch { // one member at a time, so pi-c is stopped right as the leader moves on
		for _, id := range order {
			require.NoError(t, ms[id].eng.Step())
			if w.rec.Phase == PhaseSwitch {
				break
			}
		}
	}
	ms["pi-c"].online = false
	for i := 0; i < 3; i++ {
		require.NoError(t, round(ms, order))
	}
	require.Equal(t, PhaseSwitch, w.rec.Phase, "stuck: pi-c has not switched")
	require.True(t, w.certs["pi-c"])
	require.NoError(t, ms["pi-a"].eng.Without("pi-c"))
	assert.False(t, w.certs["pi-c"], "dropped after the switch: its certificate is revoked at once")
	assert.NotContains(t, w.rec.Members, "pi-c")
	assert.NotContains(t, w.rec.Wraps, "pi-c")
	assert.Error(t, ms["pi-a"].eng.Without("pi-a"), "the leader cannot drop itself")
	run(t, w, ms, order, 20, safe(t, w, ms))
	finished(t, w, ms, "pi-a", "pi-b")
}

func TestLockingAMemberOutRevokesFirstAndWrapsNothingUntilEveryoneHasConfirmed(t *testing.T) {
	w, ms := newWorld(t, order...)
	require.NoError(t, ms["pi-a"].eng.Start(StartOptions{Revoke: []string{"pi-c"}}))
	require.Equal(t, PhaseRevoke, w.rec.Phase)
	assert.False(t, w.certs["pi-c"])
	assert.Empty(t, w.rec.Wraps, "no secret exists yet")
	assert.Equal(t, []string{"pi-a", "pi-b"}, w.rec.Members)

	ms["pi-a"].learned = true // the leader knows; pi-b has not heard yet
	for i := 0; i < 5; i++ {
		require.NoError(t, round(ms, order))
	}
	assert.Equal(t, PhaseRevoke, w.rec.Phase, "still waiting for pi-b to confirm")
	assert.Empty(t, w.rec.Wraps)

	ms["pi-b"].learned = true
	run(t, w, ms, order, 20, safe(t, w, ms))
	finished(t, w, ms, "pi-a", "pi-b")
	assert.Equal(t, 0, ms["pi-c"].ks.Current().N)
	assert.Len(t, ms["pi-c"].ks.Gens, 1)
}

func TestAMemberThatCannotConfirmTheRevocationHoldsItBackUntilItIsDropped(t *testing.T) {
	w, ms := newWorld(t, order...)
	require.NoError(t, ms["pi-a"].eng.Start(StartOptions{Revoke: []string{"pi-c"}}))
	ms["pi-a"].learned = true
	ms["pi-b"].online = false
	for i := 0; i < 5; i++ {
		require.NoError(t, round(ms, order))
	}
	assert.Equal(t, PhaseRevoke, w.rec.Phase)
	assert.Empty(t, w.rec.Wraps, "the secret is not exposed while we wait")

	require.NoError(t, ms["pi-a"].eng.Without("pi-b"))
	assert.False(t, w.certs["pi-b"], "in the revoke phase dropping a member cuts its certificate too")
	run(t, w, ms, order, 20, nil)
	require.Nil(t, w.rec)
	assert.Equal(t, 1, ms["pi-a"].ks.Current().N)
	assert.Equal(t, 0, ms["pi-b"].ks.Current().N)
}

func TestAbortBeforeTheSwitchLeavesNoNewGenerationAndAStaleAckNeverCountsForTheNextTry(t *testing.T) {
	w, ms := newWorld(t, order...)
	require.NoError(t, ms["pi-a"].eng.Start(StartOptions{}))
	require.NoError(t, round(ms, order))
	require.True(t, ms["pi-b"].ks.Has(1))
	firstID, firstNonce := w.rec.KeyID, w.rec.Nonce

	ms["pi-b"].online = false // away when the first try is stopped, so it keeps that try's generation 1
	require.NoError(t, ms["pi-a"].eng.Abort())
	for _, id := range []string{"pi-a", "pi-c"} {
		require.NoError(t, ms[id].eng.Step())
		assert.False(t, ms[id].ks.Has(1), "%s drops the unused generation", id)
	}
	assert.True(t, ms["pi-b"].ks.Has(1))

	require.NoError(t, ms["pi-a"].eng.Start(StartOptions{}))
	assert.Equal(t, 1, w.rec.Epoch, "the same number again")
	assert.NotEqual(t, firstNonce, w.rec.Nonce)
	assert.NotEqual(t, firstID, w.rec.KeyID, "a different secret")
	ms["pi-b"].online = true
	run(t, w, ms, order, 30, safe(t, w, ms))
	finished(t, w, ms, order...)
	assert.NotEqual(t, firstID, ms["pi-b"].ks.Current().ID(), "pi-b replaced its stale generation 1 with the new try's")
}

func TestAbortAfterTheSwitchIsRefused(t *testing.T) {
	w, ms := newWorld(t, order...)
	require.NoError(t, ms["pi-a"].eng.Start(StartOptions{}))
	for w.rec.Phase != PhaseSwitch {
		require.NoError(t, round(ms, order))
	}
	assert.ErrorIs(t, ms["pi-a"].eng.Abort(), ErrTooLate)
	run(t, w, ms, order, 20, nil)
	assert.ErrorIs(t, ms["pi-a"].eng.Abort(), ErrNoRotation)
}

func TestAStartIsRefusedForAMemberWithoutAKeyAndNamesIt(t *testing.T) {
	w, ms := newWorld(t, order...)
	delete(w.keys, "pi-b")
	err := ms["pi-a"].eng.Start(StartOptions{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "pi-b")
	assert.Nil(t, w.rec)
	require.NoError(t, ms["pi-a"].eng.Start(StartOptions{Without: []string{"pi-b"}}), "or leave it out")
}

func TestAWrapThatDoesNotMatchTheRecordIsRefused(t *testing.T) {
	w, ms := newWorld(t, order...)
	require.NoError(t, ms["pi-a"].eng.Start(StartOptions{}))
	w.rec.KeyID = "00000000"
	err := ms["pi-b"].eng.Step()
	require.Error(t, err)
	assert.Equal(t, 0, ms["pi-b"].ks.Current().N)
	assert.False(t, ms["pi-b"].ks.Has(1), "nothing was kept")

	w.rec.Wraps["pi-b"] = w.rec.Wraps["pi-c"] // another member's wrap does not open for this one
	assert.Error(t, ms["pi-b"].eng.Step())
}

// The same sweep for locking a member out: revoke first, then the change, crashing at every point.
func TestACrashAtAnyPointWhileLockingAMemberOutStillEndsOnTheNewSecretWithoutIt(t *testing.T) {
	start := func(w *world, ms map[string]*member) {
		ms["pi-a"].learned, ms["pi-b"].learned = true, true
		if err := ms["pi-a"].eng.Start(StartOptions{Revoke: []string{"pi-c"}}); err != nil {
			require.ErrorIs(t, err, errCrash)
			ms["pi-a"].restart()
			if w.rec == nil {
				require.NoError(t, ms["pi-a"].eng.Start(StartOptions{Revoke: []string{"pi-c"}}))
			}
		}
	}
	var total int
	{
		w, ms := newWorld(t, order...)
		start(w, ms)
		run(t, w, ms, order, 20, nil)
		total = w.ops
	}
	for crashAt := 1; crashAt <= total+1; crashAt++ {
		for _, after := range []bool{false, true} {
			t.Run(fmt.Sprintf("op%d-after%t", crashAt, after), func(t *testing.T) {
				w, ms := newWorld(t, order...)
				w.crashAt, w.crashAft = crashAt, after
				start(w, ms)
				run(t, w, ms, order, 40, safe(t, w, ms))
				finished(t, w, ms, "pi-a", "pi-b")
				assert.False(t, w.certs["pi-c"])
				assert.Equal(t, 0, ms["pi-c"].ks.Current().N)
				assert.Len(t, ms["pi-c"].ks.Gens, 1)
			})
		}
	}
}
