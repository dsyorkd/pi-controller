package services

import (
	"crypto/x509"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"strings"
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

func signOne(t *testing.T, svc *CAService, name string) []byte {
	t.Helper()
	key, err := ca.NewKey()
	require.NoError(t, err)
	csr, err := ca.NewCSR(key, "n")
	require.NoError(t, err)
	r, err := svc.Submit(csr, "svc", []string{name}, nil, ca.UsageServer)
	require.NoError(t, err)
	r, err = svc.Approve(r.ID, "admin", 0)
	require.NoError(t, err)
	return []byte(r.Cert)
}

func verifiesAgainst(t *testing.T, certPEM []byte, root *ca.CA) bool {
	t.Helper()
	pool := x509.NewCertPool()
	require.True(t, pool.AppendCertsFromPEM(root.CACertPEM()))
	blk, _ := pem.Decode(certPEM)
	require.NotNil(t, blk)
	leaf, err := x509.ParseCertificate(blk.Bytes)
	require.NoError(t, err)
	_, err = leaf.Verify(x509.VerifyOptions{Roots: pool, DNSName: "grafana.home.arpa", KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}})
	return err == nil
}

func TestSwitchMakesTheNewRootSignAndSurvivesARestart(t *testing.T) {
	_, db := newUnifiFixture(t)
	dir := t.TempDir()
	svc := NewCAService(db, dir)
	old, err := svc.Init("Home CA")
	require.NoError(t, err)
	_, err = svc.SwitchReplacement("admin")
	assert.ErrorIs(t, err, ErrNoReplacement)
	_, err = svc.StartReplacement("admin", ReplacePlanned)
	require.NoError(t, err)
	next, err := svc.NextRoot()
	require.NoError(t, err)

	before := signOne(t, svc, "grafana.home.arpa")
	assert.True(t, verifiesAgainst(t, before, old), "until the switch the old root signs")

	st, err := svc.SwitchReplacement("admin")
	require.NoError(t, err)
	assert.Equal(t, ReplaceSwitched, st.Phase)
	cur, err := svc.Get()
	require.NoError(t, err)
	assert.Equal(t, next.Fingerprint(), cur.Fingerprint())
	after := signOne(t, svc, "grafana.home.arpa")
	assert.True(t, verifiesAgainst(t, after, next))
	assert.False(t, verifiesAgainst(t, after, old), "nothing new is signed by the old root")
	assert.True(t, verifiesAgainst(t, before, old), "what the old root signed still verifies against it")

	_, err = svc.SwitchReplacement("admin")
	assert.ErrorIs(t, err, ErrConflict)
	assert.ErrorIs(t, svc.AbortReplacement(), ErrConflict, "it cannot be dropped once it signs")

	// The roots of the replacement are both still available, in their own order.
	o, n, err := svc.ReplacementRoots()
	require.NoError(t, err)
	assert.Equal(t, old.Fingerprint(), o.Fingerprint())
	assert.Equal(t, next.Fingerprint(), n.Fingerprint())

	// A restart: a new service on the same data and database signs with the new root, not the old one in the folder.
	again := NewCAService(db, dir)
	got, err := again.Get()
	require.NoError(t, err)
	assert.Equal(t, next.Fingerprint(), got.Fingerprint())
}

func TestARestartWithADamagedRecordDoesNotFallBackToTheOldRoot(t *testing.T) {
	_, db := newUnifiFixture(t)
	dir := t.TempDir()
	svc := NewCAService(db, dir)
	_, err := svc.Init("")
	require.NoError(t, err)
	_, err = svc.StartReplacement("admin", ReplaceStolen)
	require.NoError(t, err)
	_, err = svc.SwitchReplacement("admin")
	require.NoError(t, err)
	require.NoError(t, putSetting(db.DB(), nil, caReplaceSetting, "{not json"))

	_, err = NewCAService(db, dir).Get()
	require.Error(t, err, "the old root may be the stolen one: fail rather than sign with it")
}

func TestSwitchBackOnlyInAPlannedReplacement(t *testing.T) {
	_, db := newUnifiFixture(t)
	svc := NewCAService(db, t.TempDir())
	old, err := svc.Init("")
	require.NoError(t, err)
	_, err = svc.SwitchBack()
	assert.ErrorIs(t, err, ErrNoReplacement)
	_, err = svc.StartReplacement("admin", ReplacePlanned)
	require.NoError(t, err)
	_, err = svc.SwitchBack()
	assert.ErrorIs(t, err, ErrConflict, "nothing to go back from yet")
	_, err = svc.SwitchReplacement("admin")
	require.NoError(t, err)

	st, err := svc.SwitchBack()
	require.NoError(t, err)
	assert.Equal(t, ReplacePrepared, st.Phase)
	cur, err := svc.Get()
	require.NoError(t, err)
	assert.Equal(t, old.Fingerprint(), cur.Fingerprint())
	assert.NoError(t, svc.AbortReplacement(), "and it can be dropped again")

	// After a theft the old key never signs again.
	_, err = svc.StartReplacement("admin", ReplaceStolen)
	require.NoError(t, err)
	_, err = svc.SwitchReplacement("admin")
	require.NoError(t, err)
	_, err = svc.SwitchBack()
	assert.ErrorIs(t, err, ErrConflict)
	cur, err = svc.Get()
	require.NoError(t, err)
	assert.NotEqual(t, old.Fingerprint(), cur.Fingerprint())
}

func TestASwitchedControllerThatIsNoLongerStandaloneRefusesToSign(t *testing.T) {
	_, db := newUnifiFixture(t)
	dir := t.TempDir()
	svc := NewCAService(db, dir)
	_, err := svc.Init("")
	require.NoError(t, err)
	_, err = svc.StartReplacement("admin", ReplaceStolen)
	require.NoError(t, err)
	_, err = svc.SwitchReplacement("admin")
	require.NoError(t, err)

	// Started again with the fleet secret on: the old, stolen root is in the folder and must not come back.
	shared := NewCAService(db, dir)
	shared.SetSealingSecret([]byte("0123456789abcdef0123456789abcdef"))
	got, err := shared.Get()
	assert.Nil(t, got)
	assert.ErrorIs(t, err, ErrReplaceShared)
	_, err = shared.Init("")
	assert.Error(t, err)

	// Back to standalone, the new root signs again.
	alone := NewCAService(db, dir)
	cur, err := alone.Get()
	require.NoError(t, err)
	next, err := alone.NextRoot()
	require.NoError(t, err)
	assert.Equal(t, next.Fingerprint(), cur.Fingerprint())
}

func TestRetireNeedsTheFingerprintAndACleanCheckThenKeepsOnlyTheNewRoot(t *testing.T) {
	_, db := newUnifiFixture(t)
	dir := t.TempDir()
	svc := NewCAService(db, dir)
	old, err := svc.Init("Home CA")
	require.NoError(t, err)
	_, err = svc.RetireOldRoot("admin", old.Fingerprint())
	assert.ErrorIs(t, err, ErrNoReplacement)
	_, err = svc.StartReplacement("admin", ReplacePlanned)
	require.NoError(t, err)
	_, err = svc.RetireOldRoot("admin", old.Fingerprint())
	assert.ErrorIs(t, err, ErrConflict, "the new root must be signing first")
	next, err := svc.NextRoot()
	require.NoError(t, err)
	_, err = svc.SwitchReplacement("admin")
	require.NoError(t, err)

	_, err = svc.RetireOldRoot("admin", "00:11")
	assert.ErrorIs(t, err, ErrInvalidInput, "the wrong fingerprint retires nothing")
	_, err = svc.RetireOldRoot("admin", old.Fingerprint())
	assert.ErrorIs(t, err, ErrConflict, "with no check wired it refuses")

	svc.SetRetireCheck(func() ([]string, error) { return []string{"cluster lab"}, nil })
	_, err = svc.RetireOldRoot("admin", old.Fingerprint())
	assert.ErrorIs(t, err, ErrConflict)
	assert.Contains(t, err.Error(), "cluster lab")
	svc.SetRetireCheck(func() ([]string, error) { return nil, errors.New("unreachable") })
	_, err = svc.RetireOldRoot("admin", old.Fingerprint())
	assert.ErrorIs(t, err, ErrConflict, "a check that cannot be answered refuses")

	svc.SetRetireCheck(func() ([]string, error) { return nil, nil })
	st, err := svc.RetireOldRoot("admin", strings.ToUpper(old.Fingerprint()))
	require.NoError(t, err)
	assert.Equal(t, ReplaceRetiring, st.Phase)

	// A new start holds the new root alone: no record, no next directory, no old key.
	again := NewCAService(db, dir)
	cur, err := again.Get()
	require.NoError(t, err)
	assert.Equal(t, next.Fingerprint(), cur.Fingerprint())
	rec, err := again.ReplaceStatus()
	require.NoError(t, err)
	assert.Nil(t, rec)
	_, err = os.Stat(filepath.Join(dir, "ca", "next"))
	assert.True(t, os.IsNotExist(err))
	_, err = again.SwitchBack()
	assert.ErrorIs(t, err, ErrNoReplacement, "there is no way back")
	assert.True(t, verifiesAgainst(t, signOne(t, again, "grafana.home.arpa"), next))
}

func TestRetireInterruptedIsFinishedByTheNextStart(t *testing.T) {
	_, db := newUnifiFixture(t)
	dir := t.TempDir()
	svc := NewCAService(db, dir)
	_, err := svc.Init("")
	require.NoError(t, err)
	_, err = svc.StartReplacement("admin", ReplacePlanned)
	require.NoError(t, err)
	next, err := svc.NextRoot()
	require.NoError(t, err)
	_, err = svc.SwitchReplacement("admin")
	require.NoError(t, err)
	st, err := svc.replaceState()
	require.NoError(t, err)
	st.Phase = ReplaceRetiring // the controller stopped right after writing this
	require.NoError(t, svc.saveReplaceState(st))

	again := NewCAService(db, dir)
	cur, err := again.Get()
	require.NoError(t, err)
	assert.Equal(t, next.Fingerprint(), cur.Fingerprint())
	rec, err := again.ReplaceStatus()
	require.NoError(t, err)
	assert.Nil(t, rec)
}
