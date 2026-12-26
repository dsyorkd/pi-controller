package fleetsecret

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

// KeysSuffix is added to the secret file's path to name the keyset file.
const KeysSuffix = ".keys"

// ErrDamagedKeyset is returned when the keyset file exists but cannot be trusted. A member in that state must not
// start replicating: it cannot tell which generation is the current one, and it never falls back to the secret file.
var ErrDamagedKeyset = errors.New("fleet keyset file is damaged: restore it from a healthy member (`pi fleet secret export`); the secret file is not used in its place")

// Generation is one secret of the fleet and the number it was given. Generation 0 is the secret file itself.
type Generation struct {
	N      int
	Secret []byte
}

// ID names a generation without revealing it: the first four bytes of the SHA-256 of the secret, in hex.
func (g Generation) ID() string {
	sum := sha256.Sum256(g.Secret)
	return hex.EncodeToString(sum[:4])
}

// Keyset is every generation of the fleet secret this member still accepts. The current one makes new seals; the
// others only open what was sealed before. With one generation (a secret file and no keyset file) it behaves exactly
// as the single secret did before.
type Keyset struct {
	// Gens holds the current generation first, then the older ones, newest first.
	Gens []Generation
	// FromFile is true when the generations came from a keyset file rather than the secret file alone.
	FromFile bool
}

type keysetFile struct {
	Current int            `json:"current"`
	Keys    []keysetFileGn `json:"keys"`
}

type keysetFileGn struct {
	N      int    `json:"n"`
	Secret string `json:"secret"` // hex
}

// KeysPath is where the keyset file for a secret file lives.
func KeysPath(secretFile string) string { return secretFile + KeysSuffix }

// LoadKeyset reads the fleet's generations. When the keyset file exists it wins and the secret file is not read for
// secrets at all (it stays generation 0 only for the first keyset file made from it); a keyset file that cannot be
// read or parsed, names a missing current generation, repeats a number or holds an empty secret is ErrDamagedKeyset.
// Warnings are about the current secret, as Load words them. Stale temporary files from an interrupted write are
// removed.
func LoadKeyset(secretFile string) (*Keyset, []string, error) {
	removeStaleTemp(KeysPath(secretFile))
	raw, err := os.ReadFile(KeysPath(secretFile)) //nolint:gosec // beside the operator's configured secret file
	switch {
	case err == nil:
		return loadKeysetFile(secretFile, raw)
	case errors.Is(err, os.ErrNotExist):
		secret, warnings, lerr := Load(secretFile)
		if lerr != nil {
			return nil, nil, lerr
		}
		return &Keyset{Gens: []Generation{{N: 0, Secret: secret}}}, warnings, nil
	default:
		return nil, nil, fmt.Errorf("%w: %s could not be read: %v", ErrDamagedKeyset, KeysPath(secretFile), err)
	}
}

func loadKeysetFile(secretFile string, raw []byte) (*Keyset, []string, error) {
	var kf keysetFile
	if err := json.Unmarshal(raw, &kf); err != nil {
		return nil, nil, fmt.Errorf("%w: %s does not parse", ErrDamagedKeyset, KeysPath(secretFile))
	}
	seen := map[int]bool{}
	var gens []Generation
	for _, k := range kf.Keys {
		b, err := hex.DecodeString(k.Secret)
		if err != nil || len(b) == 0 || k.N < 0 || seen[k.N] {
			return nil, nil, fmt.Errorf("%w: %s holds a bad generation", ErrDamagedKeyset, KeysPath(secretFile))
		}
		seen[k.N] = true
		gens = append(gens, Generation{N: k.N, Secret: b})
	}
	if !seen[kf.Current] {
		return nil, nil, fmt.Errorf("%w: %s names generation %d, which it does not hold", ErrDamagedKeyset, KeysPath(secretFile), kf.Current)
	}
	sort.Slice(gens, func(i, j int) bool { return gens[i].N > gens[j].N })
	// The current one first, then the rest by number, newest first.
	for i, g := range gens {
		if g.N == kf.Current {
			gens[0], gens[i] = gens[i], gens[0]
			break
		}
	}
	ks := &Keyset{Gens: gens, FromFile: true}
	var warnings []string
	if runtime.GOOS != "windows" {
		if st, serr := os.Stat(KeysPath(secretFile)); serr == nil && st.Mode().Perm()&0o077 != 0 {
			warnings = append(warnings, fmt.Sprintf("fleet keyset file %q can be read by other users (mode %#o); make it 0600", KeysPath(secretFile), st.Mode().Perm()))
		}
	}
	if len(ks.Current().Secret) < MinLen {
		warnings = append(warnings, fmt.Sprintf("the current fleet secret is only %d bytes; use at least %d", len(ks.Current().Secret), MinLen))
	}
	return ks, warnings, nil
}

// LoadKeysetStrict is LoadKeyset, but a weak current secret is an error, as LoadStrict does for the single secret.
func LoadKeysetStrict(secretFile string) (*Keyset, error) {
	ks, warnings, err := LoadKeyset(secretFile)
	if err != nil {
		return nil, err
	}
	if len(warnings) > 0 {
		return nil, errors.New(warnings[0])
	}
	return ks, nil
}

// Current is the generation new seals are made with.
func (k *Keyset) Current() Generation { return k.Gens[0] }

// Secrets returns every accepted secret, the current one first.
func (k *Keyset) Secrets() [][]byte {
	out := make([][]byte, len(k.Gens))
	for i, g := range k.Gens {
		out[i] = g.Secret
	}
	return out
}

// Older returns the secrets that only open old data: every accepted secret except the current one.
func (k *Keyset) Older() [][]byte { return k.Secrets()[1:] }

// DeriveAll derives the key for one purpose from every generation, current first.
func (k *Keyset) DeriveAll(label string) [][]byte {
	out := make([][]byte, len(k.Gens))
	for i, g := range k.Gens {
		out[i] = Derive(g.Secret, label)
	}
	return out
}

// Has says whether generation n is held.
func (k *Keyset) Has(n int) bool {
	for _, g := range k.Gens {
		if g.N == n {
			return true
		}
	}
	return false
}

// WithGeneration returns a copy that also holds generation n, as an older generation: it opens what was sealed with it
// and seals nothing until MakeCurrent. Adding what is held already changes nothing.
func (k *Keyset) WithGeneration(n int, secret []byte) *Keyset {
	if k.Has(n) {
		return k.clone()
	}
	out := k.clone()
	out.Gens = append(out.Gens, Generation{N: n, Secret: append([]byte(nil), secret...)})
	out.order(k.Current().N)
	return out
}

// MakeCurrent returns a copy in which generation n seals. It is an error to name one that is not held.
func (k *Keyset) MakeCurrent(n int) (*Keyset, error) {
	if !k.Has(n) {
		return nil, fmt.Errorf("fleetsecret: generation %d is not held", n)
	}
	out := k.clone()
	out.order(n)
	return out, nil
}

// Drop returns a copy without the generations for which drop returns true. The current generation is never dropped.
func (k *Keyset) Drop(drop func(n int) bool) *Keyset {
	out := &Keyset{FromFile: k.FromFile}
	for i, g := range k.Gens {
		if i == 0 || !drop(g.N) {
			out.Gens = append(out.Gens, Generation{N: g.N, Secret: append([]byte(nil), g.Secret...)})
		}
	}
	return out
}

func (k *Keyset) clone() *Keyset {
	out := &Keyset{FromFile: k.FromFile}
	for _, g := range k.Gens {
		out.Gens = append(out.Gens, Generation{N: g.N, Secret: append([]byte(nil), g.Secret...)})
	}
	return out
}

// order puts generation current first and the rest newest first.
func (k *Keyset) order(current int) {
	sort.Slice(k.Gens, func(i, j int) bool {
		if k.Gens[i].N == current || k.Gens[j].N == current {
			return k.Gens[i].N == current
		}
		return k.Gens[i].N > k.Gens[j].N
	})
}

// Save writes the keyset file: to a temporary file in the same folder, synced, renamed over the real one, and the folder
// synced, so a crash leaves the old file or the new one and nothing between. It is how a later change of generation
// is made; nothing in this package makes one yet.
func (k *Keyset) Save(secretFile string) error {
	kf := keysetFile{Current: k.Current().N}
	for _, g := range k.Gens {
		kf.Keys = append(kf.Keys, keysetFileGn{N: g.N, Secret: hex.EncodeToString(g.Secret)})
	}
	data, err := json.Marshal(kf)
	if err != nil {
		return err
	}
	path := KeysPath(secretFile)
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600) //nolint:gosec // beside the operator's secret file
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

func syncDir(dir string) error {
	d, err := os.Open(dir) //nolint:gosec // the folder of the operator's secret file
	if err != nil {
		return err
	}
	defer d.Close()
	if err := d.Sync(); err != nil && !strings.Contains(err.Error(), "invalid argument") {
		return err
	}
	return nil
}

func removeStaleTemp(path string) { _ = os.Remove(path + ".tmp") }
