package domain

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// Money is an amount in cents, never built from a float64. Zero and
// negative values are valid; rejecting them is a business rule.
type Money int64

// ErrInvalidMoney is a format error (HTTP 400).
var ErrInvalidMoney = errors.New("invalid money amount")

const moneyDecimals = 2

// ParseMoney parses -?(0|[1-9][0-9]*)(\.[0-9]{1,2})? into cents, with
// overflow checks.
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

	// "12.3" → "1230".
	cents := intPart + fracPart + strings.Repeat("0", moneyDecimals-len(fracPart))

	// Accumulated as negative so MinInt64 is reachable too.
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

// UnmarshalJSON reads the raw token with ParseMoney (no float64).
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
