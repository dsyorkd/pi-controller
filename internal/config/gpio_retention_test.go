package config

import (
	"testing"
	"time"
)

func TestGPIORetentionIsParsedAndBadValuesAreRefused(t *testing.T) {
	for in, want := range map[string]time.Duration{"168h": 168 * time.Hour, "": 24 * time.Hour, "0": 0} {
		got, err := (GPIOConfig{RetentionPeriod: in}).Retention()
		if err != nil || got != want {
			t.Errorf("%q: got %v, %v; want %v", in, got, err, want)
		}
	}
	for _, bad := range []string{"soon", "-5h", "7 days"} {
		if _, err := (GPIOConfig{RetentionPeriod: bad}).Retention(); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
	c := &Config{}
	c.GPIO.RetentionPeriod = "soon"
	if err := c.validate(); err == nil {
		t.Error("validate accepted a bad gpio.retention_period")
	}
}
