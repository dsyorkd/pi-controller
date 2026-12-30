// Package agentclient lets the control plane call GPIO operations on a node's
// pi-agent over gRPC.
package agentclient

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/dsyorkd/pi-controller/internal/models"
	pb "github.com/dsyorkd/pi-controller/proto"
)

// Client talks to pi-agents. It keeps one connection per agent address and
// remembers which pins it has already configured on which agent.
type Client struct {
	port    int
	timeout time.Duration
	token   string
	creds   credentials.TransportCredentials
	pins    PinStore
	legacy  func(*models.Node) bool
	// sharedToken says which nodes may be sent the default token (see WithSharedToken).
	sharedToken func(*models.Node) bool
	warn        func(format string, args ...interface{})

	mu         sync.Mutex
	conns      map[string]*agentConn
	configured map[string]pinSetup
	pinLocks   sync.Map // pin key to *sync.Mutex
	swept      time.Time
	clock      func() time.Time // time.Now unless a test sets it
}

// New creates a Client that reaches agents on the given port.
func New(port int, timeout time.Duration, opts ...Option) *Client {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	c := &Client{
		port:       port,
		timeout:    timeout,
		conns:      make(map[string]*agentConn),
		pins:       &MemPins{},
		warn:       func(string, ...interface{}) { /* warnings are dropped unless WithWarn is given */ },
		configured: make(map[string]pinSetup),
	}
	for _, o := range opts {
		o(c)
	}
	return c
}

// Option customises a Client.
type Option func(*Client)

// WithToken sets the default bearer token, used only for legacy nodes (see WithLegacy) that have no token of
// their own.
func WithToken(token string) Option { return func(c *Client) { c.token = token } }

// WithTLS verifies agents' certificates against the given CA bundle.
func WithTLS(creds credentials.TransportCredentials) Option {
	return func(c *Client) { c.creds = creds }
}

// authCtx adds the bearer token for dev's node to the outgoing call.
func (c *Client) authCtx(ctx context.Context, dev *models.GPIODevice) context.Context {
	return c.tokenCtx(ctx, &dev.Node)
}

// WithSharedToken says which nodes may be sent the default token when they have none of their own: those registered
// before nodes had tokens. It is judged from the registration only, never from pins, so it does not change once a node
// has been reached over TLS. Without it the default token is never sent.
func WithSharedToken(f func(*models.Node) bool) Option { return func(c *Client) { c.sharedToken = f } }

// tokenCtx adds a bearer token to the outgoing call: the node's own, or else the client's default token, which only
// a node that WithSharedToken names may be sent. Any other node without a token of its own gets none, so a machine
// someone registers by hand is never handed the shared one.
func (c *Client) tokenCtx(ctx context.Context, node *models.Node) context.Context {
	if node.SecretUnreadable {
		return ctx // its stored token could not be opened: send nothing, and never the shared token
	}
	token := node.AgentToken
	if token == "" && c.sharedToken != nil && c.sharedToken(node) {
		token = c.token
	}
	if token == "" {
		return ctx
	}
	return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
}

// Close closes all agent connections.
func (c *Client) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	var firstErr error
	for addr, conn := range c.conns {
		if err := conn.conn.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		delete(c.conns, addr)
	}
	return firstErr
}

// ReadGPIO reads a pin on the node's agent.
func (c *Client) ReadGPIO(ctx context.Context, nodeAddr string, dev *models.GPIODevice) (int, error) {
	ctx, cancel := context.WithTimeout(c.authCtx(ctx, dev), c.timeout)
	defer cancel()

	addr, agent, err := c.agent(deviceNode(dev), nodeAddr)
	if err != nil {
		return 0, err
	}
	if err := c.ensureConfigured(ctx, addr, agent, dev); err != nil {
		return 0, err
	}

	resp, err := agent.ReadGPIOPin(ctx, &pb.ReadGPIOPinRequest{Pin: int32(dev.PinNumber)})
	if err != nil {
		c.forget(addr, dev.PinNumber)
		return 0, fmt.Errorf("agent %s read pin %d: %w", addr, dev.PinNumber, err)
	}
	return int(resp.Value), nil
}

// WriteGPIO writes a pin on the node's agent.
func (c *Client) WriteGPIO(ctx context.Context, nodeAddr string, dev *models.GPIODevice, value int) error {
	ctx, cancel := context.WithTimeout(c.authCtx(ctx, dev), c.timeout)
	defer cancel()

	addr, agent, err := c.agent(deviceNode(dev), nodeAddr)
	if err != nil {
		return err
	}
	if err := c.ensureConfigured(ctx, addr, agent, dev); err != nil {
		return err
	}

	if _, err := agent.WriteGPIOPin(ctx, &pb.WriteGPIOPinRequest{Pin: int32(dev.PinNumber), Value: int32(value)}); err != nil {
		c.forget(addr, dev.PinNumber)
		return fmt.Errorf("agent %s write pin %d: %w", addr, dev.PinNumber, err)
	}
	return nil
}

// agentConn is one cached connection to an agent.
type agentConn struct {
	conn *grpc.ClientConn
	// legacy marks a plaintext connection to an agent that has no pin yet.
	legacy bool
	at     time.Time
	used   time.Time // last time a call asked for this connection
}

// idleAfter is how long a connection can go unused before it is closed, so a
// node that was removed (or whose address changed) does not keep its connection,
// pin state and locks for the life of the controller.
const idleAfter = 10 * time.Minute

// sweepIdle closes connections nobody has used for idleAfter. c.mu is held.
func (c *Client) sweepIdle(now time.Time) {
	if now.Sub(c.swept) < time.Minute {
		return
	}
	c.swept = now
	for k, ac := range c.conns {
		if now.Sub(ac.used) > idleAfter {
			oc := ac.conn
			time.AfterFunc(c.timeout, func() { _ = oc.Close() }) // calls still running get time to finish
			delete(c.conns, k)
			if i := strings.Index(k, "@"); i >= 0 {
				c.dropPins(k[i+1:])
			}
		}
	}
}

// agent returns the agent's address and a stub, dialing lazily. Agents are
// reached over TLS with a pinned certificate. The one exception is an agent
// that has no pin and does not speak TLS, which is an agent from before this
// change: it is reached in plaintext, with a warning, until it is upgraded.
func (c *Client) agent(node *models.Node, nodeAddr string) (string, pb.PiAgentServiceClient, error) {
	if nodeAddr == "" {
		return "", nil, fmt.Errorf("node has no IP address")
	}
	addr := net.JoinHostPort(nodeAddr, strconv.Itoa(c.port))
	nodeID := node.ID
	key := fmt.Sprintf("%d@%s", nodeID, addr)

	c.mu.Lock()
	defer c.mu.Unlock()

	now := time.Now()
	if c.clock != nil {
		now = c.clock()
	}
	c.sweepIdle(now)
	ac, ok := c.conns[key]
	if ok && ac.legacy && time.Since(ac.at) > legacyRecheck {
		_ = ac.conn.Close()
		delete(c.conns, key)
		ok = false
	}
	if !ok {
		var err error
		ac, err = c.dial(node, addr)
		if err != nil {
			return "", nil, err
		}
		// The node answers at a new address: drop what was kept for the old one.
		prefix := fmt.Sprintf("%d@", nodeID)
		for k, old := range c.conns {
			if strings.HasPrefix(k, prefix) {
				// Calls still running on it get time to finish.
				oc := old.conn
				time.AfterFunc(c.timeout, func() { _ = oc.Close() })
				delete(c.conns, k)
				oldAddr := strings.TrimPrefix(k, prefix)
				c.dropPins(oldAddr)
			}
		}
		c.conns[key] = ac
	}
	ac.used = now
	return addr, pb.NewPiAgentServiceClient(ac.conn), nil
}

func (c *Client) dial(node *models.Node, addr string) (*agentConn, error) {
	nodeID := node.ID
	var creds credentials.TransportCredentials
	legacy := false
	switch {
	case c.creds != nil:
		creds = c.creds
	default:
		fp, pinned := c.pins.Pin(nodeID)
		if !pinned {
			got, err := probe(context.Background(), addr)
			switch {
			case errors.Is(err, errNotTLS) && c.legacy != nil && c.legacy(node):
				// Only a node that was already registered before agents served TLS
				// may be reached in plaintext. Any other node answering without TLS
				// is an error, however the probe failed.
				legacy = true
				c.warn("node %d at %s still serves its agent in plaintext: upgrade it (pi upgrade) so its token and K3s credentials are encrypted", nodeID, addr)
			case errors.Is(err, errNotTLS):
				return nil, fmt.Errorf("dial agent %s: the agent on this node is too old to serve TLS and the node is not allowed to be reached in plaintext. Upgrade the agent on the node (pi upgrade), then try again: %w", addr, err)
			case err != nil:
				return nil, fmt.Errorf("dial agent %s: %w", addr, err)
			default:
				if err := c.pins.SetPin(nodeID, got); err != nil {
					return nil, fmt.Errorf("record the agent certificate pin: %w", err)
				}
				c.warn("node %d: pinned the agent certificate %s on first connection; a node that reports it when it joins is pinned before it is ever contacted", nodeID, got)
				fp = got
			}
		}
		if !legacy {
			creds = pinnedCreds(nodeID, fp)
		}
	}
	opt := grpc.WithTransportCredentials(insecure.NewCredentials())
	if creds != nil {
		opt = grpc.WithTransportCredentials(creds)
	}
	// The agents are on the fleet's own network, so a proxy named in HTTPS_PROXY (which gRPC would otherwise follow for any
	// address NO_PROXY does not list) is never wanted here: through it every agent looks unreachable.
	conn, err := grpc.NewClient(addr, opt, grpc.WithNoProxy(), grpc.WithChainUnaryInterceptor(explainMissingToken))
	if err != nil {
		return nil, fmt.Errorf("dial agent %s: %w", addr, err)
	}
	return &agentConn{conn: conn, legacy: legacy, at: time.Now()}, nil
}

// ensureConfigured configures the pin on the agent before it is used.
// Reconfiguring would reset the pin's value, so it is done only when the pin's
// direction or pull changes. If an operation later fails the pin is forgotten
// and configured again on the next use (for example after the agent restarts).
func (c *Client) ensureConfigured(ctx context.Context, addr string, agent pb.PiAgentServiceClient, dev *models.GPIODevice) error {
	key := pinKey(addr, dev.PinNumber)

	// One caller at a time per pin, so that what is recorded is what the pin
	// was last configured with.
	lock, _ := c.pinLocks.LoadOrStore(key, &sync.Mutex{})
	lock.(*sync.Mutex).Lock()
	defer lock.(*sync.Mutex).Unlock()

	c.mu.Lock()
	applied, done := c.configured[key]
	c.mu.Unlock()
	want := pinSetup{dev.Direction, dev.PullMode}
	if done && applied == want {
		return nil
	}

	resp, err := agent.ConfigureGPIOPin(ctx, &pb.ConfigureGPIOPinRequest{
		Pin:       int32(dev.PinNumber),
		Direction: direction(dev.Direction),
		PullMode:  pullMode(dev.PullMode),
	})
	if err != nil {
		return fmt.Errorf("agent %s configure pin %d: %w", addr, dev.PinNumber, err)
	}
	if !resp.Success {
		return fmt.Errorf("agent %s configure pin %d: %s", addr, dev.PinNumber, resp.Message)
	}

	c.mu.Lock()
	c.configured[key] = want
	c.mu.Unlock()
	return nil
}

// dropPins forgets the pin state and locks kept for an address. c.mu is held.
func (c *Client) dropPins(addr string) {
	prefix := addr + "/"
	for k := range c.configured {
		if strings.HasPrefix(k, prefix) {
			delete(c.configured, k)
		}
	}
	c.pinLocks.Range(func(k, v any) bool {
		// Only a lock nobody holds: deleting one in use would let a later
		// caller take a second lock for the same pin.
		if strings.HasPrefix(k.(string), prefix) && v.(*sync.Mutex).TryLock() {
			c.pinLocks.Delete(k)
			v.(*sync.Mutex).Unlock()
		}
		return true
	})
}

func (c *Client) forget(addr string, pin int) {
	c.mu.Lock()
	delete(c.configured, pinKey(addr, pin))
	c.mu.Unlock()
}

// pinSetup is what a pin was last configured with, so that a changed device
// definition is applied to the hardware.
type pinSetup struct {
	direction models.GPIODirection
	pull      models.GPIOPullMode
}

func pinKey(addr string, pin int) string { return fmt.Sprintf("%s/%d", addr, pin) }

func direction(d models.GPIODirection) pb.AgentGPIODirection {
	if d == models.GPIODirectionOutput {
		return pb.AgentGPIODirection_AGENT_GPIO_DIRECTION_OUTPUT
	}
	return pb.AgentGPIODirection_AGENT_GPIO_DIRECTION_INPUT
}

func pullMode(p models.GPIOPullMode) pb.AgentGPIOPullMode {
	switch p {
	case models.GPIOPullUp:
		return pb.AgentGPIOPullMode_AGENT_GPIO_PULL_MODE_UP
	case models.GPIOPullDown:
		return pb.AgentGPIOPullMode_AGENT_GPIO_PULL_MODE_DOWN
	default:
		return pb.AgentGPIOPullMode_AGENT_GPIO_PULL_MODE_NONE
	}
}

// InstallK3s asks the node's agent to start installing K3s. It returns once the
// agent has accepted the request; poll K3sStatus for progress.
func (c *Client) InstallK3s(ctx context.Context, node *models.Node, req *pb.InstallK3SRequest) error {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return err
	}
	if _, err := stub.InstallK3S(ctx, req); err != nil {
		return fmt.Errorf("agent %s install k3s: %w", node.IPAddress, err)
	}
	return nil
}

// UninstallK3s asks the node's agent to remove K3s.
func (c *Client) UninstallK3s(ctx context.Context, node *models.Node) error {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return err
	}
	if _, err := stub.UninstallK3S(ctx, &pb.UninstallK3SRequest{}); err != nil {
		return fmt.Errorf("agent %s uninstall k3s: %w", node.IPAddress, err)
	}
	return nil
}

// K3sStatus reports the node's K3s state. includeCredentials asks a server
// node for its node token and kubeconfig.
func (c *Client) K3sStatus(ctx context.Context, node *models.Node, includeCredentials bool) (*pb.GetK3SStatusResponse, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.GetK3SStatus(ctx, &pb.GetK3SStatusRequest{IncludeCredentials: includeCredentials})
	if err != nil {
		return nil, fmt.Errorf("agent %s k3s status: %w", node.IPAddress, err)
	}
	return resp, nil
}

// DeployApp asks the node's agent to start deploying a catalog app. It returns
// once the agent has accepted the request; poll AppStatus for progress.
func (c *Client) DeployApp(ctx context.Context, node *models.Node, req *pb.DeployAppRequest) error {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return err
	}
	if _, err := stub.DeployApp(ctx, req); err != nil {
		return fmt.Errorf("agent %s deploy %s: %w", node.IPAddress, req.App, err)
	}
	return nil
}

// RemoveApp asks the node's agent to remove an app.
func (c *Client) RemoveApp(ctx context.Context, node *models.Node, req *pb.RemoveAppRequest) error {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return err
	}
	if _, err := stub.RemoveApp(ctx, req); err != nil {
		return fmt.Errorf("agent %s remove %s: %w", node.IPAddress, req.App, err)
	}
	return nil
}

// AppStatus reports whether an app is deployed on the node and how it is doing.
func (c *Client) AppStatus(ctx context.Context, node *models.Node, app string) (*pb.GetAppStatusResponse, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.GetAppStatus(ctx, &pb.GetAppStatusRequest{App: app})
	if err != nil {
		return nil, fmt.Errorf("agent %s status of %s: %w", node.IPAddress, app, err)
	}
	return resp, nil
}

// NetworkInfo asks the node's agent for its interfaces, gateway and neighbours.
func (c *Client) NetworkInfo(ctx context.Context, node *models.Node) (*pb.GetNetworkInfoResponse, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.GetNetworkInfo(ctx, &pb.GetNetworkInfoRequest{})
	if err != nil {
		return nil, fmt.Errorf("agent %s network info: %w", node.IPAddress, err)
	}
	return resp, nil
}

// SystemInventory asks the node's agent for its disks, mounts, services,
// pending updates, time sync and DNS. The agent only reads.
func (c *Client) SystemInventory(ctx context.Context, node *models.Node) (*pb.GetSystemInventoryResponse, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), 2*c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.GetSystemInventory(ctx, &pb.GetSystemInventoryRequest{})
	if err != nil {
		return nil, fmt.Errorf("agent %s system inventory: %w", node.IPAddress, err)
	}
	return resp, nil
}

// PlanPower asks what a reboot or shutdown would interrupt.
func (c *Client) PlanPower(ctx context.Context, node *models.Node, req *pb.PowerRequest) (*pb.PowerPlan, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.PlanPower(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("agent %s plan power: %w", node.IPAddress, err)
	}
	return resp, nil
}

// ApplyPower schedules a reboot or shutdown.
func (c *Client) ApplyPower(ctx context.Context, node *models.Node, req *pb.PowerRequest) (*pb.PowerStatus, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.ApplyPower(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("agent %s power: %w", node.IPAddress, err)
	}
	return resp, nil
}

// PlanFormat reads a disk and says what formatting it would destroy; nothing is written.
func (c *Client) PlanFormat(ctx context.Context, node *models.Node, req *pb.FormatRequest) (*pb.FormatPlan, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.PlanFormat(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("agent %s plan format: %w", node.IPAddress, err)
	}
	return resp, nil
}

// formatTimeout is how long a format may take: a filesystem on a big disk can need minutes.
const formatTimeout = 12 * time.Minute

// ApplyFormat erases a disk and makes a new filesystem on it.
func (c *Client) ApplyFormat(ctx context.Context, node *models.Node, req *pb.FormatRequest) (*pb.FormatResult, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), formatTimeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.ApplyFormat(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("agent %s format: %w", node.IPAddress, err)
	}
	return resp, nil
}

// PlanPartition says what a partition change would do and whether it is allowed; nothing is written.
func (c *Client) PlanPartition(ctx context.Context, node *models.Node, req *pb.PartitionRequest) (*pb.PartitionPlan, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.PlanPartition(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("agent %s plan partition: %w", node.IPAddress, err)
	}
	return resp, nil
}

// ApplyPartition makes one partition change, with the table saved first.
func (c *Client) ApplyPartition(ctx context.Context, node *models.Node, req *pb.PartitionRequest) (*pb.PartitionResult, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), 3*time.Minute)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.ApplyPartition(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("agent %s partition: %w", node.IPAddress, err)
	}
	return resp, nil
}

// PlanLvm says what an LVM change would do and whether it is allowed; nothing is written.
func (c *Client) PlanLvm(ctx context.Context, node *models.Node, req *pb.LvmRequest) (*pb.LvmPlan, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), 2*c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.PlanLvm(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("agent %s lvm plan: %w", node.IPAddress, err)
	}
	return resp, nil
}

// ApplyLvm makes one LVM change.
func (c *Client) ApplyLvm(ctx context.Context, node *models.Node, req *pb.LvmRequest) (*pb.LvmResult, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), 7*time.Minute)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.ApplyLvm(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("agent %s lvm: %w", node.IPAddress, err)
	}
	return resp, nil
}

// PlanRaid says what a RAID change would do and whether it is allowed; nothing is written.
func (c *Client) PlanRaid(ctx context.Context, node *models.Node, req *pb.RaidRequest) (*pb.RaidPlan, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), 2*c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.PlanRaid(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("agent %s raid plan: %w", node.IPAddress, err)
	}
	return resp, nil
}

// ApplyRaid makes one RAID change.
func (c *Client) ApplyRaid(ctx context.Context, node *models.Node, req *pb.RaidRequest) (*pb.RaidResult, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), 4*time.Minute)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.ApplyRaid(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("agent %s raid: %w", node.IPAddress, err)
	}
	return resp, nil
}

// ServiceAction runs one validated systemd action on the node.
func (c *Client) ServiceAction(ctx context.Context, node *models.Node, unit, action string) (*pb.ServiceInfo, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), 2*c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.ServiceAction(ctx, &pb.ServiceActionRequest{Unit: unit, Action: action})
	if err != nil {
		return nil, fmt.Errorf("agent %s service %s: %w", node.IPAddress, action, err)
	}
	return resp.GetService(), nil
}

// The agent serves at most maxLogLines journal lines per request.
const (
	maxLogLines     = 1000
	defaultLogLines = 200
)

// ServiceLogs returns the newest journal lines of one service on the node.
func (c *Client) ServiceLogs(ctx context.Context, node *models.Node, unit string, lines int) ([]string, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), 2*c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	if lines < 1 || lines > maxLogLines {
		lines = defaultLogLines
	}
	resp, err := stub.GetServiceLogs(ctx, &pb.GetServiceLogsRequest{Unit: unit, Lines: int32(lines)})
	if err != nil {
		return nil, fmt.Errorf("agent %s service logs: %w", node.IPAddress, err)
	}
	return resp.GetLines(), nil
}

// DiskHealth reads the SMART health of the node's disks.
func (c *Client) DiskHealth(ctx context.Context, node *models.Node, refresh bool) (*pb.GetDiskHealthResponse, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), 3*c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.GetDiskHealth(ctx, &pb.GetDiskHealthRequest{Refresh: refresh})
	if err != nil {
		return nil, fmt.Errorf("agent %s disk health: %w", node.IPAddress, err)
	}
	return resp, nil
}

// Firewall reads the node's firewall and what is listening on it.
func (c *Client) Firewall(ctx context.Context, node *models.Node) (*pb.GetFirewallResponse, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), 3*c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.GetFirewall(ctx, &pb.GetFirewallRequest{})
	if err != nil {
		return nil, fmt.Errorf("agent %s firewall: %w", node.IPAddress, err)
	}
	return resp, nil
}

// StartPackageJob starts a package action on the node and returns the job id.
func (c *Client) StartPackageJob(ctx context.Context, node *models.Node, action string, pkgs []string, allowNetboot bool) (string, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return "", err
	}
	resp, err := stub.StartPackageJob(ctx, &pb.StartPackageJobRequest{Action: action, Packages: pkgs, AllowNetboot: allowNetboot})
	if err != nil {
		return "", fmt.Errorf("agent %s package job: %w", node.IPAddress, err)
	}
	return resp.GetJobId(), nil
}

// PreviewPackageJob asks the node what a package request would remove, without running it.
func (c *Client) PreviewPackageJob(ctx context.Context, node *models.Node, action string, pkgs []string) (*pb.PackagePreview, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.PreviewPackageJob(ctx, &pb.StartPackageJobRequest{Action: action, Packages: pkgs})
	if err != nil {
		return nil, fmt.Errorf("agent %s package preview: %w", node.IPAddress, err)
	}
	return resp, nil
}

// PackageVersions asks the node which versions of packages are installed, what an upgrade would bring and whether the
// installed version could be installed again. No names means every upgradable package.
func (c *Client) PackageVersions(ctx context.Context, node *models.Node, names []string) (*pb.PackageVersionsResponse, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), 2*time.Minute)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.GetPackageVersions(ctx, &pb.GetPackageVersionsRequest{Packages: names})
	if err != nil {
		return nil, fmt.Errorf("agent %s package versions: %w", node.IPAddress, err)
	}
	return resp, nil
}

// SaveRestorePoint has the node write down the installed versions of packages and keep copies of the old packages.
// It can download packages, so it is given minutes, not seconds.
func (c *Client) SaveRestorePoint(ctx context.Context, node *models.Node, names []string) (*pb.RestorePoint, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), 15*time.Minute)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.SaveRestorePoint(ctx, &pb.SaveRestorePointRequest{Packages: names})
	if err != nil {
		return nil, fmt.Errorf("agent %s restore point: %w", node.IPAddress, err)
	}
	return resp, nil
}

// StartPackageRestore starts a package job that puts the named packages back to the versions in a restore point and
// returns the job id (read it with the package job calls).
func (c *Client) StartPackageRestore(ctx context.Context, node *models.Node, ref string, names []string) (string, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return "", err
	}
	resp, err := stub.StartPackageJob(ctx, &pb.StartPackageJobRequest{Action: "downgrade", Packages: names, RestoreRef: ref})
	if err != nil {
		return "", fmt.Errorf("agent %s package restore: %w", node.IPAddress, err)
	}
	return resp.GetJobId(), nil
}

// PreviewPackageRestore is the package manager's own dry run of putting packages back to a restore point's versions.
func (c *Client) PreviewPackageRestore(ctx context.Context, node *models.Node, ref string, names []string) (*pb.PackagePreview, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), 3*c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.PreviewPackageJob(ctx, &pb.StartPackageJobRequest{Action: "downgrade", Packages: names, RestoreRef: ref})
	if err != nil {
		return nil, fmt.Errorf("agent %s package restore preview: %w", node.IPAddress, err)
	}
	return resp, nil
}

// PlanSystemChange asks the node what a change to its time, name or DNS would do.
func (c *Client) PlanSystemChange(ctx context.Context, node *models.Node, ch *pb.SystemChange) (*pb.SystemChangePlan, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.PlanSystemChange(ctx, ch)
	if err != nil {
		return nil, fmt.Errorf("agent %s plan change: %w", node.IPAddress, err)
	}
	return resp, nil
}

// ApplySystemChange applies a change; the agent rolls it back unless it is confirmed in time.
func (c *Client) ApplySystemChange(ctx context.Context, node *models.Node, ch *pb.SystemChange, confirmSeconds int) (*pb.SystemChangeStatus, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.ApplySystemChange(ctx, &pb.ApplySystemChangeRequest{Change: ch, ConfirmSeconds: clampInt32(confirmSeconds)})
	if err != nil {
		return nil, fmt.Errorf("agent %s apply change: %w", node.IPAddress, err)
	}
	return resp, nil
}

// SSH reads how the node's sshd is set up and who can log in.
func (c *Client) SSH(ctx context.Context, node *models.Node) (*pb.GetSSHResponse, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), 4*c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.GetSSH(ctx, &pb.GetSSHRequest{})
	if err != nil {
		return nil, fmt.Errorf("agent %s ssh: %w", node.IPAddress, err)
	}
	return resp, nil
}

// Security reads the node's security posture: automatic updates, failed logins, intrusion blocking, MAC, sudo and accounts.
func (c *Client) Security(ctx context.Context, node *models.Node) (*pb.GetSecurityResponse, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), 4*c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.GetSecurity(ctx, &pb.GetSecurityRequest{})
	if err != nil {
		return nil, fmt.Errorf("agent %s security: %w", node.IPAddress, err)
	}
	return resp, nil
}

// Sensors reads temperatures, fans, voltages, power and throttling.
func (c *Client) Sensors(ctx context.Context, node *models.Node) (*pb.GetSensorsResponse, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), 2*c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.GetSensors(ctx, &pb.GetSensorsRequest{})
	if err != nil {
		return nil, fmt.Errorf("agent %s sensors: %w", node.IPAddress, err)
	}
	return resp, nil
}

// Sysctl reads the kernel settings the page offers.
func (c *Client) Sysctl(ctx context.Context, node *models.Node) (*pb.GetSysctlResponse, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), 2*c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.GetSysctl(ctx, &pb.GetSysctlRequest{})
	if err != nil {
		return nil, fmt.Errorf("agent %s sysctl: %w", node.IPAddress, err)
	}
	return resp, nil
}

// Hosts reads the node's hosts file.
func (c *Client) Hosts(ctx context.Context, node *models.Node) (*pb.GetHostsResponse, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.GetHosts(ctx, &pb.GetHostsRequest{})
	if err != nil {
		return nil, fmt.Errorf("agent %s hosts: %w", node.IPAddress, err)
	}
	return resp, nil
}

// Swap reads the node's swap areas.
func (c *Client) Swap(ctx context.Context, node *models.Node) (*pb.GetSwapResponse, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.GetSwap(ctx, &pb.GetSwapRequest{})
	if err != nil {
		return nil, fmt.Errorf("agent %s swap: %w", node.IPAddress, err)
	}
	return resp, nil
}

// Locale reads the node's language and console keyboard layout.
func (c *Client) Locale(ctx context.Context, node *models.Node) (*pb.GetLocaleResponse, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.GetLocale(ctx, &pb.GetLocaleRequest{})
	if err != nil {
		return nil, fmt.Errorf("agent %s locale: %w", node.IPAddress, err)
	}
	return resp, nil
}

// Modules reads the node's loaded kernel modules and those kept across restarts.
func (c *Client) Modules(ctx context.Context, node *models.Node) (*pb.GetModulesResponse, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.GetModules(ctx, &pb.GetModulesRequest{})
	if err != nil {
		return nil, fmt.Errorf("agent %s modules: %w", node.IPAddress, err)
	}
	return resp, nil
}

// Devices reads the node's USB and PCI devices.
func (c *Client) Devices(ctx context.Context, node *models.Node) (*pb.GetDevicesResponse, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.GetDevices(ctx, &pb.GetDevicesRequest{})
	if err != nil {
		return nil, fmt.Errorf("agent %s devices: %w", node.IPAddress, err)
	}
	return resp, nil
}

// StorageLayout reads the node's partition tables, LVM volumes and software RAID arrays.
func (c *Client) StorageLayout(ctx context.Context, node *models.Node) (*pb.GetStorageLayoutResponse, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.GetStorageLayout(ctx, &pb.GetStorageLayoutRequest{})
	if err != nil {
		return nil, fmt.Errorf("agent %s storage layout: %w", node.IPAddress, err)
	}
	return resp, nil
}

// Firmware reads the node's BIOS, UEFI or bootloader version and the updates on offer.
func (c *Client) Firmware(ctx context.Context, node *models.Node) (*pb.GetFirmwareResponse, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.GetFirmware(ctx, &pb.GetFirmwareRequest{})
	if err != nil {
		return nil, fmt.Errorf("agent %s firmware: %w", node.IPAddress, err)
	}
	return resp, nil
}

// ListFiles lists one folder on the node, for the file browser.
func (c *Client) ListFiles(ctx context.Context, node *models.Node, dir string) (*pb.ListFilesResponse, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.ListFiles(ctx, &pb.ListFilesRequest{Path: dir})
	if err != nil {
		return nil, fmt.Errorf("agent %s list files: %w", node.IPAddress, err)
	}
	return resp, nil
}

// ReadFile reads one text file on the node, for the file browser.
func (c *Client) ReadFile(ctx context.Context, node *models.Node, file string) (*pb.ReadFileResponse, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.ReadFile(ctx, &pb.ReadFileRequest{Path: file})
	if err != nil {
		return nil, fmt.Errorf("agent %s read file: %w", node.IPAddress, err)
	}
	return resp, nil
}

// AccessControl reads the node's SELinux and AppArmor state.
func (c *Client) AccessControl(ctx context.Context, node *models.Node) (*pb.GetAccessControlResponse, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.GetAccessControl(ctx, &pb.GetAccessControlRequest{})
	if err != nil {
		return nil, fmt.Errorf("agent %s access control: %w", node.IPAddress, err)
	}
	return resp, nil
}

// Certificates reads the node's trusted certificate authorities added by hand.
func (c *Client) Certificates(ctx context.Context, node *models.Node) (*pb.GetCertificatesResponse, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.GetCertificates(ctx, &pb.GetCertificatesRequest{})
	if err != nil {
		return nil, fmt.Errorf("agent %s certificates: %w", node.IPAddress, err)
	}
	return resp, nil
}

// Processes reads the node's running processes.
func (c *Client) Processes(ctx context.Context, node *models.Node) (*pb.GetProcessesResponse, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.GetProcesses(ctx, &pb.GetProcessesRequest{})
	if err != nil {
		return nil, fmt.Errorf("agent %s processes: %w", node.IPAddress, err)
	}
	return resp, nil
}

// Accounts reads the node's users and groups.
func (c *Client) Accounts(ctx context.Context, node *models.Node) (*pb.GetAccountsResponse, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.GetAccounts(ctx, &pb.GetAccountsRequest{})
	if err != nil {
		return nil, fmt.Errorf("agent %s accounts: %w", node.IPAddress, err)
	}
	return resp, nil
}

// Jobs reads the node's scheduled jobs.
func (c *Client) Jobs(ctx context.Context, node *models.Node) (*pb.GetJobsResponse, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.GetJobs(ctx, &pb.GetJobsRequest{})
	if err != nil {
		return nil, fmt.Errorf("agent %s jobs: %w", node.IPAddress, err)
	}
	return resp, nil
}

// Logs reads the node's journal through the filters.
func (c *Client) Logs(ctx context.Context, node *models.Node, req *pb.GetLogsRequest) (*pb.GetLogsResponse, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), 2*c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.GetLogs(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("agent %s logs: %w", node.IPAddress, err)
	}
	return resp, nil
}

// ConfirmSystemChange keeps an applied change.
func (c *Client) ConfirmSystemChange(ctx context.Context, node *models.Node, id string) (*pb.SystemChangeStatus, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.ConfirmSystemChange(ctx, &pb.ConfirmSystemChangeRequest{ChangeId: id})
	if err != nil {
		return nil, fmt.Errorf("agent %s confirm change: %w", node.IPAddress, err)
	}
	return resp, nil
}

// ConfirmSystemChangeFresh keeps an applied change from a connection made for the
// purpose. A firewall change is kept only when the node can be reached anew: the
// connection that applied it may be one the firewall lets through already. The new
// connection reads the firewall first, so a node that does not answer on it is not
// confirmed.
func (c *Client) ConfirmSystemChangeFresh(ctx context.Context, node *models.Node, id string) (*pb.SystemChangeStatus, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), c.timeout)
	defer cancel()
	if node.IPAddress == "" {
		return nil, fmt.Errorf("node has no IP address")
	}
	addr := net.JoinHostPort(node.IPAddress, strconv.Itoa(c.port))
	ac, err := c.dial(node, addr)
	if err != nil {
		return nil, err
	}
	defer func() { _ = ac.conn.Close() }()
	stub := pb.NewPiAgentServiceClient(ac.conn)
	if _, err := stub.GetFirewall(ctx, &pb.GetFirewallRequest{}); err != nil {
		return nil, fmt.Errorf("agent %s on a new connection: %w", node.IPAddress, err)
	}
	resp, err := stub.ConfirmSystemChange(ctx, &pb.ConfirmSystemChangeRequest{ChangeId: id})
	if err != nil {
		return nil, fmt.Errorf("agent %s confirm change: %w", node.IPAddress, err)
	}
	return resp, nil
}

// RetrySystemChangeRollback runs the roll back of a change again, when the last try did not finish.
func (c *Client) RetrySystemChangeRollback(ctx context.Context, node *models.Node, id string) (*pb.SystemChangeStatus, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.RetrySystemChangeRollback(ctx, &pb.ConfirmSystemChangeRequest{ChangeId: id})
	if err != nil {
		return nil, fmt.Errorf("agent %s retry roll back: %w", node.IPAddress, err)
	}
	return resp, nil
}

// SystemChange reads a change's state; an empty id means the latest.
func (c *Client) SystemChange(ctx context.Context, node *models.Node, id string) (*pb.SystemChangeStatus, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.GetSystemChange(ctx, &pb.GetSystemChangeRequest{ChangeId: id})
	if err != nil {
		return nil, fmt.Errorf("agent %s read change: %w", node.IPAddress, err)
	}
	return resp, nil
}

func clampInt32(n int) int32 {
	if n > math.MaxInt32 {
		return math.MaxInt32
	}
	if n < math.MinInt32 {
		return math.MinInt32
	}
	return int32(n)
}

// EtcdHealth asks a server node's agent how its own etcd member is and which members it knows.
func (c *Client) EtcdHealth(ctx context.Context, node *models.Node) (*pb.EtcdHealth, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), 3*c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.GetEtcdHealth(ctx, &pb.GetEtcdHealthRequest{})
	if err != nil {
		return nil, fmt.Errorf("agent %s etcd health: %w", node.IPAddress, err)
	}
	return resp, nil
}

// SaveK3sRestorePoint saves the running K3s binary and datastore on the node.
func (c *Client) SaveK3sRestorePoint(ctx context.Context, node *models.Node, restoreID string) (*pb.K3SRestorePoint, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), 10*c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.SaveK3SRestorePoint(ctx, &pb.SaveK3SRestorePointRequest{RestoreId: restoreID})
	if err != nil {
		return nil, fmt.Errorf("agent %s save K3s restore point: %w", node.IPAddress, err)
	}
	return resp, nil
}

// UpgradeK3s swaps in a K3s release on the node and restarts it.
func (c *Client) UpgradeK3s(ctx context.Context, node *models.Node, version string) error {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), 20*c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return err
	}
	if _, err := stub.UpgradeK3S(ctx, &pb.UpgradeK3SRequest{Version: version}); err != nil {
		return fmt.Errorf("agent %s upgrade K3s: %w", node.IPAddress, err)
	}
	return nil
}

// PinK3sRestorePoint keeps a K3s restore point on the node from being cleaned up. It can be repeated safely.
func (c *Client) PinK3sRestorePoint(ctx context.Context, node *models.Node, restoreID, holder string) error {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return err
	}
	if _, err := stub.PinK3SRestorePoint(ctx, &pb.PinK3SRestorePointRequest{RestoreId: restoreID, Holder: holder}); err != nil {
		return fmt.Errorf("agent %s pin K3s restore point: %w", node.IPAddress, err)
	}
	return nil
}

// UnpinK3sRestorePoint lets a K3s restore point be cleaned up again. It can be repeated safely.
func (c *Client) UnpinK3sRestorePoint(ctx context.Context, node *models.Node, restoreID string) error {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return err
	}
	if _, err := stub.UnpinK3SRestorePoint(ctx, &pb.UnpinK3SRestorePointRequest{RestoreId: restoreID}); err != nil {
		return fmt.Errorf("agent %s unpin K3s restore point: %w", node.IPAddress, err)
	}
	return nil
}

// RollbackK3s puts the saved K3s binary back on the node.
func (c *Client) RollbackK3s(ctx context.Context, node *models.Node, restoreID string) error {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), 10*c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return err
	}
	if _, err := stub.RollbackK3S(ctx, &pb.RollbackK3SRequest{RestoreId: restoreID}); err != nil {
		return fmt.Errorf("agent %s roll back K3s: %w", node.IPAddress, err)
	}
	return nil
}

// RestoreK3sDatastore runs one step (check, stop, move_aside, restore, start or cancel) of putting the datastore saved with a
// K3s restore point back.
func (c *Client) RestoreK3sDatastore(ctx context.Context, node *models.Node, restoreID, step string) (*pb.RestoreK3SDatastoreResponse, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), 30*c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.RestoreK3SDatastore(ctx, &pb.RestoreK3SDatastoreRequest{RestoreId: restoreID, Step: step})
	if err != nil {
		return nil, fmt.Errorf("agent %s datastore step %s: %w", node.IPAddress, step, err)
	}
	return resp, nil
}

// PackageJob reads a package job's state and output from a line on.
func (c *Client) PackageJob(ctx context.Context, node *models.Node, jobID string, fromLine int) (*pb.PackageJobStatus, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	if fromLine < 0 || fromLine > math.MaxInt32 {
		fromLine = 0
	}
	resp, err := stub.GetPackageJob(ctx, &pb.GetPackageJobRequest{JobId: jobID, FromLine: int32(fromLine)})
	if err != nil {
		return nil, fmt.Errorf("agent %s package job: %w", node.IPAddress, err)
	}
	return resp, nil
}

// deviceNode is the device's node, with its ID filled in even when the node was
// not preloaded.
func deviceNode(dev *models.GPIODevice) *models.Node {
	n := dev.Node
	if n.ID == 0 {
		n.ID = dev.NodeID
	}
	return &n
}

// GetBootLine reads the kernel command line and what can be changed.
func (c *Client) GetBootLine(ctx context.Context, node *models.Node) (*pb.BootLineView, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.GetBootLine(ctx, &pb.GetBootLineRequest{})
	if err != nil {
		return nil, fmt.Errorf("agent %s boot line: %w", node.IPAddress, err)
	}
	return resp, nil
}

// BootLineAction stages, keeps, discards or restores a change of the kernel command line. Rebuilding GRUB's menu
// can take a while, so it has a longer wait.
func (c *Client) BootLineAction(ctx context.Context, node *models.Node, req *pb.BootLineRequest) (*pb.BootLineView, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), 3*time.Minute)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.BootLineAction(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("agent %s boot line change: %w", node.IPAddress, err)
	}
	return resp, nil
}

// GetPiConfig reads the hardware settings in a Raspberry Pi's config.txt.
func (c *Client) GetPiConfig(ctx context.Context, node *models.Node) (*pb.PiConfigView, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.GetPiConfig(ctx, &pb.GetPiConfigRequest{})
	if err != nil {
		return nil, fmt.Errorf("agent %s config.txt: %w", node.IPAddress, err)
	}
	return resp, nil
}

// PiConfigAction stages, keeps or discards a change of config.txt.
func (c *Client) PiConfigAction(ctx context.Context, node *models.Node, req *pb.PiConfigRequest) (*pb.PiConfigView, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.PiConfigAction(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("agent %s config.txt change: %w", node.IPAddress, err)
	}
	return resp, nil
}

// GetWifi reads the node's Wi-Fi devices, saved networks and the networks in range.
func (c *Client) GetWifi(ctx context.Context, node *models.Node) (*pb.WifiView, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.GetWifi(ctx, &pb.GetWifiRequest{})
	if err != nil {
		return nil, fmt.Errorf("agent %s wifi: %w", node.IPAddress, err)
	}
	return resp, nil
}

// GetCIRunner reads the state of build jobs on a node.
func (c *Client) GetCIRunner(ctx context.Context, node *models.Node) (*pb.CIRunnerStatus, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.GetCIRunner(ctx, &pb.GetCIRunnerRequest{})
	if err != nil {
		return nil, fmt.Errorf("agent %s build jobs: %w", node.IPAddress, err)
	}
	return resp, nil
}

// EnableCIRunner turns build jobs on. Making the user, loading the rules and unpacking the runner can take minutes on a
// small node, so it has a long wait. The registration token is passed on and kept nowhere.
func (c *Client) EnableCIRunner(ctx context.Context, node *models.Node, req *pb.EnableCIRunnerRequest) (*pb.CIRunnerStatus, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), 10*time.Minute)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.EnableCIRunner(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("agent %s turning build jobs on: %w", node.IPAddress, err)
	}
	return resp, nil
}

// DisableCIRunner turns build jobs off.
func (c *Client) DisableCIRunner(ctx context.Context, node *models.Node) (*pb.CIRunnerStatus, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), 2*time.Minute)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.DisableCIRunner(ctx, &pb.DisableCIRunnerRequest{})
	if err != nil {
		return nil, fmt.Errorf("agent %s turning build jobs off: %w", node.IPAddress, err)
	}
	return resp, nil
}

// errNoAgentToken is what a call says when the agent refused it and the call carried no token.
const errNoAgentToken = "this node has no agent token of its own, so the agent turned the call away. Enrol the node again (join it with a new token) to give it one"

// explainMissingToken wraps an "unauthenticated" answer to a call that carried no token, so the cause is plain.
func explainMissingToken(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
	err := invoker(ctx, method, req, reply, cc, opts...)
	if err == nil || status.Code(err) != codes.Unauthenticated {
		return err
	}
	if md, ok := metadata.FromOutgoingContext(ctx); ok && len(md.Get("authorization")) > 0 {
		return err
	}
	return fmt.Errorf("%s: %w", errNoAgentToken, err)
}

// ListRestorePoints lists the package restore points kept on the node.
func (c *Client) ListRestorePoints(ctx context.Context, node *models.Node) (*pb.ListRestorePointsResponse, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.ListRestorePoints(ctx, &pb.ListRestorePointsRequest{})
	if err != nil {
		return nil, fmt.Errorf("agent %s restore points: %w", node.IPAddress, err)
	}
	return resp, nil
}

// PinRestorePoint keeps a restore point on the node from being pruned. It can be repeated safely.
func (c *Client) PinRestorePoint(ctx context.Context, node *models.Node, ref, holder string) (*pb.RestorePoint, error) {
	return c.restorePointRef(ctx, node, &pb.RestorePointRef{Ref: ref, Holder: holder}, "PinRestorePoint")
}

// UnpinRestorePoint lets a restore point be pruned again. It can be repeated safely.
func (c *Client) UnpinRestorePoint(ctx context.Context, node *models.Node, ref string) (*pb.RestorePoint, error) {
	return c.restorePointRef(ctx, node, &pb.RestorePointRef{Ref: ref}, "UnpinRestorePoint")
}

// DeleteRestorePoint deletes a restore point, pinned or not; the node refuses while a package job runs.
func (c *Client) DeleteRestorePoint(ctx context.Context, node *models.Node, ref string) (*pb.RestorePoint, error) {
	return c.restorePointRef(ctx, node, &pb.RestorePointRef{Ref: ref}, "DeleteRestorePoint")
}

func (c *Client) restorePointRef(ctx context.Context, node *models.Node, req *pb.RestorePointRef, call string) (*pb.RestorePoint, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	var resp *pb.RestorePoint
	switch call {
	case "PinRestorePoint":
		resp, err = stub.PinRestorePoint(ctx, req)
	case "DeleteRestorePoint":
		resp, err = stub.DeleteRestorePoint(ctx, req)
	default:
		resp, err = stub.UnpinRestorePoint(ctx, req)
	}
	if err != nil {
		return nil, fmt.Errorf("agent %s %s: %w", node.IPAddress, call, err)
	}
	return resp, nil
}

// SystemMetrics asks the node's agent for its current CPU, memory, disk, network, temperature and load.
func (c *Client) SystemMetrics(ctx context.Context, node *models.Node) (*pb.GetSystemMetricsResponse, error) {
	ctx, cancel := context.WithTimeout(c.tokenCtx(ctx, node), c.timeout)
	defer cancel()
	_, stub, err := c.agent(node, node.IPAddress)
	if err != nil {
		return nil, err
	}
	resp, err := stub.GetSystemMetrics(ctx, &pb.GetSystemMetricsRequest{})
	if err != nil {
		return nil, fmt.Errorf("agent %s system metrics: %w", node.IPAddress, err)
	}
	return resp, nil
}
