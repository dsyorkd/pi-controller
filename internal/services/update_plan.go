package services

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"github.com/sirupsen/logrus"
	"gorm.io/gorm"

	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/storage"
	"github.com/dsyorkd/pi-controller/internal/updateplan"
	"github.com/dsyorkd/pi-controller/pkg/k8s"
	pb "github.com/dsyorkd/pi-controller/proto"
)

// UpdateAgent is the part of the node agents' client the update plan reads.
type UpdateAgent interface {
	SystemInventory(ctx context.Context, node *models.Node) (*pb.GetSystemInventoryResponse, error)
	PackageVersions(ctx context.Context, node *models.Node, names []string) (*pb.PackageVersionsResponse, error)
	PreviewPackageJob(ctx context.Context, node *models.Node, action string, pkgs []string) (*pb.PackagePreview, error)
	EtcdHealth(ctx context.Context, node *models.Node) (*pb.EtcdHealth, error)
}

// KubeStateReader reads node states from a cluster's Kubernetes API. *k8s.Client satisfies it.
type KubeStateReader interface {
	NodeStates(ctx context.Context) (map[string]k8s.NodeState, error)
}

// KubeStateFactory builds a reader from a kubeconfig.
type KubeStateFactory func(kubeconfig []byte) (KubeStateReader, error)

// DefaultKubeStateFactory connects to the real Kubernetes API.
func DefaultKubeStateFactory(kubeconfig []byte) (KubeStateReader, error) {
	l := logrus.New()
	l.SetLevel(logrus.WarnLevel)
	return k8s.NewClientFromKubeconfig(kubeconfig, l)
}

// liveUpdateSources reads the facts from the database, the agents and Kubernetes.
type liveUpdateSources struct {
	db    *storage.Database
	agent UpdateAgent
	kube  KubeStateFactory
}

func (s *liveUpdateSources) cluster(name string) (*models.Cluster, error) {
	var c models.Cluster
	err := s.db.DB().Where("name = ?", name).Take(&c).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, fmt.Errorf("%w: cluster %q", ErrNotFound, name)
	}
	return &c, err
}

func (s *liveUpdateSources) ClusterNodes(cluster string) ([]models.Node, error) {
	c, err := s.cluster(cluster)
	if err != nil {
		return nil, err
	}
	var nodes []models.Node
	if err := s.db.DB().Where("cluster_id = ?", c.ID).Order("name").Find(&nodes).Error; err != nil {
		return nil, err
	}
	return nodes, nil
}

func (s *liveUpdateSources) Inventory(ctx context.Context, n *models.Node) (*pb.GetSystemInventoryResponse, error) {
	return s.agent.SystemInventory(ctx, n)
}

func (s *liveUpdateSources) PackageVersions(ctx context.Context, n *models.Node, names []string) (*pb.PackageVersionsResponse, error) {
	return s.agent.PackageVersions(ctx, n, names)
}

func (s *liveUpdateSources) PreviewUpgrade(ctx context.Context, n *models.Node, names []string) (*pb.PackagePreview, error) {
	return s.agent.PreviewPackageJob(ctx, n, "upgrade_only", names)
}

func (s *liveUpdateSources) EtcdHealthy(ctx context.Context, n *models.Node) (bool, error) {
	h, err := s.agent.EtcdHealth(ctx, n)
	if err != nil {
		return false, err
	}
	return h.Applicable && h.Healthy && h.Error == "", nil
}

// ServerJoin reads how the server joined its cluster from its agent's K3s status.
func (s *liveUpdateSources) ServerJoin(ctx context.Context, n *models.Node) (bool, bool, error) {
	r, ok := s.agent.(interface {
		K3sStatus(ctx context.Context, node *models.Node, includeCredentials bool) (*pb.GetK3SStatusResponse, error)
	})
	if !ok {
		return false, false, nil
	}
	st, err := r.K3sStatus(ctx, n, false)
	if err != nil {
		return false, false, err
	}
	return st.GetClusterInit(), st.GetJoinKnown(), nil
}

func (s *liveUpdateSources) ServesAPI(n *models.Node) bool { return isLocalNode(n) }

// KubeNodes tries the stored kubeconfig and then the cluster's other servers, the
// same way the other cluster calls do.
func (s *liveUpdateSources) KubeNodes(ctx context.Context, cluster string) (map[string]KubeNodeFact, error) {
	c, err := s.cluster(cluster)
	if err != nil {
		return nil, err
	}
	if s.kube == nil {
		return nil, fmt.Errorf("%w: no Kubernetes connection is configured", ErrClusterUnreachable)
	}
	raw, err := base64.StdEncoding.DecodeString(c.KubeConfig)
	if err != nil || len(raw) == 0 {
		return nil, fmt.Errorf("%w: cluster %q has no usable kubeconfig", ErrClusterUnreachable, c.Name)
	}
	attempts := [][]byte{raw}
	for _, endpoint := range otherServerEndpoints(s.db, c) {
		attempts = append(attempts, []byte(strings.ReplaceAll(string(raw), c.MasterEndpoint, endpoint)))
	}
	var last error
	for _, kc := range attempts {
		r, err := s.kube(kc)
		if err == nil {
			var st map[string]k8s.NodeState
			if st, err = r.NodeStates(ctx); err == nil {
				out := make(map[string]KubeNodeFact, len(st))
				for name, v := range st {
					out[name] = KubeNodeFact{Ready: v.Ready, KubeletVersion: v.KubeletVersion}
				}
				return out, nil
			}
		}
		if _, _, isAPI := k8s.IsAPIError(err); isAPI {
			return nil, err
		}
		last = err
	}
	return nil, fmt.Errorf("%w: %v", ErrClusterUnreachable, last)
}

// UpdatePlanRequest is what a person chooses for a plan. Every field is optional;
// the recommended defaults apply to what is left out.
type UpdatePlanRequest struct {
	Cluster             string          `json:"cluster"`
	Scope               string          `json:"scope,omitempty"` // "security" (default) or "all"
	TargetK3s           string          `json:"target_k3s,omitempty"`
	AllowMinorK3s       bool            `json:"allow_minor_k3s,omitempty"`
	MaxUnavailable      *int            `json:"max_unavailable,omitempty"`
	AutoReboot          *bool           `json:"auto_reboot,omitempty"`
	AllowLowQuorum      bool            `json:"allow_low_quorum,omitempty"`
	ConfirmedAPIHost    bool            `json:"confirmed_api_host,omitempty"`
	ConfirmedNetboot    map[string]bool `json:"confirmed_netboot,omitempty"`
	ConfirmedMigrations map[string]bool `json:"confirmed_migrations,omitempty"`
	AcceptNoRollback    map[string]bool `json:"accept_no_rollback,omitempty"`
	AutoRollbackFailing bool            `json:"auto_rollback_failing,omitempty"`
	SoakSeconds         *int            `json:"soak_seconds,omitempty"`
}

// Options turns the request into planner options, refusing what makes no sense.
func (r UpdatePlanRequest) Options() (updateplan.Options, error) {
	o := updateplan.DefaultOptions()
	switch r.Scope {
	case "", string(updateplan.ScopeSecurity):
	case string(updateplan.ScopeAll):
		o.Scope = updateplan.ScopeAll
	default:
		return o, fmt.Errorf("%w: scope must be \"security\" or \"all\"", ErrInvalidInput)
	}
	if r.MaxUnavailable != nil {
		if *r.MaxUnavailable < 1 || *r.MaxUnavailable > 10 {
			return o, fmt.Errorf("%w: max_unavailable must be between 1 and 10", ErrInvalidInput)
		}
		o.MaxUnavailable = *r.MaxUnavailable
	}
	if r.SoakSeconds != nil {
		if *r.SoakSeconds < 0 || *r.SoakSeconds > 3600 {
			return o, fmt.Errorf("%w: soak_seconds must be between 0 and 3600", ErrInvalidInput)
		}
		o.SoakSeconds = *r.SoakSeconds
	}
	if r.AutoReboot != nil {
		o.AutoReboot = *r.AutoReboot
	}
	o.TargetK3s, o.AllowMinorK3s, o.AllowLowQuorum = r.TargetK3s, r.AllowMinorK3s, r.AllowLowQuorum
	o.ConfirmedAPIHost, o.AutoRollbackFailing = r.ConfirmedAPIHost, r.AutoRollbackFailing
	o.ConfirmedNetboot, o.ConfirmedMigrations, o.AcceptNoRollback = r.ConfirmedNetboot, r.ConfirmedMigrations, r.AcceptNoRollback
	return o, nil
}

// UpdatePlanView is the read-only answer: the facts the plan is built from, the plan,
// and what the facts cannot show yet.
type UpdatePlanView struct {
	Cluster  string             `json:"cluster"`
	Facts    []updateplan.Node  `json:"facts"`
	Plan     updateplan.Plan    `json:"plan"`
	Warnings []string           `json:"warnings"`
	Options  updateplan.Options `json:"options"`
}

// UpdatePlanner builds update plans. It changes nothing.
type UpdatePlanner struct{ src UpdateSources }

// NewUpdatePlanner creates a planner over the live database, agents and Kubernetes.
func NewUpdatePlanner(db *storage.Database, agent UpdateAgent, kube KubeStateFactory) *UpdatePlanner {
	return &UpdatePlanner{src: &liveUpdateSources{db: db, agent: agent, kube: kube}}
}

// Plan reads the cluster's nodes and builds the plan. The server builds the plan
// from facts it read itself; nothing a client sends can add a step.
func (p *UpdatePlanner) Plan(ctx context.Context, req UpdatePlanRequest) (*UpdatePlanView, error) {
	if strings.TrimSpace(req.Cluster) == "" {
		return nil, fmt.Errorf("%w: cluster is required", ErrInvalidInput)
	}
	o, err := req.Options()
	if err != nil {
		return nil, err
	}
	facts, warnings, err := GatherUpdateFacts(ctx, p.src, req.Cluster)
	if err != nil {
		return nil, err
	}
	plan := updateplan.Build(facts, o)
	if warnings == nil {
		warnings = []string{}
	}
	return &UpdatePlanView{Cluster: req.Cluster, Facts: facts, Plan: plan, Warnings: warnings, Options: o}, nil
}
