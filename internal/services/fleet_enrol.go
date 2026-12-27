package services

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"

	"github.com/dsyorkd/pi-controller/internal/ca"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

const (
	enrolPrefix     = "fleet.enrol."
	enrolDefaultTTL = time.Hour
	enrolMaxTTL     = 24 * time.Hour
)

// FleetEnrolService lets a new node get its fleet identity without anyone
// copying files. An admin makes a single-use token for one node id and address.
// The node makes its own key, sends only the public half (a CSR) and proves it
// holds the token with a MAC, so the token itself never crosses the wire and the
// private key never leaves the node.
type FleetEnrolService struct {
	replication
	db  *storage.Database
	ca  *CAService
	box *SecretBox
}

// NewFleetEnrolService creates the service. Tokens are sealed with the same
// stored-secrets key the fleet already shares.
func NewFleetEnrolService(db *storage.Database, caSvc *CAService) (*FleetEnrolService, error) {
	keyPath := ""
	var rows []struct{ File string }
	if err := db.DB().Raw("SELECT file FROM pragma_database_list WHERE name = 'main'").Scan(&rows).Error; err == nil && len(rows) == 1 && rows[0].File != "" {
		keyPath = filepath.Join(filepath.Dir(rows[0].File), "secrets.key")
	}
	box, err := NewSecretBox(keyPath)
	if err != nil {
		return nil, err
	}
	return &FleetEnrolService{db: db, ca: caSvc, box: box}, nil
}

const (
	enrolClaimPrefix = "fleet.enrol."
	enrolClaimTTL    = 2 * time.Minute
)

// issueMu serialises enrolments on this node; the lease on the id (see Redeem)
// does the same between serving nodes.
var issueMu sync.Mutex

type enrolRecord struct {
	ID      string    `json:"id"`
	Address string    `json:"address"`
	Secret  string    `json:"secret"`
	Expires time.Time `json:"expires"`
	// By is who made the token; Replace says the admin asked to replace an
	// identity that already exists, which revokes the old certificates.
	By      string `json:"by,omitempty"`
	Replace bool   `json:"replace,omitempty"`
}

// EnrolToken is what an admin hands to the node being enrolled.
type EnrolToken struct {
	Token       string    `json:"token"`
	Expires     time.Time `json:"expires"`
	Fingerprint string    `json:"fingerprint"`
}

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// CreateToken makes a single-use token for the node called id at address. by
// is who asked for it. If a live certificate was already issued for id, it
// refuses unless replace is set; enrolling with a replace token revokes the old
// certificates, so a lost or stolen one stops working.
func (s *FleetEnrolService) CreateToken(id, address string, ttl time.Duration, by string, replace bool) (*EnrolToken, error) {
	if !ValidNodeID(id) {
		return nil, fmt.Errorf("%w: a node id is letters, digits, dot, dash and underscore, up to 63 characters", ErrInvalidInput)
	}
	host, err := nodeHost(address)
	if err != nil {
		return nil, err
	}
	if ttl <= 0 {
		ttl = enrolDefaultTTL
	}
	if ttl > enrolMaxTTL {
		return nil, fmt.Errorf("%w: a token can last at most %s", ErrInvalidInput, enrolMaxTTL)
	}
	if !s.ca.IsHolder() {
		return nil, fmt.Errorf("%w: make enrolment tokens on a node that holds the fleet's root key (%s)", ErrNotHolder, strings.Join(s.ca.Holders(), ", "))
	}
	root, err := s.ca.Get()
	if err != nil {
		return nil, err
	}
	// An address the root would refuse is told now, not when the token is used.
	if _, err := nodeSignOptions(root, id, host, NodeCertTTL); err != nil {
		return nil, err
	}
	if existing, err := liveIssued(s.db.DB(), id); err != nil {
		return nil, err
	} else if len(existing) > 0 && !replace {
		return nil, fmt.Errorf("%w: a certificate for node %q was already issued (by %s on %s); ask to replace it only if that node is lost or being set up again, which revokes the old one",
			ErrConflict, id, existing[0].By, existing[0].Issued.Format("2006-01-02"))
	}
	s.purgeExpired()
	tokenID, err := randomHex(8)
	if err != nil {
		return nil, err
	}
	secret, err := randomHex(16)
	if err != nil {
		return nil, err
	}
	rec := enrolRecord{ID: id, Address: address, Secret: secret, Expires: time.Now().Add(ttl).UTC(), By: by, Replace: replace}
	raw, err := json.Marshal(rec)
	if err != nil {
		return nil, err
	}
	sealed, err := s.box.Seal(string(raw))
	if err != nil {
		return nil, err
	}
	if err := putSetting(s.db.DB(), s.repl, enrolPrefix+tokenID, sealed); err != nil {
		return nil, err
	}
	return &EnrolToken{Token: tokenID + "." + secret, Expires: rec.Expires, Fingerprint: root.Fingerprint()}, nil
}

// Redeem signs the node's CSR if the MAC proves it holds a live token, and
// uses the token up. Every failure looks the same to the caller.
func (s *FleetEnrolService) Redeem(tokenID string, csrPEM []byte, mac string) (caPEM, certPEM []byte, err error) {
	if !s.ca.IsHolder() {
		return s.redeemRemote(tokenID, csrPEM, mac)
	}
	rec, err := s.load(tokenID)
	if err != nil {
		return nil, nil, ErrUnauthorized
	}
	if !ca.CheckTokenMAC(tokenID+"."+rec.Secret, csrPEM, mac) || time.Now().After(rec.Expires) {
		return nil, nil, ErrUnauthorized
	}
	// Issuing is one step at a time on this node: the check for a live certificate
	// and the record of the new one must not interleave with another enrolment, or
	// two tokens made before either was used could both pass.
	issueMu.Lock()
	defer issueMu.Unlock()
	// A request that lost a race for this same token is just unauthorized.
	if _, lerr := s.load(tokenID); lerr != nil {
		return nil, nil, ErrUnauthorized
	}
	// On a fleet another serving node may be enrolling this same id right now,
	// and what it records reaches this node only after the fact. A lease on the id,
	// taken through the log, lets one of the two go first; the other is told to
	// try again. It is given up when this one is done, with its record written.
	if err := claimLease(s.repl, enrolClaimPrefix+rec.ID, processOwner, enrolClaimTTL); err != nil {
		if errors.Is(err, ErrClaimed) {
			return nil, nil, fmt.Errorf("%w: another node is enrolling %q right now; try again in a moment", ErrConflict, rec.ID)
		}
		return nil, nil, err
	}
	defer func() { _ = claimLease(s.repl, enrolClaimPrefix+rec.ID, processOwner, 0) }()
	if !rec.Replace {
		live, err := liveIssued(s.db.DB(), rec.ID)
		if err != nil {
			return nil, nil, err
		}
		if len(live) > 0 {
			return nil, nil, fmt.Errorf("%w: a certificate for node %q was issued after this token was made (by %s); ask for a replace token if that node is lost or being set up again",
				ErrConflict, rec.ID, live[0].By)
		}
	}
	// Work out what to sign before the token is spent: a request the root would
	// refuse (an address outside its limits) must not cost a token.
	root, err := s.ca.Get()
	if err != nil {
		return nil, nil, err
	}
	host := rec.Address
	if h, _, serr := net.SplitHostPort(host); serr == nil {
		host = h
	}
	opts, err := nodeSignOptions(root, rec.ID, host, NodeCertTTL)
	if err != nil {
		return nil, nil, err
	}
	// Use the token up before signing. Consuming it is one atomic step (and on a
	// fleet, one log entry), so of any number of racing requests only one wins.
	if err := consumeSetting(s.db.DB(), s.repl, enrolPrefix+tokenID); err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, nil, ErrUnauthorized
		}
		return nil, nil, err
	}
	certPEM, err = root.Sign(csrPEM, opts)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}
	if rec.Replace {
		if _, err := revokeNode(s.db.DB(), s.repl, rec.ID); err != nil {
			return nil, nil, err
		}
	}
	if err := recordIssued(s.db.DB(), s.repl, certPEM, rec.ID, rec.Address, rec.By); err != nil {
		return nil, nil, err
	}
	if err := pinNodeKey(s.db.DB(), s.repl, certPEM, rec.ID, "enrol"); err != nil {
		return nil, nil, err
	}
	return root.CACertPEM(), certPEM, nil
}

func (s *FleetEnrolService) load(tokenID string) (*enrolRecord, error) {
	var row models.Setting
	if err := s.db.DB().Where("key = ?", enrolPrefix+tokenID).First(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	plain, err := s.box.Open(row.Value)
	if err != nil {
		return nil, err
	}
	var rec enrolRecord
	if err := json.Unmarshal([]byte(plain), &rec); err != nil {
		return nil, err
	}
	return &rec, nil
}

// purgeExpired removes tokens that ran out or cannot be read, so unused ones do
// not pile up in the fleet's state.
func (s *FleetEnrolService) purgeExpired() {
	var rows []models.Setting
	if err := s.db.DB().Where("key LIKE ?", enrolPrefix+"%").Find(&rows).Error; err != nil {
		return
	}
	for _, row := range rows {
		plain, err := s.box.Open(row.Value)
		var rec enrolRecord
		if err == nil {
			err = json.Unmarshal([]byte(plain), &rec)
		}
		if err != nil || time.Now().After(rec.Expires) {
			_ = consumeSetting(s.db.DB(), s.repl, row.Key)
		}
	}
}
