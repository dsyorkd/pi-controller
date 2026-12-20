package config

import (
	"runtime"
	"testing"
)

func TestLocalNodeEnabled(t *testing.T) {
	on, off := true, false
	if !(&Config{LocalNode: &on}).LocalNodeEnabled() {
		t.Error("explicit true should enable")
	}
	if (&Config{LocalNode: &off}).LocalNodeEnabled() {
		t.Error("explicit false should disable")
	}
	if got, want := (&Config{}).LocalNodeEnabled(), runtime.GOOS == "linux"; got != want {
		t.Errorf("default = %v, want %v (on for Linux only)", got, want)
	}
}
