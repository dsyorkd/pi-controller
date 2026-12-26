package controller

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/dsyorkd/pi-controller/internal/ca"
	"github.com/dsyorkd/pi-controller/internal/fleet/replicated"
	"github.com/dsyorkd/pi-controller/internal/fleet/rotation"
	"github.com/dsyorkd/pi-controller/internal/fleetsecret"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/services"
)

// rotationOwner is the owner written into the rotation record, which is stored as a claim so that only a change of the
// record the leader has seen is applied (see replicated.CmdClaimSetting). A claim needs no new command type.
const rotationOwner = "fleet-secret-rotation"

// rotationHost is what the real Env needs from the rest of the controller.
type rotationHost struct {
	selfID     string
	secretFile string
	db         *gorm.DB
	repl       services.Replicator
	node       *replicated.Node
	key        *ca.HolderKey
	// revoke revokes the certificates issued for a node id.
	revoke func(id string) (int, error)
	// apply installs a keyset in every keyring of this process; reseal writes the shared secrets and the CA root again
	// under the current generation; snapshot takes a snapshot and rewrites local values sealed under an older key.
	apply    func(*fleetsecret.Keyset) error
	reseal   func() error
	snapshot func() error
}

// rotationEnv is rotation.Env on top of the replicated settings, the node's certificates and its keyset file.
type rotationEnv struct{ rotationHost }

func newRotationEnv(h rotationHost) rotationEnv { return rotationEnv{h} }

func (e rotationEnv) Self() string   { return e.selfID }
func (e rotationEnv) IsLeader() bool { return e.node != nil && e.node.IsLeader() }
func (e rotationEnv) Now() time.Time { return time.Now().UTC() }
func (e rotationEnv) setting(key string) (string, bool, error) {
	var row models.Setting
	err := e.db.Where("key = ?", key).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return "", false, nil
	}
	return row.Value, err == nil, err
}

// The record is a claim whose last field holds the record: owner|0|<base64 json>.
func encodeRecord(rec rotation.Record) (string, error) {
	raw, err := json.Marshal(rec)
	if err != nil {
		return "", err
	}
	return replicated.ClaimValue(rotationOwner, 0, base64.RawURLEncoding.EncodeToString(raw)), nil
}

func decodeRecord(v string) (rotation.Record, error) {
	i := strings.LastIndex(v, "|")
	if i < 0 {
		return rotation.Record{}, errors.New("the rotation record is not readable")
	}
	raw, err := base64.RawURLEncoding.DecodeString(v[i+1:])
	if err != nil {
		return rotation.Record{}, err
	}
	var rec rotation.Record
	return rec, json.Unmarshal(raw, &rec)
}

func (e rotationEnv) Record() (rotation.Record, bool, error) {
	v, ok, err := e.setting(replicated.SecretRotationKey)
	if err != nil || !ok {
		return rotation.Record{}, false, err
	}
	rec, err := decodeRecord(v)
	return rec, err == nil, err
}

func sameRecord(a, b rotation.Record) bool {
	return a.Epoch == b.Epoch && a.Nonce == b.Nonce && a.Phase == b.Phase
}

// checkStored refuses a write that is not about the record the caller read: the epoch, the attempt and the phase must
// all be the same. This is what stops a second change and what makes a late writer fail.
func (e rotationEnv) checkStored(old *rotation.Record) error {
	cur, exists, err := e.Record()
	if err != nil {
		return err
	}
	switch {
	case old == nil && exists, old != nil && (!exists || !sameRecord(cur, *old)):
		return rotation.ErrStale
	}
	return nil
}

// ClaimRecord writes next in place of old. The claim carries the record the caller read (old, encoded the same way it
// was stored), and every member compares it with its own copy when it applies the claim, so a leader that is behind, or
// a late writer, changes nothing. Before that the leader waits until it has applied everything the group committed.
func (e rotationEnv) ClaimRecord(old *rotation.Record, next rotation.Record) error {
	if err := e.node.Barrier(rotationBarrierTimeout); err != nil {
		return err
	}
	if err := e.checkStored(old); err != nil {
		return err
	}
	v, err := encodeRecord(next)
	if err != nil {
		return err
	}
	var expect *string
	if old != nil {
		x, err := encodeRecord(*old)
		if err != nil {
			return err
		}
		expect = &x
	}
	err = e.node.ClaimExpecting(replicated.SecretRotationKey, v, expect, services.ReplicateTimeout)
	if errors.Is(err, replicated.ErrClaimed) {
		return rotation.ErrStale
	}
	return err
}

// rotationBarrierTimeout is how long the leader waits to have applied everything committed before it works on the record.
const rotationBarrierTimeout = 10 * time.Second

func (e rotationEnv) DeleteRecord(old rotation.Record) error {
	if err := e.node.Barrier(rotationBarrierTimeout); err != nil {
		return err
	}
	if err := e.checkStored(&old); err != nil {
		return err
	}
	return e.repl.Replicate(replicated.Command{Type: replicated.CmdDeleteSetting, Key: replicated.SecretRotationKey})
}

func (e rotationEnv) Ack(id string) (rotation.Ack, bool, error) {
	v, ok, err := e.setting(replicated.SecretAckPrefix + id)
	if err != nil || !ok {
		return rotation.Ack{}, false, err
	}
	nonce, level, found := strings.Cut(v, ":")
	n, perr := strconv.Atoi(level)
	if !found || perr != nil {
		return rotation.Ack{}, false, nil // an unreadable acknowledgement counts as none
	}
	return rotation.Ack{Nonce: nonce, Level: rotation.Level(n)}, true, nil
}

func (e rotationEnv) PutAck(a rotation.Ack) error {
	return e.repl.Replicate(replicated.Command{Type: replicated.CmdSetSetting, Key: replicated.SecretAckPrefix + e.selfID,
		Value: a.Nonce + ":" + strconv.Itoa(int(a.Level))})
}

// Certificates lists the members that may be given the new secret: in the group now, and holding a fleet certificate
// that has not been revoked. A node the fleet has no issued certificate on record for (the first one) counts while it is
// in the group, since removing it from the group is what stops it.
func (e rotationEnv) Certificates() ([]string, error) {
	members, err := e.node.MemberIDs()
	if err != nil {
		return nil, err
	}
	live, ever, err := services.CertificateHolders(e.db)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, id := range members {
		if live[id] || !ever[id] {
			out = append(out, id)
		}
	}
	return out, nil
}

func (e rotationEnv) MemberKey(id string) ([]byte, bool, error) {
	v, ok, err := e.setting(replicated.MemberKeyPrefix + id)
	if err != nil || !ok {
		return nil, false, err
	}
	pub, err := base64.StdEncoding.DecodeString(v)
	return pub, err == nil, nil
}

// Revoke cuts each id off: its certificates are revoked and it is removed from the group.
func (e rotationEnv) Revoke(ids []string) error {
	for _, id := range ids {
		if _, err := e.revoke(id); err != nil {
			return fmt.Errorf("revoke the certificates of %s: %w", id, err)
		}
		if e.node.IsMember(id) {
			if err := e.node.RemoveServer(id); err != nil {
				return fmt.Errorf("remove %s from the group: %w", id, err)
			}
		}
	}
	return nil
}

// RevocationInForce says whether this member's own view already refuses every id.
func (e rotationEnv) RevocationInForce(ids []string) (bool, error) {
	certs, err := e.Certificates()
	if err != nil {
		return false, err
	}
	for _, c := range certs {
		for _, id := range ids {
			if c == id {
				return false, nil
			}
		}
	}
	return true, nil
}

func (e rotationEnv) Keyset() (*fleetsecret.Keyset, error) {
	ks, _, err := fleetsecret.LoadKeyset(e.secretFile)
	return ks, err
}

func (e rotationEnv) SaveKeyset(ks *fleetsecret.Keyset) error { return ks.Save(e.secretFile) }
func (e rotationEnv) Apply(ks *fleetsecret.Keyset) error      { return e.apply(ks) }
func (e rotationEnv) Reseal() error                           { return e.reseal() }
func (e rotationEnv) Snapshot() error                         { return e.snapshot() }

func wrapContext(epoch int, id string) []byte {
	return []byte("pi-controller fleet secret wrap|" + strconv.Itoa(epoch) + "|" + id)
}

func (e rotationEnv) Wrap(pub []byte, epoch int, id string, secret []byte) ([]byte, error) {
	return ca.SealToPublic(pub, wrapContext(epoch, id), secret)
}

func (e rotationEnv) Unwrap(epoch int, blob []byte) ([]byte, error) {
	return e.key.OpenSealed(wrapContext(epoch, e.selfID), blob)
}
