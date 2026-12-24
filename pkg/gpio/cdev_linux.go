//go:build linux

package gpio

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/warthog618/go-gpiocdev"
)

// headerChipLabels are the kernel labels of the chip that drives the 40-pin
// header, whose line offsets are the BCM pin numbers: the RP1 on a Pi 5, and
// the SoC on earlier boards.
var headerChipLabels = []string{"pinctrl-rp1", "pinctrl-bcm2711", "pinctrl-bcm2835"}

const gpioConsumer = "pi-agent"

func newHardware(*Config) (FullInterface, string) {
	return &cdevGPIO{lines: map[int]*cdevLine{}}, "Linux GPIO character device"
}

// cdevGPIO drives pins through /dev/gpiochipN. A line stays requested from the
// time it is configured, so it keeps its direction, pull and value.
type cdevGPIO struct {
	mu    sync.Mutex
	chip  string // empty when this machine has no header GPIO chip
	lines map[int]*cdevLine
}

type cdevLine struct {
	line    *gpiocdev.Line
	config  PinConfig
	stopPWM func()
}

// findHeaderChip picks the header's chip among chips, given their labels.
func findHeaderChip(chips []string, label func(string) string) string {
	for _, chip := range chips {
		if slices.Contains(headerChipLabels, label(chip)) {
			return chip
		}
	}
	return ""
}

func chipLabel(name string) string {
	chip, err := gpiocdev.NewChip(name)
	if err != nil {
		return ""
	}
	defer chip.Close()
	return chip.Label
}

// Initialize succeeds even without a header chip, so that the agent still runs;
// every pin operation then fails with a clear error.
func (g *cdevGPIO) Initialize(context.Context) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.chip = findHeaderChip(gpiocdev.Chips(), chipLabel)
	return nil
}

func (g *cdevGPIO) Close() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	for pin := range g.lines {
		g.release(pin)
	}
	return nil
}

// release stops PWM on a pin and gives its line back. g.mu must be held.
func (g *cdevGPIO) release(pin int) {
	l, ok := g.lines[pin]
	if !ok {
		return
	}
	if l.stopPWM != nil {
		l.stopPWM()
	}
	_ = l.line.Close()
	delete(g.lines, pin)
}

func (g *cdevGPIO) ConfigurePin(config PinConfig) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.chip == "" {
		return fmt.Errorf("no Raspberry Pi GPIO chip found on this machine")
	}

	if config.Direction != DirectionInput && config.Direction != DirectionOutput {
		return fmt.Errorf("invalid pin direction: %s", config.Direction)
	}
	if config.PWMFrequency > 0 && !pwmCapable(config.Pin) {
		return fmt.Errorf("pin %d does not support PWM", config.Pin)
	}
	// Say so when the pin is configured, not later when the first duty cycle is
	// set: software PWM cannot go as fast as the controller's general limit.
	if err := checkSoftwarePWMFrequency(config.PWMFrequency); err != nil {
		return err
	}
	old := g.lines[config.Pin]
	if old != nil && old.config == config {
		return nil // already like this: the line keeps its direction, pull and value
	}
	// An output that stays an output keeps the value it is driving while its
	// pull or PWM setting changes; a new output starts low.
	var extra []gpiocdev.LineReqOption
	if old != nil && keepsValue(old.config, config) {
		if v, err := old.line.Value(); err == nil {
			extra = append(extra, gpiocdev.AsOutput(v))
		}
	}
	g.release(config.Pin)
	return g.request(config, extra...)
}

// keepsValue says whether reconfiguring a pin from old to next should carry the
// value it is driving over: only an output that remains an output.
func keepsValue(old, next PinConfig) bool {
	return old.Direction == DirectionOutput && next.Direction == DirectionOutput
}

// request claims the line for config, with any extra options. g.mu must be held.
func (g *cdevGPIO) request(config PinConfig, extra ...gpiocdev.LineReqOption) error {
	options := []gpiocdev.LineReqOption{gpiocdev.WithConsumer(gpioConsumer)}
	if config.Direction == DirectionOutput {
		options = append(options, gpiocdev.AsOutput(0)) // start low
	} else {
		options = append(options, gpiocdev.AsInput)
	}
	switch config.PullMode {
	case PullNone:
		options = append(options, gpiocdev.WithBiasDisabled)
	case PullUp:
		options = append(options, gpiocdev.WithPullUp)
	case PullDown:
		options = append(options, gpiocdev.WithPullDown)
	}

	line, err := gpiocdev.RequestLine(g.chip, config.Pin, append(options, extra...)...)
	if err != nil {
		return fmt.Errorf("failed to configure pin %d: %w", config.Pin, err)
	}
	g.lines[config.Pin] = &cdevLine{line: line, config: config}
	return nil
}

func pwmCapable(pin int) bool { return slices.Contains([]int{12, 13, 18, 19}, pin) }

func (g *cdevGPIO) line(pin int) (*cdevLine, error) {
	l, ok := g.lines[pin]
	if !ok {
		return nil, fmt.Errorf("pin %d not configured", pin)
	}
	return l, nil
}

func (g *cdevGPIO) ReadPin(pin int) (PinValue, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	l, err := g.line(pin)
	if err != nil {
		return Low, err
	}
	v, err := l.line.Value()
	if err != nil {
		return Low, fmt.Errorf("failed to read pin %d: %w", pin, err)
	}
	return PinValue(v), nil
}

func (g *cdevGPIO) WritePin(pin int, value PinValue) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	l, err := g.line(pin)
	if err != nil {
		return err
	}
	if l.config.Direction != DirectionOutput {
		return fmt.Errorf("pin %d is not configured as output", pin)
	}
	if err := l.line.SetValue(int(value)); err != nil {
		return fmt.Errorf("failed to write pin %d: %w", pin, err)
	}
	return nil
}

func (g *cdevGPIO) GetPinState(pin int) (*PinState, error) {
	value, err := g.ReadPin(pin)
	if err != nil {
		return nil, err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	l, err := g.line(pin)
	if err != nil {
		return nil, err
	}
	return &PinState{Pin: pin, Direction: l.config.Direction, Value: value, PullMode: l.config.PullMode, Timestamp: time.Now()}, nil
}

func (g *cdevGPIO) ListConfiguredPins() ([]PinState, error) {
	g.mu.Lock()
	pins := make([]int, 0, len(g.lines))
	for pin := range g.lines {
		pins = append(pins, pin)
	}
	g.mu.Unlock()
	slices.Sort(pins)

	states := make([]PinState, 0, len(pins))
	for _, pin := range pins {
		state, err := g.GetPinState(pin)
		if err != nil {
			return nil, err
		}
		states = append(states, *state)
	}
	return states, nil
}

// maxSoftwarePWMHz caps software PWM: each edge is a timer wake-up and a
// syscall, so higher rates only burn CPU and cannot be kept accurate.
const maxSoftwarePWMHz = 1000

// checkSoftwarePWMFrequency refuses a frequency software PWM cannot hold (0 means no PWM).
func checkSoftwarePWMFrequency(hz int) error {
	if hz < 0 || hz > maxSoftwarePWMHz {
		return fmt.Errorf("PWM frequency %d Hz is too high for software PWM on this node (1-%d Hz)", hz, maxSoftwarePWMHz)
	}
	return nil
}

// SetPWM runs software PWM on an output pin configured with a PWM frequency.
func (g *cdevGPIO) SetPWM(pin, frequency, dutyCycle int) error {
	if frequency <= 0 || frequency > maxSoftwarePWMHz {
		return fmt.Errorf("frequency %d Hz out of range (1-%d)", frequency, maxSoftwarePWMHz)
	}
	if dutyCycle < 0 || dutyCycle > 100 {
		return fmt.Errorf("duty cycle %d%% out of range (0-100)", dutyCycle)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	l, err := g.line(pin)
	if err != nil {
		return err
	}
	if l.config.PWMFrequency <= 0 || l.config.Direction != DirectionOutput {
		return fmt.Errorf("pin %d not configured for PWM", pin)
	}
	if l.stopPWM != nil {
		l.stopPWM()
	}

	stop, done := make(chan struct{}), make(chan struct{})
	period := time.Second / time.Duration(frequency)
	on := period * time.Duration(dutyCycle) / 100
	line := l.line
	go func() {
		defer close(done)
		for {
			for _, phase := range []struct {
				value int
				d     time.Duration
			}{{1, on}, {0, period - on}} {
				if phase.d <= 0 {
					continue
				}
				_ = line.SetValue(phase.value)
				select {
				case <-stop:
					return
				case <-time.After(phase.d):
				}
			}
		}
	}()
	l.stopPWM = func() { close(stop); <-done }
	return nil
}

func (g *cdevGPIO) ReadAnalog(int) (float64, error) {
	return 0, fmt.Errorf("analog reading not supported on Raspberry Pi GPIO pins")
}

func (g *cdevGPIO) IsAvailable() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.chip != ""
}
