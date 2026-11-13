package fixedassets

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/journals"
)

var (
	// ErrInvalidDisposalInput reports a disposal request with a missing id,
	// a negative amount or a zero date.
	ErrInvalidDisposalInput = errors.New("fixed assets: invalid disposal input")
	// ErrAssetNotFound reports an asset that does not exist in the company.
	ErrAssetNotFound = errors.New("fixed assets: asset not found")
	// ErrAlreadyDisposed reports an asset that is already disposed.
	ErrAlreadyDisposed = errors.New("fixed assets: asset already disposed")
	// ErrInvalidDisposalDate reports a disposal date before the in-service
	// date or before depreciation already booked for the asset.
	ErrInvalidDisposalDate = errors.New("fixed assets: invalid disposal date")
	// ErrNoOpenPeriod reports that no open ledger period (known to close
	// management) covers the disposal date.
	ErrNoOpenPeriod = errors.New("fixed assets: no open period for date")
	// ErrCashAccountRequired reports proceeds without a cash proceeds account.
	ErrCashAccountRequired = errors.New("fixed assets: cash proceeds account is required")
	// ErrGainAccountRequired reports a disposal gain without a gain account.
	ErrGainAccountRequired = errors.New("fixed assets: disposal gain account is required")
	// ErrLossAccountRequired reports a disposal loss without a loss account.
	ErrLossAccountRequired = errors.New("fixed assets: disposal loss account is required")
	// ErrInvalidAmount reports a money value that is not a non-negative
	// decimal with at most two fractional digits.
	ErrInvalidAmount = errors.New("fixed assets: invalid amount")
)

// disposalAccounts holds the category accounts used by a disposal journal.
// A zero id means the account is not configured.
type disposalAccounts struct {
	Asset       int64
	Accumulated int64
	Cash        int64
	Gain        int64
	Loss        int64
}

// disposalLines builds the derecognition journal lines. All arithmetic is on
// integer cents; amounts are converted to the float64 posting fields only when
// each line is emitted, so debits equal credits by construction.
func disposalLines(costCents, accumulatedCents, proceedsCents int64, acc disposalAccounts) ([]journals.PostingLineInput, error) {
	if costCents < 0 || accumulatedCents < 0 || proceedsCents < 0 {
		return nil, ErrInvalidDisposalInput
	}
	if proceedsCents > 0 && acc.Cash <= 0 {
		return nil, ErrCashAccountRequired
	}
	difference := proceedsCents - (costCents - accumulatedCents)
	if difference > 0 && acc.Gain <= 0 {
		return nil, ErrGainAccountRequired
	}
	if difference < 0 && acc.Loss <= 0 {
		return nil, ErrLossAccountRequired
	}
	lines := make([]journals.PostingLineInput, 0, 4)
	if accumulatedCents > 0 {
		lines = append(lines, journals.PostingLineInput{AccountID: acc.Accumulated, Debit: centsToFloat(accumulatedCents)})
	}
	if costCents > 0 {
		lines = append(lines, journals.PostingLineInput{AccountID: acc.Asset, Credit: centsToFloat(costCents)})
	}
	if proceedsCents > 0 {
		lines = append(lines, journals.PostingLineInput{AccountID: acc.Cash, Debit: centsToFloat(proceedsCents)})
	}
	switch {
	case difference > 0:
		lines = append(lines, journals.PostingLineInput{AccountID: acc.Gain, Credit: centsToFloat(difference)})
	case difference < 0:
		lines = append(lines, journals.PostingLineInput{AccountID: acc.Loss, Debit: centsToFloat(-difference)})
	}
	return lines, nil
}

func centsToFloat(c int64) float64 { return float64(c) / 100 }

// formatCents renders non-negative cents as an exact decimal string.
func formatCents(c int64) string {
	sign := ""
	if c < 0 {
		sign, c = "-", -c
	}
	return fmt.Sprintf("%s%d.%02d", sign, c/100, c%100)
}

// ParseCents converts a form money value into integer cents. It accepts a
// non-negative decimal with at most two fractional digits ("0" is a valid
// amount) and rejects empty input, signs, exponents and extra precision.
func ParseCents(value string) (int64, error) { return parseCents(value) }

// maxAmountCents is the largest value a NUMERIC(14,2) column holds.
const maxAmountCents = 99_999_999_999_999

// parseCents follows the exact-decimal approach of exactTreasuryMoney: the
// scale is read from the text itself, never through float64.
func parseCents(value string) (int64, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, ErrInvalidAmount
	}
	whole, frac := value, ""
	if dot := strings.IndexByte(value, '.'); dot >= 0 {
		whole, frac = value[:dot], value[dot+1:]
		if frac == "" {
			return 0, ErrInvalidAmount
		}
	}
	if len(frac) > 2 || whole == "" || !allDigits(whole) || !allDigits(frac) {
		return 0, ErrInvalidAmount
	}
	for len(frac) < 2 {
		frac += "0"
	}
	cents, err := strconv.ParseInt(whole+frac, 10, 64)
	if err != nil || cents > maxAmountCents {
		return 0, ErrInvalidAmount
	}
	return cents, nil
}

func allDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
