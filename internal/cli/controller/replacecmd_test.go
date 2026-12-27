package controller

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRetireNeedsTheOldFingerprintBeforeAnythingIsAsked(t *testing.T) {
	cmd := NewReplaceCommand()
	cmd.SetArgs([]string{"retire"})
	cmd.SilenceUsage = true
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--old-fingerprint", "no sign-in, no request, just the reason")
}

func TestReplacementOutputSaysWhatComesNext(t *testing.T) {
	v := replaceView{Mode: "stolen", Phase: "prepared", StartedAt: "2026-12-27T07:30:00Z", OldFingerprint: "AA", NewFingerprint: "BB", TokensRemoved: 3}
	var out bytes.Buffer
	printReplacement(&out, v)
	s := out.String()
	assert.Contains(t, s, "after a theft")
	assert.Contains(t, s, "old root: AA")
	assert.Contains(t, s, "new root: BB")
	assert.Contains(t, s, "3 unused join tokens")
	assert.Contains(t, s, "pi ca replace switch")
	assert.NotContains(t, s, "PRIVATE KEY")

	out.Reset()
	v.Phase = "switched"
	printReplacement(&out, v)
	assert.Contains(t, out.String(), "pi ca replace retire --old-fingerprint")
}

func TestReplaceHasTheSixSteps(t *testing.T) {
	var names []string
	for _, c := range NewReplaceCommand().Commands() {
		names = append(names, c.Name())
	}
	assert.ElementsMatch(t, []string{"start", "switch", "switch-back", "status", "abort", "retire"}, names)
}
