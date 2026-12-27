package services

import (
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/dsyorkd/pi-controller/internal/ca"
	"github.com/dsyorkd/pi-controller/internal/fleet/replicated"
	"github.com/dsyorkd/pi-controller/internal/models"
)

const (
	// nodeKeyPrefix is followed by a node id: the public keys admitted for that node.
	nodeKeyPrefix = "fleet.nodekey."
	// NodeKeysRequiredKey says every member must have a pinned key: a member without one is refused. It is off until
	// every current member has been pinned.
	NodeKeysRequiredKey = replicated.NodeKeysRequiredKey
)

// PinnedKey is one public key admitted for a node, and until when it is accepted.
type PinnedKey struct {
	SPKI  string    `json:"spki"` // hex of the SHA-256 of the key's SubjectPublicKeyInfo
	Until time.Time `json:"until"`
}

// NodeKeyRecord is what the fleet remembers about the keys of one node. A certificate for the node counts only when
// its public key is listed and not past its time, whichever root signed it.
type NodeKeyRecord struct {
	Keys  []PinnedKey `json:"keys"`
	Since time.Time   `json:"since"`
	By    string      `json:"by"` // how the key was admitted: enrol, renewal, adopt
}

// SPKIOf is how a certificate's public key is written in the pin: it is the key, not the certificate, so a renewal that
// keeps the key (or a re-issue under a new root) needs nothing.
func SPKIOf(c *x509.Certificate) string {
	sum := sha256.Sum256(c.RawSubjectPublicKeyInfo)
	return hex.EncodeToString(sum[:])
}

var errNoPin = errors.New("no key is pinned for this node")

func loadNodeKeys(db *gorm.DB, id string) (NodeKeyRecord, error) {
	var row models.Setting
	err := db.Where("key = ?", nodeKeyPrefix+id).Limit(1).Find(&row).Error
	if err != nil {
		return NodeKeyRecord{}, err
	}
	if row.Key == "" {
		return NodeKeyRecord{}, errNoPin
	}
	var rec NodeKeyRecord
	if err := json.Unmarshal([]byte(row.Value), &rec); err != nil {
		return NodeKeyRecord{}, fmt.Errorf("the pinned keys of %s cannot be read: %w", id, err)
	}
	return rec, nil
}

func (r NodeKeyRecord) holds(spki string, now time.Time) bool {
	for _, k := range r.Keys {
		if k.SPKI == spki && now.Before(k.Until) {
			return true
		}
	}
	return false
}

func putNodeKeys(db *gorm.DB, repl Replicator, id string, rec NodeKeyRecord) error {
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return putSetting(db, repl, nodeKeyPrefix+id, string(raw))
}

// pinNodeKey records the key of a certificate that was just issued at admission. Any earlier pin is replaced: callers
// only reach here for a first admission or a replacement the admin chose.
func pinNodeKey(db *gorm.DB, repl Replicator, certPEM []byte, id, by string) error {
	cert, err := certInfo(certPEM)
	if err != nil {
		return err
	}
	return putNodeKeys(db, repl, id, NodeKeyRecord{
		Keys: []PinnedKey{{SPKI: SPKIOf(cert), Until: cert.NotAfter.UTC()}}, Since: time.Now().UTC(), By: by})
}

// moveNodeKey is the pin's part of a renewal: the node proved it holds the pinned key (it connected with it), so the key
// of the new certificate is admitted. The key it had stays admitted until its own certificate runs out: if the new
// certificate never reaches the node (a timeout, a stop at the wrong moment) the node still connects with the old
// one and asks again, and a stolen copy of that key is covered by revoking the certificate. A node with no pin is pinned.
func moveNodeKey(db *gorm.DB, repl Replicator, peer *x509.Certificate, fresh []byte, id string) error {
	cert, err := certInfo(fresh)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	rec, err := loadNodeKeys(db, id)
	if errors.Is(err, errNoPin) {
		return pinNodeKey(db, repl, fresh, id, "renewal")
	}
	if err != nil {
		return err
	}
	if !rec.holds(SPKIOf(peer), now) {
		return fmt.Errorf("%w: the key this certificate was made with is not the one admitted for %s", ErrUnauthorized, id)
	}
	keep := []PinnedKey{{SPKI: SPKIOf(cert), Until: cert.NotAfter.UTC()}}
	for _, k := range rec.Keys {
		if k.SPKI == SPKIOf(cert) || !now.Before(k.Until) {
			continue
		}
		keep = append(keep, k)
	}
	rec.Keys, rec.By = keep, "renewal"
	return putNodeKeys(db, repl, id, rec)
}

func deleteNodeKeys(db *gorm.DB, repl Replicator, id string) error {
	return deleteSettings(db, repl, nodeKeyPrefix+id)
}

// CheckNodeKey refuses a certificate whose public key is not the one admitted for its node id. A node with no pin passes
// unless the fleet requires pins. Where the pin cannot be read the answer is an error: callers refuse, or keep an open
// connection, by the same rule as for the revoked list.
func CheckNodeKey(db *gorm.DB, c *x509.Certificate) error {
	id, ok := ca.NodeID(c)
	if !ok {
		return nil // not a node identity: other checks handle it
	}
	rec, err := loadNodeKeys(db, id)
	switch {
	case errors.Is(err, errNoPin):
		required, rerr := nodeKeysRequired(db)
		if rerr != nil {
			return rerr
		}
		if required {
			return fmt.Errorf("%w: no key is pinned for node %q", replicated.ErrKeyNotAdmitted, id)
		}
		return nil
	case err != nil:
		return err
	}
	if !rec.holds(SPKIOf(c), time.Now()) {
		return fmt.Errorf("%w: the certificate for node %q carries a key that was not admitted for it", replicated.ErrKeyNotAdmitted, id)
	}
	return nil
}

func nodeKeysRequired(db *gorm.DB) (bool, error) {
	var n int64
	err := db.Model(&models.Setting{}).Where("key = ?", NodeKeysRequiredKey).Count(&n).Error
	return n > 0, err
}

// PinOwnKey pins the key of this node's own certificate when nothing is pinned for it yet. The first node of a fleet
// made its identity itself, so no admission pinned it; renewals pin the rest.
func PinOwnKey(db *gorm.DB, repl Replicator, certPEM []byte) error {
	cert, err := certInfo(certPEM)
	if err != nil {
		return err
	}
	id, ok := ca.NodeID(cert)
	if !ok {
		return nil
	}
	if _, err := loadNodeKeys(db, id); !errors.Is(err, errNoPin) {
		return err
	}
	return pinNodeKey(db, repl, certPEM, id, "self")
}

// PinInfo is what an admin checks before requiring pins: which member, a short fingerprint of its current key, how the
// pin was made (enrol, renewal, self) and when.
type PinInfo struct {
	ID          string    `json:"id"`
	Fingerprint string    `json:"fingerprint"`
	By          string    `json:"by"`
	Since       time.Time `json:"since"`
}

// shortFingerprint writes a hash as colon-separated byte pairs, enough to compare by eye.
func shortFingerprint(spki string) string {
	if len(spki) > 16 {
		spki = spki[:16]
	}
	var b strings.Builder
	for i := 0; i+1 < len(spki); i += 2 {
		if i > 0 {
			b.WriteByte(':')
		}
		b.WriteString(spki[i : i+2])
	}
	return b.String()
}

// PinStatus says which of the given members have a pinned key (with a short fingerprint of its newest key and how it was
// made), which do not, and whether pins are required.
func PinStatus(db *gorm.DB, members []string) (pinned []PinInfo, missing []string, required bool, err error) {
	required, err = nodeKeysRequired(db)
	if err != nil {
		return nil, nil, false, err
	}
	for _, id := range members {
		rec, lerr := loadNodeKeys(db, id)
		switch {
		case lerr == nil:
			info := PinInfo{ID: id, By: rec.By, Since: rec.Since}
			if len(rec.Keys) > 0 {
				info.Fingerprint = shortFingerprint(rec.Keys[0].SPKI)
			}
			pinned = append(pinned, info)
		case errors.Is(lerr, errNoPin):
			missing = append(missing, id)
		default:
			return nil, nil, false, lerr
		}
	}
	return pinned, missing, required, nil
}

// ErrPinsMissing is returned when pins cannot be required yet because some members have none.
var ErrPinsMissing = errors.New("some members have no pinned key yet")

// RequirePins turns on the rule that every member must have a pinned key. It refuses, naming them, while any current
// member has none: a member pins its own key shortly after it starts on a build that knows pins, so wait for that.
func RequirePins(db *gorm.DB, repl Replicator, members []string) error {
	_, missing, _, err := PinStatus(db, members)
	if err != nil {
		return err
	}
	if len(missing) > 0 {
		return fmt.Errorf("%w: %s", ErrPinsMissing, strings.Join(missing, ", "))
	}
	return putSetting(db, repl, NodeKeysRequiredKey, time.Now().UTC().Format(time.RFC3339))
}
