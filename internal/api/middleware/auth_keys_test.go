package middleware

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTheOldSigningKeyIsAcceptedOnlyUntilItRetires(t *testing.T) {
	am := hardeningManager(t, DefaultAuthConfig())
	oldKey, _ := am.Keys()
	newKey := []byte(strings.Repeat("n", 40))

	old, err := am.GenerateToken("u1", RoleAdmin, TokenTypeAccess)
	require.NoError(t, err)

	am.SetKeys(newKey, oldKey) // the switch: sign with the new key, still accept the old one
	_, err = am.ValidateToken(old)
	require.NoError(t, err, "a token made before the switch still works until the old key retires")
	fresh, err := am.GenerateToken("u1", RoleAdmin, TokenTypeAccess)
	require.NoError(t, err)
	_, err = am.ValidateToken(fresh)
	require.NoError(t, err)
	sign, also := am.Keys()
	assert.Equal(t, newKey, sign, "new tokens are signed with the new key")
	assert.Equal(t, [][]byte{oldKey}, also)

	am.SetKeys(newKey) // the old key retires
	_, err = am.ValidateToken(old)
	require.Error(t, err, "a token under the retired key is refused")
	_, err = am.ValidateToken(fresh)
	require.NoError(t, err)
}

func TestATokenUnderNeitherKeyIsRefused(t *testing.T) {
	am := hardeningManager(t, DefaultAuthConfig())
	other := hardeningManager(t, DefaultAuthConfig())
	other.SetKeys([]byte(strings.Repeat("x", 40)))
	tok, err := other.GenerateToken("u1", RoleAdmin, TokenTypeAccess)
	require.NoError(t, err)
	am.SetKeys([]byte(strings.Repeat("a", 40)), []byte(strings.Repeat("b", 40)))
	_, err = am.ValidateToken(tok)
	require.Error(t, err)
}
