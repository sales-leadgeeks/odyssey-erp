package journals

import (
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
)

func TestPostingValidationAcceptsExactDecimalLines(t *testing.T) {
	in := PostingInput{CompanyID: 1, PeriodID: 1, SourceModule: "FX", SourceID: uuid.New(), Lines: []PostingLineInput{
		{AccountID: 1, DebitDecimal: fx.MustDecimal("0.10")},
		{AccountID: 2, CreditDecimal: fx.MustDecimal("0.10")},
	}}
	if err := in.Validate(); err != nil {
		t.Fatal(err)
	}
}

// TestAnEntryHasOneCompany, or is between companies and names one on every line.
func TestAnEntryHasOneCompany(t *testing.T) {
	first, second := int64(1), int64(2)
	entry := func(company int64, group bool, lines ...*int64) PostingInput {
		in := PostingInput{CompanyID: company, Group: group, PeriodID: 1, SourceModule: "X", SourceID: uuid.New()}
		for i, own := range lines {
			line := PostingLineInput{AccountID: 1, CompanyID: own}
			if line.Debit = 5; i%2 == 1 {
				line.Debit, line.Credit = 0, 5
			}
			in.Lines = append(in.Lines, line)
		}
		return in
	}
	for name, in := range map[string]PostingInput{
		"none": entry(0, false, nil, nil), "only on the lines": entry(0, false, &first, &first), "a line of another": entry(1, false, &first, &second),
		"group with a company": entry(1, true, &first, &second), "group without one on a line": entry(0, true, &first, nil),
	} {
		if err := in.Validate(); !errors.Is(err, shared.ErrCompanyRequired) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, in := range map[string]PostingInput{"one": entry(1, false, nil, &first), "group": entry(0, true, &first, &second)} {
		if err := in.Validate(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	in := entry(1, false, nil, nil)
	if got := in.stamped(); *got.Lines[0].CompanyID != 1 || *got.Lines[1].CompanyID != 1 || in.Lines[0].CompanyID != nil {
		t.Errorf("stamped lines = %#v", got.Lines)
	}
}
