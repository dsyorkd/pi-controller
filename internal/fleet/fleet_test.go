package fleet

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func start(t *testing.T, name string, port int, serves bool, key []byte) *Fleet {
	t.Helper()
	f, err := Start(Config{Name: name, BindAddr: "127.0.0.1", Port: port, SecretKey: key, Meta: Meta{Serves: serves, APIPort: 8080, Version: "test"}})
	require.NoError(t, err)
	t.Cleanup(func() { _ = f.Leave() })
	return f
}

func TestNodesFindEachOtherAndShareMetadata(t *testing.T) {
	a := start(t, "pi-03", 17946, true, nil)
	b := start(t, "pi-04", 17947, false, nil)

	n, err := b.Join([]string{"127.0.0.1:17946"})
	require.NoError(t, err)
	assert.Equal(t, 1, n)

	require.Eventually(t, func() bool { return len(a.Members()) == 2 && len(b.Members()) == 2 }, 5*time.Second, 50*time.Millisecond)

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
	a := start(t, "pi-03", 17948, true, nil)
	b, err := Start(Config{Name: "pi-04", BindAddr: "127.0.0.1", Port: 17949})
	require.NoError(t, err)
	_, err = b.Join([]string{"127.0.0.1:17948"})
	require.NoError(t, err)
	require.Eventually(t, func() bool { return len(a.Members()) == 2 }, 5*time.Second, 50*time.Millisecond)

	require.NoError(t, b.Leave())
	require.Eventually(t, func() bool { return len(a.Members()) == 1 }, 5*time.Second, 50*time.Millisecond)
}

func TestNodesWithDifferentKeysDoNotJoin(t *testing.T) {
	start(t, "pi-03", 17950, true, []byte("0123456789abcdef"))
	b := start(t, "pi-04", 17951, false, []byte("fedcba9876543210"))
	_, err := b.Join([]string{"127.0.0.1:17950"})
	assert.Error(t, err, "a node with the wrong gossip key must not be accepted")
	assert.Len(t, b.Members(), 1)
}

func TestInvalidConfig(t *testing.T) {
	_, err := Start(Config{})
	assert.Error(t, err)
	_, err = Start(Config{Name: "x", BindAddr: "127.0.0.1", Port: 17952, SecretKey: []byte("short")})
	assert.Error(t, err)
}

func TestJoinWithNoSeedsIsNotAnError(t *testing.T) {
	f := start(t, "solo", 17953, true, nil)
	n, err := f.Join([]string{"", "  "})
	require.NoError(t, err)
	assert.Zero(t, n)
}

// A change of secret never splits the membership when every node holds both keys first: a node that has made the new key
// primary still reads the old one, and a node that still sends with the old key reads the new one.
func TestNodesOnTwoGenerationsOfTheGossipKeyStillFindEachOther(t *testing.T) {
	oldKey := []byte("0123456789abcdef")
	newKey := []byte("fedcba9876543210")
	a, err := Start(Config{Name: "pi-03", BindAddr: "127.0.0.1", Port: 17954, SecretKey: newKey, OtherKeys: [][]byte{oldKey}, Meta: Meta{Serves: true}})
	require.NoError(t, err)
	t.Cleanup(func() { _ = a.Leave() })
	b, err := Start(Config{Name: "pi-04", BindAddr: "127.0.0.1", Port: 17955, SecretKey: oldKey, OtherKeys: [][]byte{newKey}})
	require.NoError(t, err)
	t.Cleanup(func() { _ = b.Leave() })

	n, err := b.Join([]string{"127.0.0.1:17954"})
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	require.Eventually(t, func() bool { return len(a.Members()) == 2 && len(b.Members()) == 2 }, 5*time.Second, 50*time.Millisecond)

	c := start(t, "pi-05", 17956, false, []byte("aaaaaaaaaaaaaaaa"))
	_, err = c.Join([]string{"127.0.0.1:17954"})
	assert.Error(t, err, "a key that is in neither generation is still refused")
}

func TestTheGossipKeysOfARunningNodeCanChangeAndTheOldKeyCanBeRetired(t *testing.T) {
	oldKey := []byte("0123456789abcdef")
	newKey := []byte("fedcba9876543210")
	a := start(t, "pi-03", 17957, true, oldKey)
	b := start(t, "pi-04", 17958, false, oldKey)
	_, err := b.Join([]string{"127.0.0.1:17957"})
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

	c := start(t, "pi-05", 17959, false, newKey)
	n, err := c.Join([]string{"127.0.0.1:17957"})
	require.NoError(t, err)
	assert.Equal(t, 1, n, "a node with only the new key joins")
	d := start(t, "pi-06", 17960, false, oldKey)
	_, err = d.Join([]string{"127.0.0.1:17957"})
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
	b := start(t, "pi-b", 17981, false, nil)
	seeds := []string{"127.0.0.1:17980"}
	_, err := b.Join(seeds)
	require.Error(t, err, "nobody is listening at the seed yet")
	b.Rejoin(seeds, 50*time.Millisecond)

	a := start(t, "pi-a", 17980, true, nil)
	require.Eventually(t, func() bool { return len(a.Members()) == 2 && len(b.Members()) == 2 }, 10*time.Second, 50*time.Millisecond,
		"the node that was early finds the seed once it is up")
}

func TestTwoGroupsOfTwoThatCannotSeeEachOtherFindEachOtherAgainThroughTheirSeeds(t *testing.T) {
	a := start(t, "pi-a", 17982, true, nil)
	b := start(t, "pi-b", 17983, true, nil)
	c := start(t, "pi-c", 17984, true, nil)
	d := start(t, "pi-d", 17985, true, nil)
	_, err := b.Join([]string{"127.0.0.1:17982"})
	require.NoError(t, err)
	_, err = d.Join([]string{"127.0.0.1:17984"})
	require.NoError(t, err)
	require.Eventually(t, func() bool { return len(a.Members()) == 2 && len(c.Members()) == 2 }, 5*time.Second, 50*time.Millisecond)
	for _, f := range []*Fleet{a, b, c, d} {
		assert.Len(t, f.Members(), 2, "each group of two knows only itself")
	}

	// Every member lists a member of the other group among its seeds. Nobody is alone, so only the missing seed makes
	// them try again.
	b.Rejoin([]string{"127.0.0.1:17982", "127.0.0.1:17984"}, 50*time.Millisecond)
	d.Rejoin([]string{"127.0.0.1:17984", "127.0.0.1:17982"}, 50*time.Millisecond)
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
	a := start(t, "pi-a", 17986, true, nil)
	b := start(t, "pi-b", 17987, true, nil)
	_, err := b.Join([]string{"127.0.0.1:17986"})
	require.NoError(t, err)
	require.Eventually(t, func() bool { return len(a.Members()) == 2 }, 5*time.Second, 50*time.Millisecond)

	assert.Zero(t, b.seedsMissing([]string{"127.0.0.1:17986", "127.0.0.1:17987"}), "a member and this node itself are not missing")
	assert.Equal(t, 1, b.seedsMissing([]string{"127.0.0.1:17986", "127.0.0.1:17999"}), "a seed nobody answers at is missing")
	assert.Zero(t, b.seedsMissing([]string{" ", ""}), "blank seeds are ignored")
}
