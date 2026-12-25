package agent

import (
	"context"
	"crypto/rand"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// Wi-Fi through NetworkManager. The view shows the radios, the networks the node has saved and the networks in
// range; it never asks for a secret. A change joins a network (a new profile written as a NetworkManager keyfile,
// the passphrase only in that one root-only file, never on a command line, in the journal, the audit trail or a
// plan) or switches to a profile the node already has. Both go through the same trial: the old connection comes back
// by itself unless the change is confirmed from the controller.

const (
	changeKindWifi   = "wifi"
	wifiConnect      = "connect"
	wifiUseSaved     = "use_saved"
	wifiProfilePre   = "pictl-wifi-"
	wifiKeyfileDir   = "/etc/NetworkManager/system-connections"
	maxWifiNetworks  = 100
	wifiUpWaitSecond = 45
)

var (
	reDevName = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,15}$`)
	reUUID    = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	reHex64   = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)

	// newWifiUUID makes a profile's id; tests replace it.
	newWifiUUID = randomUUID
)

func randomUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// ---------------------------------------------------------------- reading

type wifiDev struct{ name, state, conn string }

func wifiDevices(ctx context.Context, e sysEnv) ([]wifiDev, error) {
	out, err := e.run(ctx, nmcli, "-t", "-f", "DEVICE,TYPE,STATE,CONNECTION", "device", "status")
	if err != nil {
		return nil, fmt.Errorf("nmcli device status: %w", err)
	}
	var devs []wifiDev
	for _, l := range strings.Split(string(out), "\n") {
		f := splitTerse(l)
		if len(f) >= 4 && f[1] == "wifi" && f[0] != "" {
			devs = append(devs, wifiDev{name: f[0], state: f[2], conn: f[3]})
		}
	}
	return devs, nil
}

type wifiProf struct {
	name, uuid, ssid, security, device string
	autoconnect, active, ours          bool
}

func wifiProfiles(ctx context.Context, e sysEnv) ([]wifiProf, error) {
	out, err := e.run(ctx, nmcli, "-t", "-f", "NAME,UUID,TYPE,DEVICE", "connection", "show")
	if err != nil {
		return nil, fmt.Errorf("nmcli connection show: %w", err)
	}
	var ps []wifiProf
	for _, l := range strings.Split(string(out), "\n") {
		f := splitTerse(l)
		if len(f) < 4 || f[2] != "802-11-wireless" || !reUUID.MatchString(f[1]) {
			continue
		}
		p := wifiProf{name: f[0], uuid: f[1], active: f[3] != "", ours: strings.HasPrefix(f[0], wifiProfilePre)}
		// Only the name, the switches and the key type are asked for: never the secret. A network with no
		// passphrase has no security setting at all, which nmcli answers with an error, so that is asked apart.
		det, err := e.run(ctx, nmcli, "-g", "802-11-wireless.ssid,connection.autoconnect,connection.interface-name", "connection", "show", p.uuid)
		if err == nil {
			lines := strings.Split(strings.TrimSuffix(string(det), "\n"), "\n")
			if len(lines) >= 3 {
				p.ssid, p.autoconnect, p.device = terseUnescape(lines[0]), strings.TrimSpace(lines[1]) != "no", terseUnescape(lines[2])
			}
		}
		sec, serr := e.run(ctx, nmcli, "-g", "802-11-wireless-security.key-mgmt", "connection", "show", p.uuid)
		switch {
		case serr == nil:
			p.security = strings.TrimSpace(string(sec))
		case strings.Contains(strings.ToLower(string(sec)), "invalid field"), strings.Contains(strings.ToLower(string(sec)), "not present"):
			p.security = "" // no security setting: an open network
		default:
			p.security = "unknown"
		}
		if p.security == "" {
			p.security = "open"
		}
		ps = append(ps, p)
	}
	return ps, nil
}

// terseUnescape undoes the backslashes nmcli puts before a colon or a backslash in terse output.
func terseUnescape(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// sameSSID says whether a profile's network name is the wanted one. NetworkManager prints a name in the node's
// locale, and agent commands run in the C locale, where bytes that are not ASCII come out as question marks; such
// a name matches when every other character does.
func sameSSID(profile, wanted string) bool {
	if profile == wanted {
		return true
	}
	if !strings.Contains(profile, "?") {
		return false
	}
	// nmcli puts one question mark for a character, though a byte count is accepted too.
	var perRune, perByte strings.Builder
	for _, r := range wanted {
		if r >= 0x80 {
			perRune.WriteByte('?')
			perByte.WriteString(strings.Repeat("?", utf8.RuneLen(r)))
		} else {
			perRune.WriteRune(r)
			perByte.WriteRune(r)
		}
	}
	return profile == perRune.String() || profile == perByte.String()
}

type wifiNet struct {
	ssid, security, channel string
	signal                  int32
	inUse                   bool
}

func wifiScan(ctx context.Context, e sysEnv, dev string) ([]wifiNet, error) {
	out, err := e.run(ctx, nmcli, "-t", "-f", "IN-USE,SSID,SIGNAL,SECURITY,CHAN", "device", "wifi", "list", "ifname", dev, "--rescan", "no")
	if err != nil {
		return nil, fmt.Errorf("nmcli device wifi list: %w", err)
	}
	best := map[string]*wifiNet{}
	for _, l := range strings.Split(string(out), "\n") {
		f := splitTerse(l)
		if len(f) < 5 || f[1] == "" { // a hidden network has no name to show
			continue
		}
		sg, _ := strconv.ParseInt(f[2], 10, 32)
		if sg < 0 || sg > 100 {
			sg = 0 // a strength is a percentage; anything else is not one
		}
		sig := int32(sg)
		n := &wifiNet{ssid: f[1], signal: sig, security: strings.TrimSpace(f[3]), channel: f[4], inUse: f[0] == "*"}
		if old, ok := best[n.ssid]; !ok || n.inUse || (!old.inUse && n.signal > old.signal) {
			best[n.ssid] = n
		}
	}
	var nets []wifiNet
	for _, n := range best {
		nets = append(nets, *n)
	}
	sort.Slice(nets, func(i, j int) bool {
		if nets[i].inUse != nets[j].inUse {
			return nets[i].inUse
		}
		if nets[i].signal != nets[j].signal {
			return nets[i].signal > nets[j].signal
		}
		return nets[i].ssid < nets[j].ssid
	})
	return nets, nil
}

func wifiView(ctx context.Context, e sysEnv) *pb.WifiView {
	v := &pb.WifiView{}
	if !e.has(nmcli) {
		v.Unsupported = "NetworkManager's nmcli is not installed on this node, so its Wi-Fi is not read or changed from here."
		return v
	}
	if !nmRunning(ctx, e) {
		v.Unsupported = "NetworkManager is not running on this node. Its Wi-Fi may be set up with wpa_supplicant, netplan or systemd-networkd, which are not changed from here yet."
		return v
	}
	devs, err := wifiDevices(ctx, e)
	if err != nil {
		v.Unsupported = err.Error()
		return v
	}
	if len(devs) == 0 {
		v.Unsupported = "This node has no Wi-Fi device."
		return v
	}
	v.Supported = true
	if out, err := e.run(ctx, nmcli, "radio", "wifi"); err == nil {
		v.RadioEnabled = strings.TrimSpace(string(out)) == "enabled"
	} else {
		v.Warnings = append(v.Warnings, "Whether the Wi-Fi radio is on could not be read.")
	}
	profs, perr := wifiProfiles(ctx, e)
	if perr != nil {
		v.Warnings = append(v.Warnings, "The saved networks could not be read: "+perr.Error())
	}
	saved := map[string]bool{}
	for _, p := range profs {
		saved[p.ssid] = true
		v.Profiles = append(v.Profiles, &pb.WifiProfile{Name: p.name, Uuid: p.uuid, Ssid: p.ssid, Security: p.security, Autoconnect: p.autoconnect, Device: p.device, Active: p.active, Ours: p.ours})
	}
	seen := map[string]bool{}
	for _, d := range devs {
		wd := &pb.WifiDevice{Name: d.name, State: d.state, Connection: d.conn}
		for _, p := range profs {
			if p.name == d.conn && p.active {
				wd.Ssid = p.ssid
			}
		}
		v.Devices = append(v.Devices, wd)
		if !v.RadioEnabled {
			continue
		}
		nets, err := wifiScan(ctx, e, d.name)
		if err != nil {
			v.Warnings = append(v.Warnings, "The networks in range of "+d.name+" could not be read: "+err.Error())
			continue
		}
		for _, n := range nets {
			if seen[n.ssid] {
				continue
			}
			seen[n.ssid] = true
			if len(v.Networks) >= maxWifiNetworks {
				v.NetworksTruncated = true
				break
			}
			v.Networks = append(v.Networks, &pb.WifiNetwork{Ssid: n.ssid, Signal: n.signal, Security: n.security, Channel: n.channel, InUse: n.inUse, Saved: saved[n.ssid]})
		}
	}
	if !v.RadioEnabled {
		v.Warnings = append(v.Warnings, "The Wi-Fi radio is off, so no networks are listed.")
	}
	return v
}

// ---------------------------------------------------------------- changing

type wifiWanted struct {
	action, dev, ssid, security, pass, profile string
	hidden                                     bool
}

func cleanWifi(c *pb.SystemChange) (wifiWanted, error) {
	w := wifiWanted{action: strings.TrimSpace(c.GetWifiAction()), dev: strings.TrimSpace(c.GetInterface()), hidden: c.GetWifiHidden()}
	if !reDevName.MatchString(w.dev) {
		return w, status.Error(codes.InvalidArgument, "name the Wi-Fi device")
	}
	switch w.action {
	case wifiUseSaved:
		w.profile = strings.ToLower(strings.TrimSpace(c.GetWifiProfile()))
		if !reUUID.MatchString(w.profile) {
			return w, status.Error(codes.InvalidArgument, "name the saved network")
		}
		if c.GetWifiPassphrase() != "" || c.GetWifiSsid() != "" {
			return w, status.Error(codes.InvalidArgument, "a saved network is used as it is: no name or passphrase is given")
		}
		return w, nil
	case wifiConnect:
	default:
		return w, status.Error(codes.InvalidArgument, "the action must be connect or use_saved")
	}
	w.ssid = c.GetWifiSsid()
	if n := len(w.ssid); n < 1 || n > 32 || !utf8.ValidString(w.ssid) {
		return w, status.Error(codes.InvalidArgument, "the network name must be 1 to 32 bytes of text")
	}
	for _, r := range w.ssid {
		if r < 0x20 || r == 0x7f {
			return w, status.Error(codes.InvalidArgument, "the network name has a control character")
		}
	}
	w.pass = c.GetWifiPassphrase()
	w.security = strings.TrimSpace(c.GetWifiSecurity())
	if w.security == "" {
		w.security = map[bool]string{true: "wpa-psk", false: "open"}[w.pass != ""]
	}
	switch w.security {
	case "open":
		if w.pass != "" {
			return w, status.Error(codes.InvalidArgument, "an open network has no passphrase")
		}
	case "wpa-psk":
		if !reHex64.MatchString(w.pass) && (len(w.pass) < 8 || len(w.pass) > 63) {
			return w, status.Error(codes.InvalidArgument, "a WPA passphrase is 8 to 63 characters (or 64 hex digits)")
		}
	case "sae":
		if len(w.pass) < 1 || len(w.pass) > 128 {
			return w, status.Error(codes.InvalidArgument, "a WPA3 passphrase is 1 to 128 characters")
		}
	default:
		return w, status.Error(codes.InvalidArgument, "the security must be open, wpa-psk or sae")
	}
	for _, r := range w.pass {
		if r < 0x20 || r > 0x7e {
			return w, status.Error(codes.InvalidArgument, "the passphrase may only hold printable ASCII characters")
		}
	}
	return w, nil
}

// keyfileSSID writes a network name as the list of its bytes, which NetworkManager reads whatever characters
// the name holds (a name with a semicolon or backslash would be ambiguous as text).
func keyfileSSID(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		b.WriteString(strconv.Itoa(int(s[i])))
		b.WriteByte(';')
	}
	return b.String()
}

// keyfileValue escapes a string the way NetworkManager's keyfiles read it.
func keyfileValue(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	if strings.HasPrefix(s, " ") {
		s = `\s` + s[1:]
	}
	if strings.HasSuffix(s, " ") && len(s) > 0 {
		s = s[:len(s)-1] + `\s`
	}
	return s
}

func wifiKeyfile(w wifiWanted, uuid string) []byte {
	var b strings.Builder
	fmt.Fprintf(&b, "[connection]\nid=%s%s\nuuid=%s\ntype=wifi\ninterface-name=%s\nautoconnect=true\n\n", wifiProfilePre, uuid[:8], uuid, w.dev)
	fmt.Fprintf(&b, "[wifi]\nmode=infrastructure\nssid=%s\n", keyfileSSID(w.ssid))
	if w.hidden {
		b.WriteString("hidden=true\n")
	}
	if w.security != "open" {
		fmt.Fprintf(&b, "\n[wifi-security]\nkey-mgmt=%s\npsk=%s\n", w.security, keyfileValue(w.pass))
	}
	b.WriteString("\n[ipv4]\nmethod=auto\n\n[ipv6]\naddr-gen-mode=default\nmethod=auto\n\n[proxy]\n")
	return []byte(b.String())
}

func wifiKeyfilePath(uuid string) string {
	return wifiKeyfileDir + "/" + wifiProfilePre + uuid[:8] + ".nmconnection"
}

// wifiActive says which profile a device is on now.
func wifiActive(profs []wifiProf, devs []wifiDev, dev string) (uuid, ssid string) {
	for _, d := range devs {
		if d.name != dev || d.state != "connected" {
			continue
		}
		for _, p := range profs {
			if p.name == d.conn && p.active {
				return p.uuid, p.ssid
			}
		}
	}
	return "", ""
}

type wifiChange struct{}

func (wifiChange) problem(ctx context.Context, e sysEnv, w wifiWanted, c *pb.SystemChange) (profs []wifiProf, devs []wifiDev, why string, soft []string) {
	if !nmRunning(ctx, e) {
		return nil, nil, "NetworkManager is not running on this node, so its Wi-Fi is not changed from here", nil
	}
	if netboot, _ := detectNetboot(e.fs); netboot && !c.GetAllowNetboot() {
		return nil, nil, netbootRefusedReason, nil
	}
	var err error
	if devs, err = wifiDevices(ctx, e); err != nil {
		return nil, nil, err.Error(), nil
	}
	found := false
	for _, d := range devs {
		found = found || d.name == w.dev
	}
	if !found {
		return nil, nil, w.dev + " is not a Wi-Fi device of this node", nil
	}
	if out, err := e.run(ctx, nmcli, "radio", "wifi"); err != nil || strings.TrimSpace(string(out)) != "enabled" {
		return nil, nil, "the Wi-Fi radio is off or could not be read, so nothing is joined", nil
	}
	if profs, err = wifiProfiles(ctx, e); err != nil {
		return nil, nil, err.Error(), nil
	}
	g := guardFor(ctx, e, w.dev)
	if len(g.Hard) > 0 {
		return nil, nil, w.dev + " is not changed from here: " + strings.Join(g.Hard, "; ") + ". Change it from the node's console.", nil
	}
	return profs, devs, "", g.Soft
}

func (a wifiChange) plan(ctx context.Context, e sysEnv, c *pb.SystemChange) (*pb.SystemChangePlan, error) {
	w, err := cleanWifi(c)
	if err != nil {
		return nil, err
	}
	p := &pb.SystemChangePlan{}
	profs, devs, why, soft := a.problem(ctx, e, w, c)
	if why != "" {
		p.Summary = "Change the Wi-Fi of " + w.dev
		p.Refused = why
		return p, nil
	}
	curUUID, curSSID := wifiActive(profs, devs, w.dev)
	p.Before = "not connected"
	if curSSID != "" {
		p.Before = "connected to " + curSSID
	}
	target := w.ssid
	switch w.action {
	case wifiUseSaved:
		var pr *wifiProf
		for i := range profs {
			if profs[i].uuid == w.profile {
				pr = &profs[i]
			}
		}
		if pr == nil {
			p.Summary = "Use a saved Wi-Fi network on " + w.dev
			p.Refused = "that saved network is not on this node any more"
			return p, nil
		}
		if pr.security != "open" && pr.security != "wpa-psk" && pr.security != "sae" {
			p.Summary = "Use " + pr.ssid + " on " + w.dev
			p.Refused = pr.ssid + " uses " + pr.security + ", which is switched to here only by hand"
			return p, nil
		}
		target = pr.ssid
		p.Steps = []string{"nmcli connection up uuid " + pr.uuid + " ifname " + w.dev}
		if curUUID == pr.uuid {
			p.Summary = "Use " + target + " on " + w.dev
			p.Refused = w.dev + " is already connected to " + target
			return p, nil
		}
	default:
		for _, pr := range profs {
			if sameSSID(pr.ssid, w.ssid) {
				p.Summary = "Join " + w.ssid + " on " + w.dev
				p.Refused = "this node already has a saved network called " + pr.name + " for " + w.ssid + ". Use it from the list of saved networks instead of adding another one."
				return p, nil
			}
		}
		p.Steps = []string{"write a NetworkManager profile for " + w.ssid + " (only root can read it; the passphrase is kept nowhere else)", "nmcli connection load that file", "nmcli connection up it on " + w.dev}
		if w.security == "open" {
			p.Warnings = append(p.Warnings, "This network has no passphrase, so what the node sends over it can be read by anyone in range.")
		}
	}
	p.Summary = "Join " + target + " on " + w.dev
	p.After = "connected to " + target
	if len(soft) > 0 {
		reason := "it matters to this node: " + strings.Join(soft, "; ")
		if !c.GetAllowPath() {
			p.Refused = w.dev + " " + reason + ". Say that you understand this node could lose its connection (it goes back to " + map[bool]string{true: curSSID, false: "what it had"}[curSSID != ""] + " by itself if not confirmed) to go on"
			return p, nil
		}
		p.Warnings = append(p.Warnings, w.dev+" "+reason+". If the controller cannot reach the node after this, the change is rolled back by itself.")
	}
	p.Warnings = append(p.Warnings, "The node joins the network only if it is in range and the passphrase is right; if not, the change is rolled back.")
	return p, nil
}

func (a wifiChange) apply(ctx context.Context, e sysEnv, c *pb.SystemChange, s *stepper) error {
	w, err := cleanWifi(c)
	if err != nil {
		return err
	}
	profs, devs, why, _ := a.problem(ctx, e, w, c)
	if why != "" {
		return fmt.Errorf("%s", why)
	}
	prev, _ := wifiActive(profs, devs, w.dev)
	back := []string{nmcli, "device", "disconnect", w.dev}
	if prev != "" {
		back = []string{nmcli, "-w", strconv.Itoa(wifiUpWaitSecond), "connection", "up", "uuid", prev, "ifname", w.dev}
	}
	up := func(uuid string) []string {
		return []string{nmcli, "-w", strconv.Itoa(wifiUpWaitSecond), "connection", "up", "uuid", uuid, "ifname", w.dev}
	}
	if w.action == wifiUseSaved {
		found := false
		for _, p := range profs {
			found = found || p.uuid == w.profile
		}
		if !found {
			return fmt.Errorf("that saved network is not on this node any more")
		}
		s.record(back)
		return s.run(ctx, nil, up(w.profile)...)
	}
	for _, p := range profs {
		if sameSSID(p.ssid, w.ssid) {
			return fmt.Errorf("this node already has a saved network for %s", w.ssid)
		}
	}
	uuid := newWifiUUID()
	path := wifiKeyfilePath(uuid)
	// Every undo is saved before the first step: put the old connection back, then take the new profile away
	// (and its file, in case NetworkManager never loaded it). No undo carries the passphrase.
	s.record(back)
	s.record([]string{"rm", "-f", path, path + ".pi-new"}) // the half-written copy holds the passphrase too
	s.record([]string{nmcli, "connection", "delete", "uuid", uuid})
	if err := atomicWrite(s.e.fs.path(path), wifiKeyfile(w, uuid), 0o600); err != nil {
		return fmt.Errorf("could not write the network profile: %w", err)
	}
	if err := s.run(ctx, nil, nmcli, "connection", "load", s.e.fs.path(path)); err != nil {
		return err
	}
	return s.run(ctx, nil, up(uuid)...)
}

func (wifiChange) verify(ctx context.Context, e sysEnv, c *pb.SystemChange) error {
	w, err := cleanWifi(c)
	if err != nil {
		return err
	}
	deadline := time.Now().Add(verifyWait)
	for {
		devs, derr := wifiDevices(ctx, e)
		profs, perr := wifiProfiles(ctx, e)
		if derr == nil && perr == nil {
			uuid, ssid := wifiActive(profs, devs, w.dev)
			okNet := (w.action == wifiUseSaved && uuid == w.profile) || (w.action == wifiConnect && sameSSID(ssid, w.ssid))
			if okNet {
				if out, err := e.run(ctx, nmcli, "-g", "IP4.ADDRESS", "device", "show", w.dev); err == nil && strings.TrimSpace(string(out)) != "" {
					return nil
				}
			}
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return fmt.Errorf("%s did not end up connected with an address", w.dev)
		}
		time.Sleep(verifyEvery)
	}
}

// GetWifi reports the node's Wi-Fi devices, saved networks and the networks in range.
func (s *AgentService) GetWifi(ctx context.Context, _ *pb.GetWifiRequest) (*pb.WifiView, error) {
	return wifiView(ctx, realSysEnv()), nil
}
