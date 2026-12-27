package controller

import (
	"errors"
	"strconv"

	"github.com/dsyorkd/pi-controller/internal/fleet/keychange"
	"github.com/dsyorkd/pi-controller/internal/fleet/replicated"
	"github.com/dsyorkd/pi-controller/internal/fleetsecret"
)

// keyChanger is what the admin routes use to change the sign-in signing key.
type keyChanger struct{ eng *keychange.Engine }

func (k keyChanger) Start(now bool) error              { return k.eng.Start(keychange.StartOptions{Now: now}) }
func (k keyChanger) Status() (keychange.Status, error) { return k.eng.Status() }
func (k keyChanger) Abort() error                      { return k.eng.Abort() }
func (k keyChanger) Without(ids ...string) error       { return k.eng.Without(ids...) }

// errKeysRunning is why a change of the fleet secret does not start while the signing key is being changed: the new key
// is sealed under the fleet secret and both changes drop older generations.
var errKeysRunning = errors.New("a change of the sign-in key is running; let it finish first")

// compromisedMarker writes the "removed as compromised" mark.
type compromisedMarker struct {
	s          *sharedSecrets
	secretFile string
}

// MarkCompromised records which generation of the fleet secret was current when id was removed as compromised.
func (m compromisedMarker) MarkCompromised(id string) error {
	keys, _, err := fleetsecret.LoadKeyset(m.secretFile)
	if err != nil {
		return err
	}
	return m.s.repl.Replicate(replicated.Command{Type: replicated.CmdSetSetting, Key: replicated.CompromisedPrefix + id,
		Value: strconv.Itoa(keys.Current().N)})
}
