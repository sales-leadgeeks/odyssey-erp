package journals

import (
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
)

// PostingLineInput describes a journal line for posting request.
type PostingLineInput struct {
	AccountID int64
	Debit     float64
	Credit    float64
	// DebitDecimal/CreditDecimal are the exact NUMERIC boundary for new
	// accounting flows. Debit/Credit remain legacy UI/API compatibility fields.
	DebitDecimal  fx.Decimal
	CreditDecimal fx.Decimal
	CompanyID     *int64
	BranchID      *int64
	Warehouse     *int64
	DepartmentID  *int64
	CostCenterID  *int64
}

// PostingInput groups fields required to create a journal entry.
type PostingInput struct {
	// CompanyID is whose entry it is; lines without a company take it over. Every entry
	// has one, except those of a Group.
	CompanyID int64
	// Group marks an entry between companies, such as an elimination. It belongs to
	// none of them, and every line names its own.
	Group bool
	// BranchID and Warehouse say where it happened, for lines that do not say it.
	BranchID, Warehouse *int64
	// reversal takes an entry back on its own accounts, whatever they are by now.
	reversal     bool
	PeriodID     int64
	Date         time.Time
	SourceModule string
	SourceID     uuid.UUID
	Memo         string
	PostedBy     int64
	// OpenPeriodOnly refuses a soft-closed period, which otherwise still takes
	// adjustments.
	OpenPeriodOnly bool
	Lines          []PostingLineInput
}

// stamped returns the input with the company of the entry on every line, and its place on those without one.
func (in PostingInput) stamped() PostingInput {
	if in.Group {
		return in
	}
	lines := slices.Clone(in.Lines)
	for i := range lines {
		lines[i].CompanyID = &in.CompanyID
		if lines[i].BranchID == nil && lines[i].Warehouse == nil {
			lines[i].BranchID, lines[i].Warehouse = in.BranchID, in.Warehouse
		}
	}
	in.Lines = lines
	return in
}

// books returns the companies in whose books the entry is.
func (in PostingInput) books() []int64 {
	if !in.Group {
		return []int64{in.CompanyID}
	}
	var companies []int64
	for _, line := range in.Lines {
		if line.CompanyID != nil && !slices.Contains(companies, *line.CompanyID) {
			companies = append(companies, *line.CompanyID)
		}
	}
	return companies
}

// Validate ensures posting input meets minimum criteria.
func (in PostingInput) Validate() error {
	if in.PeriodID == 0 {
		return errors.New("accounting: period required")
	}
	if len(in.Lines) < 2 {
		return shared.ErrTooFewLines
	}
	if in.Group == (in.CompanyID > 0) {
		return shared.ErrCompanyRequired
	}
	for _, line := range in.Lines {
		own := line.CompanyID != nil && *line.CompanyID > 0
		if in.Group && !own || !in.Group && own && *line.CompanyID != in.CompanyID {
			return shared.ErrCompanyRequired
		}
	}
	var debit, credit fx.Decimal
	for idx, line := range in.Lines {
		if line.AccountID == 0 {
			return fmt.Errorf("accounting: line %d missing account", idx)
		}
		lineDebit, lineCredit := line.DebitDecimal, line.CreditDecimal
		var err error
		if lineDebit.IsZero() {
			if lineDebit, err = fx.ParseDecimal(fmt.Sprintf("%.2f", line.Debit)); err != nil {
				return fmt.Errorf("accounting: line %d debit is not a number", idx)
			}
		}
		if lineCredit.IsZero() {
			if lineCredit, err = fx.ParseDecimal(fmt.Sprintf("%.2f", line.Credit)); err != nil {
				return fmt.Errorf("accounting: line %d credit is not a number", idx)
			}
		}
		if lineDebit.Cmp(fx.MustDecimal("0")) < 0 || lineCredit.Cmp(fx.MustDecimal("0")) < 0 {
			return fmt.Errorf("accounting: line %d negative amount", idx)
		}
		if lineDebit.Cmp(fx.MustDecimal("0")) > 0 && lineCredit.Cmp(fx.MustDecimal("0")) > 0 {
			return fmt.Errorf("accounting: line %d cannot be both debit and credit", idx)
		}
		debit = debit.Add(lineDebit)
		credit = credit.Add(lineCredit)
	}
	if debit.Cmp(credit) != 0 {
		return shared.ErrUnbalanced
	}
	if in.SourceModule == "" {
		return errors.New("accounting: source module required")
	}
	if in.SourceID == uuid.Nil {
		return errors.New("accounting: source id required")
	}
	return nil
}

// VoidInput wraps parameters for voiding.
// CompanyID is the caller's active company (required, > 0); entries whose
// lines belong to another company are reported as not found.
type VoidInput struct {
	EntryID   int64
	CompanyID int64
	ActorID   int64
	Reason    string
}

// ReverseInput wraps parameters for reversal. CompanyID is the caller's active
// company (required, > 0). Override is kept for completeness; no web caller
// sets it, so a LOCKED original period is always rejected.
type ReverseInput struct {
	EntryID    int64
	CompanyID  int64
	ActorID    int64
	Memo       string
	Override   bool
	TargetDate *time.Time
}
