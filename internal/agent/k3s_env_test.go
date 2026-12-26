package agent

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestChildEnvKeepsOnlyWhatAnInstallerNeeds(t *testing.T) {
	got := childEnv([]string{
		"PATH=/usr/bin", "HOME=/root", "LANG=C", "LC_ALL=C", "HTTPS_PROXY=http://p:3128", "no_proxy=localhost",
		"PI_AGENT_TOKEN=secret", "PI_CONTROLLER_ADMIN_PASSWORD=secret", "JWT_SECRET=secret", "AWS_SECRET_ACCESS_KEY=x", "malformed",
	})
	assert.ElementsMatch(t, []string{"PATH=/usr/bin", "HOME=/root", "LANG=C", "LC_ALL=C", "HTTPS_PROXY=http://p:3128", "no_proxy=localhost"}, got)
}
