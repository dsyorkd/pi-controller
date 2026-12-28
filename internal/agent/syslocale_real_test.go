package agent

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRealLocaleWithSystemd runs against the real localectl on a machine with systemd. Gated: PI_LOCALE_REAL=1.
func TestRealLocaleWithSystemd(t *testing.T) {
	if os.Getenv("PI_LOCALE_REAL") != "1" {
		t.Skip("set PI_LOCALE_REAL=1 on a machine with systemd, localectl and at least two locales")
	}
	ctx := context.Background()
	e := realSysEnv()
	r := collectLocale(ctx, e)
	require.True(t, r.Known, "%v", r.Warnings)
	t.Logf("lang=%q keymap=%q locales=%v keymaps=%d", r.Lang, r.Keymap, r.Locales, len(r.Keymaps))
	require.NotEmpty(t, r.Locales)
	c := newChanges(t)

	want := ""
	for _, l := range r.Locales {
		if localeKey(l) != localeKey(r.Lang) && l != "C" && l != "POSIX" {
			want = l
			break
		}
	}
	require.NotEmpty(t, want)
	req := localeReq("set_locale", want)
	p, err := localeChange{}.plan(ctx, e, req)
	require.NoError(t, err)
	require.Empty(t, p.Refused)
	ch, err := c.apply(ctx, e, req, 1)
	require.NoError(t, err)
	require.NoError(t, localeChange{}.verify(ctx, e, req))
	assert.Equal(t, localeKey(want), localeKey(readLocale(ctx, e).lang))
	_, err = c.confirm(e, ch.ChangeId)
	require.NoError(t, err)

	if len(r.Keymaps) > 1 && r.CanChangeKeymap {
		km := r.Keymaps[0]
		if km == r.Keymap {
			km = r.Keymaps[1]
		}
		kreq := localeReq("set_keymap", km)
		kch, err := c.apply(ctx, e, kreq, 1)
		require.NoError(t, err)
		require.NoError(t, localeChange{}.verify(ctx, e, kreq))
		_, err = c.confirm(e, kch.ChangeId)
		require.NoError(t, err)
		assert.Equal(t, km, readLocale(ctx, e).keymap)
	}
}
