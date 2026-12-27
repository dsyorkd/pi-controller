package sealed

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type echoBox struct{ opened []string }

func (b *echoBox) SealBound(plain, _ string) (string, error) { return Prefix + plain, nil }
func (b *echoBox) OpenBound(sealed, _ string) (string, error) {
	b.opened = append(b.opened, sealed)
	return "opened", nil
}

func TestAV2ValueIsSealedNotPlainText(t *testing.T) {
	v2 := PrefixV2 + "0123456789abcdef:data"
	assert.True(t, IsLocal(v2))
	assert.True(t, IsSealed(v2), "a build that cannot write v2 still never takes one for plain text or seals it again")
	assert.False(t, IsLocal("sealed:v3:x"))

	box := &echoBox{}
	old := Swap(box)
	t.Cleanup(func() { Swap(old) })
	got, err := Seal("nodes", "agent_token", 1, v2)
	require.NoError(t, err)
	assert.Equal(t, v2, got, "already sealed: unchanged")
	got, err = Open("nodes", "agent_token", 1, v2)
	require.NoError(t, err)
	assert.Equal(t, "opened", got)
	assert.Equal(t, []string{v2}, box.opened)

	assert.Equal(t, 2, ReadVersion)
}
