package payroll

import (
	"context"
	"github.com/jackc/pgx/v5"
	"time"

	"github.com/google/uuid"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/journals"
	"github.com/odyssey-erp/odyssey-erp/internal/approvals"
)

const (
	StatusDraft    = "DRAFT"
	StatusApproval = "APPROVAL"
	StatusPosted   = "POSTED"
	StatusReversed = "REVERSED"

	KindEarning   = "EARNING"
	KindDeduction = "DEDUCTION"
)

type Run struct {
	ID, CompanyID, PeriodID                       int64
	RunUUID                                       uuid.UUID
	RunType, PeriodCode, Status                   string
	TaxRuleVersionID, BPJSRuleVersionID, PolicyID int64
	ApprovalRequestID, JournalEntryID             *int64
	PayDate                                       time.Time
	CreatedBy                                     int64
	Gross, NetPay                                 Money
	CreatedAt                                     time.Time
}

type RunLine struct {
	ID, PayslipID, RunID, EmployeeID int64
	CompanyID                        int64 // of a payslip that waits for its delivery
	EmployeeName, Email, PeriodCode  string
	UserID, ManagerUserID            *int64
	DepartmentID                     *int64
	CostCenterID                     *int64
	Result                           Result
	// Reversed says that the run was taken back.
	Reversed bool
}

type PaymentInstruction struct {
	EmployeeNumber, EmployeeName, BankCode, AccountNumber, AccountName string
	Amount                                                             Money
}

type AccountMappings struct {
	SalaryExpense, EmployerBPJSExpense, PayrollPayable, PPh21Payable, BPJSPayable int64
}

// PostingGroup is what a run costs a department.
type PostingGroup struct {
	DepartmentID, CostCenterID                            *int64
	EmployerBPJS, EmployeeBPJS, Tax, OtherDeductions, Net Money
	// Withheld is the part of the other deductions that has an account of its own.
	Withheld []Withheld
}

// Withheld is an amount that was deducted for somebody else.
type Withheld struct {
	AccountID int64
	Amount    Money
}

// salaries is the cost of a group without what the employer pays to BPJS. It is what is paid
// and withheld: a net pay that is rounded costs what is paid.
func (g PostingGroup) salaries() Money { return g.Net + g.OtherDeductions + g.EmployeeBPJS + g.Tax }

// Posting is what the journal of a run is made from.
type Posting struct {
	Run      Run
	Groups   []PostingGroup
	Accounts AccountMappings
	PeriodID int64
}

// Store keeps runs. One of another company is not found: pgx.ErrNoRows.
type Store interface {
	CreateDraft(context.Context, int64, int64, int64) (Run, error)
	Calculate(ctx context.Context, companyID, runID int64) (Run, error)
	GetRun(ctx context.Context, companyID, runID int64) (Run, error)
	ListRuns(context.Context, int64) ([]Run, error)
	// Submit moves a draft run on together with the request that submit makes on
	// the same transaction.
	Submit(ctx context.Context, companyID, runID int64, seen string, submit func(pgx.Tx, Run) (requestID int64, err error)) error
	Discard(ctx context.Context, companyID, runID, actorID int64) error
	ResetRejected(ctx context.Context, companyID, runID, actorID int64, note string) error
	// Post posts an approved run with the journal that is made on the same transaction. A
	// run that is posted already is returned without its payslips.
	Post(ctx context.Context, companyID, runID int64, journal func(pgx.Tx, Posting) (entryID int64, err error)) (Run, []RunLine, error)
	Pay(ctx context.Context, companyID, actorID, runID, bankAccountID int64, day time.Time, ledger JournalPoster) error
	UndoPayment(ctx context.Context, companyID, actorID, runID int64, reason string, ledger JournalPoster) error
	BackToDraft(ctx context.Context, companyID, actorID, runID int64, reason string) error
	Reverse(ctx context.Context, companyID, actorID, runID int64, reason string, ledger JournalPoster) error
	PendingPayslips(context.Context, int64) ([]RunLine, error)
	Payslip(ctx context.Context, companyID, payslipID, actorID int64, payrollStaff bool) (RunLine, error)
	PaymentInstructions(ctx context.Context, companyID, runID int64) ([]PaymentInstruction, error)
}

type ApprovalEngine interface {
	SubmitTx(context.Context, pgx.Tx, approvals.Submission) (approvals.Request, func(context.Context), error)
	DecideDocument(ctx context.Context, companyID int64, module string, documentID, actorID int64, decision, note string) (approvals.DecisionResult, error)
}

type JournalPoster interface {
	PostJournalInTx(context.Context, pgx.Tx, journals.PostingInput) (journals.JournalEntry, error)
	ReverseSourceInTx(context.Context, pgx.Tx, journals.SourceReversal) (journals.JournalEntry, error)
}

type PayslipDelivery interface {
	EnqueuePayslip(context.Context, RunLine) error
}

type PayslipRecord struct {
	ID         int64
	Line       RunLine
	PeriodCode string
}

// PayslipStore delivers a payslip at most once per successful commit.
//
// DeliverPayslipOnce locks the undelivered payslip row, calls deliver with the
// loaded record, and marks the payslip delivered only after deliver succeeds,
// all inside one transaction. It returns (false, nil) when the payslip is
// already delivered or is locked by another in-flight delivery, and
// ErrPayslipNotFound when the company has no payslip with that ID.
type PayslipStore interface {
	// CompanyOfPayslip answers for a task that an earlier release has queued without the company.
	CompanyOfPayslip(ctx context.Context, payslipID int64) (int64, error)
	DeliverPayslipOnce(ctx context.Context, companyID, payslipID int64, deliver func(context.Context, PayslipRecord) error) (delivered bool, err error)
}
