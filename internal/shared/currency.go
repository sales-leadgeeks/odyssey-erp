package shared

import "golang.org/x/text/currency"

// CurrencyInUse says whether a code of three capital letters is money that people pay with today: not gold, a test, or a
// currency that is gone.
func CurrencyInUse(code string) bool {
	unit, err := currency.ParseISO(code)
	if err != nil || unit.String() != code {
		return false
	}
	for used := currency.Query(); used.Next(); {
		if used.Unit() == unit {
			return true
		}
	}
	return false
}
