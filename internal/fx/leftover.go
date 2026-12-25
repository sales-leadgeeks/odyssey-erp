package fx

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// Queryer is a transaction, or what stands in for one.
type Queryer interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// Settler is a document that settles invoices. It is part of table names.
type Settler string

// The documents that settle invoices.
const (
	ARPayment    Settler = "ar_payment"
	ARCreditNote Settler = "ar_credit_note"
	APPayment    Settler = "ap_payment"
	APDebitNote  Settler = "ap_debit_note"
)

// TakeLeftover returns what a document takes off the control account on top of its amount at
// the rate of the invoice, in the currency of the company. Each payment and note is rounded
// by itself, so cents of the invoice may remain when nothing is owed any more; the one that
// settles it takes them, and its allocation remembers how much, for a reversal to give back.
// It is zero while something is still owed. The caller holds the lock on the invoice, and has
// stored the allocation.
func TakeLeftover(ctx context.Context, tx Queryer, by Settler, documentID, invoiceID int64) (Decimal, error) {
	return takeLeftover(ctx, tx, by, "{by}_id", documentID, invoiceID)
}

// TakeLeftoverRow is TakeLeftover for one allocation of a document that has others on the same invoice.
func TakeLeftoverRow(ctx context.Context, tx Queryer, by Settler, allocationID, invoiceID int64) (Decimal, error) {
	return takeLeftover(ctx, tx, by, "id", allocationID, invoiceID)
}

func takeLeftover(ctx context.Context, tx Queryer, by Settler, column string, id, invoiceID int64) (Decimal, error) {
	side, note := "ar", ARCreditNote
	if by == APPayment || by == APDebitNote {
		side, note = "ap", APDebitNote
	}
	var text string
	err := tx.QueryRow(ctx, strings.NewReplacer("{by}", string(by), "{side}", side, "{note}", string(note)).Replace(`UPDATE {by}_allocations t
		SET rounding=CASE WHEN i.base_amount IS NULL OR i.total<>p.amount+n.amount THEN 0 ELSE i.base_amount-p.base-n.base END
		FROM {side}_invoices i
		CROSS JOIN LATERAL (SELECT COALESCE(SUM(a.amount),0) amount,COALESCE(SUM(ROUND(a.amount*COALESCE(NULLIF(i.fx_rate,0),1),2)+a.rounding),0) base FROM {side}_payment_allocations a WHERE a.{side}_invoice_id=i.id) p
		CROSS JOIN LATERAL (SELECT COALESCE(SUM(a.amount),0) amount,COALESCE(SUM(ROUND(a.amount*i.base_amount/NULLIF(i.total,0),2)+a.rounding),0) base FROM {note}_allocations a WHERE a.{side}_invoice_id=i.id) n
		WHERE i.id=$1 AND t.{side}_invoice_id=i.id AND t.`+column+`=$2 RETURNING t.rounding::text`), invoiceID, id).Scan(&text)
	if errors.Is(err, pgx.ErrNoRows) {
		return Decimal{}, nil // nothing was allocated
	}
	if err != nil {
		return Decimal{}, fmt.Errorf("fx: leftover of invoice %d: %w", invoiceID, err)
	}
	return ParseDecimal(text)
}
