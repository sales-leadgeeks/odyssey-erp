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
// only the branch where several warehouses of one share it, and none where it would be a guess.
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
			f.exec(`INSERT INTO ar_payment_allocations(ar_payment_id,ar_invoice_id,amount) VALUES($1,$2,$3)`, payment, invoice.ID, 100/len(invoices))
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

	// What has no place, or is not known to have one, is not booked in that of the rest.
	service := f.id(`INSERT INTO ar_invoices(number,customer_id,total,status,due_at) VALUES($1,$2,100,'POSTED',NOW()) RETURNING id`, number(), customer)
	require.Equal(t, place("-", "-"), last(paid(a, &ar.ARInvoice{ID: service})), "with a service")
	onAccount := paid(a)
	f.exec(`UPDATE ar_payment_allocations SET amount=60 WHERE ar_payment_id=(SELECT MAX(id) FROM ar_payments)`)
	require.Equal(t, place("-", "-"), last(onAccount), "with money on account")
	billed := func(wanted ...any) *ar.ARInvoice {
		order := f.id(`INSERT INTO sales_orders(doc_number,company_id,customer_id,order_date,status,created_by) VALUES($1,$2,$3,CURRENT_DATE,'CONFIRMED',$4) RETURNING id`, number(), company, customer, user)
		for i, warehouse := range wanted {
			f.exec(`INSERT INTO sales_order_lines(sales_order_id,product_id,quantity,uom,unit_price,line_total,line_order,fulfillment_warehouse_id) VALUES($1,$2,1,'PCS',1,1,$3,$4)`, order, product, i+1, warehouse)
		}
		id := f.id(`INSERT INTO ar_invoices(number,customer_id,so_id,total,status,due_at) VALUES($1,$2,$3,100,'POSTED',NOW()) RETURNING id`, number(), customer, order)
		return &ar.ARInvoice{ID: id, Number: number(), Total: 100, BaseAmount: base, PostedAt: &now}
	}
	bills := func(invoice *ar.ARInvoice) string {
		return last(func(ctx context.Context, tx pgx.Tx) error { return hooks.CreateARPostingJournalTx(ctx, tx, invoice) })
	}
	require.Equal(t, place(north, branch), bills(billed(north, north)), "where the order wants it")
	require.Equal(t, place("-", "-"), bills(billed(north, nil)), "one line does not say")
	moved := billed(north)
	f.exec(`INSERT INTO delivery_orders(doc_number,company_id,sales_order_id,warehouse_id,customer_id,delivery_date,status,created_by) SELECT $1,$2,so_id,$3,customer_id,CURRENT_DATE,'DELIVERED',$4 FROM ar_invoices WHERE id=$5`, number(), company, south, user, moved.ID)
	require.Equal(t, place(south, f.id(`SELECT branch_id FROM warehouses WHERE id=$1`, south)), bills(moved), "where the goods left")

	bought := func(warehouse any) int64 {
		order := f.id(`INSERT INTO pos(number,supplier_id,status,company_id,expected_warehouse_id) VALUES($1,$2,'APPROVED',$3,$4) RETURNING id`, number(), supplier, company, warehouse)
		return f.id(`INSERT INTO ap_invoices(number,supplier_id,company_id,po_id,total,status) VALUES($1,$2,$3,$4,100,'POSTED') RETURNING id`, number(), supplier, company, order)
	}
	pays := func(invoices ...int64) string {
		payment := f.id(`INSERT INTO ap_payments(number,ap_invoice_id,supplier_id,amount) VALUES($1,$2,$3,100) RETURNING id`, number(), invoices[0], supplier)
		for _, invoice := range invoices {
			f.exec(`INSERT INTO ap_payment_allocations(ap_payment_id,ap_invoice_id,amount) VALUES($1,$2,$3)`, payment, invoice, 100/len(invoices))
		}
		return last(func(ctx context.Context, tx pgx.Tx) error {
			return hooks.HandleAPPaymentPosted(ctx, tx, procurement.APPaymentPostedEvent{ID: payment, BaseAmount: 100, PaidAt: now})
		})
	}
	stocked := bought(north)
	require.Equal(t, place(north, branch), pays(stocked))
	require.Equal(t, place("-", "-"), pays(stocked, bought(nil)), "with a service of a supplier")

	terminal := f.id(`INSERT INTO pos_terminals(company_id,code,name,warehouse_id) VALUES($1,'T','T',$2) RETURNING id`, company, south)
	session := f.id(`INSERT INTO pos_sessions(company_id,terminal_id,cashier_id) VALUES($1,$2,$3) RETURNING id`, company, terminal, user)
	ticket := f.id(`INSERT INTO pos_tickets(company_id,session_id,number,created_by) VALUES($1,$2,$3,$4) RETURNING id`, company, session, number(), user)
	require.Equal(t, place(south, f.id(`SELECT branch_id FROM warehouses WHERE id=$1`, south)), last(func(ctx context.Context, tx pgx.Tx) error {
		_, err := hooks.HandlePOSSalePosted(ctx, tx, pos.SalePostedEvent{TicketID: ticket, Gross: 11, ActorID: user})
		return err
	}))
}

// TestInvoicesSettleWhatIsLeft: receipts of the release before stand in no journal, so their invoice has to take
// them into stock. Of an order with both kinds, each invoice takes what the others have left, and a
// debit note gives back what its invoice took, whatever has arrived since.
func TestInvoicesSettleWhatIsLeft(t *testing.T) {
	f := newHTTPSuiteFor(t, "full")
	hooks := integration.NewHooks(journals.NewService(journals.NewRepository(f.pool), nil, nil), periods.NewRepository(f.pool), mappings.NewRepository(f.pool))
	company, _, supplier := f.company("A")
	user, north := f.user("clerk", company), f.warehouse(company, "N")
	branch := f.id(`SELECT branch_id FROM warehouses WHERE id=$1`, north)
	annex := f.id(`INSERT INTO warehouses(branch_id,code,name) VALUES($1,$2,'Annex') RETURNING id`, branch, "NA"+f.suffix)
	product := f.product(company, "P")
	now := time.Now().UTC()
	n := 0
	number := func() string { n++; return fmt.Sprintf("Y%d-%s", n, f.suffix) }
	post := func(post func(ctx context.Context, tx pgx.Tx) error) {
		t.Helper()
		require.NoError(t, pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error { return post(t.Context(), tx) }))
	}
	order := func() int64 {
		return f.id(`INSERT INTO pos(number,supplier_id,status,company_id) VALUES($1,$2,'APPROVED',$3) RETURNING id`, number(), supplier, company)
	}
	receive := func(order int64, qty int, journal bool) {
		t.Helper()
		id := f.id(`INSERT INTO grns(number,po_id,supplier_id,warehouse_id,status,company_id) VALUES($1,$2,$3,$4,'POSTED',$5) RETURNING id`, number(), order, supplier, map[bool]int64{true: annex, false: north}[journal], company)
		f.exec(`INSERT INTO grn_lines(grn_id,product_id,qty,unit_cost) VALUES($1,$2,$3,10)`, id, product, qty)
		if journal {
			post(func(ctx context.Context, tx pgx.Tx) error {
				return hooks.HandleGRNPosted(ctx, tx, procurement.GRNPostedEvent{ID: id, ReceivedAt: now, Lines: []procurement.GRNLineEvent{{ProductID: product, Qty: float64(qty), UnitCost: 10}}})
			})
		}
	}
	invoice := func(order int64, total float64) int64 {
		t.Helper()
		id := f.id(`INSERT INTO ap_invoices(number,supplier_id,company_id,po_id,total,status) VALUES($1,$2,$3,$4,$5,'POSTED') RETURNING id`, number(), supplier, company, order, total)
		post(func(ctx context.Context, tx pgx.Tx) error {
			return hooks.HandleAPInvoicePosted(ctx, tx, procurement.APInvoicePostedEvent{ID: id, POID: order, Total: total, PostedAt: now})
		})
		return id
	}
	credit := func(order, invoice int64, total float64) {
		t.Helper()
		id := f.id(`INSERT INTO ap_debit_notes(number,supplier_id,ap_invoice_id,total,status,created_by) VALUES($1,$2,$3,$4,'POSTED',$5) RETURNING id`, number(), supplier, invoice, total, user)
		post(func(ctx context.Context, tx pgx.Tx) error {
			return hooks.HandleDebitNotePosted(ctx, tx, procurement.DebitNotePostedEvent{ID: id, APInvoiceID: invoice, POID: order, BaseAmount: total, PostedAt: now})
		})
	}
	// What the last entry did to goods received and not invoiced, and to stock.
	did := func() string {
		at := func(keys ...string) string {
			return f.text(`SELECT COALESCE(SUM(l.debit-l.credit),0)::float8::text FROM journal_lines l WHERE l.je_id=(SELECT MAX(id) FROM journal_entries WHERE company_id=$1) AND l.account_id IN (SELECT account_id FROM account_mappings WHERE key=ANY($2))`, company, keys)
		}
		return at("grn.grir") + " " + at("ap.invoice.inventory", "ap.debit_note.inventory")
	}

	both := order()
	receive(both, 3, false)
	receive(both, 7, true)
	bill := invoice(both, 100.01)
	require.Equal(t, "70.01 30", did())
	require.Equal(t, fmt.Sprintf("- %d", branch), f.text(`SELECT STRING_AGG(DISTINCT COALESCE(dim_warehouse_id::text,'-')||' '||dim_branch_id,',') FROM journal_lines WHERE je_id=(SELECT MAX(id) FROM journal_entries WHERE company_id=$1)`, company), "two warehouses of one branch")
	receive(both, 10, true)
	credit(both, bill, 100.01)
	require.Equal(t, "-70.01 -30", did(), "as the invoice was")

	upgraded := order()
	receive(upgraded, 3, false)
	first := invoice(upgraded, 30)
	require.Equal(t, "0 30", did())
	receive(upgraded, 7, true)
	invoice(upgraded, 70)
	require.Equal(t, "70 0", did(), "the first invoice has taken the first receipt")
	credit(upgraded, first, 30)
	require.Equal(t, "0 -30", did())

	later := order()
	receive(later, 7, true)
	invoice(later, 70)
	receive(later, 3, false)
	invoice(later, 30)
	require.Equal(t, "0 30", did())

	credited := order()
	receive(credited, 3, false)
	receive(credited, 7, true)
	invoice(credited, 30)
	require.Equal(t, "21 9", did())
	wrong := invoice(credited, 70)
	require.Equal(t, "49 21", did())
	credit(credited, wrong, 70)
	invoice(credited, 70)
	require.Equal(t, "49 21", did(), "what was credited is there to be billed again")

	halves := order()
	receive(halves, 5, false)
	receive(halves, 5, true)
	invoice(halves, 40)
	require.Equal(t, "20 20", did())
	invoice(halves, 60)
	require.Equal(t, "30 30", did())
	invoice(halves, 10)
	require.Equal(t, "5 5", did(), "more than was received")
}
