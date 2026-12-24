package replicated

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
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

// CallNode sends a request to the member called id and returns its answer.
func (n *Node) CallNode(id, op string, payload []byte, timeout time.Duration) ([]byte, error) {
	if n.forward.Load() == nil {
		return nil, errors.New("replicated: forwarding is not set up on this node")
	}
	addr, ok := n.addrOf(id)
	if !ok {
		return nil, fmt.Errorf("replicated: node %q is not a member of this fleet", id)
	}
	reply, err := n.exchange(addr, forwardRequest{Op: op, Payload: payload}, timeout)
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
