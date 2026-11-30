package domain

import (
	"strings"
	"unicode/utf8"
)

// ValidText reports whether s can be stored in a PostgreSQL text column:
// valid UTF-8 without NUL, the two things PostgreSQL rejects. Other
// control characters, such as line breaks, are storable and allowed.
func ValidText(s string) bool {
	return utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}
