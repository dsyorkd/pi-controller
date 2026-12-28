//go:build linux

package gpio

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestFindHeaderChip(t *testing.T) {
	// A Pi 5 lists SoC-internal chips beside the RP1 that drives the header.
	labels := map[string]string{"gpiochip0": "pinctrl-rp1", "gpiochip10": "gpio-brcmstb@107d508500"}
	label := func(n string) string { return labels[n] }
	assert.Equal(t, "gpiochip0", findHeaderChip([]string{"gpiochip10", "gpiochip0"}, label))
	assert.Empty(t, findHeaderChip([]string{"gpiochip10"}, label))
}

func TestPinOperationsFailWithoutAHeaderChip(t *testing.T) {
	g := &cdevGPIO{lines: map[int]*cdevLine{}}
	assert.Error(t, g.ConfigurePin(PinConfig{Pin: 17, Direction: DirectionOutput}))
	assert.Error(t, g.WritePin(17, High))
	_, err := g.ReadPin(17)
	assert.Error(t, err)
	assert.NoError(t, g.Close())
}

func TestAnOutputKeepsItsValueWhenItsSettingsChange(t *testing.T) {
	out := PinConfig{Pin: 17, Direction: DirectionOutput}
	assert.True(t, keepsValue(out, PinConfig{Pin: 17, Direction: DirectionOutput, PullMode: PullUp}))
	assert.False(t, keepsValue(PinConfig{Pin: 17, Direction: DirectionInput}, out), "a new output starts low")
	assert.False(t, keepsValue(out, PinConfig{Pin: 17, Direction: DirectionInput}))
}

// Software PWM tops out at 1 kHz; the pin is refused when it is configured, not
// at the first duty cycle.
func TestSoftwarePWMFrequencyIsCheckedAtConfigure(t *testing.T) {
	assert.NoError(t, checkSoftwarePWMFrequency(0))
	assert.NoError(t, checkSoftwarePWMFrequency(1))
	assert.NoError(t, checkSoftwarePWMFrequency(maxSoftwarePWMHz))
	assert.Error(t, checkSoftwarePWMFrequency(maxSoftwarePWMHz+1))
	assert.Error(t, checkSoftwarePWMFrequency(40000), "the controller's general limit is higher than software PWM can do")
	assert.Error(t, checkSoftwarePWMFrequency(-5))
}

// Configuring a pin the way it already is must leave its line alone: releasing
// and requesting it again would drive an output low, which is what reading a
// pin's setup after a controller restart used to do (finding C-009). The line
// here is nil, so any attempt to release it would panic.
func TestConfiguringAPinTheWayItAlreadyIsTouchesNothing(t *testing.T) {
	cfg := PinConfig{Pin: 17, Direction: DirectionOutput, PullMode: PullUp}
	l := &cdevLine{config: cfg}
	g := &cdevGPIO{chip: "gpiochip0", lines: map[int]*cdevLine{17: l}}
	assert.NoError(t, g.ConfigurePin(cfg))
	assert.NoError(t, g.ConfigurePin(cfg))
	assert.Same(t, l, g.lines[17], "the same line is still held")
}
