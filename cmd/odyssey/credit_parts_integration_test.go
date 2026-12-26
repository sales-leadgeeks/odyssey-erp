//go:build integration

package main

import (
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/ar"
)

// TestThePartsOfAReturnComeToTheInvoice: goods that come back one by one are credited in cents, and the last of them
// takes what is left of the line, not a cent more or less.
func TestThePartsOfAReturnComeToTheInvoice(t *testing.T) {
	f := newHTTPSuite(t)
	company, customer, _ := f.company("A")
	product := f.product(company, "Bolt")
	user := f.user("clerk", company)
	repository := ar.NewRepository(f.pool)
	for i, tt := range []struct {
		quantity             int
		price, discount, tax float64
	}{{2, 12350, 5, 11}, {3, 1000, 3.33, 0}, {3, 1000, 3.37, 0}, {7, 33.33, 0, 12}} {
		invoice, err := repository.CreateARInvoice(t.Context(), ar.CreateARInvoiceInput{Number: fmt.Sprint("CP", i, f.suffix), CustomerID: customer, Currency: "IDR", Total: 1, DueDate: time.Now(), CreatedBy: user,
			Lines: []ar.CreateARInvoiceLineInput{{ProductID: product, Quantity: float64(tt.quantity), UnitPrice: tt.price, DiscountPct: tt.discount, TaxPct: tt.tax}}})
		require.NoError(t, err)
		line := f.id(`SELECT id FROM ar_invoice_lines WHERE ar_invoice_id=$1`, invoice.ID)
		credit := func(quantity float64) *ar.ARCreditNote {
			note, err := repository.CreateARCreditNote(t.Context(), ar.CreateARCreditNoteInput{Number: fmt.Sprint("CP", i, f.suffix, time.Now().UnixNano()), CustomerID: customer, ARInvoiceID: invoice.ID, Currency: "IDR", CreatedBy: user,
				Lines: []ar.CreateARCreditNoteLineInput{{ARInvoiceLineID: line, ProductID: product, Quantity: quantity, UnitPrice: tt.price, DiscountPct: tt.discount, TaxPct: tt.tax}}})
			require.NoError(t, err)
			return note
		}
		// One that was voided takes nothing.
		f.exec(`UPDATE ar_credit_notes SET status='VOID' WHERE id=$1`, credit(1).ID)
		for range tt.quantity {
			credit(1)
		}
		require.Equal(t, "0.00 0.00", f.text(`SELECT (l.subtotal-SUM(c.subtotal))::numeric(15,2)||' '||(l.tax_amount-SUM(c.tax_amount))::numeric(15,2) FROM ar_invoice_lines l JOIN ar_credit_note_lines c ON c.ar_invoice_line_id=l.id
			JOIN ar_credit_notes n ON n.id=c.ar_credit_note_id AND n.status<>'VOID' WHERE l.id=$1 GROUP BY l.id`, line), "%+v", tt)
		require.Zero(t, f.id(`SELECT COUNT(*) FROM ar_credit_note_lines c WHERE c.ar_invoice_line_id=$1 AND (c.subtotal<>ROUND(c.subtotal,2) OR c.tax_amount<>ROUND(c.tax_amount,2))`, line), "in cents")
	}
}

// TestAMarkIsForOneAction: the Idempotency-Key of a program counts for one action of one person, and what books several
// things in one request does not stop at the first.
func TestAMarkIsForOneAction(t *testing.T) {
	f := newHTTPSuite(t)
	company, customer, _ := f.company("A")
	warehouse, second := f.warehouse(company, "W"), f.warehouse(company, "V")
	product := f.product(company, "Bolt")
	f.exec(`INSERT INTO inventory_balances(warehouse_id,product_id,qty,avg_cost) VALUES($1,$2,10,1)`, warehouse, product)
	invoice := f.id(`INSERT INTO ar_invoices(number,customer_id,currency,total,subtotal,status,due_at,posted_at) VALUES($1,$2,'IDR',100,100,'POSTED',NOW(),NOW()) RETURNING id`, "M"+f.suffix, customer)
	_, c := f.everything("clerk", company)
	key := http.Header{"Idempotency-Key": {"a program's key that is a good deal longer than one hundred characters, as some of them put a whole address and a moment into it"}}
	pay := url.Values{"ar_invoice_id": {fmt.Sprint(invoice)}, "amount": {"30"}, "method": {"TRANSFER"}, "paid_at": {time.Now().Format(time.DateOnly)}}
	move := url.Values{"product_id": {fmt.Sprint(product)}, "qty": {"4"}, "src_warehouse": {fmt.Sprint(warehouse)}, "dst_warehouse": {fmt.Sprint(second)}}
	for range 2 {
		require.Equal(t, http.StatusSeeOther, c.do(http.MethodPost, "/finance/ar/payments", pay, key).Code)
		require.Equal(t, http.StatusSeeOther, c.do(http.MethodPost, "/inventory/transfers", move, key).Code)
	}
	require.EqualValues(t, 30, f.id(`SELECT SUM(amount)::bigint FROM ar_payments WHERE ar_invoice_id=$1`, invoice))
	require.EqualValues(t, 4, f.id(`SELECT qty::bigint FROM inventory_balances WHERE warehouse_id=$1 AND product_id=$2`, second, product))
}
