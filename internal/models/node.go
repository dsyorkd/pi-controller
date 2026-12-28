package models

import (
	"github.com/dsyorkd/pi-controller/internal/sealed"
	"time"

	"gorm.io/gorm"
)

// Node represents a Raspberry Pi node in the cluster
type Node struct {
	ID         uint           `json:"id" gorm:"primarykey"`
	Name       string         `json:"name" gorm:"uniqueIndex;not null"`
	IPAddress  string         `json:"ip_address" gorm:"not null"`
	MACAddress string         `json:"mac_address" gorm:"uniqueIndex"`
	Status     NodeStatus     `json:"status" gorm:"default:'discovered'"`
	Role       NodeRole       `json:"role" gorm:"default:'worker'"`
	CreatedAt  time.Time      `json:"created_at"`
	UpdatedAt  time.Time      `json:"updated_at"`
	DeletedAt  gorm.DeletedAt `json:"deleted_at,omitempty" gorm:"index"`

	// Hardware Information
	Architecture string `json:"architecture"`
	Model        string `json:"model"`
	SerialNumber string `json:"serial_number"`
	CPUCores     int    `json:"cpu_cores"`
	Memory       int64  `json:"memory"` // Memory in bytes

	// Kubernetes Information
	ClusterID   *uint  `json:"cluster_id,omitempty"`
	KubeVersion string `json:"kube_version"`
	NodeName    string `json:"node_name"` // Kubernetes node name

	// System Information
	OSVersion     string    `json:"os_version"`
	KernelVersion string    `json:"kernel_version"`
	LastSeen      time.Time `json:"last_seen"`

	// AgentToken is the per-node secret the control plane presents to this
	// node's agent. It is issued when the node joins and never serialised.
	AgentToken string `json:"-" gorm:"column:agent_token"`

	sealing []sealPending
	// SecretUnreadable is set on a row read in a list whose sealed token could not be opened (wrong place or key).
	// Nothing is sent to its agent, and the shared token is not used for it.
	SecretUnreadable bool `json:"secret_unreadable,omitempty" gorm:"-"`

	// TLSOnly is set when a node's record was replaced by a confirmed re-join.
	// Such a node is never reached in plaintext, whatever its age. It is written
	// in the same transaction (or replicated command) as the replacement.
	TLSOnly bool `json:"-" gorm:"column:tls_only;not null;default:false"`

	// Agent lifecycle. AgentSeenAt is when the control plane last got an answer
	// from the node's agent (LastSeen also moves when Kubernetes sees the node
	// Ready, so it cannot tell a dead agent from a live one). MaintenanceUntil
	// is set while the node is in upgrade mode: its agent may be down until then.
	AgentSeenAt      *time.Time `json:"agent_seen_at,omitempty"`
	MaintenanceUntil *time.Time `json:"maintenance_until,omitempty"`
	AgentState       string     `json:"agent_state,omitempty"`
	// K3sCleanupPending marks a node taken out of its cluster while its agent
	// could not be reached: K3s is still installed there and is removed the next
	// time the agent answers.
	K3sCleanupPending bool `json:"-" gorm:"column:k3s_cleanup_pending"`

	// Relationships
	Cluster     *Cluster     `json:"cluster,omitempty" gorm:"foreignKey:ClusterID"`
	GPIODevices []GPIODevice `json:"gpio_devices,omitempty" gorm:"foreignKey:NodeID"`
}

// NodeStatus defines the possible states of a node
type NodeStatus string

const (
	NodeStatusDiscovered   NodeStatus = "discovered"
	NodeStatusProvisioning NodeStatus = "provisioning"
	NodeStatusReady        NodeStatus = "ready"
	NodeStatusNotReady     NodeStatus = "not_ready"
	NodeStatusMaintenance  NodeStatus = "maintenance"
	NodeStatusFailed       NodeStatus = "failed"
	NodeStatusUnknown      NodeStatus = "unknown"
)

// NodeRole defines the role of a node in the cluster
type NodeRole string

const (
	NodeRoleMaster NodeRole = "master"
	NodeRoleWorker NodeRole = "worker"
)

// IsReady returns true if the node is ready to accept workloads
func (n *Node) IsReady() bool {
	return n.Status == NodeStatusReady
}

// IsHealthy returns true if the node is in a healthy state
func (n *Node) IsHealthy() bool {
	return n.Status == NodeStatusReady || n.Status == NodeStatusMaintenance
}

// InMaintenance reports whether the node is in upgrade mode at t.
func (n *Node) InMaintenance(t time.Time) bool {
	return n.MaintenanceUntil != nil && n.MaintenanceUntil.After(t)
}

// IsMaster returns true if the node is a master node
func (n *Node) IsMaster() bool {
	return n.Role == NodeRoleMaster
}

// TableName returns the table name for the Node model
func (Node) TableName() string {
	return "nodes"
}

func (n *Node) sealCols() []sealCol {
	return []sealCol{{column: "agent_token", name: "AgentToken", field: &n.AgentToken, kind: sealed.KindNode, key: func() string { return CanonicalMAC(n.MACAddress) }}}
}

// sealForWrite swaps the plain agent token for its sealed form while the row is written (see the sealed package).
func (n *Node) sealForWrite(tx *gorm.DB) (err error) {
	n.sealing, err = sealBeforeSave(tx, "nodes", n.ID, n.sealCols(), n.SecretUnreadable)
	return err
}

// AfterSave puts the plain token back into the model. BeforeSave (in node_mac.go) does the sealing.
func (n *Node) AfterSave(tx *gorm.DB) error {
	err := sealAfterSave(tx, "nodes", n.ID, n.sealing)
	n.sealing = nil
	return err
}

// AfterFind opens the sealed token.
func (n *Node) AfterFind(tx *gorm.DB) error {
	return sealAfterFind(tx, "nodes", n.ID, n.sealCols(), &n.SecretUnreadable)
}
