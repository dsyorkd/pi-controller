package replicated

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/sealed"
	"github.com/dsyorkd/pi-controller/internal/sealed/sealedtest"
)

const (
	secretNodeToken = "agent-token-plain-1"
	secretK3sToken  = "k3s-join-plain-1"
	secretKube      = "kubeconfig-plain-1"
	secretHeld      = "held-token-plain-1"
)

// filesUnder returns every regular file below dir, read whole.
func filesUnder(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	require.NoError(t, filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err != nil || !info.Mode().IsRegular() {
			return err
		}
		b, rerr := os.ReadFile(p)
		out[p] = b
		return rerr
	}))
	return out
}

func writeSecrets(t *testing.T, a *member) {
	t.Helper()
	mustApply(t, a, Command{Type: CmdNodeUpsert, Node: pi("pi-04", mac4, "10.0.0.4")})
	nodeTok := *pi("pi-04", mac4, "10.0.0.4")
	nodeTok.AgentToken = secretNodeToken
	mustApply(t, a, Command{Type: CmdNodeUpsert, Node: &nodeTok})
	mustApply(t, a, Command{Type: CmdClusterUpsert, Cluster: &ClusterRecord{Name: "lab", NodeToken: secretK3sToken, KubeConfig: secretKube}})
	req := RequestRecord{PollHash: "p-seal", MACAddress: "aa:00:00:00:00:09", Name: "pi-09", ExpiresAt: time.Now().Add(time.Hour)}
	mustApply(t, a, Command{Type: CmdRequestCreate, Request: &req})
	mustApply(t, a, Command{Type: CmdRequestApprove, Request: &RequestRecord{PollHash: "p-seal", AgentToken: secretHeld}})
}

func TestTheLogAndItsSnapshotsNeverHoldASecretInPlainText(t *testing.T) {
	sealedtest.Set(t, sealedtest.NewBox("l"), sealedtest.NewRing("f"))
	a, b, c := threeNodes(t, 18700)
	writeSecrets(t, a)
	for _, m := range []*member{a, b, c} {
		require.NoError(t, m.node.r.Snapshot().Error()) // the log is compacted into a snapshot file as well
	}

	for _, m := range []*member{a, b, c} {
		sawEnvelope := false
		for name, data := range filesUnder(t, filepath.Join(m.dir, "raft")) {
			for _, secret := range []string{secretNodeToken, secretK3sToken, secretKube, secretHeld} {
				assert.NotContains(t, string(data), secret, "%s holds a secret in plain text (%s)", name, m.id)
			}
			sawEnvelope = sawEnvelope || strings.Contains(string(data), sealed.EnvelopePrefix)
		}
		assert.True(t, sawEnvelope, "%s: the secrets are in the log as envelopes", m.id)

		// Each member's own database holds them sealed with its local key, and reads them back.
		n, ok := m.nodeByMAC(mac4)
		require.True(t, ok)
		assert.Equal(t, secretNodeToken, n.AgentToken)
		var raw string
		require.NoError(t, m.db.DB().Raw("SELECT agent_token FROM nodes WHERE mac_address = ?", mac4).Scan(&raw).Error)
		assert.True(t, sealed.IsLocal(raw), "the database column is sealed with the member's own key")
		cl, ok := m.cluster("lab")
		require.True(t, ok)
		assert.Equal(t, secretK3sToken, cl.NodeToken)
		assert.Equal(t, secretKube, cl.KubeConfig)
	}
}

func TestAMemberThatCannotOpenAnEnvelopeStoresItAsItIsAndPassesItOn(t *testing.T) {
	sealedtest.Set(t, sealedtest.NewBox("l"), sealedtest.NewRing("f"))
	a := newMember(t, "pi-03", addr(18710), true)
	waitLeader(t, a)

	env, err := sealed.SealRecord(sealed.KindNode, fieldAgentToken, mac4, secretNodeToken)
	require.NoError(t, err)
	id := *pi("pi-04", mac4, "10.0.0.4")
	id.AgentToken = env

	// This member has no fleet key (and no local one yet): applying still works and stores the envelope unchanged.
	sealedtest.Set(t, nil, nil)
	require.NoError(t, NodeStore{DB: a.db.DB()}.Apply(Command{Type: CmdNodeUpsert, Node: &id}))
	var raw string
	require.NoError(t, a.db.DB().Raw("SELECT agent_token FROM nodes WHERE mac_address = ?", mac4).Scan(&raw).Error)
	assert.Equal(t, env, raw)

	// In a list the row is flagged, nothing is blank without a sign, and a snapshot still carries the envelope.
	var nodes []models.Node
	require.NoError(t, a.db.DB().Find(&nodes).Error)
	require.Len(t, nodes, 1)
	assert.True(t, nodes[0].SecretUnreadable)
	assert.Empty(t, nodes[0].AgentToken)
	snap, err := NodeStore{DB: a.db.DB()}.Snapshot()
	require.NoError(t, err)
	var got []NodeIdentity
	require.NoError(t, json.Unmarshal(snap, &got))
	require.Len(t, got, 1)
	assert.Equal(t, env, got[0].AgentToken, "the envelope is passed through, not an empty value")

	// Once it has the fleet key the same row opens, without a local key it is still kept as an envelope on save.
	sealedtest.Set(t, nil, sealedtest.NewRing("f"))
	var n models.Node
	require.NoError(t, a.db.DB().Where("mac_address = ?", mac4).First(&n).Error)
	assert.Equal(t, secretNodeToken, n.AgentToken)
	n.Name = "renamed"
	require.NoError(t, a.db.DB().Save(&n).Error)
	require.NoError(t, a.db.DB().Raw("SELECT agent_token FROM nodes WHERE mac_address = ?", mac4).Scan(&raw).Error)
	assert.True(t, sealed.IsEnvelope(raw), "no plain text is written while there is no local key")
}

func TestAnEnvelopeOpensOnlyForItsOwnRecordAndKey(t *testing.T) {
	sealedtest.Set(t, nil, sealedtest.NewRing("f"))
	env, err := sealed.SealRecord(sealed.KindNode, fieldAgentToken, mac4, "secret")
	require.NoError(t, err)
	got, err := sealed.OpenRecord(sealed.KindNode, fieldAgentToken, mac4, env)
	require.NoError(t, err)
	assert.Equal(t, "secret", got)
	_, err = sealed.OpenRecord(sealed.KindNode, fieldAgentToken, mac5, env)
	assert.Error(t, err, "another record")
	_, err = sealed.OpenRecord(sealed.KindCluster, fieldAgentToken, mac4, env)
	assert.Error(t, err, "another kind")
	sealedtest.Set(t, nil, sealedtest.NewRing("g"))
	_, err = sealed.OpenRecord(sealed.KindNode, fieldAgentToken, mac4, env)
	assert.ErrorContains(t, err, "does not have", "another key id")
	sealedtest.Set(t, nil, nil)
	_, err = sealed.OpenRecord(sealed.KindNode, fieldAgentToken, mac4, env)
	assert.ErrorIs(t, err, sealed.ErrNoFleetKey)
	// Plain text and empty values pass through, and a sealed value is never sealed twice.
	plain, err := sealed.OpenRecord(sealed.KindNode, fieldAgentToken, mac4, "plain")
	require.NoError(t, err)
	assert.Equal(t, "plain", plain)
	sealedtest.Set(t, nil, sealedtest.NewRing("f"))
	again, err := sealed.SealRecord(sealed.KindNode, fieldAgentToken, mac4, env)
	require.NoError(t, err)
	assert.Equal(t, env, again)
	empty, err := sealed.SealRecord(sealed.KindNode, fieldAgentToken, mac4, "")
	require.NoError(t, err)
	assert.Empty(t, empty)
}

func TestAKeyringOpensWhatAnOlderKeySealed(t *testing.T) {
	sealedtest.Set(t, nil, sealedtest.NewRing("o"))
	env, err := sealed.SealRecord(sealed.KindJoin, fieldAgentToken, "p1", "secret")
	require.NoError(t, err)
	both, err := sealed.NewKeyring([]byte(strings.Repeat("n", 32)), []byte(strings.Repeat("o", 32)))
	require.NoError(t, err)
	sealed.UseFleet(both)
	got, err := sealed.OpenRecord(sealed.KindJoin, fieldAgentToken, "p1", env)
	require.NoError(t, err, "the old key stays in the ring until everything sealed with it is sealed again")
	assert.Equal(t, "secret", got)
	fresh, err := sealed.SealRecord(sealed.KindJoin, fieldAgentToken, "p1", "secret")
	require.NoError(t, err)
	assert.Contains(t, fresh, sealed.EnvelopePrefix+sealed.KeyID([]byte(strings.Repeat("n", 32)))+":", "new values use the first key")
}
