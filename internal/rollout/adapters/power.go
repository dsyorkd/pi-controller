package adapters

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/rollout"
	pb "github.com/dsyorkd/pi-controller/proto"
)

// PowerAgent is the part of the agent client the reboot step needs.
// *agentclient.Client satisfies it.
type PowerAgent interface {
	PlanPower(ctx context.Context, node *models.Node, req *pb.PowerRequest) (*pb.PowerPlan, error)
	ApplyPower(ctx context.Context, node *models.Node, req *pb.PowerRequest) (*pb.PowerStatus, error)
	// SystemInventory tells whether the node boots from the network.
	SystemInventory(ctx context.Context, node *models.Node) (*pb.GetSystemInventoryResponse, error)
}

// Power does the reboot side of the rollout Node interface. The rollout has already
// cordoned and drained the node, so the warnings about what a restart interrupts are
// acknowledged; a refusal from the agent is not.
type Power struct {
	Agent   PowerAgent
	Resolve func(name string) (*models.Node, error)
	Poll    time.Duration
	// AllowNetboot says a person confirmed that this node may be restarted although it
	// boots from the network and may not come back without someone at the machine.
	// Nil means nobody did.
	AllowNetboot func(node string) bool
	// BackTimeout bounds the wait for the node to restart and answer again (default 15 minutes).
	BackTimeout time.Duration

	mu   sync.Mutex
	boot map[string]string // node -> boot id before the restart we asked for
}

// Reboot asks the node to restart and remembers the boot it left.
func (p *Power) Reboot(ctx context.Context, node string) error {
	n, err := p.Resolve(node)
	if err != nil {
		return err
	}
	// Fail closed: a node that boots from the network is restarted only with a person's
	// yes for that node, and one whose boot type cannot be read is not restarted at all.
	inv, err := p.Agent.SystemInventory(ctx, n)
	if err != nil {
		return fmt.Errorf("reboot of %s refused: its boot type could not be read (%w), so it is not known whether it comes back by itself", node, err)
	}
	if inv.GetNetboot() && (p.AllowNetboot == nil || !p.AllowNetboot(node)) {
		return fmt.Errorf("reboot of %s refused: it boots from the network and may not come back without someone at the machine; a person must confirm this node first", node)
	}
	plan, err := p.Agent.PlanPower(ctx, n, &pb.PowerRequest{Action: "reboot"})
	if err != nil {
		return fmt.Errorf("reboot of %s: %w", node, err)
	}
	if plan.GetRefused() != "" {
		return fmt.Errorf("reboot of %s refused: %s", node, plan.GetRefused())
	}
	if plan.GetBootId() == "" {
		return fmt.Errorf("reboot of %s: the node does not report its boot, so a restart could not be told from no restart", node)
	}
	st, err := p.Agent.ApplyPower(ctx, n, &pb.PowerRequest{Action: "reboot", Acknowledge: true, PlanDigest: plan.GetDigest()})
	if err != nil {
		return fmt.Errorf("reboot of %s: %w", node, err)
	}
	old := st.GetBootId()
	if old == "" {
		old = plan.GetBootId()
	}
	p.mu.Lock()
	if p.boot == nil {
		p.boot = map[string]string{}
	}
	p.boot[node] = old
	p.mu.Unlock()
	return nil
}

// CurrentBoot reads the boot the node is on now.
func (p *Power) CurrentBoot(ctx context.Context, node string) (string, error) {
	n, err := p.Resolve(node)
	if err != nil {
		return "", err
	}
	plan, err := p.Agent.PlanPower(ctx, n, &pb.PowerRequest{Action: "reboot"})
	if err != nil {
		return "", err
	}
	if plan.GetBootId() == "" {
		return "", fmt.Errorf("the node does not report its boot")
	}
	return plan.GetBootId(), nil
}

// ExpectNewBoot remembers the boot the node was on before a restart that an earlier
// run asked for, so WaitAgent waits for a different one.
func (p *Power) ExpectNewBoot(node, before string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.boot == nil {
		p.boot = map[string]string{}
	}
	p.boot[node] = before
}

// WaitAgent waits until the node's agent answers from a new boot.
func (p *Power) WaitAgent(ctx context.Context, node string) error {
	n, err := p.Resolve(node)
	if err != nil {
		return err
	}
	p.mu.Lock()
	old := p.boot[node]
	p.mu.Unlock()
	if old == "" {
		return fmt.Errorf("%s: no restart was asked for by this run, so there is nothing to wait for; run the step again", node)
	}
	timeout, poll := p.BackTimeout, p.Poll
	if timeout <= 0 {
		timeout = 15 * time.Minute
	}
	if poll <= 0 {
		poll = 5 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	last := "no answer yet"
	for {
		callCtx, cc := context.WithTimeout(ctx, 10*time.Second)
		plan, err := p.Agent.PlanPower(callCtx, n, &pb.PowerRequest{Action: "reboot"})
		cc()
		switch {
		case err == nil && plan.GetBootId() != "" && plan.GetBootId() != old:
			p.mu.Lock()
			delete(p.boot, node)
			p.mu.Unlock()
			return nil
		case err == nil:
			last = "still the same boot"
		default:
			last = err.Error()
		}
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return fmt.Errorf("%s did not come back from its restart within %s (%s)", node, timeout, last)
			}
			return ctx.Err()
		case <-time.After(poll):
		}
	}
}

// Machine is what the engine drives: packages and K3s through one adapter, restarts through the other.
type Machine struct {
	*Packages
	*Power
}

var _ rollout.Node = Machine{}
var _ rollout.Releaser = Machine{}
var _ rollout.BootTracker = Machine{}
