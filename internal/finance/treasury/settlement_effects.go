package treasury

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/payments"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/tax"
)

const settlementFXMaxAge = 48 * time.Hour

// settlementSourceBankAccountSQL keeps the source-bank GL lookup inside the
// settlement transaction. A bank account is company-owned, but its linked GL
// account is a separate row and must be active and either owned by the same
// company or explicitly global before a settlement can post to it.
const settlementSourceBankAccountSQL = `
	SELECT ba.gl_account_id, ba.currency
	FROM bank_accounts ba
	JOIN accounts a ON a.id = ba.gl_account_id
	WHERE ba.id = $1 AND ba.company_id = $2 AND ba.is_active
	  AND a.is_active
	  AND (a.company_id = $2 OR a.company_id IS NULL)`

// settlementBeneficiarySQL revalidates the beneficiary while the settlement
// transaction is open. Approval-time checks are not sufficient: verification,
// payment holds, effective dates, or ownership may change before a provider
// result is imported. FOR UPDATE makes the check observe the post-update row
// under PostgreSQL's READ COMMITTED semantics and serializes a concurrent
// verification change with the accounting effect.
const settlementBeneficiarySQL = `
	SELECT id
	FROM treasury_supplier_bank_accounts
	WHERE id = $1
	  AND company_id = $2
	  AND supplier_id = $3
	  AND UPPER(TRIM(currency)) = $4
	  AND verification_status = 'VERIFIED'
	  AND hold_payments = FALSE
	  AND effective_from <= $5
	  AND (effective_to IS NULL OR effective_to >= $5)
	FOR UPDATE`

var (
	// A settlement must stop before creating any financial row when its base
	// currency valuation cannot be proven from a recent daily rate.
	ErrSettlementFXRateRequired = errors.New("treasury: settlement-date FX rate is required")
	ErrSettlementFXRateStale    = errors.New("treasury: settlement-date FX rate is stale")
	// ErrSettlementBeneficiaryNotPayable indicates that the beneficiary linked
	// to a settled item is no longer valid for this company at effect time.
	ErrSettlementBeneficiaryNotPayable = errors.New("treasury: settlement beneficiary is not payable")
	// A concrete accounting effect must retain an authenticated actor so the
	// AP payment and asynchronous tax-capture outbox can be processed. The
	// provider-neutral port keeps ActorID optional for compatibility, but this
	// adapter cannot safely continue without it.
	ErrSettlementActorRequired = errors.New("treasury: settlement accounting actor is required")
)

// SettlementFXResolver is an optional transaction-aware valuation port. The
// default adapter resolves from fx_daily_rates directly, while deployments
// can inject the same resolver used by AP/AR without changing the transaction
// boundary.
type SettlementFXResolver interface {
	ResolveTx(context.Context, pgx.Tx, string, string, time.Time) (fx.FXQuote, error)
}

// SettlementFXResolverFunc adapts a function to SettlementFXResolver.
type SettlementFXResolverFunc func(context.Context, pgx.Tx, string, string, time.Time) (fx.FXQuote, error)

func (f SettlementFXResolverFunc) ResolveTx(ctx context.Context, tx pgx.Tx, base, quote string, date time.Time) (fx.FXQuote, error) {
	if f == nil {
		return fx.FXQuote{}, ErrSettlementFXRateRequired
	}
	return f(ctx, tx, base, quote, date)
}

// TreasurySettlementEffects applies a confirmed Iris result to the bounded
// treasury accounting boundary. AP payment/allocation rows, the source-bank
// transaction, and the durable settlement-effect claim are committed by the
// same PostgreSQL transaction. The AP liability, provider-fee expense, and
// source-bank journal are posted in that transaction when mappings and an
// open accounting period are available.
type TreasurySettlementEffects struct {
	fxResolver SettlementFXResolver
	now        func() time.Time
}

var _ payments.SettlementEffectsApplier = TreasurySettlementEffects{}

func NewTreasurySettlementEffects() TreasurySettlementEffects {
	return TreasurySettlementEffects{now: time.Now}
}

// NewTreasurySettlementEffectsWithFXResolver keeps FX resolution under the
// same transaction as AP/GL/bank effects while preserving the no-argument
// constructor used by existing app wiring.
func NewTreasurySettlementEffectsWithFXResolver(resolver SettlementFXResolver) TreasurySettlementEffects {
	return TreasurySettlementEffects{fxResolver: resolver, now: time.Now}
}

func (effects TreasurySettlementEffects) ApplySettlementEffectsTx(ctx context.Context, tx pgx.Tx, request payments.SettlementEffectRequest) ([]payments.SettlementEffectLink, error) {
	if tx == nil {
		return nil, fmt.Errorf("treasury: settlement effects transaction is required")
	}
	if err := request.Validate(); err != nil {
		return nil, err
	}
	result := request.Result
	expectedBatchID, itemID, err := treasuryBatchItemIDs(result.InstructionReference.ObjectID)
	if err != nil {
		return nil, err
	}
	if !result.SettledAmount.IsPositive() {
		return nil, fmt.Errorf("treasury: confirmed settlement amount must be positive")
	}
	if result.SettledAmount.Amount.Scale > 2 {
		return nil, fmt.Errorf("treasury: settlement amount scale %d exceeds AP/bank precision", result.SettledAmount.Amount.Scale)
	}
	if result.ProviderFee.IsPositive() && result.ProviderFee.Amount.Scale > 2 {
		return nil, fmt.Errorf("treasury: provider fee scale %d exceeds AP/bank precision", result.ProviderFee.Amount.Scale)
	}
	settledCurrency, err := fx.Currency(result.SettledAmount.Currency)
	if err != nil {
		return nil, fmt.Errorf("treasury: settlement currency: %w", err)
	}
	now := effects.now
	if now == nil {
		now = time.Now
	}
	// Effective-date validation is evaluated at effect time, while accounting
	// entries retain the provider's settled timestamp as their posting date.
	validationAt := now()
	paidAt := result.SettledAt.In(time.Local) // on the day that it is here
	if result.SettledAt.IsZero() {
		paidAt = validationAt
	}

	var (
		companyID     int64
		batchID       int64
		supplierID    int64
		beneficiaryID int64
		sourceBankID  int64
		itemAmount    string
		batchCurrency string
		baseCurrency  string
		invoiceID     pgtype.Int8
	)
	err = tx.QueryRow(ctx, `
		SELECT b.company_id, b.id, i.supplier_id, i.bank_account_id,
		       b.source_bank_account_id, i.amount::text, b.currency, i.ap_invoice_id,
		       c.base_currency
		FROM treasury_payment_batch_items i
		JOIN treasury_payment_batches b ON b.id = i.batch_id
		JOIN companies c ON c.id = b.company_id
		WHERE i.id = $1 AND i.status = 'ACTIVE' AND b.company_id = $2
		FOR UPDATE OF i, b`, itemID, result.CompanyID).
		Scan(&companyID, &batchID, &supplierID, &beneficiaryID, &sourceBankID, &itemAmount, &batchCurrency, &invoiceID, &baseCurrency)
	if err != nil {
		return nil, fmt.Errorf("treasury: load settlement item %d: %w", itemID, err)
	}
	if batchID != expectedBatchID {
		return nil, fmt.Errorf("%w: settlement instruction batch %d does not match item %d batch %d", payments.ErrSettlementResultReferenceMismatch, expectedBatchID, itemID, batchID)
	}
	if companyID != result.CompanyID || sourceBankID <= 0 || beneficiaryID <= 0 {
		return nil, fmt.Errorf("treasury: settlement item is outside company scope")
	}
	if !invoiceID.Valid || invoiceID.Int64 <= 0 {
		return nil, fmt.Errorf("treasury: settlement item %d has no AP invoice", itemID)
	}
	batchCurrency, err = fx.Currency(batchCurrency)
	if err != nil {
		return nil, fmt.Errorf("treasury: batch currency: %w", err)
	}
	baseCurrency, err = fx.Currency(baseCurrency)
	if err != nil {
		return nil, fmt.Errorf("treasury: company base currency: %w", err)
	}
	if batchCurrency != settledCurrency {
		return nil, fmt.Errorf("treasury: settlement currency does not match batch currency")
	}
	itemMoney, err := exactTreasuryMoney(itemAmount)
	if err != nil {
		return nil, err
	}
	if result.SettledAmount.Amount.Cmp(itemMoney) > 0 {
		return nil, fmt.Errorf("treasury: settlement amount exceeds batch item amount")
	}

	var validatedBeneficiaryID int64
	if err := tx.QueryRow(ctx, settlementBeneficiarySQL,
		beneficiaryID, result.CompanyID, supplierID, batchCurrency, validationAt,
	).Scan(&validatedBeneficiaryID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("%w: account %d is outside company scope, unverified, held, or outside its effective window", ErrSettlementBeneficiaryNotPayable, beneficiaryID)
		}
		return nil, fmt.Errorf("treasury: load settlement beneficiary %d: %w", beneficiaryID, err)
	}
	if validatedBeneficiaryID != beneficiaryID {
		return nil, fmt.Errorf("%w: account identity mismatch", ErrSettlementBeneficiaryNotPayable)
	}
	// Keep all current-state scope/payability checks ahead of the actor gate so
	// callers receive the specific reason a settlement cannot be posted. The
	// actor is still required before any accounting row is written below.
	if request.ActorID <= 0 {
		return nil, ErrSettlementActorRequired
	}

	var (
		sourceGLAccountID int64
		sourceCurrency    string
	)
	if err := tx.QueryRow(ctx, settlementSourceBankAccountSQL, sourceBankID, result.CompanyID).Scan(&sourceGLAccountID, &sourceCurrency); err != nil {
		return nil, fmt.Errorf("treasury: source bank account is not company-scoped: %w", err)
	}
	sourceCurrency, err = fx.Currency(sourceCurrency)
	if err != nil {
		return nil, fmt.Errorf("treasury: source bank currency: %w", err)
	}
	if sourceCurrency != settledCurrency {
		return nil, fmt.Errorf("treasury: source bank currency does not match settlement currency")
	}

	quote, err := resolveSettlementFX(ctx, tx, effects.fxResolver, baseCurrency, settledCurrency, paidAt)
	if err != nil {
		return nil, err
	}
	leftAt, note := paidAt, "settlement:"+result.ResultID
	if paidAt, err = bookingDay(ctx, tx, result.CompanyID, invoiceID.Int64, leftAt, validationAt); err != nil {
		return nil, err
	}
	if paidAt != leftAt {
		note += "; dibayar / paid " + leftAt.Format(time.DateOnly)
	}
	settledDecimal, err := fx.ParseDecimal(result.SettledAmount.Amount.String())
	if err != nil {
		return nil, fmt.Errorf("treasury: settlement amount: %w", err)
	}
	settlementBaseAmount, err := fx.CalculateBaseAmount(settledDecimal, quote.Rate)
	if err != nil {
		return nil, fmt.Errorf("treasury: settlement valuation: %w", err)
	}
	providerFeeDecimal := fx.MustDecimal("0")
	providerFeeBaseAmount := fx.MustDecimal("0")
	if result.ProviderFee.IsPositive() {
		providerFeeDecimal, err = fx.ParseDecimal(result.ProviderFee.Amount.String())
		if err != nil {
			return nil, fmt.Errorf("treasury: provider fee: %w", err)
		}
		providerFeeBaseAmount, err = fx.CalculateBaseAmount(providerFeeDecimal, quote.Rate)
		if err != nil {
			return nil, fmt.Errorf("treasury: provider fee valuation: %w", err)
		}
	}

	number := settlementPaymentNumber(result.CompanyID, result.ResultID)
	amount := result.SettledAmount.Amount.String()
	var paymentID int64
	err = tx.QueryRow(ctx, `
		INSERT INTO ap_payments (
			number, ap_invoice_id, supplier_id, amount, currency,
			original_currency_amount, base_currency, base_amount, fx_rate,
			fx_rate_date, fx_rate_source, fx_rate_locked_at,
			paid_at, method, note, created_by, created_at, updated_at
		) VALUES ($1, $2, $3, $4::numeric, $5, $4::numeric, $6, $7::numeric, $8::numeric,
		          $9::date, $10, $11::timestamptz, $12::date, 'MIDTRANS_IRIS', $13, $14, NOW(), NOW())
		RETURNING id`, number, nullableInt8(invoiceID), supplierID, amount, settledCurrency,
		baseCurrency, settlementBaseAmount.String(), quote.Rate.String(), quote.RateDate, quote.Source,
		leftAt, paidAt, note, request.ActorID).Scan(&paymentID)
	if err != nil {
		return nil, fmt.Errorf("treasury: create AP payment: %w", err)
	}

	links := []payments.SettlementEffectLink{{
		LinkType:   "settlement.ap_payment",
		EntityType: "ap_payment",
		EntityID:   strconv.FormatInt(paymentID, 10),
		Amount:     result.SettledAmount,
		Metadata: map[string]any{
			"batch_id":             batchID,
			"item_id":              itemID,
			"provider_result":      result.ResultID,
			"base_currency":        baseCurrency,
			"base_amount":          settlementBaseAmount.String(),
			"settlement_rate":      quote.Rate.String(),
			"settlement_rate_date": quote.RateDate.Format("2006-01-02"),
		},
	}}

	var (
		invoiceCurrency           string
		invoiceRateText           string
		invoiceBaseCurrency       string
		invoiceBaseAmountText     string
		invoiceRate               = fx.MustDecimal("1")
		invoiceCarryingBaseAmount = fx.MustDecimal("0")
		deduction                 tax.Deduction // what was withheld, and settles the invoice as well
		settledBaseAmount         = settlementBaseAmount
	)
	if invoiceID.Valid {
		var invoiceStatus string
		var invoiceBalance string
		var invoiceSupplier, invoiceCompany int64
		// Locked first and read afterwards, or a payment that was waited for
		// would be missing from the balance.
		if _, err = tx.Exec(ctx, `SELECT 1 FROM ap_invoices WHERE id = $1 FOR UPDATE`, invoiceID.Int64); err != nil {
			return nil, fmt.Errorf("treasury: lock AP invoice %d: %w", invoiceID.Int64, err)
		}
		err = tx.QueryRow(ctx, `
			SELECT i.supplier_id, s.company_id, i.currency, i.status,
			       (i.total - COALESCE((SELECT SUM(pa.amount) FROM ap_payment_allocations pa WHERE pa.ap_invoice_id = i.id), 0)
			           - COALESCE((SELECT SUM(da.amount) FROM ap_debit_note_allocations da WHERE da.ap_invoice_id = i.id), 0))::text,
			       COALESCE(i.base_currency,''), COALESCE(i.base_amount::text,''), COALESCE(i.fx_rate::text,'')
			FROM ap_invoices i
			JOIN suppliers s ON s.id = i.supplier_id
			WHERE i.id = $1`, invoiceID.Int64).Scan(&invoiceSupplier, &invoiceCompany, &invoiceCurrency, &invoiceStatus, &invoiceBalance, &invoiceBaseCurrency, &invoiceBaseAmountText, &invoiceRateText)
		if err != nil {
			return nil, fmt.Errorf("treasury: load AP invoice %d: %w", invoiceID.Int64, err)
		}
		invoiceCurrency, err = fx.Currency(invoiceCurrency)
		if err != nil {
			return nil, fmt.Errorf("treasury: AP invoice currency: %w", err)
		}
		if invoiceCompany != result.CompanyID || invoiceSupplier != supplierID || invoiceCurrency != batchCurrency || invoiceStatus != "POSTED" {
			return nil, fmt.Errorf("treasury: AP invoice %d is not payable in this settlement scope", invoiceID.Int64)
		}
		if invoiceCurrency != baseCurrency {
			if invoiceBaseCurrency != baseCurrency || strings.TrimSpace(invoiceRateText) == "" || strings.TrimSpace(invoiceBaseAmountText) == "" {
				return nil, fmt.Errorf("treasury: AP invoice %d has no locked FX valuation", invoiceID.Int64)
			}
			invoiceRate, err = fx.ParseDecimal(invoiceRateText)
			if err != nil || invoiceRate.Cmp(fx.MustDecimal("0")) <= 0 {
				return nil, fmt.Errorf("treasury: AP invoice %d has invalid FX rate", invoiceID.Int64)
			}
			if _, err := fx.ParseDecimal(invoiceBaseAmountText); err != nil {
				return nil, fmt.Errorf("treasury: AP invoice %d has invalid base valuation", invoiceID.Int64)
			}
		}
		balance, balanceErr := exactTreasuryMoney(invoiceBalance)
		if balanceErr != nil {
			return nil, balanceErr
		}
		if result.SettledAmount.Amount.Cmp(balance) > 0 {
			return nil, fmt.Errorf("treasury: settlement exceeds AP invoice %d balance", invoiceID.Int64)
		}
		if deduction, err = tax.Deduct(ctx, tx, tax.SupplierPayment{InvoiceID: invoiceID.Int64, PaidAt: paidAt, Cash: settledDecimal, Rate: quote.Rate, Left: true}); err != nil {
			return nil, fmt.Errorf("treasury: withhold from AP invoice %d: %w", invoiceID.Int64, err)
		}
		allocated := settledDecimal.Add(deduction.Amount)
		settledBaseAmount = settlementBaseAmount.Add(deduction.Rupiah)
		var allocationID int64
		err = tx.QueryRow(ctx, `
			INSERT INTO ap_payment_allocations (
				ap_payment_id, ap_invoice_id, amount, currency,
				original_currency_amount, base_currency, base_amount, fx_rate,
				fx_rate_date, fx_rate_source, fx_rate_locked_at, withheld, created_at
			) VALUES ($1, $2, $3::numeric, $4, $3::numeric, $5, $6::numeric, $7::numeric,
			          $8::date, $9, $10::timestamptz, $11::numeric, NOW())
			RETURNING id`, paymentID, invoiceID.Int64, allocated.Round(2).String(), batchCurrency, baseCurrency,
			settledBaseAmount.String(), quote.Rate.String(), quote.RateDate, quote.Source, paidAt, deduction.Amount.String()).Scan(&allocationID)
		if err != nil {
			return nil, fmt.Errorf("treasury: allocate AP payment: %w", err)
		}
		if _, err = tx.Exec(ctx, `
			UPDATE ap_invoices SET status = 'PAID', updated_at = NOW()
			WHERE id = $1 AND status = 'POSTED' AND total <= COALESCE((SELECT SUM(amount) FROM ap_payment_allocations WHERE ap_invoice_id = $1), 0)
			  + COALESCE((SELECT SUM(amount) FROM ap_debit_note_allocations WHERE ap_invoice_id = $1), 0)`, invoiceID.Int64); err != nil {
			return nil, fmt.Errorf("treasury: update AP invoice status: %w", err)
		}
		withheldID, err := tax.RecordDeduction(ctx, tx, deduction, paymentID, request.ActorID, paidAt)
		if err != nil {
			return nil, fmt.Errorf("treasury: record what was withheld from AP invoice %d: %w", invoiceID.Int64, err)
		}
		if withheldID > 0 {
			links = append(links, payments.SettlementEffectLink{LinkType: "settlement.withholding", EntityType: "tax_withholding_record", EntityID: strconv.FormatInt(withheldID, 10),
				Metadata: map[string]any{"payment_id": paymentID, "amount": deduction.Rupiah.String(), "less_than_due_by": deduction.Short.String(), "provider_result": result.ResultID}})
		}
		invoiceCarryingBaseAmount, err = fx.CalculateBaseAmount(allocated, invoiceRate)
		if err != nil {
			return nil, fmt.Errorf("treasury: AP invoice %d carrying valuation: %w", invoiceID.Int64, err)
		}
		leftover, err := fx.TakeLeftover(ctx, tx, fx.APPayment, paymentID, invoiceID.Int64)
		if err != nil {
			return nil, err
		}
		invoiceCarryingBaseAmount = invoiceCarryingBaseAmount.Add(leftover).Round(2)
		links = append(links, payments.SettlementEffectLink{
			LinkType:   "settlement.ap_allocation",
			EntityType: "ap_payment_allocation",
			EntityID:   strconv.FormatInt(allocationID, 10),
			Amount:     result.SettledAmount,
			Metadata: map[string]any{
				"invoice_id":      invoiceID.Int64,
				"provider_result": result.ResultID,
				"base_currency":   baseCurrency,
				"base_amount":     settledBaseAmount.String(),
				"withheld":        deduction.Amount.String(),
			},
		})
	}

	bankAmount := settledDecimal
	if result.ProviderFee.IsPositive() {
		bankAmount = bankAmount.Add(providerFeeDecimal)
	}
	journalID, err := postSettlementJournal(ctx, tx, result, paidAt, sourceGLAccountID, settledBaseAmount.String(), deduction, providerFeeBaseAmount.String(), settlementBaseAmount.Add(providerFeeBaseAmount).String())
	if err != nil {
		return nil, err
	}
	links = append(links, payments.SettlementEffectLink{
		LinkType:   "settlement.gl_journal",
		EntityType: "journal_entry",
		EntityID:   strconv.FormatInt(journalID, 10),
		Amount:     result.SettledAmount,
		Metadata: map[string]any{
			"source_bank_account_id": sourceBankID,
			"provider_fee":           providerFeeDecimal.String(),
			"settlement_base_amount": settlementBaseAmount.String(),
			"base_currency":          baseCurrency,
			"provider_result":        result.ResultID,
		},
	})
	if invoiceID.Valid {
		fxJournalID, fxErr := postAPRealizedFXJournal(ctx, tx, result.CompanyID, paymentID, invoiceID.Int64, result, paidAt, invoiceRate, quote.Rate, invoiceCarryingBaseAmount, settledBaseAmount)
		if fxErr != nil {
			return nil, fxErr
		}
		if fxJournalID > 0 {
			links = append(links, payments.SettlementEffectLink{
				LinkType:   "settlement.fx_journal",
				EntityType: "journal_entry",
				EntityID:   strconv.FormatInt(fxJournalID, 10),
				Metadata: map[string]any{
					"invoice_id":          invoiceID.Int64,
					"realized_difference": settledBaseAmount.Sub(invoiceCarryingBaseAmount).String(),
					"base_currency":       baseCurrency,
					"provider_result":     result.ResultID,
				},
			})
		}
	}

	bankReference := "settlement:" + result.ResultID
	var bankTransactionID string
	err = tx.QueryRow(ctx, `
		INSERT INTO bank_transactions (
			bank_account_id, date, amount, description, reference, status, gl_journal_id,
			external_reference, fingerprint, created_at, updated_at
		) VALUES ($1, $2::date, -$3::numeric, $4, $5, 'PENDING', $6, $5, $5, NOW(), NOW())
		ON CONFLICT (bank_account_id, external_reference) WHERE external_reference IS NOT NULL
		DO UPDATE SET external_reference = EXCLUDED.external_reference
		RETURNING id::text`, sourceBankID, leftAt, bankAmount.String(), "Midtrans Iris settlement "+result.ResultID, bankReference, journalID).Scan(&bankTransactionID)
	if err != nil {
		return nil, fmt.Errorf("treasury: create source bank transaction: %w", err)
	}
	links = append(links, payments.SettlementEffectLink{
		LinkType:   "settlement.bank_transaction",
		EntityType: "bank_transaction",
		EntityID:   bankTransactionID,
		Metadata: map[string]any{
			"bank_account_id": sourceBankID,
			"amount":          bankAmount.String(),
			"currency":        settledCurrency,
			"status":          "PENDING",
			"provider_fee":    providerFeeDecimal.String(),
			"provider_result": result.ResultID,
		},
	})

	// The item is done, and the rest of its invoice can be paid some other way.
	if result.State == payments.StateSettled {
		if _, err := tx.Exec(ctx, `UPDATE treasury_payment_batch_items SET status='SETTLED' WHERE id=$1`, itemID); err != nil {
			return nil, fmt.Errorf("treasury: finish payment item %d: %w", itemID, err)
		}
		if _, err := tx.Exec(ctx, `UPDATE treasury_payment_batches SET status='SETTLED',settled_at=NOW(),updated_at=NOW() WHERE id=$1 AND status='PROCESSING' AND NOT EXISTS (SELECT 1 FROM treasury_payment_batch_items WHERE batch_id=$1 AND status='ACTIVE')`, batchID); err != nil {
			return nil, fmt.Errorf("treasury: finish payment batch %d: %w", batchID, err)
		}
	}

	meta := map[string]any{
		"company_id":           result.CompanyID,
		"payment_id":           paymentID,
		"journal_id":           journalID,
		"bank_transaction_id":  bankTransactionID,
		"base_currency":        baseCurrency,
		"settlement_rate":      quote.Rate.String(),
		"settlement_rate_date": quote.RateDate.Format("2006-01-02"),
		"provider_result":      result.ResultID,
	}
	metaPayload, err := json.Marshal(meta)
	if err != nil {
		return nil, fmt.Errorf("treasury: encode settlement audit: %w", err)
	}
	var auditID int64
	if err := tx.QueryRow(ctx, `
		INSERT INTO audit_logs (actor_id, action, entity, entity_id, meta, occurred_at, company_id)
		VALUES ($1, 'settlement.apply', 'payment_settlement', $2, $3::jsonb, $4, $5)
		RETURNING id`, request.ActorID, result.ResultID, metaPayload, paidAt, result.CompanyID).Scan(&auditID); err != nil {
		return nil, fmt.Errorf("treasury: record settlement audit: %w", err)
	}
	links = append(links, payments.SettlementEffectLink{
		LinkType:   "settlement.audit",
		EntityType: "audit_log",
		EntityID:   strconv.FormatInt(auditID, 10),
		Metadata:   meta,
	})
	return links, nil
}

func resolveSettlementFX(ctx context.Context, tx pgx.Tx, resolver SettlementFXResolver, base, quote string, date time.Time) (fx.FXQuote, error) {
	base, err := fx.Currency(base)
	if err != nil {
		return fx.FXQuote{}, fmt.Errorf("treasury: base currency: %w", err)
	}
	quote, err = fx.Currency(quote)
	if err != nil {
		return fx.FXQuote{}, fmt.Errorf("treasury: quote currency: %w", err)
	}
	if base == quote {
		return fx.FXQuote{BaseCurrency: base, QuoteCurrency: quote, Rate: fx.MustDecimal("1"), RateDate: date, Source: "INTERNAL"}, nil
	}
	if resolver != nil {
		resolved, err := resolver.ResolveTx(ctx, tx, base, quote, date)
		if err != nil {
			return fx.FXQuote{}, fmt.Errorf("treasury: resolve settlement FX rate: %w", err)
		}
		return validateSettlementQuote(resolved, base, quote, date)
	}

	var (
		raw       string
		rateDate  time.Time
		source    string
		fetchedAt time.Time
		inverse   bool
	)
	err = tx.QueryRow(ctx, `
		WITH candidates AS (
			SELECT rate::text AS rate, rate_date, source, fetched_at, FALSE AS inverse, 0 AS priority
			FROM fx_daily_rates
			WHERE base_currency = $1 AND quote_currency = $2 AND rate_date <= $3::date
			UNION ALL
			SELECT rate::text AS rate, rate_date, source, fetched_at, TRUE AS inverse, 1 AS priority
			FROM fx_daily_rates
			WHERE base_currency = $2 AND quote_currency = $1 AND rate_date <= $3::date
		)
		SELECT rate, rate_date, source, fetched_at, inverse
		FROM candidates
		ORDER BY priority, rate_date DESC, (source = 'MANUAL') DESC, fetched_at DESC
		LIMIT 1`, base, quote, date).Scan(&raw, &rateDate, &source, &fetchedAt, &inverse)
	if errors.Is(err, pgx.ErrNoRows) {
		return fx.FXQuote{}, fmt.Errorf("%w: %s/%s on %s", ErrSettlementFXRateRequired, base, quote, date.Format("2006-01-02"))
	}
	if err != nil {
		return fx.FXQuote{}, fmt.Errorf("treasury: load settlement FX rate: %w", err)
	}
	now := time.Now()
	if fetchedAt.IsZero() || now.Sub(fetchedAt) > settlementFXMaxAge {
		return fx.FXQuote{}, fmt.Errorf("%w: %s/%s", ErrSettlementFXRateStale, base, quote)
	}
	rate, err := fx.ParseDecimal(raw)
	if err != nil || rate.Cmp(fx.MustDecimal("0")) <= 0 {
		return fx.FXQuote{}, fmt.Errorf("%w: invalid %s/%s rate", ErrSettlementFXRateRequired, base, quote)
	}
	if inverse {
		rate = fx.MustDecimal("1").Div(rate).Round(10)
	}
	return validateSettlementQuote(fx.FXQuote{BaseCurrency: base, QuoteCurrency: quote, Rate: rate, RateDate: rateDate, Source: source}, base, quote, date)
}

func validateSettlementQuote(quote fx.FXQuote, base, currency string, settlementDate time.Time) (fx.FXQuote, error) {
	if quote.BaseCurrency != base || quote.QuoteCurrency != currency || quote.Rate.Cmp(fx.MustDecimal("0")) <= 0 || strings.TrimSpace(quote.Source) == "" {
		return fx.FXQuote{}, ErrSettlementFXRateRequired
	}
	if quote.RateDate.IsZero() || quote.RateDate.After(shared.BusinessDate(settlementDate)) {
		return fx.FXQuote{}, fmt.Errorf("%w: rate date is after settlement date", ErrSettlementFXRateRequired)
	}
	return quote, nil
}

// lockOpenPeriod returns the ledger period a settlement posts into and holds
// it until the transaction ends. Closing a period takes the same row, so a
// close either waits for the posting or is seen by it.
// bookingDay is the day on which money that left is booked: the day that it left or, when the
// books or the tax period of that day are closed already, today. News from a provider may be
// late, and cannot be refused.
func bookingDay(ctx context.Context, tx pgx.Tx, companyID, invoiceID int64, leftAt, today time.Time) (time.Time, error) {
	var closed bool
	err := tx.QueryRow(ctx, `SELECT NOT EXISTS (SELECT 1 FROM periods p WHERE p.id = ledger_period_of($1, $3::date) AND ledger_period_status(p.id, ARRAY[$1::bigint]) = 'OPEN')
		OR EXISTS (SELECT 1 FROM tax_periods t JOIN accounting_periods ap ON ap.id = t.accounting_period_id AND $3::date BETWEEN ap.start_date AND ap.end_date
			WHERE t.company_id = $1 AND t.status = 'LOCKED' AND EXISTS (SELECT 1 FROM ap_invoice_withholding w WHERE w.ap_invoice_id = $2 AND w.due > 0))`, companyID, invoiceID, leftAt).Scan(&closed)
	if err != nil {
		return leftAt, fmt.Errorf("treasury: day to book a settlement: %w", err)
	}
	if closed && today.After(leftAt) {
		return today, nil
	}
	return leftAt, nil
}

func lockOpenPeriod(ctx context.Context, tx pgx.Tx, companyID int64, day time.Time) (int64, error) {
	var id int64
	err := tx.QueryRow(ctx, `SELECT id FROM periods WHERE id = ledger_period_of($2, $1::date) FOR UPDATE`, day, companyID).Scan(&id)
	if err != nil {
		return 0, err
	}
	// Asked after the lock was obtained: together with it, the answer would be from before the wait.
	err = tx.QueryRow(ctx, `SELECT id FROM periods WHERE id = $1 AND ledger_period_status(id, ARRAY[$2::bigint]) = 'OPEN'`, id, companyID).Scan(&id)
	return id, err
}

func postSettlementJournal(ctx context.Context, tx pgx.Tx, result payments.SettlementResult, paidAt time.Time, sourceGLAccountID int64, settledBaseAmount string, withheld tax.Deduction, providerFeeBaseAmount, bankBaseAmount string) (int64, error) {
	periodID, err := lockOpenPeriod(ctx, tx, result.CompanyID, paidAt)
	if err != nil {
		return 0, fmt.Errorf("treasury: find open accounting period: %w", err)
	}
	apAccountID, err := settlementMapping(ctx, tx, result.CompanyID, "ap.payment.ap")
	if err != nil {
		return 0, err
	}
	feeAccountID := int64(0)
	if result.ProviderFee.IsPositive() {
		feeAccountID, err = settlementMapping(ctx, tx, result.CompanyID, "ap.payment.fee")
		if err != nil {
			// Existing installations commonly seed the realized-loss mapping
			// before adding a dedicated payout-fee account. It is an expense
			// account and is therefore a safe compatibility fallback.
			feeAccountID, err = settlementMapping(ctx, tx, result.CompanyID, "ap.payment.fx_loss")
			if err != nil {
				return 0, fmt.Errorf("treasury: provider fee account mapping is required: %w", err)
			}
		}
	}
	sourceID := uuid.NewSHA1(uuid.Nil, []byte(fmt.Sprintf("MIDTRANS_IRIS:%d:%s", result.CompanyID, result.ResultID)))
	var journalID int64
	err = tx.QueryRow(ctx, `
		INSERT INTO journal_entries (period_id, date, source_module, source_id, memo, posted_by, status, company_id)
		VALUES ($1, $2::date, 'FINANCE.MIDTRANS_IRIS', $3, $4, NULL, 'POSTED', $5)
		RETURNING id`, periodID, paidAt, sourceID, "Midtrans Iris settlement "+result.ResultID, result.CompanyID).Scan(&journalID)
	if err != nil {
		return 0, fmt.Errorf("treasury: create settlement journal: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO journal_lines (je_id, account_id, debit, credit, dim_company_id)
		VALUES ($1, $2, $3::numeric, 0, $4)`, journalID, apAccountID, settledBaseAmount, result.CompanyID); err != nil {
		return 0, fmt.Errorf("treasury: debit AP settlement journal: %w", err)
	}
	if !withheld.IsZero() {
		if _, err := tx.Exec(ctx, `
			INSERT INTO journal_lines (je_id, account_id, debit, credit, dim_company_id)
			VALUES ($1, $2, 0, $3::numeric, $4)`, journalID, withheld.AccountID, withheld.Rupiah.String(), result.CompanyID); err != nil {
			return 0, fmt.Errorf("treasury: credit withheld tax: %w", err)
		}
	}
	if feeAccountID > 0 {
		if _, err := tx.Exec(ctx, `
			INSERT INTO journal_lines (je_id, account_id, debit, credit, dim_company_id)
			VALUES ($1, $2, $3::numeric, 0, $4)`, journalID, feeAccountID, providerFeeBaseAmount, result.CompanyID); err != nil {
			return 0, fmt.Errorf("treasury: debit provider fee journal: %w", err)
		}
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO journal_lines (je_id, account_id, debit, credit, dim_company_id)
		VALUES ($1, $2, 0, $3::numeric, $4)`, journalID, sourceGLAccountID, bankBaseAmount, result.CompanyID); err != nil {
		return 0, fmt.Errorf("treasury: credit source bank journal: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO source_links (module, ref_id, je_id)
		VALUES ('FINANCE.MIDTRANS_IRIS', $1, $2)
		ON CONFLICT (module, ref_id) DO NOTHING`, sourceID, journalID); err != nil {
		return 0, fmt.Errorf("treasury: link settlement journal: %w", err)
	}
	return journalID, nil
}

func postAPRealizedFXJournal(ctx context.Context, tx pgx.Tx, companyID, paymentID, invoiceID int64, result payments.SettlementResult, paidAt time.Time, invoiceRate, paymentRate, carryingBaseAmount, settlementBaseAmount fx.Decimal) (int64, error) {
	difference := settlementBaseAmount.Sub(carryingBaseAmount).Round(2)
	if difference.IsZero() {
		return 0, nil
	}
	sourceKey := fx.PaymentFXSourceKey("AP", paymentID, invoiceID)
	var existingID int64
	if err := tx.QueryRow(ctx, `SELECT journal_entry_id FROM fx_journal_idempotency WHERE source_key=$1`, sourceKey).Scan(&existingID); err == nil {
		return existingID, nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return 0, fmt.Errorf("treasury: load realized FX journal claim: %w", err)
	}
	periodID, err := lockOpenPeriod(ctx, tx, companyID, paidAt)
	if err != nil {
		return 0, fmt.Errorf("treasury: find realized FX period: %w", err)
	}
	apAccountID, err := settlementMappingForModule(ctx, tx, companyID, "AP", "ap.invoice.ap")
	if err != nil {
		return 0, err
	}
	gainAccountID, err := settlementMappingForModule(ctx, tx, companyID, "FX", "fx.realized.gain")
	if err != nil {
		return 0, err
	}
	lossAccountID, err := settlementMappingForModule(ctx, tx, companyID, "FX", "fx.realized.loss")
	if err != nil {
		return 0, err
	}
	sourceID := uuid.NewSHA1(uuid.Nil, []byte(sourceKey))
	var journalID int64
	if err := tx.QueryRow(ctx, `
		INSERT INTO journal_entries (period_id, date, source_module, source_id, memo, posted_by, status, company_id)
		VALUES ($1, $2::date, 'AP.PAYMENT.FX', $3, $4, NULL, 'POSTED', $5) RETURNING id`, periodID, paidAt, sourceID, "AP realized FX settlement "+result.ResultID, companyID).Scan(&journalID); err != nil {
		return 0, fmt.Errorf("treasury: create realized FX journal: %w", err)
	}
	zero := fx.MustDecimal("0")
	if difference.Cmp(zero) > 0 {
		if _, err := tx.Exec(ctx, `INSERT INTO journal_lines (je_id, account_id, debit, credit, dim_company_id) VALUES ($1,$2,$3::numeric,0,$4),($1,$5,0,$3::numeric,$4)`, journalID, lossAccountID, difference.String(), companyID, apAccountID); err != nil {
			return 0, fmt.Errorf("treasury: post realized FX loss: %w", err)
		}
	} else {
		amount := zero.Sub(difference)
		if _, err := tx.Exec(ctx, `INSERT INTO journal_lines (je_id, account_id, debit, credit, dim_company_id) VALUES ($1,$2,$3::numeric,0,$4),($1,$5,0,$3::numeric,$4)`, journalID, apAccountID, amount.String(), companyID, gainAccountID); err != nil {
			return 0, fmt.Errorf("treasury: post realized FX gain: %w", err)
		}
	}
	if _, err := tx.Exec(ctx, `INSERT INTO source_links (module, ref_id, je_id) VALUES ('AP.PAYMENT.FX',$1,$2) ON CONFLICT (module,ref_id) DO NOTHING`, sourceID, journalID); err != nil {
		return 0, fmt.Errorf("treasury: link realized FX journal: %w", err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO fx_journal_idempotency (source_key,journal_entry_id) VALUES ($1,$2) ON CONFLICT (source_key) DO NOTHING RETURNING journal_entry_id`, sourceKey, journalID).Scan(&existingID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			if lookupErr := tx.QueryRow(ctx, `SELECT journal_entry_id FROM fx_journal_idempotency WHERE source_key=$1`, sourceKey).Scan(&existingID); lookupErr == nil {
				return existingID, nil
			}
		}
		return 0, fmt.Errorf("treasury: claim realized FX journal: %w", err)
	}
	return existingID, nil
}

func settlementMapping(ctx context.Context, tx pgx.Tx, companyID int64, key string) (int64, error) {
	return settlementMappingForModule(ctx, tx, companyID, "AP", key)
}

func settlementMappingForModule(ctx context.Context, tx pgx.Tx, companyID int64, module, key string) (int64, error) {
	var accountID int64
	if err := tx.QueryRow(ctx, `
		SELECT am.account_id
		FROM account_mappings am
		JOIN accounts a ON a.id = am.account_id AND a.is_active
		WHERE am.module = $1 AND am.key = $2
		  AND (am.company_id = $3 OR am.company_id IS NULL)
		  AND (a.company_id = $3 OR a.company_id IS NULL)
		ORDER BY (am.company_id = $3) DESC, (a.company_id = $3) DESC
		LIMIT 1`, module, key, companyID).Scan(&accountID); err != nil {
		return 0, fmt.Errorf("treasury: account mapping %s.%q: %w", module, key, err)
	}
	return accountID, nil
}

// treasuryBatchItemIDs parses the canonical object ID produced for each
// treasury batch item. Both identifiers are part of the settlement binding:
// accepting only the trailing item ID would allow a result for one batch to
// be applied to an item with the same ID in another batch after a malformed or
// tampered reference crossed the provider boundary.
func treasuryBatchItemIDs(objectID string) (int64, int64, error) {
	const prefix = "treasury-batch-"
	if objectID == "" || strings.TrimSpace(objectID) != objectID || !strings.HasPrefix(objectID, prefix) {
		return 0, 0, fmt.Errorf("%w: unsupported settlement instruction %q", payments.ErrSettlementResultReferenceMismatch, objectID)
	}
	parts := strings.Split(strings.TrimPrefix(objectID, prefix), "-item-")
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("%w: unsupported settlement instruction %q", payments.ErrSettlementResultReferenceMismatch, objectID)
	}
	batchID, ok := canonicalPositiveInt(parts[0])
	if !ok {
		return 0, 0, fmt.Errorf("%w: unsupported settlement instruction %q", payments.ErrSettlementResultReferenceMismatch, objectID)
	}
	itemID, ok := canonicalPositiveInt(parts[1])
	if !ok {
		return 0, 0, fmt.Errorf("%w: unsupported settlement instruction %q", payments.ErrSettlementResultReferenceMismatch, objectID)
	}
	return batchID, itemID, nil
}

func canonicalPositiveInt(value string) (int64, bool) {
	if value == "" {
		return 0, false
	}
	id, err := strconv.ParseInt(value, 10, 64)
	if err != nil || id <= 0 || strconv.FormatInt(id, 10) != value {
		return 0, false
	}
	return id, true
}

func nullableInt8(value pgtype.Int8) any {
	if !value.Valid {
		return nil
	}
	return value.Int64
}

func settlementPaymentNumber(companyID int64, resultID string) string {
	digest := sha256.Sum256([]byte(fmt.Sprintf("%d:%s", companyID, resultID)))
	return "PAY-IRIS-" + hex.EncodeToString(digest[:])[:24]
}
