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
