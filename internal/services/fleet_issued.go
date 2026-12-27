package services

import (
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"

	"github.com/dsyorkd/pi-controller/internal/models"
)

const (
	issuedPrefix  = "fleet.issued."
	revokedPrefix = "fleet.revoked."
)

// IssuedRecord says which fleet identity was issued, to whom and by whom. It is
// kept as a shared setting so every serving node can answer "who holds a
// certificate for this node id" and revoke it later.
type IssuedRecord struct {
	Serial  string    `json:"serial"`
	ID      string    `json:"id"`
	Address string    `json:"address"`
	By      string    `json:"by"`
	Issued  time.Time `json:"issued"`
	Expires time.Time `json:"expires"`
}

type revokedRecord struct {
	ID      string    `json:"id"`
	Revoked time.Time `json:"revoked"`
	// Expires is when the certificate would have run out; the entry is not
	// needed after that.
	Expires time.Time `json:"expires"`
}

func certInfo(certPEM []byte) (*x509.Certificate, error) {
	blk, _ := pem.Decode(certPEM)
	if blk == nil {
		return nil, errors.New("not a certificate")
	}
	return x509.ParseCertificate(blk.Bytes)
}

// SerialOf is how a certificate's serial number is written in records and
// compared on connections.
func SerialOf(c *x509.Certificate) string { return c.SerialNumber.Text(16) }

// recordIssued stores who a fleet certificate was issued to and by whom, and
// logs it. Expired records of both kinds are cleared on the way.
func recordIssued(db *gorm.DB, repl Replicator, certPEM []byte, id, address, by string) error {
	cert, err := certInfo(certPEM)
	if err != nil {
		return fmt.Errorf("record issued certificate: %w", err)
	}
	rec := IssuedRecord{Serial: SerialOf(cert), ID: id, Address: address, By: by, Issued: time.Now().UTC(), Expires: cert.NotAfter.UTC()}
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	purgeExpiredIssued(db, repl)
	return putSetting(db, repl, issuedPrefix+rec.Serial, string(raw))
}

func loadIssued(db *gorm.DB) ([]IssuedRecord, error) {
	var rows []models.Setting
	if err := db.Where("key LIKE ?", issuedPrefix+"%").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]IssuedRecord, 0, len(rows))
	for _, r := range rows {
		var rec IssuedRecord
		if json.Unmarshal([]byte(r.Value), &rec) == nil {
			out = append(out, rec)
		}
	}
	return out, nil
}

func purgeExpiredIssued(db *gorm.DB, repl Replicator) {
	now := time.Now()
	var stale []string
	if recs, err := loadIssued(db); err == nil {
		for _, r := range recs {
			if now.After(r.Expires) {
				stale = append(stale, issuedPrefix+r.Serial)
			}
		}
	}
	var rows []models.Setting
	if err := db.Where("key LIKE ?", revokedPrefix+"%").Find(&rows).Error; err == nil {
		for _, row := range rows {
			var rec revokedRecord
			if json.Unmarshal([]byte(row.Value), &rec) == nil && now.After(rec.Expires) {
				stale = append(stale, row.Key)
			}
		}
	}
	if len(stale) > 0 {
		_ = deleteSettings(db, repl, stale...)
	}
}

// liveIssued lists the certificates issued for a node id that have not run out
// and are not revoked.
func liveIssued(db *gorm.DB, id string) ([]IssuedRecord, error) {
	all, err := loadIssued(db)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	var out []IssuedRecord
	for _, r := range all {
		if r.ID != id || !now.Before(r.Expires) {
			continue
		}
		revoked, err := IsRevoked(db, r.Serial)
		if err != nil {
			return nil, err
		}
		if !revoked {
			out = append(out, r)
		}
	}
	return out, nil
}

// IsRevoked reports whether the certificate with this serial has been revoked.
// Fleet connections are refused for a revoked certificate even though it is
// still signed by the fleet's CA. When the database cannot be read the answer
// is unknown, and it comes back as an error: callers must not treat that as
// "not revoked".
func IsRevoked(db *gorm.DB, serial string) (bool, error) {
	var n int64
	if err := db.Model(&models.Setting{}).Where("key = ?", revokedPrefix+serial).Count(&n).Error; err != nil {
		return false, fmt.Errorf("check whether certificate %s is revoked: %w", serial, err)
	}
	return n > 0, nil
}

// revokeNode revokes every live certificate issued for the node id and returns
// how many. A certificate the fleet has no record of (the first node's own)
// cannot be revoked this way; removing the node from the group still stops it.
func revokeNode(db *gorm.DB, repl Replicator, id string) (int, error) {
	live, err := liveIssued(db, id)
	if err != nil {
		return 0, err
	}
	if err := deleteNodeKeys(db, repl, id); err != nil {
		return 0, err
	}
	for _, r := range live {
		raw, merr := json.Marshal(revokedRecord{ID: id, Revoked: time.Now().UTC(), Expires: r.Expires})
		if merr != nil {
			return 0, merr
		}
		if err := putSetting(db, repl, revokedPrefix+r.Serial, string(raw)); err != nil {
			return 0, err
		}
	}
	return len(live), nil
}

// CertificateHolders says which node ids hold a live (not expired, not revoked) fleet certificate, and which ever had
// one issued on record. A node the fleet has no record of, such as the first one, is in neither: the caller decides what
// to make of it (it is a member while it is in the group).
func CertificateHolders(db *gorm.DB) (live, ever map[string]bool, err error) {
	all, err := loadIssued(db)
	if err != nil {
		return nil, nil, err
	}
	live, ever = map[string]bool{}, map[string]bool{}
	for _, r := range all {
		ever[r.ID] = true
	}
	for id := range ever {
		l, lerr := liveIssued(db, id)
		if lerr != nil {
			return nil, nil, lerr
		}
		if len(l) > 0 {
			live[id] = true
		}
	}
	return live, ever, nil
}

// Issued lists the fleet certificates issued so far for a node id (live ones).
func (s *FleetEnrolService) Issued(id string) ([]IssuedRecord, error) {
	return liveIssued(s.db.DB(), id)
}

// RevokeNode revokes every live certificate issued for the node id. Call it
// when a node is removed from the fleet or lost.
func (s *FleetEnrolService) RevokeNode(id string) (int, error) {
	if !ValidNodeID(id) {
		return 0, fmt.Errorf("%w: not a node id", ErrInvalidInput)
	}
	return revokeNode(s.db.DB(), s.repl, id)
}
