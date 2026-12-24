package services

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

func newJoinFixture(t *testing.T) *JoinService {
	t.Helper()
	cfg := storage.DefaultConfig()
	cfg.Path = filepath.Join(t.TempDir(), "test.db")
	db, err := storage.New(cfg, logger.Default())
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	return NewJoinService(db, logger.Default())
}

func askToJoin(name, mac string) JoinRequest {
	return JoinRequest{Name: name, MACAddress: mac, IPAddress: "192.0.2.10"}
}

func TestJoinRequestCapsStopFlooding(t *testing.T) {
	s := newJoinFixture(t)

	// One address may hold only a few open requests.
	for i := 0; i < MaxPendingPerAddr; i++ {
		_, _, err := s.CreateRequest(askToJoin("n", "aa:00:00:00:00:0"+string(rune('1'+i))), "203.0.113.5")
		require.NoError(t, err)
	}
	_, _, err := s.CreateRequest(askToJoin("n", "aa:00:00:00:00:09"), "203.0.113.5")
	require.Error(t, err)
	assert.True(t, IsConflict(err))

	// And the total is capped across addresses.
	for i := 0; len(mustList(t, s)) < MaxPendingJoinRequests; i++ {
		_, _, err := s.CreateRequest(askToJoin("n", "bb:00:00:00:00:"+twoDigits(i)), "198.51.100."+twoDigits(i))
		require.NoError(t, err)
	}
	_, _, err = s.CreateRequest(askToJoin("n", "cc:00:00:00:00:01"), "192.0.2.77")
	require.Error(t, err)
	assert.True(t, IsConflict(err))
}

func mustList(t *testing.T, s *JoinService) []models.JoinRequest {
	t.Helper()
	l, err := s.ListRequests()
	require.NoError(t, err)
	return l
}

func twoDigits(i int) string { return string([]byte{byte('0' + i/10), byte('0' + i%10)}) }

func TestJoinRequestRetryReplacesEarlierRequest(t *testing.T) {
	s := newJoinFixture(t)
	_, first, err := s.CreateRequest(askToJoin("pi", "aa:bb:cc:00:00:01"), "203.0.113.9")
	require.NoError(t, err)
	_, second, err := s.CreateRequest(askToJoin("pi", "aa:bb:cc:00:00:01"), "203.0.113.9")
	require.NoError(t, err)
	assert.NotEqual(t, first.ID, second.ID)
	assert.Len(t, mustList(t, s), 1)
}

func TestJoinRequestExpires(t *testing.T) {
	s := newJoinFixture(t)
	poll, jr, err := s.CreateRequest(askToJoin("pi", "aa:bb:cc:00:00:02"), "203.0.113.9")
	require.NoError(t, err)
	require.NoError(t, s.db.DB().Model(&models.JoinRequest{}).Where("id = ?", jr.ID).
		Update("expires_at", time.Now().Add(-time.Minute)).Error)

	p, err := s.Poll(poll)
	require.NoError(t, err)
	assert.Equal(t, "expired", p.Status)
	assert.Empty(t, mustList(t, s))
	_, err = s.Approve(jr.ID)
	assert.True(t, IsConflict(err), "an expired request cannot be approved")
}

func TestJoinRequestApproveKeepsIdentityOfKnownNode(t *testing.T) {
	s := newJoinFixture(t)
	token, _, err := s.CreateToken("", 0)
	require.NoError(t, err)
	joined, err := s.Join(JoinRequest{Token: token, Name: "pi", MACAddress: "aa:bb:cc:00:00:03", IPAddress: "192.0.2.1"})
	require.NoError(t, err)

	poll, jr, err := s.CreateRequest(askToJoin("pi", "aa:bb:cc:00:00:03"), "203.0.113.9")
	require.NoError(t, err)
	_, err = s.Approve(jr.ID)
	assert.ErrorIs(t, err, ErrConflict, "taking over a registered node must be confirmed")
	approval, err := s.ApproveRequest(jr.ID, true)
	require.NoError(t, err)
	assert.Equal(t, joined.Node.ID, approval.Node.ID, "re-joining by request keeps the node")

	p, err := s.Poll(poll)
	require.NoError(t, err)
	require.NotNil(t, p.Result)
	assert.NotEqual(t, joined.AgentToken, p.Result.AgentToken, "the agent token is rotated")
}

func TestJoinPollRejectsUnknownToken(t *testing.T) {
	s := newJoinFixture(t)
	_, err := s.Poll("pirp_unknown")
	assert.ErrorIs(t, err, ErrUnauthorized)
}
