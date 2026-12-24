package services

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/dsyorkd/pi-controller/internal/fleet/replicated"
	"github.com/dsyorkd/pi-controller/internal/models"
)

// ErrClaimed means another node of the fleet holds the claim.
var ErrClaimed = replicated.ErrClaimed

// processOwner names this controller process in the claims it takes. It is new
// at every start, so a restarted node does not inherit its old claims: they
// run out, or the new process takes the work up again by asking.
var processOwner = func() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("p%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}()

// claimLease takes (or renews) a lease on key for ttl, for owner. Without a
// replicator there is only one node, so it always succeeds. A ttl of zero
// gives the lease up, but only if owner still holds it.
//
// No clock of this node is sent. The leader decides whether the current holder's
// lease ran out, by how long its own monotonic clock has seen the claim without
// a renewal, so a node whose clock is hours off (a small board before NTP syncs)
// can neither steal a live lease nor lose its own.
func claimLease(r Replicator, key, owner string, ttl time.Duration) error {
	if r == nil {
		return nil
	}
	return r.Replicate(replicated.Command{
		Type: replicated.CmdClaimSetting, Key: key, Value: replicated.ClaimValue(owner, ttl, randomNonce()),
	})
}

func randomNonce() string {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

// Leases are renewed this often and last three times as long, so one missed
// renewal does not lose the work.
var (
	leaseRenewEvery = 30 * time.Second
	// startClaimTTL covers the time between taking a node's start and recording
	// that it happened.
	startClaimTTL = 5 * time.Minute
)

// leaseTTL is how long a lease lasts without a renewal.
func leaseTTL() time.Duration { return 3 * leaseRenewEvery }

// leases keeps what this node already runs, so the same install is not watched
// twice here.
type leases struct {
	mu      sync.Mutex
	running map[string]bool
}

func (l *leases) begin(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.running == nil {
		l.running = map[string]bool{}
	}
	if l.running[key] {
		return false
	}
	l.running[key] = true
	return true
}

func (l *leases) end(key string) {
	l.mu.Lock()
	delete(l.running, key)
	l.mu.Unlock()
}

// watchLeased runs fn in the background under a lease named key. Only one node
// of the fleet watches a given install: if another holds the lease, nothing
// starts here. The lease is renewed while fn runs; if it is lost, fn's context
// is cancelled. It reports whether fn started.
func (s *K3sService) watchLeased(key string, fn func(ctx context.Context)) bool {
	if !s.running.begin(key) {
		return false
	}
	if err := claimLease(s.repl, key, processOwner, leaseTTL()); err != nil {
		s.running.end(key)
		if !errors.Is(err, ErrClaimed) {
			s.logger.WithError(err).WithField("lease", key).Warn("Could not take the lease for a K3s install watcher")
		}
		return false
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		ctx, cancel := context.WithCancel(s.ctx)
		defer cancel()
		stop := make(chan struct{})
		var renewing sync.WaitGroup
		if s.repl != nil {
			renewing.Add(1)
			go func() {
				defer renewing.Done()
				t := time.NewTicker(leaseRenewEvery)
				defer t.Stop()
				lastOK := time.Now() // monotonic: the lease was just taken
				for {
					select {
					case <-stop:
						return
					case <-ctx.Done():
						return
					case <-t.C:
						err := claimLease(s.repl, key, processOwner, leaseTTL())
						switch {
						case err == nil:
							lastOK = time.Now()
						case errors.Is(err, ErrClaimed):
							s.logger.WithField("lease", key).Warn("Another node took over this K3s install; stopping here")
							cancel()
							return
						case time.Since(lastOK) >= leaseTTL()-leaseRenewEvery:
							// A network split or an unknown outcome: the lease may have run
							// out and another node may hold it now. Stop before it does the
							// same work.
							s.logger.WithError(err).WithField("lease", key).Warn("Could not renew the lease for a K3s install; stopping here")
							cancel()
							return
						}
					}
				}
			}()
		}
		fn(ctx)
		close(stop)
		renewing.Wait()
		_ = claimLease(s.repl, key, processOwner, 0) // give it up, if still ours
		s.running.end(key)
	}()
	return true
}

func (s *K3sService) clusterLeaseKey(kind string, clusterID uint) string {
	var c models.Cluster
	name := fmt.Sprintf("id%d", clusterID)
	if s.db.DB().Select("name").First(&c, clusterID).Error == nil && c.Name != "" {
		name = c.Name
	}
	return "k3s." + kind + "." + name
}

// nodeRef names a node the same way on every serving node: by MAC address,
// since local ids differ.
func (s *K3sService) nodeRef(nodeID uint) string {
	var n models.Node
	if s.db.DB().Select("mac_address").First(&n, nodeID).Error == nil && n.MACAddress != "" {
		return models.CanonicalMAC(n.MACAddress)
	}
	return fmt.Sprintf("id%d", nodeID)
}

func (s *K3sService) nodeLeaseKey(kind string, nodeID uint) string {
	return "k3s." + kind + "." + s.nodeRef(nodeID)
}
