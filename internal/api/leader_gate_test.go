package api

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/dsyorkd/pi-controller/internal/fleet/replicated"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/services"
)

type fakeRepl struct{}

func (fakeRepl) Replicate(replicated.Command) error { return nil }

type voterOnly struct{}

func (voterOnly) AddVoter(string, string) error    { return nil }
func (voterOnly) AddNonvoter(string, string) error { return nil }
func (voterOnly) RemoveServer(string) error        { return nil }

type fakeLeader struct {
	voterOnly
	leader, caught bool
}

func (f fakeLeader) IsLeader() bool { return f.leader }
func (f fakeLeader) CaughtUp() bool { return f.caught }

func gateOf(t *testing.T, s *Server) services.LeaderGate {
	t.Helper()
	s.logger = logger.Default()
	return s.leaderGate()
}

func TestWithoutReplicationTheGateIsOpen(t *testing.T) {
	assert.True(t, gateOf(t, &Server{}).Open())
}

func TestTheGateIsOpenOnlyOnALeaderThatHasCaughtUp(t *testing.T) {
	for _, c := range []struct {
		leader, caught, open bool
	}{{true, true, true}, {true, false, false}, {false, true, false}, {false, false, false}} {
		s := &Server{replicator: fakeRepl{}, raftNode: fakeLeader{leader: c.leader, caught: c.caught}}
		assert.Equal(t, c.open, gateOf(t, s).Open(), "leader=%v caught up=%v", c.leader, c.caught)
	}
}

// Not knowing is not permission: with replication on and no way to ask, the gate is shut.
func TestTheGateIsShutWhenTheNodeCannotSayWhetherItLeads(t *testing.T) {
	s := &Server{replicator: fakeRepl{}, raftNode: voterOnly{}}
	assert.False(t, gateOf(t, s).Open())
	s = &Server{replicator: fakeRepl{}}
	assert.False(t, gateOf(t, s).Open())
}
