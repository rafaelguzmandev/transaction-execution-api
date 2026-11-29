package domain

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// Money is an amount of MXN in cents. It is never built from a float64: the
// only ways in are integer literals and ParseMoney, which reads the decimal
// text digit by digit. Zero and negative values are valid Money (a provider
// balance can be negative); rejecting them is a business rule, not a format one.
type Money int64

// ErrInvalidMoney means the text is not a plain JSON number with at most two
// decimals that fits in int64 cents. It is a format error (HTTP 400).
var ErrInvalidMoney = errors.New("invalid money amount")

// moneyDecimals is the scale of MXN: amounts are stored as cents.
const moneyDecimals = 2

// ParseMoney parses the exact text of a JSON number into cents. It accepts
// -?(0|[1-9][0-9]*)(\.[0-9]{1,2})? — the JSON number grammar without an
// exponent and with at most two decimals — so "10.000", "1e2", "01", ".5",
// "1.", quoted strings and null are all rejected, as is anything outside the
// int64 range of cents.
func ParseMoney(s string) (Money, error) {
	digits, negative := strings.CutPrefix(s, "-")
	intPart, fracPart, hasDot := strings.Cut(digits, ".")

	switch {
	case !isASCIIDigits(intPart):
		return 0, invalidMoney("must be a JSON number without exponent")
	case len(intPart) > 1 && intPart[0] == '0':
		return 0, invalidMoney("must not have leading zeros")
	case hasDot && !isASCIIDigits(fracPart):
		return 0, invalidMoney("must have digits after the decimal point")
	case len(fracPart) > moneyDecimals:
		return 0, invalidMoney("must have at most 2 decimals")
	}

	// "12.3" is read as the integer 1230: integer digits, decimal digits and
	// the zeros that complete the two decimal places.
	cents := intPart + fracPart + strings.Repeat("0", moneyDecimals-len(fracPart))

	// Accumulate as a negative number because int64 holds one more negative
	// value than positive ones, so MinInt64 cents is reachable too. Before each
	// step, check that acc*10 - d stays >= MinInt64; Go's division truncates
	// toward zero, which for these negative operands is exactly the ceiling
	// that the inequality needs.
	var acc int64
	for i := range len(cents) {
		d := int64(cents[i] - '0')
		if acc < (math.MinInt64+d)/10 {
			return 0, invalidMoney("is out of range")
		}
		acc = acc*10 - d
	}

	if negative {
		return Money(acc), nil
	}
	if acc == math.MinInt64 {
		return 0, invalidMoney("is out of range")
	}
	return Money(-acc), nil
}

// String formats m with exactly two decimals ("1500.00", "-0.50").
func (m Money) String() string {
	// FormatInt is exact for the whole int64 range, including MinInt64, whose
	// absolute value does not fit in int64; the point is then inserted as text.
	s := strconv.FormatInt(int64(m), 10)
	sign := ""
	if m < 0 {
		sign, s = "-", s[1:]
	}
	if len(s) <= moneyDecimals {
		s = strings.Repeat("0", moneyDecimals+1-len(s)) + s
	}
	cut := len(s) - moneyDecimals
	return sign + s[:cut] + "." + s[cut:]
}

// MarshalJSON writes m as a JSON number with exactly two decimals (1500.00).
func (m Money) MarshalJSON() ([]byte, error) {
	return []byte(m.String()), nil
}

// UnmarshalJSON reads the raw JSON token with ParseMoney, so strings, null,
// exponents and more than two decimals are rejected and float64 is never
// involved. On error the receiver is left unchanged. Note that encoding/json
// turns null into a nil *Money without calling this method.
func (m *Money) UnmarshalJSON(data []byte) error {
	v, err := ParseMoney(string(data))
	if err != nil {
		return err
	}
	*m = v
	return nil
}

func invalidMoney(reason string) error {
	return fmt.Errorf("%w: %s", ErrInvalidMoney, reason)
}

// isASCIIDigits reports whether s is non-empty and made only of 0-9.
func isASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
