package shared

import "testing"

func TestCurrencyInUse(t *testing.T) {
	for code, used := range map[string]bool{"IDR": true, "USD": true, "SGD": true, "EUR": true, "usd": false, "DEM": false, "XXX": false, "XAU": false, "XTS": false, "QQQ": false, "": false, "DOLLAR": false} {
		if got := CurrencyInUse(code); got != used {
			t.Errorf("CurrencyInUse(%q) = %v", code, got)
		}
	}
}
