package agent

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDefaultLimitsScaleWithTheNodesMemory(t *testing.T) {
	// A Pi Zero 2 W reports about 430 MB; a 8 GB Pi about 7.9 GB.
	assert.Equal(t, []string{"--pids-limit", "2048", "--memory", "258m"}, resourceLimitArgs("", 430*1024))
	assert.Equal(t, []string{"--pids-limit", "2048", "--memory", "4740m"}, resourceLimitArgs("", 7900*1024))
	// A tiny node still gets a floor.
	assert.Equal(t, []string{"--pids-limit", "2048", "--memory", "128m"}, resourceLimitArgs("", 100*1024))
	// Unknown memory: no memory cap, but the process cap stays.
	assert.Equal(t, []string{"--pids-limit", "2048"}, resourceLimitArgs("", 0))
}

func TestTheUserCanSetOrRemoveTheMemoryLimit(t *testing.T) {
	assert.Equal(t, []string{"--pids-limit", "2048", "--memory", "1g"}, resourceLimitArgs("1g", 430*1024))
	assert.Equal(t, []string{"--pids-limit", "2048"}, resourceLimitArgs("none", 430*1024))

	limit, rest, err := splitMemoryLimit(map[string]string{"memory_limit": "512m", "password": "x"})
	require.NoError(t, err)
	assert.Equal(t, "512m", limit)
	assert.Equal(t, map[string]string{"password": "x"}, rest, "the app never sees the limit as a setting")
	for _, bad := range []string{"0m", "-5m", "12", "1.5g", "lots", "512M", "99999999m"} {
		_, _, err := splitMemoryLimit(map[string]string{"memory_limit": bad})
		assert.Error(t, err, bad)
	}
}

func TestADeployedAppGetsTheLimitsAndANewContainerOnly(t *testing.T) {
	appMemTotalKB = func() int64 { return 430 * 1024 }
	t.Cleanup(func() { appMemTotalKB = func() int64 { return meminfoKB(realSysEnv(), "MemTotal") } })
	d := &dockerState{hasDocker: true}
	runner := &fakeRunner{hook: d.hook}
	m := newTestApps(t, runner)
	require.NoError(t, m.Deploy(piholeRequest(map[string]string{"password": "s3cr3tpass", "memory_limit": "300m"})))
	m.Wait()
	var joined string
	for _, c := range runner.calls {
		if c.name == "docker" && c.args[0] == "run" {
			joined = strings.Join(c.args, " ")
		}
	}
	require.NotEmpty(t, joined)
	assert.Contains(t, joined, "--memory 300m")
	assert.Contains(t, joined, "--pids-limit 2048")
	assert.Less(t, strings.Index(joined, "--memory"), strings.Index(joined, "pihole/pihole"), "options come before the image")
	for _, c := range runner.calls {
		if c.name == "docker" && (c.args[0] == "update" || c.args[0] == "restart") {
			t.Errorf("a running app must not be touched: docker %v", c.args)
		}
	}
}
