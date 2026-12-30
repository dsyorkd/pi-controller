package agent

import (
	"fmt"
	"regexp"
	"strconv"
)

// SettingMemoryLimit is the deploy setting that caps an app container's memory:
// "512m", "2g", or "none" for no cap. Left out, the cap is 60% of the node's
// memory (at least 128m), so one app cannot starve the node, the agent included.
// The agent takes it out before the app sees its settings, like existing_data.
const SettingMemoryLimit = "memory_limit"

const (
	memoryLimitNone = "none"
	// appPidsLimit keeps a runaway app from filling the node's process table.
	appPidsLimit = "2048"
	// appMemoryShare is the part of the node's memory one app may use, in percent.
	appMemoryShare = 60
	appMemoryFloor = 128 // MiB, however small the node
)

var memoryLimitPattern = regexp.MustCompile(`^[1-9][0-9]{0,6}[mg]$`)

// appMemTotalKB is the node's memory in kB; a variable so tests can set it.
var appMemTotalKB = func() int64 { return meminfoKB(realSysEnv(), "MemTotal") }

// splitMemoryLimit takes the memory limit out of the settings and checks it.
func splitMemoryLimit(settings map[string]string) (limit string, rest map[string]string, err error) {
	rest = make(map[string]string, len(settings))
	for k, v := range settings {
		if k != SettingMemoryLimit {
			rest[k] = v
		}
	}
	limit = settings[SettingMemoryLimit]
	if limit == "" || limit == memoryLimitNone || memoryLimitPattern.MatchString(limit) {
		return limit, rest, nil
	}
	return "", nil, invalidAppError{fmt.Sprintf("%s must be a size such as 512m or 2g, or %q", SettingMemoryLimit, memoryLimitNone)}
}

// resourceLimitArgs are the docker run arguments that cap a new container. They
// are only given to a container being created: an app that is already running
// keeps what it has until it is deployed again.
func resourceLimitArgs(limit string, totalKB int64) []string {
	args := []string{"--pids-limit", appPidsLimit}
	switch {
	case limit == memoryLimitNone:
	case limit != "":
		args = append(args, "--memory", limit)
	case totalKB > 0:
		mib := totalKB / 1024 * appMemoryShare / 100
		if mib < appMemoryFloor {
			mib = appMemoryFloor
		}
		args = append(args, "--memory", strconv.FormatInt(mib, 10)+"m")
	}
	return args
}
