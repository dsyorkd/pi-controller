package services

import (
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/dsyorkd/pi-controller/internal/fleet/replicated"
)

// A node that does not hold the fleet's root key cannot sign. What needs the
// key (making an enrolment token, redeeming one) is sent to a node that does,
// over the fleet's own mutually authenticated channel. The holder applies the
// same checks it would for a request of its own.

// Operations a holder answers. Making an enrolment token is not one of them: it
// is an admin's decision, and a holder cannot tell from a forwarded request
// whether an admin made it. A token is made on a holder; redeeming one, which the
// token's own secret authorises, works on any serving node.
const (
	opEnrolRedeem = "enrol.redeem"
)

// Error kinds that survive the trip, so the caller sees the same error a local
// call would have given.
const (
	kindUnauthorized = "unauthorized"
	kindConflict     = "conflict"
	kindInvalid      = "invalid"
	kindNotFound     = "not_found"
	kindNotHolder    = "not_holder"
)

// RemoteCaller sends a request to the member called id and returns its answer,
// giving up after timeout. An error from the far end carries OpKind() (see
// replicated.OpError); one where the request was sent and no answer came is a
// *replicated.ErrReplyLost.
type RemoteCaller func(id, op string, payload []byte, timeout time.Duration) ([]byte, error)

// SetRemote lets this node ask holders to sign when it is not one itself.
func (s *CAService) SetRemote(c RemoteCaller) {
	s.mu.Lock()
	s.remote = c
	s.mu.Unlock()
}

// holderCallBudget is all the time one forwarded request gets, however many holders it tries.
const holderCallBudget = 60 * time.Second

// ErrOutcomeUnknown is returned when a request was sent to a holder and its answer
// did not come back. For an enrolment the token may already be used.
var ErrOutcomeUnknown = errors.New("the request reached a holder but its answer was lost, so it may have been carried out")

// callHolder asks the holders in turn until one answers, within one overall
// budget. It goes on to the next holder when one has just been removed (it says
// it is not a holder), cannot be reached or is too busy. It stops when a holder
// answers with a refusal (unauthorized, conflict, invalid), because the next one
// would say the same. And it stops when the request was sent and no answer came
// back, unless retry says another try is harmless: the first holder may have
// carried it out, and doing it twice would spend a token twice.
func (s *CAService) callHolder(op string, payload []byte, retry bool) ([]byte, error) {
	s.mu.Lock()
	call := s.remote
	s.mu.Unlock()
	h := s.holderMode()
	if call == nil || h == nil {
		return nil, ErrNotHolder
	}
	deadline := time.Now().Add(holderCallBudget)
	var last error
	for _, id := range s.Holders() {
		if id == h.nodeID {
			continue
		}
		left := time.Until(deadline)
		if left <= 0 {
			break
		}
		out, err := call(id, op, payload, left)
		if err == nil {
			return out, nil
		}
		var k interface{ OpKind() string }
		if errors.As(err, &k) {
			if k.OpKind() == kindNotHolder {
				last = kindToError(kindNotHolder, err.Error())
				continue
			}
			return nil, kindToError(k.OpKind(), err.Error())
		}
		var lost *replicated.ErrReplyLost
		if errors.As(err, &lost) && !retry {
			return nil, fmt.Errorf("%w: %v", ErrOutcomeUnknown, lost.Err)
		}
		last = err
	}
	if last == nil {
		return nil, ErrNotHolder
	}
	return nil, fmt.Errorf("no holder of the fleet's root key could be reached: %w", last)
}

func kindToError(kind, msg string) error {
	switch kind {
	case kindUnauthorized:
		return ErrUnauthorized
	case kindConflict:
		return fmt.Errorf("%w: %s", ErrConflict, msg)
	case kindInvalid:
		return fmt.Errorf("%w: %s", ErrInvalidInput, msg)
	case kindNotFound:
		return ErrNotFound
	case kindNotHolder:
		return ErrNotHolder
	}
	return errors.New(msg)
}

type kindedError struct {
	kind string
	err  error
}

func (e *kindedError) Error() string  { return e.err.Error() }
func (e *kindedError) OpKind() string { return e.kind }
func (e *kindedError) Unwrap() error  { return e.err }

func withKind(err error) error {
	if err == nil {
		return nil
	}
	k := ""
	switch {
	case errors.Is(err, ErrUnauthorized):
		k = kindUnauthorized
	case errors.Is(err, ErrConflict):
		k = kindConflict
	case errors.Is(err, ErrInvalidInput):
		k = kindInvalid
	case errors.Is(err, ErrNotFound):
		k = kindNotFound
	case errors.Is(err, ErrNotHolder):
		k = kindNotHolder
	}
	if k == "" {
		return err
	}
	return &kindedError{kind: k, err: err}
}

type remoteRedeemReq struct {
	TokenID string
	CSR     []byte
	MAC     string
}

type remoteRedeemReply struct{ CA, Cert []byte }

// Handle answers a request another member forwarded. It is for a holder; a node
// that is not one refuses. peer has already been admitted by the transport.
func (s *FleetEnrolService) Handle(op string, peer *x509.Certificate, payload []byte) ([]byte, error) {
	if !s.ca.IsHolder() {
		return nil, withKind(ErrNotHolder)
	}
	switch op {
	case opEnrolRedeem:
		var r remoteRedeemReq
		if err := json.Unmarshal(payload, &r); err != nil {
			return nil, withKind(fmt.Errorf("%w: bad request", ErrInvalidInput))
		}
		caPEM, certPEM, err := s.Redeem(r.TokenID, r.CSR, r.MAC)
		if err != nil {
			return nil, withKind(err)
		}
		return json.Marshal(remoteRedeemReply{CA: caPEM, Cert: certPEM})
	}
	return nil, withKind(fmt.Errorf("%w: unknown request", ErrInvalidInput))
}

func (s *FleetEnrolService) redeemRemote(tokenID string, csr []byte, mac string) ([]byte, []byte, error) {
	raw, err := json.Marshal(remoteRedeemReq{TokenID: tokenID, CSR: csr, MAC: mac})
	if err != nil {
		return nil, nil, err
	}
	out, err := s.ca.callHolder(opEnrolRedeem, raw, false)
	if errors.Is(err, ErrOutcomeUnknown) {
		return nil, nil, fmt.Errorf("%w. The node may have been enrolled: check the fleet's node list, and make a new token if it is not there", err)
	}
	if err != nil {
		return nil, nil, err
	}
	var r remoteRedeemReply
	if err := json.Unmarshal(out, &r); err != nil {
		return nil, nil, err
	}
	return r.CA, r.Cert, nil
}
