package controller

import (
	"fmt"
	"strings"
	"time"

	"github.com/dsyorkd/pi-controller/internal/fleet/rotation"
	"github.com/dsyorkd/pi-controller/internal/fleetsecret"
)

// secretRotator is what the admin routes use to change and export the fleet secret.
type secretRotator struct {
	eng        *rotation.Engine
	secretFile string
	dataDir    string
	// keysRunning says whether a change of the sign-in key is running; the two do not run together.
	keysRunning func() bool
}

func (r secretRotator) Start(o rotation.StartOptions) error {
	if r.keysRunning != nil && r.keysRunning() {
		return errKeysRunning
	}
	return r.eng.Start(o)
}
func (r secretRotator) Status() (rotation.Status, error) { return r.eng.Status() }
func (r secretRotator) Abort() error                     { return r.eng.Abort() }
func (r secretRotator) Without(ids ...string) error      { return r.eng.Without(ids...) }

// Export writes who asked to the audit file and only then returns the current secret.
func (r secretRotator) Export(who string) (string, int, error) {
	keys, _, err := fleetsecret.LoadKeyset(r.secretFile)
	if err != nil {
		return "", 0, err
	}
	g := keys.Current()
	who = "admin " + strings.Map(func(c rune) rune {
		if c < 0x20 || c == 0x7f {
			return '_'
		}
		return c
	}, who)
	if err := auditSecretExportBy(r.dataDir, g, time.Now(), who); err != nil {
		return "", 0, fmt.Errorf("the export was not written to the audit file: %w", err)
	}
	return string(g.Secret), g.N, nil
}
