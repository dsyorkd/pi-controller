package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// keymapCalls records the set-keymap commands the fake saw; a command without --no-convert is not faked and fails.
var keymapCalls []string

// localeNode fakes localectl with its state kept in the files it would write (/etc/locale.conf, /etc/vconsole.conf),
// so putting a file back also puts the node back.
func localeNode(t *testing.T, lang, keymap string) (sysEnv, *struct{ lang, keymap string }) {
	t.Helper()
	e := fakeEnv(t, []string{"localectl", "locale"}, nil)
	writeFile(t, e.fs.root, "run/systemd/system/.keep", "")
	if lang != "" {
		writeFile(t, e.fs.root, "etc/locale.conf", "LANG="+lang+"\n")
	}
	if keymap != "" {
		writeFile(t, e.fs.root, "etc/vconsole.conf", "KEYMAP="+keymap+"\n")
	}
	get := func(rel, key string) string {
		b, err := os.ReadFile(filepath.Join(e.fs.root, rel))
		if err != nil {
			return ""
		}
		return strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(b)), key+"="))
	}
	require.NoError(t, os.MkdirAll(filepath.Join(e.fs.root, "etc"), 0o755))
	st := &struct{ lang, keymap string }{}
	keymapCalls = nil
	e.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		switch strings.Join(append([]string{name}, args...), " ") {
		case "localectl status":
			l := "System Locale: LANG=" + get("etc/locale.conf", "LANG") + "\n"
			if get("etc/locale.conf", "LANG") == "" {
				l = "System Locale: n/a\n"
			}
			k := "VC Keymap: " + get("etc/vconsole.conf", "KEYMAP") + "\n"
			if get("etc/vconsole.conf", "KEYMAP") == "" {
				k = "VC Keymap: (unset)\n"
			}
			return []byte("   " + l + "    " + k + "   X11 Layout: n/a\n"), nil
		case "locale -a":
			return []byte("C\nC.utf8\nen_GB.utf8\nen_US.utf8\nPOSIX\n"), nil
		case "localectl list-keymaps":
			return []byte("de\nus\nuk\n"), nil
		}
		if len(args) == 2 && name == "localectl" && args[0] == "set-locale" {
			v := strings.TrimPrefix(args[1], "LANG=")
			if v == "" {
				return nil, errors.New("Locale  is not valid, refusing.")
			}
			return nil, os.WriteFile(filepath.Join(e.fs.root, "etc/locale.conf"), []byte("LANG="+v+"\n"), 0o644)
		}
		if len(args) == 3 && name == "localectl" && args[0] == "--no-convert" && args[1] == "set-keymap" {
			keymapCalls = append(keymapCalls, strings.Join(args, " "))
			return nil, os.WriteFile(filepath.Join(e.fs.root, "etc/vconsole.conf"), []byte("KEYMAP="+args[2]+"\n"), 0o644)
		}
		return nil, errors.New("not faked: " + name + " " + strings.Join(args, " "))
	}
	st.lang, st.keymap = lang, keymap
	return e, st
}

func localeReq(action, name string) *pb.SystemChange {
	return &pb.SystemChange{Kind: "locale", LocaleAction: action, LocaleName: name}
}

func TestTheViewShowsWhatIsSetAndWhatTheNodeOffers(t *testing.T) {
	e, _ := localeNode(t, "en_GB.UTF-8", "uk")
	r := collectLocale(context.Background(), e)
	require.True(t, r.Known)
	assert.True(t, r.CanChange)
	assert.Equal(t, "en_GB.UTF-8", r.Lang)
	assert.Equal(t, "uk", r.Keymap)
	assert.Contains(t, r.Locales, "en_US.utf8")
	assert.Equal(t, []string{"de", "uk", "us"}, r.Keymaps)
	assert.Empty(t, r.X11Layout)
}

func TestWithoutLocalectlOrSystemdNothingIsOfferedAndTheChangeIsRefused(t *testing.T) {
	e := fakeEnv(t, nil, nil)
	r := collectLocale(context.Background(), e)
	assert.False(t, r.Known)
	assert.False(t, r.CanChange)
	assert.NotEmpty(t, r.Warnings)
	p, err := localeChange{}.plan(context.Background(), e, localeReq("set_keymap", "de"))
	require.NoError(t, err)
	assert.Contains(t, p.Refused, "localectl")
}

func TestOnlyNamesTheNodeListsAreAccepted(t *testing.T) {
	e, _ := localeNode(t, "en_GB.UTF-8", "uk")
	for _, c := range []*pb.SystemChange{localeReq("set_locale", "fr_FR.UTF-8"), localeReq("set_keymap", "zz"), localeReq("set_locale", "en_GB.UTF-8"), localeReq("set_keymap", "uk")} {
		p, err := localeChange{}.plan(context.Background(), e, c)
		require.NoError(t, err)
		assert.NotEmpty(t, p.Refused, c.LocaleName)
	}
	for _, c := range []*pb.SystemChange{localeReq("set_locale", "en_US.utf8; reboot"), localeReq("set_keymap", "../x"), localeReq("other", "de"), localeReq("set_locale", "")} {
		_, err := localeChange{}.plan(context.Background(), e, c)
		assert.Error(t, err, c.LocaleName)
	}
}

func TestALanguageSpelledWithEitherUTF8IsTheSameAndIsSetAsTheNodeSpellsIt(t *testing.T) {
	e, _ := localeNode(t, "en_GB.UTF-8", "uk")
	req := localeReq("set_locale", "en_US.UTF-8")
	p, err := localeChange{}.plan(context.Background(), e, req)
	require.NoError(t, err)
	require.Empty(t, p.Refused)
	assert.Equal(t, "en_US.utf8", p.After)
	c := newChanges(t)
	ch, err := c.apply(context.Background(), e, req, 1)
	require.NoError(t, err)
	assert.Equal(t, "en_US.utf8", readLocale(context.Background(), e).lang)
	require.NoError(t, localeChange{}.verify(context.Background(), e, req))
	require.Eventually(t, func() bool { g, _ := c.get(e, ch.ChangeId); return g != nil && g.State == changeReverted }, 10*time.Second, 20*time.Millisecond)
	assert.Equal(t, "en_GB.UTF-8", readLocale(context.Background(), e).lang, "put back unless confirmed")
}

func TestAKeyboardLayoutIsSetAndPutBackUnlessConfirmed(t *testing.T) {
	e, _ := localeNode(t, "en_GB.UTF-8", "uk")
	req := localeReq("set_keymap", "de")
	c := newChanges(t)
	ch, err := c.apply(context.Background(), e, req, 1)
	require.NoError(t, err)
	assert.Equal(t, "de", readLocale(context.Background(), e).keymap)
	require.NoError(t, localeChange{}.verify(context.Background(), e, req))
	require.Eventually(t, func() bool { g, _ := c.get(e, ch.ChangeId); return g != nil && g.State == changeReverted }, 10*time.Second, 20*time.Millisecond)
	assert.Equal(t, "uk", readLocale(context.Background(), e).keymap)
	assert.Equal(t, []string{"--no-convert set-keymap de", "--no-convert set-keymap uk"}, keymapCalls, "the change and its undo both keep localectl from writing the X11 layout")
}

func TestAnUnsetLanguageIsPutBackAsUnset(t *testing.T) {
	e, _ := localeNode(t, "", "")
	req := localeReq("set_locale", "C.utf8")
	c := newChanges(t)
	ch, err := c.apply(context.Background(), e, req, 1)
	require.NoError(t, err)
	assert.Equal(t, "C.utf8", readLocale(context.Background(), e).lang)
	require.Eventually(t, func() bool { g, _ := c.get(e, ch.ChangeId); return g != nil && g.State == changeReverted }, 10*time.Second, 20*time.Millisecond)
	assert.Equal(t, "", readLocale(context.Background(), e).lang)
	_, statErr := os.Stat(filepath.Join(e.fs.root, "etc/locale.conf"))
	assert.True(t, os.IsNotExist(statErr), "the file localectl made is taken away again")
}

func TestADebianBasedNodeChangesTheLanguageButNotTheKeyboardLayout(t *testing.T) {
	e, _ := localeNode(t, "en_GB.UTF-8", "")
	writeFile(t, e.fs.root, "etc/debian_version", "12.0\n")
	r := collectLocale(context.Background(), e)
	assert.True(t, r.CanChange)
	assert.False(t, r.CanChangeKeymap)
	assert.NotEmpty(t, r.Warnings)
	p, err := localeChange{}.plan(context.Background(), e, localeReq("set_keymap", "de"))
	require.NoError(t, err)
	assert.Contains(t, p.Refused, "Debian")
	p, err = localeChange{}.plan(context.Background(), e, localeReq("set_locale", "en_US.utf8"))
	require.NoError(t, err)
	assert.Empty(t, p.Refused)
}
