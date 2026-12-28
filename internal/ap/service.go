package ap

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	accountingmoney "github.com/odyssey-erp/odyssey-erp/internal/accounting/money"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/periods"
	"github.com/odyssey-erp/odyssey-erp/internal/aging"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/credits"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/procurement"
	shared "github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/tax"
)

var (
	ErrInvoiceNotFound = errors.New("invoice not found")
	ErrPaymentNotFound = errors.New("payment not found")
	ErrInvalidStatus   = errors.New("invalid status for operation")
	ErrAlreadyInvoiced = errors.New("invoice already exists for GRN")
	// ErrCompanyRequired refuses a document without a company.
	ErrCompanyRequired = errors.New("ap: company is required")
	// ErrSourceNotFound hides a goods receipt, order or return of another
	// company behind the answer for a missing one.
	ErrSourceNotFound = errors.New("ap: source document not found")
	// ErrGRNHasNoPO refuses to invoice a GRN without a purchase order: its
	// lines cannot be linked to PO lines, so matching can never pass.
	ErrGRNHasNoPO = errors.New("ap: GRN has no purchase order")
	// ErrGRNLineHasNoPOLine is returned when a GRN line's product is not on
	// the GRN's purchase order.
	ErrGRNLineHasNoPOLine = errors.New("ap: GRN line product is not on the purchase order")
	// ErrInvoicePartlySettled refuses to void an invoice that has payments or
	// debit notes.
	ErrInvoicePartlySettled = errors.New("ap: invoice has payments or debit notes")
	// ErrOfOpening refuses to void an invoice that came with the opening balances, and to withhold tax from it.
	ErrOfOpening = errors.New("ap: the invoice is part of the opening balances")
	// ErrAllocationExceedsBalance refuses to pay more than is open.
	ErrAllocationExceedsBalance = errors.New("ap: allocation exceeds invoice balance")
	// ErrAllocationExceedsPayment refuses to settle more than was paid.
	ErrAllocationExceedsPayment = errors.New("ap: total allocation exceeds payment amount")
)

func init() {
	shared.RegisterUserSafeMessage(ErrGRNHasNoPO, "GRN has no purchase order; create a PO-backed GRN or a PO invoice.")
	shared.RegisterUserSafeMessage(ErrInvalidStatus, "This is not possible in the current status of the document. Reload the page to see it.")
	shared.RegisterUserSafeMessage(ErrOfOpening, "Faktur ini berasal dari saldo awal: batalkan saldo awalnya, atau buat nota debit. Jumlahnya sudah tanpa pajak yang dipotong / This invoice came with the opening balances: undo those, or make a debit note. Its amount is without the tax that was withheld")
	shared.RegisterUserSafeMessage(ErrInvoicePartlySettled, "This invoice has payments or debit notes and cannot be voided. Correct it with a debit note.")
	shared.RegisterUserSafeMessage(ErrAllocationExceedsPayment, "Untuk faktur ini lebih banyak daripada jumlah yang dibayar / More for the invoice than was paid")
	shared.RegisterUserSafeMessage(ErrAllocationExceedsBalance, "The payment is more than what is still open on the invoice.")
	shared.RegisterUserSafeMessage(ErrGRNLineHasNoPOLine, "A GRN line's product is not on the purchase order.")
}

type Service struct {
	repo               Repository
	procurementService *procurement.Service
	integration        procurement.IntegrationHandler
	tax                TaxServicePort
	fxResolver         FXRateResolver
	audit              AuditPort
	free               Freer // nil: a note cannot be more than what is open on its invoice
	planned            PlannedAdvances
}

// legacyFloat is only used to populate UI-compatible float fields after the
// exact calculation has completed.
func legacyFloat(value fx.Decimal) float64 {
	result, _ := strconv.ParseFloat(value.String(), 64)
	return result
}

// FXRateResolver is the only FX dependency AP is allowed to call.
type FXRateResolver interface {
	Resolve(ctx context.Context, base, quote string, date time.Time) (fx.FXQuote, error)
}

type ValuatedAPInvoicePoster interface {
	PostAPInvoiceWithValuation(context.Context, PostAPInvoiceInput, APInvoiceValuation) error
}

type TxValuatedAPInvoicePoster interface {
	PostAPInvoiceWithValuation(context.Context, PostAPInvoiceInput, APInvoiceValuation) error
}
type AuditPort interface {
	Record(context.Context, shared.AuditLog) error
}
type TransactionalAuditPort interface {
	RecordTx(context.Context, pgx.Tx, shared.AuditLog) error
}

type APInvoiceValuation struct {
	OriginalAmount accountingmoney.Money
	BaseCurrency   string
	BaseAmount     accountingmoney.Money
	Rate           fx.Decimal
	RateDate       time.Time
	Source         string
	LockedAt       time.Time
}

type APPaymentValuation struct {
	Currency, BaseCurrency     string
	OriginalAmount, BaseAmount accountingmoney.Money
	Rate                       fx.Decimal
	RateDate                   time.Time
	Source                     string
	LockedAt                   time.Time
}
type APAllocationValuation struct {
	AllocationID, InvoiceID    int64
	Currency, BaseCurrency     string
	OriginalAmount, BaseAmount accountingmoney.Money
	Rate                       fx.Decimal
	RateDate                   time.Time
	Source                     string
	LockedAt                   time.Time
}
type TxAPPaymentValuationWriter interface {
	UpdateAPPaymentValuation(context.Context, int64, APPaymentValuation) error
	UpdateAPAllocationValuation(context.Context, int64, int64, APAllocationValuation) error
}
type TransactionalAPPaymentFXJournalPort interface {
	CreateAPRealizedFXJournalTx(context.Context, pgx.Tx, *APPayment, *APInvoice, APAllocationValuation) error
}

type TaxServicePort interface {
	RecordAPInvoice(ctx context.Context, companyID, id, actorID int64) error
	RecordAPDebitNote(ctx context.Context, companyID, id, actorID int64) error
	// Deduct says what is withheld from a payment for an invoice, on the transaction that makes
	// the payment and holds the invoice; RecordDeduction records it once the payment has an id.
	Deduct(ctx context.Context, tx pgx.Tx, payment tax.SupplierPayment) (tax.Deduction, error)
	RecordDeduction(ctx context.Context, tx pgx.Tx, d tax.Deduction, paymentID, actorID int64, paidAt time.Time) (int64, error)
	// DeductWithInvoice says what is withheld from a posted invoice at once, and on which day.
	DeductWithInvoice(ctx context.Context, tx pgx.Tx, invoiceID int64) (tax.Deduction, error)
	credits.Tax
	// CancelAPInvoice runs on the transaction that voids the invoice.
	CancelAPInvoice(ctx context.Context, tx pgx.Tx, invoiceID, actorID int64, reason string) error
}

func NewService(repo Repository, procService *procurement.Service) *Service {
	return &Service{
		repo:               repo,
		procurementService: procService,
	}
}

// SetIntegrationHandler injects the accounting integration hooks.
func (s *Service) SetIntegrationHandler(handler procurement.IntegrationHandler) {
	s.integration = handler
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

// IntegrationHandlerConfigured reports whether ledger hooks are attached;
// without them a posted invoice has no journal. Used by wiring tests.
func (s *Service) IntegrationHandlerConfigured() bool { return s.integration != nil }

// CreateAPInvoice creates a new AP invoice manually.
func (s *Service) CreateAPInvoice(ctx context.Context, input CreateAPInvoiceInput) (APInvoice, error) {
	if input.CompanyID <= 0 {
		return APInvoice{}, ErrCompanyRequired
	}
	if len(input.Lines) == 0 {
		return APInvoice{}, errors.New("at least one line is required")
	}
	return s.createInvoice(ctx, input, nil)
}

// createInvoice stores an invoice. lines, if any, says in the transaction what is left to bill of an order, or of freight:
// two people may bill the same at the same moment.
func (s *Service) createInvoice(ctx context.Context, input CreateAPInvoiceInput, lines func(ctx context.Context, tx TxRepository) ([]CreateAPInvoiceLineInput, error)) (APInvoice, error) {
	// The table refuses it as well. Asked here, before the transaction, it needs no second connection.
	if document := input.SupplierDocumentNumber; document != nil && *document != "" {
		if taken, err := s.repo.CheckDuplicateInvoice(ctx, input.CompanyID, input.SupplierID, *document); err != nil {
			return APInvoice{}, err
		} else if taken {
			return APInvoice{}, ErrDocumentTaken
		}
	}
	var invoiceID int64
	err := s.repo.WithTx(ctx, func(ctx context.Context, tx TxRepository) error {
		if lines != nil {
			var err error
			if input.POID != nil {
				err = tx.HoldOrder(ctx, input.CompanyID, *input.POID)
			}
			if err == nil {
				input.Lines, err = lines(ctx, tx)
			}
			if err != nil {
				return err
			}
		}
		// Generate number if not provided
		if input.Number == "" {
			num, err := tx.GenerateAPInvoiceNumber(ctx, input.CompanyID)
			if err != nil {
				return err
			}
			input.Number = num
		}

		// Calculate totals from lines
		zero := fx.MustDecimal("0")
		sum := amounts{zero, zero, zero}
		for _, line := range input.Lines {
			a, err := line.amounts()
			if err != nil {
				return err
			}
			sum = amounts{sum.net.Add(a.net), sum.tax.Add(a.tax), sum.total.Add(a.total)}
		}
		input.Subtotal, input.TaxAmount, input.Total = legacyFloat(sum.net), legacyFloat(sum.tax), legacyFloat(sum.total)

		id, err := tx.CreateAPInvoice(ctx, input)
		if err != nil {
			return err
		}
		invoiceID = id

		for _, line := range input.Lines {
			if err := tx.CreateAPInvoiceLine(ctx, line, id); err != nil {
				return err
			}
		}
		return nil
	})

	if err != nil {
		return APInvoice{}, err
	}

	return s.repo.GetAPInvoice(ctx, input.CompanyID, invoiceID)
}

// CreateAPInvoiceFromGRN creates an invoice from a Goods Receipt Note.
func (s *Service) CreateAPInvoiceFromGRN(ctx context.Context, input CreateAPInvoiceFromGRNInput) (APInvoice, error) {
	// 1. Get GRN details
	if input.CompanyID <= 0 {
		return APInvoice{}, ErrSourceNotFound
	}
	grn, lines, err := s.procurementService.GetGRNWithLines(ctx, input.CompanyID, input.GRNID)
	if errors.Is(err, procurement.ErrNotFound) {
		return APInvoice{}, ErrSourceNotFound
	}
	if err != nil {
		return APInvoice{}, fmt.Errorf("failed to get GRN: %w", err)
	}
	if input.DueDate.IsZero() {
		input.DueDate = time.Now().AddDate(0, 0, 30)
	}

	if grn.Status != procurement.GRNStatusPosted {
		return APInvoice{}, errors.New("GRN must be posted before invoicing")
	}
	if grn.POID == 0 {
		return APInvoice{}, ErrGRNHasNoPO
	}

	// 2. Prepare Invoice Input
	currency := "IDR"
	invInput := CreateAPInvoiceInput{
		CompanyID:  input.CompanyID,
		SupplierID: grn.SupplierID,
		GRNID:      &grn.ID,
		DueDate:    input.DueDate,
		CreatedBy:  input.CreatedBy,
		Currency:   currency,
		Number:     input.Number,
	}
	po, poLines, err := s.procurementService.GetPOWithLines(ctx, input.CompanyID, grn.POID)
	if err != nil {
		return APInvoice{}, fmt.Errorf("failed to load PO for GRN: %w", err)
	}
	if po.SupplierID != grn.SupplierID {
		return APInvoice{}, errors.New("GRN supplier does not match PO supplier")
	}
	if po.Status != procurement.POStatusApproved && po.Status != procurement.POStatusClosed {
		return APInvoice{}, errors.New("PO must be approved before invoicing GRN")
	}
	if po.Currency != "" {
		currency = po.Currency
		invInput.Currency = currency
	}
	poID := grn.POID
	invInput.POID = &poID

	// 3. Map lines, at the price and tax of the order, not at what the stock was valued with.
	return s.createInvoice(ctx, invInput, func(ctx context.Context, tx TxRepository) ([]CreateAPInvoiceLineInput, error) {
		if billed, err := tx.BilledByReceipt(ctx, grn.ID); err != nil {
			return nil, err
		} else if billed {
			return nil, ErrAlreadyInvoiced
		}
		facts, err := tx.FactsOfOrder(ctx, grn.POID)
		if err != nil {
			return nil, fmt.Errorf("failed to load what the order has seen: %w", err)
		}
		bill, err := billReceipt(lines, poLines, facts)
		if err != nil {
			return nil, fmt.Errorf("GRN %d, PO %d: %w", grn.ID, grn.POID, err)
		}
		return bill, nil
	})
}

// CreateAPInvoiceFromPO creates an invoice from an approved PO.
func (s *Service) CreateAPInvoiceFromPO(ctx context.Context, input CreateAPInvoiceFromPOInput) (APInvoice, error) {
	if input.CompanyID <= 0 {
		return APInvoice{}, ErrSourceNotFound
	}
	po, lines, err := s.procurementService.GetPOWithLines(ctx, input.CompanyID, input.POID)
	if errors.Is(err, procurement.ErrNotFound) {
		return APInvoice{}, ErrSourceNotFound
	}
	if err != nil {
		return APInvoice{}, fmt.Errorf("failed to get PO: %w", err)
	}
	if input.DueDate.IsZero() {
		input.DueDate = time.Now().AddDate(0, 0, 30)
	}

	if po.Status != procurement.POStatusApproved && po.Status != procurement.POStatusClosed {
		return APInvoice{}, errors.New("PO must be approved before invoicing")
	}
	if po.SupplierID == 0 {
		return APInvoice{}, errors.New("PO supplier must be set before invoicing")
	}

	currency := po.Currency
	if currency == "" {
		currency = "IDR"
	}

	invInput := CreateAPInvoiceInput{
		CompanyID:  input.CompanyID,
		SupplierID: po.SupplierID,
		Currency:   currency,
		DueDate:    input.DueDate,
		CreatedBy:  input.CreatedBy,
		Number:     input.Number,
		POID:       &input.POID,
	}

	return s.createInvoice(ctx, invInput, func(ctx context.Context, tx TxRepository) ([]CreateAPInvoiceLineInput, error) {
		facts, err := tx.FactsOfOrder(ctx, input.POID)
		if err != nil {
			return nil, fmt.Errorf("failed to load what the order has seen: %w", err)
		}
		left := leftToBill(lines, facts)
		if len(left) == 0 {
			return nil, ErrNothingToInvoice
		}
		return left, nil
	})
}

// PostAPInvoice posts a draft invoice.
func (s *Service) PostAPInvoice(ctx context.Context, input PostAPInvoiceInput) error {
	ctx = shared.WithAuditCompany(ctx, input.CompanyID) // it may be posted by a job
	inv, err := s.repo.GetAPInvoice(ctx, input.CompanyID, input.InvoiceID)
	if err != nil {
		return err
	}
	if inv.Status == APStatusPosted && s.tax != nil {
		taxLater(ctx, "invoice", input.InvoiceID, s.tax.RecordAPInvoice(ctx, input.CompanyID, input.InvoiceID, input.PostedBy))
		return nil
	}
	if inv.Status != APStatusDraft {
		return ErrInvalidStatus
	}

	if inv.Total <= 0 {
		return ErrWorthless
	}
	if err := s.refreshMatching(ctx, input); err != nil {
		return err
	}

	valuation, err := s.resolveInvoiceValuation(ctx, inv)
	if err != nil {
		return err
	}
	if err := s.repo.WithTx(ctx, func(txctx context.Context, tx TxRepository) error {
		// Everything above was read without a lock.
		status, standing, err := tx.HoldForPosting(txctx, input.CompanyID, inv.ID)
		if err != nil {
			return err
		}
		if status != APStatusDraft {
			return ErrInvalidStatus
		}
		if err := standing.allows(input.Automatic); err != nil {
			return err
		}
		if standing.Total.Float64() != inv.Total || standing.Tax.Float64() != inv.TaxAmount {
			return ErrMatchingOutdated
		}
		if poster, ok := tx.(TxValuatedAPInvoicePoster); ok {
			if err := poster.PostAPInvoiceWithValuation(txctx, input, *valuation); err != nil {
				return err
			}
		} else if err := tx.PostAPInvoice(txctx, input); err != nil {
			return err
		}
		// Before the journal, which locks the ledger: a payment takes its locks in this order, too.
		if s.planned != nil {
			if err := s.planned.Hold(txctx, tx.PGXTx(), input.CompanyID, inv.ID); err != nil {
				return err
			}
		}
		withheld, err := s.deductWithInvoice(txctx, tx, inv.ID)
		if err != nil {
			return err
		}
		if s.integration != nil {
			evt := procurement.APInvoicePostedEvent{ID: inv.ID, Number: inv.Number, SupplierID: inv.SupplierID, Total: inv.Total, BaseAmount: moneyFloat(valuation.BaseAmount), PostedAt: time.Now(), PostedBy: input.PostedBy}
			if evt.BaseTax, err = baseShare(inv.TaxAmount, inv.Total, evt.BaseAmount); err != nil {
				return err
			}
			if inv.GRNID != nil {
				evt.GRNID = *inv.GRNID
			}
			if inv.POID != nil {
				evt.POID = *inv.POID
			}
			if err := s.integration.HandleAPInvoicePosted(txctx, tx.PGXTx(), evt); err != nil {
				return err
			}
		}
		if err := s.withholdWithInvoice(txctx, tx, input.CompanyID, inv.ID, withheld, input.PostedBy); err != nil {
			return err
		}
		if s.planned != nil {
			if err := s.planned.Use(txctx, tx.PGXTx(), input.CompanyID, inv.ID, input.PostedBy); err != nil {
				return err
			}
		}
		return s.auditTx(txctx, tx, shared.AuditLog{ActorID: input.PostedBy, Action: "post", Entity: "ap_invoice", EntityID: strconv.FormatInt(inv.ID, 10), Meta: map[string]any{"fx_rate": valuation.Rate.String()}})
	}); err != nil {
		return err
	}
	if s.tax != nil {
		taxLater(ctx, "invoice", input.InvoiceID, s.tax.RecordAPInvoice(ctx, input.CompanyID, input.InvoiceID, input.PostedBy))
	}
	return nil
}

// auditTx records the change on its transaction when the audit log can.
func (s *Service) auditTx(ctx context.Context, tx TxRepository, entry shared.AuditLog) error {
	if audit, ok := s.audit.(TransactionalAuditPort); ok {
		return audit.RecordTx(ctx, tx.PGXTx(), entry)
	}
	return nil
}

// baseShare is the value in the base currency of a part of an invoice whose total is worth
// base.
func baseShare(part, total, base float64) (float64, error) {
	values := make([]fx.Decimal, 3)
	for i, v := range []float64{part, total, base} {
		var err error
		if values[i], err = fx.FromLegacyFloat(v, 2); err != nil {
			return 0, err
		}
	}
	return fx.Share(values[0], values[1], values[2]).Float64(), nil
}

func moneyFloat(amount accountingmoney.Money) float64 {
	value, _ := strconv.ParseFloat(amount.String(), 64)
	return value
}

func (s *Service) resolveInvoiceValuation(ctx context.Context, inv APInvoice) (*APInvoiceValuation, error) {
	base := inv.BaseCurrency
	if base == "" {
		base = "IDR"
	}
	if inv.Currency == "" || inv.Currency == base {
		original := accountingmoney.Must(strconv.FormatFloat(inv.Total, 'f', 2, 64), 2)
		now := time.Now()
		return &APInvoiceValuation{OriginalAmount: original, BaseCurrency: base, BaseAmount: original, Rate: fx.MustDecimal("1"), RateDate: now, Source: "INTERNAL", LockedAt: now}, nil
	}
	if s.fxResolver == nil {
		return nil, fmt.Errorf("ap: FX resolver is required for %s invoice", inv.Currency)
	}
	date := time.Now()
	quote, err := s.fxResolver.Resolve(ctx, base, inv.Currency, date)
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
	return &APInvoiceValuation{OriginalAmount: accountingmoney.Must(original.String(), 2), BaseCurrency: base, BaseAmount: baseAmount, Rate: quote.Rate, RateDate: quote.RateDate, Source: quote.Source, LockedAt: time.Now()}, nil
}

func (s *Service) resolvePaymentRate(ctx context.Context, base, currency string, date time.Time) (fx.FXQuote, error) {
	if currency == "" || currency == base {
		return fx.FXQuote{BaseCurrency: base, QuoteCurrency: currency, Rate: fx.MustDecimal("1"), RateDate: date, Source: "INTERNAL"}, nil
	}
	if s.fxResolver == nil {
		return fx.FXQuote{}, errors.New("ap: FX resolver is required for foreign-currency payment")
	}
	return s.fxResolver.Resolve(ctx, base, currency, date)
}

// VoidAPInvoice voids an invoice that nothing has been paid or credited on. The
// journal of a posted one is taken back in the same transaction.
func (s *Service) VoidAPInvoice(ctx context.Context, input VoidAPInvoiceInput) error {
	inv, err := s.repo.GetAPInvoice(ctx, input.CompanyID, input.InvoiceID)
	if err != nil {
		return err
	}
	if inv.OpeningID != 0 {
		return ErrOfOpening
	}
	return s.repo.WithTx(ctx, func(ctx context.Context, tx TxRepository) error {
		locked, err := tx.LockInvoices(ctx, []int64{inv.ID})
		if err != nil {
			return err
		}
		current, ok := locked[inv.ID]
		if !ok {
			return ErrInvoiceNotFound
		}
		if s.planned != nil && !current.InBatch && current.Balance.Cmp(current.Total) != 0 {
			if err := s.planned.GiveBack(ctx, tx.PGXTx(), input.CompanyID, inv.ID, input.VoidedBy, input.VoidReason); err != nil {
				return err
			}
			if locked, err = tx.LockInvoices(ctx, []int64{inv.ID}); err != nil {
				return err
			}
			current = locked[inv.ID]
		}
		posted := current.Status == APStatusPosted
		if posted && !current.InBatch && current.Balance.Cmp(current.Total) != 0 {
			// What was withheld with it goes first.
			if err := s.untax(ctx, tx.PGXTx(), inv.ID, nil, input.VoidedBy); err != nil {
				return err
			}
			if locked, err = tx.LockInvoices(ctx, []int64{inv.ID}); err != nil {
				return err
			}
			current = locked[inv.ID]
		}
		if current.Balance.Cmp(current.Total) != 0 {
			return ErrInvoicePartlySettled
		}
		if current.Status != APStatusDraft && !posted {
			return ErrInvalidStatus
		}
		if current.InBatch {
			return ErrInPaymentBatch
		}
		if err := tx.VoidAPInvoice(ctx, input); err != nil {
			return err
		}
		if posted && s.integration != nil {
			if err := s.integration.HandleAPInvoiceVoided(ctx, tx.PGXTx(), procurement.APInvoiceVoidedEvent{ID: inv.ID, Number: inv.Number, VoidedBy: input.VoidedBy}); err != nil {
				return err
			}
		}
		if posted && s.tax != nil {
			if err := s.tax.CancelAPInvoice(ctx, tx.PGXTx(), inv.ID, input.VoidedBy, input.VoidReason); err != nil {
				return err
			}
		}
		return s.auditTx(ctx, tx, shared.AuditLog{ActorID: input.VoidedBy, Action: "void", Entity: "ap_invoice", EntityID: strconv.FormatInt(inv.ID, 10), Meta: map[string]any{"reason": input.VoidReason}})
	})
}

// taxLater notes that a posted document has no tax record yet. That is no
// reason to call the posting a failure: the document is saved, the database has
// queued the record, and the worker repeats it. The tax page lists what is open.
func taxLater(ctx context.Context, kind string, id int64, err error) {
	if err != nil {
		slog.WarnContext(ctx, "tax record of a posted document is outstanding", slog.String("document", "ap "+kind), slog.Int64("id", id), slog.Any("error", err))
	}
}

// cents rounds an amount to what is stored and booked, so that an invoice is not
// left open by a fraction nobody can pay.
// with adds what was withheld to what an allocation settles.
func (v APAllocationValuation) with(d tax.Deduction) (APAllocationValuation, error) {
	original, err := fx.ParseDecimal(v.OriginalAmount.String())
	if err != nil {
		return v, err
	}
	base, err := fx.ParseDecimal(v.BaseAmount.String())
	if err != nil {
		return v, err
	}
	if v.OriginalAmount, err = accountingmoney.Parse(original.Add(d.Amount).Round(2).String(), 2); err != nil {
		return v, err
	}
	v.BaseAmount, err = accountingmoney.Parse(base.Add(d.Rupiah).Round(2).String(), 2)
	return v, err
}

func cents(amount float64) float64 { return fx.RoundFloat(amount, 2) }

// perInvoice adds up what one payment allocates to the same invoice: it is
// valued, and its exchange difference booked, once for each invoice.
func perInvoice(allocations []PaymentAllocationInput) []PaymentAllocationInput {
	merged := make([]PaymentAllocationInput, 0, len(allocations))
	for _, allocation := range allocations {
		allocation.Amount = cents(allocation.Amount)
		same := func(m PaymentAllocationInput) bool { return m.APInvoiceID == allocation.APInvoiceID }
		if i := slices.IndexFunc(merged, same); i >= 0 && allocation.Amount > 0 {
			merged[i].Amount = cents(merged[i].Amount + allocation.Amount)
			continue
		}
		merged = append(merged, allocation)
	}
	return merged
}

// RegisterAPPayment records a payment.
func (s *Service) RegisterAPPayment(ctx context.Context, input CreateAPPaymentInput) (APPayment, error) {
	amount, err := fx.FromLegacyFloat(input.Amount, 2)
	if err != nil || amount.Cmp(fx.MustDecimal("0")) <= 0 {
		return APPayment{}, errors.New("amount must be positive")
	}
	if len(input.Allocations) == 0 {
		return APPayment{}, errors.New("at least one allocation required")
	}
	input.Amount = cents(input.Amount)
	input.Allocations = perInvoice(input.Allocations)

	totalAllocated := fx.MustDecimal("0")
	invoiceTotals := make(map[int64]fx.Decimal)
	invoices := make(map[int64]APInvoice)
	for _, alloc := range input.Allocations {
		allocated, err := fx.FromLegacyFloat(alloc.Amount, 2)
		if err != nil || allocated.Cmp(fx.MustDecimal("0")) <= 0 {
			return APPayment{}, errors.New("allocation amount must be positive")
		}
		totalAllocated = totalAllocated.Add(allocated)
		invoiceTotals[alloc.APInvoiceID] = invoiceTotals[alloc.APInvoiceID].Add(allocated)
	}
	var supplierID int64
	for invoiceID, allocTotal := range invoiceTotals {
		inv, err := s.repo.GetAPInvoice(ctx, input.CompanyID, invoiceID)
		if err != nil {
			return APPayment{}, err
		}
		invoices[invoiceID] = inv
		if input.Currency == "" {
			input.Currency = inv.Currency
		}
		if input.Currency != inv.Currency {
			return APPayment{}, errors.New("payment allocations must use one currency")
		}
		if supplierID == 0 {
			supplierID = inv.SupplierID
		} else if inv.SupplierID != supplierID {
			return APPayment{}, errors.New("allocations must reference invoices from the same supplier")
		}
		if input.SupplierID != 0 && inv.SupplierID != input.SupplierID {
			return APPayment{}, errors.New("payment supplier does not match invoice supplier")
		}
		if inv.Status != APStatusPosted {
			return APPayment{}, fmt.Errorf("invoice %s must be posted before payment allocation", inv.Number)
		}
		if inv.POID != nil {
			po, _, err := s.procurementService.GetPOWithLines(ctx, input.CompanyID, *inv.POID)
			if err != nil {
				return APPayment{}, fmt.Errorf("failed to load PO for invoice %s: %w", inv.Number, err)
			}
			if po.SupplierID != inv.SupplierID {
				return APPayment{}, fmt.Errorf("invoice %s supplier does not match PO supplier", inv.Number)
			}
		}

		detail, err := s.repo.GetAPInvoiceWithDetails(ctx, input.CompanyID, invoiceID)
		if err != nil {
			return APPayment{}, err
		}
		balance, err := fx.FromLegacyFloat(detail.Balance, 2)
		if err != nil || allocTotal.Cmp(balance) > 0 {
			return APPayment{}, fmt.Errorf("%w: %s", ErrAllocationExceedsBalance, inv.Number)
		}
	}
	if input.SupplierID == 0 && supplierID != 0 {
		input.SupplierID = supplierID
	}
	if totalAllocated.Cmp(amount) > 0 {
		return APPayment{}, ErrAllocationExceedsPayment
	}
	if input.Currency == "" {
		input.Currency = "IDR"
	}
	baseCurrency := "IDR"
	for _, invoice := range invoices {
		if invoice.BaseCurrency != "" {
			baseCurrency = invoice.BaseCurrency
			break
		}
	}
	rate, err := s.resolvePaymentRate(ctx, baseCurrency, input.Currency, input.PaidAt)
	if err != nil {
		return APPayment{}, err
	}
	paymentRate := rate.Rate
	paymentBase, err := fx.CalculateBaseAmount(amount, paymentRate)
	if err != nil {
		return APPayment{}, err
	}
	paymentVal := APPaymentValuation{Currency: input.Currency, BaseCurrency: baseCurrency, OriginalAmount: accountingmoney.Must(amount.String(), 2), BaseAmount: accountingmoney.Must(paymentBase.String(), 2), Rate: paymentRate, RateDate: rate.RateDate, Source: rate.Source, LockedAt: time.Now()}
	allocVals := make([]APAllocationValuation, 0, len(input.Allocations))
	rest := amount // each part is worth what the rest is worth less after it, so that rounding leaves nothing over
	for _, alloc := range input.Allocations {
		allocated, err := fx.FromLegacyFloat(alloc.Amount, 2)
		if err != nil {
			return APPayment{}, err
		}
		settled := rest.Mul(paymentRate).Round(2).Sub(rest.Sub(allocated).Mul(paymentRate).Round(2))
		rest = rest.Sub(allocated)
		allocVals = append(allocVals, APAllocationValuation{InvoiceID: alloc.APInvoiceID, Currency: input.Currency, BaseCurrency: baseCurrency, OriginalAmount: accountingmoney.Must(allocated.String(), 2), BaseAmount: accountingmoney.Must(settled.Round(2).String(), 2), Rate: paymentRate, RateDate: rate.RateDate, Source: rate.Source, LockedAt: time.Now()})
	}

	var paymentID int64
	var allocationInvoiceID int64
	paymentValuation := paymentVal
	err = s.repo.WithTx(ctx, func(ctx context.Context, tx TxRepository) error {
		if err := shared.FirstTime(ctx, tx.PGXTx()); err != nil {
			return err
		}
		if input.BatchID != 0 {
			// Nobody cancels the batch while its payments are booked.
			var exported bool
			if err := tx.PGXTx().QueryRow(ctx, `SELECT status='EXPORTED' FROM treasury_payment_batches WHERE id=$1 AND company_id=$2 FOR SHARE`, input.BatchID, input.CompanyID).Scan(&exported); err != nil {
				return err
			}
			if !exported {
				return ErrInvalidStatus
			}
		}
		// The checks above were made without a lock. Another payment, a debit
		// note or a void may have come in between.
		locked, err := tx.LockInvoices(ctx, slices.Collect(maps.Keys(invoiceTotals)))
		if err != nil {
			return err
		}
		for invoiceID := range invoiceTotals {
			current, ok := locked[invoiceID]
			if !ok {
				return ErrInvoiceNotFound
			}
			if current.Status != APStatusPosted {
				return ErrInvalidStatus
			}
			if current.InBatch && input.BatchID == 0 {
				return ErrInPaymentBatch
			}
		}
		// What is withheld for tax settles the invoice together with the money.
		allocations, settled := slices.Clone(input.Allocations), maps.Clone(invoiceTotals)
		deductions, withheld := make([]tax.Deduction, len(allocations)), []procurement.AccountAmount{}
		if s.tax != nil {
			for i, alloc := range allocations {
				d, err := s.tax.Deduct(ctx, tx.PGXTx(), tax.SupplierPayment{InvoiceID: alloc.APInvoiceID, PaidAt: input.PaidAt, Cash: invoiceTotals[alloc.APInvoiceID], Rate: paymentRate, Left: input.BatchID != 0})
				if err != nil {
					return err
				}
				if d.IsZero() {
					continue
				}
				deductions[i], allocations[i].withheld = d, d.Amount.Float64()
				settled[alloc.APInvoiceID] = settled[alloc.APInvoiceID].Add(d.Amount)
				withheld = append(withheld, procurement.AccountAmount{AccountID: d.AccountID, Amount: d.Rupiah.Float64()})
				if allocVals[i], err = allocVals[i].with(d); err != nil {
					return err
				}
			}
		}
		for invoiceID, amount := range settled {
			if amount.Cmp(locked[invoiceID].Balance) > 0 {
				return ErrAllocationExceedsBalance
			}
		}
		if input.Number == "" {
			num, err := tx.GenerateAPPaymentNumber(ctx, input.CompanyID)
			if err != nil {
				return err
			}
			input.Number = num
		}

		if len(input.Allocations) == 1 {
			allocationInvoiceID = input.Allocations[0].APInvoiceID
		}

		id, err := tx.CreateAPPayment(ctx, input)
		if err != nil {
			return err
		}
		paymentID = id
		if writer, ok := tx.(TxAPPaymentValuationWriter); ok {
			if err := writer.UpdateAPPaymentValuation(ctx, paymentID, paymentValuation); err != nil {
				return err
			}
		}

		if s.integration != nil {
			if err := periods.HoldLater(ctx, tx.PGXTx(), input.CompanyID, input.PaidAt, invoiceDays(invoices)...); err != nil {
				return err
			}
		}
		for i, alloc := range allocations {
			if err := tx.CreatePaymentAllocation(ctx, alloc, id); err != nil {
				return err
			}
			if !deductions[i].IsZero() {
				if _, err := s.tax.RecordDeduction(ctx, tx.PGXTx(), deductions[i], id, input.CreatedBy, input.PaidAt); err != nil {
					return err
				}
			}
			if writer, ok := tx.(TxAPPaymentValuationWriter); ok {
				if err := writer.UpdateAPAllocationValuation(ctx, id, alloc.APInvoiceID, allocVals[i]); err != nil {
					return err
				}
			}
			if journal, ok := s.integration.(TransactionalAPPaymentFXJournalPort); ok {
				p := &APPayment{ID: id, Number: input.Number, Amount: input.Amount, Currency: input.Currency, OriginalAmount: paymentVal.OriginalAmount, BaseCurrency: paymentVal.BaseCurrency, BaseAmount: paymentVal.BaseAmount, FXRate: paymentVal.Rate, FXRateDate: paymentVal.RateDate, FXRateSource: paymentVal.Source, FXRateLockedAt: paymentVal.LockedAt, PaidAt: input.PaidAt, CreatedBy: input.CreatedBy}
				invoice := invoices[alloc.APInvoiceID]
				if err := journal.CreateAPRealizedFXJournalTx(ctx, tx.PGXTx(), p, &invoice, allocVals[i]); err != nil {
					return err
				}
			}
			if err := s.auditTx(ctx, tx, shared.AuditLog{ActorID: input.CreatedBy, Action: "record", Entity: "ap_payment", EntityID: strconv.FormatInt(paymentID, 10), Meta: map[string]any{"fx_rate": paymentVal.Rate.String(), "allocation_id": alloc.APInvoiceID}}); err != nil {
				return err
			}
		}
		for invoiceID, amount := range settled {
			if amount.Cmp(locked[invoiceID].Balance) == 0 {
				if err := tx.UpdateAPStatus(ctx, input.CompanyID, invoiceID, APStatusPaid); err != nil {
					return err
				}
			}
		}
		if s.integration == nil {
			return nil
		}
		return s.integration.HandleAPPaymentPosted(ctx, tx.PGXTx(), procurement.APPaymentPostedEvent{
			ID: paymentID, Number: input.Number, APInvoiceID: allocationInvoiceID, BaseAmount: moneyFloat(paymentVal.BaseAmount), Withheld: withheld, PaidAt: input.PaidAt, PostedBy: input.CreatedBy,
		})
	})
	if err != nil {
		return APPayment{}, err
	}

	var apInvoiceIDPtr *int64
	if allocationInvoiceID != 0 {
		apInvoiceIDPtr = &allocationInvoiceID
	}
	payment := APPayment{
		ID: paymentID, Number: input.Number, APInvoiceID: apInvoiceIDPtr, SupplierID: input.SupplierID,
		Amount: input.Amount, Currency: paymentVal.Currency, OriginalAmount: paymentVal.OriginalAmount,
		BaseCurrency: paymentVal.BaseCurrency, BaseAmount: paymentVal.BaseAmount, FXRate: paymentVal.Rate,
		FXRateDate: paymentVal.RateDate, FXRateSource: paymentVal.Source, FXRateLockedAt: paymentVal.LockedAt,
		PaidAt: input.PaidAt, Method: input.Method, Note: input.Note,
	}

	// Return the payment (simple struct, no query for ID yet in repo, assumes success)
	return payment, nil
}

// Aging is what a company owes its suppliers at the end of a day, by how long it is overdue.
func (s *Service) Aging(ctx context.Context, companyID int64, day time.Time) (aging.Buckets, error) {
	return s.repo.Aging(ctx, companyID, day)
}

func (s *Service) ListAPInvoices(ctx context.Context, req ListAPInvoicesRequest) ([]APInvoice, error) {
	return s.repo.ListAPInvoices(ctx, req)
}

func (s *Service) GetAPInvoice(ctx context.Context, companyID, id int64) (APInvoice, error) {
	return s.repo.GetAPInvoice(ctx, companyID, id)
}

func (s *Service) GetAPInvoiceWithDetails(ctx context.Context, companyID, id int64) (APInvoiceWithDetails, error) {
	return s.repo.GetAPInvoiceWithDetails(ctx, companyID, id)
}

func (s *Service) ListAPPayments(ctx context.Context, companyID int64) ([]APPayment, error) {
	return s.repo.ListAPPayments(ctx, companyID)
}

func (s *Service) GetAPPaymentWithDetails(ctx context.Context, companyID, id int64) (APPaymentWithDetails, error) {
	return s.repo.GetAPPaymentWithDetails(ctx, companyID, id)
}

// invoiceDays are the days on which invoices were posted.
func invoiceDays(invoices map[int64]APInvoice) (days []*time.Time) {
	for _, invoice := range invoices {
		days = append(days, invoice.PostedAt)
	}
	return days
}
