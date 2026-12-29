// Package adapters connects the rollout engine to the real world: the node
// agents (package upgrades, restore points, downgrades) and the Kubernetes API
// (cordon, drain, Ready, server health). Each side is a small interface, so the
// tests run with fakes.
package adapters

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/rollout"
	"github.com/dsyorkd/pi-controller/internal/updateplan"
	pb "github.com/dsyorkd/pi-controller/proto"
)

// PackageAgent is the part of the agent client the package side needs.
// *agentclient.Client satisfies it.
type PackageAgent interface {
	PackageVersions(ctx context.Context, node *models.Node, names []string) (*pb.PackageVersionsResponse, error)
	SaveRestorePoint(ctx context.Context, node *models.Node, names []string) (*pb.RestorePoint, error)
	StartPackageJob(ctx context.Context, node *models.Node, action string, pkgs []string, allowNetboot bool) (string, error)
	StartPackageRestore(ctx context.Context, node *models.Node, ref string, names []string) (string, error)
	PreviewPackageRestore(ctx context.Context, node *models.Node, ref string, names []string) (*pb.PackagePreview, error)
	PackageJob(ctx context.Context, node *models.Node, jobID string, fromLine int) (*pb.PackageJobStatus, error)
	// PinRestorePoint keeps a restore point from being pruned while a rollout may need it.
	PinRestorePoint(ctx context.Context, node *models.Node, ref, holder string) (*pb.RestorePoint, error)
}

// K3sAgent is the part of the agent client the K3s side needs.
// *agentclient.Client satisfies it.
type K3sAgent interface {
	SaveK3sRestorePoint(ctx context.Context, node *models.Node, restoreID string) (*pb.K3SRestorePoint, error)
	UpgradeK3s(ctx context.Context, node *models.Node, version string) error
	RollbackK3s(ctx context.Context, node *models.Node, restoreID string) error
	PinK3sRestorePoint(ctx context.Context, node *models.Node, restoreID, holder string) error
	UnpinK3sRestorePoint(ctx context.Context, node *models.Node, restoreID string) error
}

// pinHolder names a rollout as the keeper of a restore point.
func pinHolder(rolloutID string) string { return "rollout:" + rolloutID }

var restoreIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// Packages does the package side of the rollout Node interface.
type Packages struct {
	Agent   PackageAgent
	Resolve func(name string) (*models.Node, error)
	// Names is what to upgrade on a node. Nil or empty means everything that is
	// upgradable (the package manager's own "upgrade all").
	Names func(node string) []string
	// AllowNetboot says the person agreed to upgrading a netboot node's packages.
	AllowNetboot func(node string) bool
	Poll         time.Duration

	// K3s and TargetK3s make the K3s steps work; without them a K3s step fails
	// before anything is changed.
	K3s       K3sAgent
	TargetK3s string
	// NodeVersion reads the version the node's kubelet reports. When set, a K3s
	// upgrade or rollback only counts once the node reports the wanted version: a
	// node that has not noticed its own restart still shows the old one, and still
	// shows Ready. VersionTimeout bounds the wait (default 10 minutes).
	NodeVersion    func(ctx context.Context, node string) (string, error)
	VersionTimeout time.Duration
}

// Validate says whether the adapter is complete enough to run a rollout. A K3s
// agent without NodeVersion would let the K3s steps count as done before the node
// reports the new version, so that is refused instead of silently skipping the wait.
func (p *Packages) Validate() error {
	if p.Agent == nil || p.Resolve == nil {
		return errors.New("rollout packages: the agent and the node lookup are required")
	}
	if p.K3s != nil && p.NodeVersion == nil {
		return errors.New("rollout packages: K3s steps need NodeVersion, so the update waits for the node to report the new version")
	}
	return nil
}

// waitVersion waits until the node reports the version. Errors reading it are
// retried until the timeout: the API may be briefly unreachable while the node restarts.
func (p *Packages) waitVersion(ctx context.Context, node, want string) error {
	if p.NodeVersion == nil || want == "" {
		return nil
	}
	timeout := p.VersionTimeout
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	last := "no answer yet"
	for {
		v, err := p.NodeVersion(ctx, node)
		switch {
		case err == nil && v == want:
			return nil
		case err == nil:
			last = "reports " + v
		default:
			last = err.Error()
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s did not report K3s %s in time (%s)", node, want, last)
		case <-time.After(p.poll()):
		}
	}
}

func (p *Packages) poll() time.Duration {
	if p.Poll > 0 {
		return p.Poll
	}
	return 2 * time.Second
}

// SaveRestorePoint saves the old versions on the node. It fails, so that
// nothing is changed, when the node cannot keep them.
func (p *Packages) SaveRestorePoint(ctx context.Context, node, rolloutID string, st updateplan.Step) (*rollout.RestorePoint, error) {
	n, err := p.Resolve(node)
	if err != nil {
		return nil, err
	}
	var names []string
	if p.Names != nil {
		names = p.Names(node)
	}
	rp, err := p.Agent.SaveRestorePoint(ctx, n, names)
	if err != nil {
		return nil, err
	}
	if !rp.GetSupported() {
		return nil, fmt.Errorf("a restore point cannot be made on %s: %s", node, rp.GetUnsupportedReason())
	}
	if rp.GetRef() == "" {
		return nil, fmt.Errorf("nothing could be saved on %s", node)
	}
	out := &rollout.RestorePoint{Ref: rp.GetRef(), SavedAt: time.Now()}
	var missing []string
	for _, e := range rp.GetEntries() {
		if !e.GetSaved() {
			missing = append(missing, e.GetName()+" ("+e.GetNotSavedReason()+")")
			continue
		}
		if e.GetNewVersion() != "" {
			out.Packages = append(out.Packages, fmt.Sprintf("%s %s->%s", e.GetName(), e.GetOldVersion(), e.GetNewVersion()))
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("the old version could not be kept for %s", strings.Join(missing, ", "))
	}
	// Pinned before anything is changed: a later save by another rollout must not prune it.
	// The node page lets a person release it (after asking RolloutActive).
	if _, err := p.Agent.PinRestorePoint(ctx, n, out.Ref, pinHolder(rolloutID)); err != nil {
		return nil, fmt.Errorf("the restore point on %s could not be pinned: %w", node, err)
	}
	if st.K3s {
		if err := p.saveK3s(ctx, n, node, rolloutID, out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// saveK3s keeps the running K3s binary (and the datastore on a server) under the
// rollout's own id. The agent keeps an existing point under the same name, so a
// point that already holds the target version means the id was used before: the
// update stops before anything is changed.
func (p *Packages) saveK3s(ctx context.Context, n *models.Node, node, rolloutID string, out *rollout.RestorePoint) error {
	if p.K3s == nil || p.TargetK3s == "" {
		return fmt.Errorf("K3s on %s cannot be updated: no way to reach its agent or no target version", node)
	}
	if !restoreIDRe.MatchString(rolloutID) {
		return fmt.Errorf("rollout id %q cannot name a K3s restore point", rolloutID)
	}
	kp, err := p.K3s.SaveK3sRestorePoint(ctx, n, rolloutID)
	if err != nil {
		return fmt.Errorf("the K3s restore point on %s was not saved: %w", node, err)
	}
	if kp.GetVersion() == "" {
		return fmt.Errorf("the K3s restore point on %s has no version", node)
	}
	if kp.GetVersion() == p.TargetK3s {
		return fmt.Errorf("the K3s restore point %q on %s already holds the target version %s: it is from an earlier update, not this one", rolloutID, node, kp.GetVersion())
	}
	if err := p.K3s.PinK3sRestorePoint(ctx, n, rolloutID, pinHolder(rolloutID)); err != nil {
		return fmt.Errorf("the K3s restore point on %s could not be pinned: %w", node, err)
	}
	out.K3sBinary, out.K3sRef, out.K3sVersion, out.Snapshot = true, rolloutID, kp.GetVersion(), kp.GetSnapshot()
	return nil
}

// ReleaseRestorePoints lets go of the K3s restore point once the rollout has ended:
// from then on it is cleaned up like any other. The package restore point stays
// pinned until a person releases it on the node page.
func (p *Packages) ReleaseRestorePoints(ctx context.Context, node string, rp *rollout.RestorePoint) error {
	if rp == nil || !rp.K3sBinary || rp.K3sRef == "" || p.K3s == nil {
		return nil
	}
	n, err := p.Resolve(node)
	if err != nil {
		return err
	}
	return p.K3s.UnpinK3sRestorePoint(ctx, n, rp.K3sRef)
}

// UpgradeK3s swaps in the target K3s release on the node and restarts it.
func (p *Packages) UpgradeK3s(ctx context.Context, node string) error {
	if p.K3s == nil || p.TargetK3s == "" {
		return fmt.Errorf("K3s on %s cannot be updated: no way to reach its agent or no target version", node)
	}
	n, err := p.Resolve(node)
	if err != nil {
		return err
	}
	if err := p.K3s.UpgradeK3s(ctx, n, p.TargetK3s); err != nil {
		return err
	}
	return p.waitVersion(ctx, node, p.TargetK3s)
}

// RollbackK3s puts the saved K3s binary back. A restore point without one is an error.
func (p *Packages) RollbackK3s(ctx context.Context, node string, rp *rollout.RestorePoint) error {
	if p.K3s == nil {
		return fmt.Errorf("K3s on %s cannot be rolled back: no way to reach its agent", node)
	}
	if rp == nil || !rp.K3sBinary || rp.K3sRef == "" {
		return fmt.Errorf("no K3s restore point was saved for %s", node)
	}
	n, err := p.Resolve(node)
	if err != nil {
		return err
	}
	if err := p.K3s.RollbackK3s(ctx, n, rp.K3sRef); err != nil {
		return err
	}
	return p.waitVersion(ctx, node, rp.K3sVersion)
}

// UpgradePackages runs the upgrade and waits for the job to end.
func (p *Packages) UpgradePackages(ctx context.Context, node string) error {
	n, err := p.Resolve(node)
	if err != nil {
		return err
	}
	var names []string
	if p.Names != nil {
		names = p.Names(node)
	}
	action := "upgrade_all"
	if len(names) > 0 {
		// Only the named packages: the agent refuses, before changing anything, a plan that would change any other
		// (a new dependency, a kernel), because those are neither in the plan nor in the restore point.
		action = "upgrade_only"
	}
	allow := p.AllowNetboot != nil && p.AllowNetboot(node)
	id, err := p.Agent.StartPackageJob(ctx, n, action, names, allow)
	if err != nil {
		return err
	}
	return p.wait(ctx, n, id)
}

// RollbackPackages puts the upgraded packages back to the saved versions. It
// is a rollback that DID NOT HAPPEN whenever the dry run cannot be read, is
// refused, or would remove anything, and the error says so.
func (p *Packages) RollbackPackages(ctx context.Context, node string, rp *rollout.RestorePoint) error {
	n, err := p.Resolve(node)
	if err != nil {
		return err
	}
	var names []string
	for _, e := range rp.Packages {
		name, _, _ := strings.Cut(e, " ")
		names = append(names, name)
	}
	if len(names) == 0 {
		return nil
	}
	pre, err := p.Agent.PreviewPackageRestore(ctx, n, rp.Ref, names)
	if err != nil {
		return fmt.Errorf("the rollback did not happen: the dry run failed: %w", err)
	}
	if pre.GetRefused() != "" {
		return fmt.Errorf("the rollback did not happen: the node refused it: %s", pre.GetRefused())
	}
	if !pre.GetSimulated() {
		return errors.New("the rollback did not happen: the dry run could not be read")
	}
	if len(pre.GetRemovals()) > 0 {
		return fmt.Errorf("the rollback did not happen: it would also remove %s", pre.GetRemovals()[0].GetName())
	}
	id, err := p.Agent.StartPackageRestore(ctx, n, rp.Ref, names)
	if err != nil {
		return fmt.Errorf("the rollback did not happen: %w", err)
	}
	if err := p.wait(ctx, n, id); err != nil {
		return fmt.Errorf("the rollback failed: %w", err)
	}
	return nil
}

func (p *Packages) wait(ctx context.Context, n *models.Node, id string) error {
	for {
		st, err := p.Agent.PackageJob(ctx, n, id, 0)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		switch st.GetState() {
		case "succeeded":
			return nil
		case "failed":
			msg := st.GetError()
			if msg == "" && len(st.GetLines()) > 0 {
				msg = st.GetLines()[len(st.GetLines())-1]
			}
			return fmt.Errorf("package job %s failed (exit %d): %s", id, st.GetExitCode(), msg)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(p.poll()):
		}
	}
}

// Facts is what the planner needs to know about a node's packages.
type Facts struct {
	RestorePointOK bool     // a restore point can keep every old version this upgrade replaces
	KernelUpdate   bool     // a kernel, firmware or boot loader package is among them
	DataMigrating  []string // packages whose data may not go back with the package
	Reason         string   // why RestorePointOK is false
}

// FactsFromVersions reads an agent's answer about the upgradable packages.
func FactsFromVersions(r *pb.PackageVersionsResponse) Facts {
	f := Facts{RestorePointOK: r.GetRestoreSupported()}
	if !f.RestorePointOK {
		f.Reason = r.GetUnsupportedReason()
		if f.Reason == "" {
			f.Reason = "restore points are not supported on this node"
		}
	}
	for _, pk := range r.GetPackages() {
		if pk.GetCandidateVersion() == pk.GetInstalledVersion() {
			continue // nothing waiting
		}
		if pk.GetOldSource() == "none" && f.RestorePointOK {
			f.RestorePointOK = false
			f.Reason = "the old version of " + pk.GetName() + " can no longer be installed"
		}
		if pk.GetKernelOrFirmware() {
			f.KernelUpdate = true
		}
		if pk.GetMigratesData() {
			f.DataMigrating = append(f.DataMigrating, pk.GetName())
		}
	}
	return f
}
