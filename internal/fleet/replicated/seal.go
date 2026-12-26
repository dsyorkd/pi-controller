package replicated

import (
	"gorm.io/gorm"

	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/sealed"
)

// The secrets that travel in replicated records (agent tokens, K3s node tokens, kubeconfigs) are sealed for the
// fleet before they enter the log or a snapshot (sealed.SealRecord), so the log and its snapshots on disk never hold
// them in plain text. A member opens them when it applies a record, and its own models then seal them with its local
// key (see the sealed package). Envelopes are bound to the record's replication key: MAC address, poll hash or name.

const (
	fieldAgentToken = "agent_token"
	fieldNodeToken  = "node_token"
	fieldKubeConfig = "kube_config"
)

// wrapSecrets seals the secrets in a command about to be proposed. The command's records are copied, not changed in
// place, so the caller's values stay as they were.
func wrapSecrets(cmd *Command) error {
	if cmd.Node != nil {
		n := *cmd.Node
		tok, err := sealed.SealRecord(sealed.KindNode, fieldAgentToken, models.CanonicalMAC(n.MACAddress), n.AgentToken)
		if err != nil {
			return err
		}
		n.AgentToken = tok
		cmd.Node = &n
	}
	if cmd.Request != nil {
		r := *cmd.Request
		tok, err := sealed.SealRecord(sealed.KindJoin, fieldAgentToken, r.PollHash, r.AgentToken)
		if err != nil {
			return err
		}
		r.AgentToken = tok
		cmd.Request = &r
	}
	if cmd.Cluster != nil {
		c := *cmd.Cluster
		var err error
		if c.KubeConfig, err = sealed.SealRecord(sealed.KindCluster, fieldKubeConfig, c.Name, c.KubeConfig); err != nil {
			return err
		}
		if c.NodeToken, err = sealed.SealRecord(sealed.KindCluster, fieldNodeToken, c.Name, c.NodeToken); err != nil {
			return err
		}
		cmd.Cluster = &c
	}
	return nil
}

// unwrapNode, unwrapRequest and unwrapCluster decide what this member stores for the secrets of a record it applies:
// the plain value (its models seal it with the local key) when the envelope can be opened and there is a local key,
// otherwise the envelope text unchanged. Applying never fails or blanks on one member alone.
func unwrapNode(id *NodeIdentity) {
	id.AgentToken = sealed.ForStore(sealed.KindNode, fieldAgentToken, models.CanonicalMAC(id.MACAddress), id.AgentToken)
}

func unwrapRequest(r *RequestRecord) {
	r.AgentToken = sealed.ForStore(sealed.KindJoin, fieldAgentToken, r.PollHash, r.AgentToken)
}

func unwrapCluster(c *ClusterRecord) {
	c.KubeConfig = sealed.ForStore(sealed.KindCluster, fieldKubeConfig, c.Name, c.KubeConfig)
	c.NodeToken = sealed.ForStore(sealed.KindCluster, fieldNodeToken, c.Name, c.NodeToken)
}

// recordSecret is the value a snapshot carries for one secret column of a row read through the models. A value the
// models could not open is empty and the row is flagged: the column is then read raw, and passed on when it is an
// envelope (this member could not open it, but it is still the fleet's value). Writing the empty value the model holds
// would erase the secret for the whole fleet. A value that is damaged locally (not an envelope) is not passed on.
// secretRef says where a secret column of a row lives and which record it belongs to.
type secretRef struct {
	table, column string // the database column
	kind, key     string // the replicated record: its kind and replication key
	id            uint   // the row id on this node
	unreadable    bool   // the models could not open the value when the row was read
}

func recordSecret(db *gorm.DB, ref secretRef, value string) (string, error) {
	if value == "" && ref.unreadable {
		raw, err := models.RawSecret(db, ref.table, ref.column, ref.id)
		if err != nil {
			return "", err
		}
		if sealed.IsEnvelope(raw) {
			return raw, nil
		}
		return "", nil
	}
	return sealed.SealRecord(ref.kind, ref.column, ref.key, value)
}
