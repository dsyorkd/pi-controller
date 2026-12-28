package models

import (
	"github.com/dsyorkd/pi-controller/internal/sealed"
	"time"

	"gorm.io/gorm"
)

// Cluster represents a Kubernetes cluster managed by pi-controller
type Cluster struct {
	ID          uint           `json:"id" gorm:"primarykey"`
	Name        string         `json:"name" gorm:"uniqueIndex;not null"`
	Description string         `json:"description"`
	Status      ClusterStatus  `json:"status" gorm:"default:'pending'"`
	Version     string         `json:"version"`
	CreatedAt   time.Time      `json:"created_at"`
	UpdatedAt   time.Time      `json:"updated_at"`
	DeletedAt   gorm.DeletedAt `json:"deleted_at,omitempty" gorm:"index"`

	// Configuration
	KubeConfig     string `json:"-" gorm:"type:text"` // Base64 encoded kubeconfig
	MasterEndpoint string `json:"master_endpoint"`

	// NodeToken is the K3s join token workers present to the server. It is
	// never serialised.
	NodeToken string `json:"-" gorm:"type:text"`

	sealing []sealPending
	// SecretUnreadable is set on a row read in a list whose sealed values could not be opened.
	SecretUnreadable bool `json:"secret_unreadable,omitempty" gorm:"-"`
	// HA is true for a multi-server cluster (embedded etcd): more servers can
	// join its control plane.
	HA bool `json:"ha" gorm:"column:ha;default:false"`
	// Network is the optional pod/service networking applied when the first
	// server is installed. Empty fields mean the K3s defaults.
	Network ClusterNetwork `json:"network" gorm:"serializer:json"`
	// PlannedNodes are nodes chosen when the cluster was defined. They join, in
	// their roles, once the first server is running, and are cleared then.
	PlannedNodes []PlannedNode `json:"planned_nodes" gorm:"serializer:json;column:planned_nodes"`
	// StatusMessage explains the current status, such as why a bootstrap failed.
	StatusMessage string `json:"status_message"`

	// Relationships
	Nodes []Node `json:"nodes,omitempty" gorm:"foreignKey:ClusterID"`
}

// PlannedNode is a node assigned to a cluster before K3s is installed on it.
type PlannedNode struct {
	NodeID uint     `json:"node_id"`
	Role   NodeRole `json:"role"`
}

// ClusterStatus defines the possible states of a cluster
type ClusterStatus string

const (
	ClusterStatusPending      ClusterStatus = "pending"
	ClusterStatusProvisioning ClusterStatus = "provisioning"
	ClusterStatusActive       ClusterStatus = "active"
	ClusterStatusDegraded     ClusterStatus = "degraded"
	ClusterStatusMaintenance  ClusterStatus = "maintenance"
	ClusterStatusFailed       ClusterStatus = "failed"
)

// IsActive returns true if the cluster is in an active state
func (c *Cluster) IsActive() bool {
	return c.Status == ClusterStatusActive
}

// IsBootstrapped reports whether K3s is (or may be) running on the cluster's
// servers: it is active, degraded or in maintenance, or it still holds the
// endpoint and join token of an earlier install. "Degraded" only means a
// health check failed, so it must not lift the guards that protect a live
// cluster (removing its only server, bootstrapping over it).
func (c *Cluster) IsBootstrapped() bool {
	switch c.Status {
	case ClusterStatusActive, ClusterStatusDegraded, ClusterStatusMaintenance:
		return true
	}
	return c.MasterEndpoint != "" && c.NodeToken != ""
}

// MayHaveServer reports whether a K3s server may be running or being installed,
// which is IsBootstrapped plus a bootstrap in progress. Removing a server is
// refused in either case; joining workers still needs IsBootstrapped.
func (c *Cluster) MayHaveServer() bool {
	return c.Status == ClusterStatusProvisioning || c.IsBootstrapped()
}

// IsHealthy returns true if the cluster is in a healthy state
func (c *Cluster) IsHealthy() bool {
	return c.Status == ClusterStatusActive || c.Status == ClusterStatusMaintenance
}

// TableName returns the table name for the Cluster model
func (Cluster) TableName() string {
	return "clusters"
}

func (c *Cluster) sealCols() []sealCol {
	return []sealCol{
		{column: "kube_config", name: "KubeConfig", field: &c.KubeConfig, kind: sealed.KindCluster, key: func() string { return c.Name }},
		{column: "node_token", name: "NodeToken", field: &c.NodeToken, kind: sealed.KindCluster, key: func() string { return c.Name }},
	}
}

// BeforeSave, AfterSave and AfterFind keep the kubeconfig and the node token sealed in the database.
func (c *Cluster) BeforeSave(tx *gorm.DB) error {
	var err error
	c.sealing, err = sealBeforeSave(tx, "clusters", c.ID, c.sealCols(), c.SecretUnreadable)
	return err
}

// AfterSave puts the plain values back into the model.
func (c *Cluster) AfterSave(tx *gorm.DB) error {
	err := sealAfterSave(tx, "clusters", c.ID, c.sealing)
	c.sealing = nil
	return err
}

// AfterFind opens the sealed values.
func (c *Cluster) AfterFind(tx *gorm.DB) error {
	return sealAfterFind(tx, "clusters", c.ID, c.sealCols(), &c.SecretUnreadable)
}
