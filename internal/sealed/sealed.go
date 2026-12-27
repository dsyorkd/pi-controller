// Package sealed keeps the few long-lived secrets the controller stores for other machines (agent tokens, K3s join
// tokens, kubeconfigs) encrypted in its database. A value is tied to the table, column and row it was written for,
// so copying a sealed value into another row does not open. The key is held by a Box that the controller installs at
// start-up; before that, or when sealing is off, values are stored as they come.
package sealed

import (
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
)

// Prefix starts every sealed value written so far. A value without it (or without PrefixV2) is plaintext from before
// sealing was on.
const Prefix = "sealed:v1:"

// PrefixV2 starts a value that names the key it was sealed with: sealed:v2:<key id>:<data>. Every build from the one that
// introduced this prefix reads such values; none writes them yet. The writer comes in a later release, once every member
// of a fleet reports ReadVersion 2, so that no member ever meets a value it takes for plain text.
const PrefixV2 = "sealed:v2:"

// ReadVersion is the newest format of sealed values this build can read. Members tell the fleet through gossip.
const ReadVersion = 2

// ErrNoKey is returned for a sealed value that cannot be opened because no key is installed.
var ErrNoKey = errors.New("sealed: this value is sealed but no key is available to open it")

// Box seals and opens a value with the extra data that binds it to its place.
type Box interface {
	SealBound(plain, aad string) (string, error)
	OpenBound(sealed, aad string) (string, error)
}

type holder struct{ box Box }

var current atomic.Pointer[holder]

// Use installs the box. A nil box turns sealing off.
func Use(b Box) {
	if b == nil {
		current.Store(nil)
		return
	}
	current.Store(&holder{box: b})
}

// Swap installs b and returns the box that was installed before, so a test can put it back.
func Swap(b Box) Box {
	var old *holder
	if b == nil {
		old = current.Swap(nil)
	} else {
		old = current.Swap(&holder{box: b})
	}
	if old == nil {
		return nil
	}
	return old.box
}

// Installed returns the box that seals, or nil when sealing is off.
func Installed() Box {
	h := current.Load()
	if h == nil {
		return nil
	}
	return h.box
}

// Active reports whether new values are sealed.
func Active() bool { return current.Load() != nil }

// IsLocal reports whether v is sealed with this controller's own key, in either format.
func IsLocal(v string) bool { return strings.HasPrefix(v, Prefix) || strings.HasPrefix(v, PrefixV2) }

// IsSealed reports whether v is protected already, either way: sealed locally or an envelope for the replicated
// records. Neither is plain text, and neither is sealed again.
func IsSealed(v string) bool { return IsLocal(v) || IsEnvelope(v) }

func bind(table, column string, id uint) string {
	return fmt.Sprintf("pi-controller/%s/%s/%d", table, column, id)
}

// Seal returns plain sealed for the given row. Empty and already sealed values, and every value while sealing is
// off, come back unchanged.
func Seal(table, column string, id uint, plain string) (string, error) {
	h := current.Load()
	if h == nil || plain == "" || IsSealed(plain) {
		return plain, nil
	}
	if id == 0 {
		return "", fmt.Errorf("sealed: %s.%s has no row id to bind to", table, column)
	}
	return h.box.SealBound(plain, bind(table, column, id))
}

// Open returns the plain value. A value that is not sealed is plaintext from before sealing and is returned as it is.
// A sealed value that cannot be opened is an error, never an empty string.
func Open(table, column string, id uint, v string) (string, error) {
	if IsEnvelope(v) {
		return "", fmt.Errorf("sealed: %s.%s of row %d holds a fleet envelope: open it with OpenRecord", table, column, id)
	}
	if !IsLocal(v) {
		return v, nil
	}
	h := current.Load()
	if h == nil {
		return "", ErrNoKey
	}
	if id == 0 {
		return "", fmt.Errorf("sealed: %s.%s was read without its row id, so it cannot be opened", table, column)
	}
	plain, err := h.box.OpenBound(v, bind(table, column, id))
	if err != nil {
		return "", fmt.Errorf("sealed: %s.%s of row %d cannot be opened: %w", table, column, id, err)
	}
	return plain, nil
}

// Settings that describe this controller's own sealing. They belong to one member and are never replicated, imported
// or restored from a snapshot: another member's key check would not open with this member's key.
const (
	// SettingMarker says that sealing has been on for this database, so a missing key is never a fresh start.
	SettingMarker = "secrets.sealed"
	// SettingCheck holds a small known value sealed with the key, to tell a wrong key from a damaged row.
	SettingCheck = "secrets.check"
	// SettingPendingCopy names the plain-text database copy taken for a sealing pass that has not finished.
	SettingPendingCopy = "secrets.seal.copy"
)

// MemberSettings lists them.
var MemberSettings = []string{SettingMarker, SettingCheck, SettingPendingCopy}

// IsMemberSetting reports whether key is one of the member's own sealing settings.
func IsMemberSetting(key string) bool {
	for _, k := range MemberSettings {
		if k == key {
			return true
		}
	}
	return false
}
