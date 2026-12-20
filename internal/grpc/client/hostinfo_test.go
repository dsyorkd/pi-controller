package client

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestParseMemTotal(t *testing.T) {
	assert.EqualValues(t, 8061464*1024, parseMemTotal("MemTotal:        8061464 kB\nMemFree:  1 kB\n"))
	assert.EqualValues(t, 0, parseMemTotal("MemFree: 1 kB\n"))
	assert.EqualValues(t, 0, parseMemTotal(""))
}

func TestParseOSRelease(t *testing.T) {
	assert.Equal(t, "Debian GNU/Linux 13 (trixie)", parseOSRelease("NAME=\"Debian\"\nPRETTY_NAME=\"Debian GNU/Linux 13 (trixie)\"\nID=debian\n"))
	assert.Equal(t, "Alpine", parseOSRelease("PRETTY_NAME='Alpine'\n"))
	assert.Equal(t, "", parseOSRelease("ID=x\n"))
}
