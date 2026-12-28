package integration

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/journals"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/mappings"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/periods"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/ar"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/banking"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/credits"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"github.com/odyssey-erp/odyssey-erp/internal/pos"
	"github.com/odyssey-erp/odyssey-erp/internal/procurement"
)

// Ledger exposes journal posting operations required by integrations.
type Ledger interface {
	PostJournal(ctx context.Context, input journals.PostingInput) (journals.JournalEntry, error)
}

type TransactionalLedger interface {
	PostJournalInTx(ctx context.Context, tx pgx.Tx, input journals.PostingInput) (journals.JournalEntry, error)
	ReverseSourceInTx(ctx context.Context, tx pgx.Tx, in journals.SourceReversal) (journals.JournalEntry, error)
	HasSourceInTx(ctx context.Context, tx pgx.Tx, module string, id uuid.UUID) (bool, error)
}

// PeriodRepository provides period lookups.
type PeriodRepository interface {
	FindOpenPeriodByDate(ctx context.Context, companyID int64, date time.Time) (periods.Period, error)
}

// AccountMappingRepository provides mapping lookups.
type AccountMappingRepository interface {
	Get(ctx context.Context, companyID int64, module, key string) (mappings.AccountMapping, error)
}

// Hooks wires domain events from operational modules into the general ledger.
type Hooks struct {
	ledger      Ledger
	periodRepo  PeriodRepository
	mappingRepo AccountMappingRepository
	owns        func(owner, int64) (int64, error) // replaces the queries of booksOf in tests
	company     int64                             // in whose books this posting goes, see booksOf
}

// ErrLedgerNotConfigured is returned by a posting hook whose ledger, period
// repository or account mapping repository is missing. Such a hook must not
// report success: the document would be posted with no journal.
var ErrLedgerNotConfigured = errors.New("integration: ledger, period repository and account mapping repository are required to post a journal")

// ledgerReady reports whether the hooks can post a journal.
func (h *Hooks) ledgerReady() error {
	if h == nil || h.ledger == nil || h.periodRepo == nil || h.mappingRepo == nil {
		return ErrLedgerNotConfigured
	}
	return nil
}

// NewHooks constructs integration hooks.
func NewHooks(ledger Ledger, periodRepo PeriodRepository, mappingRepo AccountMappingRepository) *Hooks {
	return &Hooks{ledger: ledger, periodRepo: periodRepo, mappingRepo: mappingRepo}
}

// on reads periods and account mappings on the caller's transaction. Taking a
// second connection from the pool while holding one lets simultaneous postings
// wait for each other.
func (h *Hooks) on(tx pgx.Tx) *Hooks {
	if h == nil {
		return nil
	}
	bound := *h
	if tx == nil {
		return &bound
	}
	if repo, ok := h.periodRepo.(interface {
		OnTx(tx pgx.Tx) periods.Repository
	}); ok {
		bound.periodRepo = repo.OnTx(tx)
	}
	if repo, ok := h.mappingRepo.(interface {
		OnTx(tx pgx.Tx) mappings.Repository
	}); ok {
		bound.mappingRepo = repo.OnTx(tx)
	}
	return &bound
}

// resolveAccount returns the account of the company whose books booksOf has found.
func (h *Hooks) resolveAccount(ctx context.Context, module, key string) (int64, error) {
	if h.company <= 0 {
		return 0, fmt.Errorf("integration: account %s.%s: %w", module, key, shared.ErrCompanyRequired)
	}
	mapping, err := h.mappingRepo.Get(ctx, h.company, module, key)
	if err != nil {
		return 0, err
	}
	return mapping.AccountID, nil
}

func (h *Hooks) postTx(ctx context.Context, tx pgx.Tx, input journals.PostingInput) error {
	if input.SourceID == uuid.Nil {
		return errors.New("integration: source id required")
	}
	ledger, ok := h.ledger.(TransactionalLedger)
	if !ok {
		return errors.New("integration: ledger does not support caller transaction")
	}
	_, err := ledger.PostJournalInTx(ctx, tx, input)
	if errors.Is(err, shared.ErrSourceAlreadyLinked) {
		return nil
	}
	return err
}

// document identifies the journal of a document.
type document struct {
	module string // journal source module
	key    string // hashed into the source id
	memo   string
	owner  owner // finds the company of the document id
	id     int64
}

func (d document) sourceID() uuid.UUID { return uuid.NewSHA1(uuid.Nil, []byte(d.key)) }

func arInvoiceDocument(id int64, number string) document {
	return document{"AR.INVOICE", fmt.Sprintf("ARINV:%d", id), "AR Invoice " + number, ownerOfARInvoice, id}
}

func apInvoiceDocument(id int64, number string) document {
	return document{"PROCUREMENT.AP_INVOICE", fmt.Sprintf("APINV:%d", id), "AP Invoice " + number, ownerOfAPInvoice, id}
}

// reverseTx takes back the journal of a voided document, today: the period it
// was posted in may be closed. An invoice posted before its journal was part of
// the posting may have none, then there is nothing to take back.
func (h *Hooks) reverseTx(ctx context.Context, tx pgx.Tx, d document, actorID int64) error {
	h = h.on(tx)
	if err := h.ledgerReady(); err != nil {
		return err
	}
	ledger, ok := h.ledger.(TransactionalLedger)
	if !ok {
		return errors.New("integration: ledger does not support caller transaction")
	}
	now := time.Now()
	whose, err := h.booksOf(ctx, tx, d.owner, d.id)
	if err != nil {
		return err
	}
	period, err := h.periodRepo.FindOpenPeriodByDate(ctx, whose.Company, now)
	if err != nil {
		return err
	}
	_, err = ledger.ReverseSourceInTx(ctx, tx, journals.SourceReversal{CompanyID: whose.Company, SourceModule: d.module, SourceID: d.sourceID(), PeriodID: period.ID, Date: now, Memo: "Void " + d.memo, PostedBy: actorID})
	if errors.Is(err, shared.ErrJournalNotFound) {
		slog.WarnContext(ctx, "voided a document without a journal", slog.String("document", d.memo))
		return nil
	}
	return err
}

// leftoverOf is fx.TakeLeftover for journals that are worked out in float64.
func leftoverOf(ctx context.Context, tx pgx.Tx, by fx.Settler, documentID, invoiceID int64) (float64, error) {
	leftover, err := fx.TakeLeftover(ctx, tx, by, documentID, invoiceID)
	if err != nil {
		return 0, err
	}
	return leftover.Float64(), nil
}

// ReversePaymentTx takes back, on a day, the journal of a payment and the exchange
// differences that it realised on its invoices. Payments of an earlier release may have
// neither. side is "ar" or "ap".
func (h *Hooks) ReversePaymentTx(ctx context.Context, tx pgx.Tx, side string, paymentID int64, invoices []int64, day time.Time, actorID int64) error {
	h = h.on(tx)
	if err := h.ledgerReady(); err != nil {
		return err
	}
	ledger, ok := h.ledger.(TransactionalLedger)
	if !ok {
		return errors.New("integration: ledger does not support caller transaction")
	}
	module, key, who, fxSide := "AR.PAYMENT", "ARPAY:%d", ownerOfARPayment, "AR"
	if side == "ap" {
		module, key, who, fxSide = "PROCUREMENT.AP_PAYMENT", "APPAY:%d", ownerOfAPPayment, "AP"
	}
	whose, err := h.booksOf(ctx, tx, who, paymentID)
	if err != nil {
		return err
	}
	reverse := func(module, key string, period int64, day time.Time) error {
		_, err := ledger.ReverseSourceInTx(ctx, tx, journals.SourceReversal{CompanyID: whose.Company, SourceModule: module, SourceID: uuid.NewSHA1(uuid.Nil, []byte(key)), PeriodID: period, Date: day, Memo: fmt.Sprintf("Reversed %s payment %d", fxSide, paymentID), PostedBy: actorID})
		if errors.Is(err, shared.ErrJournalNotFound) {
			return nil
		}
		return err
	}
	type part struct {
		module, key string
		Day         time.Time
	}
	parts := []part{{module, fmt.Sprintf(key, paymentID), day}}
	// Its money may have been moved since then.
	rows, err := tx.Query(ctx, `SELECT id,GREATEST(applied_on,$3::date) FROM ar_payment_allocations WHERE $2='ar' AND ar_payment_id=$1 AND applied_on IS NOT NULL
		UNION ALL SELECT id,GREATEST(applied_on,$3::date) FROM ap_payment_allocations WHERE $2='ap' AND ap_payment_id=$1 AND applied_on IS NOT NULL ORDER BY id`, paymentID, side, day)
	if err != nil {
		return err
	}
	var moveID int64
	var notBefore time.Time // when it was made
	if _, err := pgx.ForEachRow(rows, []any{&moveID, &notBefore}, func() error {
		parts = append(parts, part{module, moveKey(side, paymentID, moveID), notBefore})
		return nil
	}); err != nil {
		return err
	}
	// Refunds that were taken back may have left cents on its account.
	kind := refundDocument(side, 0, "").module
	rows, err = tx.Query(ctx, `SELECT id,GREATEST(paid_at::date,$3::date) FROM ar_payments WHERE $2='ar' AND refunds_id=$1 AND reverses_id IS NOT NULL
		UNION ALL SELECT id,GREATEST(paid_at,$3::date) FROM ap_payments WHERE $2='ap' AND refunds_id=$1 AND reverses_id IS NOT NULL ORDER BY id`, paymentID, side, day)
	if err != nil {
		return err
	}
	if _, err := pgx.ForEachRow(rows, []any{&moveID, &notBefore}, func() error {
		parts = append(parts, part{kind, refundDocument(side, moveID, "").key, notBefore})
		return nil
	}); err != nil {
		return err
	}
	// In an earlier release refunds that were taken back again had moved a part of those differences.
	payments := []int64{paymentID}
	if side == "ar" {
		rows, err := tx.Query(ctx, `SELECT id FROM ar_payments WHERE refunds_id=$1 AND reverses_id IS NULL ORDER BY id`, paymentID)
		if err != nil {
			return err
		}
		refunds, err := pgx.CollectRows(rows, pgx.RowTo[int64])
		if err != nil {
			return err
		}
		payments = append(payments, refunds...)
	}
	for _, payment := range payments {
		for _, invoice := range invoices {
			difference := part{fxSide + ".PAYMENT.FX", fx.PaymentFXSourceKey(fxSide, payment, invoice), day}
			// It was realised on the day of the invoice if that is the later one.
			err := tx.QueryRow(ctx, `SELECT GREATEST(j.date,$3::date) FROM source_links l JOIN journal_entries j ON j.id=l.je_id WHERE l.module=$1 AND l.ref_id=$2`, difference.module, uuid.NewSHA1(uuid.Nil, []byte(difference.key)), day).Scan(&difference.Day)
			if errors.Is(err, pgx.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			parts = append(parts, difference)
		}
	}
	// What a provider paid has a journal of its own kind.
	provider := ""
	if side == "ap" {
		var result string
		err := tx.QueryRow(ctx, `SELECT result_id FROM payment_settlement_effect_links WHERE company_id=$1 AND entity_type='ap_payment' AND entity_id=$2::bigint::text`, whose.Company, paymentID).Scan(&result)
		if err == nil {
			provider = fmt.Sprintf("MIDTRANS_IRIS:%d:%s", whose.Company, result)
			parts = append(parts, part{providerJournal, provider, day})
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
	}
	slices.SortStableFunc(parts, func(a, b part) int { return a.Day.Compare(b.Day) }) // as every journal locks its month
	for _, p := range parts {
		month, err := h.periodRepo.FindOpenPeriodByDate(ctx, whose.Company, p.Day)
		if err != nil {
			return err
		}
		if err := reverse(p.module, p.key, month.ID, p.Day); err != nil {
			return err
		}
	}
	if provider == "" {
		return nil
	}
	// The money came back, but not what the provider charged for sending it.
	return h.postWithDifference(ctx, tx, document{providerJournal + ".FEE", provider + ":FEE", "Fee of a payment that came back", ownerOfAPPayment, paymentID}, day, actorID, func(*Hooks) ([]journals.PostingLineInput, error) {
		// Its journal debits the payable first and then the fee, if there is one, and ends with the bank.
		var fee, bank int64
		var charged string
		err := tx.QueryRow(ctx, `WITH l AS (SELECT l.id,l.account_id,l.debit FROM source_links s JOIN journal_lines l ON l.je_id=s.je_id WHERE s.module=$1 AND s.ref_id=$2)
			SELECT f.account_id,f.debit::text,(SELECT account_id FROM l ORDER BY id DESC LIMIT 1) FROM l f WHERE f.debit>0 ORDER BY f.id OFFSET 1 LIMIT 1`, providerJournal, uuid.NewSHA1(uuid.Nil, []byte(provider))).Scan(&fee, &charged, &bank)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		amount, err := fx.ParseDecimal(charged)
		return []journals.PostingLineInput{debitOf(fee, amount), debitOf(bank, fx.Decimal{}.Sub(amount))}, err
	})
}

// providerJournal is the source of the journals of payments that a provider made, see treasury.TreasurySettlementEffects.
const providerJournal = "FINANCE.MIDTRANS_IRIS"

func moveKey(side string, paymentID, allocationID int64) string {
	return fmt.Sprintf("%sPAY:%d:MOVE:%d", strings.ToUpper(side), paymentID, allocationID)
}

// PostMoveTx posts what changes when money of a payment settles an invoice no more, or unused money does.
func (h *Hooks) PostMoveTx(ctx context.Context, tx pgx.Tx, side string, move credits.Move) error {
	d := document{"AR.PAYMENT", moveKey(side, move.PaymentID, move.AllocationID), "Money moved between a receivable and what is unused", ownerOfARPayment, move.PaymentID}
	module, key, difference := "AR", "ar.payment.ar", ""
	if side == "ap" {
		d.module, d.memo, d.owner = "PROCUREMENT.AP_PAYMENT", "Money moved between a payable and what is unused", ownerOfAPPayment
		module, key = "AP", "ap.payment.ap"
	}
	if move.AdvanceAccountID != 0 {
		if difference = "ar.advance.difference"; side == "ap" {
			difference = "ap.advance.difference"
		}
	}
	return h.postWithDifferenceOn(ctx, tx, d, move.Day, move.ActorID, module, difference, func(h *Hooks) ([]journals.PostingLineInput, error) {
		control, err := h.resolveAccount(ctx, module, key)
		return []journals.PostingLineInput{debitOf(control, move.Control), debitOf(move.AdvanceAccountID, move.Advance), debitOf(move.VATAccountID, move.VAT), debitOf(move.TaxAccountID, move.Tax)}, err
	})
}

// PostAdvanceTx posts money that a customer or the company has paid without an invoice, worth paid in the currency of the
// company, on the account that the payment names; and what of it is VAT on that of VAT.
func (h *Hooks) PostAdvanceTx(ctx context.Context, tx pgx.Tx, side string, paymentID int64, number string, paid fx.Decimal, day time.Time, actorID int64) error {
	d, module, cash, sign := document{"AR.PAYMENT", fmt.Sprintf("ARPAY:%d", paymentID), "Advance of a customer " + number, ownerOfARPayment, paymentID}, "AR", "ar.payment.cash", fx.MustDecimal("1")
	if side == "ap" {
		d, module, cash, sign = document{"PROCUREMENT.AP_PAYMENT", fmt.Sprintf("APPAY:%d", paymentID), "Advance to a supplier " + number, ownerOfAPPayment, paymentID}, "AP", "ap.payment.cash", fx.MustDecimal("-1")
	}
	money, err := h.bankOf(ctx, tx, side, paymentID)
	if err != nil {
		return err
	}
	advance, err := h.advanceOf(ctx, tx, side, d)
	if err != nil {
		return err
	}
	if err := h.postWithDifference(ctx, tx, d, day, actorID, func(h *Hooks) (_ []journals.PostingLineInput, err error) {
		if money == 0 {
			money, err = h.resolveAccount(ctx, module, cash)
		}
		return []journals.PostingLineInput{debitOf(money, paid.Mul(sign)), debitOf(advance.account, advance.vat.Sub(paid).Mul(sign)), debitOf(advance.vatAccount, fx.Decimal{}.Sub(advance.vat).Mul(sign))}, err
	}); err != nil {
		return err
	}
	return banking.Moved(ctx, tx, side, paymentID)
}

// advanced says where the ledger has an advance, and what of it is VAT. All is zero for other payments.
type advanced struct {
	account, vatAccount int64
	vat                 fx.Decimal // in the currency of the company, below zero for money that was paid back
}

func (h *Hooks) advanceOf(ctx context.Context, tx pgx.Tx, side string, payment document) (a advanced, err error) {
	whose, err := h.on(tx).booksOf(ctx, tx, payment.owner, payment.id)
	if err != nil {
		return a, err
	}
	query := `SELECT COALESCE(advance_account_id,0),COALESCE(vat_account_id,0),vat_base::text FROM ar_payments WHERE id=$1 AND company_id=$2`
	if side == "ap" {
		query = `SELECT COALESCE(advance_account_id,0),COALESCE(vat_account_id,0),vat_base::text FROM ap_payments WHERE id=$1 AND company_id=$2`
	}
	var text string
	if err = tx.QueryRow(ctx, query, payment.id, whose.Company).Scan(&a.account, &a.vatAccount, &text); err != nil {
		return a, err
	}
	a.vat, err = fx.ParseDecimal(text)
	return a, err
}

// debitOf is a line that debits an account, or credits it with an amount below zero.
func debitOf(account int64, amount fx.Decimal) journals.PostingLineInput {
	if amount.Cmp(fx.Decimal{}) < 0 {
		return journals.PostingLineInput{AccountID: account, CreditDecimal: fx.Decimal{}.Sub(amount)}
	}
	return journals.PostingLineInput{AccountID: account, DebitDecimal: amount}
}

// postWithDifference posts the lines of a document that are not zero. What they lack to balance is an exchange
// difference: a gain that is realised, or a loss.
func (h *Hooks) postWithDifference(ctx context.Context, tx pgx.Tx, d document, day time.Time, actorID int64, linesOf func(h *Hooks) ([]journals.PostingLineInput, error)) error {
	return h.postWithDifferenceOn(ctx, tx, d, day, actorID, "", "", linesOf)
}

// postWithDifferenceOn is postWithDifference with the posting that takes the difference, if the company has chosen an
// account for it.
func (h *Hooks) postWithDifferenceOn(ctx context.Context, tx pgx.Tx, d document, day time.Time, actorID int64, module, preferred string, linesOf func(h *Hooks) ([]journals.PostingLineInput, error)) error {
	h = h.on(tx)
	if err := h.ledgerReady(); err != nil {
		return err
	}
	whose, err := h.booksOf(ctx, tx, d.owner, d.id)
	if err != nil {
		return err
	}
	period, err := h.periodRepo.FindOpenPeriodByDate(ctx, whose.Company, day)
	if err != nil {
		return err
	}
	all, err := linesOf(h)
	if err != nil {
		return err
	}
	lines, missing := make([]journals.PostingLineInput, 0, len(all)+1), fx.Decimal{}
	for _, line := range all {
		if !line.DebitDecimal.IsZero() || !line.CreditDecimal.IsZero() {
			lines, missing = append(lines, line), missing.Add(line.CreditDecimal).Sub(line.DebitDecimal)
		}
	}
	if !missing.IsZero() {
		key := "fx.realized.loss"
		if missing.Cmp(fx.Decimal{}) < 0 {
			key = "fx.realized.gain"
		}
		var account int64
		if preferred != "" {
			if account, err = h.resolveAccount(ctx, module, preferred); err != nil && !errors.Is(err, shared.ErrMappingNotFound) {
				return err
			}
		}
		if account == 0 {
			if account, err = h.resolveAccount(ctx, "FX", key); err != nil {
				return err
			}
		}
		lines = append(lines, debitOf(account, missing))
	}
	if len(lines) == 0 {
		return nil
	}
	return h.postTx(ctx, tx, journals.PostingInput{CompanyID: whose.Company, BranchID: whose.Branch, Warehouse: whose.Warehouse, PeriodID: period.ID, Date: day, SourceModule: d.module, SourceID: d.sourceID(), Memo: d.memo, PostedBy: actorID, Lines: lines})
}

// refundDocument is the document of money that was paid back.
func refundDocument(side string, id int64, number string) document {
	if side == "ap" {
		return document{"PROCUREMENT.AP_REFUND", fmt.Sprintf("APREF:%d", id), "Refund by a supplier " + number, ownerOfAPPayment, id}
	}
	return document{"AR.REFUND", fmt.Sprintf("ARREF:%d", id), "Refund to a customer " + number, ownerOfARPayment, id}
}

// PostRefundTx posts money of a payment that was paid back: by a supplier, or to a customer. paid is what it was worth
// on that day, and carried what the ledger has for it.
func (h *Hooks) PostRefundTx(ctx context.Context, tx pgx.Tx, side string, refundID int64, number string, paid, carried fx.Decimal, day time.Time, actorID int64) error {
	module, control, cash, sign := "AR", "ar.payment.ar", "ar.payment.cash", fx.MustDecimal("1")
	if side == "ap" {
		module, control, cash, sign = "AP", "ap.payment.ap", "ap.payment.cash", fx.MustDecimal("-1")
	}
	money, err := h.bankOf(ctx, tx, side, refundID)
	if err != nil {
		return err
	}
	advance, err := h.advanceOf(ctx, tx, side, refundDocument(side, refundID, number))
	if err != nil {
		return err
	}
	if err := h.postWithDifference(ctx, tx, refundDocument(side, refundID, number), day, actorID, func(h *Hooks) (_ []journals.PostingLineInput, err error) {
		party := advance.account
		if party == 0 {
			party, err = h.resolveAccount(ctx, module, control)
		}
		if err == nil && money == 0 {
			money, err = h.resolveAccount(ctx, module, cash)
		}
		return []journals.PostingLineInput{debitOf(party, carried.Add(advance.vat).Mul(sign)), debitOf(advance.vatAccount, fx.Decimal{}.Sub(advance.vat).Mul(sign)), debitOf(money, fx.Decimal{}.Sub(paid.Mul(sign)))}, err
	}); err != nil {
		return err
	}
	return banking.Moved(ctx, tx, side, refundID)
}

// ReverseRefundTx takes back the journal of a refund that did not happen. Payment backID says so. The free money is worth
// more than the refund was, or less, if an invoice has used some in between: that is an exchange difference of a cent.
func (h *Hooks) ReverseRefundTx(ctx context.Context, tx pgx.Tx, side string, refundID, backID int64, more fx.Decimal, day time.Time, actorID int64) error {
	h = h.on(tx)
	if err := h.ledgerReady(); err != nil {
		return err
	}
	ledger, ok := h.ledger.(TransactionalLedger)
	if !ok {
		return errors.New("integration: ledger does not support caller transaction")
	}
	d := refundDocument(side, refundID, "")
	whose, err := h.booksOf(ctx, tx, d.owner, d.id)
	if err != nil {
		return err
	}
	period, err := h.periodRepo.FindOpenPeriodByDate(ctx, whose.Company, day)
	if err != nil {
		return err
	}
	_, err = ledger.ReverseSourceInTx(ctx, tx, journals.SourceReversal{CompanyID: whose.Company, SourceModule: d.module, SourceID: d.sourceID(), PeriodID: period.ID, Date: day, Memo: "Reversed refund", PostedBy: actorID})
	if err != nil || more.IsZero() {
		return err
	}
	module, control := "AR", "ar.payment.ar"
	if side == "ap" {
		module, control, more = "AP", "ap.payment.ap", fx.Decimal{}.Sub(more)
	}
	cents := refundDocument(side, backID, "")
	cents.memo = "Exchange difference of a refund that was taken back"
	advance, err := h.advanceOf(ctx, tx, side, cents)
	if err != nil {
		return err
	}
	return h.postWithDifference(ctx, tx, cents, day, actorID, func(h *Hooks) (_ []journals.PostingLineInput, err error) {
		party := advance.account
		if party == 0 {
			party, err = h.resolveAccount(ctx, module, control)
		}
		return []journals.PostingLineInput{debitOf(party, fx.Decimal{}.Sub(more))}, err
	})
}

func (h *Hooks) postFXTx(ctx context.Context, tx pgx.Tx, sourceKey string, input journals.PostingInput) error {
	var journalID int64
	err := tx.QueryRow(ctx, `SELECT journal_entry_id FROM fx_journal_idempotency WHERE source_key=$1`, sourceKey).Scan(&journalID)
	if err == nil {
		return nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	ledger, ok := h.ledger.(TransactionalLedger)
	if !ok {
		return errors.New("integration: ledger does not support caller transaction")
	}
	entry, err := ledger.PostJournalInTx(ctx, tx, input)
	if errors.Is(err, shared.ErrSourceAlreadyLinked) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO fx_journal_idempotency (source_key, journal_entry_id) VALUES ($1,$2) ON CONFLICT (source_key) DO NOTHING`, sourceKey, entry.ID)
	return err
}

// HandleGRNPosted posts the accounting entry for a goods receipt on the
// transaction that posts the receipt and its stock.
func (h *Hooks) HandleGRNPosted(ctx context.Context, tx pgx.Tx, evt procurement.GRNPostedEvent) error {
	if h == nil || h.ledger == nil || h.periodRepo == nil || h.mappingRepo == nil {
		return nil
	}
	h = h.on(tx)
	if evt.ReceivedAt.IsZero() {
		return errors.New("integration: GRN received date required")
	}
	whose, err := h.booksOf(ctx, tx, ownerOfReceipt, evt.ID)
	if err != nil {
		return err
	}
	period, err := h.periodRepo.FindOpenPeriodByDate(ctx, whose.Company, evt.ReceivedAt)
	if err != nil {
		return err
	}
	inventoryAccount, err := h.resolveAccount(ctx, "GRN", "grn.inventory")
	if err != nil {
		return err
	}
	grirAccount, err := h.resolveAccount(ctx, "GRN", "grn.grir")
	if err != nil {
		return err
	}
	var total float64
	for _, line := range evt.Lines {
		if line.Value != nil {
			total += line.Value.Float64()
			continue
		}
		total += monetary(line.Qty, line.UnitCost)
	}
	total = round2(total)
	if total == 0 {
		return nil
	}
	sourceID := uuid.NewSHA1(uuid.Nil, []byte(fmt.Sprintf("GRN:%d", evt.ID)))
	input := journals.PostingInput{
		CompanyID:    whose.Company,
		BranchID:     whose.Branch,
		Warehouse:    whose.Warehouse,
		PeriodID:     period.ID,
		Date:         evt.ReceivedAt,
		SourceModule: "PROCUREMENT.GRN",
		SourceID:     sourceID,
		PostedBy:     evt.PostedBy,
		Memo:         fmt.Sprintf("GRN %s", evt.Number),
		Lines: []journals.PostingLineInput{
			{AccountID: inventoryAccount, Debit: total},
			{AccountID: grirAccount, Credit: total},
		},
	}
	return h.postTx(ctx, tx, input)
}

// HandlePOSSalePosted posts what a completed ticket took: the money, the revenue
// and the output tax. Its goods are posted by their stock movements.
func (h *Hooks) HandlePOSSalePosted(ctx context.Context, tx pgx.Tx, evt pos.SalePostedEvent) (map[string]int64, error) {
	h = h.on(tx)
	if err := h.ledgerReady(); err != nil {
		return nil, err
	}
	gross, tax := round2(evt.Gross), round2(evt.Tax)
	if evt.TicketID == 0 || gross <= 0 {
		return nil, errors.New("integration: POS sale amount required")
	}
	if _, err := h.booksOf(ctx, tx, ownerOfTicket, evt.TicketID); err != nil {
		return nil, err
	}
	money := evt.Money
	if len(money) == 0 {
		money = []pos.Money{{Method: "CASH", Amount: gross}}
	}
	accounts, taken := map[string]int64{}, float64(0)
	var lines []journals.PostingLineInput
	for _, part := range money {
		account, err := h.tillAccount(ctx, part.Method)
		if err != nil {
			return nil, err
		}
		accounts[part.Method], taken = account, taken+part.Amount
		if i := slices.IndexFunc(lines, func(l journals.PostingLineInput) bool { return l.AccountID == account }); i >= 0 {
			lines[i].Debit = round2(lines[i].Debit + part.Amount)
		} else {
			lines = append(lines, journals.PostingLineInput{AccountID: account, Debit: round2(part.Amount)})
		}
	}
	if round2(taken) != gross {
		return nil, fmt.Errorf("integration: ticket %d of %.2f took %.2f", evt.TicketID, gross, taken)
	}
	earned, err := h.tillRevenue(ctx, gross, tax)
	if err != nil {
		return nil, err
	}
	return accounts, h.postDocument(ctx, tx, posSale(evt.TicketID), time.Now(), evt.ActorID, append(lines, earned...))
}

// tillAccount is where money of a method goes. That of cards and transfers is on its way to the bank; it stays with
// the cash of the till until somebody chooses an account for it.
func (h *Hooks) tillAccount(ctx context.Context, method string) (int64, error) {
	key := map[string]string{"CARD": "pos.card", "BANK": "pos.transfer"}[method]
	if key != "" {
		account, err := h.resolveAccount(ctx, "POS", key)
		if !errors.Is(err, shared.ErrMappingNotFound) {
			return account, err
		}
	}
	return h.resolveAccount(ctx, "POS", "pos.cash")
}

// tillRevenue credits the revenue and the output tax of a sale.
func (h *Hooks) tillRevenue(ctx context.Context, gross, tax float64) ([]journals.PostingLineInput, error) {
	revenue, err := h.resolveAccount(ctx, "POS", "pos.sales")
	if err != nil {
		return nil, err
	}
	lines := []journals.PostingLineInput{{AccountID: revenue, Credit: round2(gross - tax)}}
	if tax > 0 {
		output, err := h.resolveAccount(ctx, "AR", "ar.invoice.tax")
		if err != nil {
			return nil, err
		}
		lines = append(lines, journals.PostingLineInput{AccountID: output, Credit: tax})
	}
	return lines, nil
}

// postDocument posts a journal in the books of whoever owns a document.
func (h *Hooks) postDocument(ctx context.Context, tx pgx.Tx, d document, day time.Time, actorID int64, lines []journals.PostingLineInput) error {
	if err := h.ledgerReady(); err != nil {
		return err
	}
	whose, err := h.booksOf(ctx, tx, d.owner, d.id)
	if err != nil {
		return err
	}
	period, err := h.periodRepo.FindOpenPeriodByDate(ctx, whose.Company, day)
	if err != nil {
		return err
	}
	return h.postTx(ctx, tx, journals.PostingInput{CompanyID: whose.Company, BranchID: whose.Branch, Warehouse: whose.Warehouse, PeriodID: period.ID, Date: day, SourceModule: d.module, SourceID: d.sourceID(), Memo: d.memo, PostedBy: actorID, Lines: lines})
}

func posSale(ticketID int64) document {
	return document{"POS.SALE", fmt.Sprintf("POS:%d", ticketID), fmt.Sprintf("POS sale %d", ticketID), ownerOfTicket, ticketID}
}

// HandlePOSRefunded takes back the journal of a refunded ticket, whatever the
// release that posted it put there. Goods that come back one by one have a journal
// of their own.
func (h *Hooks) HandlePOSRefunded(ctx context.Context, tx pgx.Tx, evt pos.RefundPostedEvent) error {
	if evt.Whole {
		return h.reverseTx(ctx, tx, posSale(evt.TicketID), evt.ActorID)
	}
	h = h.on(tx)
	if err := h.ledgerReady(); err != nil {
		return err
	}
	gross, tax := round2(evt.Gross), round2(evt.Tax)
	if gross == 0 {
		return nil // goods that were given away
	}
	if _, err := h.booksOf(ctx, tx, ownerOfTicket, evt.TicketID); err != nil {
		return err
	}
	lines, err := h.tillRevenue(ctx, gross, tax)
	if err != nil {
		return err
	}
	// The sale says which accounts it earned on: the mapping may have changed since.
	earned, err := creditsOf(ctx, tx, posSale(evt.TicketID))
	if err != nil {
		return err
	}
	for i := range min(len(lines), len(earned)) {
		lines[i].AccountID = earned[i]
	}
	lines = slices.DeleteFunc(lines, func(l journals.PostingLineInput) bool { return l.Credit == 0 })
	for i := range lines {
		lines[i].Debit, lines[i].Credit = lines[i].Credit, 0
	}
	for _, part := range evt.Money {
		account := part.Account
		if account == 0 { // sold by a release that had one account
			if account, err = h.resolveAccount(ctx, "POS", "pos.cash"); err != nil {
				return err
			}
		}
		lines = append(lines, journals.PostingLineInput{AccountID: account, Credit: round2(part.Amount)})
	}
	return h.postDocument(ctx, tx, document{"POS.REFUND", fmt.Sprintf("POSREFUND:%d", evt.RefundID), fmt.Sprintf("POS return %d of sale %d", evt.RefundID, evt.TicketID), ownerOfTicket, evt.TicketID}, time.Now(), evt.ActorID, lines)
}

// creditsOf returns the accounts that the journal of a document credits, in the order in which it was posted: revenue,
// then tax for a sale at the till.
func creditsOf(ctx context.Context, tx pgx.Tx, d document) ([]int64, error) {
	rows, err := tx.Query(ctx, `SELECT l.account_id FROM source_links s JOIN journal_lines l ON l.je_id=s.je_id WHERE s.module=$1 AND s.ref_id=$2 AND l.credit>0 ORDER BY l.id`, d.module, d.sourceID())
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[int64])
}

// HandleDrawerAccepted posts what a drawer had too much or too little.
func (h *Hooks) HandleDrawerAccepted(ctx context.Context, tx pgx.Tx, evt pos.DrawerPostedEvent) error {
	h = h.on(tx)
	if err := h.ledgerReady(); err != nil {
		return err
	}
	if _, err := h.booksOf(ctx, tx, ownerOfSession, evt.SessionID); err != nil {
		return err
	}
	cash, err := h.resolveAccount(ctx, "POS", "pos.cash")
	if err != nil {
		return err
	}
	difference, err := h.resolveAccount(ctx, "POS", "pos.difference")
	if err != nil {
		return err
	}
	debit, credit, amount := cash, difference, round2(evt.Difference)
	if amount < 0 {
		debit, credit, amount = difference, cash, -amount
	}
	return h.postDocument(ctx, tx, document{"POS.DRAWER", fmt.Sprintf("POSDRAWER:%d", evt.SessionID), fmt.Sprintf("POS drawer difference, session %d", evt.SessionID), ownerOfSession, evt.SessionID}, evt.Day, evt.ActorID,
		[]journals.PostingLineInput{{AccountID: debit, Debit: amount}, {AccountID: credit, Credit: amount}})
}

// HandleAPInvoicePosted posts the accounting entry of an AP invoice on the
// transaction that posts it. Goods that came with a receipt are in stock
// already, against goods received and not invoiced; the invoice settles that
// account. What it charges more or less than the receipt stays there as the
// difference to clear.
func (h *Hooks) HandleAPInvoicePosted(ctx context.Context, tx pgx.Tx, evt procurement.APInvoicePostedEvent) error {
	h = h.on(tx)
	if err := h.ledgerReady(); err != nil {
		return err
	}
	if evt.PostedAt.IsZero() {
		return errors.New("integration: AP invoice post date required")
	}
	if evt.Total <= 0 {
		return nil
	}
	d := apInvoiceDocument(evt.ID, evt.Number)
	whose, err := h.booksOf(ctx, tx, d.owner, d.id)
	if err != nil {
		return err
	}
	period, err := h.periodRepo.FindOpenPeriodByDate(ctx, whose.Company, evt.PostedAt)
	if err != nil {
		return err
	}
	payable, err := h.resolveAccount(ctx, "AP", "ap.invoice.ap")
	if err != nil {
		return err
	}
	amount := round2(evt.Total)
	if evt.BaseAmount > 0 {
		amount = round2(evt.BaseAmount)
	}
	tax := round2(evt.BaseTax)
	rate := 1.0
	if evt.BaseAmount > 0 {
		rate = evt.BaseAmount / evt.Total
	}
	var lines []journals.PostingLineInput
	if freight, err := isFreight(ctx, tx, evt.ID); err != nil {
		return err
	} else if freight {
		if lines, err = h.billedFreight(ctx, tx, evt.ID, round2(amount-tax)); err != nil {
			return err
		}
	} else {
		goods, err := h.goods(ctx, tx, evt.ID, evt.GRNID, evt.POID, "ap.invoice", round2(amount-tax), rate)
		if err != nil {
			return err
		}
		for _, part := range goods {
			lines = append(lines, journals.PostingLineInput{AccountID: part.Account, Debit: part.Amount})
		}
	}
	lines = append(lines, journals.PostingLineInput{AccountID: payable, Credit: amount})
	if tax > 0 {
		input, err := h.resolveAccount(ctx, "AP", "ap.invoice.tax_input")
		if err != nil {
			return err
		}
		lines = append(lines, journals.PostingLineInput{AccountID: input, Debit: tax})
	}
	return h.postTx(ctx, tx, journals.PostingInput{CompanyID: whose.Company, BranchID: whose.Branch, Warehouse: whose.Warehouse, PeriodID: period.ID, Date: evt.PostedAt, SourceModule: d.module, SourceID: d.sourceID(), Memo: d.memo, PostedBy: evt.PostedBy, Lines: lines})
}

// goods is what an invoice is posted against. Goods are in stock against
// goods received and not invoiced, or will be once they arrive, and the invoice
// settles that. It takes the stock itself when a receipt of them left it out:
// posted by a release or an installation without that journal, or without
// converting a foreign currency. With receipts of both kinds it is divided by what
// of them the other invoices of the order have left. A service, and an invoice that
// names neither a receipt nor an order, is an expense; one for a step of production settles what that step was credited
// to. rate converts the currency of
// the invoice.
func (h *Hooks) goods(ctx context.Context, tx pgx.Tx, invoiceID, grnID, poID int64, document string, amount, rate float64) ([]share, error) {
	all := func(module, key string) ([]share, error) {
		account, err := h.resolveAccount(ctx, module, key)
		return []share{{account, amount}}, err
	}
	if grnID == 0 && poID == 0 {
		return all("AP", document+".expense")
	}
	ledger, ok := h.ledger.(TransactionalLedger)
	if !ok {
		return nil, errors.New("integration: ledger does not support caller transaction")
	}
	service, receipts, err := h.receipts(ctx, tx, grnID, poID)
	if err != nil {
		return nil, err
	}
	if service {
		if made, err := h.forProduction(ctx, tx, poID); err != nil {
			return nil, err
		} else if made {
			return all("INVENTORY", subcontractCost)
		}
		return all("AP", document+".expense")
	}
	var booked, unbooked float64
	count := 0
	for _, receipt := range receipts {
		inLedger := receipt.Converted
		if inLedger {
			if inLedger, err = ledger.HasSourceInTx(ctx, tx, "PROCUREMENT.GRN", uuid.NewSHA1(uuid.Nil, []byte(fmt.Sprintf("GRN:%d", receipt.ID)))); err != nil {
				return nil, err
			}
		}
		if receipt.Foreign {
			receipt.Value *= rate
		}
		if inLedger {
			booked += receipt.Value
			count++
		} else {
			unbooked += receipt.Value
		}
	}
	switch {
	case count == len(receipts):
		return all("GRN", "grn.grir")
	case count == 0 || booked+unbooked <= 0:
		return all("AP", document+".inventory")
	}
	received, err := h.resolveAccount(ctx, "GRN", "grn.grir")
	if err != nil {
		return nil, err
	}
	stock, err := h.resolveAccount(ctx, "AP", document+".inventory")
	if err != nil {
		return nil, err
	}
	settled, taken, err := h.invoicedBefore(ctx, tx, poID, invoiceID, received)
	if err != nil {
		return nil, err
	}
	if left, leftOut := max(booked-settled, 0), max(unbooked-taken, 0); left+leftOut >= 0.01 {
		booked, unbooked = left, leftOut
	}
	part := fx.Prorate(amount, booked, booked+unbooked, 2)
	return divided(share{received, part}, share{stock, round2(amount - part)}), nil
}

// invoicedBefore is what the other posted invoices of an order have settled of the receipts with a journal,
// and what they have taken to stock, less the debit notes that gave it back. A note for returned goods does
// not: the return has an entry of its own.
func (h *Hooks) invoicedBefore(ctx context.Context, tx pgx.Tx, orderID, invoiceID, received int64) (settled, taken float64, err error) {
	// Two of them at the same moment would both take the same goods.
	if _, err := tx.Exec(ctx, `SELECT 1 FROM pos WHERE id=$1 FOR NO KEY UPDATE`, orderID); err != nil {
		return 0, 0, err
	}
	rows, err := tx.Query(ctx, `SELECT i.id,n.id FROM (SELECT id FROM ap_invoices WHERE po_id=$1 UNION SELECT a.id FROM ap_invoices a JOIN grns g ON g.id=a.grn_id WHERE g.po_id=$1) o
		JOIN ap_invoices i ON i.id=o.id AND i.id<>$2 AND i.status IN ('POSTED','PAID') LEFT JOIN ap_debit_notes n ON n.ap_invoice_id=i.id AND n.goods_return_grn_id IS NULL AND n.status<>'VOID'`, orderID, invoiceID)
	if err != nil {
		return 0, 0, err
	}
	var invoices, notes []uuid.UUID
	var invoice int64
	var note *int64
	if _, err := pgx.ForEachRow(rows, []any{&invoice, &note}, func() error {
		if source := apInvoiceDocument(invoice, "").sourceID(); !slices.Contains(invoices, source) {
			invoices = append(invoices, source)
		}
		if note != nil {
			notes = append(notes, debitNoteSource(*note))
		}
		return nil
	}); err != nil || len(invoices) == 0 {
		return 0, 0, err
	}
	for _, documents := range []struct {
		module, stock string
		sources       []uuid.UUID
	}{{"PROCUREMENT.AP_INVOICE", "ap.invoice.inventory", invoices}, {"PROCUREMENT.AP_DEBIT_NOTE", "ap.debit_note.inventory", notes}} {
		stock, err := h.resolveAccount(ctx, "AP", documents.stock)
		if err != nil && !errors.Is(err, shared.ErrMappingNotFound) {
			return 0, 0, err
		}
		moved, err := movedBy(ctx, tx, documents.module, documents.sources...)
		if err != nil {
			return 0, 0, err
		}
		settled, taken = settled+moved[received], taken+moved[stock]
	}
	return settled, taken, nil
}

// movedBy is by how much the journals of documents have moved each account.
func movedBy(ctx context.Context, tx pgx.Tx, module string, sources ...uuid.UUID) (map[int64]float64, error) {
	if len(sources) == 0 {
		return nil, nil
	}
	rows, err := tx.Query(ctx, `SELECT l.account_id,SUM(l.debit-l.credit)::float8 FROM source_links s JOIN journal_lines l ON l.je_id=s.je_id WHERE s.module=$1 AND s.ref_id=ANY($2) GROUP BY 1 ORDER BY 1`, module, sources)
	if err != nil {
		return nil, err
	}
	moved := map[int64]float64{}
	var account int64
	var amount float64
	_, err = pgx.ForEachRow(rows, []any{&account, &amount}, func() error { moved[account] = amount; return nil })
	return moved, err
}

func debitNoteSource(id int64) uuid.UUID {
	return uuid.NewSHA1(uuid.Nil, fmt.Appendf(nil, "APDN:%d", id))
}

// asInvoiced divides a debit note like the journal of its invoice, whatever has arrived since. Without
// that journal, or with accounts that are no longer mapped, there is nothing to go by.
func (h *Hooks) asInvoiced(ctx context.Context, tx pgx.Tx, invoiceID int64, amount float64) ([]share, error) {
	if invoiceID == 0 {
		return nil, nil
	}
	debits, err := movedBy(ctx, tx, "PROCUREMENT.AP_INVOICE", apInvoiceDocument(invoiceID, "").sourceID())
	maps.DeleteFunc(debits, func(_ int64, amount float64) bool { return amount <= 0 }) // what is owed for it
	if err != nil || len(debits) == 0 {
		return nil, err
	}
	// taken is what an account that is mapped now has got of it.
	taken := func(module, key string) (float64, error) {
		account, err := h.resolveAccount(ctx, module, key)
		if err != nil && !errors.Is(err, shared.ErrMappingNotFound) {
			return 0, err
		}
		amount := debits[account]
		delete(debits, account)
		return amount, nil
	}
	var parts []share
	var total float64
	for _, kind := range [][4]string{{"GRN", "grn.grir", "GRN", "grn.grir"}, {"AP", "ap.invoice.inventory", "AP", "ap.debit_note.inventory"}, {"AP", "ap.invoice.expense", "AP", "ap.debit_note.expense"}} {
		debit, err := taken(kind[0], kind[1])
		if err != nil {
			return nil, err
		}
		if debit == 0 {
			continue
		}
		account, err := h.resolveAccount(ctx, kind[2], kind[3])
		if err != nil {
			return nil, err
		}
		parts, total = append(parts, share{account, debit}), total+debit
	}
	if _, err := taken("AP", "ap.invoice.tax_input"); err != nil { // the note has a line of its own for it
		return nil, err
	}
	if len(parts) == 0 || len(debits) > 0 {
		return nil, nil
	}
	rest := amount
	for i := range parts[1:] {
		parts[i+1].Amount = fx.Prorate(amount, parts[i+1].Amount, total, 2)
		rest -= parts[i+1].Amount
	}
	parts[0].Amount = round2(rest)
	return divided(parts...), nil
}

// divided leaves out the parts with nothing in them.
func divided(parts ...share) []share {
	return slices.DeleteFunc(parts, func(s share) bool { return s.Amount <= 0 })
}

// share is the part of an amount that belongs to an account.
type share struct {
	Account int64
	Amount  float64
}

type postedReceipt struct {
	ID        int64
	Converted bool // into the currency of the company, or in it already
	Foreign   bool // the value is not in that currency
	Value     float64
}

// receipts returns the posted receipts an invoice is for, and whether its order
// is for a service.
func (h *Hooks) receipts(ctx context.Context, tx pgx.Tx, grnID, poID int64) (bool, []postedReceipt, error) {
	var service bool
	if grnID == 0 {
		if err := tx.QueryRow(ctx, `SELECT is_service FROM pos WHERE id=$1`, poID).Scan(&service); err != nil || service {
			return service, nil, err
		}
	}
	rows, err := tx.Query(ctx, `SELECT g.id, o.id IS NULL OR c.id IS NULL OR UPPER(o.currency)=UPPER(c.base_currency) OR g.fx_rate IS NOT NULL,
			g.fx_rate IS NULL AND o.id IS NOT NULL AND c.id IS NOT NULL AND UPPER(o.currency)<>UPPER(c.base_currency),
			COALESCE((SELECT SUM(COALESCE(l.value,l.qty*l.unit_cost)) FROM grn_lines l WHERE l.grn_id=g.id),0)::float8*COALESCE(g.fx_rate,1)::float8
		FROM grns g LEFT JOIN pos o ON o.id=g.po_id LEFT JOIN companies c ON c.id=COALESCE(g.company_id,o.company_id)
		WHERE CASE WHEN $1::bigint > 0 THEN g.id=$1 ELSE g.po_id=$2 END AND g.status='POSTED' ORDER BY g.id`, grnID, poID)
	if err != nil {
		return false, nil, err
	}
	receipts, err := pgx.CollectRows(rows, pgx.RowToStructByPos[postedReceipt])
	return false, receipts, err
}

// HandleAPInvoiceVoided takes back the journal of a voided invoice.
func (h *Hooks) HandleAPInvoiceVoided(ctx context.Context, tx pgx.Tx, evt procurement.APInvoiceVoidedEvent) error {
	return h.reverseTx(ctx, tx, apInvoiceDocument(evt.ID, evt.Number), evt.VoidedBy)
}

// HandleAPPaymentPosted posts the accounting entry of a supplier payment on the
// transaction that records it.
func (h *Hooks) HandleAPPaymentPosted(ctx context.Context, tx pgx.Tx, evt procurement.APPaymentPostedEvent) error {
	if evt.PaidAt.IsZero() {
		return errors.New("integration: AP payment date required")
	}
	cash := evt.CashAccountID
	if cash == 0 {
		var err error
		if cash, err = h.bankOf(ctx, tx, "ap", evt.ID); err != nil {
			return err
		}
	}
	if err := h.postPair(ctx, tx, document{"PROCUREMENT.AP_PAYMENT", fmt.Sprintf("APPAY:%d", evt.ID), "AP Payment " + evt.Number, ownerOfAPPayment, evt.ID}, evt.PaidAt, evt.PostedBy, evt.BaseAmount, "AP", "ap.payment.ap", "ap.payment.cash", 0, cash, evt.Withheld...); err != nil {
		return err
	}
	return banking.Moved(ctx, tx, "ap", evt.ID)
}

// CreateARPaymentJournalTx posts the money a customer paid. The difference to
// the rate of the invoice is posted by CreateARRealizedFXJournalTx.
func (h *Hooks) CreateARPaymentJournalTx(ctx context.Context, tx pgx.Tx, payment *ar.ARPayment) error {
	amount, err := strconv.ParseFloat(payment.BaseAmount.String(), 64)
	if err != nil {
		return err
	}
	cash, err := h.bankOf(ctx, tx, "ar", payment.ID)
	if err != nil {
		return err
	}
	if err := h.postPair(ctx, tx, document{"AR.PAYMENT", fmt.Sprintf("ARPAY:%d", payment.ID), "AR Payment " + payment.Number, ownerOfARPayment, payment.ID}, payment.PaidAt, payment.CreatedBy, amount, "AR", "ar.payment.cash", "ar.payment.ar", cash, 0); err != nil {
		return err
	}
	return banking.Moved(ctx, tx, "ar", payment.ID)
}

// bankOf returns the ledger account of the bank account that a payment names, or zero.
func (h *Hooks) bankOf(ctx context.Context, tx pgx.Tx, side string, payment int64) (int64, error) {
	if err := h.on(tx).ledgerReady(); err != nil {
		return 0, err
	}
	return banking.OfPayment(ctx, tx, side, payment)
}

// postPair posts one amount from one mapped account to another; debit and credit name them instead,
// unless they are 0. More credits are debited to the first account as well.
func (h *Hooks) postPair(ctx context.Context, tx pgx.Tx, d document, date time.Time, actorID int64, amount float64, module, debitKey, creditKey string, debit, credit int64, more ...procurement.AccountAmount) error {
	h = h.on(tx)
	if err := h.ledgerReady(); err != nil {
		return err
	}
	if amount = round2(amount); amount <= 0 {
		return nil
	}
	whose, err := h.booksOf(ctx, tx, d.owner, d.id)
	if err != nil {
		return err
	}
	period, err := h.periodRepo.FindOpenPeriodByDate(ctx, whose.Company, date)
	if err != nil {
		return err
	}
	if debit == 0 {
		if debit, err = h.resolveAccount(ctx, module, debitKey); err != nil {
			return err
		}
	}
	if credit == 0 {
		if credit, err = h.resolveAccount(ctx, module, creditKey); err != nil {
			return err
		}
	}
	lines := []journals.PostingLineInput{{AccountID: debit, Debit: amount}, {AccountID: credit, Credit: amount}}
	for _, credit := range more {
		lines[0].Debit = round2(lines[0].Debit + credit.Amount)
		lines = append(lines, journals.PostingLineInput{AccountID: credit.AccountID, Credit: credit.Amount})
	}
	return h.postTx(ctx, tx, journals.PostingInput{CompanyID: whose.Company, BranchID: whose.Branch, Warehouse: whose.Warehouse, PeriodID: period.ID, Date: date, SourceModule: d.module, SourceID: d.sourceID(), Memo: d.memo, PostedBy: actorID, Lines: lines})
}

// HandleDebitNotePosted posts a debit note on the transaction that posts it.
// The return of goods has credited stock against goods received and not
// invoiced, which the debit note settles. A note without a return corrects the
// amount of its invoice, where the invoice put it.
func (h *Hooks) HandleDebitNotePosted(ctx context.Context, tx pgx.Tx, evt procurement.DebitNotePostedEvent) error {
	h = h.on(tx)
	if err := h.ledgerReady(); err != nil {
		return err
	}
	leftover, err := leftoverOf(ctx, tx, fx.APDebitNote, evt.ID, evt.APInvoiceID)
	if err != nil {
		return err
	}
	amount := round2(round2(evt.BaseAmount) + leftover)
	if amount <= 0 {
		return nil
	}
	if evt.PostedAt.IsZero() {
		return errors.New("integration: debit note post date required")
	}
	whose, err := h.booksOf(ctx, tx, ownerOfDebitNote, evt.ID)
	if err != nil {
		return err
	}
	period, err := h.periodRepo.FindOpenPeriodByDate(ctx, whose.Company, evt.PostedAt)
	if err != nil {
		return err
	}
	payable, err := h.resolveAccount(ctx, "AP", "ap.debit_note.ap")
	if err != nil {
		return err
	}
	tax := round2(evt.BaseTax)
	var goods []share
	if evt.AccountID != 0 {
		goods = []share{{evt.AccountID, amount}}
	} else if evt.GoodsReturnID != 0 {
		var received int64
		received, err = h.resolveAccount(ctx, "GRN", "grn.grir")
		goods = []share{{received, round2(amount - tax)}}
	} else if freight, readErr := isFreight(ctx, tx, evt.APInvoiceID); readErr != nil || freight {
		// The charges are settled by the invoice. What it was too much is a difference of freight.
		if err = readErr; err == nil {
			var account int64
			account, err = h.resolveAccount(ctx, "FREIGHT", "freight.difference")
			goods = []share{{account, round2(amount - tax)}}
		}
	} else {
		goods, err = h.asInvoiced(ctx, tx, evt.APInvoiceID, round2(amount-tax))
		if err == nil && len(goods) == 0 {
			goods, err = h.goods(ctx, tx, evt.APInvoiceID, evt.GRNID, evt.POID, "ap.debit_note", round2(amount-tax), 1)
		}
	}
	if err != nil {
		return err
	}
	lines := []journals.PostingLineInput{{AccountID: payable, Debit: amount}}
	for _, part := range goods {
		lines = append(lines, journals.PostingLineInput{AccountID: part.Account, Credit: part.Amount})
	}
	if tax > 0 {
		input, err := h.resolveAccount(ctx, "AP", "ap.invoice.tax_input")
		if err != nil {
			return err
		}
		lines = append(lines, journals.PostingLineInput{AccountID: input, Credit: tax})
	}
	return h.postTx(ctx, tx, journals.PostingInput{CompanyID: whose.Company, BranchID: whose.Branch, Warehouse: whose.Warehouse, PeriodID: period.ID, Date: evt.PostedAt, SourceModule: "PROCUREMENT.AP_DEBIT_NOTE",
		SourceID: debitNoteSource(evt.ID), Memo: fmt.Sprintf("AP Debit Note %s", evt.Number), PostedBy: evt.PostedBy, Lines: lines})
}

// HandleInventoryAdjustmentPosted posts the accounting entry of a stock
// adjustment on the transaction of the movement, so the movement, the document
// behind it and the journal are committed or rolled back together. Unlike
// postTx it returns a source-link conflict instead of treating it as success:
// a movement whose journal belongs to an earlier one must not be committed.
func (h *Hooks) HandleInventoryAdjustmentPosted(ctx context.Context, tx pgx.Tx, evt inventory.AdjustmentPostedEvent) error {
	input, err := h.on(tx).inventoryAdjustmentJournal(ctx, tx, evt)
	if err != nil || input == nil {
		return err
	}
	ledger, ok := h.ledger.(TransactionalLedger)
	if !ok {
		return errors.New("integration: ledger does not support caller transaction")
	}
	input.PostedBy = evt.ActorID
	if _, err := ledger.PostJournalInTx(ctx, tx, *input); err != nil {
		return fmt.Errorf("integration: post inventory adjustment %s: %w", evt.Code, err)
	}
	return nil
}

// ReverseUnpostedDocument takes back the journals that a release before 000161
// booked for the first lines of a stock document and kept although posting the
// document then failed.
func (h *Hooks) ReverseUnpostedDocument(ctx context.Context, tx pgx.Tx, number string, warehouseID int64, products []int64, actorID int64) error {
	if h == nil || h.ledger == nil || h.periodRepo == nil {
		return nil
	}
	ledger, ok := h.ledger.(TransactionalLedger)
	if !ok {
		return errors.New("integration: ledger does not support caller transaction")
	}
	h = h.on(tx)
	now := time.Now()
	for _, product := range products {
		id := adjustmentSource(number, product)
		booked, err := ledger.HasSourceInTx(ctx, tx, adjustmentModule, id)
		if err != nil {
			return err
		}
		if !booked {
			continue
		}
		whose, err := h.booksOf(ctx, tx, ownerOfWarehouse, warehouseID)
		if err != nil {
			return err
		}
		period, err := h.periodRepo.FindOpenPeriodByDate(ctx, whose.Company, now)
		if err != nil {
			return err
		}
		if _, err := ledger.ReverseSourceInTx(ctx, tx, journals.SourceReversal{CompanyID: whose.Company, SourceModule: adjustmentModule, SourceID: id, PeriodID: period.ID, Date: now, PostedBy: actorID}); err != nil {
			return err
		}
	}
	return nil
}

const adjustmentModule = "INVENTORY.ADJUSTMENT"

func adjustmentSource(code string, product int64) uuid.UUID {
	return uuid.NewSHA1(uuid.Nil, []byte(fmt.Sprintf("ADJ:%s:%d", code, product)))
}

// inventoryAdjustmentJournal builds the journal of an inventory adjustment,
// or nil when there is nothing to post (hooks without a ledger, a zero
// quantity or a zero amount).
func (h *Hooks) inventoryAdjustmentJournal(ctx context.Context, tx pgx.Tx, evt inventory.AdjustmentPostedEvent) (*journals.PostingInput, error) {
	if h == nil || h.ledger == nil || h.periodRepo == nil || h.mappingRepo == nil {
		return nil, nil
	}
	if evt.PostedAt.IsZero() {
		return nil, errors.New("integration: adjustment post date required")
	}
	if abs(evt.Qty) < 1e-9 {
		return nil, nil
	}

	whose, err := h.booksOf(ctx, tx, ownerOfWarehouse, evt.WarehouseID)
	if err != nil {
		return nil, fmt.Errorf("integration: post inventory adjustment %s: %w", evt.Code, err)
	}
	period, err := h.periodRepo.FindOpenPeriodByDate(ctx, whose.Company, evt.PostedAt)
	if err != nil {
		return nil, err
	}
	inventoryAccount, err := h.resolveAccount(ctx, "INVENTORY", "inventory.adjustment.inventory")
	if err != nil {
		return nil, err
	}
	if evt.RefModule == "RETURN_DELIVERY" {
		cogsAccount, err := accountOfReturn(ctx, tx, evt)
		if err == nil && cogsAccount == 0 {
			cogsAccount, err = h.costOfSales(ctx, tx, evt)
		}
		if err == nil && cogsAccount == 0 {
			cogsAccount, err = h.resolveAccount(ctx, "INVENTORY", "inventory.adjustment.loss")
		}
		if err != nil {
			return nil, err
		}
		amount := monetary(abs(evt.Qty), evt.UnitCost)
		if amount == 0 {
			return nil, nil
		}
		lines := []journals.PostingLineInput{
			{AccountID: inventoryAccount, Debit: amount},
			{AccountID: cogsAccount, Credit: amount},
		}
		if evt.Qty < 0 {
			lines = []journals.PostingLineInput{
				{AccountID: cogsAccount, Debit: amount},
				{AccountID: inventoryAccount, Credit: amount},
			}
		}

		return &journals.PostingInput{
			CompanyID:    whose.Company,
			BranchID:     whose.Branch,
			Warehouse:    whose.Warehouse,
			PeriodID:     period.ID,
			Date:         evt.PostedAt,
			SourceModule: "SALES.RETURN_INVENTORY",
			SourceID:     sourceOfReturn(evt, evt.Code),
			Memo:         fmt.Sprintf("Sales Return Inventory %s", evt.Code),
			Lines:        lines,
		}, nil
	}
	if evt.RefModule == "PURCHASE_RETURN" {
		grir, err := h.resolveAccount(ctx, "GRN", "grn.grir")
		if err != nil {
			return nil, err
		}
		// The receipt credited its own cost to goods received and not invoiced, and
		// that is what the supplier takes back. Stock gives up the average cost; the
		// difference is a gain or a loss.
		amount, received := monetary(abs(evt.Qty), evt.UnitCost), monetary(abs(evt.Qty), evt.ReceiptCost)
		if evt.ReceiptValue != nil {
			received = evt.ReceiptValue.Float64()
		}
		if amount == 0 && received == 0 {
			return nil, nil
		}
		lines := []journals.PostingLineInput{{AccountID: grir, Debit: received}, {AccountID: inventoryAccount, Credit: amount}}
		if difference := round2(received - amount); difference > 0 {
			gain, err := h.resolveAccount(ctx, "INVENTORY", "inventory.adjustment.gain")
			if err != nil {
				return nil, err
			}
			lines = append(lines, journals.PostingLineInput{AccountID: gain, Credit: difference})
		} else if difference < 0 {
			loss, err := h.resolveAccount(ctx, "INVENTORY", "inventory.adjustment.loss")
			if err != nil {
				return nil, err
			}
			lines = append(lines, journals.PostingLineInput{AccountID: loss, Debit: -difference})
		}
		lines = slices.DeleteFunc(lines, func(l journals.PostingLineInput) bool { return l.Debit == 0 && l.Credit == 0 })
		return &journals.PostingInput{CompanyID: whose.Company, BranchID: whose.Branch, Warehouse: whose.Warehouse, PeriodID: period.ID, Date: evt.PostedAt, SourceModule: "PROCUREMENT.GOODS_RETURN",
			SourceID: uuid.NewSHA1(uuid.Nil, []byte(fmt.Sprintf("ADJ:%s:%d", evt.Code, evt.ProductID))), Memo: "Goods Return " + evt.Code, Lines: lines}, nil
	}
	if evt.RefModule == "MAINTENANCE" {
		used, err := h.resolveAccount(ctx, "INVENTORY", "inventory.maintenance.expense")
		if err != nil {
			return nil, err
		}
		amount := monetary(abs(evt.Qty), evt.UnitCost)
		if evt.LedgerAmount != nil {
			amount = round2(*evt.LedgerAmount)
		}
		if amount == 0 {
			return nil, nil
		}
		lines := []journals.PostingLineInput{{AccountID: used, Debit: amount}, {AccountID: inventoryAccount, Credit: amount}}
		if evt.Qty > 0 { // it was not needed after all
			lines = []journals.PostingLineInput{{AccountID: inventoryAccount, Debit: amount}, {AccountID: used, Credit: amount}}
		}
		return &journals.PostingInput{CompanyID: whose.Company, BranchID: whose.Branch, Warehouse: whose.Warehouse, PeriodID: period.ID, Date: evt.PostedAt, SourceModule: "MAINTENANCE.SPARE_PART",
			SourceID: adjustmentSource(evt.Code, evt.ProductID), Memo: "Maintenance spare part " + evt.Code, Lines: lines}, nil
	}
	gainAccount, err := h.resolveAccount(ctx, "INVENTORY", "inventory.adjustment.gain")
	if err != nil {
		return nil, err
	}
	lossAccount, err := h.resolveAccount(ctx, "INVENTORY", "inventory.adjustment.loss")
	if err != nil {
		return nil, err
	}
	amount := monetary(abs(evt.Qty), evt.UnitCost)
	sourceID := uuid.NewSHA1(uuid.Nil, []byte(fmt.Sprintf("ADJ:%s:%d", evt.Code, evt.ProductID)))
	memo := fmt.Sprintf("Inventory Adjustment %s", evt.Code)
	result := gainAccount
	if evt.Qty < 0 {
		result, amount = lossAccount, -amount
	}
	if soldBy[evt.RefModule] {
		cost, err := h.costOfSales(ctx, tx, evt)
		if err != nil {
			return nil, err
		}
		result = cmp.Or(cost, result)
	}
	// Somebody has counted, or written something off. What production orders hold is in the account of work in
	// progress, and the rest in that of the stock.
	inProgress := 0.0
	if evt.RefModule == "STOCK_TAKE" || evt.RefModule == "STOCK_ADJUSTMENT" {
		exact, err := heldByOrders(ctx, tx, evt)
		if err != nil {
			return nil, err
		}
		inProgress = round2(exact)
		// The rest of a cent goes when an order closes, as that of the journals of orders does.
		if rest := fx.Exact(inProgress).Sub(fx.Exact(exact)).Round(6).Float64(); rest != 0 {
			if _, err := tx.Exec(ctx, `INSERT INTO mrp_count_roundings(company_id,rounding) VALUES($1,$2)`, whose.Company, rest); err != nil {
				return nil, err
			}
		}
	}
	var lines []journals.PostingLineInput
	if stock := round2(amount - inProgress); stock != 0 {
		lines = append(lines, debitOrCredit(inventoryAccount, stock))
	}
	if inProgress != 0 {
		account, err := h.resolveAccount(ctx, "INVENTORY", "manufacturing.wip.inventory")
		if err != nil {
			return nil, err
		}
		lines = append(lines, debitOrCredit(account, inProgress))
	}
	if amount != 0 { // goods that cost nothing change the average, and so what orders hold is worth
		lines = append(lines, debitOrCredit(result, -amount))
	}
	if len(lines) == 0 {
		return nil, nil
	}
	if amount < 0 { // debits first
		slices.Reverse(lines)
	}
	return &journals.PostingInput{
		CompanyID:    whose.Company,
		BranchID:     whose.Branch,
		Warehouse:    whose.Warehouse,
		PeriodID:     period.ID,
		Date:         evt.PostedAt,
		SourceModule: adjustmentModule,
		SourceID:     sourceID,
		Memo:         memo,
		Lines:        lines,
	}, nil
}

// soldBy are the modules whose goods leave because somebody has bought them: deliveries, tills, and loads of an earlier
// release that named no delivery.
var soldBy = map[string]bool{"DELIVERY": true, "POS": true, "DISTRIBUTION": true}

func sourceOfReturn(evt inventory.AdjustmentPostedEvent, code string) uuid.UUID {
	return uuid.NewSHA1(uuid.Nil, []byte(fmt.Sprintf("RETURN:%s:%s:%d", evt.RefID, code, evt.ProductID)))
}

// accountOfReturn is the account that a return has taken the cost of its goods from, for one that is cancelled: earlier
// releases did not take it from the account of the sale. 0 if this is no cancellation, or the return was never posted.
func accountOfReturn(ctx context.Context, tx pgx.Tx, evt inventory.AdjustmentPostedEvent) (account int64, err error) {
	at := strings.LastIndex(evt.Code, "-X-") // RDO-<number>-X-<line> cancels RDO-<number>-C-<line>
	if evt.Qty > 0 || at < 0 {
		return 0, nil
	}
	confirmed := evt.Code[:at] + "-C-" + evt.Code[at+len("-X-"):]
	err = tx.QueryRow(ctx, `SELECT l.account_id FROM source_links s JOIN journal_lines l ON l.je_id=s.je_id WHERE s.module='SALES.RETURN_INVENTORY' AND s.ref_id=$1 AND l.credit>0 ORDER BY l.id LIMIT 1`, sourceOfReturn(evt, confirmed)).Scan(&account)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	return account, err
}

// costOfSales is the account for the cost of goods that were sold, the one that returns of customers go to. Goods that
// come back leave the account in which their sale has put them, whatever was chosen since, and go there again when the
// return is cancelled. 0 is a company that has chosen none: it keeps the account of a loss of stock.
func (h *Hooks) costOfSales(ctx context.Context, tx pgx.Tx, evt inventory.AdjustmentPostedEvent) (int64, error) {
	if evt.ReturnOf != "" {
		var account int64
		err := tx.QueryRow(ctx, `SELECT l.account_id FROM source_links s JOIN journal_lines l ON l.je_id=s.je_id WHERE s.module=$1 AND s.ref_id=$2 AND l.debit>0 ORDER BY l.id LIMIT 1`, adjustmentModule, adjustmentSource(evt.ReturnOf, evt.ProductID)).Scan(&account)
		if !errors.Is(err, pgx.ErrNoRows) {
			return account, err
		}
	}
	account, err := h.resolveAccount(ctx, "AR", "ar.return.cogs")
	if errors.Is(err, shared.ErrMappingNotFound) {
		return 0, nil
	}
	return account, err
}

// debitOrCredit debits an amount, or credits one that is negative.
func debitOrCredit(account int64, amount float64) journals.PostingLineInput {
	return journals.PostingLineInput{AccountID: account, Debit: max(amount, 0), Credit: max(-amount, 0)}
}

// materialHeld is how much of a product in a warehouse open production orders hold. They have what they were issued and
// have not used or given back, as far as it is there (as in internal/mrp).
func materialHeld(ctx context.Context, tx pgx.Tx, warehouseID, productID int64) (held float64, err error) {
	err = tx.QueryRow(ctx, `WITH orders AS MATERIALIZED (
			SELECT DISTINCT m.work_order_id AS id FROM mrp_material_movements m JOIN mrp_work_orders o ON o.id=m.work_order_id AND o.status NOT IN ('CLOSED','CANCELLED')
			WHERE m.movement_type='ISSUE' AND m.destination_warehouse_id=$1 AND m.product_id=$2)
		SELECT GREATEST(COALESCE((SELECT SUM(CASE WHEN m.movement_type='ISSUE' THEN m.quantity ELSE -m.quantity END) FROM orders JOIN mrp_material_movements m ON m.work_order_id=orders.id AND m.product_id=$2
				WHERE CASE WHEN m.movement_type='ISSUE' THEN m.destination_warehouse_id ELSE m.source_warehouse_id END=$1),0)
			-COALESCE((SELECT SUM(ROUND(c.quantity,4)) FROM orders JOIN mrp_production_events e ON e.work_order_id=orders.id JOIN mrp_production_receipt_costs c ON c.production_event_id=e.id WHERE c.component_product_id=$2 AND COALESCE(c.wip_warehouse_id,(SELECT f.destination_warehouse_id FROM mrp_material_movements f WHERE f.work_order_id=orders.id AND f.product_id=$2 AND f.movement_type='ISSUE' ORDER BY f.id LIMIT 1))=$1),0),0)::float8`,
		warehouseID, productID).Scan(&held)
	return held, err
}

// heldByOrders is how much of the value of an adjustment is that of material which open production orders hold.
func heldByOrders(ctx context.Context, tx pgx.Tx, evt inventory.AdjustmentPostedEvent) (float64, error) {
	held, err := materialHeld(ctx, tx, evt.WarehouseID, evt.ProductID)
	if err != nil || held == 0 {
		return 0, err
	}
	before := max(fx.Exact(evt.BalanceQty).Sub(fx.Exact(evt.Qty)).Round(4).Float64(), 0)
	was := fx.Exact(min(held, before)).Mul(fx.Exact(evt.CostBefore))
	return fx.Exact(min(held, max(evt.BalanceQty, 0))).Mul(fx.Exact(evt.BalanceCost)).Sub(was).Float64(), nil
}

// PostMaterialToWIP moves the value of issued material from stock to work in
// progress, and a negative amount back, so that the account holds what the
// finished goods later take from it.
func (h *Hooks) PostMaterialToWIP(ctx context.Context, tx pgx.Tx, movementID, actorID int64, amount float64) error {
	if h == nil || h.ledger == nil || h.periodRepo == nil || h.mappingRepo == nil {
		return nil
	}
	amount = round2(amount)
	if amount == 0 {
		return nil
	}
	h = h.on(tx)
	now := time.Now()
	whose, err := h.booksOf(ctx, tx, ownerOfMaterial, movementID)
	if err != nil {
		return err
	}
	period, err := h.periodRepo.FindOpenPeriodByDate(ctx, whose.Company, now)
	if err != nil {
		return err
	}
	debit, err := h.resolveAccount(ctx, "INVENTORY", "manufacturing.wip.inventory")
	if err != nil {
		return err
	}
	credit, err := h.resolveAccount(ctx, "INVENTORY", "inventory.adjustment.inventory")
	if err != nil {
		return err
	}
	if amount < 0 {
		debit, credit, amount = credit, debit, -amount
	}
	return h.postTx(ctx, tx, journals.PostingInput{CompanyID: whose.Company, BranchID: whose.Branch, Warehouse: whose.Warehouse, PeriodID: period.ID, Date: now, PostedBy: actorID, SourceModule: "MRP.MATERIAL",
		SourceID: uuid.NewSHA1(uuid.Nil, []byte(fmt.Sprintf("MRP-MATERIAL:%d", movementID))), Memo: fmt.Sprintf("Material and work in progress %d", movementID),
		Lines: []journals.PostingLineInput{{AccountID: debit, Debit: amount}, {AccountID: credit, Credit: amount}}})
}

// accountOnTheWay is the account that the journal of the dispatch put the goods of a transfer order into, or
// pgx.ErrNoRows while it has none.
func accountOnTheWay(ctx context.Context, tx pgx.Tx, company int64, step inventory.TransitStep) (account int64, err error) {
	left := inventory.TransitStep{Kind: inventory.GoodsLeft, TransferID: step.TransferID}
	err = tx.QueryRow(ctx, `SELECT l.account_id FROM source_links s JOIN journal_entries e ON e.id=s.je_id JOIN journal_lines l ON l.je_id=e.id
		WHERE s.module=$1 AND s.ref_id=$2 AND e.company_id=$3 AND l.debit>0 ORDER BY e.id,l.id LIMIT 1`, inventory.TransitModule, left.SourceID(), company).Scan(&account)
	return account, err
}

// PostGoodsInTransit books goods of a transfer order that leave a warehouse, arrive in the other, or are given up on
// the way. Between both they are in an account of their own, in the branch that they left, so that it is empty there
// once everything has arrived; a loss belongs to that branch as well. A company that has not chosen an account keeps
// them with its stock. They leave the account that they were put into, whatever is chosen by then. Unlike postTx it reports a step that was booked before: the movement must not happen again.
func (h *Hooks) PostGoodsInTransit(ctx context.Context, tx pgx.Tx, step inventory.TransitStep) error {
	if h == nil || h.ledger == nil || h.periodRepo == nil || h.mappingRepo == nil {
		return nil
	}
	amount := step.Value.Round(2).Float64()
	if amount == 0 {
		return nil
	}
	ledger, ok := h.ledger.(TransactionalLedger)
	if !ok {
		return errors.New("integration: ledger does not support caller transaction")
	}
	h = h.on(tx)
	now := time.Now()
	from, err := h.booksOf(ctx, tx, ownerOfWarehouse, step.From)
	if err != nil {
		return err
	}
	to, err := h.booksOf(ctx, tx, ownerOfWarehouse, step.To)
	if err != nil {
		return err
	}
	if from.Company != to.Company {
		return fmt.Errorf("integration: transfer %s goes to another company: %w", step.Number, shared.ErrCompanyRequired)
	}
	period, err := h.periodRepo.FindOpenPeriodByDate(ctx, from.Company, now)
	if err != nil {
		return err
	}
	stock, err := h.resolveAccount(ctx, "INVENTORY", "inventory.adjustment.inventory")
	if err != nil {
		return err
	}
	transit, err := accountOnTheWay(ctx, tx, from.Company, step)
	if errors.Is(err, pgx.ErrNoRows) {
		transit, err = h.resolveAccount(ctx, "INVENTORY", "inventory.transfer.in_transit")
		if errors.Is(err, shared.ErrMappingNotFound) {
			transit, err = stock, nil
		}
	}
	if err != nil {
		return err
	}
	at := func(account int64, place books) journals.PostingLineInput {
		return journals.PostingLineInput{AccountID: account, BranchID: place.Branch, Warehouse: place.Warehouse}
	}
	debit, credit, what := at(transit, from), at(stock, from), "Goods sent with"
	switch step.Kind {
	case inventory.GoodsArrived:
		debit, credit, what = at(stock, to), at(transit, from), "Goods received of"
	case inventory.GoodsLost:
		loss, err := h.resolveAccount(ctx, "INVENTORY", "inventory.adjustment.loss")
		if err != nil {
			return err
		}
		debit, credit, what = at(loss, from), at(transit, from), "Goods missing of"
	}
	debit.Debit, credit.Credit = amount, amount
	_, err = ledger.PostJournalInTx(ctx, tx, journals.PostingInput{CompanyID: from.Company, PeriodID: period.ID, Date: now, PostedBy: step.ActorID, SourceModule: inventory.TransitModule,
		SourceID: step.SourceID(), Memo: what + " transfer " + step.Number, Lines: []journals.PostingLineInput{debit, credit}})
	if err != nil {
		return fmt.Errorf("integration: post transfer %s: %w", step.Number, err)
	}
	return nil
}

// PostWIPUsedUp writes off material that a production order used up without making anything of it.
func (h *Hooks) PostWIPUsedUp(ctx context.Context, tx pgx.Tx, movementID, actorID int64, amount float64) error {
	if h == nil || h.ledger == nil || h.periodRepo == nil || h.mappingRepo == nil {
		return nil
	}
	if amount = round2(amount); amount <= 0 {
		return nil
	}
	h = h.on(tx)
	now := time.Now()
	whose, err := h.booksOf(ctx, tx, ownerOfMaterial, movementID)
	if err != nil {
		return err
	}
	period, err := h.periodRepo.FindOpenPeriodByDate(ctx, whose.Company, now)
	if err != nil {
		return err
	}
	loss, err := h.resolveAccount(ctx, "INVENTORY", "inventory.adjustment.loss")
	if err != nil {
		return err
	}
	wip, err := h.resolveAccount(ctx, "INVENTORY", "manufacturing.wip.inventory")
	if err != nil {
		return err
	}
	return h.postTx(ctx, tx, journals.PostingInput{CompanyID: whose.Company, BranchID: whose.Branch, Warehouse: whose.Warehouse, PeriodID: period.ID, Date: now, PostedBy: actorID, SourceModule: "MRP.MATERIAL_USED",
		SourceID: uuid.NewSHA1(uuid.Nil, []byte(fmt.Sprintf("MRP-MATERIAL-USED:%d", movementID))), Memo: fmt.Sprintf("Material used up %d", movementID),
		Lines: []journals.PostingLineInput{{AccountID: loss, Debit: amount}, {AccountID: wip, Credit: amount}}})
}

// PostWIPToFinishedGoods records the single manufacturing reclassification
// entry after a WIP-backed finished-goods receipt.
func (h *Hooks) PostWIPToFinishedGoods(ctx context.Context, tx pgx.Tx, eventID, actorID int64, amount float64) error {
	if h == nil || h.ledger == nil || h.periodRepo == nil || h.mappingRepo == nil || amount <= 0 {
		return nil
	}
	h = h.on(tx)
	now := time.Now()
	whose, err := h.booksOf(ctx, tx, ownerOfOutput, eventID)
	if err != nil {
		return err
	}
	period, err := h.periodRepo.FindOpenPeriodByDate(ctx, whose.Company, now)
	if err != nil {
		return err
	}
	wip, err := h.resolveAccount(ctx, "INVENTORY", "manufacturing.wip.inventory")
	if err != nil {
		return err
	}
	fg, err := h.resolveAccount(ctx, "INVENTORY", "manufacturing.finished_goods.inventory")
	if err != nil {
		return err
	}
	amount = round2(amount)
	return h.postTx(ctx, tx, journals.PostingInput{CompanyID: whose.Company, BranchID: whose.Branch, Warehouse: whose.Warehouse, PeriodID: period.ID, Date: now, PostedBy: actorID, SourceModule: "MRP.PRODUCTION_RECEIPT", SourceID: uuid.NewSHA1(uuid.Nil, []byte(fmt.Sprintf("MRP-RECEIPT:%d", eventID))), Memo: fmt.Sprintf("WIP to finished goods receipt %d", eventID), Lines: []journals.PostingLineInput{{AccountID: fg, Debit: amount}, {AccountID: wip, Credit: amount}}})
}

var _ procurement.IntegrationHandler = (*Hooks)(nil)
var _ inventory.IntegrationHandler = (*Hooks)(nil)
