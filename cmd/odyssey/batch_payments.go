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
	recorded, err := b.recorded(ctx, p.CompanyID, p.Number)
	if err != nil || recorded {
		return err
	}
	var cash int64
	if err := b.pool.QueryRow(ctx, `SELECT COALESCE((SELECT gl_account_id FROM bank_accounts WHERE id=$1 AND company_id=$2),0)`, p.SourceBankAccountID, p.CompanyID).Scan(&cash); err != nil {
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
	if _, err = b.payables.RegisterAPPayment(ctx, input); err != nil {
		// Somebody else may have confirmed the batch at the same time.
		if recorded, readErr := b.recorded(ctx, p.CompanyID, p.Number); readErr == nil && recorded {
			return nil
		}
	}
	return err
}

func (b batchPayments) recorded(ctx context.Context, companyID int64, number string) (bool, error) {
	var found bool
	err := b.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM ap_payments WHERE number=$1 AND company_id=$2)`, number, companyID).Scan(&found)
	return found, err
}
