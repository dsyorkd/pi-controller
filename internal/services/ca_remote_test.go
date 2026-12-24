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
	b.SetRemote(func(to, op string, payload []byte) ([]byte, error) {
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
	require.NoError(t, a.AddHolder("pi-b", fp))
	assert.True(t, a.peerIsHolder("pi-b"))
	sig, _ := settingValue(t, f.db, caAttestPrefix+"pi-b")
	require.NoError(t, putSetting(f.db.DB(), repl, caAttestPrefix+"pi-x", sig))
	assert.False(t, a.peerIsHolder("pi-x"), "pi-b's attestation is not pi-x's")
	pubB, _ := settingValue(t, f.db, caHolderPrefix+"pi-b")
	require.NoError(t, putSetting(f.db.DB(), repl, caHolderPrefix+"pi-x", pubB))
	require.NoError(t, putSetting(f.db.DB(), repl, caRootNodePrefix+"pi-x", "AAAA"))
	assert.False(t, a.peerIsHolder("pi-x"), "nor is it valid with pi-b's key under pi-x's name")

	// Taking a holder away takes its attestation too.
	require.NoError(t, a.RemoveHolder("pi-b"))
	_, still := settingValue(t, f.db, caAttestPrefix+"pi-b")
	assert.False(t, still)
	assert.False(t, a.peerIsHolder("pi-b"))
}
