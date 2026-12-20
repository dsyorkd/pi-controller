package client

import (
	"bufio"
	"os"
	"strconv"
	"strings"
)

// Reads of /proc and /etc that describe this machine. They return zero values
// on systems that do not have them (macOS, containers without /proc).

// memTotalBytes is the machine's RAM from /proc/meminfo.
func memTotalBytes() int64 { return parseMemTotal(readFile("/proc/meminfo")) }

// osPrettyName is the distribution's display name from /etc/os-release.
func osPrettyName() string { return parseOSRelease(readFile("/etc/os-release")) }

// kernelRelease is the running kernel version.
func kernelRelease() string {
	return strings.TrimSpace(readFile("/proc/sys/kernel/osrelease"))
}

func readFile(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(b)
}

func parseMemTotal(meminfo string) int64 {
	sc := bufio.NewScanner(strings.NewReader(meminfo))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) >= 2 && f[0] == "MemTotal:" {
			kb, err := strconv.ParseInt(f[1], 10, 64)
			if err != nil {
				return 0
			}
			return kb * 1024
		}
	}
	return 0
}

func parseOSRelease(osRelease string) string {
	sc := bufio.NewScanner(strings.NewReader(osRelease))
	for sc.Scan() {
		if v, ok := strings.CutPrefix(sc.Text(), "PRETTY_NAME="); ok {
			return strings.Trim(strings.TrimSpace(v), `"'`)
		}
	}
	return ""
}
