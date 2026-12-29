package fleet

import (
	"encoding/json"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	testutils "github.com/dsyorkd/pi-controller/internal/testing"
)

// addr is where other nodes reach this one: tests start every node on port 0, so the system picks a port that is
// bound before Start returns and nothing else can take it in between.
func (f *Fleet) addr() string { return net.JoinHostPort("127.0.0.1", strconv.Itoa(f.Port())) }

func start(t *testing.T, name string, serves bool, key []byte) *Fleet {
	t.Helper()
	f, err := Start(Config{Name: name, BindAddr: "127.0.0.1", Port: 0, SecretKey: key, Meta: Meta{Serves: serves, APIPort: 8080, Version: "test"}})
	require.NoError(t, err)
	t.Cleanup(func() { _ = f.Leave() })
	return f
}

// joinAndSee has joiner join seed, and waits until both list both of them.
func joinAndSee(t *testing.T, joiner, seed *Fleet) {
	t.Helper()
	n, err := joiner.Join([]string{seed.addr()})
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	require.Eventually(t, func() bool { return len(seed.Members()) == 2 && len(joiner.Members()) == 2 }, 5*time.Second, 50*time.Millisecond)
}

func TestNodesFindEachOtherAndShareMetadata(t *testing.T) {
	a := start(t, "pi-03", true, nil)
	b := start(t, "pi-04", false, nil)

	joinAndSee(t, b, a)

	got := a.Members()
	assert.Equal(t, "pi-03", got[0].Name)
	assert.True(t, got[0].Self)
	assert.True(t, got[0].Serves)
	assert.Equal(t, 8080, got[0].APIPort)
	assert.Equal(t, "pi-04", got[1].Name)
	assert.False(t, got[1].Self)
	assert.False(t, got[1].Serves)
}

func TestALeavingNodeDisappears(t *testing.T) {
	a := start(t, "pi-03", true, nil)
	b, err := Start(Config{Name: "pi-04", BindAddr: "127.0.0.1", Port: 0})
	require.NoError(t, err)
	_, err = b.Join([]string{a.addr()})
	require.NoError(t, err)
	require.Eventually(t, func() bool { return len(a.Members()) == 2 }, 5*time.Second, 50*time.Millisecond)

	require.NoError(t, b.Leave())
	require.Eventually(t, func() bool { return len(a.Members()) == 1 }, 5*time.Second, 50*time.Millisecond)
}

func TestNodesWithDifferentKeysDoNotJoin(t *testing.T) {
	a := start(t, "pi-03", true, []byte("0123456789abcdef"))
	b := start(t, "pi-04", false, []byte("fedcba9876543210"))
	_, err := b.Join([]string{a.addr()})
	assert.Error(t, err, "a node with the wrong gossip key must not be accepted")
	assert.Len(t, b.Members(), 1)
}

func TestInvalidConfig(t *testing.T) {
	_, err := Start(Config{})
	assert.Error(t, err)
	_, err = Start(Config{Name: "x", BindAddr: "127.0.0.1", Port: 0, SecretKey: []byte("short")})
	assert.Error(t, err)
}

func TestJoinWithNoSeedsIsNotAnError(t *testing.T) {
	f := start(t, "solo", true, nil)
	n, err := f.Join([]string{"", "  "})
	require.NoError(t, err)
	assert.Zero(t, n)
}

// A change of secret never splits the membership when every node holds both keys first: a node that has made the new key
// primary still reads the old one, and a node that still sends with the old key reads the new one.
func TestNodesOnTwoGenerationsOfTheGossipKeyStillFindEachOther(t *testing.T) {
	oldKey := []byte("0123456789abcdef")
	newKey := []byte("fedcba9876543210")
	a, err := Start(Config{Name: "pi-03", BindAddr: "127.0.0.1", Port: 0, SecretKey: newKey, OtherKeys: [][]byte{oldKey}, Meta: Meta{Serves: true}})
	require.NoError(t, err)
	t.Cleanup(func() { _ = a.Leave() })
	b, err := Start(Config{Name: "pi-04", BindAddr: "127.0.0.1", Port: 0, SecretKey: oldKey, OtherKeys: [][]byte{newKey}})
	require.NoError(t, err)
	t.Cleanup(func() { _ = b.Leave() })

	joinAndSee(t, b, a)

	c := start(t, "pi-05", false, []byte("aaaaaaaaaaaaaaaa"))
	_, err = c.Join([]string{a.addr()})
	assert.Error(t, err, "a key that is in neither generation is still refused")
}

func TestTheGossipKeysOfARunningNodeCanChangeAndTheOldKeyCanBeRetired(t *testing.T) {
	oldKey := []byte("0123456789abcdef")
	newKey := []byte("fedcba9876543210")
	a := start(t, "pi-03", true, oldKey)
	b := start(t, "pi-04", false, oldKey)
	_, err := b.Join([]string{a.addr()})
	require.NoError(t, err)
	require.Eventually(t, func() bool { return len(a.Members()) == 2 }, 5*time.Second, 50*time.Millisecond)

	// prepare: both know both keys, still sending with the old one
	require.NoError(t, a.SetKeys(oldKey, newKey))
	require.NoError(t, b.SetKeys(oldKey, newKey))
	// switch one at a time: the other still reads it
	require.NoError(t, a.SetKeys(newKey, oldKey))
	require.Eventually(t, func() bool { return len(b.Members()) == 2 && len(a.Members()) == 2 }, 5*time.Second, 50*time.Millisecond)
	require.NoError(t, b.SetKeys(newKey, oldKey))
	// retire
	require.NoError(t, a.SetKeys(newKey))
	require.NoError(t, b.SetKeys(newKey))

	c := start(t, "pi-05", false, newKey)
	n, err := c.Join([]string{a.addr()})
	require.NoError(t, err)
	assert.Equal(t, 1, n, "a node with only the new key joins")
	d := start(t, "pi-06", false, oldKey)
	_, err = d.Join([]string{a.addr()})
	assert.Error(t, err, "the retired key is no longer accepted")

	var none *Fleet
	assert.Error(t, none.SetKeys(newKey))
}

func TestTheSealedVersionIsGossipedAndOldNodesReportNone(t *testing.T) {
	raw, err := json.Marshal(Meta{Serves: true, SealedVersion: 2})
	require.NoError(t, err)
	var m Meta
	require.NoError(t, json.Unmarshal(raw, &m))
	assert.Equal(t, 2, m.SealedVersion)

	var old Meta
	require.NoError(t, json.Unmarshal([]byte(`{"serves":true,"cmd_version":1}`), &old))
	assert.Zero(t, old.SealedVersion, "a member that does not report one counts as not able")
}

func TestANodeThatStartedBeforeItsSeedKeepsTryingUntilTheSeedIsThere(t *testing.T) {
	// The seed's port has to be known before the seed exists, so it cannot be held open. If another process takes it
	// in between, the seed does not start, and the whole scenario runs again on a new port.
	for attempt := 0; attempt < 5; attempt++ {
		port := testutils.FreeGossipPort(t)
		seeds := []string{net.JoinHostPort("127.0.0.1", strconv.Itoa(port))}
		b := start(t, "pi-b", false, nil)
		_, err := b.Join(seeds)
		require.Error(t, err, "nobody is listening at the seed yet")
		b.Rejoin(seeds, 50*time.Millisecond)

		a, err := Start(Config{Name: "pi-a", BindAddr: "127.0.0.1", Port: port, Meta: Meta{Serves: true, APIPort: 8080, Version: "test"}})
		if err != nil {
			_ = b.Leave()
			continue
		}
		t.Cleanup(func() { _ = a.Leave() })
		require.Eventually(t, func() bool { return len(a.Members()) == 2 && len(b.Members()) == 2 }, 10*time.Second, 50*time.Millisecond,
			"the node that was early finds the seed once it is up")
		return
	}
	require.FailNow(t, "the seed's port was taken five times in a row")
}

func TestTwoGroupsOfTwoThatCannotSeeEachOtherFindEachOtherAgainThroughTheirSeeds(t *testing.T) {
	a := start(t, "pi-a", true, nil)
	b := start(t, "pi-b", true, nil)
	c := start(t, "pi-c", true, nil)
	d := start(t, "pi-d", true, nil)
	_, err := b.Join([]string{a.addr()})
	require.NoError(t, err)
	_, err = d.Join([]string{c.addr()})
	require.NoError(t, err)
	require.Eventually(t, func() bool { return len(a.Members()) == 2 && len(c.Members()) == 2 }, 5*time.Second, 50*time.Millisecond)
	for _, f := range []*Fleet{a, b, c, d} {
		assert.Len(t, f.Members(), 2, "each group of two knows only itself")
	}

	// Every member lists a member of the other group among its seeds. Nobody is alone, so only the missing seed makes
	// them try again.
	b.Rejoin([]string{a.addr(), c.addr()}, 50*time.Millisecond)
	d.Rejoin([]string{c.addr(), a.addr()}, 50*time.Millisecond)
	require.Eventually(t, func() bool {
		for _, f := range []*Fleet{a, b, c, d} {
			if len(f.Members()) != 4 {
				return false
			}
		}
		return true
	}, 10*time.Second, 50*time.Millisecond, "the two groups are one fleet again")
}

func TestASeedThatIsGoneForGoodIsRetriedLessAndLessOftenAndIsCountedAsMissing(t *testing.T) {
	a := start(t, "pi-a", true, nil)
	b := start(t, "pi-b", true, nil)
	_, err := b.Join([]string{a.addr()})
	require.NoError(t, err)
	require.Eventually(t, func() bool { return len(a.Members()) == 2 }, 5*time.Second, 50*time.Millisecond)

	assert.Zero(t, b.seedsMissing([]string{a.addr(), b.addr()}), "a member and this node itself are not missing")
	assert.Equal(t, 1, b.seedsMissing([]string{a.addr(), net.JoinHostPort("127.0.0.1", strconv.Itoa(testutils.FreeGossipPort(t)))}), "a seed nobody answers at is missing")
	assert.Zero(t, b.seedsMissing([]string{" ", ""}), "blank seeds are ignored")
}
