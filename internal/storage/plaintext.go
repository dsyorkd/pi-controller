package storage

import (
	"fmt"
	"strings"
	"unicode"
)

// maxPlainRunes caps the length of a stored name shown on a terminal.
const maxPlainRunes = 80

// PlainText makes text read from the database safe to print on a terminal. A name
// is whatever someone stored: control characters (below space, delete, the C1 range)
// can move the cursor, set the window title or overwrite the line before it, and
// text-direction and other invisible format characters can make a line read as
// something it is not. Each such character is shown as \uXXXX, line and paragraph
// separators too, and the text is cut at maxPlainRunes.
func PlainText(s string) string {
	var b strings.Builder
	n := 0
	for _, r := range s {
		if n >= maxPlainRunes {
			b.WriteString("…")
			break
		}
		n++
		switch {
		case r == unicode.ReplacementChar,
			unicode.IsControl(r),
			unicode.Is(unicode.Cf, r), // text direction, zero-width and other format characters
			unicode.Is(unicode.Zl, r), unicode.Is(unicode.Zp, r):
			fmt.Fprintf(&b, "\\u%04x", r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}
