package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// Staging a Raspberry Pi bootloader update, and cancelling it. Staging only copies the update to the boot partition
// (rpi-eeprom-update -A bootloader with RPI_EEPROM_IMMEDIATE_UPDATE=0); the bootloader's own code flashes it during
// the next boot, and this program never restarts a node for it: the person does. Until then the staged files can be
// taken away again (rpi-eeprom-update -r). A flash cannot be undone from here, so the refusals are strict and the
// confirm box says so.
//
// What the tool does was read from its source (raspberrypi/rpi-eeprom, rpi-eeprom-update):
//   - On a Raspberry Pi 5 the tool flashes AT ONCE (flashrom or an A/B update) unless RPI_EEPROM_IMMEDIATE_UPDATE is 0.
//     It sources /etc/default/rpi-eeprom-update first, so that file can override the variable set here: a node whose
//     file sets it to anything but 0 is refused.
//   - -A bootloader limits the update to the bootloader; plain -a also stages the USB chip's firmware. Older packages
//     have no -A, and the node is then refused rather than given a wider update.
//   - A staged update is pieeprom.upd (and recovery.bin on a board that cannot self-update) in the boot partition,
//     which `rpi-eeprom-update -b` names. Its success text is "EEPROM updates pending".

const (
	fwActionChannel = "set_channel"
	fwActionStage   = "stage"
	fwActionCancel  = "cancel"
)

var (
	reEepromImmediate = regexp.MustCompile(`^\s*(?:export\s+)?RPI_EEPROM_IMMEDIATE_UPDATE\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s#"']*))\s*(?:#.*)?$`)
	reBootDir         = regexp.MustCompile(`^/[A-Za-z0-9_./-]{1,200}$`)
	stagedFiles       = []string{"pieeprom.upd", "recovery.bin"}
)

// eepromImmediateUpdate says whether the defaults file lets the updater flash at once: its last active
// RPI_EEPROM_IMMEDIATE_UPDATE line is not 0 (the shell's last assignment wins).
func eepromImmediateUpdate(text string) bool {
	val, set := "", false
	for _, l := range strings.Split(text, "\n") {
		if m := reEepromImmediate.FindStringSubmatch(strings.TrimRight(l, "\r")); m != nil {
			val, set = m[1]+m[2]+m[3], true
		}
	}
	return set && val != "0"
}

// eepromBootDirs are the places a staged update would be: the one the tool names, else where it looks by default.
func eepromBootDirs(ctx context.Context, e sysEnv) []string {
	out, err := e.run(ctx, rpiEepromUpdate, "-b")
	if err == nil {
		lines := strings.Split(strings.TrimSpace(string(out)), "\n")
		if dir := strings.TrimSpace(lines[len(lines)-1]); reBootDir.MatchString(dir) {
			return []string{dir}
		}
	}
	return []string{"/boot/firmware", "/boot"}
}

// stagedIn says whether a staged update file is in any of the folders.
func stagedIn(e sysEnv, dirs []string) bool {
	for _, dir := range dirs {
		for _, f := range stagedFiles {
			if pathExists(e.fs.path(dir + "/" + f)) {
				return true
			}
		}
	}
	return false
}

// eepromStaged says whether an update is waiting in the boot partition. It asks the tool where the boot folder is,
// so a change uses it; the page's read does not (see eepromStagedQuick).
func eepromStaged(ctx context.Context, e sysEnv) bool {
	return e.has(rpiEepromUpdate) && stagedIn(e, eepromBootDirs(ctx, e))
}

// eepromStagedQuick looks only in the two usual boot folders and starts no program, so reading a node's firmware
// stays as fast as before: a small board answers every page load with it.
func eepromStagedQuick(e sysEnv) bool {
	return e.has(rpiEepromUpdate) && stagedIn(e, []string{"/boot/firmware", "/boot"})
}

func noFirmwareChannel(c *pb.SystemChange) error {
	if c.GetFirmwareChannel() != "" {
		return status.Error(codes.InvalidArgument, "a bootloader update is staged or cancelled without a release channel")
	}
	return nil
}

func stageToolRefusal(bl *pb.PiBootloader) string {
	switch {
	case !bl.GetInstalled():
		return "rpi-eeprom-update is not installed, so this node has no bootloader that can be updated from here"
	case !bl.GetKnown():
		return "the bootloader's status could not be read (a Raspberry Pi 3 or older has no bootloader in EEPROM): " + bl.GetDetail()
	case bl.GetFrozen():
		return "the bootloader is frozen (FREEZE_VERSION), so it is not updated"
	case bl.GetStaged():
		return "an update is already staged: cancel it, or restart the node to flash it, before staging another"
	}
	return ""
}

func stageVersionRefusal(bl *pb.PiBootloader) string {
	switch {
	case !bl.GetUpdateAvailable():
		return "the bootloader is up to date for the " + bl.GetRelease() + " release channel, so there is nothing to stage"
	case bl.GetCurrentEpoch() > 0 && bl.GetLatestEpoch() > 0 && bl.GetLatestEpoch() <= bl.GetCurrentEpoch():
		return "the update on offer is not newer than the bootloader that is installed, and going back to an older one is not offered"
	}
	return ""
}

// stagePowerRefusal refuses on a supply that has dipped, or that could not be checked: the likeliest way to a bad flash.
func stagePowerRefusal(ctx context.Context, e sysEnv) string {
	var r pb.GetFirmwareResponse
	firmwareThrottle(ctx, e, &r)
	switch {
	case !r.GetThrottleKnown():
		return "the power supply could not be checked (vcgencmd did not answer), and a weak supply is the likeliest way to a bad flash"
	case r.GetUnderVoltageNow() || r.GetUnderVoltageSeen():
		return "this node has reported under-voltage since it started: fix its power supply and restart it before a bootloader update is staged"
	}
	return ""
}

func stageBootRefusal(e sysEnv) string {
	if netboot, why := detectNetboot(e.fs); netboot {
		return "this node boots from the network (" + why + "); a bootloader update that goes wrong could leave it unable to reach its boot server, so it is not staged here"
	}
	if loadPiCfgState(e).Staged {
		return "a boot line or config.txt change is staged and waiting: only one staged change is allowed at a time, so finish or discard it first"
	}
	return ""
}

// stageUpdaterRefusal checks the updater itself: it must not be set to flash at once, and must be able to stay
// within the bootloader.
func stageUpdaterRefusal(ctx context.Context, e sysEnv) string {
	text, err := readEepromDefaults(e)
	switch {
	case err != nil && !errors.Is(err, os.ErrNotExist):
		return "the node's " + eepromDefaultsFile + " could not be read: " + err.Error()
	case eepromImmediateUpdate(text):
		return eepromDefaultsFile + " lets the updater flash at once (RPI_EEPROM_IMMEDIATE_UPDATE is not 0), so the update could not be left for the next boot"
	}
	out, _ := e.run(ctx, rpiEepromUpdate, "-h")
	if !strings.Contains(string(out), "-A") {
		return "this version of rpi-eeprom-update cannot be limited to the bootloader (it has no -A option); update the rpi-eeprom package first"
	}
	return ""
}

func stageRefusal(ctx context.Context, e sysEnv, bl *pb.PiBootloader) string {
	for _, check := range []func() string{
		func() string { return stageToolRefusal(bl) },
		func() string { return stageVersionRefusal(bl) },
		func() string { return stagePowerRefusal(ctx, e) },
		func() string { return stageBootRefusal(e) },
		func() string { return stageUpdaterRefusal(ctx, e) },
	} {
		if why := check(); why != "" {
			return why
		}
	}
	return ""
}

func planFirmwareStage(ctx context.Context, e sysEnv, c *pb.SystemChange) (*pb.SystemChangePlan, error) {
	if err := noFirmwareChannel(c); err != nil {
		return nil, err
	}
	bl := collectPiBootloader(ctx, e)
	p := &pb.SystemChangePlan{
		Summary: "Stage a bootloader update; it is flashed at the next boot",
		Before:  "bootloader: " + bl.GetCurrent(),
		After:   "bootloader update staged: " + bl.GetLatest() + " (flashed at the next boot)",
		Steps:   []string{"copy the " + bl.GetRelease() + " release's bootloader update to the boot partition (rpi-eeprom-update -A bootloader, with RPI_EEPROM_IMMEDIATE_UPDATE=0)"},
		Refused: stageRefusal(ctx, e, bl),
	}
	p.Warnings = []string{
		"Nothing is flashed now and the node is not restarted. The update is flashed by the firmware during the next boot, whenever that is, including a restart nobody planned. After that it cannot be undone from here.",
		"Do not cut the power while the node boots after this. A flash that fails or loses power can leave a board that does not start, and recovering it needs another computer and a bootloader recovery SD card made with Raspberry Pi Imager.",
		"Until the node is restarted the staged update can be cancelled from this page.",
	}
	if bl.GetRelease() == "latest" {
		p.Warnings = append(p.Warnings, "This update comes from the latest release channel, which can carry newer, less tested bootloaders.")
	}
	p.NeedsAck = p.Refused == ""
	if p.NeedsAck && !c.GetAckRisk() {
		p.Warnings = append(p.Warnings, "Read the warnings above and tick the box to go on.")
	}
	return p, nil
}

func applyFirmwareStage(ctx context.Context, e sysEnv, c *pb.SystemChange, s *stepper) error {
	pl, err := planFirmwareStage(ctx, e, c)
	if err != nil {
		return err
	}
	if pl.Refused != "" {
		return errors.New(pl.Refused)
	}
	if pl.NeedsAck && !c.GetAckRisk() {
		return status.Error(codes.FailedPrecondition, "this change has a warning; confirm that you have read it")
	}
	s.record([]string{rpiEepromUpdate, "-r"}) // taken away again if the change is not kept
	out, err := e.run(ctx, "env", "RPI_EEPROM_IMMEDIATE_UPDATE=0", rpiEepromUpdate, "-A", "bootloader")
	text := string(out)
	switch {
	case strings.Contains(text, "UPDATE SUCCESSFUL"):
		return errors.New("rpi-eeprom-update flashed the bootloader at once instead of staging it; the node should be checked and restarted by hand")
	case err != nil:
		return fmt.Errorf("rpi-eeprom-update: %w %s", err, firstLine(text, nil))
	case !strings.Contains(text, "EEPROM updates pending"):
		return fmt.Errorf("rpi-eeprom-update did not say that the update is pending: %s", firstLine(text, nil))
	case !eepromStaged(ctx, e):
		return errors.New("rpi-eeprom-update said the update is pending, but no update file is in the boot partition")
	}
	return nil
}

func planFirmwareCancel(ctx context.Context, e sysEnv, c *pb.SystemChange) (*pb.SystemChangePlan, error) {
	if err := noFirmwareChannel(c); err != nil {
		return nil, err
	}
	p := &pb.SystemChangePlan{
		Summary:  "Cancel the staged bootloader update",
		Before:   "a bootloader update is staged",
		After:    "no bootloader update is staged",
		Steps:    []string{"remove the staged update files from the boot partition (rpi-eeprom-update -r)"},
		Warnings: []string{"The bootloader stays as it is. A newer one can be staged again later."},
	}
	switch {
	case !e.has(rpiEepromUpdate):
		p.Refused = "rpi-eeprom-update is not installed"
	case !eepromStaged(ctx, e):
		p.Refused = "no bootloader update is staged"
	}
	return p, nil
}

func applyFirmwareCancel(ctx context.Context, e sysEnv, c *pb.SystemChange, s *stepper) error {
	pl, err := planFirmwareCancel(ctx, e, c)
	if err != nil {
		return err
	}
	if pl.Refused != "" {
		return errors.New(pl.Refused)
	}
	return s.run(ctx, nil, rpiEepromUpdate, "-r")
}

func verifyFirmwareStaged(ctx context.Context, e sysEnv, c *pb.SystemChange) error {
	want := c.GetFirmwareAction() == fwActionStage
	switch got := eepromStaged(ctx, e); {
	case got == want:
		return nil
	case want:
		return errors.New("no update file is in the boot partition")
	}
	return errors.New("an update file is still in the boot partition")
}
