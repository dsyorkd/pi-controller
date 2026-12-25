package agent

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// maxShownText is the longest text from a device or process that is shown as it is.
const maxShownText = 128

// cleanShown makes text that a device, a process or a file chose for itself safe to show: bytes that are not valid
// UTF-8, control characters (newlines included), Unicode format characters (bidirectional overrides and isolates,
// zero-width characters, the byte order mark) and line and paragraph separators each become one space, runs of
// spaces become one, the ends are trimmed, and the result is clipped to max characters (0 means maxShownText).
func cleanShown(s string, max int) string {
	if max <= 0 {
		max = maxShownText
	}
	var b strings.Builder
	n := 0
	space := true // leading spaces are dropped
	for len(s) > 0 && n < max {
		r, size := utf8.DecodeRuneInString(s)
		s = s[size:]
		if r == utf8.RuneError || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) || unicode.IsSpace(r) {
			if !space {
				b.WriteByte(' ')
				n++
			}
			space = true
			continue
		}
		b.WriteRune(r)
		n++
		space = false
	}
	return strings.TrimRight(b.String(), " ")
}
