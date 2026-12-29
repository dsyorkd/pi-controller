package agent

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The real-tool test of the boot partition reader runs in the same throw-away apt containers as the package tests
// (PI_PKG_REAL=apt): mkfs.vfat makes the file systems and mcopy puts the files in, as a Raspberry Pi image does, so the
// reader is checked against what the real tools write and not against the test's own image builder.
func TestRealFatTopNamesAgainstMkfsVfat(t *testing.T) {
	if os.Getenv("PI_PKG_REAL") != "apt" {
		t.Skip("set PI_PKG_REAL=apt in a throwaway debian or ubuntu container with dosfstools and mtools")
	}
	dir := t.TempDir()
	files := []string{"cmdline.txt", "config.txt", "kernel8.img", "kernel_2712.img", "bcm2712-rpi-5-b.dtb", "start4.elf"}
	for _, f := range files {
		require.NoError(t, os.WriteFile(filepath.Join(dir, f), []byte("x"), 0o600))
	}
	for _, fatType := range []string{"16", "32"} {
		img := filepath.Join(t.TempDir(), "boot"+fatType+".img")
		size := "40M"
		if fatType == "16" {
			size = "16M"
		}
		run := func(name string, args ...string) {
			t.Helper()
			out, err := exec.Command(name, args...).CombinedOutput()
			require.NoError(t, err, "%s %v: %s", name, args, out)
		}
		run("truncate", "-s", size, img)
		run("mkfs.vfat", "-F", fatType, "-n", "bootfs", img)
		for _, f := range files {
			run("mcopy", "-i", img, filepath.Join(dir, f), "::"+f)
		}
		f, err := os.Open(img)
		require.NoError(t, err)
		got, err := fatTopNames(f)
		_ = f.Close()
		require.NoError(t, err, "FAT"+fatType)
		assert.ElementsMatch(t, files, lowerAll(got), "FAT"+fatType)
		assert.True(t, hasBootFiles(got), "FAT"+fatType)
	}
}

func lowerAll(in []string) []string {
	out := make([]string, len(in))
	for i, s := range in {
		out[i] = toLowerASCII(s)
	}
	return out
}

func toLowerASCII(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 32
		}
	}
	return string(b)
}
