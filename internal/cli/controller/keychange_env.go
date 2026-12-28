package controller

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strconv"
	"time"

	"gorm.io/gorm"

	"github.com/dsyorkd/pi-controller/internal/fleet/keychange"
	"github.com/dsyorkd/pi-controller/internal/fleet/replicated"
	"github.com/dsyorkd/pi-controller/internal/fleet/staged"
	"github.com/dsyorkd/pi-controller/internal/fleetsecret"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/services"
)

// signingKeyBytes is how many random bytes the new signing key is made of; the key is their hex text, like the one
// EnsureSecretFile makes.
const signingKeyBytes = 64

// keyKind says which shared key a change is about: the settings that carry it and how a new one is made.
type keyKind struct {
	name      string
	owner     string // written into the record, which is stored as a claim (see staged.Store)
	recordKey string
	ackPrefix string
	nextKey   string // the setting that holds the new key while a change runs
	sharedKey string // the setting that holds the fleet's key
	newKey    func() ([]byte, error)
}

var (
	signingKind = keyKind{name: "sign-in", owner: "fleet-signing-key-change", recordKey: replicated.SigningKeyChangeKey,
		ackPrefix: replicated.SigningKeyChangeAckPrefix, nextKey: replicated.NextSigningKey, sharedKey: replicated.SharedSigningKey,
		newKey: func() ([]byte, error) {
			raw := make([]byte, signingKeyBytes)
			_, err := rand.Read(raw)
			return []byte(hex.EncodeToString(raw)), err
		}}
	storedKind = keyKind{name: "stored-secrets", owner: "fleet-stored-key-change", recordKey: replicated.StoredKeyChangeKey,
		ackPrefix: replicated.StoredKeyChangeAckPrefix, nextKey: replicated.NextStoredKey, sharedKey: replicated.SharedStoredKey,
		newKey: func() ([]byte, error) {
			raw := make([]byte, 32)
			_, err := rand.Read(raw)
			return raw, err
		}}
)

// keychangeBase is the part of keychange.Env that is the same for every key: the record, the acknowledgements and the
// shared copies of the new key.
type keychangeBase struct {
	s    *sharedSecrets
	kind keyKind
}

func (e keychangeBase) store() staged.Store {
	return staged.Store{Owner: e.kind.owner, Key: e.kind.recordKey, Node: e.s.node, Repl: e.s.repl,
		Setting: e.setting, Timeout: services.ReplicateTimeout}
}

func (e keychangeBase) setting(key string) (string, bool, error) {
	var row models.Setting
	err := e.s.db.DB().Where("key = ?", key).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return "", false, nil
	}
	return row.Value, err == nil, err
}

func (e keychangeBase) Self() string   { return e.s.memberID }
func (e keychangeBase) IsLeader() bool { return e.s.node != nil && e.s.node.IsLeader() }
func (e keychangeBase) Now() time.Time { return time.Now().UTC() }
func (e keychangeBase) Barrier() error { return e.s.node.Barrier(staged.BarrierTimeout) }

func (e keychangeBase) Members() ([]string, error) { return e.s.node.MemberIDs() }

func (e keychangeBase) Record() (keychange.Record, bool, error) {
	var rec keychange.Record
	found, err := e.store().Get(&rec)
	if err != nil || !found {
		return keychange.Record{}, false, err
	}
	return rec, true, nil
}

func (e keychangeBase) ClaimRecord(old *keychange.Record, next keychange.Record) error {
	if old == nil {
		return e.store().Claim(nil, next)
	}
	return e.store().Claim(*old, next)
}

func (e keychangeBase) DeleteRecord(old keychange.Record) error { return e.store().Delete(old) }

func (e keychangeBase) Ack(id string) (staged.Ack, bool, error) {
	v, ok, err := e.setting(e.kind.ackPrefix + id)
	if err != nil || !ok {
		return staged.Ack{}, false, err
	}
	a, ok := staged.ParseAck(v)
	return a, ok, nil // an unreadable acknowledgement counts as none
}

func (e keychangeBase) PutAck(a staged.Ack) error {
	return e.s.repl.Replicate(replicated.Command{Type: replicated.CmdSetSetting, Key: e.kind.ackPrefix + e.s.memberID, Value: a.String()})
}

// commonBlocked is what stops any key change: another change of a key, a change of the fleet secret, or a node removed
// as compromised while the fleet secret has not moved on since.
func (e keychangeBase) commonBlocked() (string, error) {
	for _, other := range []struct{ key, text string }{
		{replicated.SecretRotationKey, "a change of the fleet secret is running; let it finish first"},
		{replicated.SigningKeyChangeKey, "a change of the sign-in key is running; let it finish first"},
		{replicated.StoredKeyChangeKey, "a change of the key that seals stored secrets is running; let it finish first"},
	} {
		if _, running, err := e.setting(other.key); err != nil {
			return "", err
		} else if running {
			return other.text, nil
		}
	}
	keys, _, err := fleetsecret.LoadKeyset(e.s.secretFile)
	if err != nil {
		return "", err
	}
	var marks []models.Setting
	if err := e.s.db.DB().Where("key LIKE ?", replicated.CompromisedPrefix+"%").Find(&marks).Error; err != nil {
		return "", err
	}
	for _, m := range marks {
		gen, perr := strconv.Atoi(m.Value)
		if perr != nil || gen >= keys.Current().N {
			return fmt.Sprintf("%s was removed as compromised and the fleet secret has not been changed since; run `pi fleet secret rotate` first, "+
				"or the new key would be sealed under a secret that node still holds", m.Key[len(replicated.CompromisedPrefix):]), nil
		}
	}
	return "", nil
}

// openShared opens a value sealed under the fleet secret, under any generation this member still holds.
func (e keychangeBase) openShared(sealed string) ([]byte, error) {
	keys, _, err := fleetsecret.LoadKeyset(e.s.secretFile)
	if err != nil {
		return nil, err
	}
	var last error
	for _, k := range keys.DeriveAll(sharedSecretsLabel) {
		box, berr := services.NewSecretBoxFromKey(k)
		if berr != nil {
			return nil, berr
		}
		enc, oerr := box.Open(sealed)
		if oerr != nil {
			last = oerr
			continue
		}
		return base64.StdEncoding.DecodeString(enc)
	}
	return nil, fmt.Errorf("open the shared key: %w", last)
}

// Make creates the new key and shares it, sealed under the fleet secret.
func (e keychangeBase) Make() error {
	raw, err := e.kind.newKey()
	if err != nil {
		return err
	}
	box, err := fleetSecretBox(e.s.secretFile)
	if err != nil {
		return err
	}
	sealed, err := box.Seal(base64.StdEncoding.EncodeToString(raw))
	if err != nil {
		return err
	}
	return e.s.repl.Replicate(replicated.Command{Type: replicated.CmdSetSetting, Key: e.kind.nextKey, Value: sealed})
}

// next is the new key. Its absence is an error: the record only exists after the key was shared, so a member that
// cannot see it yet is behind and tries again.
func (e keychangeBase) next() ([]byte, error) {
	sealed, ok, err := e.setting(e.kind.nextKey)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errors.New("the new key has not reached this member yet")
	}
	return e.openShared(sealed)
}

// Finish makes the new key the fleet's key. The shared copy of the new key goes last, so a leader that fails halfway
// finds the new key still there and repeats the first step.
func (e keychangeBase) Finish() error {
	if err := e.s.node.Barrier(staged.BarrierTimeout); err != nil {
		return err
	}
	sealed, ok, err := e.setting(e.kind.nextKey)
	if err != nil || !ok {
		return err // already finished by an earlier attempt
	}
	if err := e.s.repl.Replicate(replicated.Command{Type: replicated.CmdSetSetting, Key: e.kind.sharedKey, Value: sealed}); err != nil {
		return err
	}
	return e.s.repl.Replicate(replicated.Command{Type: replicated.CmdDeleteSetting, Key: e.kind.nextKey})
}

// dropAbandoned removes a new key that was shared but never used. Leader only.
func (e keychangeBase) dropAbandoned() error {
	if _, ok, err := e.setting(e.kind.nextKey); err != nil || !ok {
		return err
	}
	// A leader that has not applied everything yet may not have seen the record: wait for it, then look again.
	if err := e.s.node.Barrier(staged.BarrierTimeout); err != nil {
		return err
	}
	if _, running, err := e.Record(); err != nil || running {
		return err
	}
	return e.s.repl.Replicate(replicated.Command{Type: replicated.CmdDeleteSetting, Key: e.kind.nextKey})
}

// keychangeRunning says whether a change of this kind of key is under way, as this member sees it.
func (e keychangeBase) running() bool {
	_, ok, err := e.setting(e.kind.recordKey)
	return err != nil || ok
}

// keychangeEnv is keychange.Env for the sign-in signing key, on top of the replicated settings, the jwt.secret file
// and the running AuthManager.
type keychangeEnv struct{ keychangeBase }

func newSigningEnv(s *sharedSecrets) keychangeEnv {
	return keychangeEnv{keychangeBase{s: s, kind: signingKind}}
}

func (e keychangeEnv) nextPath() string { return e.s.jwtPath + ".next" }

// Reseal does nothing: the signing key protects nothing that is stored.
func (e keychangeEnv) Reseal() error { return nil }

// Blocked says why the key may not be changed now.
func (e keychangeEnv) Blocked() (string, error) {
	if e.s.auth == nil || e.s.jwtPath == "" {
		return "the sign-in key is set by the environment (PI_CONTROLLER_JWT_SECRET) on this node and cannot be changed from here", nil
	}
	return e.commonBlocked()
}

func (e keychangeEnv) Accept() error {
	key, err := e.next()
	if err != nil {
		return err
	}
	if cur, rerr := os.ReadFile(e.nextPath()); rerr != nil || !bytes.Equal(cur, key) {
		if err := writeFileAtomic(e.nextPath(), key); err != nil {
			return err
		}
	}
	sign, also := e.s.auth.Keys()
	if bytes.Equal(sign, key) || containsKey(also, key) {
		return nil
	}
	e.s.auth.SetKeys(sign, append(also, key)...)
	return nil
}

func (e keychangeEnv) Use(dropOld bool) error {
	key, err := e.next()
	if err != nil {
		return err
	}
	sign, also := e.s.auth.Keys()
	switch {
	case dropOld:
		if !bytes.Equal(sign, key) || len(also) > 0 {
			e.s.auth.SetKeys(key)
		}
	case !bytes.Equal(sign, key):
		keep := [][]byte{sign}
		for _, k := range also {
			if !bytes.Equal(k, key) {
				keep = append(keep, k)
			}
		}
		e.s.auth.SetKeys(key, keep...)
	}
	return nil
}

func containsKey(list [][]byte, key []byte) bool {
	for _, k := range list {
		if bytes.Equal(k, key) {
			return true
		}
	}
	return false
}

// Settle runs when no change is running. Every member goes back to the fleet's key alone and forgets the extra one; the
// leader also removes a new key that was shared but never used.
func (e keychangeEnv) Settle() error {
	if e.s.auth == nil || e.s.jwtPath == "" {
		return nil
	}
	if e.IsLeader() {
		if err := e.dropAbandoned(); err != nil {
			return err
		}
	}
	// With nothing extra to forget the ordinary sync of the shared key does the rest, as it always did.
	_, also := e.s.auth.Keys()
	_, statErr := os.Stat(e.nextPath())
	if len(also) == 0 && errors.Is(statErr, os.ErrNotExist) {
		return nil
	}
	sealed, ok, err := e.setting(replicated.SharedSigningKey)
	if err != nil || !ok {
		return err
	}
	want, err := e.openShared(sealed)
	if err != nil {
		return err
	}
	if have, rerr := os.ReadFile(e.s.jwtPath); rerr != nil || !bytes.Equal(have, want) {
		if err := writeFileAtomic(e.s.jwtPath, want); err != nil {
			return err
		}
	}
	e.s.auth.SetKeys(want)
	if err := os.Remove(e.nextPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	e.s.log.WithField("setting", settingSharedJWT).Info("Now using the fleet's shared secret")
	return nil
}

// keychangeRunning says whether a change of the signing key is under way, as this member sees it.
func (s *sharedSecrets) keychangeRunning() bool { return newSigningEnv(s).running() }

// anyKeychangeRunning says whether a change of either shared key is under way.
func (s *sharedSecrets) anyKeychangeRunning() bool {
	return newSigningEnv(s).running() || newStoredEnv(s).running()
}
