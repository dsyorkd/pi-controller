package services

import (
	"context"
	"fmt"
	"time"

	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/updateplan"
	pb "github.com/dsyorkd/pi-controller/proto"
)

// KubeNodeFact is what Kubernetes says about one node.
type KubeNodeFact struct {
	Ready          bool
	KubeletVersion string // for K3s, for example v1.34.12+k3s1
}

// UpdateSources is where the facts about a cluster's nodes come from. The planner
// only ever sees what GatherUpdateFacts builds from these, never what a client sends.
type UpdateSources interface {
	// ClusterNodes lists the cluster's nodes (by cluster name).
	ClusterNodes(cluster string) ([]models.Node, error)
	// Inventory asks the node's agent about its system (package manager, waiting updates, netboot).
	Inventory(ctx context.Context, node *models.Node) (*pb.GetSystemInventoryResponse, error)
	// PackageVersions asks the node's agent about at most packageQueryChunk packages.
	PackageVersions(ctx context.Context, node *models.Node, names []string) (*pb.PackageVersionsResponse, error)
	// KubeNodes reads every node of the cluster from its Kubernetes API, by node name.
	KubeNodes(ctx context.Context, cluster string) (map[string]KubeNodeFact, error)
	// EtcdHealthy asks a server's agent whether its own etcd member is healthy.
	EtcdHealthy(ctx context.Context, node *models.Node) (bool, error)
	// ServesAPI says the node is the machine serving this API.
	ServesAPI(node *models.Node) bool
}

const (
	packageQueryChunk = 50
	perNodeFactsLimit = 45 * time.Second
)

// GatherUpdateFacts reads each node of the cluster and builds the planner's input.
// A node that cannot be read is given as not ready, so the plan holds it instead of
// guessing. The warnings say what the facts cannot show yet.
func GatherUpdateFacts(ctx context.Context, src UpdateSources, cluster string) ([]updateplan.Node, []string, error) {
	nodes, err := src.ClusterNodes(cluster)
	if err != nil {
		return nil, nil, err
	}
	if len(nodes) == 0 {
		return nil, nil, fmt.Errorf("%w: cluster %q has no nodes", ErrNotFound, cluster)
	}
	kube, kerr := src.KubeNodes(ctx, cluster)
	var warnings []string
	if kerr != nil {
		warnings = append(warnings, fmt.Sprintf("Kubernetes could not be read (%v): no node counts as ready, so nothing is planned", kerr))
		kube = nil
	}
	out := make([]updateplan.Node, 0, len(nodes))
	for i := range nodes {
		n := &nodes[i]
		f, w := gatherNode(ctx, src, cluster, n, kube)
		out = append(out, f)
		warnings = append(warnings, w...)
	}
	warnings = append(warnings,
		"Which updates are security updates is not reported yet: every waiting update counts as a normal one, so only the scope \"all\" plans packages.",
		"Whether a node needs a reboot is not reported yet: a reboot happens only when the update itself asks for it.")
	return out, warnings, nil
}

func gatherNode(ctx context.Context, src UpdateSources, cluster string, n *models.Node, kube map[string]KubeNodeFact) (updateplan.Node, []string) {
	ctx, cancel := context.WithTimeout(ctx, perNodeFactsLimit)
	defer cancel()
	f := updateplan.Node{Name: n.Name, Arch: n.Architecture, Cluster: cluster, ServesAPI: src.ServesAPI(n)}
	var warns []string
	fail := func(why string, err error) (updateplan.Node, []string) {
		f.Ready = false
		return f, append(warns, fmt.Sprintf("%s: %s (%v); the node is held", n.Name, why, err))
	}

	if n.Role == models.NodeRoleMaster {
		f.Role = updateplan.RoleServer
	} else {
		f.Role = updateplan.RoleWorker
	}
	kf, inKube := kube[n.Name]
	f.Ready = inKube && kf.Ready
	f.K3sVersion = kf.KubeletVersion
	if !inKube {
		warns = append(warns, fmt.Sprintf("%s: Kubernetes does not list this node; the node is held", n.Name))
	}

	inv, err := src.Inventory(ctx, n)
	if err != nil {
		return fail("its agent did not answer", err)
	}
	f.PkgManager = inv.PackageManager
	f.Netboot = inv.Netboot
	if f.Arch == "" {
		f.Arch = inv.Architecture
	}
	names := make([]string, 0, len(inv.Updates))
	for _, u := range inv.Updates {
		names = append(names, u.Name)
	}
	f.OtherUpdates = len(names)
	f.RestorePointOK = true
	if inv.PackageManager != "" {
		f.RestorePointOK = false
		for start := 0; start < len(names) || start == 0; start += packageQueryChunk {
			end := min(start+packageQueryChunk, len(names))
			r, err := src.PackageVersions(ctx, n, names[start:end])
			if err != nil {
				return fail("its package versions could not be read", err)
			}
			f.RestorePointOK = r.RestoreSupported
			for _, p := range r.Packages {
				if p.CandidateVersion == "" || p.CandidateVersion == p.InstalledVersion {
					continue // nothing waits for this package
				}
				if p.KernelOrFirmware {
					f.KernelUpdate = true
				}
				if p.MigratesData {
					f.DataMigrating = append(f.DataMigrating, p.Name)
				}
			}
			if !r.RestoreSupported {
				warns = append(warns, fmt.Sprintf("%s: no restore point is possible (%s)", n.Name, r.UnsupportedReason))
				break
			}
		}
	}
	if f.Role == updateplan.RoleServer {
		ok, err := src.EtcdHealthy(ctx, n)
		if err != nil {
			return fail("its etcd member could not be read", err)
		}
		f.EtcdHealthy = ok
	}
	return f, warns
}
