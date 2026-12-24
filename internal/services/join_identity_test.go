package services

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
)

const (
	fpA = "aa11aa11aa11aa11aa11aa11aa11aa11aa11aa11aa11aa11aa11aa11aa11aa11"
	fpB = "bb22bb22bb22bb22bb22bb22bb22bb22bb22bb22bb22bb22bb22bb22bb22bb22"
)

func joinOnce(t *testing.T, s *JoinService, name, mac string) *JoinResult {
	t.Helper()
	token, _, err := s.CreateToken("", 0)
	require.NoError(t, err)
	res, err := s.Join(JoinRequest{Token: token, Name: name, MACAddress: mac, IPAddress: "192.0.2.1"})
	require.NoError(t, err)
	return res
}

func TestAKnownMACCannotBeTakenOverByATokenWithoutAllowReplace(t *testing.T) {
	s := newJoinFixture(t)
	first := joinOnce(t, s, "pi", "aa:bb:cc:00:00:10")

	token, _, err := s.CreateToken("", 0)
	require.NoError(t, err)
	_, err = s.Join(JoinRequest{Token: token, Name: "evil", MACAddress: "aa:bb:cc:00:00:10", IPAddress: "198.51.100.7"})
	assert.ErrorIs(t, err, ErrConflict)

	// The refusal rolled back: the node is untouched and the token was not spent.
	var n models.Node
	require.NoError(t, s.db.DB().First(&n, first.Node.ID).Error)
	assert.Equal(t, "pi", n.Name)
	assert.Equal(t, "192.0.2.1", n.IPAddress)
	assert.Equal(t, first.AgentToken, n.AgentToken)
	_, err = s.Join(JoinRequest{Token: token, Name: "other", MACAddress: "aa:bb:cc:00:00:11", IPAddress: "192.0.2.2"})
	assert.NoError(t, err, "the refused join did not burn the token")

	allow, _, err := s.CreateTokenFor("reflash", 0, true)
	require.NoError(t, err)
	res, err := s.Join(JoinRequest{Token: allow, Name: "pi", MACAddress: "aa:bb:cc:00:00:10", IPAddress: "192.0.2.5"})
	require.NoError(t, err)
	assert.Equal(t, first.Node.ID, res.Node.ID)
	assert.NotEqual(t, first.AgentToken, res.AgentToken)
}

func TestAServerOfAClusterCannotBeReplaced(t *testing.T) {
	s := newJoinFixture(t)
	first := joinOnce(t, s, "server", "aa:bb:cc:00:00:20")
	cluster := models.Cluster{Name: "lab"}
	require.NoError(t, s.db.DB().Create(&cluster).Error)
	require.NoError(t, s.db.DB().Model(&models.Node{}).Where("id = ?", first.Node.ID).
		Updates(map[string]interface{}{"cluster_id": cluster.ID, "role": models.NodeRoleMaster}).Error)

	_, jr, err := s.CreateRequest(askToJoin("server", "aa:bb:cc:00:00:20"), "203.0.113.9")
	require.NoError(t, err)
	_, err = s.ApproveRequest(jr.ID, true)
	assert.ErrorIs(t, err, ErrConflict)
	assert.Contains(t, err.Error(), "cluster")
}

func TestTheRequestListSaysWhichNodeAnApprovalWouldReplace(t *testing.T) {
	s := newJoinFixture(t)
	first := joinOnce(t, s, "pi", "aa:bb:cc:00:00:30")
	_, _, err := s.CreateRequest(askToJoin("pi", "aa:bb:cc:00:00:30"), "203.0.113.9")
	require.NoError(t, err)
	_, _, err = s.CreateRequest(askToJoin("fresh", "aa:bb:cc:00:00:31"), "203.0.113.10")
	require.NoError(t, err)

	list, err := s.ListRequests()
	require.NoError(t, err)
	require.Len(t, list, 2)
	require.NotNil(t, list[0].ReplacesNode)
	assert.Equal(t, first.Node.ID, list[0].ReplacesNode.ID)
	assert.Equal(t, "pi", list[0].ReplacesNode.Name)
	assert.Nil(t, list[1].ReplacesNode)
}

func TestAnotherAddressCannotPushOutARealRequest(t *testing.T) {
	s := newJoinFixture(t)
	_, real, err := s.CreateRequest(askToJoin("pi", "aa:bb:cc:00:00:40"), "192.0.2.50")
	require.NoError(t, err)
	_, _, err = s.CreateRequest(askToJoin("pi", "aa:bb:cc:00:00:40"), "203.0.113.66")
	require.NoError(t, err)

	list, err := s.ListRequests()
	require.NoError(t, err)
	require.Len(t, list, 2, "both stay, so the admin sees the clash")
	assert.Equal(t, real.ID, list[0].ID)

	// A retry from the same address still replaces the earlier request.
	_, _, err = s.CreateRequest(askToJoin("pi", "aa:bb:cc:00:00:40"), "192.0.2.50")
	require.NoError(t, err)
	list, _ = s.ListRequests()
	assert.Len(t, list, 2)
}

func TestJoinFieldsAreChecked(t *testing.T) {
	s := newJoinFixture(t)
	for name, req := range map[string]JoinRequest{
		"bad name":    {Name: "a b", MACAddress: "aa:bb:cc:00:00:50", IPAddress: "192.0.2.1"},
		"bad ip":      {Name: "pi", MACAddress: "aa:bb:cc:00:00:50", IPAddress: "x"},
		"bad mac":     {Name: "pi", MACAddress: "zz", IPAddress: "192.0.2.1"},
		"long model":  {Name: "pi", MACAddress: "aa:bb:cc:00:00:50", IPAddress: "192.0.2.1", Model: strings.Repeat("m", 2000)},
		"bad finger":  {Name: "pi", MACAddress: "aa:bb:cc:00:00:50", IPAddress: "192.0.2.1", AgentCertFingerprint: "nothex"},
		"short print": {Name: "pi", MACAddress: "aa:bb:cc:00:00:50", IPAddress: "192.0.2.1", AgentCertFingerprint: "abcd"},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := s.CreateRequest(req, "203.0.113.1")
			assert.ErrorIs(t, err, ErrInvalidInput)
		})
	}
}

func TestTheOfferedCertificateIsPinnedAndAChangeIsShown(t *testing.T) {
	s := newJoinFixture(t)
	pins := NewAgentPins(s.db)
	s.SetAgentPins(pins)

	token, _, err := s.CreateToken("", 0)
	require.NoError(t, err)
	res, err := s.Join(JoinRequest{Token: token, Name: "pi", MACAddress: "aa:bb:cc:00:00:60", IPAddress: "192.0.2.1",
		AgentCertFingerprint: strings.ToUpper(fpA)})
	require.NoError(t, err)
	got, ok := pins.Pin(res.Node.ID)
	require.True(t, ok)
	assert.Equal(t, fpA, got)

	// A re-join offering another certificate is a replacement, shown as such.
	_, _, err = s.CreateRequest(JoinRequest{Name: "pi", MACAddress: "aa:bb:cc:00:00:60", IPAddress: "192.0.2.9", AgentCertFingerprint: fpB}, "203.0.113.2")
	require.NoError(t, err)
	list, err := s.ListRequests()
	require.NoError(t, err)
	require.Len(t, list, 1)
	require.NotNil(t, list[0].ReplacesNode)
	assert.True(t, list[0].ReplacesNode.FingerprintChanged)

	_, err = s.ApproveRequest(list[0].ID, true)
	require.NoError(t, err)
	got, _ = pins.Pin(res.Node.ID)
	assert.Equal(t, fpB, got, "approval pins the new certificate")
}

func TestAReplacementWithoutACertificateClearsThePinButKeepsTheNodeTLSOnly(t *testing.T) {
	s := newJoinFixture(t)
	pins := NewAgentPins(s.db)
	s.SetAgentPins(pins)

	// A node registered before agents served TLS is legacy, and may be reached in plaintext.
	old := joinOnce(t, s, "pi", "aa:bb:cc:00:00:70")
	require.NoError(t, pins.MarkLegacyCutoff())
	assert.True(t, pins.IsLegacy(old.Node))

	// Once it has a pin it is not legacy any more.
	require.NoError(t, pins.SetPin(old.Node.ID, fpA))
	assert.False(t, pins.IsLegacy(old.Node))

	// An admin confirms a replacement that offers no certificate.
	_, _, err := s.CreateRequest(askToJoin("pi", "aa:bb:cc:00:00:70"), "203.0.113.2")
	require.NoError(t, err)
	list, err := s.ListRequests()
	require.NoError(t, err)
	approval, err := s.ApproveRequest(list[0].ID, true)
	require.NoError(t, err)
	assert.True(t, approval.PinCleared, "the admin is told the old pin was removed")

	_, ok := pins.Pin(old.Node.ID)
	assert.False(t, ok, "the old pin is gone")
	assert.False(t, pins.IsLegacy(approval.Node), "a node that has had a pin never gets the plaintext fallback back")
}

func TestAMACStoredInUpperCaseStillCountsAsKnown(t *testing.T) {
	s := newJoinFixture(t)
	// A node created some other way (the admin API) with a dashed, upper-case MAC.
	require.NoError(t, s.db.DB().Create(&models.Node{Name: "admin-made", IPAddress: "192.0.2.3", MACAddress: "AA-BB-CC-00-00-80",
		Status: models.NodeStatusDiscovered, Role: models.NodeRoleWorker}).Error)
	var stored models.Node
	require.NoError(t, s.db.DB().Where("name = ?", "admin-made").First(&stored).Error)
	assert.Equal(t, "aa:bb:cc:00:00:80", stored.MACAddress, "writes are normalised")

	token, _, err := s.CreateToken("", 0)
	require.NoError(t, err)
	_, err = s.Join(JoinRequest{Token: token, Name: "other", MACAddress: "aa:bb:cc:00:00:80", IPAddress: "192.0.2.4"})
	assert.ErrorIs(t, err, ErrConflict)
	_, err = s.Join(JoinRequest{Token: token, Name: "other", MACAddress: "AA:BB:CC:00:00:80", IPAddress: "192.0.2.4"})
	assert.ErrorIs(t, err, ErrConflict, "the spelling of the join does not matter either")
}

func TestAnyReplacedNodeBecomesTLSOnly(t *testing.T) {
	s := newJoinFixture(t)
	pins := NewAgentPins(s.db)
	s.SetAgentPins(pins)
	old := joinOnce(t, s, "pi", "aa:bb:cc:00:00:81") // never pinned
	require.NoError(t, pins.MarkLegacyCutoff())
	assert.True(t, pins.IsLegacy(old.Node))

	_, jr, err := s.CreateRequest(askToJoin("pi", "aa:bb:cc:00:00:81"), "203.0.113.3")
	require.NoError(t, err)
	approval, err := s.ApproveRequest(jr.ID, true)
	require.NoError(t, err)
	assert.False(t, pins.IsLegacy(approval.Node), "a replaced node is TLS-only, pinned or not")
}

func TestARefusalNeverNamesANodeToSomeoneWithoutAValidToken(t *testing.T) {
	s := newJoinFixture(t)
	joinOnce(t, s, "secret-name", "aa:bb:cc:00:00:90")
	_, err := s.Join(JoinRequest{Token: "pijt_nonsense", Name: "x", MACAddress: "aa:bb:cc:00:00:90", IPAddress: "192.0.2.1"})
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "secret-name")
	assert.ErrorIs(t, err, ErrUnauthorized)
}

func TestARefusedReplacementLeavesTheNodeReachableInPlaintext(t *testing.T) {
	s := newJoinFixture(t)
	pins := NewAgentPins(s.db)
	s.SetAgentPins(pins)
	first := joinOnce(t, s, "server", "aa:bb:cc:00:00:a0")
	require.NoError(t, pins.MarkLegacyCutoff())
	cluster := models.Cluster{Name: "lab"}
	require.NoError(t, s.db.DB().Create(&cluster).Error)
	require.NoError(t, s.db.DB().Model(&models.Node{}).Where("id = ?", first.Node.ID).
		Updates(map[string]interface{}{"cluster_id": cluster.ID, "role": models.NodeRoleMaster}).Error)

	_, jr, err := s.CreateRequest(askToJoin("server", "aa:bb:cc:00:00:a0"), "203.0.113.2")
	require.NoError(t, err)
	_, err = s.ApproveRequest(jr.ID, true)
	require.ErrorIs(t, err, ErrConflict)

	var n models.Node
	require.NoError(t, s.db.DB().First(&n, first.Node.ID).Error)
	assert.False(t, n.TLSOnly, "a refused replacement does not mark the node")
	assert.True(t, pins.IsLegacy(&n), "an older node stays reachable")
}

func TestAnEditMadeBeforeAReplacementCannotClearTLSOnly(t *testing.T) {
	s := newJoinFixture(t)
	first := joinOnce(t, s, "pi", "aa:bb:cc:00:00:b0")
	stale := *first.Node // an editor read the node before the replacement

	_, jr, err := s.CreateRequest(askToJoin("pi", "aa:bb:cc:00:00:b0"), "203.0.113.2")
	require.NoError(t, err)
	_, err = s.ApproveRequest(jr.ID, true)
	require.NoError(t, err)

	stale.Name = "renamed"
	require.NoError(t, NewNodeService(s.db, logger.Default()).saveNode(&stale))
	var n models.Node
	require.NoError(t, s.db.DB().First(&n, first.Node.ID).Error)
	assert.True(t, n.TLSOnly, "the stale write did not clear the marker")
	assert.NotEqual(t, first.AgentToken, n.AgentToken, "nor restore the old agent token")
	assert.Equal(t, "192.0.2.1", n.IPAddress)
}
