package services

import (
	"context"
	"fmt"
	"sync"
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
	// PreviewUpgrade asks the node's agent what upgrading only the named packages would also change.
	PreviewUpgrade(ctx context.Context, node *models.Node, names []string) (*pb.PackagePreview, error)
	// KubeNodes reads every node of the cluster from its Kubernetes API, by node name.
	KubeNodes(ctx context.Context, cluster string) (map[string]KubeNodeFact, error)
	// EtcdHealthy asks a server's agent whether its own etcd member is healthy.
	EtcdHealthy(ctx context.Context, node *models.Node) (bool, error)
	// ServerJoin asks a server's agent how it joined its cluster: started it (--cluster-init) or joined it. known is
	// false when it cannot be told.
	ServerJoin(ctx context.Context, node *models.Node) (clusterInit, known bool, err error)
	// ServesAPI says the node is the machine serving this API.
	ServesAPI(node *models.Node) bool
}

const (
	packageQueryChunk = 50
	factsParallel     = 8
)

// Limits on reading the facts. The API cuts a reply off at 30 seconds, so the whole
// read must end before that, with one down node costing no more than its own limit.
// Variables so tests can shorten them.
var (
	factsTotalLimit   = 24 * time.Second
	factsKubeLimit    = 10 * time.Second
	perNodeFactsLimit = 18 * time.Second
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
	ctx, cancelAll := context.WithTimeout(ctx, factsTotalLimit)
	defer cancelAll()
	kctx, cancelKube := context.WithTimeout(ctx, factsKubeLimit)
	kube, kerr := src.KubeNodes(kctx, cluster)
	cancelKube()
	var warnings []string
	if kerr != nil {
		warnings = append(warnings, fmt.Sprintf("Kubernetes could not be read (%v): no node counts as ready, so nothing is planned", kerr))
		kube = nil
	}
	// The nodes are read side by side, so one that does not answer costs its own limit
	// and not the sum of them.
	out := make([]updateplan.Node, len(nodes))
	warns := make([][]string, len(nodes))
	sem := make(chan struct{}, factsParallel)
	var wg sync.WaitGroup
	for i := range nodes {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int) {
			defer wg.Done()
			defer func() { <-sem }()
			out[i], warns[i] = gatherNode(ctx, src, cluster, &nodes[i], kube)
		}(i)
	}
	wg.Wait()
	for _, w := range warns {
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
	securityName := map[string]bool{}
	for _, u := range inv.Updates {
		names = append(names, u.Name)
		// Only an explicit "other" counts as other: an old agent, or a node that cannot
		// say, reports nothing or "unknown", and that is never taken for "other".
		switch u.Security {
		case "security":
			f.SecurityUpdates++
			f.SecurityPackages = append(f.SecurityPackages, u.Name)
			securityName[u.Name] = true
		case "other":
			f.OtherUpdates++
		default:
			f.UnknownUpdates++
		}
	}
	if len(f.SecurityPackages) > 0 && inv.PackageManager != "" {
		if warn, held := pullInDependencies(ctx, src, n, &f, securityName); warn != "" {
			warns = append(warns, warn)
			if held {
				f.Ready = false
			}
		}
	}
	switch inv.GetRestart().GetState() {
	case "yes":
		f.RebootRequired = true
	case "no":
	default:
		f.RestartUnknown = true // an agent that does not report it, too
	}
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
					if securityName[p.Name] {
						f.SecurityKernel = true
						f.SecurityKernelPackages = append(f.SecurityKernelPackages, p.Name)
					}
				}
				if p.MigratesData {
					f.DataMigrating = append(f.DataMigrating, p.Name)
					if securityName[p.Name] {
						f.SecurityDataMigrating = append(f.SecurityDataMigrating, p.Name)
					}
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
		// Not being able to tell is not an error: the plan says so (a minor upgrade could then not be rolled back whole).
		if init, known, err := src.ServerJoin(ctx, n); err == nil {
			f.ClusterInit, f.JoinKnown = init, known
		}
	}
	return f, warns
}

// namesNotIn returns the names of list that are not in have, in order.
func namesNotIn(have, list []string) []string {
	var out []string
	seen := make(map[string]bool, len(have))
	for _, x := range have {
		seen[x] = true
	}
	for _, x := range list {
		if !seen[x] {
			out = append(out, x)
		}
	}
	return out
}

// maxClosureRounds bounds how often the dry run is repeated while packages pulled in bring in more.
const maxClosureRounds = 4

// pullInDependencies asks the node's package manager what upgrading the security packages would also change. Installed
// packages that are pulled in join the step's names, so they are upgraded and saved in the restore point with the rest;
// new packages are only noted, and the planner refuses the step. A dry run that cannot be read, or that the real run
// would refuse, holds the node (held true) with the reason in warn.
func pullInDependencies(ctx context.Context, src UpdateSources, n *models.Node, f *updateplan.Node, securityName map[string]bool) (warn string, held bool) {
	names := append([]string(nil), f.SecurityPackages...)
	var prev *pb.PackagePreview
	for round := 0; round < maxClosureRounds; round++ {
		if len(names) > updateplan.MaxNamedPackages {
			break // the planner says it is too many; no need to keep asking
		}
		var err error
		prev, err = src.PreviewUpgrade(ctx, n, names)
		if err != nil {
			return fmt.Sprintf("%s: what upgrading its security packages would also change could not be read (%v); the node is held", n.Name, err), true
		}
		if prev.GetRefused() != "" {
			return fmt.Sprintf("%s: upgrading its security packages would be refused: %s; the node is held", n.Name, prev.GetRefused()), true
		}
		added := namesNotIn(names, prev.GetAlsoChanges())
		if len(added) == 0 {
			break
		}
		names = append(names, added...)
		f.PulledIn = append(f.PulledIn, added...)
		for _, x := range added {
			securityName[x] = true
		}
		if round == maxClosureRounds-1 {
			return fmt.Sprintf("%s: upgrading its security packages keeps pulling in more packages; the node is held", n.Name), true
		}
	}
	f.SecurityPackages = names
	f.PulledInInstalls = prev.GetAlsoInstalls()
	return "", false
}
