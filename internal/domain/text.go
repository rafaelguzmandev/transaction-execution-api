package domain

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// ValidText reports whether s can be stored in a PostgreSQL text column:
// valid UTF-8 without NUL, the two things PostgreSQL rejects (C-01). Other
// control characters, such as line breaks, are storable and allowed.
func ValidText(s string) bool {
	return utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}

// ValidIdentifier reports whether s is valid text with no control
// characters at all (C0, DEL and C1), as expected of an identifier or code.
func ValidIdentifier(s string) bool {
	return utf8.ValidString(s) && !strings.ContainsFunc(s, unicode.IsControl)
}
