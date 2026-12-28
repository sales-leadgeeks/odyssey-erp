package ar

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	accountingmoney "github.com/odyssey-erp/odyssey-erp/internal/accounting/money"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/periods"
	"github.com/odyssey-erp/odyssey-erp/internal/aging"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	shared "github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
	"github.com/odyssey-erp/odyssey-erp/internal/units"
)

// Error definitions
var (
	ErrInvoiceNotFound    = errors.New("ar: invoice not found")
	ErrInvalidStatus      = errors.New("ar: invalid invoice status for this operation")
	ErrInsufficientAmount = errors.New("ar: payment amount exceeds invoice balance")
	// ErrAllocationExceedsPayment refuses to settle more than was paid.
	ErrAllocationExceedsPayment = errors.New("ar: total allocation exceeds payment amount")
	// ErrInvoicePartlySettled refuses to void an invoice that has payments or
	// credit notes.
	ErrInvoicePartlySettled = errors.New("ar: invoice has payments or credit notes")
	// ErrOfOpening refuses to void or send an invoice that came with the opening balances.
	ErrOfOpening          = errors.New("ar: the invoice is part of the opening balances")
	ErrVoidReasonRequired = errors.New("ar: void reason required")
	ErrAlreadyInvoiced    = errors.New("ar: delivery order already invoiced")
	// ErrDuplicateInvoiceNumber is returned when ar_invoices.number (globally
	// unique) is already taken.
	ErrDuplicateInvoiceNumber = errors.New("ar: invoice number already exists")
	// ErrInvoiceTotalsMismatch is returned when subtotal + tax does not equal
	// the total, which would post an unbalanced journal.
	ErrInvoiceTotalsMismatch = errors.New("ar: subtotal plus tax must equal total")
	// ErrCustomerNotFound is returned when an invoice names a customer that
	// does not exist or belongs to another company.
	ErrCustomerNotFound = errors.New("ar: customer not found")
	// ErrDeliveryOrderNotFound is returned when an invoice is created from a
	// delivery order of another company.
	ErrDeliveryOrderNotFound = errors.New("ar: delivery order not found")
	// ErrNothingToBill is returned for goods that are worth less than a cent beside what is invoiced of their order.
	ErrNothingToBill = errors.New("ar: total must be positive")
)

func init() {
	shared.RegisterUserSafeMessage(ErrAlreadyInvoiced, "This delivery order already has an invoice.")
	shared.RegisterUserSafeMessage(ErrNothingToBill, "Faktur ini tidak bernilai: bersama yang sudah difakturkan dari pesanannya, barang ini tidak sampai satu sen lagi / This invoice is worth nothing: with what is invoiced of the order already, these goods do not come to another cent")
	shared.RegisterUserSafeMessage(ErrDuplicateInvoiceNumber, "Invoice number already exists.")
	shared.RegisterUserSafeMessage(ErrInvoiceTotalsMismatch, "Subtotal plus tax must equal the total.")
	shared.RegisterUserSafeMessage(ErrOfOpening, "Faktur ini berasal dari saldo awal: batalkan saldo awalnya, atau buat nota kredit. Fakturnya dicetak di program lama / This invoice came with the opening balances: undo those, or make a credit note. The old program prints it")
	shared.RegisterUserSafeMessage(ErrInvoicePartlySettled, "This invoice has payments or credit notes and cannot be voided. Correct it with a credit note.")
	shared.RegisterUserSafeMessage(ErrInvalidStatus, "This is not possible in the current status of the document. Reload the page to see it.")
	shared.RegisterUserSafeMessage(ErrVoidReasonRequired, "Give the reason for voiding.")
	shared.RegisterUserSafeMessage(ErrAllocationExceedsPayment, "Untuk faktur ini lebih banyak daripada jumlah yang dibayar / More for the invoice than was paid")
	shared.RegisterUserSafeMessage(ErrCreditExceedsBalance, "Nilai nota kredit melebihi sisa faktur; mungkin faktur sudah dibayar / The credit note is more than what is still open on the invoice; it may have been paid")
	shared.RegisterUserSafeMessage(ErrInsufficientAmount, "The payment is more than what is still open on the invoice.")
	shared.RegisterUserSafeMessage(ErrInvoiceNotFound, "Invoice not found.")
	shared.RegisterUserSafeMessage(ErrCustomerNotFound, "Customer not found.")
	shared.RegisterUserSafeMessage(ErrDeliveryOrderNotFound, "Delivery order not found.")
}

// invoiceTotalsTolerance is the rounding slack allowed between subtotal + tax
// and total.
const invoiceTotalsTolerance = 0.005

// RepositoryPort defines data access methods for AR.
type RepositoryPort interface {
	// Company scoping. Both return ErrInvoiceNotFound /
	// ErrCustomerNotFound for a missing row and a plain error otherwise.
	InvoiceCompanyID(ctx context.Context, invoiceID int64) (int64, error)
	CustomerCompanyID(ctx context.Context, customerID int64) (int64, error)

	// Invoice operations
	// CreateARInvoice stores an invoice with its lines, or nothing.
	CreateARInvoice(ctx context.Context, input CreateARInvoiceInput) (*ARInvoice, error)
	GetARInvoice(ctx context.Context, companyID, id int64) (*ARInvoice, error)
	GetARInvoiceByDelivery(ctx context.Context, companyID, deliveryOrderID int64) (*ARInvoice, error)
	GetARInvoiceWithDetails(ctx context.Context, companyID, id int64) (*ARInvoiceWithDetails, error)
	ListARInvoices(ctx context.Context, req ListARInvoicesRequest) ([]ARInvoice, error)
	ListARInvoiceLines(ctx context.Context, invoiceID int64) ([]ARInvoiceLine, error)
	GetInvoiceBalance(ctx context.Context, companyID, id int64) (total, paid, balance float64, err error)
	CountInvoicesByDelivery(ctx context.Context, companyID, deliveryOrderID int64) (int, error)
	GenerateInvoiceNumber(ctx context.Context, companyID int64) (string, error)

	// Payment operations
	// PaymentByNumber returns the id of the payment of the company with this number, or 0.
	PaymentByNumber(ctx context.Context, companyID int64, number string) (int64, error)
	GeneratePaymentNumber(ctx context.Context, companyID int64) (string, error)
	ListARPayments(ctx context.Context, companyID int64) ([]ARPayment, error)
	ListInvoicePayments(ctx context.Context, invoiceID int64) ([]ARPaymentSummary, error)

	// Integration operations

	// Aging operations
	StatementCustomers(ctx context.Context, companyID int64) ([]StatementCustomer, error)
	Statements(ctx context.Context, companyID, customerID int64, from, to time.Time) ([]Statement, error)
	// Aging is what the customers of a company owe at the end of a day.
	Aging(ctx context.Context, companyID int64, day time.Time) (aging.Buckets, error)

	// WithTxIsolation runs fn in one transaction at isolation level iso.
	WithTxIsolation(ctx context.Context, iso pgx.TxIsoLevel, fn func(context.Context, TxRepository) error) error
}

// DeliveryServicePort for fetching delivery order details.
type DeliveryServicePort interface {
	// GetDeliveryOrderForInvoicing returns ErrDeliveryOrderNotFound unless the company has the order.
	GetDeliveryOrderForInvoicing(ctx context.Context, companyID, id int64) (*DeliveryOrderInfo, error)
}

// DeliveryOrderInfo contains delivery order data for invoicing.
type DeliveryOrderInfo struct {
	ID           int64
	CompanyID    int64
	DocNumber    string
	CustomerID   int64
	CustomerName string
	SalesOrderID int64
	WarehouseID  int64
	Currency     string
	Lines        []DeliveryLineInfo
}

// DeliveryLineInfo contains line data for invoicing.
type DeliveryLineInfo struct {
	ID          int64
	ProductID   int64
	ProductName string
	Quantity    float64
	UnitPrice   float64
	DiscountPct float64
	TaxPct      float64
	Written     units.Written // Quantity and UnitPrice are in the base unit
	OfOrder     bool          // as in CreateARInvoiceLineInput
}

// AccountingServicePort posts receivables to the ledger, on the transaction that
// changes the document: neither exists without the other.
type AccountingServicePort interface {
	CreateARPostingJournalTx(ctx context.Context, tx pgx.Tx, invoice *ARInvoice) error
	// ReverseARInvoiceJournalTx takes back the journal of a voided invoice.
	ReverseARInvoiceJournalTx(ctx context.Context, tx pgx.Tx, invoice *ARInvoice, actorID int64) error
	CreateARCreditNoteJournalTx(ctx context.Context, tx pgx.Tx, creditNote *ARCreditNote, invoice *ARInvoice) error
	CreateARPaymentJournalTx(ctx context.Context, tx pgx.Tx, payment *ARPayment) error
	// CreateARRealizedFXJournalTx posts the difference between the rates of the
	// invoice and of the payment.
	CreateARRealizedFXJournalTx(ctx context.Context, tx pgx.Tx, payment *ARPayment, invoice *ARInvoice, allocation ARAllocationValuation) error
}

// FXRateResolver is the only FX dependency AR is allowed to call.
type FXRateResolver interface {
	Resolve(ctx context.Context, base, quote string, date time.Time) (fx.FXQuote, error)
}

type AuditPort interface {
	Record(context.Context, shared.AuditLog) error
}
type TransactionalAuditPort interface {
	RecordTx(context.Context, pgx.Tx, shared.AuditLog) error
}

type ARInvoiceValuation struct {
	OriginalAmount accountingmoney.Money
	BaseCurrency   string
	BaseAmount     accountingmoney.Money
	Rate           fx.Decimal
	RateDate       time.Time
	Source         string
	LockedAt       time.Time
}

type ARPaymentValuation struct {
	Currency, BaseCurrency     string
	OriginalAmount, BaseAmount accountingmoney.Money
	Rate                       fx.Decimal
	RateDate                   time.Time
	Source                     string
	LockedAt                   time.Time
}
type ARAllocationValuation struct {
	AllocationID, InvoiceID    int64
	Currency, BaseCurrency     string
	OriginalAmount, BaseAmount accountingmoney.Money
	Rate                       fx.Decimal
	RateDate                   time.Time
	Source                     string
	LockedAt                   time.Time
}
type TaxServicePort interface {
	RecordARInvoice(ctx context.Context, companyID, id, actorID int64) error
	RecordARCreditNote(ctx context.Context, companyID, id, actorID int64) error
	// CancelARInvoice runs on the transaction that voids the invoice.
	CancelARInvoice(ctx context.Context, tx pgx.Tx, invoiceID, actorID int64, reason string) error
}

// Service handles AR business logic.
type Service struct {
	repo           RepositoryPort
	delivery       DeliveryServicePort
	accounting     AccountingServicePort
	creditNotes    CreditNoteRepositoryPort
	returnDelivery ReturnDeliveryServicePort
	tax            TaxServicePort
	fxResolver     FXRateResolver
	audit          AuditPort
	free           Freer // nil: a note cannot be more than what is open on its invoice
	planned        PlannedAdvances
}

// legacyFloat is only used when populating the pre-decimal UI-compatible
// fields. Accounting arithmetic must remain in fx.Decimal.
func legacyFloat(value fx.Decimal) float64 {
	result, _ := strconv.ParseFloat(value.String(), 64)
	return result
}

// NewService builds Service instance.
func NewService(repo RepositoryPort) *Service {
	service := &Service{repo: repo}
	if creditNotes, ok := repo.(CreditNoteRepositoryPort); ok {
		service.creditNotes = creditNotes
	}
	return service
}

// SetDeliveryService sets the delivery service for integration.
func (s *Service) SetDeliveryService(delivery DeliveryServicePort) {
	s.delivery = delivery
}

// SetAccountingService sets the accounting service for journal integration.
func (s *Service) SetAccountingService(accounting AccountingServicePort) {
	s.accounting = accounting
}

// OpenInvoice is one that a customer still owes something of.
type OpenInvoice = sqlc.InvoicesToCollectRow

// OpenInvoices lists what customers of a company still owe, with the invoice first in any case.
func (s *Service) OpenInvoices(ctx context.Context, companyID, first int64) ([]OpenInvoice, error) {
	repo, ok := s.repo.(interface {
		OpenInvoices(ctx context.Context, companyID, first int64) ([]OpenInvoice, error)
	})
	if !ok {
		return nil, nil
	}
	return repo.OpenInvoices(ctx, companyID, first)
}

// KeepCredits lets notes be more than what is open on their invoice.
func (s *Service) KeepCredits(free Freer) { s.free = free }

// PlannedAdvances uses the advances that somebody chose for an invoice when it is posted: Hold locks them before the
// journal, and Use settles the invoice with them. GiveBack frees what an invoice has used of any advance when it is voided.
type PlannedAdvances interface {
	Hold(ctx context.Context, tx pgx.Tx, companyID, invoiceID int64) error
	Use(ctx context.Context, tx pgx.Tx, companyID, invoiceID, actorID int64) error
	GiveBack(ctx context.Context, tx pgx.Tx, companyID, invoiceID, actorID int64, why string) error
}

// UseAdvances lets invoices use advances as they are posted.
func (s *Service) UseAdvances(planned PlannedAdvances) { s.planned = planned }

func (s *Service) SetTaxService(service TaxServicePort) { s.tax = service }

func (s *Service) SetFXResolver(resolver FXRateResolver) { s.fxResolver = resolver }
func (s *Service) SetAuditLogger(audit AuditPort)        { s.audit = audit }

// AuditLoggerConfigured reports whether an audit sink is attached; used by
// the composition-root wiring tests.
func (s *Service) AuditLoggerConfigured() bool { return s.audit != nil }

// invoiceForCompany is the company gate of every by-id invoice operation: it
// returns ErrInvoiceNotFound unless the invoice exists and its customer
// belongs to companyID. Database errors are returned as they are.
func (s *Service) invoiceForCompany(ctx context.Context, companyID, invoiceID int64) error {
	if companyID <= 0 || invoiceID <= 0 {
		return ErrInvoiceNotFound
	}
	owner, err := s.repo.InvoiceCompanyID(ctx, invoiceID)
	if err != nil {
		return err
	}
	if owner != companyID {
		return ErrInvoiceNotFound
	}
	return nil
}

// customerForCompany returns ErrCustomerNotFound unless the customer belongs
// to companyID.
func (s *Service) customerForCompany(ctx context.Context, companyID, customerID int64) error {
	if companyID <= 0 || customerID <= 0 {
		return ErrCustomerNotFound
	}
	owner, err := s.repo.CustomerCompanyID(ctx, customerID)
	if err != nil {
		return err
	}
	if owner != companyID {
		return ErrCustomerNotFound
	}
	return nil
}

// CreateARInvoice creates a new AR invoice with lines for a customer of
// companyID.
func (s *Service) CreateARInvoice(ctx context.Context, companyID int64, input CreateARInvoiceInput) (*ARInvoice, error) {
	if input.CustomerID == 0 {
		return nil, errors.New("customer ID required")
	}
	// What parts of an order come to is for the repository to say, which knows the others.
	if input.Total <= 0 && !slices.ContainsFunc(input.Lines, func(l CreateARInvoiceLineInput) bool { return l.OfOrder }) {
		return nil, ErrNothingToBill
	}
	if err := s.customerForCompany(ctx, companyID, input.CustomerID); err != nil {
		return nil, err
	}
	// A total-only invoice (the manual form) has no tax split: the whole
	// total is revenue. Posting credits subtotal + tax against a debit of
	// total, so the three must agree.
	if input.Subtotal == 0 && input.TaxAmount == 0 {
		input.Subtotal = input.Total
	}
	if math.Abs(input.Subtotal+input.TaxAmount-input.Total) > invoiceTotalsTolerance {
		return nil, ErrInvoiceTotalsMismatch
	}

	// Generate number if not provided
	input.Number = strings.TrimSpace(input.Number)
	if input.Number == "" {
		num, err := s.repo.GenerateInvoiceNumber(ctx, companyID)
		if err != nil {
			return nil, err
		}
		input.Number = num
	}

	return s.repo.CreateARInvoice(ctx, input)
}

// CreateARInvoiceFromDelivery creates an invoice from a delivered order of
// companyID.
func (s *Service) CreateARInvoiceFromDelivery(ctx context.Context, companyID int64, input CreateARInvoiceFromDeliveryInput) (*ARInvoice, error) {
	if s.delivery == nil {
		return nil, errors.New("delivery service not configured")
	}
	if companyID <= 0 {
		return nil, ErrDeliveryOrderNotFound
	}

	// Get delivery order details; a delivery order of another company is
	// reported as missing before anything else is looked at.
	do, err := s.delivery.GetDeliveryOrderForInvoicing(ctx, companyID, input.DeliveryOrderID)
	if err != nil {
		return nil, err
	}

	// Check if already invoiced
	count, err := s.repo.CountInvoicesByDelivery(ctx, companyID, input.DeliveryOrderID)
	if err != nil {
		return nil, err
	}
	if count > 0 {
		return nil, ErrAlreadyInvoiced
	}

	// Calculate totals
	subtotal, taxAmount, total := fx.MustDecimal("0"), fx.MustDecimal("0"), fx.MustDecimal("0")
	hundred := fx.MustDecimal("100")
	var lines []CreateARInvoiceLineInput

	for _, line := range do.Lines {
		quantity, err := fx.FromLegacyFloat(line.Quantity, 6)
		if err != nil {
			return nil, err
		}
		unitPrice, err := fx.FromLegacyFloat(line.UnitPrice, 6)
		if err != nil {
			return nil, err
		}
		discount, err := fx.FromLegacyFloat(line.DiscountPct, 6)
		if err != nil {
			return nil, err
		}
		tax, err := fx.FromLegacyFloat(line.TaxPct, 6)
		if err != nil {
			return nil, err
		}
		lineSubtotal := quantity.Mul(unitPrice).Mul(fx.MustDecimal("1").Sub(discount.Div(hundred))).Round(2)
		lineTax := lineSubtotal.Mul(tax.Div(hundred)).Round(2)
		lineTotal := lineSubtotal.Add(lineTax).Round(2)

		subtotal = subtotal.Add(lineSubtotal)
		taxAmount = taxAmount.Add(lineTax)
		total = total.Add(lineTotal)

		lines = append(lines, CreateARInvoiceLineInput{
			DeliveryOrderLineID: line.ID,
			ProductID:           line.ProductID,
			Description:         line.ProductName,
			Quantity:            line.Quantity,
			UnitPrice:           line.UnitPrice,
			DiscountPct:         line.DiscountPct,
			TaxPct:              line.TaxPct,
			Written:             line.Written,
			OfOrder:             line.OfOrder,
		})
	}

	// Create invoice
	return s.CreateARInvoice(ctx, companyID, CreateARInvoiceInput{
		CustomerID:      do.CustomerID,
		SOID:            do.SalesOrderID,
		DeliveryOrderID: do.ID,
		Currency:        do.Currency,
		Subtotal:        legacyFloat(subtotal),
		TaxAmount:       legacyFloat(taxAmount),
		Total:           legacyFloat(total),
		DueDate:         input.DueDate,
		CreatedBy:       input.CreatedBy,
		Lines:           lines,
	})
}

// GetARInvoice retrieves an invoice of companyID by ID.
func (s *Service) GetARInvoice(ctx context.Context, companyID, id int64) (*ARInvoice, error) {
	if err := s.invoiceForCompany(ctx, companyID, id); err != nil {
		return nil, err
	}
	return s.repo.GetARInvoice(ctx, companyID, id)
}

// GetARInvoiceWithDetails retrieves an invoice of companyID with lines and
// payments.
func (s *Service) GetARInvoiceWithDetails(ctx context.Context, companyID, id int64) (*ARInvoiceWithDetails, error) {
	if err := s.invoiceForCompany(ctx, companyID, id); err != nil {
		return nil, err
	}
	return s.repo.GetARInvoiceWithDetails(ctx, companyID, id)
}

// ListARInvoices returns the invoices of companyID with optional filtering;
// req.CompanyID is always replaced by companyID.
func (s *Service) ListARInvoices(ctx context.Context, companyID int64, req ListARInvoicesRequest) ([]ARInvoice, error) {
	if companyID <= 0 {
		return nil, nil
	}
	req.CompanyID = companyID
	if req.Limit == 0 {
		req.Limit = 50
	}
	return s.repo.ListARInvoices(ctx, req)
}

// PostARInvoice posts a draft invoice of companyID and creates the
// accounting entry.
func (s *Service) PostARInvoice(ctx context.Context, companyID int64, input PostARInvoiceInput) error {
	if err := s.invoiceForCompany(ctx, companyID, input.InvoiceID); err != nil {
		return err
	}
	invoice, err := s.repo.GetARInvoice(ctx, companyID, input.InvoiceID)
	if err != nil {
		return err
	}
	if invoice == nil {
		return ErrInvoiceNotFound
	}
	// Posting is idempotent: an already POSTED invoice has its journal and tax
	// capture, so a repeat call is a no-op rather than a re-run of the hooks.
	if invoice.Status == ARStatusPosted {
		return nil
	}
	if invoice.Status != ARStatusDraft {
		return ErrInvalidStatus
	}
	// The journal is posted (and audited) as the posting user; the invoice
	// was loaded before posting, so its PostedBy is still empty.
	postedBy := input.PostedBy
	invoice.PostedBy = &postedBy
	valuation, err := s.resolveInvoiceValuation(ctx, invoice)
	if err != nil {
		return err
	}

	invoice.BaseCurrency, invoice.BaseAmount, invoice.FXRate = valuation.BaseCurrency, valuation.BaseAmount, valuation.Rate
	invoice.FXRateDate, invoice.FXRateSource, invoice.FXRateLockedAt = valuation.RateDate, valuation.Source, valuation.LockedAt
	err = s.repo.WithTxIsolation(ctx, pgx.ReadCommitted, func(txctx context.Context, tx TxRepository) error {
		if err := tx.PostARInvoiceWithValuation(txctx, input.InvoiceID, input.PostedBy, *valuation); err != nil {
			return err
		}
		if s.planned != nil {
			if err := s.planned.Hold(txctx, tx.PGXTx(), companyID, invoice.ID); err != nil {
				return err
			}
		}
		if s.accounting != nil {
			if err := s.accounting.CreateARPostingJournalTx(txctx, tx.PGXTx(), invoice); err != nil {
				return err
			}
		}
		if s.planned != nil {
			if err := s.planned.Use(txctx, tx.PGXTx(), companyID, invoice.ID, input.PostedBy); err != nil {
				return err
			}
		}
		return s.auditTx(txctx, tx, shared.AuditLog{ActorID: input.PostedBy, Action: "post", Entity: "ar_invoice", EntityID: strconv.FormatInt(invoice.ID, 10), Meta: map[string]any{"fx_rate": valuation.Rate.String()}})
	})
	if err != nil {
		return err
	}

	if s.tax != nil {
		taxLater(ctx, "invoice", invoice.ID, s.tax.RecordARInvoice(ctx, companyID, invoice.ID, input.PostedBy))
	}
	return nil
}

// taxLater notes that a posted document has no tax record yet. That is no
// reason to call the posting a failure: the document is saved, the database has
// queued the record, and the worker repeats it. The tax page lists what is open.
func taxLater(ctx context.Context, kind string, id int64, err error) {
	if err != nil {
		slog.WarnContext(ctx, "tax record of a posted document is outstanding", slog.String("document", "ar "+kind), slog.Int64("id", id), slog.Any("error", err))
	}
}

// auditTx records the change on its transaction when the audit log can.
func (s *Service) auditTx(ctx context.Context, tx TxRepository, entry shared.AuditLog) error {
	if audit, ok := s.audit.(TransactionalAuditPort); ok {
		return audit.RecordTx(ctx, tx.PGXTx(), entry)
	}
	return nil
}

func (s *Service) resolveInvoiceValuation(ctx context.Context, inv *ARInvoice) (*ARInvoiceValuation, error) {
	base := inv.BaseCurrency
	if base == "" {
		base = "IDR"
	}
	if inv.Currency == "" || inv.Currency == base {
		now := time.Now()
		original := accountingmoney.Must(strconv.FormatFloat(inv.Total, 'f', 2, 64), 2)
		return &ARInvoiceValuation{OriginalAmount: original, BaseCurrency: base, BaseAmount: original, Rate: fx.MustDecimal("1"), RateDate: now, Source: "INTERNAL", LockedAt: now}, nil
	}
	if s.fxResolver == nil {
		return nil, errors.New("ar: FX resolver is required for foreign-currency invoice")
	}
	now := time.Now()
	quote, err := s.fxResolver.Resolve(ctx, base, inv.Currency, now)
	if err != nil {
		return nil, err
	}
	originalText := inv.OriginalAmount.String()
	if inv.OriginalAmount.Cmp(accountingmoney.Money{}) == 0 && inv.Total != 0 {
		originalText = strconv.FormatFloat(inv.Total, 'f', 2, 64)
	}
	original, err := fx.ParseDecimal(originalText)
	if err != nil {
		return nil, err
	}
	amount, err := fx.CalculateBaseAmount(original, quote.Rate)
	if err != nil {
		return nil, err
	}
	baseAmount, err := accountingmoney.Parse(amount.String(), 2)
	if err != nil {
		return nil, err
	}
	return &ARInvoiceValuation{OriginalAmount: accountingmoney.Must(original.String(), 2), BaseCurrency: base, BaseAmount: baseAmount, Rate: quote.Rate, RateDate: quote.RateDate, Source: quote.Source, LockedAt: now}, nil
}

// VoidARInvoice voids an invoice of companyID that nothing has been paid or
// credited on. The journal of a posted one is taken back in the same
// transaction.
func (s *Service) VoidARInvoice(ctx context.Context, companyID int64, input VoidARInvoiceInput) error {
	if err := s.invoiceForCompany(ctx, companyID, input.InvoiceID); err != nil {
		return err
	}
	if strings.TrimSpace(input.VoidReason) == "" {
		return ErrVoidReasonRequired
	}
	invoice, err := s.repo.GetARInvoice(ctx, companyID, input.InvoiceID)
	if err != nil {
		return err
	}
	if invoice == nil {
		return ErrInvoiceNotFound
	}
	if invoice.OpeningID != 0 {
		return ErrOfOpening
	}
	return s.repo.WithTxIsolation(ctx, pgx.ReadCommitted, func(ctx context.Context, tx TxRepository) error {
		ids := []int64{invoice.ID}
		locked, err := tx.LockInvoicesForUpdate(ctx, ids)
		if err != nil {
			return err
		}
		if len(locked) != 1 {
			return ErrInvoiceNotFound
		}
		balances, err := tx.InvoiceBalancesTx(ctx, ids)
		if err != nil {
			return err
		}
		if s.planned != nil && balances[invoice.ID] < locked[0].Total-0.004 {
			if err := s.planned.GiveBack(ctx, tx.PGXTx(), companyID, invoice.ID, input.VoidedBy, input.VoidReason); err != nil {
				return err
			}
			if locked, err = tx.LockInvoicesForUpdate(ctx, ids); err != nil {
				return err
			}
			if balances, err = tx.InvoiceBalancesTx(ctx, ids); err != nil {
				return err
			}
		}
		if math.Abs(balances[invoice.ID]-locked[0].Total) > 0.004 {
			return ErrInvoicePartlySettled
		}
		if locked[0].Status != ARStatusDraft && locked[0].Status != ARStatusPosted {
			return ErrInvalidStatus
		}
		posted := locked[0].Status == ARStatusPosted
		if err := tx.VoidARInvoice(ctx, invoice.ID, input.VoidedBy, input.VoidReason); err != nil {
			return err
		}
		if posted && s.accounting != nil {
			if err := s.accounting.ReverseARInvoiceJournalTx(ctx, tx.PGXTx(), invoice, input.VoidedBy); err != nil {
				return err
			}
		}
		if posted && s.tax != nil {
			if err := s.tax.CancelARInvoice(ctx, tx.PGXTx(), invoice.ID, input.VoidedBy, input.VoidReason); err != nil {
				return err
			}
		}
		return s.auditTx(ctx, tx, shared.AuditLog{ActorID: input.VoidedBy, Action: "void", Entity: "ar_invoice", EntityID: strconv.FormatInt(invoice.ID, 10), Meta: map[string]any{"reason": input.VoidReason}})
	})
}

// RegisterARPayment records a payment and allocates it to invoice(s) of
// companyID. Every allocated invoice must belong to companyID, so a payment
// never spans companies (its company is that of ar_payments.ar_invoice_id).
func (s *Service) RegisterARPayment(ctx context.Context, companyID int64, input CreateARPaymentInput) (*ARPayment, error) {
	ctx = shared.WithAuditCompany(ctx, companyID) // an online payment arrives in a job
	amount, err := fx.FromLegacyFloat(input.Amount, 2)
	if err != nil || amount.Cmp(fx.MustDecimal("0")) <= 0 {
		return nil, errors.New("amount must be positive")
	}
	if (len(input.Allocations) == 0) != (input.OnAccountOf != 0) {
		return nil, errors.New("at least one allocation required")
	}

	// Validate allocations don't exceed payment amount and resolve one locked
	// payment quote for all allocations.
	totalAllocated := fx.MustDecimal("0")
	input.Amount = cents(input.Amount)
	input.Allocations = perInvoice(input.Allocations)
	allocatedPerInvoice := make(map[int64]fx.Decimal, len(input.Allocations))
	invoiceIDs := make([]int64, 0, len(input.Allocations))
	var firstInvoice *ARInvoice
	invoices := make(map[int64]*ARInvoice, len(input.Allocations))
	for _, alloc := range input.Allocations {
		allocated, err := fx.FromLegacyFloat(alloc.Amount, 2)
		if err != nil || allocated.Cmp(fx.MustDecimal("0")) <= 0 {
			return nil, errors.New("allocation amount must be positive")
		}
		totalAllocated = totalAllocated.Add(allocated)

		if err := s.invoiceForCompany(ctx, companyID, alloc.ARInvoiceID); err != nil {
			return nil, err
		}
		invoice, err := s.repo.GetARInvoice(ctx, companyID, alloc.ARInvoiceID)
		if err != nil {
			return nil, err
		}
		if invoice == nil {
			return nil, ErrInvoiceNotFound
		}
		if invoice.Status != ARStatusPosted {
			return nil, ErrInvalidStatus
		}
		if firstInvoice == nil {
			firstInvoice = invoice
		}
		invoices[invoice.ID] = invoice
		if input.Currency == "" {
			input.Currency = invoice.Currency
		}
		if input.Currency != invoice.Currency {
			return nil, errors.New("payment allocations must use one currency")
		}

		allocatedPerInvoice[alloc.ARInvoiceID] = allocated
		invoiceIDs = append(invoiceIDs, alloc.ARInvoiceID)
	}
	sort.Slice(invoiceIDs, func(i, j int) bool { return invoiceIDs[i] < invoiceIDs[j] })
	if input.OnAccountOf != 0 {
		if err := s.invoiceForCompany(ctx, companyID, input.OnAccountOf); err != nil {
			return nil, err
		}
		if firstInvoice, err = s.repo.GetARInvoice(ctx, companyID, input.OnAccountOf); err != nil {
			return nil, err
		}
		if firstInvoice == nil {
			return nil, ErrInvoiceNotFound
		}
		if input.Currency != "" && input.Currency != firstInvoice.Currency {
			return nil, errors.New("payment allocations must use one currency")
		}
		input.Currency = firstInvoice.Currency
	}

	if totalAllocated.Cmp(amount) > 0 {
		return nil, ErrAllocationExceedsPayment
	}
	if input.Currency == "" {
		input.Currency = "IDR"
	}
	baseCurrency := "IDR"
	if firstInvoice != nil && firstInvoice.BaseCurrency != "" {
		baseCurrency = firstInvoice.BaseCurrency
	}
	rate, err := s.resolvePaymentRate(ctx, baseCurrency, input.Currency, input.PaidAt)
	if err != nil {
		return nil, err
	}
	paymentRate := rate.Rate
	paymentBase, err := fx.CalculateBaseAmount(amount, paymentRate)
	if err != nil {
		return nil, err
	}
	paymentVal := ARPaymentValuation{Currency: input.Currency, BaseCurrency: baseCurrency, OriginalAmount: accountingmoney.Must(amount.String(), 2), BaseAmount: accountingmoney.Must(paymentBase.String(), 2), Rate: paymentRate, RateDate: rate.RateDate, Source: rate.Source, LockedAt: time.Now()}
	allocVals := make([]ARAllocationValuation, 0, len(input.Allocations))
	rest := amount // each part is worth what the rest is worth less after it, so that rounding leaves nothing over
	for _, alloc := range input.Allocations {
		allocated, err := fx.FromLegacyFloat(alloc.Amount, 2)
		if err != nil {
			return nil, err
		}
		settled := rest.Mul(paymentRate).Round(2).Sub(rest.Sub(allocated).Mul(paymentRate).Round(2))
		rest = rest.Sub(allocated)
		allocVals = append(allocVals, ARAllocationValuation{InvoiceID: alloc.ARInvoiceID, Currency: input.Currency, BaseCurrency: baseCurrency, OriginalAmount: accountingmoney.Must(allocated.String(), 2), BaseAmount: accountingmoney.Must(settled.Round(2).String(), 2), Rate: paymentRate, RateDate: rate.RateDate, Source: rate.Source, LockedAt: time.Now()})
	}

	// Generate number if not provided
	if input.Number == "" {
		num, err := s.repo.GeneratePaymentNumber(ctx, companyID)
		if err != nil {
			return nil, err
		}
		input.Number = num
	}

	payment := &ARPayment{Number: input.Number, Amount: input.Amount, Currency: paymentVal.Currency, OriginalAmount: paymentVal.OriginalAmount, BaseCurrency: paymentVal.BaseCurrency, BaseAmount: paymentVal.BaseAmount, FXRate: paymentVal.Rate, FXRateDate: paymentVal.RateDate, FXRateSource: paymentVal.Source, FXRateLockedAt: paymentVal.LockedAt, PaidAt: input.PaidAt, Method: input.Method, Note: input.Note, CreatedBy: input.CreatedBy}
	err = s.repo.WithTxIsolation(ctx, pgx.ReadCommitted, func(txctx context.Context, tx TxRepository) error {
		if err := shared.FirstTime(txctx, tx.PGXTx()); err != nil {
			return err
		}
		if err := checkPaymentAllocations(txctx, tx, invoiceIDs, allocatedPerInvoice); err != nil {
			return err
		}
		if input.Number == "" {
			number, err := tx.GeneratePaymentNumber(txctx, companyID)
			if err != nil {
				return err
			}
			input.Number = number
			payment.Number = number
		}
		created, err := tx.CreateARPayment(txctx, input)
		if err != nil {
			return err
		}
		payment.ID = created.ID
		if err := tx.UpdateARPaymentValuation(txctx, payment.ID, paymentVal); err != nil {
			return err
		}
		if s.accounting != nil {
			if err := periods.HoldLater(txctx, tx.PGXTx(), companyID, payment.PaidAt, invoiceDays(invoices)...); err != nil {
				return err
			}
			if err := s.accounting.CreateARPaymentJournalTx(txctx, tx.PGXTx(), payment); err != nil {
				return err
			}
		}
		for i, alloc := range input.Allocations {
			if err := tx.CreatePaymentAllocation(txctx, payment.ID, alloc.ARInvoiceID, alloc.Amount); err != nil {
				return err
			}
			if err := tx.UpdateARAllocationValuation(txctx, payment.ID, alloc.ARInvoiceID, allocVals[i]); err != nil {
				return err
			}
			if s.accounting != nil {
				if err := s.accounting.CreateARRealizedFXJournalTx(txctx, tx.PGXTx(), payment, invoices[alloc.ARInvoiceID], allocVals[i]); err != nil {
					return err
				}
			}
			if err := s.auditTx(txctx, tx, shared.AuditLog{ActorID: input.CreatedBy, Action: "record", Entity: "ar_payment", EntityID: strconv.FormatInt(payment.ID, 10), Meta: map[string]any{"fx_rate": paymentVal.Rate.String(), "allocation_id": alloc.ARInvoiceID}}); err != nil {
				return err
			}
		}
		if input.OnAccountOf != 0 {
			return s.auditTx(txctx, tx, shared.AuditLog{ActorID: input.CreatedBy, Action: "record", Entity: "ar_payment", EntityID: strconv.FormatInt(payment.ID, 10), Meta: map[string]any{"fx_rate": paymentVal.Rate.String(), "on_account": true, "invoice_id": input.OnAccountOf}})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return payment, nil
}

// cents rounds an amount to what is stored and booked, so that an invoice is not
// left open by a fraction nobody can pay.
func cents(amount float64) float64 { return fx.RoundFloat(amount, 2) }

// perInvoice adds up what one payment allocates to the same invoice: it is
// valued, and its exchange difference booked, once for each invoice.
func perInvoice(allocations []PaymentAllocationInput) []PaymentAllocationInput {
	merged := make([]PaymentAllocationInput, 0, len(allocations))
	for _, allocation := range allocations {
		allocation.Amount = cents(allocation.Amount)
		same := func(m PaymentAllocationInput) bool { return m.ARInvoiceID == allocation.ARInvoiceID }
		if i := slices.IndexFunc(merged, same); i >= 0 && allocation.Amount > 0 {
			merged[i].Amount = cents(merged[i].Amount + allocation.Amount)
			continue
		}
		merged = append(merged, allocation)
	}
	return merged
}

// checkPaymentAllocations is the first step of the payment transaction: it
// locks the allocated invoices (ids sorted), reads their balances after the
// lock, and then per invoice requires a payable status (ErrInvalidStatus)
// before the summed allocation fits the balance (ErrInsufficientAmount).
// A payment that queued behind a concurrent one re-reads the row and the
// allocations that one committed, so it fails here instead of overpaying.
func checkPaymentAllocations(ctx context.Context, tx TxRepository, ids []int64, allocated map[int64]fx.Decimal) error {
	locked, err := tx.LockInvoicesForUpdate(ctx, ids)
	if err != nil {
		return err
	}
	if len(locked) != len(ids) {
		return ErrInvoiceNotFound
	}
	balances, err := tx.InvoiceBalancesTx(ctx, ids)
	if err != nil {
		return err
	}
	for _, inv := range locked {
		// PAID is accepted here and refused by the balance check: the
		// payment trigger flips an invoice to PAID only once payments cover
		// the total, so its balance is never positive, and a payment that
		// lost the race to a full payment reports the exceeded balance.
		if inv.Status != ARStatusPosted && inv.Status != ARStatusPaid {
			return ErrInvalidStatus
		}
		balance, err := fx.FromLegacyFloat(balances[inv.ID], 2)
		if err != nil || allocated[inv.ID].Cmp(balance) > 0 {
			return ErrInsufficientAmount
		}
	}
	return nil
}

func (s *Service) resolvePaymentRate(ctx context.Context, base, currency string, date time.Time) (fx.FXQuote, error) {
	if currency == "" || currency == base {
		return fx.FXQuote{BaseCurrency: base, QuoteCurrency: currency, Rate: fx.MustDecimal("1"), RateDate: date, Source: "INTERNAL"}, nil
	}
	if s.fxResolver == nil {
		return fx.FXQuote{}, errors.New("ar: FX resolver is required for foreign-currency payment")
	}
	return s.fxResolver.Resolve(ctx, base, currency, date)
}

// GetARPayments returns the AR payments of companyID.
func (s *Service) GetARPayments(ctx context.Context, companyID int64) ([]ARPayment, error) {
	if companyID <= 0 {
		return nil, nil
	}
	return s.repo.ListARPayments(ctx, companyID)
}

// Aging is what the customers of companyID owe at the end of a day, by how long it is overdue.
func (s *Service) Aging(ctx context.Context, companyID int64, day time.Time) (aging.Buckets, error) {
	if companyID <= 0 {
		return aging.Buckets{}, nil
	}
	return s.repo.Aging(ctx, companyID, day)
}

// invoiceDays are the days on which invoices were posted.
func invoiceDays(invoices map[int64]*ARInvoice) (days []*time.Time) {
	for _, invoice := range invoices {
		days = append(days, invoice.PostedAt)
	}
	return days
}
