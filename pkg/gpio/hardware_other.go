//go:build !linux

package gpio

// newHardware returns the hardware backend. Real GPIO needs Linux; elsewhere
// the periph.io backend is kept so the package still builds and runs.
func newHardware(config *Config) (FullInterface, string) {
	return NewPeriphGPIO(config), "periph.io"
}
