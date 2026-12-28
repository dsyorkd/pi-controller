package services

import (
	"encoding/json"
	"os"
	"regexp"
	"slices"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The client libraries must follow the K3s a new cluster gets, so a dependency update cannot move them four versions
// ahead of the servers they talk to. Renovate is told the same limit in renovate.json.
func TestKubernetesClientMatchesDefaultK3s(t *testing.T) {
	k3s := regexp.MustCompile(`^v1\.(\d+)\.`).FindStringSubmatch(DefaultK3sVersion)
	require.NotNil(t, k3s, "DefaultK3sVersion %q", DefaultK3sVersion)
	minor, err := strconv.Atoi(k3s[1])
	require.NoError(t, err)

	libs := []string{"k8s.io/api", "k8s.io/apimachinery", "k8s.io/client-go"}
	mod, err := os.ReadFile("../../go.mod")
	require.NoError(t, err)
	for _, lib := range libs {
		m := regexp.MustCompile(`(?m)^\s*` + regexp.QuoteMeta(lib) + ` v0\.(\d+)\.`).FindSubmatch(mod)
		require.NotNil(t, m, "go.mod has no %s", lib)
		assert.Equal(t, k3s[1], string(m[1]), "%s must be 0.%d.x to match the default K3s %s", lib, minor, DefaultK3sVersion)
	}

	raw, err := os.ReadFile("../../renovate.json")
	require.NoError(t, err)
	var cfg struct {
		PackageRules []struct {
			MatchPackageNames []string `json:"matchPackageNames"`
			AllowedVersions   string   `json:"allowedVersions"`
		} `json:"packageRules"`
	}
	require.NoError(t, json.Unmarshal(raw, &cfg))
	want := "<0." + strconv.Itoa(minor+1) + ".0"
	// Every one of the three libraries must be named by a rule with that limit, so a bulk update cannot move
	// api or apimachinery ahead of the server while client-go is held back.
	covered := map[string]bool{}
	for _, r := range cfg.PackageRules {
		for _, n := range r.MatchPackageNames {
			if slices.Contains(libs, n) {
				covered[n] = true
				assert.Equal(t, want, r.AllowedVersions, "renovate.json keeps %s on 0.%d.x", n, minor)
			}
		}
	}
	for _, lib := range libs {
		assert.True(t, covered[lib], "renovate.json has no rule for %s", lib)
	}
}
