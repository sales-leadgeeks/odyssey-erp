// Package forecasting says how much money a company will have on its bank accounts in the coming weeks: what is there
// today, what the books expect to come and to go, and what people add to that in scenarios.
//
// Where the books cannot tell, money that goes out counts and money that comes in does not; whatever is left out or
// cannot be known is said with the run (Remark).
package forecasting

import (
	"context"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/finance/automation"
)

type SourceType string
type Certainty string

const (
	SourceTypeBankBalance SourceType = "BANK_BALANCE"
	// SourceTypeBankTwice takes rows of a statement off that are the same money as an entry that was recorded before.
	SourceTypeBankTwice SourceType = "BANK_TWICE"
	// SourceTypeUnseenPayment is money that somebody recorded as paid, and no row of a bank account shows yet.
	SourceTypeUnseenPayment SourceType = "UNSEEN_PAYMENT"

	SourceTypeBankMovement     SourceType = "BANK_MOVEMENT" // recorded for a day to come
	SourceTypeOpenAR           SourceType = "OPEN_AR"
	SourceTypeSalesOrder       SourceType = "SALES_ORDER"
	SourceTypeTillMoney        SourceType = "TILL_MONEY"
	SourceTypePostedAP         SourceType = "POSTED_AP"
	SourceTypeApprovedPayment  SourceType = "APPROVED_PAYMENT"
	SourceTypeApprovedPO       SourceType = "APPROVED_PO"
	SourceTypeApprovedPayroll  SourceType = "APPROVED_PAYROLL"
	SourceTypeExpenseClaim     SourceType = "EXPENSE_CLAIM"
	SourceTypeTaxObligation    SourceType = "TAX_OBLIGATION"
	SourceTypeManualAdjustment SourceType = "MANUAL_ADJUSTMENT"

	CertaintyCommitted Certainty = "COMMITTED"
	CertaintyProbable  Certainty = "PROBABLE"
)

// opening says whether money of a type is there, or gone, when the forecast begins.
func (t SourceType) opening() bool {
	return t == SourceTypeBankBalance || t == SourceTypeBankTwice || t == SourceTypeUnseenPayment
}

// ExpectedCashFlow is money that is there, or that is expected to come or, below zero, to go.
type ExpectedCashFlow struct {
	SourceType SourceType
	SourceRef  string // names the document, so that nothing counts twice
	Label      string // its number or name
	Amount     automation.ExactAmount
	Currency   string
	Date       time.Time
	DueOn      time.Time // when it was due, if that is over; the last movement of a bank account
	Certainty  Certainty
	Note       string // why it is unusual, see the notes of books.go
}

// Remark says what the figures leave out, or what may be wrong with them.
type Remark struct {
	Code    string            `json:"code"`
	Count   int               `json:"count"`
	Amounts map[string]string `json:"amounts,omitempty"` // by currency
	Names   []string          `json:"names,omitempty"`   // the first few
}

// Reading is what the books of a company say at one moment.
type Reading struct {
	BaseCurrency string
	Flows        []ExpectedCashFlow
	Remarks      []Remark
}

// Source reads the books of a company for a scenario: from is today, and until the first day that is too far away.
type Source interface {
	Read(ctx context.Context, companyID, scenarioID int64, from, until time.Time) (Reading, error)
}

// ForecastSourceLine is a line of a run. Amount is text, so that nobody has to round it.
type ForecastSourceLine struct {
	ID            int64      `json:"id"`
	RunID         int64      `json:"run_id"`
	DailyBucketID int64      `json:"daily_bucket_id"`
	SourceType    string     `json:"source_type"`
	SourceRef     string     `json:"source_ref"`
	Label         string     `json:"label"`
	Amount        string     `json:"amount"`
	Currency      string     `json:"currency"`
	ExpectedDate  time.Time  `json:"expected_date"`
	DueOn         *time.Time `json:"due_on,omitempty"`
	Certainty     string     `json:"certainty"`
	Note          string     `json:"note,omitempty"`
}
