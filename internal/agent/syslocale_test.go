package agent

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// localeNode fakes localectl with a little state, so a change shows up when the node is read again.
func localeNode(t *testing.T, lang, keymap string) (sysEnv, *struct{ lang, keymap string }) {
	t.Helper()
	e := fakeEnv(t, []string{"localectl", "locale"}, nil)
	writeFile(t, e.fs.root, "run/systemd/system/.keep", "")
	st := &struct{ lang, keymap string }{lang, keymap}
	e.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		switch strings.Join(append([]string{name}, args...), " ") {
		case "localectl status":
			l := "System Locale: LANG=" + st.lang + "\n"
			if st.lang == "" {
				l = "System Locale: n/a\n"
			}
			k := "VC Keymap: " + st.keymap + "\n"
			if st.keymap == "" {
				k = "VC Keymap: (unset)\n"
			}
			return []byte("   " + l + "    " + k + "   X11 Layout: n/a\n"), nil
		case "locale -a":
			return []byte("C\nC.utf8\nen_GB.utf8\nen_US.utf8\nPOSIX\n"), nil
		case "localectl list-keymaps":
			return []byte("de\nus\nuk\n"), nil
		}
		if len(args) == 2 && name == "localectl" && args[0] == "set-locale" {
			st.lang = strings.TrimPrefix(args[1], "LANG=")
			return nil, nil
		}
		if len(args) == 2 && name == "localectl" && args[0] == "set-keymap" {
			st.keymap = args[1]
			return nil, nil
		}
		return nil, errors.New("not faked: " + name + " " + strings.Join(args, " "))
	}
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
	e, st := localeNode(t, "en_GB.UTF-8", "uk")
	req := localeReq("set_locale", "en_US.UTF-8")
	p, err := localeChange{}.plan(context.Background(), e, req)
	require.NoError(t, err)
	require.Empty(t, p.Refused)
	assert.Equal(t, "en_US.utf8", p.After)
	c := newChanges(t)
	ch, err := c.apply(context.Background(), e, req, 1)
	require.NoError(t, err)
	assert.Equal(t, "en_US.utf8", st.lang)
	require.NoError(t, localeChange{}.verify(context.Background(), e, req))
	require.Eventually(t, func() bool { g, _ := c.get(e, ch.ChangeId); return g != nil && g.State == changeReverted }, 10*time.Second, 20*time.Millisecond)
	assert.Equal(t, "en_GB.UTF-8", st.lang, "put back unless confirmed")
}

func TestAKeyboardLayoutIsSetAndPutBackUnlessConfirmed(t *testing.T) {
	e, st := localeNode(t, "en_GB.UTF-8", "uk")
	req := localeReq("set_keymap", "de")
	c := newChanges(t)
	ch, err := c.apply(context.Background(), e, req, 1)
	require.NoError(t, err)
	assert.Equal(t, "de", st.keymap)
	require.NoError(t, localeChange{}.verify(context.Background(), e, req))
	require.Eventually(t, func() bool { g, _ := c.get(e, ch.ChangeId); return g != nil && g.State == changeReverted }, 10*time.Second, 20*time.Millisecond)
	assert.Equal(t, "uk", st.keymap)
}

func TestAnUnsetLanguageIsPutBackAsUnset(t *testing.T) {
	e, st := localeNode(t, "", "")
	req := localeReq("set_locale", "C.utf8")
	c := newChanges(t)
	ch, err := c.apply(context.Background(), e, req, 1)
	require.NoError(t, err)
	assert.Equal(t, "C.utf8", st.lang)
	require.Eventually(t, func() bool { g, _ := c.get(e, ch.ChangeId); return g != nil && g.State == changeReverted }, 10*time.Second, 20*time.Millisecond)
	assert.Equal(t, "", st.lang)
}
