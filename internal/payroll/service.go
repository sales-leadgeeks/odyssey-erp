package payroll

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"github.com/jackc/pgx/v5"
	"strconv"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/journals"
	"github.com/odyssey-erp/odyssey-erp/internal/approvals"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

var (
	ErrInvalidState  = errors.New("payroll: invalid run state")
	ErrConfiguration = errors.New("payroll: regulatory or account configuration incomplete")
	ErrUnauthorized  = errors.New("payroll: payslip access denied")

	ErrPayslipNotFound = errors.New("payroll: payslip not found")

	ErrNoRules            = errors.New("payroll: no reviewed tax or BPJS rules")
	ErrNoPolicy           = errors.New("payroll: the company has no payroll rules")
	ErrNoAccounts         = errors.New("payroll: account mappings are missing")
	ErrNoAccountingPeriod = errors.New("payroll: no accounting period for the pay day")
	ErrNobody             = errors.New("payroll: nobody to pay")
	ErrRunExists          = errors.New("payroll: the period has a run")
	ErrPeriodDone         = errors.New("payroll: the period is not open")
	ErrWasSubmitted       = errors.New("payroll: the run was submitted before")
	ErrFiguresChanged     = errors.New("payroll: the figures have changed")
	ErrOtherJournal       = errors.New("payroll: the journal of the run has another amount")
)

func init() {
	for err, message := range map[error]string{
		ErrInvalidState:       "Tidak bisa pada status ini; muat ulang halaman untuk melihatnya / Not possible in this status; reload the page to see it",
		ErrNoRules:            "Belum ada tarif pajak atau BPJS yang sudah ditinjau untuk hari pembayaran ini / There are no reviewed tax or BPJS rates for this pay day",
		ErrNoPolicy:           "Isi dahulu aturan penggajian perusahaan untuk hari pembayaran ini di pengaturan / First enter the payroll rules of the company for this pay day in the settings",
		ErrNoAccounts:         "Lengkapi dahulu lima akun penggajian di pengaturan / First complete the five payroll accounts in the settings",
		ErrNoAccountingPeriod: "Belum ada periode akuntansi yang terbuka untuk hari pembayaran ini / No accounting period is open for this pay day",
		ErrNobody:             "Tidak ada karyawan dengan gaji yang berlaku pada hari pembayaran ini / No employee has a salary that holds on this pay day",
		ErrRunExists:          "Periode ini sudah mempunyai penggajian / This period has a payroll run already",
		ErrPeriodDone:         "Periode ini sudah selesai / This period is done",
		ErrWasSubmitted:       "Penggajian ini pernah diajukan dan ditolak, jadi tetap disimpan; perbaiki dan hitung lagi / This run was submitted and rejected, so it is kept; correct it and calculate again",
		ErrFiguresChanged:     "Angkanya dihitung ulang dan berubah. Periksa dahulu, lalu ajukan lagi. / The figures were calculated again and have changed. Check them, then submit again.",
		ErrOtherJournal:       "Jurnal penggajian ini sudah ada dengan jumlah lain; hubungi bagian akuntansi / A journal of this run exists with another amount; ask accounting",
		ErrNoAnnualRules:      "Untuk Desember, atau bila ada yang berhenti, isi dahulu aturan PPh 21 setahun di pengaturan dan minta orang lain meninjaunya / For December, or when somebody leaves, first enter the rules for the annual PPh 21 in the settings and have somebody else review them",
		ErrPeriodOverlap:      "Periode ini bertumpang tindih dengan periode lain / This period overlaps another one",
		ErrConfiguration:      "Pengaturan penggajian belum lengkap / The payroll settings are not complete",
	} {
		shared.RegisterUserSafeMessage(err, message)
	}
}

type Service struct {
	store     Store
	approvals ApprovalEngine
	ledger    JournalPoster
	delivery  PayslipDelivery
}

func NewService(store Store, approvalEngine ApprovalEngine, ledger JournalPoster, delivery PayslipDelivery) *Service {
	return &Service{store: store, approvals: approvalEngine, ledger: ledger, delivery: delivery}
}

func (s *Service) CreateDraft(ctx context.Context, companyID, periodID, actorID int64) (Run, error) {
	if companyID <= 0 || periodID <= 0 || actorID <= 0 {
		return Run{}, ErrInvalidInput
	}
	return s.store.CreateDraft(ctx, companyID, periodID, actorID)
}

func (s *Service) Calculate(ctx context.Context, companyID, runID int64) (Run, error) {
	if companyID <= 0 || runID <= 0 {
		return Run{}, ErrInvalidInput
	}
	return s.store.Calculate(ctx, companyID, runID)
}

// Submit asks for the approval of a draft with the figures that the actor has seen (Detail.Figures).
func (s *Service) Submit(ctx context.Context, companyID, runID, actorID int64, seen string) (Run, error) {
	if s.approvals == nil {
		return Run{}, ErrInvalidState
	}
	var notify func(context.Context)
	err := s.store.Submit(ctx, companyID, runID, seen, func(tx pgx.Tx, run Run) (int64, error) {
		request, tell, err := s.approvals.SubmitTx(ctx, tx, approvals.Submission{Module: "PAYROLL", DocumentID: run.ID, RequesterID: actorID, CompanyID: &run.CompanyID, Amount: float64(run.Gross)})
		notify = tell
		return request.ID, err
	})
	if err != nil {
		return Run{}, err
	}
	notify(ctx)
	return s.store.GetRun(ctx, companyID, runID)
}

// Discard deletes a draft that nobody has decided about.
func (s *Service) Discard(ctx context.Context, companyID, runID, actorID int64) error {
	return s.store.Discard(ctx, companyID, runID, actorID)
}

// Finish posts a run that was approved but could not be posted then.
func (s *Service) Finish(ctx context.Context, companyID, runID, actorID int64) error {
	if s.approvals == nil {
		return ErrInvalidState
	}
	if _, err := s.store.GetRun(ctx, companyID, runID); err != nil {
		return err
	}
	_, err := s.approvals.DecideDocument(ctx, companyID, "PAYROLL", runID, actorID, "approve", "")
	return err
}

// FinalizeApproval implements approvals.Finalizer. Approval posts and locks the run;
// rejection returns it to draft so corrections never mutate a posted run. A
// decision only touches the run while it waits for that very request: repeated, or
// about figures that have been submitted again, it has nothing left to do.
func (s *Service) FinalizeApproval(ctx context.Context, request approvals.Request, status string, actorID int64, note string) error {
	if request.CompanyID == nil { // every release has asked with it
		return ErrInvalidState
	}
	companyID := *request.CompanyID
	run, err := s.store.GetRun(ctx, companyID, request.DocumentID)
	if err != nil {
		return err
	}
	if run.Status != StatusApproval || run.ApprovalRequestID == nil || *run.ApprovalRequestID != request.ID {
		if status == approvals.StatusRejected || run.Status == StatusPosted {
			return nil
		}
		return ErrInvalidState
	}
	if status == approvals.StatusRejected {
		return s.store.ResetRejected(ctx, companyID, request.DocumentID, actorID, note)
	}
	if status != approvals.StatusApproved {
		return ErrInvalidState
	}
	_, err = s.Post(ctx, companyID, request.DocumentID, actorID)
	return err
}

// Post books an approved run.
func (s *Service) Post(ctx context.Context, companyID, runID, actorID int64) (Run, error) {
	run, lines, err := s.store.Post(ctx, companyID, runID, func(tx pgx.Tx, posting Posting) (int64, error) {
		if s.ledger == nil {
			return 0, ErrInvalidState
		}
		entry, err := s.ledger.PostJournalInTx(ctx, tx, journalOf(posting, actorID))
		return entry.ID, err
	})
	if err != nil {
		return Run{}, err
	}
	// Payslip rows are the durable outbox. Delivery failures must not turn a
	// successfully posted run into a failed request; the dispatcher retries them.
	_ = s.enqueuePayslips(ctx, run.ID, lines)
	return run, nil
}

// total is the amount of the journal of a run.
func (p Posting) total() (sum Money) {
	for _, line := range journalOf(p, 0).Lines {
		sum += Money(line.Debit)
	}
	return sum
}

func journalOf(p Posting, actorID int64) journals.PostingInput {
	company := p.Run.CompanyID
	input := journals.PostingInput{CompanyID: company, PeriodID: p.PeriodID, Date: p.Run.PayDate, SourceModule: "PAYROLL", SourceID: p.Run.RunUUID, Memo: "Payroll " + p.Run.PeriodCode, PostedBy: actorID}
	for _, group := range p.Groups {
		// What is negative, such as tax that comes back, goes to the other side.
		add := func(account int64, debit Money) {
			if debit != 0 {
				input.Lines = append(input.Lines, journals.PostingLineInput{AccountID: account, Debit: float64(max(debit, 0)), Credit: float64(max(-debit, 0)), CompanyID: &company, DepartmentID: group.DepartmentID, CostCenterID: group.CostCenterID})
			}
		}
		owed := group.Net + group.OtherDeductions
		for _, part := range group.Withheld {
			owed -= part.Amount
		}
		add(p.Accounts.SalaryExpense, group.salaries())
		add(p.Accounts.EmployerBPJSExpense, group.EmployerBPJS)
		add(p.Accounts.PayrollPayable, -owed)
		add(p.Accounts.PPh21Payable, -group.Tax)
		add(p.Accounts.BPJSPayable, -group.EmployeeBPJS-group.EmployerBPJS)
		for _, part := range group.Withheld {
			add(part.AccountID, -part.Amount)
		}
	}
	return input
}

func (s *Service) enqueuePayslips(ctx context.Context, runID int64, lines []RunLine) error {
	if s.delivery == nil {
		return nil
	}
	var err error
	if lines == nil {
		lines, err = s.store.PendingPayslips(ctx, runID)
		if err != nil {
			return err
		}
	}
	var enqueueErrors []error
	for _, line := range lines {
		if err = s.delivery.EnqueuePayslip(ctx, line); err != nil {
			enqueueErrors = append(enqueueErrors, err)
		}
	}
	return errors.Join(enqueueErrors...)
}

func (s *Service) Runs(ctx context.Context, companyID int64) ([]Run, error) {
	return s.store.ListRuns(ctx, companyID)
}
func (s *Service) Payslip(ctx context.Context, companyID, payslipID, actorID int64, payrollStaff bool) (RunLine, error) {
	if companyID <= 0 || payslipID <= 0 || actorID <= 0 {
		return RunLine{}, ErrInvalidInput
	}
	return s.store.Payslip(ctx, companyID, payslipID, actorID, payrollStaff)
}

// OwnPayslip returns a payslip to the employee whose it is, and to nobody else: Payslip answers their
// manager as well, who needs a permission for that.
func (s *Service) OwnPayslip(ctx context.Context, companyID, payslipID, userID int64) (RunLine, error) {
	line, err := s.Payslip(ctx, companyID, payslipID, userID, false)
	if err == nil && (line.UserID == nil || *line.UserID != userID) {
		return RunLine{}, ErrUnauthorized
	}
	return line, err
}

func (s *Service) BankCSV(ctx context.Context, companyID, runID int64) ([]byte, error) {
	run, err := s.store.GetRun(ctx, companyID, runID)
	if err != nil {
		return nil, err
	}
	if run.Status != StatusPosted {
		return nil, ErrInvalidState
	}
	items, err := s.store.PaymentInstructions(ctx, companyID, runID)
	if err != nil {
		return nil, err
	}
	var output bytes.Buffer
	writer := csv.NewWriter(&output)
	_ = writer.Write([]string{"employee_number", "employee_name", "bank_code", "account_number", "account_name", "amount", "currency"})
	// Whoever has no bank account is paid otherwise; the page of the run names them.
	written := 0
	for _, item := range items {
		if item.BankCode == "" || item.AccountNumber == "" || item.Amount <= 0 {
			continue
		}
		written++
		// The names come from the employees themselves.
		_ = shared.WriteCSVRow(writer, item.EmployeeNumber, item.EmployeeName, item.BankCode, item.AccountNumber, item.AccountName, strconv.FormatInt(int64(item.Amount), 10), "IDR")
	}
	if written == 0 {
		return nil, ErrConfiguration
	}
	writer.Flush()
	if err = writer.Error(); err != nil {
		return nil, err
	}
	return output.Bytes(), nil
}
