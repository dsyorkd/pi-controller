package gpio

import (
	"os"
	"strings"
)

// HardwareAvailable reports whether the host looks like it exposes real GPIO
// hardware (a Raspberry Pi or a board with a gpiomem/gpiochip device). It lets
// the agent fall back to mock mode on machines without GPIO, so the same
// binary can run on any computer.
func HardwareAvailable() bool {
	if data, err := os.ReadFile("/proc/device-tree/model"); err == nil &&
		strings.Contains(string(data), "Raspberry Pi") {
		return true
	}
	for _, dev := range []string{"/dev/gpiomem", "/dev/gpiochip0"} {
		if _, err := os.Stat(dev); err == nil {
			return true
		}
	}
	return false
}
