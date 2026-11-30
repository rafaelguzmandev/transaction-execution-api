package domain

import (
	"strings"
	"unicode/utf8"
)

// ValidText reports whether PostgreSQL can store s: valid UTF-8 without NUL.
func ValidText(s string) bool {
	return utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}
