package treasury

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/odyssey-erp/odyssey-erp/internal/finance/automation"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// Repository is the treasury persistence port. Generated SQL types stay inside
// the PostgreSQL adapter.
type Repository interface {
	SupplierBelongsToCompany(ctx context.Context, supplierID, companyID int64) (bool, error)
	CreateSupplierBankAccount(ctx context.Context, input SupplierBankAccountCreate) (SupplierBankAccount, error)
	ChangeSupplierBankAccount(ctx context.Context, change SupplierBankAccountChange) (SupplierBankAccount, error)
	GetSupplierBankAccount(ctx context.Context, companyID, id int64) (SupplierBankAccount, error)
	ListSupplierBankAccounts(ctx context.Context, filter SupplierBankAccountFilter) ([]SupplierBankAccount, error)
	GetPaymentPolicy(ctx context.Context, companyID int64) (PaymentPolicy, error)
	APInvoiceEligibleForPayment(ctx context.Context, invoiceID, supplierID, companyID int64, currency string) (bool, error)

	CreatePaymentBatch(ctx context.Context, input PaymentBatchCreate) (PaymentBatch, error)
	GetPaymentBatch(ctx context.Context, companyID, id int64) (PaymentBatch, error)
	UpdatePaymentBatchStatus(ctx context.Context, input PaymentBatchStatusUpdate) (PaymentBatch, error)
	// ReleasePaymentBatch makes a batch editable again of which nothing went to a provider.
	ReleasePaymentBatch(ctx context.Context, companyID, id int64) error
	// CancelPaymentBatch ends a batch that has not gone out, ErrBatchOnItsWay for others, or with sent one that the
	// bank has and did not pay, ErrBatchNotExported for others.
	CancelPaymentBatch(ctx context.Context, companyID, id, actorID int64, reason string, sent bool) (PaymentBatch, error)
	UpdatePaymentBatchTotal(ctx context.Context, input PaymentBatchTotalUpdate) (PaymentBatch, error)
	UpdatePaymentBatchExport(ctx context.Context, input PaymentBatchExportUpdate) (PaymentBatch, error)
	UpdatePaymentBatchSettlement(ctx context.Context, input PaymentBatchSettlementUpdate) (PaymentBatch, error)
	// CreatePaymentBatchItem and RemovePaymentBatchItem lock the batch and make it a draft again,
	// ErrBatchOnItsWay when it has gone out.
	CreatePaymentBatchItem(ctx context.Context, input PaymentBatchItemCreate) (PaymentBatchItem, error)
	ListPaymentBatchItems(ctx context.Context, companyID, batchID int64) ([]PaymentBatchItem, error)
	RemovePaymentBatchItem(ctx context.Context, companyID, batchID, itemID, actorID int64) error
}

// APInvoiceAllocationValidator is an optional persistence capability for
// amount-aware proposal checks. The legacy eligibility method above confirms
// that an invoice is posted and unpaid, while this extension also accounts for
// active treasury proposals from the same company. Keeping it optional lets
// lightweight repositories remain source-compatible; PostgreSQL implements
// the capability at the exact NUMERIC boundary.
type APInvoiceAllocationValidator interface {
	APInvoiceAllocationAvailable(context.Context, int64, int64, int64, string, int64, Amount) (bool, error)
}

// BatchConfigurationValidator is an optional repository capability used by
// live execution paths. Keeping it separate preserves compatibility with
// lightweight in-memory repositories while PostgreSQL enforces tenant scope
// before a batch can be executed.
type BatchConfigurationValidator interface {
	PaymentConnectionBelongsToCompany(context.Context, int64, int64) (bool, error)
	SourceBankAccountBelongsToCompany(context.Context, int64, int64, string) (bool, error)
}

// SupplierPayment is what a supplier got through a batch that somebody paid at the bank.
type SupplierPayment struct {
	CompanyID, BatchID, SupplierID, ActorID int64
	Number                                  string // the same whenever it is reported
	Reference, Currency                     string
	PaidAt                                  time.Time
	SourceBankAccountID                     *int64
	Items                                   []PaymentBatchItem
}

// APService records payments in accounts payable, with their journals. Recording one again
// changes nothing.
type APService interface {
	RecordBatchPayment(ctx context.Context, payment SupplierPayment) error
}

// ExecutionEnqueuer is the narrow boundary between treasury approval and the
// finance outbox. Implementations must make enqueueing idempotent by batch and
// item identity and must not call a provider in the HTTP request.
type ExecutionEnqueuer interface {
	EnqueueBatchExecution(context.Context, int64, int64, int64) (ExecutionBatchResult, error)
}

type ExecutionBatchResult struct {
	BatchID      int64   `json:"batch_id"`
	CommandCount int     `json:"command_count"`
	CommandIDs   []int64 `json:"command_ids,omitempty"`
}

// editable reports whether payments can be added to a batch and taken out of it: not once the
// bank or a provider has it.
func editable(status string) bool {
	return status == "DRAFT" || status == "PENDING_APPROVAL" || status == "APPROVED"
}

type Service struct {
	repo               Repository
	apSvc              APService
	logger             *slog.Logger
	executionEnqueuer  ExecutionEnqueuer
	automationSettings AutomationSettingsReader
}

// AutomationSettingsReader is the read-only company-scoped settings seam
// required before live payment execution can be queued.
type AutomationSettingsReader interface {
	Settings(context.Context, int64) (automation.Settings, error)
}

var (
	errCompanyScopeRequired = errors.New("treasury: company scope is required")
	errCompanyScopeMismatch = errors.New("treasury: resource does not belong to active company")
	// ErrItemWithoutInvoice refuses money that nothing would be booked for.
	ErrItemWithoutInvoice = errors.New("treasury: payment item has no invoice")
	// ErrBatchOnItsWay refuses to change what somebody is paying already.
	ErrBatchOnItsWay = errors.New("treasury: batch is being paid or is finished")
	// ErrBatchNotExported refuses to end a batch that the bank does not have.
	ErrBatchNotExported = errors.New("treasury: only an exported batch can be confirmed or cancelled")
	// ErrCancelReason refuses to cancel a batch without saying why.
	ErrAccountChanged = errors.New("treasury: bank account was changed meanwhile")
	// ErrCancelReason refuses a cancellation without one.
	ErrCancelReason = errors.New("treasury: a reason is required")
	// ErrSettlementDay refuses a day on which the bank cannot have paid the batch.
	ErrSettlementDay = errors.New("treasury: batch was not paid on that day")
)

// refuse says in both languages why something is not done.
func refuse(message string) error { return shared.NewValidationError("", message) }

func init() {
	shared.RegisterUserSafeMessage(ErrItemWithoutInvoice, "Setiap pembayaran dalam batch membutuhkan faktur / Every payment of a batch needs an invoice")
	shared.RegisterUserSafeMessage(ErrBatchOnItsWay, "Batch ini sedang dibayar atau sudah selesai dan tidak dapat diubah / This batch is being paid or is finished, and cannot be changed")
	shared.RegisterUserSafeMessage(ErrBatchNotExported, "Batch ini tidak sedang menunggu bank / This batch is not waiting for the bank")
	shared.RegisterUserSafeMessage(ErrAccountChanged, "Rekening ini baru saja diubah atau sudah ditutup; muat ulang halamannya / This account has just been changed or is closed; load the page again")
	shared.RegisterUserSafeMessage(ErrCancelReason, "Tuliskan mengapa bank tidak membayar batch ini / Say why the bank did not pay this batch")
	shared.RegisterUserSafeMessage(ErrPaymentBatchRevisionConflict, "Batch ini baru saja diubah; buka lagi dan periksa / This batch has just been changed; open it again and check it")
	shared.RegisterUserSafeMessage(ErrPaymentBatchLimit, "Batch ini melebihi batas per batch / This batch is above the limit for a batch")
	shared.RegisterUserSafeMessage(ErrPaymentItemLimit, "Sebuah pembayaran melebihi batas per pembayaran / A payment is above the limit for a payment")
	shared.RegisterUserSafeMessage(ErrPaymentInvoiceAllocationLimit, "Jumlahnya melebihi sisa tagihan yang belum diusulkan untuk dibayar / The amount is more than what is left of the invoice and not proposed for payment yet")
	shared.RegisterUserSafeMessage(ErrPaymentApprovalRequired, "Batch ini belum disetujui oleh orang lain / Nobody else has approved this batch yet")
	shared.RegisterUserSafeMessage(ErrPaymentEvidenceRequired, "Sebutkan bukti rekening, misalnya nomor surat pemasok / Name the evidence for the account, for example the letter of the supplier")
	shared.RegisterUserSafeMessage(ErrInvalidAmount, "Jumlah harus angka dengan paling banyak empat desimal / The amount has to be a number with at most four decimals")
	shared.RegisterUserSafeMessage(automation.ErrIncompatiblePaymentDuties, "Yang mengirim ke bank bukan pengusul dan bukan penyetuju; minta orang lain / Whoever sends it to the bank has neither proposed nor approved it; ask somebody else")
	shared.RegisterUserSafeMessage(automation.ErrPaymentExecutionDisabled, "Perusahaan ini tidak mengirim batch lewat penyedia pembayaran; lihat aturan pembayaran / This company does not send batches through a payment provider; see the payment rules")
	shared.RegisterUserSafeMessage(ErrSettlementDay, "Bank membayar batch ini antara hari ekspor dan hari ini / The bank paid this batch between the day it was exported and today")
}

func NewService(repo Repository, apSvc APService, logger *slog.Logger, settings ...AutomationSettingsReader) *Service {
	var automationSettings AutomationSettingsReader
	if len(settings) > 0 {
		automationSettings = settings[0]
	}
	return &Service{repo: repo, apSvc: apSvc, logger: logger, automationSettings: automationSettings}
}

// SetPayables says who records the payments of a batch.
func (s *Service) SetPayables(payables APService) { s.apSvc = payables }

func (s *Service) SetExecutionEnqueuer(enqueuer ExecutionEnqueuer) {
	if s != nil {
		s.executionEnqueuer = enqueuer
	}
}

// AddBankAccount securely registers a new beneficiary account on hold.
func (s *Service) AddBankAccount(ctx context.Context, companyID, supplierID, actorID int64, bankName, accountNumber, routingNumber, currency, evidenceRef, holder string) (SupplierBankAccount, error) {
	accountNumber = strings.Join(strings.Fields(accountNumber), "") // people type it in groups
	if companyID <= 0 || supplierID <= 0 || actorID <= 0 {
		return SupplierBankAccount{}, errCompanyScopeRequired
	}
	if strings.TrimSpace(bankName) == "" || strings.TrimSpace(accountNumber) == "" {
		return SupplierBankAccount{}, refuse("Isi nama bank dan nomor rekening / Enter the name of the bank and the account number")
	}
	if strings.TrimSpace(evidenceRef) == "" {
		return SupplierBankAccount{}, ErrPaymentEvidenceRequired
	}
	currency, err := normalizeCurrency(currency)
	if err != nil {
		return SupplierBankAccount{}, refuse("Mata uang ditulis dengan tiga huruf, misalnya IDR / Write the currency in three letters, for example IDR")
	}
	belongs, err := s.repo.SupplierBelongsToCompany(ctx, supplierID, companyID)
	if err != nil {
		return SupplierBankAccount{}, fmt.Errorf("failed to validate supplier ownership: %w", err)
	}
	if !belongs {
		return SupplierBankAccount{}, errCompanyScopeMismatch
	}
	return s.repo.CreateSupplierBankAccount(ctx, SupplierBankAccountCreate{
		CompanyID:     companyID,
		SupplierID:    supplierID,
		BankName:      bankName,
		AccountNumber: accountNumber,
		RoutingNumber: routingNumber,
		Currency:      currency,
		EffectiveFrom: time.Now(),
		EvidenceRef:   evidenceRef,
		CreatedBy:     actorID,
		Holder:        strings.TrimSpace(holder),
	})
}

// ApproveBankAccount performs Maker/Checker verification.
func (s *Service) ApproveBankAccount(ctx context.Context, companyID, accountID, approverID int64) (SupplierBankAccount, error) {
	if companyID <= 0 || accountID <= 0 || approverID <= 0 {
		return SupplierBankAccount{}, errCompanyScopeRequired
	}
	account, err := s.repo.GetSupplierBankAccount(ctx, companyID, accountID)
	if err != nil {
		return SupplierBankAccount{}, fmt.Errorf("failed to get account: %w", err)
	}
	if strings.TrimSpace(account.EvidenceRef) == "" {
		return SupplierBankAccount{}, ErrPaymentEvidenceRequired
	}

	policy, err := s.repo.GetPaymentPolicy(ctx, account.CompanyID)
	if err != nil {
		return SupplierBankAccount{}, fmt.Errorf("failed to get payment policy: %w", err)
	}
	if policy.RequiresMakerChecker && account.CreatedBy == approverID {
		return SupplierBankAccount{}, refuse("Yang mencatat rekening tidak menyetujuinya; minta orang lain / Whoever recorded an account does not approve it; ask somebody else")
	}
	if account.VerificationStatus != "PENDING_APPROVAL" {
		return SupplierBankAccount{}, refuse("Rekening ini tidak sedang menunggu persetujuan / This account is not waiting for approval")
	}

	return s.repo.ChangeSupplierBankAccount(ctx, SupplierBankAccountChange{Was: account, VerificationStatus: "VERIFIED", ApprovedBy: int64Ptr(approverID), ActorID: approverID, Action: "approve"})
}

// RejectBankAccount refuses an account that waits for approval, and says why.
func (s *Service) RejectBankAccount(ctx context.Context, companyID, accountID, actorID int64, why string) (SupplierBankAccount, error) {
	return s.changeAccount(ctx, companyID, accountID, actorID, "reject", why, func(change *SupplierBankAccountChange) error {
		if change.Was.VerificationStatus != "PENDING_APPROVAL" {
			return refuse("Rekening ini tidak sedang menunggu persetujuan / This account is not waiting for approval")
		}
		change.VerificationStatus, change.HoldPayments = "REJECTED", true
		return nil
	})
}

// HoldBankAccount keeps payments from an approved account, or lets them go on.
func (s *Service) HoldBankAccount(ctx context.Context, companyID, accountID, actorID int64, hold bool, why string) (SupplierBankAccount, error) {
	action := map[bool]string{true: "hold", false: "release"}[hold]
	return s.changeAccount(ctx, companyID, accountID, actorID, action, why, func(change *SupplierBankAccountChange) error {
		if change.Was.VerificationStatus != "VERIFIED" {
			return refuse("Rekening ini belum disetujui / This account has not been approved")
		}
		if !hold {
			policy, err := s.repo.GetPaymentPolicy(ctx, companyID)
			if err != nil {
				return err
			}
			if policy.RequiresMakerChecker && change.Was.CreatedBy == actorID {
				return refuse("Yang mencatat rekening tidak melepas penahanannya; minta orang lain / Whoever recorded an account does not release it from hold; ask somebody else")
			}
		}
		change.HoldPayments = hold
		return nil
	})
}

// CloseBankAccount ends the use of an account. Nobody opens it again: it is recorded and approved anew.
func (s *Service) CloseBankAccount(ctx context.Context, companyID, accountID, actorID int64, why string) (SupplierBankAccount, error) {
	return s.changeAccount(ctx, companyID, accountID, actorID, "close", why, func(change *SupplierBankAccountChange) error {
		change.EffectiveTo, change.HoldPayments = timePtr(time.Now()), true
		return nil
	})
}

func (s *Service) changeAccount(ctx context.Context, companyID, accountID, actorID int64, action, why string, what func(*SupplierBankAccountChange) error) (SupplierBankAccount, error) {
	if companyID <= 0 || accountID <= 0 || actorID <= 0 {
		return SupplierBankAccount{}, errCompanyScopeRequired
	}
	account, err := s.repo.GetSupplierBankAccount(ctx, companyID, accountID)
	if err != nil {
		return SupplierBankAccount{}, fmt.Errorf("failed to get account: %w", err)
	}
	change := SupplierBankAccountChange{Was: account, VerificationStatus: account.VerificationStatus, HoldPayments: account.HoldPayments, Note: strings.TrimSpace(why), ActorID: actorID, Action: action}
	if change.Note == "" || len(change.Note) > 1000 {
		return SupplierBankAccount{}, errReason
	}
	if err := what(&change); err != nil {
		return SupplierBankAccount{}, err
	}
	return s.repo.ChangeSupplierBankAccount(ctx, change)
}

var errReason = refuse("Tulis alasannya, paling banyak 1000 huruf / Write the reason, at most 1000 characters")

// CanPaySupplier determines if the supplier has a valid, verified account.
func (s *Service) CanPaySupplier(ctx context.Context, companyID, supplierID int64) (bool, error) {
	if companyID <= 0 || supplierID <= 0 {
		return false, errCompanyScopeRequired
	}
	accounts, err := s.repo.ListSupplierBankAccounts(ctx, SupplierBankAccountFilter{SupplierID: supplierID, CompanyID: companyID})
	if err != nil {
		return false, err
	}
	now := time.Now()
	for _, account := range accounts {
		if now.Before(account.EffectiveFrom) {
			continue
		}
		if account.EffectiveTo != nil && now.After(*account.EffectiveTo) {
			continue
		}
		if account.VerificationStatus == "VERIFIED" && !account.HoldPayments {
			return true, nil
		}
	}
	return false, nil
}

// ListBankAccounts returns only accounts belonging to the active tenant and
// supplier. The company filter is applied in the repository as well as at the
// handler boundary.
func (s *Service) ListBankAccounts(ctx context.Context, companyID, supplierID int64) ([]SupplierBankAccount, error) {
	if companyID <= 0 || supplierID <= 0 {
		return nil, errCompanyScopeRequired
	}
	return s.repo.ListSupplierBankAccounts(ctx, SupplierBankAccountFilter{CompanyID: companyID, SupplierID: supplierID})
}

func (s *Service) CreatePaymentBatch(ctx context.Context, companyID int64, refCode, currency string, actorID int64) (PaymentBatch, error) {
	return s.createPaymentBatch(ctx, companyID, refCode, currency, actorID, nil, nil)
}

// CreatePaymentBatchConfigured creates a batch with the provider connection
// and source bank account required for live execution. Export-only callers can
// continue using CreatePaymentBatch and leave both values unset.
func (s *Service) CreatePaymentBatchConfigured(ctx context.Context, companyID int64, refCode, currency string, paymentConnectionID, sourceBankAccountID, actorID int64) (PaymentBatch, error) {
	if paymentConnectionID <= 0 || sourceBankAccountID <= 0 {
		return PaymentBatch{}, errCompanyScopeRequired
	}
	currency, err := normalizeCurrency(currency)
	if err != nil {
		return PaymentBatch{}, refuse("Mata uang ditulis dengan tiga huruf, misalnya IDR / Write the currency in three letters, for example IDR")
	}
	if validator, ok := s.repo.(BatchConfigurationValidator); ok {
		connectionOK, err := validator.PaymentConnectionBelongsToCompany(ctx, paymentConnectionID, companyID)
		if err != nil {
			return PaymentBatch{}, fmt.Errorf("failed to validate payment connection scope: %w", err)
		}
		if !connectionOK {
			return PaymentBatch{}, errCompanyScopeMismatch
		}
		bankOK, err := validator.SourceBankAccountBelongsToCompany(ctx, sourceBankAccountID, companyID, currency)
		if err != nil {
			return PaymentBatch{}, fmt.Errorf("failed to validate source bank scope: %w", err)
		}
		if !bankOK {
			return PaymentBatch{}, errCompanyScopeMismatch
		}
	}
	return s.createPaymentBatch(ctx, companyID, refCode, currency, actorID, int64Ptr(paymentConnectionID), int64Ptr(sourceBankAccountID))
}

func (s *Service) createPaymentBatch(ctx context.Context, companyID int64, refCode, currency string, actorID int64, paymentConnectionID, sourceBankAccountID *int64) (PaymentBatch, error) {
	if companyID <= 0 || actorID <= 0 {
		return PaymentBatch{}, errCompanyScopeRequired
	}
	if strings.TrimSpace(refCode) == "" {
		return PaymentBatch{}, refuse("Isi referensi batch / Enter the reference of the batch")
	}
	currency, err := normalizeCurrency(currency)
	if err != nil {
		return PaymentBatch{}, refuse("Mata uang ditulis dengan tiga huruf, misalnya IDR / Write the currency in three letters, for example IDR")
	}
	batch, err := s.repo.CreatePaymentBatch(ctx, PaymentBatchCreate{CompanyID: companyID, ReferenceCode: refCode, Currency: currency, ProposedBy: actorID, PaymentConnectionID: paymentConnectionID, SourceBankAccountID: sourceBankAccountID})
	var taken *pgconn.PgError
	if errors.As(err, &taken) && taken.ConstraintName == "idx_treasury_payment_batches_ref" {
		err = refuse("Referensi ini sudah dipakai / This reference is already used")
	}
	return batch, err
}

// ValidateLiveExecutionBoundary checks the immutable batch-level references
// before an execution producer creates provider commands.
func (s *Service) ValidateLiveExecutionBoundary(batch PaymentBatch) error {
	if batch.ID <= 0 || batch.CompanyID <= 0 {
		return errCompanyScopeRequired
	}
	if batch.PaymentConnectionID == nil || *batch.PaymentConnectionID <= 0 {
		return refuse("Batch ini tidak menyebut penyedia pembayaran / This batch names no payment provider")
	}
	if batch.SourceBankAccountID == nil || *batch.SourceBankAccountID <= 0 {
		return refuse("Batch ini tidak menyebut rekening asal / This batch does not say from which account it is paid")
	}
	if batch.Status != "APPROVED" && batch.Status != "PROCESSING" {
		return refuse("Hanya batch yang disetujui dapat dikirim / Only an approved batch can be sent")
	}
	return nil
}

// ExecuteBatch validates and enqueues an approved batch. Provider calls are
// performed only by the worker; a missing enqueuer fails closed.
func (s *Service) ExecuteBatch(ctx context.Context, companyID, batchID, executorID int64) (ExecutionBatchResult, error) {
	if s == nil || s.repo == nil || s.executionEnqueuer == nil {
		return ExecutionBatchResult{}, errors.New("payment execution is not configured")
	}
	if companyID <= 0 || batchID <= 0 || executorID <= 0 {
		return ExecutionBatchResult{}, errCompanyScopeRequired
	}
	batch, err := s.repo.GetPaymentBatch(ctx, companyID, batchID)
	if err != nil {
		return ExecutionBatchResult{}, err
	}
	if err := s.validatePaymentExecutionSettings(ctx, companyID); err != nil {
		return ExecutionBatchResult{}, err
	}
	if err := s.validateBatchConfiguration(ctx, batch); err != nil {
		return ExecutionBatchResult{}, err
	}
	if err := s.ValidateLiveExecutionBoundary(batch); err != nil {
		return ExecutionBatchResult{}, err
	}
	if err := validateExecutableBatch(batch); err != nil {
		return ExecutionBatchResult{}, err
	}
	// The same rules as for a file. Of a batch that is partly on its way the rest may follow, whatever the limits are now.
	policy, err := s.repo.GetPaymentPolicy(ctx, companyID)
	if err != nil {
		return ExecutionBatchResult{}, fmt.Errorf("failed to get payment policy: %w", err)
	}
	if err := validateExportApproval(policy, batch); err != nil {
		return ExecutionBatchResult{}, err
	}
	items, err := s.repo.ListPaymentBatchItems(ctx, companyID, batchID)
	if err != nil {
		return ExecutionBatchResult{}, err
	}
	if err := s.validateExportDuties(ctx, batch, items, executorID); err != nil {
		return ExecutionBatchResult{}, err
	}
	if batch.Status == "PROCESSING" {
		// It is not marked again, so nobody else looks at the accounts.
		for _, item := range items {
			account, err := s.repo.GetSupplierBankAccount(ctx, companyID, item.BankAccountID)
			if err != nil {
				return ExecutionBatchResult{}, err
			}
			if !payableAccount(account, companyID, item.SupplierID, batch.Currency, time.Now()) {
				return ExecutionBatchResult{}, errNotPayable
			}
		}
	} else if err := policy.ValidateBatch(batch, items); err != nil {
		return ExecutionBatchResult{}, err
	}
	if err := policy.Closed(time.Now()); err != nil {
		return ExecutionBatchResult{}, err
	}
	// The batch is taken before anything goes out, so that nobody changes or exports it meanwhile.
	// It stays taken when only a part went out: executing it again sends the rest.
	if batch.Status != "PROCESSING" {
		if _, err := s.repo.UpdatePaymentBatchStatus(ctx, PaymentBatchStatusUpdate{CompanyID: companyID, ID: batchID, Was: batch.Status, Revision: batch.RevisionNumber, Status: "PROCESSING", ActorID: executorID, Action: "execute"}); err != nil {
			return ExecutionBatchResult{}, err
		}
	}
	result, err := s.executionEnqueuer.EnqueueBatchExecution(ctx, companyID, batchID, executorID)
	if err != nil || result.CommandCount == 0 {
		if releaseErr := s.repo.ReleasePaymentBatch(context.WithoutCancel(ctx), companyID, batchID); releaseErr != nil {
			s.logError("failed to release a payment batch", releaseErr)
		}
	}
	if err != nil {
		return ExecutionBatchResult{}, err
	}
	if result.BatchID == 0 {
		result.BatchID = batchID
	}
	return result, nil
}

func (s *Service) validatePaymentExecutionSettings(ctx context.Context, companyID int64) error {
	if s.automationSettings == nil {
		return fmt.Errorf("treasury: finance automation settings are not configured: %w", automation.ErrPaymentExecutionDisabled)
	}
	settings, err := s.automationSettings.Settings(ctx, companyID)
	if err != nil {
		return fmt.Errorf("treasury: load finance automation settings: %w", err)
	}
	if settings.CompanyID != companyID {
		return fmt.Errorf("%w: finance automation settings", errCompanyScopeMismatch)
	}
	return automation.ValidatePaymentExecutionEnabled(settings)
}

func (s *Service) validateBatchConfiguration(ctx context.Context, batch PaymentBatch) error {
	validator, ok := s.repo.(BatchConfigurationValidator)
	if !ok || batch.PaymentConnectionID == nil || batch.SourceBankAccountID == nil {
		return nil
	}
	connectionOK, err := validator.PaymentConnectionBelongsToCompany(ctx, *batch.PaymentConnectionID, batch.CompanyID)
	if err != nil {
		return fmt.Errorf("failed to validate payment connection scope: %w", err)
	}
	if !connectionOK {
		return errCompanyScopeMismatch
	}
	bankOK, err := validator.SourceBankAccountBelongsToCompany(ctx, *batch.SourceBankAccountID, batch.CompanyID, batch.Currency)
	if err != nil {
		return fmt.Errorf("failed to validate source bank scope: %w", err)
	}
	if !bankOK {
		return errCompanyScopeMismatch
	}
	return nil
}

// AddBatchItem adds an item and revises the batch.
func (s *Service) AddBatchItem(ctx context.Context, companyID, batchID, supplierID, bankAccountID int64, amountValue string, apInvoiceID, actorID int64) (PaymentBatchItem, error) {
	if companyID <= 0 || batchID <= 0 || supplierID <= 0 || bankAccountID <= 0 {
		return PaymentBatchItem{}, errCompanyScopeRequired
	}
	amount, err := ParseAmount(amountValue)
	if err != nil {
		return PaymentBatchItem{}, fmt.Errorf("payment amount is invalid: %w", err)
	}
	if !amount.IsPositive() {
		return PaymentBatchItem{}, refuse("Jumlah pembayaran harus lebih dari nol / The amount of a payment has to be above zero")
	}
	batch, err := s.repo.GetPaymentBatch(ctx, companyID, batchID)
	if err != nil {
		return PaymentBatchItem{}, err
	}
	if !editable(batch.Status) {
		return PaymentBatchItem{}, ErrBatchOnItsWay
	}
	canPay, err := s.CanPaySupplier(ctx, batch.CompanyID, supplierID)
	if err != nil {
		return PaymentBatchItem{}, fmt.Errorf("failed to validate supplier payment controls: %w", err)
	}
	if !canPay {
		return PaymentBatchItem{}, refuse("Pemasok ini belum punya rekening yang disetujui, atau pembayarannya ditahan / This supplier has no approved bank account, or payments to them are on hold")
	}
	account, err := s.repo.GetSupplierBankAccount(ctx, companyID, bankAccountID)
	if err != nil {
		return PaymentBatchItem{}, fmt.Errorf("failed to get beneficiary account: %w", err)
	}
	if !payableAccount(account, companyID, supplierID, batch.Currency, time.Now()) {
		return PaymentBatchItem{}, errCompanyScopeMismatch
	}
	if invoiceID := optionalID(apInvoiceID); invoiceID != nil {
		eligible, err := s.repo.APInvoiceEligibleForPayment(ctx, *invoiceID, supplierID, companyID, batch.Currency)
		if err != nil {
			return PaymentBatchItem{}, fmt.Errorf("failed to validate AP invoice: %w", err)
		}
		if !eligible {
			return PaymentBatchItem{}, refuse("Tagihan ini tidak dapat dibayar dalam batch ini: periksa pemasok, mata uang, dan statusnya / This invoice cannot be paid in this batch: check its supplier, currency, and status")
		}
		if validator, ok := s.repo.(APInvoiceAllocationValidator); ok {
			available, err := validator.APInvoiceAllocationAvailable(ctx, *invoiceID, supplierID, companyID, batch.Currency, batchID, amount)
			if err != nil {
				return PaymentBatchItem{}, fmt.Errorf("failed to validate AP invoice allocation: %w", err)
			}
			if !available {
				return PaymentBatchItem{}, fmt.Errorf("%w: invoice %d", ErrPaymentInvoiceAllocationLimit, *invoiceID)
			}
		}
	}

	return s.repo.CreatePaymentBatchItem(ctx, PaymentBatchItemCreate{
		CompanyID:     companyID,
		BatchID:       batchID,
		SupplierID:    supplierID,
		BankAccountID: bankAccountID,
		Amount:        amount,
		APInvoiceID:   optionalID(apInvoiceID),
		ActorID:       actorID,
	})
}

// SubmitBatch moves a complete draft proposal into the review queue. The
// proposer identity is bound to the batch creator so a reviewer cannot submit
// another user's draft by guessing its ID. Approval remains a separate action
// and revalidates all beneficiary, invoice, policy, and allocation controls.
func (s *Service) SubmitBatch(ctx context.Context, companyID, batchID, proposerID int64) (PaymentBatch, error) {
	if companyID <= 0 || batchID <= 0 || proposerID <= 0 {
		return PaymentBatch{}, errCompanyScopeRequired
	}
	batch, err := s.repo.GetPaymentBatch(ctx, companyID, batchID)
	if err != nil {
		return PaymentBatch{}, err
	}
	if batch.ProposedBy != proposerID {
		return PaymentBatch{}, refuse("Hanya yang mengusulkan batch ini dapat mengajukannya / Only whoever proposed this batch can submit it")
	}
	if batch.Status != "DRAFT" {
		return PaymentBatch{}, refuse("Batch ini sudah diajukan / This batch has been submitted already")
	}
	items, err := s.repo.ListPaymentBatchItems(ctx, companyID, batchID)
	if err != nil {
		return PaymentBatch{}, err
	}
	if len(items) == 0 {
		return PaymentBatch{}, refuse("Batch ini belum berisi pembayaran / There are no payments in this batch yet")
	}
	if slices.ContainsFunc(items, func(item PaymentBatchItem) bool { return item.APInvoiceID == nil && item.Status == "ACTIVE" }) {
		return PaymentBatch{}, ErrItemWithoutInvoice
	}
	// Recompute from ACTIVE rows immediately before entering review so the
	// approval queue never displays a caller-supplied aggregate.
	batch, err = s.repo.UpdatePaymentBatchTotal(ctx, PaymentBatchTotalUpdate{CompanyID: companyID, ID: batchID})
	if err != nil {
		return PaymentBatch{}, fmt.Errorf("failed to reconcile batch total: %w", err)
	}
	if err := batch.TotalAmount.Validate(); err != nil || !batch.TotalAmount.IsPositive() {
		return PaymentBatch{}, refuse("Batch ini belum berisi pembayaran / There are no payments in this batch yet")
	}
	return s.repo.UpdatePaymentBatchStatus(ctx, PaymentBatchStatusUpdate{CompanyID: companyID, ID: batchID, Was: "DRAFT", Revision: batch.RevisionNumber, Status: "PENDING_APPROVAL", Note: new(string), ActorID: proposerID, Action: "submit"})
}

// SendBack makes a batch a draft again that waits for approval or has it, and says why.
func (s *Service) SendBack(ctx context.Context, companyID, batchID, actorID int64, why string) (PaymentBatch, error) {
	if companyID <= 0 || batchID <= 0 || actorID <= 0 {
		return PaymentBatch{}, errCompanyScopeRequired
	}
	if why = strings.TrimSpace(why); why == "" || len(why) > 1000 {
		return PaymentBatch{}, errReason
	}
	batch, err := s.repo.GetPaymentBatch(ctx, companyID, batchID)
	if err != nil {
		return PaymentBatch{}, err
	}
	if batch.Status != "PENDING_APPROVAL" && batch.Status != "APPROVED" {
		return PaymentBatch{}, refuse("Batch ini tidak sedang menunggu persetujuan / This batch is not waiting for approval")
	}
	return s.repo.UpdatePaymentBatchStatus(ctx, PaymentBatchStatusUpdate{CompanyID: companyID, ID: batchID, Was: batch.Status, Revision: batch.RevisionNumber, Status: "DRAFT", Note: &why, ActorID: actorID, Action: "send_back"})
}

func (s *Service) ApproveBatch(ctx context.Context, companyID, batchID, approverID int64) (PaymentBatch, error) {
	if companyID <= 0 || batchID <= 0 || approverID <= 0 {
		return PaymentBatch{}, errCompanyScopeRequired
	}
	batch, err := s.repo.GetPaymentBatch(ctx, companyID, batchID)
	if err != nil {
		return PaymentBatch{}, err
	}
	if batch.Status != "PENDING_APPROVAL" {
		return PaymentBatch{}, refuse("Batch ini tidak sedang menunggu persetujuan / This batch is not waiting for approval")
	}
	policy, err := s.repo.GetPaymentPolicy(ctx, batch.CompanyID)
	if err != nil {
		return PaymentBatch{}, fmt.Errorf("failed to get payment policy: %w", err)
	}
	if policy.RequiresMakerChecker && batch.ProposedBy == approverID {
		return PaymentBatch{}, refuse("Yang mengusulkan batch tidak menyetujuinya; minta orang lain / Whoever proposed a batch does not approve it; ask somebody else")
	}

	items, err := s.repo.ListPaymentBatchItems(ctx, companyID, batchID)
	if err != nil {
		return PaymentBatch{}, err
	}
	if len(items) == 0 {
		return PaymentBatch{}, refuse("Batch ini tidak berisi pembayaran / There are no payments in this batch")
	}
	if policy.RequiresMakerChecker && addedBy(items, approverID) {
		return PaymentBatch{}, refuse("Yang menambahkan pembayaran ke batch tidak menyetujuinya; minta orang lain / Whoever added a payment to a batch does not approve it; ask somebody else")
	}
	// Reconcile the total on every approval attempt. The repository query uses
	// SUM(amount) over ACTIVE items, making approval safe after retries or
	// concurrent item changes.
	batch, err = s.repo.UpdatePaymentBatchTotal(ctx, PaymentBatchTotalUpdate{CompanyID: companyID, ID: batchID})
	if err != nil {
		return PaymentBatch{}, fmt.Errorf("failed to reconcile batch total: %w", err)
	}
	if err := policy.ValidateBatch(batch, items); err != nil {
		return PaymentBatch{}, err
	}
	if validator, ok := s.repo.(APInvoiceAllocationValidator); ok {
		allocations := make(map[int64]Amount)
		for _, item := range items {
			if item.APInvoiceID == nil {
				continue
			}
			current := allocations[*item.APInvoiceID]
			if current == "" {
				current = MustParseAmount("0")
			}
			current, err = current.Add(item.Amount)
			if err != nil {
				return PaymentBatch{}, fmt.Errorf("failed to total invoice %d allocation: %w", *item.APInvoiceID, err)
			}
			allocations[*item.APInvoiceID] = current
		}
		for invoiceID, amount := range allocations {
			available, err := validator.APInvoiceAllocationAvailable(ctx, invoiceID, 0, batch.CompanyID, batch.Currency, batchID, amount)
			if err != nil {
				return PaymentBatch{}, fmt.Errorf("failed to validate invoice %d allocation: %w", invoiceID, err)
			}
			if !available {
				return PaymentBatch{}, fmt.Errorf("%w: invoice %d", ErrPaymentInvoiceAllocationLimit, invoiceID)
			}
		}
	}
	for _, item := range items {
		canPay, err := s.CanPaySupplier(ctx, batch.CompanyID, item.SupplierID)
		if err != nil {
			return PaymentBatch{}, fmt.Errorf("failed to validate item %d supplier controls: %w", item.ID, err)
		}
		if !canPay {
			return PaymentBatch{}, refuse("Seorang pemasok dalam batch ini tidak lagi punya rekening yang disetujui, atau pembayarannya ditahan / A supplier in this batch no longer has an approved bank account, or payments to them are on hold")
		}
		account, err := s.repo.GetSupplierBankAccount(ctx, companyID, item.BankAccountID)
		if err != nil {
			return PaymentBatch{}, fmt.Errorf("failed to validate item %d beneficiary: %w", item.ID, err)
		}
		if !payableAccount(account, batch.CompanyID, item.SupplierID, batch.Currency, time.Now()) {
			return PaymentBatch{}, errNotPayable
		}
		if item.APInvoiceID != nil {
			eligible, err := s.repo.APInvoiceEligibleForPayment(ctx, *item.APInvoiceID, item.SupplierID, batch.CompanyID, batch.Currency)
			if err != nil {
				return PaymentBatch{}, fmt.Errorf("failed to validate item %d AP invoice: %w", item.ID, err)
			}
			if !eligible {
				return PaymentBatch{}, refuse("Sebuah tagihan dalam batch ini tidak dapat dibayar lagi / An invoice in this batch cannot be paid any more")
			}
		}
	}

	return s.repo.UpdatePaymentBatchStatus(ctx, PaymentBatchStatusUpdate{
		CompanyID:  companyID,
		ID:         batchID,
		Was:        "PENDING_APPROVAL",
		Revision:   batch.RevisionNumber,
		Status:     "APPROVED",
		ApprovedBy: int64Ptr(approverID),
		ApprovedAt: timePtr(time.Now()),
		ActorID:    approverID,
		Action:     "approve",
	})
}

// RemoveBatchItem removes an active item only when it belongs to the scoped
// batch, then recomputes the aggregate total from the remaining active items.
func (s *Service) RemoveBatchItem(ctx context.Context, companyID, batchID, itemID, actorID int64) error {
	if companyID <= 0 || batchID <= 0 || itemID <= 0 {
		return errCompanyScopeRequired
	}
	batch, err := s.repo.GetPaymentBatch(ctx, companyID, batchID)
	if err != nil {
		return err
	}
	if !editable(batch.Status) {
		return ErrBatchOnItsWay
	}
	return s.repo.RemovePaymentBatchItem(ctx, companyID, batchID, itemID, actorID)
}

// ExportBatch generates a bank format representation and marks the batch exported.
func (s *Service) ExportBatch(ctx context.Context, companyID, batchID, actorID int64, encoder BankFormatEncoder) ([]byte, error) {
	if companyID <= 0 || batchID <= 0 || actorID <= 0 {
		return nil, errCompanyScopeRequired
	}
	if encoder == nil {
		return nil, errors.New("bank format encoder is not configured")
	}
	batch, err := s.repo.GetPaymentBatch(ctx, companyID, batchID)
	if err != nil {
		return nil, err
	}
	if batch.Status != "APPROVED" {
		return nil, refuse("Hanya batch yang disetujui dapat diekspor / Only an approved batch can be exported")
	}
	items, err := s.repo.ListPaymentBatchItems(ctx, companyID, batchID)
	if err != nil {
		return nil, err
	}
	policy, err := s.repo.GetPaymentPolicy(ctx, batch.CompanyID)
	if err != nil {
		return nil, fmt.Errorf("failed to get payment policy: %w", err)
	}
	if err := policy.ValidateBatch(batch, items); err != nil {
		return nil, err
	}
	if err := validateExportApproval(policy, batch); err != nil {
		return nil, err
	}
	if err := policy.Closed(time.Now()); err != nil {
		return nil, err
	}
	if err := s.validateExportDuties(ctx, batch, items, actorID); err != nil {
		return nil, err
	}
	if err := validateBankFormat(policy, encoder); err != nil {
		return nil, err
	}
	payload, hash, err := encoder.Encode(batch, items)
	if err != nil {
		return nil, fmt.Errorf("failed to encode batch: %w", err)
	}
	exportedBatch, err := s.repo.UpdatePaymentBatchExport(ctx, PaymentBatchExportUpdate{
		CompanyID:              companyID,
		ID:                     batchID,
		ExportedFileHash:       hash,
		ExportedFile:           payload,
		ExportedBy:             int64Ptr(actorID),
		ExpectedRevisionNumber: batch.RevisionNumber,
	})
	if err != nil {
		if errors.Is(err, ErrPaymentBatchRevisionConflict) {
			return nil, err
		}
		return nil, fmt.Errorf("failed to mark batch as exported: %w", err)
	}
	if exportedBatch.ID != batchID || exportedBatch.RevisionNumber != batch.RevisionNumber || exportedBatch.Status != "EXPORTED" {
		return nil, ErrPaymentBatchRevisionConflict
	}
	return payload, nil
}

func validateExportApproval(policy PaymentPolicy, batch PaymentBatch) error {
	if batch.ProposedBy <= 0 || batch.ApprovedBy == nil || *batch.ApprovedBy <= 0 {
		return ErrPaymentApprovalRequired
	}
	if policy.RequiresMakerChecker && batch.ProposedBy == *batch.ApprovedBy {
		return fmt.Errorf("%w: proposer cannot approve", ErrPaymentApprovalRequired)
	}
	return nil
}

// validateExportDuties applies the company-scoped maker/checker/executor
// matrix when settings are available. Export-only callers that intentionally
// do not wire automation settings still receive the policy-level approval
// check above; live application wiring always supplies the settings reader.
func (s *Service) validateExportDuties(ctx context.Context, batch PaymentBatch, items []PaymentBatchItem, actorID int64) error {
	if s == nil || s.automationSettings == nil {
		return nil
	}
	settings, err := s.automationSettings.Settings(ctx, batch.CompanyID)
	if err != nil {
		return fmt.Errorf("treasury: load finance automation settings: %w", err)
	}
	if settings.CompanyID != batch.CompanyID {
		return fmt.Errorf("%w: finance automation settings", errCompanyScopeMismatch)
	}
	if settings.PaymentExecutorSeparationEnabled && addedBy(items, actorID) {
		return automation.ErrIncompatiblePaymentDuties
	}
	return automation.ValidatePaymentDutySeparation(settings, batch.ProposedBy, *batch.ApprovedBy, actorID)
}

// addedBy says whether somebody has added one of the payments.
func addedBy(items []PaymentBatchItem, userID int64) bool {
	return slices.ContainsFunc(items, func(item PaymentBatchItem) bool { return item.AddedBy == userID })
}

var errNotPayable = refuse("Sebuah rekening dalam batch ini ditahan, ditutup, atau belum disetujui; keluarkan pembayarannya atau tunggu / A bank account in this batch is on hold, closed, or not approved; take its payment out or wait")

// SettleBatch confirms that the bank paid an exported batch on a day, and records a payment for
// each supplier. If one of them fails, the batch stays exported, and confirming it again records
// only what is missing.
func (s *Service) SettleBatch(ctx context.Context, companyID, batchID, actorID int64, paidAt time.Time) (PaymentBatch, error) {
	if companyID <= 0 || batchID <= 0 || actorID <= 0 {
		return PaymentBatch{}, errCompanyScopeRequired
	}
	batch, err := s.repo.GetPaymentBatch(ctx, companyID, batchID)
	if err != nil {
		return PaymentBatch{}, err
	}
	if batch.Status == "SETTLED" {
		return batch, nil
	}
	if batch.Status != "EXPORTED" {
		return PaymentBatch{}, ErrBatchNotExported
	}
	if s.apSvc == nil {
		return PaymentBatch{}, errors.New("treasury: payables are not configured")
	}
	day := func(t time.Time) string { return t.Format(time.DateOnly) }
	if paidAt.IsZero() {
		paidAt = time.Now()
	}
	if day(paidAt) > day(time.Now()) || batch.ExportedAt != nil && day(paidAt) < day(batch.ExportedAt.Local()) {
		return PaymentBatch{}, ErrSettlementDay
	}
	items, err := s.repo.ListPaymentBatchItems(ctx, companyID, batchID)
	if err != nil {
		return PaymentBatch{}, err
	}
	bySupplier := map[int64][]PaymentBatchItem{}
	for _, item := range items {
		if item.Status != "ACTIVE" {
			continue
		}
		if item.APInvoiceID == nil { // of a batch from before they were refused
			return PaymentBatch{}, fmt.Errorf("item %d: %w", item.ID, ErrItemWithoutInvoice)
		}
		bySupplier[item.SupplierID] = append(bySupplier[item.SupplierID], item)
	}
	for _, supplier := range slices.Sorted(maps.Keys(bySupplier)) {
		if err := s.apSvc.RecordBatchPayment(ctx, SupplierPayment{CompanyID: companyID, BatchID: batchID, SupplierID: supplier, ActorID: actorID, Number: fmt.Sprintf("PAY-BATCH-%d-%d", batchID, supplier),
			Reference: batch.ReferenceCode, Currency: batch.Currency, PaidAt: paidAt, SourceBankAccountID: batch.SourceBankAccountID, Items: bySupplier[supplier]}); err != nil {
			s.logError("failed to record the payment of a batch", err)
			return PaymentBatch{}, fmt.Errorf("failed to record the payment to supplier %d: %w", supplier, err)
		}
	}
	settled, err := s.repo.UpdatePaymentBatchSettlement(ctx, PaymentBatchSettlementUpdate{CompanyID: companyID, ID: batchID, SettledBy: int64Ptr(actorID)})
	if errors.Is(err, ErrBatchNotExported) {
		// Somebody else confirmed it at the same time.
		if batch, readErr := s.repo.GetPaymentBatch(ctx, companyID, batchID); readErr == nil && batch.Status == "SETTLED" {
			return batch, nil
		}
	}
	return settled, err
}

// CancelBatch ends an exported batch that the bank did not pay, so that its invoices can be paid
// some other way. What was confirmed of it already stays booked.
func (s *Service) CancelBatch(ctx context.Context, companyID, batchID, actorID int64, reason string, sent bool) (PaymentBatch, error) {
	if companyID <= 0 || batchID <= 0 || actorID <= 0 {
		return PaymentBatch{}, errCompanyScopeRequired
	}
	if reason = strings.TrimSpace(reason); reason == "" {
		return PaymentBatch{}, ErrCancelReason
	}
	return s.repo.CancelPaymentBatch(ctx, companyID, batchID, actorID, reason, sent)
}

func int64Ptr(value int64) *int64        { return &value }
func timePtr(value time.Time) *time.Time { return &value }

func optionalID(value int64) *int64 {
	if value == 0 {
		return nil
	}
	return int64Ptr(value)
}

func payableAccount(account SupplierBankAccount, companyID, supplierID int64, currency string, now time.Time) bool {
	if account.CompanyID != companyID || account.SupplierID != supplierID {
		return false
	}
	if !strings.EqualFold(account.Currency, currency) {
		return false
	}
	if now.Before(account.EffectiveFrom) || (account.EffectiveTo != nil && now.After(*account.EffectiveTo)) {
		return false
	}
	return account.VerificationStatus == "VERIFIED" && !account.HoldPayments
}

func (s *Service) logError(message string, err error) {
	if s.logger != nil {
		s.logger.Error(message, slog.Any("error", err))
	}
}
