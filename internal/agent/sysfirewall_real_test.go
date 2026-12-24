package agent

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestRealFirewallView reads the firewall of the machine it runs on. It runs
// only inside a throw-away container (see docs) that has set a firewall up:
// PI_FW_REAL=1, PI_FW_EXPECT=<verdict> and PI_FW_BACKEND=<tool>.
func TestRealFirewallView(t *testing.T) {
	if os.Getenv("PI_FW_REAL") != "1" {
		t.Skip("set PI_FW_REAL=1 inside a container with a firewall tool to run this")
	}
	r := collectFirewall(context.Background(), realSysEnv())
	for _, f := range r.Families {
		t.Logf("%s: %s (%s) %s | %v", f.Family, f.State, f.DefaultIncoming, f.Detail, f.Layers)
	}
	t.Logf("backend=%s active=%v verdict=%s rules=%d hidden=%d exposed=%d warnings=%q", r.Backend, r.Active, r.Verdict, len(r.Rules), r.HiddenRules, len(r.Exposed), r.Warnings)
	assert.Equal(t, os.Getenv("PI_FW_EXPECT"), r.Verdict)
	if b := os.Getenv("PI_FW_BACKEND"); b != "" {
		assert.Equal(t, b, r.Backend)
	}
}
