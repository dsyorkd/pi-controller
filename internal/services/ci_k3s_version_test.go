package services

import (
	"os"
	"strings"
	"testing"
)

// TestCIRunsTheDefaultK3sVersion keeps the end-to-end job on the K3s that a new
// cluster gets, so CI does not test a release nobody installs any more.
func TestCIRunsTheDefaultK3sVersion(t *testing.T) {
	workflow, err := os.ReadFile("../../.github/workflows/ci.yml")
	if err != nil {
		t.Fatalf("reading the CI workflow: %v", err)
	}
	// Image tags use "-" where the release name has "+".
	want := "rancher/k3s:" + strings.Replace(DefaultK3sVersion, "+", "-", 1)
	if !strings.Contains(string(workflow), want) {
		t.Fatalf("ci.yml does not start %s; update the e2e job when DefaultK3sVersion changes", want)
	}
}
