package replicated

import (
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"strconv"
	"time"

	"github.com/dsyorkd/pi-controller/internal/ca"
)

// ForwardPortOffset is how far the forwarding port sits above the Raft port.
const ForwardPortOffset = 1

// maxForwardBytes bounds a forwarded command or its answer.
const maxForwardBytes = 16 << 20

// A follower cannot write, so it sends the command to the leader over a second
// mutually authenticated TLS port. Only nodes holding a certificate from the
// fleet CA can connect, so the port needs no further login.

type forwardRequest struct {
	Command Command `json:"command"`
	// CSR asks the node to sign a renewed certificate for the caller instead.
	CSR string `json:"csr,omitempty"`
	// Status asks how far this node has applied the log (answered in Index).
	Status bool `json:"status,omitempty"`
	// Op asks a node that holds the fleet root to do something only it can (see
	// ops.go); Payload is the request.
	Op      string `json:"op,omitempty"`
	Payload []byte `json:"payload,omitempty"`
}

type forwardReply struct {
	// Code names a known error so the caller can tell them apart; Message is the
	// text of any other error.
	Code    string `json:"code,omitempty"`
	Leader  string `json:"leader,omitempty"`
	Message string `json:"message,omitempty"`
	// Index is where the command sits in the log. The caller waits until it has
	// applied that far, so it can read the result back.
	Index uint64 `json:"index,omitempty"`
	// Commit answers a status request with the highest log position this node
	// knows to be committed. A follower uses it to tell whether it is behind.
	Commit uint64 `json:"commit,omitempty"`
	// Cert answers a CSR.
	Cert string `json:"cert,omitempty"`
	// Payload answers an Op; Kind classifies the error of a failed one.
	Payload []byte `json:"payload,omitempty"`
	Kind    string `json:"kind,omitempty"`
}

const (
	codeTokenUnavailable = "token_unavailable"
	codeRequestNotPend   = "request_not_pending"
	codeNotLeader        = "not_leader"
	codeSettingGone      = "setting_gone"
	codeClaimed          = "claimed"
	codeOp               = "op"
	codeOther            = "error"
	codeOutcomeUnknown   = "outcome_unknown"
)

func encodeError(err error) forwardReply {
	var nl ErrNotLeader
	switch {
	case err == nil:
		return forwardReply{}
	case errors.Is(err, ErrTokenUnavailable):
		return forwardReply{Code: codeTokenUnavailable}
	case errors.Is(err, ErrRequestNotPending):
		return forwardReply{Code: codeRequestNotPend}
	case errors.Is(err, ErrSettingGone):
		return forwardReply{Code: codeSettingGone}
	case errors.Is(err, ErrClaimed):
		return forwardReply{Code: codeClaimed}
	case errors.Is(err, ErrOutcomeUnknown):
		return forwardReply{Code: codeOutcomeUnknown}
	case errors.As(err, &nl):
		return forwardReply{Code: codeNotLeader, Leader: nl.Leader}
	default:
		return forwardReply{Code: codeOther, Message: err.Error()}
	}
}

func (r forwardReply) err() error {
	switch r.Code {
	case "":
		return nil
	case codeTokenUnavailable:
		return ErrTokenUnavailable
	case codeRequestNotPend:
		return ErrRequestNotPending
	case codeSettingGone:
		return ErrSettingGone
	case codeClaimed:
		return ErrClaimed
	case codeOutcomeUnknown:
		return ErrOutcomeUnknown
	case codeNotLeader:
		return ErrNotLeader{Leader: r.Leader}
	default:
		return errors.New(r.Message)
	}
}

// ForwardAddr is where the node whose Raft address is raftAddr accepts
// forwarded writes.
func ForwardAddr(raftAddr string) (string, error) {
	host, port, err := net.SplitHostPort(raftAddr)
	if err != nil {
		return "", err
	}
	p, err := strconv.Atoi(port)
	if err != nil {
		return "", err
	}
	return net.JoinHostPort(host, strconv.Itoa(p+ForwardPortOffset)), nil
}

// ServeForward accepts writes that followers forward to this node. addr is the
// listen address. It returns a function that stops serving.
func (n *Node) ServeForward(addr string, t *TLS) (func(), error) {
	pool, err := t.pool()
	if err != nil {
		return nil, err
	}
	ln, err := listenTLS(addr, t.serverConfig(pool, t.allowForward))
	if err != nil {
		return nil, err
	}
	fwd := &forwarder{tls: t, stop: func() { _ = ln.Close() }}
	n.forward.Store(fwd)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go n.handleForward(c)
		}
	}()
	return fwd.stop, nil
}

func (n *Node) handleForward(c net.Conn) {
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(60 * time.Second))
	var req forwardRequest
	if err := json.NewDecoder(io.LimitReader(c, maxForwardBytes)).Decode(&req); err != nil {
		_ = json.NewEncoder(c).Encode(forwardReply{Code: codeOther, Message: "bad request"})
		return
	}
	if req.CSR != "" {
		n.handleRenewal(c, req.CSR)
		return
	}
	if req.Op != "" {
		n.handleOp(c, req)
		return
	}
	if req.Status {
		// Raft's own applied index counts every entry, including membership
		// changes, which never reach the state machine.
		_ = json.NewEncoder(c).Encode(forwardReply{Index: n.r.AppliedIndex(), Commit: n.r.CommitIndex()})
		return
	}
	// The handshake checked this peer when it connected; check again now that the
	// request is here, in case it was removed or revoked in between.
	if tc, ok := c.(*tls.Conn); ok {
		if f := n.forward.Load(); f != nil {
			if err := f.tls.allowedPeer(tc.ConnectionState(), f.tls.allowForward); err != nil {
				_ = json.NewEncoder(c).Encode(forwardReply{Code: codeOther, Message: "this node may not send writes"})
				return
			}
		}
	}
	if g := n.forwardGuard(); g != nil {
		tc, ok := c.(*tls.Conn)
		var id string
		if ok && len(tc.ConnectionState().PeerCertificates) > 0 {
			id, _ = ca.NodeID(tc.ConnectionState().PeerCertificates[0])
		}
		if id == "" {
			_ = json.NewEncoder(c).Encode(forwardReply{Code: codeOther, Message: "this write has no member identity"})
			return
		}
		if err := g(id, req.Command); err != nil {
			_ = json.NewEncoder(c).Encode(forwardReply{Code: codeOther, Message: err.Error()})
			return
		}
	}
	if !forwardable(req.Command) {
		_ = json.NewEncoder(c).Encode(forwardReply{Code: codeOther, Message: "this command cannot be forwarded"})
		return
	}
	// Apply, never forward again: this node is meant to be the leader.
	idx, err := n.applyIndex(req.Command, 30*time.Second)
	reply := encodeError(err)
	if err == nil {
		reply.Index = idx
	}
	_ = json.NewEncoder(c).Encode(reply)
}

type forwarder struct {
	tls  *TLS
	stop func()
}

// ApplyOrForward writes through this node when it leads, and otherwise sends
// the command to the leader. Without forwarding set up, a follower returns
// ErrNotLeader.
func (n *Node) ApplyOrForward(cmd Command, timeout time.Duration) error {
	err := n.Apply(cmd, timeout)
	var nl ErrNotLeader
	if err == nil || !errors.As(err, &nl) || nl.Leader == "" || n.forward.Load() == nil {
		return err
	}
	return n.forwardTo(nl.Leader, cmd, timeout)
}

func (n *Node) forwardTo(leaderRaftAddr string, cmd Command, timeout time.Duration) error {
	reply, err := n.exchange(leaderRaftAddr, forwardRequest{Command: cmd}, timeout)
	if err != nil {
		return err
	}
	if err := reply.err(); err != nil {
		return err
	}
	// The leader has applied it; wait until this node has too, because callers
	// read what they wrote straight back from their own database.
	return n.waitApplied(reply.Index, 10*time.Second)
}

// exchange sends one request to the node whose Raft address is given.
func (n *Node) exchange(raftAddr string, req forwardRequest, timeout time.Duration) (forwardReply, error) {
	var reply forwardReply
	fwd, err := ForwardAddr(raftAddr)
	if err != nil {
		return reply, err
	}
	host, _, err := net.SplitHostPort(fwd)
	if err != nil {
		return reply, err
	}
	fwdr := n.forward.Load()
	if fwdr == nil {
		return reply, errors.New("replicated: this node does not serve forwarding")
	}
	pool, err := fwdr.tls.pool()
	if err != nil {
		return reply, err
	}
	d := &net.Dialer{Timeout: 5 * time.Second}
	c, err := tls.DialWithDialer(d, "tcp", fwd, fwdr.tls.clientConfig(pool, host, fwd))
	if err != nil {
		return reply, err
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(timeout + 30*time.Second))
	if err := json.NewEncoder(c).Encode(req); err != nil {
		return reply, err
	}
	err = json.NewDecoder(io.LimitReader(c, maxForwardBytes)).Decode(&reply)
	return reply, err
}

// forwardable says which commands a follower may send to the leader. Restoring
// the whole state is for the first node to do once, on itself.
func forwardable(cmd Command) bool {
	return cmd.Type != CmdImport
}

func jsonEncode(c net.Conn, v interface{}) error { return json.NewEncoder(c).Encode(v) }
