package agent

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestWifiKeyfilesForReal checks that a real NetworkManager reads back what the agent writes: the network name
// (written as its bytes), the key type, the hidden flag and a passphrase with characters that need escaping.
// It needs root and a running NetworkManager; no Wi-Fi hardware is needed because the profile is only loaded, never
// brought up. It is off unless PI_WIFI_REAL=1.
func TestWifiKeyfilesForReal(t *testing.T) {
	if os.Getenv("PI_WIFI_REAL") != "1" {
		t.Skip("set PI_WIFI_REAL=1 in a privileged container that runs NetworkManager")
	}
	sh := func(args ...string) string {
		out, err := exec.Command(args[0], args[1:]...).CombinedOutput()
		require.NoError(t, err, "%s: %s", strings.Join(args, " "), out)
		return string(out)
	}
	e := realSysEnv()
	cases := []wifiWanted{
		{dev: "wlan0", ssid: "Cafe", security: "wpa-psk", pass: "correct-horse-battery"},
		{dev: "wlan0", ssid: `semi;colon \ back "quote" é`, security: "wpa-psk", pass: ` lead\and;trail `, hidden: true},
		{dev: "wlan0", ssid: "Open Net", security: "open"},
		{dev: "wlan0", ssid: "Three", security: "sae", pass: "pw-pw-pw-pw"},
		{dev: "wlan0", ssid: "Raw", security: "wpa-psk", pass: strings.Repeat("ab", 32)},
	}
	for i, w := range cases {
		uuid := newWifiUUID()
		path := wifiKeyfilePath(uuid)
		require.NoError(t, atomicWrite(path, wifiKeyfile(w, uuid), 0o600))
		sh("nmcli", "connection", "load", path)
		t.Cleanup(func() { _ = exec.Command("nmcli", "connection", "delete", "uuid", uuid).Run() })

		profs, err := wifiProfiles(context.Background(), e)
		require.NoError(t, err)
		var got *wifiProf
		for i := range profs {
			if profs[i].uuid == uuid {
				got = &profs[i]
			}
		}
		require.NotNil(t, got, "case %d: NetworkManager did not load the profile", i)
		assert.True(t, sameSSID(got.ssid, w.ssid), "case %d: %q is not %q", i, got.ssid, w.ssid)
		assert.True(t, got.ours)
		want := w.security
		assert.Equal(t, want, got.security, "case %d", i)
		// The secret is read here only to prove it round-trips; the agent never asks for it.
		if w.pass != "" {
			psk := terseUnescape(strings.TrimSuffix(sh("nmcli", "-s", "-g", "802-11-wireless-security.psk", "connection", "show", uuid), "\n"))
			assert.Equal(t, w.pass, psk, "case %d", i)
		}
		hidden := strings.TrimSpace(sh("nmcli", "-g", "802-11-wireless.hidden", "connection", "show", uuid))
		assert.Equal(t, map[bool]string{true: "yes", false: "no"}[w.hidden], hidden, "case %d", i)
		sh("nmcli", "connection", "delete", "uuid", uuid)
		_, statErr := os.Stat(path)
		assert.True(t, os.IsNotExist(statErr), "case %d: deleting the profile removes its file", i)
	}
}
