package testing

import (
	"errors"
	"net"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAFreeGossipPortIsFreeForTCPAndUDP(t *testing.T) {
	port := FreeGossipPort(t)
	l, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	require.NoError(t, err)
	require.NoError(t, l.Close())
	u, err := net.ListenPacket("udp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	require.NoError(t, err)
	require.NoError(t, u.Close())
}

func TestStartingOnAFreePortTriesANewPortWhenTheFirstWasTaken(t *testing.T) {
	var tried []int
	got := WithFreePort(t, func(port int) (string, error) {
		tried = append(tried, port)
		if len(tried) < 3 {
			return "", errors.New("address already in use")
		}
		return "started", nil
	})
	assert.Equal(t, "started", got)
	assert.Len(t, tried, 3, "each failure was retried")
}
