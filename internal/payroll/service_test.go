package payroll

import (
	"context"
	"errors"
	"github.com/jackc/pgx/v5"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/journals"
	"github.com/odyssey-erp/odyssey-erp/internal/approvals"
	"github.com/stretchr/testify/require"
)

type storeFake struct {
	run          Run
	approvalID   int64
	posted       int
	lines        []RunLine
	groups       []PostingGroup
	payments     []PaymentInstruction
	rejectedBy   int64
	rejectNote   string
	payslipActor int64
	payslipStaff bool
	payslipLine  RunLine
	payslipErr   error
}

func (s *storeFake) CreateDraft(context.Context, int64, int64, int64) (Run, error) { return s.run, nil }
func (s *storeFake) Calculate(ctx context.Context, companyID, _ int64) (Run, error) {
	return s.GetRun(ctx, companyID, 0)
}
func (s *storeFake) GetRun(_ context.Context, companyID, _ int64) (Run, error) {
	if s.run.CompanyID != companyID {
		return Run{}, pgx.ErrNoRows
	}
	return s.run, nil
}
func (s *storeFake) ListRuns(context.Context, int64) ([]Run, error)     { return []Run{s.run}, nil }
func (s *storeFake) Discard(context.Context, int64, int64, int64) error { return nil }
func (s *storeFake) Submit(_ context.Context, _, _ int64, _ string, submit func(pgx.Tx, Run) (int64, error)) error {
	id, err := submit(nil, s.run)
	if err != nil {
		return err
	}
	s.approvalID = id
	s.run.Status = StatusApproval
	return nil
}
func (s *storeFake) ResetRejected(_ context.Context, _, _, actorID int64, note string) error {
	s.run.Status = StatusDraft
	s.rejectedBy, s.rejectNote = actorID, note
	return nil
}
func (s *storeFake) Post(_ context.Context, _, _ int64, journal func(pgx.Tx, Posting) (int64, error)) (Run, []RunLine, error) {
	if s.run.Status == StatusPosted {
		return s.run, nil, nil
	}
	if s.run.Status != StatusApproval {
		return Run{}, nil, ErrInvalidState
	}
	groups := s.groups
	if groups == nil {
		groups = []PostingGroup{{EmployerBPJS: 500000, EmployeeBPJS: 300000, Tax: 200000, OtherDeductions: 100000, Net: 9400000}}
	}
	entry, err := journal(nil, Posting{Run: s.run, Groups: groups, Accounts: AccountMappings{1, 2, 3, 4, 5}, PeriodID: 9})
	if err != nil {
		return Run{}, nil, err
	}
	s.posted++
	s.run.Status, s.run.JournalEntryID = StatusPosted, &entry
	return s.run, s.lines, nil
}
func (s *storeFake) Pay(context.Context, int64, int64, int64, int64, time.Time, JournalPoster) error {
	return nil
}
func (s *storeFake) UndoPayment(context.Context, int64, int64, int64, string, JournalPoster) error {
	return nil
}
func (s *storeFake) BackToDraft(context.Context, int64, int64, int64, string) error { return nil }
func (s *storeFake) Reverse(context.Context, int64, int64, int64, string, JournalPoster) error {
	return nil
}
func (s *storeFake) PendingPayslips(context.Context, int64) ([]RunLine, error) { return s.lines, nil }
func (s *storeFake) Payslip(_ context.Context, _, _, actorID int64, staff bool) (RunLine, error) {
	s.payslipActor, s.payslipStaff = actorID, staff
	return s.payslipLine, s.payslipErr
}
func (s *storeFake) PaymentInstructions(context.Context, int64, int64) ([]PaymentInstruction, error) {
	return s.payments, nil
}

type approvalFake struct{}

func (approvalFake) SubmitTx(context.Context, pgx.Tx, approvals.Submission) (approvals.Request, func(context.Context), error) {
	return approvals.Request{ID: 44}, func(context.Context) {}, nil
}

func (approvalFake) DecideDocument(context.Context, int64, string, int64, int64, string, string) (approvals.DecisionResult, error) {
	return approvals.DecisionResult{}, nil
}

type approvalCapture struct {
	approvalFake
	submission approvals.Submission
}

func (a *approvalCapture) SubmitTx(_ context.Context, _ pgx.Tx, submission approvals.Submission) (approvals.Request, func(context.Context), error) {
	a.submission = submission
	return approvals.Request{ID: 44}, func(context.Context) {}, nil
}

type ledgerFake struct {
	calls int
	input journals.PostingInput
}
type deliveryFake struct {
	calls  int
	failAt int
}

func (d *deliveryFake) EnqueuePayslip(context.Context, RunLine) error {
	d.calls++
	if d.calls == d.failAt {
		return errors.New("queue unavailable")
	}
	return nil
}

func (l *ledgerFake) PostJournalInTx(_ context.Context, _ pgx.Tx, in journals.PostingInput) (journals.JournalEntry, error) {
	l.calls++
	l.input = in
	return journals.JournalEntry{ID: 88}, nil
}

func (l *ledgerFake) ReverseSourceInTx(context.Context, pgx.Tx, journals.SourceReversal) (journals.JournalEntry, error) {
	return journals.JournalEntry{ID: 89}, nil
}

func TestPayrollApprovalAndRepeatedPostIdempotency(t *testing.T) {
	runUUID := uuid.NewSHA1(uuid.Nil, []byte("payroll:1:2"))
	store := &storeFake{run: Run{ID: 7, CompanyID: 1, PeriodID: 2, RunUUID: runUUID, Status: StatusDraft, Gross: 10000000, PeriodCode: "2026-07", PayDate: time.Date(2026, 7, 25, 0, 0, 0, 0, time.UTC)}}
	ledger := &ledgerFake{}
	service := NewService(store, approvalFake{}, ledger, nil)
	run, err := service.Submit(context.Background(), 1, 7, 3, "seen")
	require.NoError(t, err)
	require.Equal(t, StatusApproval, run.Status)
	require.Equal(t, int64(44), store.approvalID)
	run, err = service.Post(context.Background(), 1, 7, 3)
	require.NoError(t, err)
	require.Equal(t, StatusPosted, run.Status)
	_, err = service.Post(context.Background(), 1, 7, 3)
	require.NoError(t, err)
	require.Equal(t, 1, ledger.calls)
	require.Equal(t, 1, store.posted)
	require.Equal(t, runUUID, ledger.input.SourceID)
}

func TestPayrollApprovalAndPostingRecordActors(t *testing.T) {
	run := Run{ID: 7, CompanyID: 1, PeriodID: 2, RunUUID: uuid.New(), Status: StatusDraft, Gross: 10000000, PeriodCode: "2026-07", PayDate: time.Now()}
	store := &storeFake{run: run}
	approval := &approvalCapture{}
	ledger := &ledgerFake{}
	service := NewService(store, approval, ledger, nil)
	_, err := service.Submit(context.Background(), 1, 7, 55, "seen")
	require.NoError(t, err)
	require.Equal(t, int64(55), approval.submission.RequesterID)
	require.Equal(t, "PAYROLL", approval.submission.Module)
	require.Equal(t, float64(10000000), approval.submission.Amount)
	_, err = service.Post(context.Background(), 1, 7, 77)
	require.NoError(t, err)
	require.Equal(t, int64(77), ledger.input.PostedBy)
}

func TestPayrollJournalIsBalanced(t *testing.T) {
	store := &storeFake{run: Run{ID: 7, CompanyID: 1, RunUUID: uuid.New(), Status: StatusApproval, PeriodCode: "P", PayDate: time.Now()}}
	ledger := &ledgerFake{}
	_, err := NewService(store, nil, ledger, nil).Post(context.Background(), 1, 7, 3)
	require.NoError(t, err)
	var debit, credit float64
	for _, line := range ledger.input.Lines {
		debit += line.Debit
		credit += line.Credit
	}
	require.Equal(t, debit, credit)
}

func TestPayrollJournalBalancesEachDepartmentAndCostCenter(t *testing.T) {
	department1, department2 := int64(10), int64(20)
	costCenter1, costCenter2 := int64(11), int64(21)
	store := &storeFake{
		run: Run{ID: 7, CompanyID: 1, RunUUID: uuid.New(), Status: StatusApproval, PeriodCode: "P", PayDate: time.Now()},
		groups: []PostingGroup{
			{DepartmentID: &department1, CostCenterID: &costCenter1, EmployerBPJS: 500000, EmployeeBPJS: 300000, Tax: 200000, OtherDeductions: 100000, Net: 9400000},
			{DepartmentID: &department2, CostCenterID: &costCenter2, EmployerBPJS: 300000, EmployeeBPJS: 180000, Tax: 120000, OtherDeductions: 50000, Net: 5650000},
		},
	}
	ledger := &ledgerFake{}
	_, err := NewService(store, nil, ledger, nil).Post(context.Background(), 1, 7, 3)
	require.NoError(t, err)
	require.Len(t, ledger.input.Lines, 10)
	for groupIndex, group := range store.groups {
		lines := ledger.input.Lines[groupIndex*5 : groupIndex*5+5]
		var debit, credit float64
		for _, line := range lines {
			debit += line.Debit
			credit += line.Credit
			require.Equal(t, group.DepartmentID, line.DepartmentID)
			require.Equal(t, group.CostCenterID, line.CostCenterID)
		}
		require.Equal(t, debit, credit)
	}
}

func TestPostedPayslipEnqueueCanBeRetried(t *testing.T) {
	store := &storeFake{run: Run{ID: 7, CompanyID: 1, RunUUID: uuid.New(), Status: StatusApproval, PeriodCode: "P", PayDate: time.Now()}, lines: []RunLine{{PayslipID: 9}, {PayslipID: 10}}}
	delivery := &deliveryFake{failAt: 1}
	service := NewService(store, nil, &ledgerFake{}, delivery)
	_, err := service.Post(context.Background(), 1, 7, 3)
	require.NoError(t, err)
	require.Equal(t, StatusPosted, store.run.Status)
	require.Equal(t, 2, delivery.calls)
}

func TestRejectedApprovalPersistsActorAndNote(t *testing.T) {
	current := int64(44)
	company := int64(1)
	store := &storeFake{run: Run{ID: 7, CompanyID: 1, Status: StatusApproval, ApprovalRequestID: &current}}
	service := NewService(store, nil, nil, nil)
	// A decision about figures that have been submitted again since.
	require.NoError(t, service.FinalizeApproval(context.Background(), approvals.Request{ID: 43, DocumentID: 7, CompanyID: &company}, approvals.StatusRejected, 12, "old"))
	require.Zero(t, store.rejectedBy)
	require.ErrorIs(t, service.FinalizeApproval(context.Background(), approvals.Request{ID: 43, DocumentID: 7, CompanyID: &company}, approvals.StatusApproved, 12, "old"), ErrInvalidState)
	err := service.FinalizeApproval(context.Background(), approvals.Request{ID: 44, DocumentID: 7, CompanyID: &company}, approvals.StatusRejected, 12, "incorrect allowance")
	require.NoError(t, err)
	require.Equal(t, int64(12), store.rejectedBy)
	require.Equal(t, "incorrect allowance", store.rejectNote)
}

func TestBankCSVRequiresPostedRunAndConcealsNoEmployeeData(t *testing.T) {
	store := &storeFake{run: Run{ID: 7, CompanyID: 1, Status: StatusPosted}, payments: []PaymentInstruction{{
		EmployeeNumber: "E-01", EmployeeName: "Ayu", BankCode: "BCA", AccountNumber: "123", AccountName: "Ayu", Amount: 9000000,
	}}}
	data, err := NewService(store, nil, nil, nil).BankCSV(context.Background(), 1, 7)
	require.NoError(t, err)
	require.Contains(t, string(data), "employee_number,employee_name,bank_code,account_number,account_name,amount,currency")
	require.Contains(t, string(data), "E-01,Ayu,BCA,123,Ayu,9000000,IDR")

	store.run.Status = StatusApproval
	_, err = NewService(store, nil, nil, nil).BankCSV(context.Background(), 1, 7)
	require.ErrorIs(t, err, ErrInvalidState)

	store.run.Status = StatusPosted
	store.payments[0].AccountNumber = ""
	_, err = NewService(store, nil, nil, nil).BankCSV(context.Background(), 1, 7)
	require.ErrorIs(t, err, ErrConfiguration)
}

func TestPayslipAccessPassesActorAndStaffScopeToStore(t *testing.T) {
	store := &storeFake{payslipLine: RunLine{EmployeeID: 8}}
	line, err := NewService(store, nil, nil, nil).Payslip(context.Background(), 1, 5, 42, false)
	require.NoError(t, err)
	require.Equal(t, int64(8), line.EmployeeID)
	require.Equal(t, int64(42), store.payslipActor)
	require.False(t, store.payslipStaff)

	_, err = NewService(store, nil, nil, nil).Payslip(context.Background(), 1, 5, 99, true)
	require.NoError(t, err)
	require.Equal(t, int64(99), store.payslipActor)
	require.True(t, store.payslipStaff)
}

func TestPayslipOutboxContinuesAfterFailure(t *testing.T) {
	store := &storeFake{lines: []RunLine{{PayslipID: 1}, {PayslipID: 2}}}
	delivery := &deliveryFake{failAt: 1}
	err := NewOutboxDispatcher(store, delivery).DispatchPending(context.Background())
	require.Error(t, err)
	require.Equal(t, 2, delivery.calls)
}

func TestAnApprovalFindsTheRunOfItsCompany(t *testing.T) {
	current, other := int64(44), int64(2)
	store := &storeFake{run: Run{ID: 7, CompanyID: 1, Status: StatusApproval, ApprovalRequestID: &current}}
	service := NewService(store, nil, nil, nil)
	require.ErrorIs(t, service.FinalizeApproval(context.Background(), approvals.Request{ID: 44, DocumentID: 7, CompanyID: &other}, approvals.StatusRejected, 12, "x"), pgx.ErrNoRows)
	require.ErrorIs(t, service.FinalizeApproval(context.Background(), approvals.Request{ID: 44, DocumentID: 7}, approvals.StatusRejected, 12, "x"), ErrInvalidState)
	require.Equal(t, StatusApproval, store.run.Status)
	_, err := service.BankCSV(context.Background(), 2, 7)
	require.ErrorIs(t, err, pgx.ErrNoRows)
}
