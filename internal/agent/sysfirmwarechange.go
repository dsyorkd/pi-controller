package agent

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// Firmware changes. The first is the release channel of a Raspberry Pi's bootloader: the
// one FIRMWARE_RELEASE_STATUS line in /etc/default/rpi-eeprom-update that says which bootloader builds
// rpi-eeprom-update offers. Nothing is staged or flashed from here: the line only changes what a later update
// would be. A change that is not confirmed is put back by the framework like any other file change.
//
// It can still lead to a flash later: on Raspberry Pi OS the rpi-eeprom-update service runs the updater by itself at
// boot, and with the latest channel the updater stages any newer bootloader it finds (the default channel skips an
// automatic upgrade once the bootloader is new enough, the latest one does not). The bootloader is then flashed
// at a restart nobody chose. So the plan says whether that service is enabled, the tick for latest says what it
// means, and a node that boots from the network is refused for latest, as it is for staging an update.
// Staging and cancelling a bootloader update are in sysfirmwarestage.go.

const (
	eepromDefaultsFile = "/etc/default/rpi-eeprom-update"
	eepromService      = "rpi-eeprom-update.service"
	maxEepromDefaults  = 64 << 10
)

// reEepromRelease is the active line that sets the channel, with or without quotes and a trailing comment.
var reEepromRelease = regexp.MustCompile(`^\s*FIRMWARE_RELEASE_STATUS\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s#"']*))\s*(?:#.*)?$`)

type firmwareChange struct{}

// cleanFirmware checks the request's shape: the one action and the two channels that are offered.
func cleanFirmware(c *pb.SystemChange) (channel string, err error) {
	if c.GetFirmwareAction() != fwActionChannel {
		return "", status.Error(codes.InvalidArgument, `the action must be "set_channel", "stage" or "cancel"`)
	}
	switch ch := c.GetFirmwareChannel(); ch {
	case "default", "latest":
		return ch, nil
	}
	return "", status.Error(codes.InvalidArgument, `the channel must be "default" or "latest"`)
}

// eepromChannelLine finds the channel in the file's text: its value, the index of its line, and whether there is
// exactly one such line. A file with the setting twice is not edited, because which one wins is the shell's order.
func eepromChannelLine(text string) (value string, idx int, only bool) {
	idx = -1
	n := 0
	for i, l := range strings.Split(text, "\n") {
		m := reEepromRelease.FindStringSubmatch(strings.TrimRight(l, "\r"))
		if m == nil {
			continue
		}
		n++
		idx = i
		value = m[1] + m[2] + m[3]
	}
	return value, idx, n == 1
}

func readEepromDefaults(e sysEnv) (string, error) {
	f, err := os.Open(e.fs.path(eepromDefaultsFile))
	if err != nil {
		return "", err
	}
	defer f.Close()
	b := make([]byte, maxEepromDefaults+1)
	n, err := f.Read(b)
	if err != nil && n == 0 {
		return "", err
	}
	if n > maxEepromDefaults {
		return "", fmt.Errorf("%s is larger than %d bytes", eepromDefaultsFile, maxEepromDefaults)
	}
	return string(b[:n]), nil
}

func (firmwareChange) plan(ctx context.Context, e sysEnv, c *pb.SystemChange) (*pb.SystemChangePlan, error) {
	switch c.GetFirmwareAction() {
	case fwActionStage:
		return planFirmwareStage(ctx, e, c)
	case fwActionCancel:
		return planFirmwareCancel(ctx, e, c)
	}
	ch, err := cleanFirmware(c)
	if err != nil {
		return nil, err
	}
	p := &pb.SystemChangePlan{Summary: "Set the bootloader release channel to " + ch}
	text, rerr := readEepromDefaults(e)
	cur, _, only := eepromChannelLine(text)
	p.Before, p.After = "release channel: "+cur, "release channel: "+ch
	switch {
	case !e.has(rpiEepromUpdate):
		p.Refused = "rpi-eeprom-update is not installed, so this node has no bootloader to choose a channel for"
	case rerr != nil:
		p.Refused = "the node's " + eepromDefaultsFile + " could not be read: " + rerr.Error()
	case !only:
		p.Refused = eepromDefaultsFile + " does not set FIRMWARE_RELEASE_STATUS exactly once, so it is not edited from here"
	case cur == ch:
		p.Refused = "the release channel is already " + ch
	}
	if netboot, why := detectNetboot(e.fs); netboot && ch == "latest" && p.Refused == "" {
		p.Refused = "this node boots from the network (" + why + "); a bootloader update that goes wrong could leave it unable to reach its boot server, so the latest channel is not offered here"
	}
	p.Steps = []string{"change the FIRMWARE_RELEASE_STATUS line in " + eepromDefaultsFile + " to \"" + ch + "\""}
	p.Warnings = []string{"This only chooses which bootloader builds an update would offer. Nothing is installed or flashed by this change, and the node is not restarted."}
	on, known := unitEnabled(ctx, e, eepromService)
	switch {
	case on || !known:
		state := "is enabled"
		if !known {
			state = "could not be checked, so it is assumed to be enabled"
		}
		p.Warnings = append(p.Warnings, "The "+eepromService+" service on this node "+state+". It looks for bootloader updates by itself when the node starts and stages any it finds, and the bootloader is then flashed at the next restart. Nobody has to choose that restart or that update.")
		if ch == "latest" {
			p.Warnings = append(p.Warnings, "With the latest channel the service stages every newer bootloader build, including ones that are less tested. A flash that goes wrong, or a power cut during one, can leave a board that does not start and needs another computer to recover.")
		}
	default:
		p.Warnings = append(p.Warnings, "The "+eepromService+" service is not enabled on this node, so no update is staged unless someone runs the updater.")
	}
	if ch == "latest" {
		p.Warnings = append(p.Warnings, "The latest channel can carry newer, less tested bootloaders than the default one.")
		p.NeedsAck = p.Refused == ""
		if p.NeedsAck && !c.GetAckRisk() {
			p.Warnings = append(p.Warnings, "Read the warning above and tick the box to go on.")
		}
	}
	return p, nil
}

func (firmwareChange) apply(ctx context.Context, e sysEnv, c *pb.SystemChange, s *stepper) error {
	switch c.GetFirmwareAction() {
	case fwActionStage:
		return applyFirmwareStage(ctx, e, c, s)
	case fwActionCancel:
		return applyFirmwareCancel(ctx, e, c, s)
	}
	ch, err := cleanFirmware(c)
	if err != nil {
		return err
	}
	pl, err := firmwareChange{}.plan(ctx, e, c)
	if err != nil {
		return err
	}
	if pl.Refused != "" {
		return fmt.Errorf("%s", pl.Refused)
	}
	if pl.NeedsAck && !c.GetAckRisk() {
		return status.Error(codes.FailedPrecondition, "this change has a warning; confirm that you have read it")
	}
	text, err := readEepromDefaults(e)
	if err != nil {
		return err
	}
	_, idx, only := eepromChannelLine(text)
	if !only {
		return fmt.Errorf("%s changed while the change was being made", eepromDefaultsFile)
	}
	lines := strings.Split(text, "\n")
	end := ""
	if strings.HasSuffix(lines[idx], "\r") {
		end = "\r"
	}
	lines[idx] = `FIRMWARE_RELEASE_STATUS="` + ch + `"` + end
	mode := os.FileMode(0o644)
	if fi, err := os.Stat(e.fs.path(eepromDefaultsFile)); err == nil {
		mode = fi.Mode().Perm()
	}
	return s.writeFile(eepromDefaultsFile, []byte(strings.Join(lines, "\n")), mode)
}

func (firmwareChange) verify(ctx context.Context, e sysEnv, c *pb.SystemChange) error {
	switch c.GetFirmwareAction() {
	case fwActionStage, fwActionCancel:
		return verifyFirmwareStaged(ctx, e, c)
	}
	ch, err := cleanFirmware(c)
	if err != nil {
		return err
	}
	text, err := readEepromDefaults(e)
	if err != nil {
		return err
	}
	cur, _, only := eepromChannelLine(text)
	if !only || cur != ch {
		return fmt.Errorf("%s does not set the release channel to %s", eepromDefaultsFile, ch)
	}
	return nil
}
