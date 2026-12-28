package controller

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func secretFile(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "fleet.secret")
	require.NoError(t, os.WriteFile(p, []byte(content), 0o600))
	return p
}

func TestEveryMemberRefusesAWeakFleetSecret(t *testing.T) {
	weak := secretFile(t, "short")
	strong := secretFile(t, "0123456789abcdef0123456789abcdef")

	_, err := checkFleetSecret(weak)
	require.Error(t, err, "no member may share fleet data on a weak secret")
	assert.Contains(t, err.Error(), "pi fleet secret")
	got, err := checkFleetSecret(strong)
	require.NoError(t, err)
	assert.Equal(t, "0123456789abcdef0123456789abcdef", string(got.Current().Secret))

	_, err = checkFleetSecret(filepath.Join(t.TempDir(), "missing"))
	assert.Error(t, err, "an unreadable secret is an error")
	_, err = checkFleetSecret(secretFile(t, "  \n"))
	assert.Error(t, err, "an empty secret is an error")
}
