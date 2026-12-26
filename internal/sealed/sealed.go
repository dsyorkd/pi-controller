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

// Prefix starts every sealed value. A value without it is plaintext from before sealing was on.
const Prefix = "sealed:v1:"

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

// Active reports whether new values are sealed.
func Active() bool { return current.Load() != nil }

// IsSealed reports whether v is a sealed value.
func IsSealed(v string) bool { return strings.HasPrefix(v, Prefix) }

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
	if !IsSealed(v) {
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
