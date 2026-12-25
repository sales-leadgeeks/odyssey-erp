//go:build integration

package main

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/journals"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/mappings"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/money"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/periods"
	"github.com/odyssey-erp/odyssey-erp/internal/ar"
	"github.com/odyssey-erp/odyssey-erp/internal/integration"
	"github.com/odyssey-erp/odyssey-erp/internal/pos"
	"github.com/odyssey-erp/odyssey-erp/internal/procurement"
)

// TestPostingsNameWhereItHappened: an automatic entry carries the warehouse and the branch of its document,
// only the branch where several warehouses of one share it, and none where it would be a guess. An invoice
// for receipts with and without a journal settles each of them.
func TestPostingsNameWhereItHappened(t *testing.T) {
	f := newHTTPSuiteFor(t, "full")
	hooks := integration.NewHooks(journals.NewService(journals.NewRepository(f.pool), nil, nil), periods.NewRepository(f.pool), mappings.NewRepository(f.pool))
	company, customer, supplier := f.company("A")
	user := f.user("clerk", company)
	north, south := f.warehouse(company, "N"), f.warehouse(company, "S")
	branch := f.id(`SELECT branch_id FROM warehouses WHERE id=$1`, north)
	annex := f.id(`INSERT INTO warehouses(branch_id,code,name) VALUES($1,$2,'Annex') RETURNING id`, branch, "NA"+f.suffix)
	foreign, _, _ := f.company("B")
	elsewhere := f.warehouse(foreign, "E")
	product := f.product(company, "P")
	now := time.Now().UTC()
	base := money.Must("100", 2)
	n := 0
	number := func() string { n++; return fmt.Sprintf("X%d-%s", n, f.suffix) }
	last := func(post func(ctx context.Context, tx pgx.Tx) error) string {
		t.Helper()
		require.NoError(t, pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error { return post(t.Context(), tx) }))
		return f.text(`SELECT STRING_AGG(DISTINCT COALESCE(dim_warehouse_id::text,'-')||' '||COALESCE(dim_branch_id::text,'-'),',') FROM journal_lines WHERE je_id=(SELECT MAX(id) FROM journal_entries WHERE company_id=$1)`, company)
	}
	place := func(warehouse any, branch any) string { return fmt.Sprintf("%v %v", warehouse, branch) }

	sales := f.id(`INSERT INTO sales_orders(doc_number,company_id,customer_id,order_date,status,created_by) VALUES($1,$2,$3,CURRENT_DATE,'CONFIRMED',$4) RETURNING id`, number(), company, customer, user)
	sold := func(warehouse int64) *ar.ARInvoice {
		delivery := f.id(`INSERT INTO delivery_orders(doc_number,company_id,sales_order_id,warehouse_id,customer_id,delivery_date,status,created_by) VALUES($1,$2,$3,$4,$5,CURRENT_DATE,'DELIVERED',$6) RETURNING id`, number(), company, sales, warehouse, customer, user)
		id := f.id(`INSERT INTO ar_invoices(number,customer_id,delivery_order_id,total,status,due_at) VALUES($1,$2,$3,100,'POSTED',NOW()) RETURNING id`, number(), customer, delivery)
		return &ar.ARInvoice{ID: id, Number: number(), Total: 100, BaseAmount: base, PostedAt: &now}
	}
	paid := func(invoices ...*ar.ARInvoice) func(context.Context, pgx.Tx) error {
		payment := f.id(`INSERT INTO ar_payments(number,ar_invoice_id,amount) VALUES($1,$2,100) RETURNING id`, number(), invoices[0].ID)
		for _, invoice := range invoices {
			f.exec(`INSERT INTO ar_payment_allocations(ar_payment_id,ar_invoice_id,amount) VALUES($1,$2,10)`, payment, invoice.ID)
		}
		return func(ctx context.Context, tx pgx.Tx) error {
			return hooks.CreateARPaymentJournalTx(ctx, tx, &ar.ARPayment{ID: payment, Amount: 100, BaseAmount: base, PaidAt: now})
		}
	}
	a, b, c, d := sold(north), sold(annex), sold(south), sold(elsewhere)
	require.Equal(t, place(north, branch), last(func(ctx context.Context, tx pgx.Tx) error { return hooks.CreateARPostingJournalTx(ctx, tx, a) }))
	require.Equal(t, place(north, branch), last(paid(a)))
	require.Equal(t, place("-", branch), last(paid(a, b)), "two warehouses of one branch")
	require.Equal(t, place("-", "-"), last(paid(a, c)), "two branches")
	require.Equal(t, place("-", "-"), last(func(ctx context.Context, tx pgx.Tx) error { return hooks.CreateARPostingJournalTx(ctx, tx, d) }), "never the branch of another company")
	require.Equal(t, place(north, branch), last(func(ctx context.Context, tx pgx.Tx) error { return hooks.ReverseARInvoiceJournalTx(ctx, tx, a, user) }), "taken back where it was")

	terminal := f.id(`INSERT INTO pos_terminals(company_id,code,name,warehouse_id) VALUES($1,'T','T',$2) RETURNING id`, company, south)
	session := f.id(`INSERT INTO pos_sessions(company_id,terminal_id,cashier_id) VALUES($1,$2,$3) RETURNING id`, company, terminal, user)
	ticket := f.id(`INSERT INTO pos_tickets(company_id,session_id,number,created_by) VALUES($1,$2,$3,$4) RETURNING id`, company, session, number(), user)
	require.Equal(t, place(south, f.id(`SELECT branch_id FROM warehouses WHERE id=$1`, south)), last(func(ctx context.Context, tx pgx.Tx) error {
		return hooks.HandlePOSSalePosted(ctx, tx, pos.SalePostedEvent{TicketID: ticket, Gross: 11, ActorID: user})
	}))

	// An order received in two parts: 3 of 10 before the receipts had journals, the rest after.
	order := f.id(`INSERT INTO pos(number,supplier_id,status,company_id) VALUES($1,$2,'APPROVED',$3) RETURNING id`, number(), supplier, company)
	var receipts [2]int64
	for i, qty := range []int{3, 7} {
		receipts[i] = f.id(`INSERT INTO grns(number,po_id,supplier_id,warehouse_id,status,company_id) VALUES($1,$2,$3,$4,'POSTED',$5) RETURNING id`, number(), order, supplier, []int64{north, annex}[i], company)
		f.exec(`INSERT INTO grn_lines(grn_id,product_id,qty,unit_cost) VALUES($1,$2,$3,10)`, receipts[i], product, qty)
	}
	require.Equal(t, place(annex, branch), last(func(ctx context.Context, tx pgx.Tx) error {
		return hooks.HandleGRNPosted(ctx, tx, procurement.GRNPostedEvent{ID: receipts[1], ReceivedAt: now, Lines: []procurement.GRNLineEvent{{ProductID: product, Qty: 7, UnitCost: 10}}})
	}))
	bill := f.id(`INSERT INTO ap_invoices(number,supplier_id,company_id,po_id,total,status) VALUES($1,$2,$3,$4,100.01,'POSTED') RETURNING id`, number(), supplier, company, order)
	require.Equal(t, place("-", branch), last(func(ctx context.Context, tx pgx.Tx) error {
		return hooks.HandleAPInvoicePosted(ctx, tx, procurement.APInvoicePostedEvent{ID: bill, POID: order, Total: 100.01, PostedAt: now})
	}))
	amounts := func(module, key string) string {
		return f.text(`SELECT COALESCE(SUM(l.debit-l.credit),0)::text FROM journal_lines l JOIN account_mappings m ON m.account_id=l.account_id AND m.module=$2 AND m.key=$3 WHERE l.je_id=(SELECT MAX(id) FROM journal_entries WHERE company_id=$1)`, company, module, key)
	}
	require.Equal(t, "70.01", amounts("GRN", "grn.grir"), "what the second receipt has booked")
	require.Equal(t, "30.00", amounts("AP", "ap.invoice.inventory"), "the first one went to no account")
}
