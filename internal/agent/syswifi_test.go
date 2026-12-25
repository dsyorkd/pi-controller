package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pb "github.com/dsyorkd/pi-controller/proto"
)

const wifiSecret = "correct-horse-battery"

type wifiProfileFake struct{ name, uuid, ssid, keymgmt, device string }

// wifiFake stands in for NetworkManager's Wi-Fi: it loads keyfiles the way `nmcli connection load` does, and
// prints what nmcli prints.
type wifiFake struct {
	mu       sync.Mutex
	root     string
	cmds     []string
	profiles []*wifiProfileFake
	active   map[string]string // device -> profile uuid
	radio    bool
	failUp   bool // a wrong passphrase: the connection never comes up
	scan     string
}

func (f *wifiFake) profile(uuid string) *wifiProfileFake {
	for _, p := range f.profiles {
		if p.uuid == uuid {
			return p
		}
	}
	return nil
}

var reSSIDBytes = regexp.MustCompile(`(?m)^ssid=([0-9;]+)$`)

func (f *wifiFake) commandsText() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.cmds, "\n")
}

func (f *wifiFake) run(_ context.Context, name string, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := strings.Join(append([]string{name}, args...), " ")
	f.cmds = append(f.cmds, key)
	switch {
	case name == "ip":
		if len(args) >= 4 && args[1] == "-o" && args[2] == "route" {
			dev := "eth0"
			if strings.HasPrefix(args[len(args)-1], "192.168.9.") {
				dev = "wlan0"
			}
			return []byte(args[len(args)-1] + " dev " + dev + " src 1.2.3.4 uid 0\n"), nil
		}
		return nil, errors.New("not faked: " + key)
	case key == "nmcli -t -f RUNNING general":
		return []byte("running\n"), nil
	case key == "nmcli radio wifi":
		if f.radio {
			return []byte("enabled\n"), nil
		}
		return []byte("disabled\n"), nil
	case key == "nmcli -t -f DEVICE,TYPE,STATE,CONNECTION device status":
		conn := ""
		state := "disconnected"
		if u := f.active["wlan0"]; u != "" {
			conn, state = f.profile(u).name, "connected"
		}
		return []byte("eth0:ethernet:connected:Wired\nwlan0:wifi:" + state + ":" + conn + "\nlo:loopback:unmanaged:\n"), nil
	case key == "nmcli -t -f NAME,UUID,TYPE,DEVICE connection show":
		var b strings.Builder
		b.WriteString("Wired:11111111-1111-4111-8111-111111111111:802-3-ethernet:eth0\n")
		for _, p := range f.profiles {
			dev := ""
			for d, u := range f.active {
				if u == p.uuid {
					dev = d
				}
			}
			fmt.Fprintf(&b, "%s:%s:802-11-wireless:%s\n", strings.ReplaceAll(p.name, ":", `\:`), p.uuid, dev)
		}
		return []byte(b.String()), nil
	case strings.HasPrefix(key, "nmcli -g 802-11-wireless.ssid,"):
		p := f.profile(args[len(args)-1])
		if p == nil {
			return nil, errors.New("Error: unknown connection")
		}
		return []byte(strings.ReplaceAll(p.ssid, `\`, `\\`) + "\nyes\n" + p.device + "\n"), nil
	case strings.HasPrefix(key, "nmcli -g 802-11-wireless-security.key-mgmt "):
		p := f.profile(args[len(args)-1])
		if p == nil {
			return nil, errors.New("Error: unknown connection")
		}
		if p.keymgmt == "" { // what nmcli 1.46 says for a profile with no security setting
			return []byte("Error: invalid field '802-11-wireless-security.key-mgmt'; allowed fields: ..."), errors.New("exit 2")
		}
		return []byte(p.keymgmt + "\n"), nil
	case strings.HasPrefix(key, "nmcli -t -f IN-USE,SSID,SIGNAL,SECURITY,CHAN device wifi list ifname "):
		return []byte(f.scan), nil
	case strings.HasPrefix(key, "nmcli connection load "):
		b, err := os.ReadFile(args[2])
		if err != nil {
			return []byte("Error: " + err.Error()), err
		}
		p := &wifiProfileFake{device: "wlan0"}
		for _, l := range strings.Split(string(b), "\n") {
			switch {
			case strings.HasPrefix(l, "id="):
				p.name = l[3:]
			case strings.HasPrefix(l, "uuid="):
				p.uuid = l[5:]
			case strings.HasPrefix(l, "key-mgmt="):
				p.keymgmt = l[9:]
			}
		}
		if m := reSSIDBytes.FindStringSubmatch(string(b)); m != nil {
			for _, n := range strings.Split(strings.TrimSuffix(m[1], ";"), ";") {
				v, _ := strconv.Atoi(n)
				p.ssid += string(rune(v))
			}
		}
		f.profiles = append(f.profiles, p)
		return nil, nil
	case strings.HasPrefix(key, "nmcli -w 45 connection up uuid "):
		u, dev := args[5], args[7]
		if f.profile(u) == nil {
			return []byte("Error: unknown connection"), errors.New("exit 10")
		}
		if f.failUp && strings.HasPrefix(f.profile(u).name, wifiProfilePre) {
			return []byte("Error: Connection activation failed: Secrets were required, but not provided"), errors.New("exit 4")
		}
		f.active[dev] = u
		return []byte("Connection successfully activated\n"), nil
	case strings.HasPrefix(key, "nmcli connection delete uuid "):
		u := args[3]
		for i, p := range f.profiles {
			if p.uuid == u {
				f.profiles = append(f.profiles[:i], f.profiles[i+1:]...)
				for d, a := range f.active {
					if a == u {
						delete(f.active, d)
					}
				}
				_ = os.Remove(filepath.Join(f.root, wifiKeyfilePath(u)))
				return []byte("Connection deleted\n"), nil
			}
		}
		return []byte("Error: unknown connection"), errors.New("exit 10")
	case strings.HasPrefix(key, "nmcli device disconnect "):
		if f.active[args[2]] == "" {
			return []byte("Error: Device is not active"), errors.New("exit 1")
		}
		delete(f.active, args[2])
		return nil, nil
	case strings.HasPrefix(key, "nmcli -g IP4.ADDRESS device show "):
		if f.active[args[len(args)-1]] != "" {
			return []byte("192.168.4.30/24\n"), nil
		}
		return []byte("\n"), nil
	case name == "rm":
		_ = os.Remove(args[len(args)-1])
		return nil, nil
	}
	return nil, errors.New("not faked: " + key)
}

const homeUUID = "22222222-2222-4222-8222-222222222222"

func wifiNode(t *testing.T) (sysEnv, *wifiFake) {
	ce := newChangeEnv(t, nmcli, "ip", "rm")
	f := &wifiFake{root: ce.fs.root, active: map[string]string{"wlan0": homeUUID}, radio: true,
		profiles: []*wifiProfileFake{{name: "Home", uuid: homeUUID, ssid: "Home", keymgmt: "wpa-psk", device: ""}},
		scan:     "*:Home:78:WPA2:36\n :Cafe:60:WPA2:6\n :Cafe:40:WPA2:11\n :OpenNet:30::1\n::22:WPA2:1\n"}
	writeFile(t, ce.fs.root, "proc/net/route", "Iface\tDestination\tGateway\tFlags\tRefCnt\tUse\tMetric\tMask\n"+
		"eth0\t00000000\t0104A8C0\t0003\t0\t0\t100\t00000000\n")
	e := ce.sysEnv
	e.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "rm" && len(args) == 2 {
			args = []string{"-f", args[1]}
		}
		return f.run(ctx, name, args...)
	}
	oldW, oldE := verifyWait, verifyEvery
	verifyWait, verifyEvery = 50*time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() { verifyWait, verifyEvery = oldW, oldE })
	n := 0
	newWifiUUID = func() string { n++; return fmt.Sprintf("aaaaaaa%d-0000-4000-8000-000000000000", n) }
	t.Cleanup(func() { newWifiUUID = randomUUID })
	return e, f
}

func joinReq(ssid, pass string) *pb.SystemChange {
	return &pb.SystemChange{Kind: "wifi", Interface: "wlan0", WifiAction: "connect", WifiSsid: ssid, WifiPassphrase: pass}
}

// noSecretAnywhere checks that the passphrase is in no command, no journal, no plan and no error.
func noSecretAnywhere(t *testing.T, f *wifiFake, c *changes, extra ...string) {
	t.Helper()
	assert.NotContains(t, f.commandsText(), wifiSecret, "no command line carries the passphrase")
	assert.NotContains(t, f.commandsText(), "--show-secrets")
	assert.NotContains(t, f.commandsText(), " -s ")
	require.NoError(t, filepath.Walk(c.dir, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			b, _ := os.ReadFile(p)
			assert.NotContains(t, string(b), wifiSecret, "the journal %s does not keep the passphrase", p)
		}
		return nil
	}))
	for _, s := range extra {
		assert.NotContains(t, s, wifiSecret)
	}
}

func TestTheWifiViewListsDevicesSavedNetworksAndWhatIsInRangeWithoutSecrets(t *testing.T) {
	e, f := wifiNode(t)
	v := wifiView(context.Background(), e)
	require.True(t, v.Supported, v.Unsupported)
	assert.True(t, v.RadioEnabled)
	require.Len(t, v.Devices, 1)
	assert.Equal(t, "wlan0", v.Devices[0].Name)
	assert.Equal(t, "Home", v.Devices[0].Ssid)
	require.Len(t, v.Profiles, 1)
	assert.Equal(t, "wpa-psk", v.Profiles[0].Security)
	assert.True(t, v.Profiles[0].Active)
	assert.False(t, v.Profiles[0].Ours)
	require.Len(t, v.Networks, 3, "a hidden network has no name to show and a name seen twice is shown once")
	assert.Equal(t, "Home", v.Networks[0].Ssid)
	assert.True(t, v.Networks[0].InUse)
	assert.True(t, v.Networks[0].Saved)
	assert.Equal(t, "Cafe", v.Networks[1].Ssid)
	assert.EqualValues(t, 60, v.Networks[1].Signal, "the strongest sighting")
	assert.NotContains(t, f.commandsText(), "--show-secrets")
	assert.NotContains(t, f.commandsText(), "psk")
}

func TestTheWifiViewSaysWhyNothingIsOfferedWithoutNetworkManagerOrADevice(t *testing.T) {
	e, _ := wifiNode(t)
	e.has = func(string) bool { return false }
	assert.Contains(t, wifiView(context.Background(), e).Unsupported, "not installed")

	e, f := wifiNode(t)
	f.active = map[string]string{}
	e.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if strings.Join(args, " ") == "-t -f DEVICE,TYPE,STATE,CONNECTION device status" {
			return []byte("eth0:ethernet:connected:Wired\n"), nil
		}
		return f.run(ctx, name, args...)
	}
	assert.Contains(t, wifiView(context.Background(), e).Unsupported, "no Wi-Fi device")
}

func TestJoiningANetworkWritesOneRootOnlyFileAndKeepsThePassphraseOutOfEverythingElse(t *testing.T) {
	e, f := wifiNode(t)
	c := newChanges(t)
	req := joinReq("Cafe", wifiSecret)
	p, err := c.plan(context.Background(), e, req)
	require.NoError(t, err)
	assert.Empty(t, p.Refused)
	assert.Equal(t, "connected to Home", p.Before)
	assert.Equal(t, "connected to Cafe", p.After)
	noSecretAnywhere(t, f, c, p.Summary, p.Before, p.After, strings.Join(p.Steps, "\n"), strings.Join(p.Warnings, "\n"))

	st, err := c.apply(context.Background(), e, req, 60)
	require.NoError(t, err)
	assert.Equal(t, changePending, st.State)
	noSecretAnywhere(t, f, c, st.Summary, st.Detail)

	file := filepath.Join(e.fs.root, wifiKeyfilePath("aaaaaaa1-0000-4000-8000-000000000000"))
	fi, err := os.Stat(file)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), fi.Mode().Perm())
	b, _ := os.ReadFile(file)
	assert.Contains(t, string(b), "psk="+wifiSecret)
	assert.Contains(t, string(b), "ssid=67;97;102;101;", "the name is written as its bytes")
	assert.Contains(t, string(b), "key-mgmt=wpa-psk")
	assert.Contains(t, string(b), "interface-name=wlan0")
	assert.Equal(t, "aaaaaaa1-0000-4000-8000-000000000000", f.active["wlan0"])
	var rmStep []string
	for _, r := range c.load() {
		for _, u := range r.Undo {
			if u.Op == "cmd" && len(u.Argv) > 0 && u.Argv[0] == "rm" {
				rmStep = u.Argv
			}
		}
	}
	assert.Contains(t, rmStep, wifiKeyfilePath("aaaaaaa1-0000-4000-8000-000000000000")+".pi-new", "the undo also removes a half-written copy, which would hold the passphrase")

	_, err = c.confirm(e, st.ChangeId)
	require.NoError(t, err)
	_, still := os.Stat(file)
	assert.NoError(t, still, "a confirmed change keeps the profile")
	noSecretAnywhere(t, f, c)
}

func TestAJoinThatIsNotConfirmedGoesBackToTheOldNetworkAndLeavesNoFile(t *testing.T) {
	e, f := wifiNode(t)
	c := newChanges(t)
	st, err := c.apply(context.Background(), e, joinReq("Cafe", wifiSecret), 60)
	require.NoError(t, err)
	c.mu.Lock()
	if tm := c.timers[st.ChangeId]; tm != nil {
		tm.Stop()
	}
	c.mu.Unlock()
	c.settleRevert(e, c.find(st.ChangeId), "test", changeReverted)
	assert.Equal(t, homeUUID, f.active["wlan0"], "back on the old network")
	require.Len(t, f.profiles, 1)
	assert.Equal(t, "Home", f.profiles[0].ssid)
	files, _ := filepath.Glob(filepath.Join(e.fs.root, wifiKeyfileDir, "*"))
	assert.Empty(t, files, "the passphrase file is gone")
	noSecretAnywhere(t, f, c)
}

func TestAWrongPassphraseIsRolledBackAtOnceAndTheErrorDoesNotRepeatIt(t *testing.T) {
	e, f := wifiNode(t)
	f.failUp = true
	c := newChanges(t)
	_, err := c.apply(context.Background(), e, joinReq("Cafe", wifiSecret), 60)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), wifiSecret)
	assert.Equal(t, homeUUID, f.active["wlan0"])
	require.Len(t, f.profiles, 1)
	files, _ := filepath.Glob(filepath.Join(e.fs.root, wifiKeyfileDir, "*"))
	assert.Empty(t, files)
	noSecretAnywhere(t, f, c)
}

func TestARollBackThatRunsTwiceIsSafe(t *testing.T) {
	e, f := wifiNode(t)
	c := newChanges(t)
	st, err := c.apply(context.Background(), e, joinReq("Cafe", wifiSecret), 60)
	require.NoError(t, err)
	c.mu.Lock()
	if tm := c.timers[st.ChangeId]; tm != nil {
		tm.Stop()
	}
	c.mu.Unlock()
	rec := c.find(st.ChangeId)
	_, err = revert(context.Background(), e, rec)
	require.NoError(t, err)
	_, err = revert(context.Background(), e, rec)
	assert.NoError(t, err, "the second pass finds everything already put back")
	assert.Equal(t, homeUUID, f.active["wlan0"])
}

func TestJoinsThatAreRefused(t *testing.T) {
	ctx := context.Background()
	e, f := wifiNode(t)
	plan := func(r *pb.SystemChange) *pb.SystemChangePlan {
		p, err := newChanges(t).plan(ctx, e, r)
		require.NoError(t, err)
		return p
	}
	assert.Contains(t, plan(joinReq("Home", wifiSecret)).Refused, "already has a saved network", "an SSID that is saved is used from the list")

	f.radio = false
	assert.Contains(t, plan(joinReq("Cafe", wifiSecret)).Refused, "radio is off")
	f.radio = true

	r := joinReq("Cafe", wifiSecret)
	r.Interface = "eth0"
	assert.Contains(t, plan(r).Refused, "not a Wi-Fi device")

	r = joinReq("Cafe", wifiSecret)
	assert.Empty(t, plan(r).Refused)

	// The controller reaches the node over this Wi-Fi: it needs the person's yes.
	cctx := fromController(ctx, "192.168.9.5")
	p, err := newChanges(t).plan(cctx, e, joinReq("Cafe", wifiSecret))
	require.NoError(t, err)
	assert.Contains(t, p.Refused, "controller reaches this node through it")
	assert.NotContains(t, p.Refused, wifiSecret)
	r = joinReq("Cafe", wifiSecret)
	r.AllowPath = true
	p, err = newChanges(t).plan(cctx, e, r)
	require.NoError(t, err)
	assert.Empty(t, p.Refused)
	assert.Contains(t, strings.Join(p.Warnings, " "), "rolled back by itself")

	// A node that boots from the network is refused unless allowed.
	writeFile(t, e.fs.root, "proc/self/mounts", "10.0.0.2:/export / nfs rw 0 0\n")
	assert.Contains(t, plan(joinReq("Cafe", wifiSecret)).Refused, "boots from the network")
}

func TestWhatIsNotAcceptedAsANetworkOrAPassphrase(t *testing.T) {
	e, _ := wifiNode(t)
	c := newChanges(t)
	bad := map[string]*pb.SystemChange{
		"empty name":     joinReq("", wifiSecret),
		"long name":      joinReq(strings.Repeat("a", 33), wifiSecret),
		"control char":   joinReq("a\x01b", wifiSecret),
		"short phrase":   joinReq("Cafe", "short"),
		"long phrase":    joinReq("Cafe", strings.Repeat("p", 64)),
		"non ASCII":      joinReq("Cafe", "pässwörd-long"),
		"open with pass": {Kind: "wifi", Interface: "wlan0", WifiAction: "connect", WifiSsid: "Cafe", WifiSecurity: "open", WifiPassphrase: wifiSecret},
		"bad security":   {Kind: "wifi", Interface: "wlan0", WifiAction: "connect", WifiSsid: "Cafe", WifiSecurity: "wep", WifiPassphrase: wifiSecret},
		"bad device":     {Kind: "wifi", Interface: "wlan 0", WifiAction: "connect", WifiSsid: "Cafe", WifiPassphrase: wifiSecret},
		"bad action":     {Kind: "wifi", Interface: "wlan0", WifiAction: "forget", WifiSsid: "Cafe"},
	}
	for name, r := range bad {
		_, err := c.plan(context.Background(), e, r)
		require.Error(t, err, name)
		assert.NotContains(t, err.Error(), wifiSecret, name)
		if r.WifiPassphrase != "" {
			assert.NotContains(t, err.Error(), r.WifiPassphrase, name)
		}
	}
	// 64 hex digits is a raw key, and an open network needs none.
	_, err := c.plan(context.Background(), e, joinReq("Cafe", strings.Repeat("ab", 32)))
	assert.NoError(t, err)
	p, err := c.plan(context.Background(), e, &pb.SystemChange{Kind: "wifi", Interface: "wlan0", WifiAction: "connect", WifiSsid: "OpenNet"})
	require.NoError(t, err)
	assert.Contains(t, strings.Join(p.Warnings, " "), "no passphrase")
}

func TestTheKeyfileWritesNamesAndPassphrasesSoNetworkManagerReadsThemBack(t *testing.T) {
	assert.Equal(t, "97;59;92;98;", keyfileSSID(`a;\b`))
	assert.Equal(t, `\sab\\c\s`, keyfileValue(` ab\c `))
	w := wifiWanted{dev: "wlan0", ssid: "Cafe", security: "open"}
	kf := string(wifiKeyfile(w, "aaaaaaaa-0000-4000-8000-000000000000"))
	assert.NotContains(t, kf, "[wifi-security]")
	w.security, w.pass, w.hidden = "sae", "pw-pw-pw-pw", true
	kf = string(wifiKeyfile(w, "aaaaaaaa-0000-4000-8000-000000000000"))
	assert.Contains(t, kf, "key-mgmt=sae")
	assert.Contains(t, kf, "hidden=true")
	assert.True(t, strings.HasPrefix(kf, "[connection]\nid=pictl-wifi-aaaaaaaa"))
}

func TestSwitchingToASavedNetworkNeedsNoPassphraseAndGoesBackIfNotConfirmed(t *testing.T) {
	e, f := wifiNode(t)
	other := "33333333-3333-4333-8333-333333333333"
	f.profiles = append(f.profiles, &wifiProfileFake{name: "Work", uuid: other, ssid: "Work", keymgmt: "sae"}, &wifiProfileFake{name: "Corp", uuid: "44444444-4444-4444-8444-444444444444", ssid: "Corp", keymgmt: "wpa-eap"})
	c := newChanges(t)
	req := &pb.SystemChange{Kind: "wifi", Interface: "wlan0", WifiAction: "use_saved", WifiProfile: other}
	p, err := c.plan(context.Background(), e, req)
	require.NoError(t, err)
	assert.Empty(t, p.Refused)
	assert.Equal(t, "connected to Work", p.After)

	st, err := c.apply(context.Background(), e, req, 60)
	require.NoError(t, err)
	assert.Equal(t, other, f.active["wlan0"])
	c.mu.Lock()
	if tm := c.timers[st.ChangeId]; tm != nil {
		tm.Stop()
	}
	c.mu.Unlock()
	c.settleRevert(e, c.find(st.ChangeId), "test", changeReverted)
	assert.Equal(t, homeUUID, f.active["wlan0"])

	same := &pb.SystemChange{Kind: "wifi", Interface: "wlan0", WifiAction: "use_saved", WifiProfile: homeUUID}
	p, _ = c.plan(context.Background(), e, same)
	assert.Contains(t, p.Refused, "already connected")
	eap := &pb.SystemChange{Kind: "wifi", Interface: "wlan0", WifiAction: "use_saved", WifiProfile: "44444444-4444-4444-8444-444444444444"}
	p, _ = c.plan(context.Background(), e, eap)
	assert.Contains(t, p.Refused, "wpa-eap")
	gone := &pb.SystemChange{Kind: "wifi", Interface: "wlan0", WifiAction: "use_saved", WifiProfile: "55555555-5555-4555-8555-555555555555"}
	p, _ = c.plan(context.Background(), e, gone)
	assert.Contains(t, p.Refused, "not on this node")
	_, err = c.plan(context.Background(), e, &pb.SystemChange{Kind: "wifi", Interface: "wlan0", WifiAction: "use_saved", WifiProfile: other, WifiPassphrase: wifiSecret})
	require.Error(t, err)
}

func TestAJoinFromANodeWithNoCurrentNetworkGoesBackToDisconnected(t *testing.T) {
	e, f := wifiNode(t)
	f.active = map[string]string{}
	c := newChanges(t)
	st, err := c.apply(context.Background(), e, joinReq("Cafe", wifiSecret), 60)
	require.NoError(t, err)
	c.mu.Lock()
	if tm := c.timers[st.ChangeId]; tm != nil {
		tm.Stop()
	}
	c.mu.Unlock()
	c.settleRevert(e, c.find(st.ChangeId), "test", changeReverted)
	assert.Empty(t, f.active)
	assert.Len(t, f.profiles, 1)
	noSecretAnywhere(t, f, c)
}

func TestNamesPrintedInTheCLocaleStillMatchAndNmcliEscapesAreUndone(t *testing.T) {
	assert.True(t, sameSSID("Cafe", "Cafe"))
	assert.True(t, sameSSID("Caf?", "Café"), "one question mark for a character")
	assert.True(t, sameSSID("Caf??", "Café"), "or one for a byte")
	assert.False(t, sameSSID("Caf?", "Cafe"), "a question mark in the profile is not a wildcard against plain text")
	assert.False(t, sameSSID("Home", "Cafe"))
	assert.Equal(t, `a\b:c`, terseUnescape(`a\\b\:c`))
}

func TestAnOpenNetworkWithNoSecuritySettingIsListedAsOpen(t *testing.T) {
	e, f := wifiNode(t)
	f.profiles = append(f.profiles, &wifiProfileFake{name: "Guest", uuid: "66666666-6666-4666-8666-666666666666", ssid: "Guest"})
	v := wifiView(context.Background(), e)
	var got *pb.WifiProfile
	for _, p := range v.Profiles {
		if p.Name == "Guest" {
			got = p
		}
	}
	require.NotNil(t, got)
	assert.Equal(t, "open", got.Security)
}
