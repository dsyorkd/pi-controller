package services

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/ca"
	"github.com/dsyorkd/pi-controller/internal/fleet/replicated"
)

type kindedTestErr struct{ kind, msg string }

func (e *kindedTestErr) Error() string  { return e.msg }
func (e *kindedTestErr) OpKind() string { return e.kind }

func redeemRequest(t *testing.T, token, node string) (id string, csr []byte, mac string) {
	t.Helper()
	key, err := ca.NewKey()
	require.NoError(t, err)
	csr, err = ca.NewCSR(key, node)
	require.NoError(t, err)
	id, mac, err = ca.TokenMAC(token, csr)
	require.NoError(t, err)
	return id, csr, mac
}

// A token made on a holder can be redeemed at a serving node that is not one: the
// node asks a holder, and the node that redeemed it never sees the root key.
func TestATokenIsRedeemedAtAnyServingNodeByAskingAHolder(t *testing.T) {
	f := newLifeFixture(t)
	repl := raftOn(t, f.db)
	a := holderNode(t, f.db, repl, "pi-a", true, true)
	b := holderNode(t, f.db, repl, "pi-b", false, false)
	root, err := a.Init("test fleet")
	require.NoError(t, err)

	enrolA, err := NewFleetEnrolService(f.db, a)
	require.NoError(t, err)
	enrolA.SetReplicator(repl)
	enrolB, err := NewFleetEnrolService(f.db, b)
	require.NoError(t, err)
	enrolB.SetReplicator(repl)

	_, err = enrolB.CreateToken("pi-n", "10.0.0.9", time.Hour, "tester", false)
	assert.ErrorIs(t, err, ErrNotHolder, "tokens are made on a holder")

	tok, err := enrolA.CreateToken("pi-n", "10.0.0.9", time.Hour, "tester", false)
	require.NoError(t, err)

	id, csr, mac := redeemRequest(t, tok.Token, "pi-n")
	_, _, err = enrolB.Redeem(id, csr, mac)
	assert.ErrorIs(t, err, ErrNotHolder, "with no way to reach a holder it cannot sign")

	var asked []string
	b.SetRemote(func(to, op string, payload []byte, _ time.Duration) ([]byte, error) {
		asked = append(asked, to+" "+op)
		require.Equal(t, "pi-a", to)
		return enrolA.Handle(op, nil, payload)
	})
	caPEM, certPEM, err := enrolB.Redeem(id, csr, mac)
	require.NoError(t, err)
	assert.Equal(t, []string{"pi-a " + opEnrolRedeem}, asked)
	assert.Equal(t, string(root.CACertPEM()), string(caPEM))
	require.NotEmpty(t, certPEM)

	// The token is used up, and the refusal keeps its kind across the hop.
	id, csr, mac = redeemRequest(t, tok.Token, "pi-n")
	_, _, err = enrolB.Redeem(id, csr, mac)
	assert.ErrorIs(t, err, ErrUnauthorized)

	// A node that is not a holder refuses to answer for one.
	_, err = enrolB.Handle(opEnrolRedeem, nil, []byte(`{}`))
	assert.ErrorIs(t, err, ErrNotHolder)
	var k interface{ OpKind() string }
	require.True(t, errors.As(err, &k))
	assert.Equal(t, kindNotHolder, k.OpKind())
}

// During the move from the fleet-secret root to holder keys any member may write
// records for itself; none of them makes it a holder. Only a record the root
// vouches for does.
func TestAJunkHolderRecordDoesNotMakeAMemberAHolder(t *testing.T) {
	f := newLifeFixture(t)
	repl := raftOn(t, f.db)
	a := holderNode(t, f.db, repl, "pi-a", true, true)
	_, err := a.Init("test fleet")
	require.NoError(t, err)
	assert.Equal(t, []string{"pi-a"}, a.Holders())

	// Pi-x writes what a holder's records look like, with nothing the root signed.
	require.NoError(t, putSetting(f.db.DB(), repl, caHolderPrefix+"pi-x", "AAAA"))
	require.NoError(t, putSetting(f.db.DB(), repl, caRootNodePrefix+"pi-x", "AAAA"))
	require.NoError(t, putSetting(f.db.DB(), repl, caAttestPrefix+"pi-x", "AAAA"))
	assert.Equal(t, []string{"pi-a"}, a.Holders())
	assert.False(t, a.peerIsHolder("pi-x"))
	assert.ErrorIs(t, a.GuardWrite("pi-x", replicated.Command{Type: replicated.CmdSetSetting, Key: caHolderPrefix + "pi-a"}), ErrUnauthorized)

	// A signature made for another node, or over another key, does not carry over.
	b := holderNode(t, f.db, repl, "pi-b", false, true)
	fp, err := b.LocalHolderFingerprint()
	require.NoError(t, err)
	require.NoError(t, a.AddHolder("tester", "pi-b", fp))
	assert.True(t, a.peerIsHolder("pi-b"))
	sig, _ := settingValue(t, f.db, caAttestPrefix+"pi-b")
	require.NoError(t, putSetting(f.db.DB(), repl, caAttestPrefix+"pi-x", sig))
	assert.False(t, a.peerIsHolder("pi-x"), "pi-b's attestation is not pi-x's")
	pubB, _ := settingValue(t, f.db, caHolderPrefix+"pi-b")
	require.NoError(t, putSetting(f.db.DB(), repl, caHolderPrefix+"pi-x", pubB))
	require.NoError(t, putSetting(f.db.DB(), repl, caRootNodePrefix+"pi-x", "AAAA"))
	assert.False(t, a.peerIsHolder("pi-x"), "nor is it valid with pi-b's key under pi-x's name")

	// Taking a holder away takes its attestation too.
	require.NoError(t, a.RemoveHolder("tester", "pi-b"))
	_, still := settingValue(t, f.db, caAttestPrefix+"pi-b")
	assert.False(t, still)
	assert.False(t, a.peerIsHolder("pi-b"))
}

// holdersAndAnEnroller sets up two holders (pi-a, pi-c), a caller that is not one
// (pi-b), and a token for pi-n made on pi-a.
func holdersAndAnEnroller(t *testing.T) (b *CAService, enrolB, enrolC *FleetEnrolService, tok *EnrolToken) {
	t.Helper()
	f := newLifeFixture(t)
	repl := raftOn(t, f.db)
	a := holderNode(t, f.db, repl, "pi-a", true, true)
	b = holderNode(t, f.db, repl, "pi-b", false, false)
	c := holderNode(t, f.db, repl, "pi-c", false, true)
	_, err := a.Init("test fleet")
	require.NoError(t, err)
	fp, err := c.LocalHolderFingerprint()
	require.NoError(t, err)
	require.NoError(t, a.AddHolder("tester", "pi-c", fp))
	mk := func(s *CAService) *FleetEnrolService {
		e, err := NewFleetEnrolService(f.db, s)
		require.NoError(t, err)
		e.SetReplicator(repl)
		return e
	}
	enrolA := mk(a)
	enrolB, enrolC = mk(b), mk(c)
	// On a fleet the sealing key for tokens is shared; here each service made its own.
	enrolB.box, enrolC.box = enrolA.box, enrolA.box
	tok, err = enrolA.CreateToken("pi-n", "10.0.0.9", time.Hour, "tester", false)
	require.NoError(t, err)
	return b, enrolB, enrolC, tok
}

// A holder that was just removed says it is not one, or cannot be reached: the
// next holder is tried. A holder that refuses ends the search.
func TestARequestGoesToTheNextHolderWhenOneHasBeenRemovedOrIsDown(t *testing.T) {
	b, enrolB, enrolC, tok := holdersAndAnEnroller(t)
	id, csr, mac := redeemRequest(t, tok.Token, "pi-n")

	var asked []string
	b.SetRemote(func(to, op string, payload []byte, _ time.Duration) ([]byte, error) {
		asked = append(asked, to)
		if to == "pi-a" {
			return nil, &kindedTestErr{kind: kindNotHolder, msg: "no longer a holder"}
		}
		return enrolC.Handle(op, nil, payload)
	})
	_, _, err := enrolB.Redeem(id, csr, mac)
	require.NoError(t, err)
	assert.Equal(t, []string{"pi-a", "pi-c"}, asked)

	// Not reachable at all counts the same.
	tok2, err := enrolC.CreateToken("pi-m", "10.0.0.8", time.Hour, "tester", false)
	require.NoError(t, err)
	id, csr, mac = redeemRequest(t, tok2.Token, "pi-m")
	asked = nil
	b.SetRemote(func(to, op string, payload []byte, _ time.Duration) ([]byte, error) {
		asked = append(asked, to)
		if to == "pi-a" {
			return nil, errors.New("connection refused")
		}
		return enrolC.Handle(op, nil, payload)
	})
	_, _, err = enrolB.Redeem(id, csr, mac)
	require.NoError(t, err)
	assert.Equal(t, []string{"pi-a", "pi-c"}, asked)

	// A refusal is the answer: the second holder would say the same.
	tok3, err := enrolC.CreateToken("pi-o", "10.0.0.7", time.Hour, "tester", false)
	require.NoError(t, err)
	id, csr, mac = redeemRequest(t, tok3.Token, "pi-o")
	asked = nil
	b.SetRemote(func(to, op string, payload []byte, _ time.Duration) ([]byte, error) {
		asked = append(asked, to)
		return nil, &kindedTestErr{kind: kindUnauthorized, msg: "no"}
	})
	_, _, err = enrolB.Redeem(id, csr, mac)
	assert.ErrorIs(t, err, ErrUnauthorized)
	assert.Equal(t, []string{"pi-a"}, asked)
}

// Once the request has been sent and its answer is lost, the token may already be
// used: no other holder is asked.
func TestALostAnswerToAnEnrolmentIsNotTriedOnAnotherHolder(t *testing.T) {
	b, enrolB, _, tok := holdersAndAnEnroller(t)
	id, csr, mac := redeemRequest(t, tok.Token, "pi-n")
	var asked []string
	b.SetRemote(func(to, op string, payload []byte, _ time.Duration) ([]byte, error) {
		asked = append(asked, to)
		return nil, &replicated.ErrReplyLost{Err: errors.New("i/o timeout")}
	})
	_, _, err := enrolB.Redeem(id, csr, mac)
	require.ErrorIs(t, err, ErrOutcomeUnknown)
	assert.Equal(t, []string{"pi-a"}, asked)
	assert.Contains(t, err.Error(), "may have been enrolled")
	assert.Contains(t, err.Error(), "make a new token")
}

// All the holders together get one budget, not one each.
func TestHoldersShareOneDeadline(t *testing.T) {
	b, enrolB, _, tok := holdersAndAnEnroller(t)
	id, csr, mac := redeemRequest(t, tok.Token, "pi-n")
	var left []time.Duration
	b.SetRemote(func(to, op string, payload []byte, timeout time.Duration) ([]byte, error) {
		left = append(left, timeout)
		time.Sleep(80 * time.Millisecond)
		return nil, errors.New("connection refused")
	})
	_, _, err := enrolB.Redeem(id, csr, mac)
	require.Error(t, err)
	require.Len(t, left, 2)
	assert.LessOrEqual(t, left[0], holderCallBudget)
	assert.Less(t, left[1], left[0]-70*time.Millisecond, "what the first try used is gone from the second's time")
}
