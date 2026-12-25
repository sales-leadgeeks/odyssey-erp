package main

import (
	"context"
	"strconv"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/ap"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/treasury"
)

// batchPayments records in payables what the bank paid of a payment batch.
type batchPayments struct {
	pool     *pgxpool.Pool
	payables *ap.Service
}

// RecordBatchPayment implements treasury.APService. The money leaves the ledger account of the
// bank account that the batch was paid from.
func (b batchPayments) RecordBatchPayment(ctx context.Context, p treasury.SupplierPayment) error {
	var recorded bool
	var cash int64
	if err := b.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM ap_payments WHERE number=$1),COALESCE((SELECT gl_account_id FROM bank_accounts WHERE id=$2 AND company_id=$3),0)`, p.Number, p.SourceBankAccountID, p.CompanyID).Scan(&recorded, &cash); err != nil || recorded {
		return err
	}
	input := ap.CreateAPPaymentInput{CompanyID: p.CompanyID, SupplierID: p.SupplierID, CreatedBy: p.ActorID, Number: p.Number, Currency: p.Currency, PaidAt: p.PaidAt, Method: "TRANSFER", Note: "Batch " + p.Reference, BatchID: p.BatchID, CashAccountID: cash}
	for _, item := range p.Items {
		amount, err := strconv.ParseFloat(item.Amount.String(), 64)
		if err != nil {
			return err
		}
		input.Amount += amount
		input.Allocations = append(input.Allocations, ap.PaymentAllocationInput{APInvoiceID: *item.APInvoiceID, Amount: amount})
	}
	_, err := b.payables.RegisterAPPayment(ctx, input)
	return err
}
