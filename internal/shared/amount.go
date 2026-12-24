package shared

import (
	"errors"
	"math"
	"regexp"
	"strconv"
	"strings"
)

// ErrInvalidAmount reports text that is not a plain decimal number.
var ErrInvalidAmount = errors.New("invalid amount")

func init() {
	RegisterUserSafeMessage(ErrInvalidAmount, "Masukkan angka biasa, misalnya 1250.50 / Enter a plain number, such as 1250.50")
}

// plainDecimal leaves out what the parsers of Go accept beyond a number a
// person types: NaN, Inf, exponents, hexadecimal, fractions, underscores.
var plainDecimal = regexp.MustCompile(`^-?[0-9]{1,18}(\.[0-9]{1,10})?$`)

// ParseAmountText validates a decimal typed into a form and returns it
// unchanged, for exact decimal types. Blank text is ErrInvalidAmount.
func ParseAmountText(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if !plainDecimal.MatchString(raw) {
		return "", ErrInvalidAmount
	}
	return raw, nil
}

// ParseAmount is ParseAmountText for callers that still work in float64. The
// result is always finite.
func ParseAmount(raw string) (float64, error) {
	text, err := ParseAmountText(raw)
	if err != nil {
		return 0, err
	}
	value, err := strconv.ParseFloat(text, 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
		return 0, ErrInvalidAmount
	}
	return value, nil
}

// ParseOptionalAmount is ParseAmount where blank means zero.
func ParseOptionalAmount(raw string) (float64, error) {
	if strings.TrimSpace(raw) == "" {
		return 0, nil
	}
	return ParseAmount(raw)
}
