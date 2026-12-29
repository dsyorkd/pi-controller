package services

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/rollout"
	"github.com/dsyorkd/pi-controller/internal/rollout/adapters"
)

// ClusterRollbackPlan is what a person is shown before a whole cluster is put back to the K3s it ran before a minor
// upgrade: what will happen, what is lost, and what they must type to say they understand.
type ClusterRollbackPlan struct {
	rollout.MinorBackPlan
	SnapshotTime  string `json:"snapshot_time"`   // when the snapshot was taken, RFC 3339 in UTC
	AgeSeconds    int64  `json:"age_seconds"`     // how long ago that was
	TypeToConfirm string `json:"type_to_confirm"` // the cluster's name: the confirmation is this and the snapshot time
	// Resuming says a rollback was started and stopped partway: the data has been moved, so only finishing it is left.
	Resuming bool     `json:"resuming,omitempty"`
	Warnings []string `json:"warnings"`
}

// EnableClusterRollback sets up the cluster-wide rollback. One engine serves the whole process, so only one rollback
// (or cancel) runs at a time, whatever the cluster. Until it is called the routes answer that rollback is not available.
func (s *UpdateService) EnableClusterRollback(agent RolloutAgent, kube KubeOpsFactory, poll time.Duration) {
	if kube == nil {
		kube = DefaultKubeOpsFactory
	}
	s.minor = &rollout.MinorBackEngine{
		Data:  &adapters.Datastore{Agent: agent, Resolve: func(name string) (*models.Node, error) { return nodeByName(s.db, name) }},
		Store: s.store,
		Maint: s.maint,
		ClusterFor: func(_ context.Context, name string) (rollout.Cluster, error) {
			var c models.Cluster
			if err := s.db.DB().Where("name = ?", name).Take(&c).Error; err != nil {
				return nil, fmt.Errorf("%w: cluster %q", ErrNotFound, name)
			}
			k, err := clusterKube(s.db, kube, &c)
			if err != nil {
				return nil, err
			}
			return &adapters.Kube{Ops: k, Etcd: etcdByName{db: s.db, agent: agent}, Poll: poll}, nil
		},
		Servers: func(_ context.Context, name string) ([]string, error) {
			var c models.Cluster
			if err := s.db.DB().Where("name = ?", name).Take(&c).Error; err != nil {
				return nil, fmt.Errorf("%w: cluster %q", ErrNotFound, name)
			}
			var servers []string
			err := s.db.DB().Model(&models.Node{}).Where("cluster_id = ? AND role = ?", c.ID, models.NodeRoleMaster).Pluck("name", &servers).Error
			return servers, err
		},
		Poll: poll,
		// the restore points of the upgrade that was just undone are no longer needed
		Release: &adapters.Packages{Agent: agent, K3s: agent, Resolve: func(name string) (*models.Node, error) { return nodeByName(s.db, name) }},
	}
}

var errNoClusterRollback = errors.New("putting a whole cluster back is not available on this controller")

// refusal turns what the engine refuses into a conflict the person can read and act on.
func refusal(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, rollout.ErrMinorBackBusy):
		return fmt.Errorf("%w: %v", ErrConflict, err)
	case errors.Is(err, ErrNotFound), errors.Is(err, rollout.ErrNotFound), IsConflict(err), IsAgentUnavailable(err), errors.Is(err, ErrClusterUnreachable):
		return err
	}
	return fmt.Errorf("%w: %v", ErrConflict, err)
}

// ClusterRollbackPlan checks every node and says what a rollback of the whole cluster would do, changing nothing. For a
// rollback that stopped after data was moved it says what is left: finishing it.
func (s *UpdateService) ClusterRollbackPlan(ctx context.Context, id string) (*ClusterRollbackPlan, error) {
	if s.minor == nil {
		return nil, errNoClusterRollback
	}
	r, err := s.store.Load(id)
	if err != nil {
		return nil, err
	}
	var mp *rollout.MinorBackPlan
	resuming := false
	if mb := r.MinorBack; mb != nil && mb.Moved && mb.Holds() {
		resuming = true
		mp = &rollout.MinorBackPlan{Cluster: r.Cluster, Restore: mb.Restore, SnapshotUnix: mb.SnapshotUnix, Servers: mb.Servers, Workers: mb.Workers}
	} else if mp, err = s.minor.Plan(ctx, id); err != nil {
		return nil, refusal(err)
	}
	return s.describe(mp, resuming), nil
}

func (s *UpdateService) describe(mp *rollout.MinorBackPlan, resuming bool) *ClusterRollbackPlan {
	at := time.Unix(mp.SnapshotUnix, 0).UTC()
	p := &ClusterRollbackPlan{MinorBackPlan: *mp, SnapshotTime: at.Format(time.RFC3339), AgeSeconds: int64(time.Since(at).Seconds()), TypeToConfirm: mp.Cluster, Resuming: resuming}
	p.Warnings = []string{
		fmt.Sprintf("The cluster goes back to how it was at %s. Everything that changed in it since then is lost: workloads, settings and data kept in the cluster's own database.", p.SnapshotTime),
		"The cluster's API is down while this runs, and the servers restart one at a time. Workloads on the nodes may stop while their servers are down.",
		fmt.Sprintf("%s restores the snapshot; the other servers set their datastore aside and rejoin. Nothing is deleted: each server keeps the data it had (a folder beside its datastore named db.pictl-... or etcd-old-...).", mp.Restore),
		"If it stops partway, it stays stopped and tells you what is left. It never carries on by itself.",
	}
	if resuming {
		p.Warnings = append([]string{"A rollback was started and stopped partway. Data has already been moved, so it cannot be cancelled any more: confirming again finishes it."}, p.Warnings...)
	}
	return p
}

// ClusterRollback puts the whole cluster back, in the background. The person must have confirmed what the plan showed:
// the cluster's name and the time of the snapshot. The plan is made again now and the confirmation compared with it.
func (s *UpdateService) ClusterRollback(ctx context.Context, actor, id, cluster string, snapshotUnix int64) error {
	if s.minor == nil {
		return errNoClusterRollback
	}
	p, err := s.ClusterRollbackPlan(ctx, id)
	if err != nil {
		return err
	}
	if cluster != p.Cluster || snapshotUnix != p.SnapshotUnix {
		return fmt.Errorf("%w: not confirmed: type the cluster's name (%s) and confirm the snapshot of %s", ErrInvalidInput, p.Cluster, p.SnapshotTime)
	}
	r, err := s.store.Load(id)
	if err != nil {
		return err
	}
	if !s.minorBusy.CompareAndSwap(false, true) { // taken here, before the answer, so of two starts at once the loser gets the 409
		return fmt.Errorf("%w: %v", ErrConflict, rollout.ErrMinorBackBusy)
	}
	settle := s.audit(actor, "cluster_rollback", id, nodeNames(r))
	confirm := rollout.MinorBackConfirm{Cluster: cluster, SnapshotUnix: snapshotUnix}
	s.launch(settle, func(ctx context.Context) error {
		defer s.minorBusy.Store(false)
		return s.minor.Run(ctx, id, confirm)
	}, id)
	return nil
}

// ClusterRollbackCancel gives up a cluster rollback that stopped before any data was moved: the servers that were stopped
// run the K3s they ran. It runs in the background.
func (s *UpdateService) ClusterRollbackCancel(ctx context.Context, actor, id string) error {
	if s.minor == nil {
		return errNoClusterRollback
	}
	r, err := s.store.Load(id)
	if err != nil {
		return err
	}
	switch mb := r.MinorBack; {
	case mb == nil:
		return fmt.Errorf("%w: no cluster rollback was started for %s", ErrConflict, id)
	case mb.Phase == rollout.MinorBackDone || mb.Phase == rollout.MinorBackCancelled:
		return fmt.Errorf("%w: the cluster rollback already ended (%s)", ErrConflict, mb.Phase)
	case mb.Moved:
		return fmt.Errorf("%w: data has already been moved or restored, so it cannot be cancelled: confirm the rollback again to finish it", ErrConflict)
	}
	if !s.minorBusy.CompareAndSwap(false, true) {
		return fmt.Errorf("%w: %v", ErrConflict, rollout.ErrMinorBackBusy)
	}
	settle := s.audit(actor, "cluster_rollback_cancel", id, nodeNames(r))
	s.launch(settle, func(ctx context.Context) error {
		defer s.minorBusy.Store(false)
		return s.minor.Cancel(ctx, id)
	}, id)
	return nil
}
