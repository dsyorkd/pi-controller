package services

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/ca"
	"github.com/dsyorkd/pi-controller/internal/models"
)

func TestStartReplacementMakesASecondRootAndSignsNothingWithIt(t *testing.T) {
	_, db := newUnifiFixture(t)
	svc := NewCAService(db, t.TempDir())
	_, err := svc.StartReplacement("admin", ReplacePlanned)
	assert.True(t, IsNotFound(err), "no CA yet")

	old, err := svc.Init("Home CA")
	require.NoError(t, err)
	st, err := svc.StartReplacement("admin", ReplacePlanned)
	require.NoError(t, err)
	assert.Equal(t, ReplacePrepared, st.Phase)
	assert.Equal(t, old.Fingerprint(), st.OldFingerprint)
	assert.NotEqual(t, old.Fingerprint(), st.NewFingerprint)

	next, err := svc.NextRoot()
	require.NoError(t, err)
	assert.Equal(t, st.NewFingerprint, next.Fingerprint())
	assert.Contains(t, next.Subject(), "Home CA", "the new root is named after the old one, and by date")
	assert.NotEqual(t, old.Subject(), next.Subject())

	// The old root is still the one that signs.
	cur, err := svc.Get()
	require.NoError(t, err)
	assert.Equal(t, old.Fingerprint(), cur.Fingerprint())

	// The limits carry over: a name outside them is refused by the new root as by the old.
	assert.Equal(t, old.Constraints().Domains(), next.Constraints().Domains())
	assert.Equal(t, old.Constraints().Ranges(), next.Constraints().Ranges())

	_, err = svc.StartReplacement("admin", ReplaceStolen)
	assert.ErrorIs(t, err, ErrReplaceUnderWay)
	got, err := svc.ReplaceStatus()
	require.NoError(t, err)
	assert.Equal(t, st.NewFingerprint, got.NewFingerprint)
}

// A root made before limits existed has none; its replacement gets the default limits, never fewer.
func TestReplacementOfAnUnlimitedRootIsLimited(t *testing.T) {
	_, db := newUnifiFixture(t)
	dir := t.TempDir()
	open, err := ca.New(filepath.Join(dir, "ca"), "Old open CA")
	require.NoError(t, err)
	require.False(t, open.Constraints().Limited())
	svc := NewCAService(db, dir)

	_, err = svc.StartReplacement("admin", ReplacePlanned)
	require.NoError(t, err)
	next, err := svc.NextRoot()
	require.NoError(t, err)
	assert.True(t, next.Constraints().Limited())
	assert.Contains(t, next.Constraints().Domains(), "home.arpa")
}

func TestStolenReplacementInvalidatesTokensFirstAndStopsIfThatFails(t *testing.T) {
	_, db := newUnifiFixture(t)
	svc := NewCAService(db, t.TempDir())
	_, err := svc.Init("")
	require.NoError(t, err)

	svc.SetOnStolenStart(func() (int, error) { return 0, errors.New("database is locked") })
	_, err = svc.StartReplacement("admin", ReplaceStolen)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "nothing was started")
	st, err := svc.ReplaceStatus()
	require.NoError(t, err)
	assert.Nil(t, st, "nothing was recorded")
	assert.NoDirExists(t, svc.nextDir(), "no key was made")

	calls := 0
	svc.SetOnStolenStart(func() (int, error) { calls++; return 3, nil })
	st, err = svc.StartReplacement("admin", ReplaceStolen)
	require.NoError(t, err)
	assert.Equal(t, 1, calls)
	assert.Equal(t, 3, st.TokensRemoved)

	// A planned replacement leaves the tokens alone.
	require.NoError(t, svc.AbortReplacement())
	_, err = svc.StartReplacement("admin", ReplacePlanned)
	require.NoError(t, err)
	assert.Equal(t, 1, calls)
}

func TestAbortReplacementRemovesTheNewKey(t *testing.T) {
	_, db := newUnifiFixture(t)
	svc := NewCAService(db, t.TempDir())
	_, err := svc.Init("")
	require.NoError(t, err)
	assert.ErrorIs(t, svc.AbortReplacement(), ErrNoReplacement)

	_, err = svc.StartReplacement("admin", ReplacePlanned)
	require.NoError(t, err)
	require.DirExists(t, svc.nextDir())
	require.NoError(t, svc.AbortReplacement())
	assert.NoDirExists(t, svc.nextDir())
	_, err = svc.NextRoot()
	assert.ErrorIs(t, err, ErrNoReplacement)
	_, err = svc.StartReplacement("admin", ReplacePlanned)
	assert.NoError(t, err, "a new one can start after an abort")
}

func TestReplacementRefusesWhereAFleetSharesTheRoot(t *testing.T) {
	_, db := newUnifiFixture(t)
	svc := NewCAService(db, t.TempDir())
	_, err := svc.Init("")
	require.NoError(t, err)
	svc.SetSealingSecret([]byte("0123456789abcdef0123456789abcdef"))
	_, err = svc.StartReplacement("admin", ReplaceStolen)
	assert.ErrorIs(t, err, ErrReplaceShared)
	assert.NoDirExists(t, svc.nextDir())
}

func TestNextRootRefusesFilesThatDoNotMatchTheRecord(t *testing.T) {
	_, db := newUnifiFixture(t)
	svc := NewCAService(db, t.TempDir())
	_, err := svc.Init("")
	require.NoError(t, err)
	_, err = svc.StartReplacement("admin", ReplacePlanned)
	require.NoError(t, err)

	other, err := ca.New(filepath.Join(t.TempDir(), "x"), "someone else")
	require.NoError(t, err)
	require.NoError(t, other.Save(svc.nextDir()))
	_, err = svc.NextRoot()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "do not match")

	require.NoError(t, os.RemoveAll(svc.nextDir()))
	_, err = svc.NextRoot()
	assert.Error(t, err, "missing files are an error, not an empty root")
}

// A stolen-key replacement deletes the join tokens nobody used and keeps the one that was used.
func TestInvalidateUnusedTokensLeavesUsedOnes(t *testing.T) {
	s := newJoinFixture(t)
	used, _, err := s.CreateToken("used", time.Hour)
	require.NoError(t, err)
	_, _, err = s.CreateToken("unused one", time.Hour)
	require.NoError(t, err)
	_, _, err = s.CreateToken("unused two", time.Hour)
	require.NoError(t, err)
	_, err = s.Join(JoinRequest{Token: used, Name: "n1", MACAddress: "aa:00:00:00:00:01", IPAddress: "192.0.2.11"})
	require.NoError(t, err)

	n, err := s.InvalidateUnusedTokens()
	require.NoError(t, err)
	assert.Equal(t, 2, n)
	var left int64
	require.NoError(t, s.db.DB().Model(&models.JoinToken{}).Count(&left).Error)
	assert.EqualValues(t, 1, left, "the used one stays as the record of who joined")

	n, err = s.InvalidateUnusedTokens()
	require.NoError(t, err)
	assert.Zero(t, n, "calling it again changes nothing")
}
