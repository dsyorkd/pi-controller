package agent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestChildEnvKeepsOnlyWhatAnInstallerNeeds(t *testing.T) {
	got := childEnv([]string{
		"PATH=/usr/bin", "HOME=/root", "LANG=C", "LC_ALL=C", "HTTPS_PROXY=http://p:3128", "no_proxy=localhost",
		"PI_AGENT_TOKEN=secret", "PI_CONTROLLER_ADMIN_PASSWORD=secret", "JWT_SECRET=secret", "AWS_SECRET_ACCESS_KEY=x", "malformed",
	})
	assert.ElementsMatch(t, []string{"PATH=/usr/bin", "HOME=/root", "LANG=C", "LC_ALL=C", "HTTPS_PROXY=http://p:3128", "no_proxy=localhost"}, got)
}

func TestAScriptLongerThanTheLimitIsNotRun(t *testing.T) {
	long := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("#", maxInstallScript+10)))
	}))
	defer long.Close()
	_, err := httpFetch(context.Background(), long.URL)
	require.Error(t, err, "a script cut at the limit would still run, half of it")
	assert.Contains(t, err.Error(), "longer than")

	exact := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("#", maxInstallScript)))
	}))
	defer exact.Close()
	body, err := httpFetch(context.Background(), exact.URL)
	require.NoError(t, err)
	assert.Len(t, body, maxInstallScript, "a script exactly at the limit is fine")
}
