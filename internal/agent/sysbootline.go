package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// The kernel command line. A wrong line can stop a node from starting, so a change is first tried once: the
// node boots with the new line a single time while the old line stays the default, and the new line is kept
// only after the node is back and /proc/cmdline shows it. Where the boot loader cannot do that, the change is
// made at once, with a backup and a stronger warning, and the riskiest settings are not offered at all.
//
//   - Raspberry Pi OS: a one-time boot with the firmware's tryboot flag. On a tryboot the firmware reads
//     tryboot.txt instead of config.txt, so tryboot.txt is a full copy of config.txt with one extra line that
//     points at a trial cmdline file. If the firmware ignores it, /proc/cmdline will not show the line and the
//     new line is never offered for keeping.
//   - GRUB (Debian family): grub-reboot, with one extra menu entry made by running the distribution's own
//     10_linux with the new line.

const (
	bootStateFile     = "/var/lib/pi-agent/bootline.json"
	piTryCmdline      = "cmdline-pictl-try.txt"
	grubCfg           = "/boot/grub/grub.cfg"
	grubTryScript     = "/etc/grub.d/42_pictl_try"
	grubLineDropin    = "/etc/default/grub.d/90-pi-controller.cfg"
	grubDefaultDropin = "/etc/default/grub.d/89-pi-controller-default.cfg"
	grubTryID         = "pictl-try"
	// The tryboot bootloader behaviour (the [tryboot] filter and tryboot.txt) is in EEPROM from this build date on.
	trybootEEPROMSince = 1666051200 // 2022-10-18
)

var bootMu sync.Mutex // one change of the boot line at a time

// bootState is what the agent remembers across restarts and reboots.
type bootState struct {
	Loader          string   `json:"loader,omitempty"`
	Staged          bool     `json:"staged,omitempty"`
	StagedLine      string   `json:"staged_line,omitempty"`
	BaseLine        string   `json:"base_line,omitempty"`
	WantPresent     []string `json:"want_present,omitempty"`
	WantAbsent      []string `json:"want_absent,omitempty"`
	Tried           bool     `json:"tried,omitempty"`
	BootIDBefore    string   `json:"boot_id_before,omitempty"`
	Backup          string   `json:"backup,omitempty"`
	DefaultSwitched bool     `json:"default_switched,omitempty"`
}

func loadBootState(e sysEnv) bootState {
	var st bootState
	if b, err := os.ReadFile(e.fs.path(bootStateFile)); err == nil {
		_ = json.Unmarshal(b, &st)
	}
	return st
}

func saveBootState(e sysEnv, st bootState) error {
	if !st.Staged && st.Backup == "" && !st.DefaultSwitched {
		if err := os.Remove(e.fs.path(bootStateFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	b, _ := json.Marshal(st)
	return atomicWrite(e.fs.path(bootStateFile), b, 0o600)
}

// bootSetting is one setting on the short list. Nothing else on the line is ever touched.
type bootSetting struct {
	id, desc, rng, risk string
	extra               bool // needs the extra acknowledgement
	trialOnly           bool // not offered where there is no one-time boot
	check               func(value string) error
	tokens              func(value string) []string
	owns                func(tok, value string) bool // the tokens a set replaces and a remove takes out
	show                func(fields []string) string
}

func keyOwns(prefix string) func(string, string) bool {
	return func(tok, _ string) bool { return strings.HasPrefix(tok, prefix) }
}

func keyShow(prefix string) func([]string) string {
	return func(f []string) string {
		for _, t := range f {
			if strings.HasPrefix(t, prefix) {
				return strings.TrimPrefix(t, prefix)
			}
		}
		return ""
	}
}

func matchValue(re string, what string) func(string) error {
	r := regexp.MustCompile(re)
	return func(v string) error {
		if !r.MatchString(v) {
			return fmt.Errorf("%s", what)
		}
		return nil
	}
}

var reConsole = regexp.MustCompile(`^(tty[0-9]{1,2}|tty(S|AMA|USB|ACM)[0-9]{1,2}|serial[01])(,[0-9]{4,7}([noe][5-8]?)?)?$`)

var bootSettings = []bootSetting{
	{id: "quiet", desc: "Hide most boot messages on the screen.", rng: "on",
		check: matchValue(`^on$`, "the value is on"), tokens: func(string) []string { return []string{"quiet"} },
		owns: func(tok, _ string) bool { return tok == "quiet" },
		show: func(f []string) string {
			for _, t := range f {
				if t == "quiet" {
					return "on"
				}
			}
			return ""
		}},
	{id: "loglevel", desc: "How much the kernel prints while it starts (0 almost nothing, 7 everything).", rng: "0 to 7",
		check: matchValue(`^[0-7]$`, "the value is a number from 0 to 7"), tokens: func(v string) []string { return []string{"loglevel=" + v} },
		owns: keyOwns("loglevel="), show: keyShow("loglevel=")},
	{id: "k3s_memory_cgroups", desc: "Turn on memory accounting for containers, which K3s on a Raspberry Pi needs.", rng: "on",
		check: matchValue(`^on$`, "the value is on"), tokens: func(string) []string { return []string{"cgroup_enable=memory", "cgroup_memory=1"} },
		owns: func(tok, _ string) bool {
			return tok == "cgroup_enable=memory" || strings.HasPrefix(tok, "cgroup_memory=")
		},
		show: func(f []string) string {
			m, c := false, false
			for _, t := range f {
				m = m || t == "cgroup_enable=memory"
				c = c || t == "cgroup_memory=1"
			}
			if m && c {
				return "on"
			}
			return ""
		}},
	{id: "unified_cgroup_hierarchy", desc: "Which control group version the node uses (1 is the newer, version 2).", rng: "0 or 1",
		risk:  "Containers and K3s need the version they were built for. Recent K3s refuses to run on the older one (0).",
		check: matchValue(`^[01]$`, "the value is 0 or 1"), tokens: func(v string) []string { return []string{"systemd.unified_cgroup_hierarchy=" + v} },
		owns: keyOwns("systemd.unified_cgroup_hierarchy="), show: keyShow("systemd.unified_cgroup_hierarchy=")},
	{id: "usb_autosuspend", desc: "Seconds before an idle USB device is put to sleep (-1 never).", rng: "-1 or 0 to 3600",
		check: func(v string) error {
			n, err := strconv.Atoi(v)
			if err != nil || n < -1 || n > 3600 {
				return fmt.Errorf("the value is -1 or a number from 0 to 3600")
			}
			return nil
		}, tokens: func(v string) []string { return []string{"usbcore.autosuspend=" + v} },
		owns: keyOwns("usbcore.autosuspend="), show: keyShow("usbcore.autosuspend=")},
	{id: "mitigations", desc: "Whether the kernel protects against CPU security flaws (Spectre, Meltdown and others).", rng: "auto, off or auto,nosmt",
		risk:  "off turns the protection against CPU security flaws off. The node gets faster, and any program or container running on it can then read data that it should not be able to. Use it only on a node that runs nothing you do not trust.",
		extra: true, trialOnly: true,
		check: matchValue(`^(auto|off|auto,nosmt)$`, "the value is auto, off or auto,nosmt"), tokens: func(v string) []string { return []string{"mitigations=" + v} },
		owns: keyOwns("mitigations="), show: keyShow("mitigations=")},
	{id: "console", desc: "Add or take out a console: a screen or serial port that shows the boot messages and takes a login.", rng: "for example ttyS0,115200 or tty1",
		risk:  "A wrong console can hide the boot messages you rely on to find out why a node does not start. Keep the console you use now.",
		extra: true, trialOnly: true,
		check: matchValue(reConsole.String(), "the value is a console such as ttyS0,115200, ttyAMA0,115200 or tty1"), tokens: func(v string) []string { return []string{"console=" + v} },
		owns: func(tok, v string) bool { return tok == "console="+v },
		show: func(f []string) string {
			var out []string
			for _, t := range f {
				if strings.HasPrefix(t, "console=") {
					out = append(out, strings.TrimPrefix(t, "console="))
				}
			}
			return strings.Join(out, " ")
		}},
}

func findBootSetting(id string) *bootSetting {
	for i := range bootSettings {
		if bootSettings[i].id == id {
			return &bootSettings[i]
		}
	}
	return nil
}

// bootChange returns the line with one setting set or taken out. Every other token stays as it was.
func bootChange(line string, s *bootSetting, value string, remove bool) string {
	var out []string
	placed := false
	for _, t := range strings.Fields(line) {
		if !s.owns(t, value) {
			out = append(out, t)
			continue
		}
		if !remove && !placed { // the new value goes where the old one was
			out = append(out, s.tokens(value)...)
			placed = true
		}
	}
	if !remove && !placed {
		out = append(out, s.tokens(value)...)
	}
	return strings.Join(out, " ")
}

func diffTokens(base, now string) (added, removed []string) {
	in := func(l []string, t string) bool {
		for _, x := range l {
			if x == t {
				return true
			}
		}
		return false
	}
	bf, nf := strings.Fields(base), strings.Fields(now)
	for _, t := range nf {
		if !in(bf, t) {
			added = append(added, t)
		}
	}
	for _, t := range bf {
		if !in(nf, t) {
			removed = append(removed, t)
		}
	}
	return added, removed
}

// bootLoader is what differs between the boot loaders.
type bootLoader interface {
	name() string
	files(e sysEnv) []string
	readLine(e sysEnv) (string, error)
	oneTime(ctx context.Context, e sysEnv) (bool, string)
	stage(ctx context.Context, e sysEnv, st *bootState) error
	arm(ctx context.Context, e sysEnv, st *bootState) ([]string, error) // the command that reboots into the trial
	disarm(ctx context.Context, e sysEnv)
	clear(ctx context.Context, e sysEnv, st *bootState) error
	writePermanent(ctx context.Context, e sysEnv, line string, st *bootState) error
	restoreHelp(backup string) string
}

const bootMark = "# Written by Pi Controller."

// ownFile says whether a file is one this feature wrote.
func ownFile(path string) (exists, ours bool, err error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, false, nil
	}
	if err != nil {
		return true, false, err
	}
	// The mark is on the first line, or on the second after a "#!" line.
	for i, l := range strings.SplitN(string(b), "\n", 3)[:min(2, strings.Count(string(b), "\n")+1)] {
		if strings.HasPrefix(l, bootMark) && (i == 0 || strings.HasPrefix(string(b), "#!")) {
			return true, true, nil
		}
	}
	return true, false, nil
}

// ---------------------------------------------------------------- Raspberry Pi

type piBoot struct{ dir string }

func (p *piBoot) name() string                 { return "raspberrypi" }
func (p *piBoot) at(e sysEnv, n string) string { return e.fs.path(filepath.Join(p.dir, n)) }
func (p *piBoot) files(e sysEnv) []string {
	return []string{filepath.Join(p.dir, "cmdline.txt"), filepath.Join(p.dir, "config.txt"), filepath.Join(p.dir, "tryboot.txt"), filepath.Join(p.dir, piTryCmdline)}
}

func (p *piBoot) readLine(e sysEnv) (string, error) {
	b, err := os.ReadFile(p.at(e, "cmdline.txt"))
	if err != nil {
		return "", fmt.Errorf("could not read %s/cmdline.txt: %w", p.dir, err)
	}
	s := strings.TrimRight(string(b), "\r\n")
	if strings.ContainsAny(s, "\r\n") {
		return "", fmt.Errorf("%s/cmdline.txt has more than one line, which the firmware does not accept", p.dir)
	}
	return strings.TrimSpace(s), nil
}

func (p *piBoot) oneTime(_ context.Context, e sysEnv) (bool, string) {
	b, err := os.ReadFile(e.fs.path("/proc/device-tree/chosen/bootloader/build-timestamp"))
	if err != nil {
		return false, "this Raspberry Pi's bootloader does not tell its age or does not offer a one-time boot (a Pi 3 or older, or firmware from before October 2022)"
	}
	var ts uint64
	for _, c := range b {
		ts = ts<<8 | uint64(c)
	}
	if len(b) == 0 || len(b) > 8 || ts < trybootEEPROMSince {
		return false, "this Raspberry Pi's bootloader is older than October 2022; update it (rpi-eeprom-update) to get a one-time boot"
	}
	if cfg, err := os.ReadFile(p.at(e, "config.txt")); err == nil && regexp.MustCompile(`(?mi)^\s*\[tryboot\]`).Match(cfg) {
		return false, "config.txt already has its own [tryboot] section, so a one-time boot would clash with it"
	}
	if exists, ours, err := ownFile(p.at(e, "tryboot.txt")); err != nil {
		return false, "could not read " + p.dir + "/tryboot.txt: " + err.Error()
	} else if exists && !ours {
		return false, p.dir + "/tryboot.txt is there and is not ours, so it is not replaced"
	}
	return true, ""
}

func (p *piBoot) stage(_ context.Context, e sysEnv, st *bootState) error {
	return atomicWrite(p.at(e, piTryCmdline), []byte(st.StagedLine+"\n"), 0o644)
}

func (p *piBoot) arm(_ context.Context, e sysEnv, st *bootState) ([]string, error) {
	// tryboot.txt replaces config.txt on a tryboot, so it is a fresh copy of the config.txt that is there now.
	cfg, err := os.ReadFile(p.at(e, "config.txt"))
	if err != nil {
		return nil, fmt.Errorf("could not read %s/config.txt: %w", p.dir, err)
	}
	if _, err := os.Stat(p.at(e, piTryCmdline)); err != nil {
		if err := p.stage(context.Background(), e, st); err != nil {
			return nil, err
		}
	}
	body := bootMark + " A copy of config.txt for one trial boot; it is deleted afterwards.\n" + string(cfg)
	if !strings.HasSuffix(body, "\n") {
		body += "\n"
	}
	body += "[all]\ncmdline=" + piTryCmdline + "\n"
	if err := atomicWrite(p.at(e, "tryboot.txt"), []byte(body), 0o644); err != nil {
		return nil, err
	}
	return []string{systemctl, "reboot", "0 tryboot"}, nil
}

func (p *piBoot) disarm(context.Context, sysEnv) {}

func (p *piBoot) clear(_ context.Context, e sysEnv, _ *bootState) error {
	var errs []string
	if _, ours, _ := ownFile(p.at(e, "tryboot.txt")); ours {
		if err := os.Remove(p.at(e, "tryboot.txt")); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err.Error())
		}
	}
	if err := os.Remove(p.at(e, piTryCmdline)); err != nil && !errors.Is(err, os.ErrNotExist) {
		errs = append(errs, err.Error())
	}
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "; "))
	}
	return nil
}

func (p *piBoot) writePermanent(_ context.Context, e sysEnv, line string, _ *bootState) error {
	old, err := os.ReadFile(p.at(e, "cmdline.txt"))
	if err != nil {
		return err
	}
	if err := atomicWrite(p.at(e, "cmdline.txt.pictl-backup"), old, 0o644); err != nil {
		return fmt.Errorf("could not keep a backup, so nothing was changed: %w", err)
	}
	return atomicWrite(p.at(e, "cmdline.txt"), []byte(line+"\n"), 0o644)
}

func (p *piBoot) restoreHelp(backup string) string {
	return fmt.Sprintf("If the node does not start: take out its SD card or disk, open the boot partition on another computer, and make the one line of cmdline.txt read:\n%s\n(The same line is kept in %s/cmdline.txt.pictl-backup.)", backup, p.dir)
}

func detectPi(e sysEnv) (*piBoot, string) {
	if b, err := os.ReadFile(e.fs.path("/proc/device-tree/model")); err != nil || !strings.Contains(string(b), "Raspberry Pi") {
		return nil, ""
	}
	if e.has("flash-kernel") {
		return nil, "This node runs Ubuntu on a Raspberry Pi, where flash-kernel writes cmdline.txt and keeps its own old and new copies. Its kernel command line is shown here but not changed from this page yet."
	}
	for _, d := range []string{"/boot/firmware", "/boot"} {
		if _, err := os.Stat(e.fs.path(filepath.Join(d, "cmdline.txt"))); err == nil {
			p := &piBoot{dir: d}
			if cfg, err := os.ReadFile(p.at(e, "config.txt")); err == nil && regexp.MustCompile(`(?mi)^\s*cmdline\s*=`).Match(cfg) {
				return nil, "config.txt names its own cmdline file, so cmdline.txt may not be the one used. The line is shown here but not changed from this page."
			}
			return p, ""
		}
	}
	return nil, "No cmdline.txt was found on this Raspberry Pi, so there is nothing to change here."
}

// ---------------------------------------------------------------- GRUB

type grubBoot struct{}

func (grubBoot) name() string { return "grub" }
func (grubBoot) files(sysEnv) []string {
	return []string{"/etc/default/grub", grubLineDropin, grubDefaultDropin, grubTryScript, grubCfg}
}

var reGrubAssign = regexp.MustCompile(`^\s*(?:export\s+)?(GRUB_[A-Z_]+)=(.*)$`)

// grubVar is the last value a variable is given in /etc/default/grub and its drop-ins, which is how
// grub-mkconfig reads them. A value that needs the shell to be understood is refused, not guessed.
func grubVar(e sysEnv, name string) (val string, set bool, lastFile string, err error) {
	files := []string{"/etc/default/grub"}
	if m, _ := filepath.Glob(e.fs.path("/etc/default/grub.d/*.cfg")); m != nil {
		sort.Strings(m)
		for _, f := range m {
			files = append(files, strings.TrimPrefix(f, strings.TrimSuffix(e.fs.root, "/")))
		}
	}
	for _, f := range files {
		b, rerr := os.ReadFile(e.fs.path(f))
		if rerr != nil {
			if errors.Is(rerr, os.ErrNotExist) {
				continue
			}
			return "", false, "", rerr
		}
		for _, l := range strings.Split(string(b), "\n") {
			m := reGrubAssign.FindStringSubmatch(strings.TrimSpace(l))
			if m == nil || m[1] != name {
				continue
			}
			v := strings.TrimSpace(m[2])
			if i := strings.Index(v, " #"); i >= 0 && !strings.ContainsAny(v[:i], `"'`) {
				v = strings.TrimSpace(v[:i])
			}
			if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
				v = v[1 : len(v)-1]
			}
			if strings.ContainsAny(v, "$`\\;|&()<>") {
				return "", false, f, fmt.Errorf("%s in %s needs the shell to be read, so it is not changed from here", name, f)
			}
			val, set, lastFile = v, true, f
		}
	}
	return val, set, lastFile, nil
}

func (grubBoot) readLine(e sysEnv) (string, error) {
	v, _, _, err := grubVar(e, "GRUB_CMDLINE_LINUX_DEFAULT")
	return strings.TrimSpace(v), err
}

// grubReadsDropins says whether grub-mkconfig reads /etc/default/grub.d/*.cfg. Debian and Ubuntu patch it to; GRUB
// as the other distributions ship it does not, and a drop-in there would be silently ignored.
func grubReadsDropins(e sysEnv) (bool, string) {
	for _, p := range []string{"/usr/sbin/grub-mkconfig", "/usr/bin/grub-mkconfig", "/sbin/grub-mkconfig", "/usr/sbin/grub2-mkconfig"} {
		b, err := os.ReadFile(e.fs.path(p))
		if err != nil {
			continue
		}
		if strings.Contains(string(b), "/etc/default/grub.d") {
			return true, ""
		}
		return false, "this GRUB's grub-mkconfig does not read /etc/default/grub.d (that is a Debian and Ubuntu feature), so a setting put there would be ignored"
	}
	return false, "grub-mkconfig could not be read, so it is not known whether it reads /etc/default/grub.d"
}

func (g grubBoot) oneTime(ctx context.Context, e sysEnv) (bool, string) {
	if ok, why := grubReadsDropins(e); !ok {
		return false, why
	}
	for _, t := range []string{"grub-reboot", "grub-editenv", "grub-script-check", "grub-mkconfig", "grub-set-default"} {
		if !e.has(t) {
			return false, t + " is not installed, so GRUB cannot be told to boot an entry once"
		}
	}
	def, set, _, err := grubVar(e, "GRUB_DEFAULT")
	if err != nil {
		return false, err.Error()
	}
	if set && def != "0" && def != "saved" {
		return false, "GRUB_DEFAULT is set to " + def + "; a one-time boot needs it to be the first entry or \"saved\", and the default is not changed from here"
	}
	if later, _, _ := laterGrubDropin(e, "GRUB_CMDLINE_LINUX_DEFAULT"); later != "" {
		return false, later + " also sets the command line and is read after ours"
	}
	if !e.has("grub-probe") {
		return false, "grub-probe is not installed, so where GRUB keeps its settings could not be checked"
	}
	out, err := fwRun(ctx, e, "grub-probe", "--target=abstraction", "/boot/grub")
	if err != nil {
		return false, "grub-probe could not say where GRUB keeps its settings: " + err.Error()
	}
	if a := strings.TrimSpace(string(out)); a != "" {
		return false, "GRUB's settings are on " + a + ", which GRUB cannot write to, so a one-time boot would not hold"
	}
	if out, err := fwRun(ctx, e, "grub-probe", "--target=fs", "/boot/grub"); err != nil {
		return false, "grub-probe could not say what GRUB's settings are stored on: " + err.Error()
	} else if fs := strings.TrimSpace(string(out)); fs == "btrfs" || fs == "zfs" {
		return false, "GRUB's settings are on " + fs + ", where GRUB cannot write them, so a one-time boot would not hold"
	}
	return true, ""
}

// laterGrubDropin names a drop-in read after ours that sets the variable too, which would beat our value.
func laterGrubDropin(e sysEnv, name string) (string, bool, error) {
	m, _ := filepath.Glob(e.fs.path("/etc/default/grub.d/*.cfg"))
	sort.Strings(m)
	for _, f := range m {
		base := filepath.Base(f)
		if base <= filepath.Base(grubLineDropin) || base == filepath.Base(grubLineDropin) {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			return base, true, err
		}
		for _, l := range strings.Split(string(b), "\n") {
			if m := reGrubAssign.FindStringSubmatch(strings.TrimSpace(l)); m != nil && m[1] == name {
				return "/etc/default/grub.d/" + base, true, nil
			}
		}
	}
	return "", false, nil
}

func safeForShell(line string) error {
	if strings.ContainsAny(line, "'\"\\$`\n\r") {
		return errors.New("the current line has a quote, backslash or $ in it, which cannot be copied safely into a boot entry")
	}
	return nil
}

func grubScript(line string) string {
	return `#!/bin/sh
` + bootMark + ` One extra menu entry, "Pi Controller trial boot", for a one-time try of a new kernel command line.
export GRUB_CMDLINE_LINUX_DEFAULT='` + line + `'
export GRUB_DISABLE_RECOVERY=true
export GRUB_DISABLE_SUBMENU=y
/etc/grub.d/10_linux | awk '
  !started && /^[[:space:]]*menuentry / { started = 1 }
  started { print }
  started && /^}/ { exit }
' | sed -e "1s/menuentry '[^']*'/menuentry 'Pi Controller trial boot'/" -e "1s/\$menuentry_id_option '[^']*'/\$menuentry_id_option '` + grubTryID + `'/"
`
}

// regen builds grub.cfg in a new file, checks it, and only then moves it into place, the way update-grub does.
// With want set, the trial entry must be in it and its linux line must have every token.
func (grubBoot) regen(ctx context.Context, e sysEnv, want []string, mustHaveEntry bool) error {
	cfg := e.fs.path(grubCfg)
	tmp := cfg + ".pictl-new"
	_ = os.Remove(tmp)
	defer os.Remove(tmp)
	cctx, cancel := context.WithTimeout(ctx, 2*bootCmdWait)
	defer cancel()
	if out, err := e.run(cctx, "grub-mkconfig", "-o", tmp); err != nil {
		return fmt.Errorf("grub-mkconfig failed (%v): %s", err, firstLine(string(out), nil))
	}
	if out, err := e.run(cctx, "grub-script-check", tmp); err != nil {
		return fmt.Errorf("the new GRUB menu did not pass grub-script-check (%v): %s; the old menu is still in use", err, firstLine(string(out), nil))
	}
	b, err := os.ReadFile(tmp)
	if err != nil {
		return fmt.Errorf("grub-mkconfig did not write the new menu: %w", err)
	}
	if mustHaveEntry {
		if err := checkTrialEntry(string(b), want); err != nil {
			return err
		}
	}
	return os.Rename(tmp, cfg)
}

var bootCmdWait = 60 * time.Second

func checkTrialEntry(cfg string, want []string) error {
	lines := strings.Split(cfg, "\n")
	for i, l := range lines {
		if !strings.Contains(l, "'"+grubTryID+"'") {
			continue
		}
		for j := i; j < len(lines) && j < i+80; j++ {
			t := strings.TrimSpace(lines[j])
			if strings.HasPrefix(t, "linux") || strings.HasPrefix(t, "linuxefi") {
				have := strings.Fields(t)
				for _, w := range want {
					ok := false
					for _, h := range have {
						ok = ok || h == w
					}
					if !ok {
						return fmt.Errorf("the trial boot entry was made but its linux line does not have %s, so nothing was staged", w)
					}
				}
				return nil
			}
			if t == "}" {
				break
			}
		}
		return errors.New("the trial boot entry was made without a linux line, so nothing was staged")
	}
	return errors.New("GRUB's own menu script did not produce a boot entry for the trial, so nothing was staged")
}

func (g grubBoot) stage(ctx context.Context, e sysEnv, st *bootState) error {
	if err := safeForShell(st.StagedLine); err != nil {
		return err
	}
	if def, set, _, err := grubVar(e, "GRUB_DEFAULT"); err != nil {
		return err
	} else if !set || def == "0" {
		// grub-reboot only works when the default is "saved". Entry 0 stays the default: saved_entry is set to 0.
		if err := atomicWrite(e.fs.path(grubDefaultDropin), []byte(bootMark+"\nGRUB_DEFAULT=saved\n"), 0o644); err != nil {
			return err
		}
		st.DefaultSwitched = true
		if out, err := e.run(ctx, "grub-set-default", "0"); err != nil {
			g.undoStage(ctx, e, st)
			return fmt.Errorf("grub-set-default failed (%v): %s", err, firstLine(string(out), nil))
		}
	}
	if exists, ours, err := ownFile(e.fs.path(grubTryScript)); err != nil || (exists && !ours) {
		g.undoStage(ctx, e, st)
		return fmt.Errorf("%s is there and is not ours, so it is not replaced", grubTryScript)
	}
	if err := atomicWrite(e.fs.path(grubTryScript), []byte(grubScript(st.StagedLine)), 0o755); err != nil {
		g.undoStage(ctx, e, st)
		return err
	}
	if err := g.regen(ctx, e, st.WantPresent, true); err != nil {
		g.undoStage(ctx, e, st)
		return err
	}
	return nil
}

// undoStage removes what stage put in place, after a failure; grub.cfg has not been replaced yet.
func (g grubBoot) undoStage(ctx context.Context, e sysEnv, st *bootState) {
	if _, ours, _ := ownFile(e.fs.path(grubTryScript)); ours {
		_ = os.Remove(e.fs.path(grubTryScript))
	}
	if st.DefaultSwitched {
		_ = os.Remove(e.fs.path(grubDefaultDropin))
		_, _ = e.run(ctx, "grub-editenv", "-", "unset", "saved_entry")
		st.DefaultSwitched = false
	}
}

func (g grubBoot) arm(ctx context.Context, e sysEnv, st *bootState) ([]string, error) {
	// A kernel update since staging has already rebuilt the menu; build it once more and check it is still right.
	if err := g.regen(ctx, e, st.WantPresent, true); err != nil {
		return nil, err
	}
	if out, err := e.run(ctx, "grub-reboot", grubTryID); err != nil {
		return nil, fmt.Errorf("grub-reboot failed (%v): %s", err, firstLine(string(out), nil))
	}
	return []string{systemctl, "reboot"}, nil
}

func (grubBoot) disarm(ctx context.Context, e sysEnv) {
	_, _ = e.run(ctx, "grub-editenv", "-", "unset", "next_entry")
}

func (g grubBoot) clear(ctx context.Context, e sysEnv, st *bootState) error {
	g.disarm(ctx, e)
	if _, ours, _ := ownFile(e.fs.path(grubTryScript)); ours {
		_ = os.Remove(e.fs.path(grubTryScript))
	}
	if st.DefaultSwitched {
		_ = os.Remove(e.fs.path(grubDefaultDropin))
		_, _ = e.run(ctx, "grub-editenv", "-", "unset", "saved_entry")
		st.DefaultSwitched = false
	}
	return g.regen(ctx, e, nil, false)
}

func (g grubBoot) writePermanent(ctx context.Context, e sysEnv, line string, _ *bootState) error {
	if ok, why := grubReadsDropins(e); !ok {
		return errors.New(why)
	}
	if strings.ContainsAny(line, "\"\\$`\n\r") {
		return errors.New("the line has a quote, backslash or $ in it, which cannot be saved safely in GRUB's settings")
	}
	if later, _, _ := laterGrubDropin(e, "GRUB_CMDLINE_LINUX_DEFAULT"); later != "" {
		return fmt.Errorf("%s also sets the command line and is read after ours, so a change here would not hold", later)
	}
	p := e.fs.path(grubLineDropin)
	if exists, ours, err := ownFile(p); err != nil || (exists && !ours) {
		return fmt.Errorf("%s is there and is not ours, so it is not replaced", grubLineDropin)
	}
	old, hadOld := os.ReadFile(p)
	if err := atomicWrite(p, []byte(bootMark+"\nGRUB_CMDLINE_LINUX_DEFAULT=\""+line+"\"\n"), 0o644); err != nil {
		return err
	}
	if err := g.regen(ctx, e, nil, false); err != nil {
		if hadOld == nil {
			_ = atomicWrite(p, old, 0o644) // put back what was there
		} else {
			_ = os.Remove(p)
		}
		return err
	}
	return nil
}

func (grubBoot) restoreHelp(backup string) string {
	return fmt.Sprintf("If the node does not start: at the GRUB menu choose the normal entry (press e to edit its linux line for one boot). Once it runs, delete %s and run update-grub; the line before the change was:\n%s", grubLineDropin, backup)
}

func detectGrub(e sysEnv) (bootLoader, string) {
	if _, err := os.Stat(e.fs.path("/boot/loader/entries")); err == nil {
		return nil, "This node's boot loader keeps its entries as separate files (the Boot Loader Specification, as on Fedora and Red Hat). Its kernel command line is shown here but not changed from this page yet."
	}
	if _, err := os.Stat(e.fs.path("/etc/default/grub")); err != nil {
		for _, f := range []string{"/boot/efi/loader/loader.conf", "/efi/loader/loader.conf", "/boot/loader/loader.conf"} {
			if _, err := os.Stat(e.fs.path(f)); err == nil {
				return nil, "This node uses systemd-boot, which is not changed from this page yet. Its kernel command line is shown here."
			}
		}
		return nil, "No supported boot loader was recognised on this node, so its kernel command line is shown here but not changed."
	}
	if b, err := os.ReadFile(e.fs.path("/etc/default/grub")); err == nil && regexp.MustCompile(`(?m)^\s*GRUB_ENABLE_BLSCFG\s*=\s*"?true`).Match(b) {
		return nil, "GRUB here is set to read Boot Loader Specification entries, which this page does not change yet."
	}
	if _, err := os.Stat(e.fs.path(grubCfg)); err != nil {
		return nil, "GRUB's menu is not in /boot/grub/grub.cfg, where this page expects it, so it is not changed from here."
	}
	if !e.has("grub-mkconfig") {
		return nil, "grub-mkconfig is not installed, so GRUB's menu cannot be rebuilt from here."
	}
	return grubBoot{}, ""
}

func detectBootLoader(e sysEnv) (bootLoader, string) {
	if p, why := detectPi(e); p != nil {
		return p, ""
	} else if why != "" {
		return nil, why
	}
	return detectGrub(e)
}

// ---------------------------------------------------------------- the view

func runningCmdline(e sysEnv) string {
	b, _ := os.ReadFile(e.fs.path("/proc/cmdline"))
	return strings.TrimSpace(string(b))
}

func bootIDNow(e sysEnv) string {
	b, _ := os.ReadFile(e.fs.path(bootIDFile))
	return strings.TrimSpace(string(b))
}

func hasAll(running string, present, absent []string) bool {
	f := map[string]bool{}
	for _, t := range strings.Fields(running) {
		f[t] = true
	}
	for _, t := range present {
		if !f[t] {
			return false
		}
	}
	for _, t := range absent {
		if f[t] {
			return false
		}
	}
	return true
}

// trialState says where the one-time boot stands, from the saved state and what the node is running with.
func trialState(e sysEnv, st bootState) string {
	switch {
	case st.Staged && !st.Tried:
		return "staged"
	case st.Staged && bootIDNow(e) == st.BootIDBefore:
		return "waiting"
	case st.Staged && hasAll(runningCmdline(e), st.WantPresent, st.WantAbsent):
		return "worked"
	case st.Staged:
		return "not_applied"
	case st.Backup != "":
		return "changed"
	}
	return "none"
}

func bootView(ctx context.Context, e sysEnv) *pb.BootLineView {
	v := &pb.BootLineView{RunningLine: runningCmdline(e)}
	ld, why := detectBootLoader(e)
	if netboot, nbWhy := detectNetboot(e.fs); netboot {
		v.Netboot = true
		if why == "" {
			why = "This node starts over the network (" + nbWhy + "), so its kernel command line comes from its boot server, not from a file on this node. It is shown here but not changed."
		}
		ld = nil
	}
	v.Unsupported = why
	st := loadBootState(e)
	if ld == nil {
		for _, s := range bootSettings {
			v.Settings = append(v.Settings, &pb.BootSetting{Id: s.id, Description: s.desc, Range: s.rng, Running: s.show(strings.Fields(v.RunningLine)), Risk: s.risk, ExtraYes: s.extra, NotOffered: why})
		}
		return v
	}
	v.Loader = ld.name()
	v.Files = ld.files(e)
	line, err := ld.readLine(e)
	if err != nil {
		v.Unsupported = err.Error()
		return v
	}
	v.FileLine = line
	v.OneTime, v.OneTimeNote = ld.oneTime(ctx, e)
	v.State = trialState(e, st)
	v.StagedLine, v.BackupLine = st.StagedLine, st.Backup
	if st.Backup != "" {
		v.RestoreHelp = ld.restoreHelp(st.Backup)
	}
	shown := line
	if st.Staged {
		shown = st.StagedLine
	}
	for _, s := range bootSettings {
		bs := &pb.BootSetting{Id: s.id, Description: s.desc, Range: s.rng, Running: s.show(strings.Fields(v.RunningLine)), InFile: s.show(strings.Fields(shown)), Risk: s.risk, ExtraYes: s.extra, Offered: true}
		if s.trialOnly && !v.OneTime {
			bs.Offered, bs.NotOffered = false, "this setting is only offered where a change can first be tried with a one-time boot, which this node cannot do"
		}
		v.Settings = append(v.Settings, bs)
	}
	if !v.OneTime {
		v.Warnings = append(v.Warnings, "No one-time boot is available here ("+v.OneTimeNote+"). A change is made for good at once and takes effect at the next restart. If the new line stops the node from starting, it has to be repaired by hand (a keyboard and screen, or the SD card or disk in another computer).")
	}
	return v
}

// bootActionWarnings is the plain-words text that goes with a change.
func trialHangWarning() string {
	return "If the node hangs during the trial boot, someone has to switch its power off and on. It then starts again on the old line."
}

func bootRefuse(format string, a ...any) error {
	return status.Errorf(codes.FailedPrecondition, format, a...)
}

func bootAction(ctx context.Context, e sysEnv, req *pb.BootLineRequest) (*pb.BootLineView, error) {
	bootMu.Lock()
	defer bootMu.Unlock()
	ld, why := detectBootLoader(e)
	if netboot, _ := detectNetboot(e.fs); netboot {
		ld, why = nil, "this node starts over the network, so its kernel command line is not a file on this node"
	}
	if ld == nil {
		if why == "" {
			why = "no supported boot loader was recognised"
		}
		return nil, bootRefuse("the kernel command line is not changed here: %s", why)
	}
	st := loadBootState(e)
	state := trialState(e, st)
	oneTime, otNote := ld.oneTime(ctx, e)
	line, err := ld.readLine(e)
	if err != nil {
		return nil, bootRefuse("%v", err)
	}
	view := func() *pb.BootLineView { return bootView(ctx, e) }

	switch req.GetAction() {
	case "stage", "set_permanent":
		s := findBootSetting(req.GetSetting())
		if s == nil {
			return nil, status.Error(codes.InvalidArgument, "that is not one of the settings on the list")
		}
		val := strings.TrimSpace(req.GetValue())
		if req.GetRemove() && s.id != "console" {
			val = ""
		} else if err := s.check(val); err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		if s.extra && !req.GetAckRisk() {
			return nil, bootRefuse("%s: %s Say that you have read this to go on.", s.id, s.risk)
		}
		permanent := req.GetAction() == "set_permanent"
		if eepromStaged(ctx, e) {
			return nil, bootRefuse("a bootloader update is staged and waits for the next boot; cancel it first, because only one staged change is allowed at a time")
		}
		if st := loadPiCfgState(e); st.Staged {
			return nil, bootRefuse("a config.txt change is staged; keep or discard it first, because only one change can be tried at a time")
		}
		if permanent {
			if oneTime {
				return nil, bootRefuse("a one-time boot is available here, so the change is staged and tried first instead of being made for good")
			}
			if s.trialOnly {
				return nil, bootRefuse("%s is not offered where a change cannot first be tried with a one-time boot: %s", s.id, otNote)
			}
			if !req.GetAckRisk() {
				return nil, bootRefuse("this node cannot try a change once first. If the new line stops it from starting, it has to be repaired by hand. Say that you accept this to go on.")
			}
			if state == "changed" || state == "staged" || state == "waiting" || state == "worked" || state == "not_applied" {
				if state != "changed" {
					return nil, bootRefuse("a staged change is waiting; discard it first")
				}
			}
		} else {
			if !oneTime {
				return nil, bootRefuse("no one-time boot is available here: %s", otNote)
			}
			if state == "waiting" || state == "worked" {
				return nil, bootRefuse("a trial boot is under way; keep or discard it before staging another change")
			}
		}
		base := line
		if !permanent && st.Staged {
			base = st.StagedLine
		}
		after := bootChange(base, s, val, req.GetRemove())
		if after == base {
			return nil, bootRefuse("the line already is that")
		}
		if err := validLine(after); err != nil {
			return nil, bootRefuse("%v", err)
		}
		out := view()
		out.Before, out.After = base, after
		if req.GetDryRun() {
			if oneTime {
				out.Warnings = append(out.Warnings, trialHangWarning())
			}
			return out, nil
		}
		if permanent {
			next := bootState{Loader: ld.name(), Backup: line}
			if st.Backup != "" {
				next.Backup = st.Backup // the first backup, from before any change of ours, is the one to go back to
			}
			if err := ld.writePermanent(ctx, e, after, &next); err != nil {
				return nil, bootRefuse("%v", err)
			}
			if err := saveBootState(e, next); err != nil {
				return nil, status.Errorf(codes.Internal, "the line was changed but the backup note could not be saved: %v", err)
			}
			return view(), nil
		}
		next := st
		if !st.Staged {
			next.BaseLine = line
		}
		next.Loader, next.Staged, next.StagedLine, next.Tried, next.BootIDBefore = ld.name(), true, after, false, ""
		next.WantPresent, next.WantAbsent = diffTokens(next.BaseLine, after)
		if err := ld.stage(ctx, e, &next); err != nil {
			if st.Staged {
				// The first stage's files were taken away by the failed second one, so what is remembered must go too.
				_ = ld.clear(ctx, e, &next)
				next.Staged, next.StagedLine, next.BaseLine, next.Tried, next.BootIDBefore, next.WantPresent, next.WantAbsent = false, "", "", false, "", nil, nil
				_ = saveBootState(e, next)
				return nil, bootRefuse("%v. The change that was staged before is dropped as well; stage it again", err)
			}
			return nil, bootRefuse("%v", err)
		}
		if err := saveBootState(e, next); err != nil {
			_ = ld.clear(ctx, e, &next)
			return nil, status.Errorf(codes.Internal, "could not save what was staged: %v", err)
		}
		return view(), nil

	case "make_permanent":
		if state != "worked" {
			return nil, bootRefuse("the new line is kept only after a trial boot that has run with it and the node shows it in /proc/cmdline; the state now is %q", state)
		}
		if line != st.BaseLine {
			return nil, bootRefuse("the line changed after it was staged (it was %q and now is %q), so the staged line is not kept over it. Discard the staged change and stage it again", st.BaseLine, line)
		}
		next := st
		next.Backup = line
		if err := ld.writePermanent(ctx, e, st.StagedLine, &next); err != nil {
			return nil, bootRefuse("%v", err)
		}
		next.Staged, next.StagedLine, next.Tried, next.BootIDBefore, next.WantPresent, next.WantAbsent = false, "", false, "", nil, nil
		clearErr := ld.clear(ctx, e, &next)
		if err := saveBootState(e, next); err != nil {
			return nil, status.Errorf(codes.Internal, "the line was kept but the note could not be saved: %v", err)
		}
		if clearErr != nil {
			return nil, status.Errorf(codes.Internal, "the line was kept, but the trial files were not all removed: %v", clearErr)
		}
		return view(), nil

	case "discard":
		next := st
		clearErr := ld.clear(ctx, e, &next)
		next.Staged, next.StagedLine, next.BaseLine, next.Tried, next.BootIDBefore, next.WantPresent, next.WantAbsent = false, "", "", false, "", nil, nil
		if err := saveBootState(e, next); err != nil {
			return nil, status.Errorf(codes.Internal, "could not save: %v", err)
		}
		if clearErr != nil {
			return nil, status.Errorf(codes.Internal, "the staged line was dropped, but not everything was removed: %v", clearErr)
		}
		return view(), nil

	case "restore_backup":
		if st.Backup == "" || st.Staged {
			return nil, bootRefuse("there is no earlier line to go back to")
		}
		next := st
		if err := ld.writePermanent(ctx, e, st.Backup, &next); err != nil {
			return nil, bootRefuse("%v", err)
		}
		next.Backup = ""
		if err := saveBootState(e, next); err != nil {
			return nil, status.Errorf(codes.Internal, "the old line is back, but the note could not be saved: %v", err)
		}
		return view(), nil
	}
	return nil, status.Error(codes.InvalidArgument, "the action must be stage, set_permanent, make_permanent, discard or restore_backup")
}

func validLine(line string) error {
	if strings.TrimSpace(line) == "" {
		return errors.New("the line would be empty")
	}
	if strings.ContainsAny(line, "\r\n") {
		return errors.New("the line would not be one line")
	}
	return nil
}

// trialArmed is called by the power code for a trial reboot: it gets the state ready and returns the command.
func armTrialReboot(ctx context.Context, e sysEnv) (argv []string, disarm func(), err error) {
	if st := loadPiCfgState(e); st.Staged {
		return piCfgArm(ctx, e)
	}
	bootMu.Lock()
	defer bootMu.Unlock()
	ld, why := detectBootLoader(e)
	if ld == nil {
		return nil, nil, fmt.Errorf("no supported boot loader: %s", why)
	}
	st := loadBootState(e)
	switch trialState(e, st) {
	case "staged", "not_applied":
	default:
		return nil, nil, fmt.Errorf("there is no staged kernel command line to try")
	}
	if ok, note := ld.oneTime(ctx, e); !ok {
		return nil, nil, fmt.Errorf("a one-time boot is no longer available: %s", note)
	}
	argv, err = ld.arm(ctx, e, &st)
	if err != nil {
		return nil, nil, err
	}
	st.Tried, st.BootIDBefore = true, bootIDNow(e)
	if err := saveBootState(e, st); err != nil {
		ld.disarm(ctx, e)
		return nil, nil, fmt.Errorf("could not save that a trial is under way: %w", err)
	}
	return argv, func() {
		bootMu.Lock()
		defer bootMu.Unlock()
		ld.disarm(ctx, e)
		s := loadBootState(e)
		s.Tried, s.BootIDBefore = false, ""
		_ = saveBootState(e, s)
	}, nil
}

// trialStaged says whether a trial reboot can be offered, for the power plan.
func trialStaged(ctx context.Context, e sysEnv) (bool, string) {
	if st := loadPiCfgState(e); st.Staged {
		return piCfgStaged(ctx, e)
	}
	ld, why := detectBootLoader(e)
	if ld == nil {
		return false, "no supported boot loader: " + why
	}
	switch trialState(e, loadBootState(e)) {
	case "staged", "not_applied":
		if ok, note := ld.oneTime(ctx, e); !ok {
			return false, "a one-time boot is not available: " + note
		}
		return true, ""
	case "waiting", "worked":
		return false, "a trial boot has already run; keep or discard it first"
	}
	return false, "there is no staged kernel command line to try"
}

// GetBootLine shows the kernel command line and what can be changed.
func (s *AgentService) GetBootLine(ctx context.Context, _ *pb.GetBootLineRequest) (*pb.BootLineView, error) {
	bootMu.Lock()
	defer bootMu.Unlock()
	return bootView(ctx, realSysEnv()), nil
}

// BootLineAction stages, keeps, discards or restores a change of the kernel command line.
func (s *AgentService) BootLineAction(ctx context.Context, req *pb.BootLineRequest) (*pb.BootLineView, error) {
	return bootAction(ctx, realSysEnv(), req)
}
