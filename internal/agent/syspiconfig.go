package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// A Raspberry Pi keeps its hardware settings (I2C, SPI, serial, audio, 1-wire) in config.txt on the boot partition.
// This file changes only the lines of a short list of settings, tries the change with the firmware's one-time boot
// (tryboot.txt is read instead of config.txt for one boot, and the firmware clears the flag itself), and writes
// config.txt only after the node has come back from such a boot. Where there is no one-time boot, a change is made
// at once, after an explicit yes.

const piConfigStateFile = "/var/lib/pi-agent/piconfig.json"

type piCfgState struct {
	Staged       bool   `json:"staged,omitempty"`
	Setting      string `json:"setting,omitempty"`
	Value        string `json:"value,omitempty"`
	BaseText     string `json:"base_text,omitempty"`   // config.txt as it was when the change was staged
	StagedText   string `json:"staged_text,omitempty"` // and as it would be after
	Tried        bool   `json:"tried,omitempty"`
	BootIDBefore string `json:"boot_id_before,omitempty"`
	Backup       bool   `json:"backup,omitempty"`
}

func loadPiCfgState(e sysEnv) piCfgState {
	var st piCfgState
	if b, err := os.ReadFile(e.fs.path(piConfigStateFile)); err == nil {
		_ = json.Unmarshal(b, &st)
	}
	return st
}

func savePiCfgState(e sysEnv, st piCfgState) error {
	if !st.Staged && !st.Backup {
		if err := os.Remove(e.fs.path(piConfigStateFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	b, _ := json.Marshal(st)
	return atomicWrite(e.fs.path(piConfigStateFile), b, 0o600)
}

// piCfgSetting is one setting on the list: the lines that carry it, what turns it on, and what is known about it.
type piCfgSetting struct {
	id, desc, risk string
	extra          bool           // needs the person's yes even where a one-time boot is there
	match          *regexp.Regexp // the line that carries a setting that has a line of its own
	on, off        string         // the line that turns it on and off; off "" means the line is taken away
	params         []string       // a dtparam parameter (and its aliases): one name in a line that may hold several
	probe          func(e sysEnv) string
}

func exists(e sysEnv, rel string) bool { _, err := os.Stat(e.fs.path(rel)); return err == nil }

var piCfgSettings = []piCfgSetting{
	{id: "i2c", desc: "The I2C bus on the GPIO header (sensors, displays, real-time clocks).", params: []string{"i2c_arm", "i2c", "i2c1"},
		probe: func(e sysEnv) string {
			return yesNo(exists(e, "/dev/i2c-1") || exists(e, "/sys/class/i2c-adapter/i2c-1"))
		}},
	{id: "spi", desc: "The SPI bus on the GPIO header (displays, radios, converters).", params: []string{"spi"},
		probe: func(e sysEnv) string { return yesNo(exists(e, "/dev/spidev0.0") || exists(e, "/sys/bus/spi/devices")) }},
	{id: "one_wire", desc: "The 1-wire bus on GPIO 4 (temperature probes).", match: regexp.MustCompile(`(?i)^dtoverlay=w1-gpio(,|$)`), on: "dtoverlay=w1-gpio",
		probe: func(e sysEnv) string { return yesNo(exists(e, "/sys/bus/w1/devices")) }},
	{id: "audio", desc: "The Pi's built-in audio output.", params: []string{"audio"},
		probe: func(e sysEnv) string { return yesNo(exists(e, "/proc/asound/cards")) }},
	{id: "uart", desc: "The serial port on the GPIO header.", risk: "On a Pi 3 or 4 this also moves Bluetooth to a slower port or turns the serial login console on or off, which can cut off anything connected to that port.", extra: true,
		match: regexp.MustCompile(`(?i)^enable_uart=`), on: "enable_uart=1", off: "enable_uart=0",
		probe: func(e sysEnv) string { return yesNo(exists(e, "/dev/serial0") || exists(e, "/dev/ttyAMA0")) }},
}

func findPiCfgSetting(id string) *piCfgSetting {
	for i := range piCfgSettings {
		if piCfgSettings[i].id == id {
			return &piCfgSettings[i]
		}
	}
	return nil
}

var (
	reCfgSection = regexp.MustCompile(`^\s*\[([^\]]*)\]\s*$`)
	reCfgInclude = regexp.MustCompile(`(?mi)^\s*include\s`)
)

// cfgScan walks config.txt. A line is "global" when it is before any section, or in [all]; a section for certain
// models or conditions makes the lines under it conditional.
type cfgLine struct {
	n      int
	global bool
	text   string
}

func cfgScan(text string) []cfgLine {
	var out []cfgLine
	global := true
	for i, l := range strings.Split(text, "\n") {
		if m := reCfgSection.FindStringSubmatch(l); m != nil {
			global = strings.EqualFold(strings.TrimSpace(m[1]), "all")
			continue
		}
		out = append(out, cfgLine{n: i, global: global, text: strings.TrimSpace(l)})
	}
	return out
}

// A dtparam line may hold several parameters, "dtparam=i2c_arm=on,i2c_arm_baudrate=400000". A setting that is one
// of them is read and changed on its own, and every other parameter in the line is kept as it was.
func dtparamParts(t string) ([]string, bool) {
	if len(t) < 8 || !strings.EqualFold(t[:8], "dtparam=") {
		return nil, false
	}
	return strings.Split(t[8:], ","), true
}

func partName(p string) string {
	n, _, _ := strings.Cut(p, "=")
	return strings.ToLower(strings.TrimSpace(n))
}

func (s *piCfgSetting) isParam(p string) bool {
	n := partName(p)
	for _, w := range s.params {
		if n == w {
			return true
		}
	}
	return false
}

// carries says whether a line is one of this setting's lines, and whether it is only part of the line.
func (s *piCfgSetting) carries(t string) bool {
	if strings.HasPrefix(t, "#") {
		return false
	}
	if len(s.params) > 0 {
		parts, ok := dtparamParts(t)
		if !ok {
			return false
		}
		for _, p := range parts {
			if s.isParam(p) {
				return true
			}
		}
		return false
	}
	return s.match.MatchString(t)
}

// cfgState says what the file says about one setting: on, off, or conditional.
func cfgState(text string, s *piCfgSetting) string {
	state := "off"
	for _, l := range cfgScan(text) {
		if !s.carries(l.text) {
			continue
		}
		if !l.global {
			return "conditional"
		}
		if len(s.params) == 0 {
			state = cfgLineState(l.text)
			continue
		}
		parts, _ := dtparamParts(l.text)
		for _, p := range parts {
			if s.isParam(p) {
				state = cfgValueState(p)
			}
		}
	}
	return state
}

// cfgValueState reads one parameter: with no value it is on, and a value says on or off.
func cfgValueState(p string) string {
	_, v, has := strings.Cut(p, "=")
	if !has {
		return "on"
	}
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "off", "no", "false", "0":
		return "off"
	}
	return "on"
}

// cfgLineState reads a setting that has a line of its own: an overlay is on, and a value says on or off.
func cfgLineState(line string) string {
	if strings.HasPrefix(strings.ToLower(line), "dtoverlay=") {
		return "on"
	}
	_, v, _ := strings.Cut(line, "=")
	return cfgValueState("x=" + v)
}

// lineEnd is the carriage return a line carries when the file ends its lines with CR LF. A line that is
// rewritten keeps its own ending, so a file with mixed endings stays as mixed as it was.
func lineEnd(l string) string {
	if strings.HasSuffix(l, "\r") {
		return "\r"
	}
	return ""
}

// cfgSet returns the text with one setting turned on or off, touching only that setting's own part of a line.
func cfgSet(text string, s *piCfgSetting, on bool) (string, error) {
	want := s.on
	if !on {
		want = s.off
	}
	val := map[bool]string{true: "on", false: "off"}[on]
	lines := strings.Split(text, "\n")
	var out []string
	placed := false
	global := true
	for _, l := range lines {
		if m := reCfgSection.FindStringSubmatch(l); m != nil {
			global = strings.EqualFold(strings.TrimSpace(m[1]), "all")
			out = append(out, l)
			continue
		}
		t := strings.TrimSpace(l)
		if !s.carries(t) {
			out = append(out, l)
			continue
		}
		if !global {
			return "", fmt.Errorf("%s is also set in a section of config.txt for certain models or conditions, which is not changed from here", s.id)
		}
		if len(s.params) == 0 {
			if !placed && want != "" {
				out = append(out, want+lineEnd(l))
				placed = true
			} // later copies and a setting that is taken away disappear
			continue
		}
		parts, _ := dtparamParts(t)
		var keep []string
		for _, p := range parts {
			switch {
			case !s.isParam(p):
				keep = append(keep, p)
			case !placed:
				keep = append(keep, strings.TrimSpace(strings.SplitN(p, "=", 2)[0])+"="+val)
				placed = true
			} // a second copy of the same parameter disappears
		}
		if len(keep) > 0 {
			out = append(out, "dtparam="+strings.Join(keep, ",")+lineEnd(l))
		}
	}
	if len(s.params) > 0 && !placed {
		want = "dtparam=" + s.params[0] + "=" + val
	}
	if !placed && want != "" {
		for len(out) > 0 && strings.TrimSpace(out[len(out)-1]) == "" {
			out = out[:len(out)-1]
		}
		// A new line ends the way the line before it does.
		eol := ""
		if len(out) > 0 {
			eol = lineEnd(out[len(out)-1])
		}
		// New lines belong to every model: if the file ends inside a section for certain ones, say [all] first.
		last := "all"
		for _, l := range out {
			if m := reCfgSection.FindStringSubmatch(l); m != nil {
				last = strings.TrimSpace(m[1])
			}
		}
		if !strings.EqualFold(last, "all") {
			out = append(out, "[all]"+eol)
		}
		out = append(out, want+eol, "")
	}
	return strings.Join(out, "\n"), nil
}

func lineDiff(before, after string) []string {
	count := func(s string) map[string]int {
		m := map[string]int{}
		for _, l := range strings.Split(s, "\n") {
			m[l]++
		}
		return m
	}
	b, a := count(before), count(after)
	var d []string
	for _, l := range strings.Split(before, "\n") {
		if strings.TrimSpace(l) != "" && a[l] < b[l] {
			d = append(d, "- "+strings.TrimRight(l, "\r"))
			b[l]--
		}
	}
	for _, l := range strings.Split(after, "\n") {
		if strings.TrimSpace(l) != "" && b[l] < a[l] {
			d = append(d, "+ "+strings.TrimRight(l, "\r"))
			a[l]--
		}
	}
	return d
}

// ---- reading the node ----

type piCfgNode struct {
	p      *piBoot
	text   string
	reason string // why nothing is changed
}

func piCfgDetect(e sysEnv) piCfgNode {
	if b, err := os.ReadFile(e.fs.path("/proc/device-tree/model")); err != nil || !strings.Contains(string(b), "Raspberry Pi") {
		return piCfgNode{reason: "This node is not a Raspberry Pi, so it has no config.txt."}
	}
	if netboot, w := detectNetboot(e.fs); netboot {
		return piCfgNode{reason: "This node starts over the network (" + w + "), so its config.txt is not a file on this node."}
	}
	for _, d := range []string{"/boot/firmware", "/boot"} {
		p := &piBoot{dir: d}
		fi, err := os.Lstat(p.at(e, "config.txt"))
		if err != nil {
			continue
		}
		if !fi.Mode().IsRegular() {
			return piCfgNode{reason: d + "/config.txt is a link, so it is not edited."}
		}
		b, err := os.ReadFile(p.at(e, "config.txt"))
		if err != nil {
			return piCfgNode{reason: "config.txt could not be read: " + err.Error()}
		}
		if reCfgInclude.Match(b) {
			return piCfgNode{p: p, text: string(b), reason: "config.txt includes other files, which are not read here, so a setting could be set again in them and it is not changed from this page."}
		}
		return piCfgNode{p: p, text: string(b)}
	}
	return piCfgNode{reason: "No config.txt was found on this Raspberry Pi."}
}

func tryBootFlagSet(e sysEnv) bool {
	b, err := os.ReadFile(e.fs.path("/proc/device-tree/chosen/bootloader/tryboot"))
	if err != nil || len(b) == 0 {
		return false
	}
	var v uint64
	for _, c := range b {
		v = v<<8 | uint64(c)
	}
	return v == 1
}

func piCfgTrialState(e sysEnv, st piCfgState) string {
	switch {
	case st.Staged && !st.Tried:
		return "staged"
	case st.Staged && bootIDNow(e) == st.BootIDBefore:
		return "waiting"
	case st.Staged && tryBootFlagSet(e):
		return "worked"
	case st.Staged:
		return "not_applied"
	case st.Backup:
		return "changed"
	}
	return "none"
}

func piCfgView(ctx context.Context, e sysEnv) *pb.PiConfigView {
	n := piCfgDetect(e)
	v := &pb.PiConfigView{}
	if n.p == nil {
		v.Unsupported = n.reason
		return v
	}
	v.Path = filepath.Join(n.p.dir, "config.txt")
	v.Supported = n.reason == ""
	v.Unsupported = n.reason
	st := loadPiCfgState(e)
	v.State = piCfgTrialState(e, st)
	v.StagedSetting, v.StagedValue = st.Setting, st.Value
	if st.Staged {
		v.Diff = lineDiff(st.BaseText, st.StagedText)
	}
	v.BackupExists = st.Backup
	if st.Backup {
		v.RestoreHelp = "If the node does not start: take out its SD card or disk, open the boot partition on another computer and copy config.txt.pictl-backup over config.txt."
	}
	v.OneTime, v.OneTimeNote = n.p.oneTime(ctx, e)
	for i := range piCfgSettings {
		s := &piCfgSettings[i]
		ps := &pb.PiConfigSetting{Id: s.id, Description: s.desc, Risk: s.risk, File: cfgState(n.text, s), Running: s.probe(e)}
		if ps.File == "conditional" {
			ps.Note = "It is also set in a section of config.txt for certain models or conditions, so it is not changed from here."
		}
		v.Settings = append(v.Settings, ps)
	}
	if st.Staged && v.State == "staged" {
		v.Warnings = append(v.Warnings, trialHangWarning())
	}
	return v
}

func piCfgRefuse(format string, a ...any) error {
	return status.Errorf(codes.FailedPrecondition, format, a...)
}

func piCfgAction(ctx context.Context, e sysEnv, req *pb.PiConfigRequest) (*pb.PiConfigView, error) {
	bootMu.Lock()
	defer bootMu.Unlock()
	n := piCfgDetect(e)
	if n.p == nil || n.reason != "" {
		return nil, piCfgRefuse("config.txt is not changed here: %s", n.reason)
	}
	st := loadPiCfgState(e)
	state := piCfgTrialState(e, st)
	view := func() *pb.PiConfigView { return piCfgView(ctx, e) }
	oneTime, otNote := n.p.oneTime(ctx, e)

	switch req.GetAction() {
	case "stage", "set_permanent":
		s := findPiCfgSetting(req.GetSetting())
		if s == nil {
			return nil, status.Error(codes.InvalidArgument, "that is not one of the settings on the list")
		}
		var on bool
		switch req.GetValue() {
		case "on":
			on = true
		case "off":
		default:
			return nil, status.Error(codes.InvalidArgument, "the value must be on or off")
		}
		if s.extra && !req.GetAckRisk() {
			return nil, piCfgRefuse("%s: %s Say that you have read this to go on.", s.id, s.risk)
		}
		if state == "waiting" || state == "worked" {
			return nil, piCfgRefuse("a trial boot is under way; keep or discard it before changing another setting")
		}
		if bs := loadBootState(e); bs.Staged {
			return nil, piCfgRefuse("a kernel command line change is staged; keep or discard it first, because only one change can be tried at a time")
		}
		if eepromStaged(ctx, e) {
			return nil, piCfgRefuse("a bootloader update is staged and waits for the next boot; cancel it first, because only one staged change is allowed at a time")
		}
		base := n.text
		if cur := cfgState(base, s); cur == "conditional" {
			return nil, piCfgRefuse("%s is also set in a section of config.txt for certain models or conditions, so it is not changed from here", s.id)
		} else if cur == req.GetValue() {
			return nil, piCfgRefuse("%s is already %s in config.txt", s.id, req.GetValue())
		}
		after, err := cfgSet(base, s, on)
		if err != nil {
			return nil, piCfgRefuse("%v", err)
		}
		if after == base {
			return nil, piCfgRefuse("config.txt already says that")
		}
		permanent := req.GetAction() == "set_permanent"
		if permanent && oneTime {
			return nil, piCfgRefuse("a one-time boot is available here, so the change is staged and tried first instead of being made for good")
		}
		if !permanent && !oneTime {
			return nil, piCfgRefuse("no one-time boot is available here: %s", otNote)
		}
		if permanent && !req.GetAckRisk() {
			return nil, piCfgRefuse("this node cannot try a change once first. If the new setting stops it from starting, config.txt has to be repaired by hand. Say that you accept this to go on.")
		}
		out := view()
		out.Diff = lineDiff(base, after)
		if req.GetDryRun() {
			if oneTime {
				out.Warnings = append(out.Warnings, trialHangWarning())
			}
			return out, nil
		}
		if permanent {
			if err := piCfgWritePermanent(e, n, after); err != nil {
				return nil, piCfgRefuse("%v", err)
			}
			if err := savePiCfgState(e, piCfgState{Backup: true}); err != nil {
				return nil, status.Errorf(codes.Internal, "config.txt was changed but the backup note could not be saved: %v", err)
			}
			return view(), nil
		}
		next := piCfgState{Staged: true, Setting: s.id, Value: req.GetValue(), BaseText: base, StagedText: after, Backup: st.Backup}
		if err := savePiCfgState(e, next); err != nil {
			return nil, status.Errorf(codes.Internal, "could not save what was staged: %v", err)
		}
		return view(), nil

	case "make_permanent":
		if state != "worked" {
			return nil, piCfgRefuse("the new setting is kept only after a trial boot that has run with it; the state now is %q", state)
		}
		if n.text != st.BaseText {
			return nil, piCfgRefuse("config.txt changed after the change was staged, so the staged text is not written over it. Discard the staged change and stage it again")
		}
		if err := piCfgWritePermanent(e, n, st.StagedText); err != nil {
			return nil, piCfgRefuse("%v", err)
		}
		clearErr := piCfgClear(e, n.p)
		if err := savePiCfgState(e, piCfgState{Backup: true}); err != nil {
			return nil, status.Errorf(codes.Internal, "the setting was kept but the note could not be saved: %v", err)
		}
		if clearErr != nil {
			return nil, status.Errorf(codes.Internal, "the setting was kept, but the trial file was not removed: %v", clearErr)
		}
		return view(), nil

	case "discard":
		clearErr := piCfgClear(e, n.p)
		if err := savePiCfgState(e, piCfgState{Backup: st.Backup}); err != nil {
			return nil, status.Errorf(codes.Internal, "could not save: %v", err)
		}
		if clearErr != nil {
			return nil, status.Errorf(codes.Internal, "the staged change was dropped, but its trial file was not removed: %v", clearErr)
		}
		return view(), nil
	}
	return nil, status.Error(codes.InvalidArgument, "the action must be stage, set_permanent, make_permanent or discard")
}

// piCfgWritePermanent writes config.txt, keeping the first copy as config.txt.pictl-backup.
func piCfgWritePermanent(e sysEnv, n piCfgNode, text string) error {
	if _, err := os.Stat(n.p.at(e, "config.txt.pictl-backup")); err != nil {
		if err := atomicWrite(n.p.at(e, "config.txt.pictl-backup"), []byte(n.text), 0o644); err != nil {
			return fmt.Errorf("could not keep a backup, so nothing was changed: %w", err)
		}
	}
	mode := os.FileMode(0o644)
	if fi, err := os.Stat(n.p.at(e, "config.txt")); err == nil {
		mode = fi.Mode().Perm()
	}
	return atomicWrite(n.p.at(e, "config.txt"), []byte(text), mode)
}

func piCfgClear(e sysEnv, p *piBoot) error {
	if _, ours, _ := ownFile(p.at(e, "tryboot.txt")); ours {
		if err := os.Remove(p.at(e, "tryboot.txt")); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// piCfgArm writes tryboot.txt, which the firmware reads instead of config.txt on the next tryboot, and says
// how to restart into it.
func piCfgArm(ctx context.Context, e sysEnv) (argv []string, disarm func(), err error) {
	bootMu.Lock()
	defer bootMu.Unlock()
	n := piCfgDetect(e)
	if n.p == nil || n.reason != "" {
		return nil, nil, fmt.Errorf("config.txt is not changed here: %s", n.reason)
	}
	st := loadPiCfgState(e)
	switch piCfgTrialState(e, st) {
	case "staged", "not_applied":
	default:
		return nil, nil, fmt.Errorf("there is no staged config.txt change to try")
	}
	if ok, note := n.p.oneTime(ctx, e); !ok {
		return nil, nil, fmt.Errorf("a one-time boot is no longer available: %s", note)
	}
	if n.text != st.BaseText {
		return nil, nil, fmt.Errorf("config.txt changed after the change was staged; discard it and stage it again")
	}
	body := bootMark + " A copy of config.txt with one setting changed, for one trial boot; it is deleted afterwards.\n" + st.StagedText
	if !strings.HasSuffix(body, "\n") {
		body += "\n"
	}
	if exists, ours, err := ownFile(n.p.at(e, "tryboot.txt")); err != nil || (exists && !ours) {
		return nil, nil, fmt.Errorf("%s/tryboot.txt is there and is not ours, so it is not replaced", n.p.dir)
	}
	if err := atomicWrite(n.p.at(e, "tryboot.txt"), []byte(body), 0o644); err != nil {
		return nil, nil, err
	}
	st.Tried, st.BootIDBefore = true, bootIDNow(e)
	if err := savePiCfgState(e, st); err != nil {
		_ = piCfgClear(e, n.p)
		return nil, nil, fmt.Errorf("could not save that a trial is under way: %w", err)
	}
	return []string{systemctl, "reboot", "0 tryboot"}, func() {
		bootMu.Lock()
		defer bootMu.Unlock()
		_ = piCfgClear(e, n.p)
		s := loadPiCfgState(e)
		s.Tried, s.BootIDBefore = false, ""
		_ = savePiCfgState(e, s)
	}, nil
}

// piCfgStaged says whether a staged config.txt change can be tried now, for the power plan.
func piCfgStaged(ctx context.Context, e sysEnv) (staged bool, why string) {
	st := loadPiCfgState(e)
	switch piCfgTrialState(e, st) {
	case "staged", "not_applied":
		n := piCfgDetect(e)
		if n.p == nil || n.reason != "" {
			return false, "config.txt is not changed here: " + n.reason
		}
		if ok, note := n.p.oneTime(ctx, e); !ok {
			return false, "a one-time boot is not available: " + note
		}
		return true, ""
	case "waiting", "worked":
		return false, "a trial boot has already run; keep or discard it first"
	}
	return false, ""
}

// GetPiConfig reports the hardware settings in config.txt.
func (s *AgentService) GetPiConfig(ctx context.Context, _ *pb.GetPiConfigRequest) (*pb.PiConfigView, error) {
	bootMu.Lock()
	defer bootMu.Unlock()
	return piCfgView(ctx, realSysEnv()), nil
}

// PiConfigAction stages, keeps or discards a change of config.txt.
func (s *AgentService) PiConfigAction(ctx context.Context, req *pb.PiConfigRequest) (*pb.PiConfigView, error) {
	return piCfgAction(ctx, realSysEnv(), req)
}
