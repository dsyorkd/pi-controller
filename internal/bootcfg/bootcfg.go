// Package bootcfg prepares a Raspberry Pi OS SD card so the Pi joins a control
// plane on its first boot, with no keyboard or shell.
//
// Raspberry Pi OS (Trixie and later) runs cloud-init on first boot, reading
// user-data from the boot partition. Apply writes a join file and a small runner
// script there and adds a runcmd entry to user-data that starts the runner.
package bootcfg

import (
	_ "embed" // for the runner script
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/dsyorkd/pi-controller/internal/enroll"
)

// Runner is the first-boot script written next to the join file.
//
//go:embed pi-join.sh
var Runner []byte

const (
	// ConfName and RunnerName are the files placed on the boot partition.
	ConfName   = "pi-join.conf"
	RunnerName = "pi-join.sh"
	userData   = "user-data"
	// BootMount is where the boot partition appears on the running Pi.
	BootMount = "/boot/firmware"
)

var (
	tokenPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{8,200}$`)
	namePattern  = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]{0,61}[A-Za-z0-9])?$`)
	pinPattern   = regexp.MustCompile(`^sha256//[A-Za-z0-9+/]{43}=$`)
)

// Config is what the Pi needs to join.
type Config struct {
	Server   string // control plane base URL
	Token    string // join token
	Pin      string // optional public key pin for a self-signed certificate
	Name     string // optional node name
	Insecure bool   // allow an http:// server
}

// Validate checks every value, since they end up in a root shell script's
// arguments. The server is normalized in place.
func (c *Config) Validate() error {
	server, err := enroll.ServerURL(c.Server)
	if err != nil {
		return err
	}
	c.Server = server
	if !tokenPattern.MatchString(c.Token) {
		return errors.New("the join token is not in the expected format")
	}
	if c.Pin != "" && !pinPattern.MatchString(c.Pin) {
		return errors.New("pin must look like sha256//<base64 key hash>")
	}
	if c.Name != "" && !namePattern.MatchString(c.Name) {
		return errors.New("name may only contain letters, digits, dots and hyphens")
	}
	if strings.HasPrefix(server, "http://") && !c.Insecure {
		return errors.New("refusing a plain http control plane without insecure=true; the token and binary would cross the network unprotected")
	}
	return nil
}

// ConfFile returns the contents of pi-join.conf.
func (c *Config) ConfFile() (string, error) {
	if err := c.Validate(); err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString("# Read once on first boot by pi-join.sh, then deleted. Holds a single-use join token.\n")
	fmt.Fprintf(&b, "server=%s\ntoken=%s\n", c.Server, c.Token)
	if c.Pin != "" {
		fmt.Fprintf(&b, "pin=%s\n", c.Pin)
	}
	if c.Name != "" {
		fmt.Fprintf(&b, "name=%s\n", c.Name)
	}
	if c.Insecure {
		b.WriteString("insecure=true\n")
	}
	return b.String(), nil
}

// runCmdEntry is the cloud-init runcmd item that starts the runner.
var runCmdEntry = []string{"sh", BootMount + "/" + RunnerName}

// AddRunCmd returns user-data with the runner added to runcmd. It is a no-op
// when the entry is already there. user-data must be a #cloud-config document.
func AddRunCmd(data []byte) ([]byte, error) {
	if !strings.HasPrefix(strings.TrimSpace(string(data)), "#cloud-config") {
		return nil, errors.New("user-data does not start with #cloud-config")
	}
	var doc map[string]any
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("parse user-data: %w", err)
	}
	if doc == nil {
		doc = map[string]any{}
	}
	var cmds []any
	if existing, ok := doc["runcmd"]; ok {
		if cmds, ok = existing.([]any); !ok {
			return nil, errors.New("user-data has a runcmd that is not a list")
		}
	}
	for _, c := range cmds {
		if strings.Contains(fmt.Sprint(c), RunnerName) {
			return data, nil
		}
	}
	// Edit text when there is no runcmd yet, so the file's comments survive.
	if _, ok := doc["runcmd"]; !ok {
		out := strings.TrimRight(string(data), "\n")
		return []byte(out + "\n\n# Joins the Pi to the control plane (pi boot-config).\nruncmd:\n  - [sh, " + runCmdEntry[1] + "]\n"), nil
	}
	doc["runcmd"] = append(cmds, runCmdEntry)
	out, err := yaml.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("write user-data: %w", err)
	}
	return append([]byte("#cloud-config\n"), out...), nil
}

// Apply writes the join file and runner into bootDir (a mounted boot
// partition) and wires them into user-data. Nothing is written when the
// partition does not look like Raspberry Pi OS with cloud-init.
func Apply(bootDir string, c Config) error {
	conf, err := c.ConfFile()
	if err != nil {
		return err
	}
	udPath := filepath.Join(bootDir, userData)
	ud, err := os.ReadFile(udPath) // #nosec G304 -- a path the admin chose
	if err != nil {
		return fmt.Errorf("%s has no user-data file, so this is not a Raspberry Pi OS Trixie (cloud-init) boot partition: %w", bootDir, err)
	}
	newUD, err := AddRunCmd(ud)
	if err != nil {
		return err
	}
	// 0600 is only honoured by some file systems (the card is usually FAT).
	if err := os.WriteFile(filepath.Join(bootDir, ConfName), []byte(conf), 0o600); err != nil {
		return fmt.Errorf("write %s: %w", ConfName, err)
	}
	if err := os.WriteFile(filepath.Join(bootDir, RunnerName), Runner, 0o755); err != nil { // #nosec G306 -- run via sh
		return fmt.Errorf("write %s: %w", RunnerName, err)
	}
	if err := os.WriteFile(udPath, newUD, 0o644); err != nil { // #nosec G306 -- cloud-init reads it as root
		return fmt.Errorf("update user-data: %w", err)
	}
	return nil
}
