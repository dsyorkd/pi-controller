package replicated

// ForwardGuard decides whether a write a member forwarded may be applied. peerID
// is the node id in the certificate the member connected with, which the TLS
// layer has already verified. A non-nil error refuses the write; it is shown to
// the sender. It runs on the leader for every forwarded command, whatever its
// type, so a guard for settings sees setting.set, setting.delete,
// setting.consume and setting.claim alike.
type ForwardGuard func(peerID string, cmd Command) error

// SetForwardGuard installs the check for forwarded writes.
func (n *Node) SetForwardGuard(g ForwardGuard) {
	n.signMu.Lock()
	n.guard = g
	n.signMu.Unlock()
}

func (n *Node) forwardGuard() ForwardGuard {
	n.signMu.Lock()
	defer n.signMu.Unlock()
	return n.guard
}
