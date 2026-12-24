package replicated

import (
	"sync"

	"golang.org/x/time/rate"

	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"github.com/dsyorkd/pi-controller/internal/ca"
	"net"
	"time"
)

// Some requests can only be served by a node that holds the fleet's root key.
// A node that does not sends them over the forwarding channel to one that does.
// The holder checks who is asking from the certificate the connection carries
// (an admitted member), and applies its own rules to the request.

// OpHandler answers one request on a holder. peer is the certificate of the
// member that sent it. An error that implements OpKind() string keeps its kind
// across the wire.
type OpHandler func(op string, peer *x509.Certificate, payload []byte) ([]byte, error)

// SetOpHandler lets this node answer requests from other members.
func (n *Node) SetOpHandler(h OpHandler) {
	n.signMu.Lock()
	n.opHandler = h
	n.signMu.Unlock()
}

func (n *Node) opHandlerFn() OpHandler {
	n.signMu.Lock()
	defer n.signMu.Unlock()
	return n.opHandler
}

// OpError is an error a holder returned, with the kind it gave it.
type OpError struct {
	Kind    string
	Message string
}

func (e *OpError) Error() string { return e.Message }

// OpKind is the kind of error, for the caller to map to its own errors.
func (e *OpError) OpKind() string { return e.Kind }

type opKinder interface{ OpKind() string }

func (n *Node) handleOp(c net.Conn, req forwardRequest) {
	reply := forwardReply{Code: codeOther, Message: "this node does not serve that request"}
	defer func() { _ = jsonEncode(c, reply) }()
	tc, ok := c.(*tls.Conn)
	h := n.opHandlerFn()
	if !ok || h == nil {
		return
	}
	peers := tc.ConnectionState().PeerCertificates
	if len(peers) == 0 {
		return
	}
	if f := n.forward.Load(); f != nil {
		if err := f.tls.allowedPeer(tc.ConnectionState(), f.tls.allowForward); err != nil {
			reply.Message = "this node may not send requests"
			return
		}
	}
	if !n.allowRequest(peers[0]) {
		reply = forwardReply{Code: codeRateLimited, Message: ErrTooManyRequests.Error()}
		return
	}
	out, err := h(req.Op, peers[0], req.Payload)
	if err != nil {
		reply = forwardReply{Code: codeOp, Message: err.Error()}
		var k opKinder
		if errors.As(err, &k) {
			reply.Kind = k.OpKind()
		}
		return
	}
	reply = forwardReply{Payload: out}
}

// CallNode sends a request to the member called id and returns its answer. The
// timeout is all the time there is, dialling included. If the request was sent
// and no answer came, the error is an *ErrReplyLost: it may have been carried out.
func (n *Node) CallNode(id, op string, payload []byte, timeout time.Duration) ([]byte, error) {
	if n.forward.Load() == nil {
		return nil, errors.New("replicated: forwarding is not set up on this node")
	}
	addr, ok := n.addrOf(id)
	if !ok {
		return nil, fmt.Errorf("replicated: node %q is not a member of this fleet", id)
	}
	reply, err := n.exchangeBy(addr, forwardRequest{Op: op, Payload: payload}, time.Now().Add(timeout))
	if err != nil {
		return nil, err
	}
	if reply.Code == codeOp {
		return nil, &OpError{Kind: reply.Kind, Message: reply.Message}
	}
	if err := reply.err(); err != nil {
		return nil, err
	}
	return reply.Payload, nil
}

// addrOf is the Raft address of the member called id.
func (n *Node) addrOf(id string) (string, bool) {
	f := n.r.GetConfiguration()
	if f.Error() != nil {
		return "", false
	}
	for _, s := range f.Configuration().Servers {
		if string(s.ID) == id {
			return string(s.Address), true
		}
	}
	return "", false
}

// ErrTooManyRequests answers a member that asks a holder for too much, too fast.
var ErrTooManyRequests = errors.New("too many requests from this node; wait a minute and try again")

// A member may make about ten requests a minute of a holder, in bursts of up to
// five. It is far above what renewing and enrolling need and far below what it
// takes to hammer a holder with token guesses.
const (
	requestEvery = 6 * time.Second
	requestBurst = 5
)

type requestLimits struct {
	mu sync.Mutex
	by map[string]*rate.Limiter
}

func (n *Node) allowRequest(peer *x509.Certificate) bool {
	id, _ := ca.NodeID(peer)
	if id == "" {
		return false
	}
	l := &n.limits
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.by == nil || len(l.by) > 1024 {
		l.by = map[string]*rate.Limiter{}
	}
	lim, ok := l.by[id]
	if !ok {
		lim = rate.NewLimiter(rate.Every(requestEvery), requestBurst)
		l.by[id] = lim
	}
	return lim.Allow()
}
