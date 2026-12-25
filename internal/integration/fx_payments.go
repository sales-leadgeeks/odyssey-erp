package integration

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/journals"
	accountingmoney "github.com/odyssey-erp/odyssey-erp/internal/accounting/money"
	"github.com/odyssey-erp/odyssey-erp/internal/ap"
	"github.com/odyssey-erp/odyssey-erp/internal/ar"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
)

// realized is the difference between what an allocation brought in, or cost, and what it
// takes off the control account.
func realized(ctx context.Context, tx pgx.Tx, by fx.Settler, paymentID, invoiceID int64, allocated, invoiceRate, paymentRate fx.Decimal, base accountingmoney.Money) (fx.Decimal, error) {
	valuation, err := fx.CalculatePaymentValuation(allocated, invoiceRate, paymentRate)
	if err != nil {
		return fx.Decimal{}, err
	}
	settled := valuation.SettlementBaseAmount
	if base.String() != "" {
		if settled, err = fx.ParseDecimal(base.String()); err != nil {
			return fx.Decimal{}, err
		}
	}
	leftover, err := fx.TakeLeftover(ctx, tx, by, paymentID, invoiceID)
	if err != nil {
		return fx.Decimal{}, err
	}
	return settled.Sub(valuation.CarryingBaseAmount).Sub(leftover).Round(2), nil
}

func (h *Hooks) CreateARRealizedFXJournalTx(ctx context.Context, tx pgx.Tx, payment *ar.ARPayment, invoice *ar.ARInvoice, allocation ar.ARAllocationValuation) error {
	h = h.on(tx)
	if h == nil || invoice == nil {
		return nil
	}
	whose, err := h.booksOf(ctx, tx, ownerOfARInvoice, allocation.InvoiceID)
	if err != nil {
		return err
	}
	period, err := h.periodRepo.FindOpenPeriodByDate(ctx, whose.Company, payment.PaidAt)
	if err != nil {
		return err
	}
	allocated, err := fx.ParseDecimal(allocation.OriginalAmount.String())
	if err != nil {
		return err
	}
	invoiceRate := invoice.FXRate
	if invoiceRate.IsZero() {
		invoiceRate = fx.MustDecimal("1")
	}
	paymentRate := payment.FXRate
	if paymentRate.IsZero() {
		paymentRate = allocation.Rate
	}
	difference, err := realized(ctx, tx, fx.ARPayment, payment.ID, allocation.InvoiceID, allocated, invoiceRate, paymentRate, allocation.BaseAmount)
	if err != nil {
		return err
	}
	if difference.IsZero() {
		return nil
	}
	lines, err := h.receivableDifference(ctx, difference)
	if err != nil {
		return err
	}
	key := fx.PaymentFXSourceKey("AR", payment.ID, allocation.InvoiceID)
	return h.postFXTx(ctx, tx, key, journals.PostingInput{CompanyID: whose.Company, BranchID: whose.Branch, Warehouse: whose.Warehouse, PeriodID: period.ID, Date: payment.PaidAt, SourceModule: "AR.PAYMENT.FX", SourceID: uuid.NewSHA1(uuid.Nil, []byte(key)), Memo: fmt.Sprintf("AR realized FX %s", payment.Number), Lines: lines})
}

// receivableDifference returns the lines of what an invoice brought in above the rate that it was booked at, or below.
func (h *Hooks) receivableDifference(ctx context.Context, difference fx.Decimal) ([]journals.PostingLineInput, error) {
	arAccount, err := h.resolveAccount(ctx, "AR", "ar.invoice.ar")
	if err != nil {
		return nil, err
	}
	gain, err := h.resolveAccount(ctx, "FX", "fx.realized.gain")
	if err != nil {
		return nil, err
	}
	loss, err := h.resolveAccount(ctx, "FX", "fx.realized.loss")
	if err != nil {
		return nil, err
	}
	zero := fx.MustDecimal("0")
	if difference.Cmp(zero) > 0 {
		return []journals.PostingLineInput{{AccountID: arAccount, DebitDecimal: difference}, {AccountID: gain, CreditDecimal: difference}}, nil
	}
	amount := zero.Sub(difference)
	return []journals.PostingLineInput{{AccountID: loss, DebitDecimal: amount}, {AccountID: arAccount, CreditDecimal: amount}}, nil
}

// ReturnRealizedFXTx takes back what money of a customer had brought on an invoice above its rate, or below,
// when that money is refunded. The accounts are those of the payment, so that both leave nothing.
func (h *Hooks) ReturnRealizedFXTx(ctx context.Context, tx pgx.Tx, refundID, invoiceID int64, realized fx.Decimal, day time.Time, actorID int64) error {
	if realized.IsZero() {
		return nil
	}
	h = h.on(tx)
	if err := h.ledgerReady(); err != nil {
		return err
	}
	whose, err := h.booksOf(ctx, tx, ownerOfARInvoice, invoiceID)
	if err != nil {
		return err
	}
	period, err := h.periodRepo.FindOpenPeriodByDate(ctx, whose.Company, day)
	if err != nil {
		return err
	}
	lines, err := h.receivableDifference(ctx, realized)
	if err != nil {
		return err
	}
	for i := range lines {
		lines[i].DebitDecimal, lines[i].CreditDecimal = lines[i].CreditDecimal, lines[i].DebitDecimal
	}
	key := fx.PaymentFXSourceKey("AR", refundID, invoiceID) // a refund is a payment of its own
	return h.postFXTx(ctx, tx, key, journals.PostingInput{CompanyID: whose.Company, BranchID: whose.Branch, Warehouse: whose.Warehouse, PeriodID: period.ID, Date: day, SourceModule: "AR.PAYMENT.FX", SourceID: uuid.NewSHA1(uuid.Nil, []byte(key)), Memo: fmt.Sprintf("AR realized FX of refund %d", refundID), PostedBy: actorID, Lines: lines})
}

func (h *Hooks) CreateAPRealizedFXJournalTx(ctx context.Context, tx pgx.Tx, payment *ap.APPayment, invoice *ap.APInvoice, allocation ap.APAllocationValuation) error {
	h = h.on(tx)
	if h == nil || invoice == nil {
		return nil
	}
	whose, err := h.booksOf(ctx, tx, ownerOfAPInvoice, allocation.InvoiceID)
	if err != nil {
		return err
	}
	period, err := h.periodRepo.FindOpenPeriodByDate(ctx, whose.Company, payment.PaidAt)
	if err != nil {
		return err
	}
	allocated, err := fx.ParseDecimal(allocation.OriginalAmount.String())
	if err != nil {
		return err
	}
	invoiceRate := invoice.FXRate
	if invoiceRate.IsZero() {
		invoiceRate = fx.MustDecimal("1")
	}
	paymentRate := payment.FXRate
	if paymentRate.IsZero() {
		paymentRate = allocation.Rate
	}
	difference, err := realized(ctx, tx, fx.APPayment, payment.ID, allocation.InvoiceID, allocated, invoiceRate, paymentRate, allocation.BaseAmount)
	if err != nil {
		return err
	}
	if difference.IsZero() {
		return nil
	}
	apAccount, err := h.resolveAccount(ctx, "AP", "ap.invoice.ap")
	if err != nil {
		return err
	}
	gain, err := h.resolveAccount(ctx, "FX", "fx.realized.gain")
	if err != nil {
		return err
	}
	loss, err := h.resolveAccount(ctx, "FX", "fx.realized.loss")
	if err != nil {
		return err
	}
	lines := []journals.PostingLineInput{}
	zero := fx.MustDecimal("0")
	if difference.Cmp(zero) > 0 {
		amount := difference
		lines = append(lines, journals.PostingLineInput{AccountID: loss, DebitDecimal: amount}, journals.PostingLineInput{AccountID: apAccount, CreditDecimal: amount})
	} else {
		amount := zero.Sub(difference)
		lines = append(lines, journals.PostingLineInput{AccountID: apAccount, DebitDecimal: amount}, journals.PostingLineInput{AccountID: gain, CreditDecimal: amount})
	}
	key := fx.PaymentFXSourceKey("AP", payment.ID, allocation.InvoiceID)
	return h.postFXTx(ctx, tx, key, journals.PostingInput{CompanyID: whose.Company, BranchID: whose.Branch, Warehouse: whose.Warehouse, PeriodID: period.ID, Date: payment.PaidAt, SourceModule: "AP.PAYMENT.FX", SourceID: uuid.NewSHA1(uuid.Nil, []byte(key)), Memo: fmt.Sprintf("AP Payment FX %s", payment.Number), Lines: lines})
}
