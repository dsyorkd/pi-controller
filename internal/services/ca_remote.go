package services

import (
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// A node that does not hold the fleet's root key cannot sign. What needs the
// key (making an enrolment token, redeeming one) is sent to a node that does,
// over the fleet's own mutually authenticated channel. The holder applies the
// same checks it would for a request of its own.

// Operations a holder answers.
const (
	opEnrolToken  = "enrol.token"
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

// RemoteCaller sends a request to the member called id and returns its answer.
// An error from the far end carries OpKind() (see replicated.OpError).
type RemoteCaller func(id, op string, payload []byte) ([]byte, error)

// SetRemote lets this node ask holders to sign when it is not one itself.
func (s *CAService) SetRemote(c RemoteCaller) {
	s.mu.Lock()
	s.remote = c
	s.mu.Unlock()
}

// callHolder tries each holder other than this node, in turn, until one
// answers. An answer that is an error from the holder ends the search: the
// request was understood and refused.
func (s *CAService) callHolder(op string, payload []byte) ([]byte, error) {
	s.mu.Lock()
	call := s.remote
	s.mu.Unlock()
	h := s.holderMode()
	if call == nil || h == nil {
		return nil, ErrNotHolder
	}
	var last error
	for _, id := range s.Holders() {
		if id == h.nodeID {
			continue
		}
		out, err := call(id, op, payload)
		if err == nil {
			return out, nil
		}
		var k interface{ OpKind() string }
		if errors.As(err, &k) {
			return nil, kindToError(k.OpKind(), err.Error())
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

type remoteTokenReq struct {
	ID, Address string
	TTLNanos    int64
	By          string
	Replace     bool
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
	case opEnrolToken:
		var r remoteTokenReq
		if err := json.Unmarshal(payload, &r); err != nil {
			return nil, withKind(fmt.Errorf("%w: bad request", ErrInvalidInput))
		}
		t, err := s.CreateToken(r.ID, r.Address, time.Duration(r.TTLNanos), r.By, r.Replace)
		if err != nil {
			return nil, withKind(err)
		}
		return json.Marshal(t)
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

func (s *FleetEnrolService) tokenRemote(id, address string, ttl time.Duration, by string, replace bool) (*EnrolToken, error) {
	raw, err := json.Marshal(remoteTokenReq{ID: id, Address: address, TTLNanos: int64(ttl), By: by, Replace: replace})
	if err != nil {
		return nil, err
	}
	out, err := s.ca.callHolder(opEnrolToken, raw)
	if err != nil {
		return nil, err
	}
	var t EnrolToken
	if err := json.Unmarshal(out, &t); err != nil {
		return nil, err
	}
	return &t, nil
}

func (s *FleetEnrolService) redeemRemote(tokenID string, csr []byte, mac string) ([]byte, []byte, error) {
	raw, err := json.Marshal(remoteRedeemReq{TokenID: tokenID, CSR: csr, MAC: mac})
	if err != nil {
		return nil, nil, err
	}
	out, err := s.ca.callHolder(opEnrolRedeem, raw)
	if err != nil {
		return nil, nil, err
	}
	var r remoteRedeemReply
	if err := json.Unmarshal(out, &r); err != nil {
		return nil, nil, err
	}
	return r.CA, r.Cert, nil
}
