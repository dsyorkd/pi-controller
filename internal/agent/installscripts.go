package agent

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"fmt"
	"strings"
)

// The K3s and Docker install scripts run as root, so the agent runs the copies
// that were reviewed and vendored into the binary instead of downloading
// whatever the vendor serves that day. sources.txt records where each came from
// and its sha256; scripts/update-install-scripts.sh refreshes both together.
//
//go:embed installscripts/*.sh installscripts/sources.txt
var installScripts embed.FS

const (
	k3sInstallScript    = "k3s-install.sh"
	dockerInstallScript = "docker-install.sh"
)

// installScript returns the vendored script, after checking it against the
// checksum recorded for it. A script that does not match is never run.
func installScript(name string) ([]byte, error) {
	sources, err := installScripts.ReadFile("installscripts/sources.txt")
	if err != nil {
		return nil, fmt.Errorf("read the install script list: %w", err)
	}
	body, err := installScripts.ReadFile("installscripts/" + name)
	if err != nil {
		return nil, fmt.Errorf("read the install script %s: %w", name, err)
	}
	return body, checkScript(name, body, string(sources))
}

// checkScript compares body with the checksum that sources records for name.
func checkScript(name string, body []byte, sources string) error {
	want := ""
	for _, line := range strings.Split(sources, "\n") {
		f := strings.Fields(line)
		if len(f) == 3 && f[0] == name && !strings.HasPrefix(line, "#") {
			want = f[2]
		}
	}
	if want == "" {
		return fmt.Errorf("no checksum is recorded for the install script %s, so it was not run", name)
	}
	sum := sha256.Sum256(body)
	if hex.EncodeToString(sum[:]) != want {
		return fmt.Errorf("the install script %s does not match its recorded checksum, so it was not run", name)
	}
	return nil
}
