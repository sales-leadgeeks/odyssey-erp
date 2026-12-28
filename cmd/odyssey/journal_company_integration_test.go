//go:build integration

package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/journals"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/mappings"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/money"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/periods"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/revaluation"
	accountingshared "github.com/odyssey-erp/odyssey-erp/internal/accounting/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/ap"
	"github.com/odyssey-erp/odyssey-erp/internal/ar"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/integration"
	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"github.com/odyssey-erp/odyssey-erp/internal/pos"
	"github.com/odyssey-erp/odyssey-erp/internal/procurement"
)

// TestEveryDocumentLeadsToItsCompany posts one document of every kind for two companies
// through the hooks that the application uses, and then lets migration 000176 find the
// companies again, as for the entries of an earlier release.
func TestEveryDocumentLeadsToItsCompany(t *testing.T) {
	f := newHTTPSuiteFor(t, "full")
	service := journals.NewService(journals.NewRepository(f.pool), nil, nil)
	hooks := integration.NewHooks(service, periods.NewRepository(f.pool), mappings.NewRepository(f.pool))
	account := func(name string) int64 {
		return f.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Suite','ASSET') RETURNING id`, name+f.suffix[8:])
	}
	debit, credit := account("JD"), account("JC")
	// The other suites of this package use the mapping of the seed.
	kept := "kept_mappings_" + f.suffix
	f.exec(`CREATE TABLE ` + kept + ` AS SELECT * FROM account_mappings`)
	t.Cleanup(func() {
		_, err := f.pool.Exec(context.Background(), `DELETE FROM account_mappings; INSERT INTO account_mappings SELECT * FROM `+kept+`; DROP TABLE `+kept)
		require.NoError(t, err)
	})
	f.exec(`DELETE FROM account_mappings`)
	for _, m := range [][2]string{
		{"AR", "ar.invoice.ar"}, {"AR", "ar.invoice.revenue"}, {"AR", "ar.payment.cash"}, {"AR", "ar.payment.ar"}, {"AR", "ar.return.cogs"},
		{"AP", "ap.invoice.expense"}, {"AP", "ap.invoice.ap"}, {"AP", "ap.payment.ap"}, {"AP", "ap.payment.cash"}, {"AP", "ap.debit_note.ap"}, {"AP", "ap.debit_note.expense"},
		{"GRN", "grn.inventory"}, {"GRN", "grn.grir"}, {"GRN", "grn.variance"}, {"POS", "pos.cash"}, {"POS", "pos.sales"}, {"POS", "pos.difference"},
		{"INVENTORY", "inventory.adjustment.inventory"}, {"INVENTORY", "inventory.adjustment.gain"}, {"INVENTORY", "inventory.adjustment.loss"}, {"INVENTORY", "inventory.maintenance.expense"}, {"INVENTORY", "manufacturing.wip.inventory"}, {"INVENTORY", "manufacturing.finished_goods.inventory"},
		{"INVENTORY", "manufacturing.work.absorbed"}, {"INVENTORY", "manufacturing.variance"},
		{"FX", "fx.realized.gain"}, {"FX", "fx.realized.loss"}, {"FX", "fx.revaluation.gain"}, {"FX", "fx.revaluation.loss"},
	} {
		target := debit
		if strings.HasSuffix(m[1], ".revenue") || strings.HasSuffix(m[1], ".ap") || strings.HasSuffix(m[1], ".loss") || strings.HasSuffix(m[1], "wip.inventory") {
			target = credit
		}
		f.exec(`INSERT INTO account_mappings(module,key,account_id) VALUES($1,$2,$3)`, m[0], m[1], target)
	}
	now := time.Now().UTC()
	day := now.Format(time.DateOnly)
	period := f.id(`SELECT id FROM periods WHERE CURRENT_DATE BETWEEN start_date AND end_date`)
	first := f.id(`SELECT COALESCE(MAX(id),0) FROM journal_entries`)
	base := money.Must("100", 2)
	rate := func(v string) fx.Decimal { return fx.MustDecimal(v) }
	posted := func() string {
		return f.text(`SELECT STRING_AGG(e.id||'='||COALESCE(e.company_id::text,'-')||'/'||(SELECT STRING_AGG(DISTINCT COALESCE(l.dim_company_id::text,'-'),',') FROM journal_lines l WHERE l.je_id=e.id),' ' ORDER BY e.id) FROM journal_entries e WHERE e.id>$1`, first)
	}
	for i, name := range []string{"A", "B"} {
		company, customer, _ := f.company(name)
		user := f.user("poster"+name, company)
		// Suppliers and products can be shared, so they do not decide.
		supplier := f.id(`INSERT INTO suppliers(code,name) VALUES($1,$1) RETURNING id`, "SH"+name+f.suffix)
		warehouse, product := f.warehouse(company, "J"+name), f.product(company, "J"+name)
		number := name + f.suffix
		before := f.id(`SELECT MAX(id) FROM journal_entries`)
		tx := func(post func(ctx context.Context, tx pgx.Tx) error) {
			t.Helper()
			require.NoError(t, pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error { return post(t.Context(), tx) }))
		}

		invoice := f.id(`INSERT INTO ar_invoices(number,customer_id,total,status,due_at,fx_rate) VALUES($1,$2,100,'POSTED',$3::date,2) RETURNING id`, "I"+number, customer, day)
		payment := f.id(`INSERT INTO ar_payments(number,ar_invoice_id,amount) VALUES($1,$2,100) RETURNING id`, "P"+number, invoice)
		f.exec(`INSERT INTO ar_payment_allocations(ar_payment_id,ar_invoice_id,amount) VALUES($1,$2,100)`, payment, invoice)
		note := f.id(`INSERT INTO ar_credit_notes(number,customer_id,ar_invoice_id,created_by) VALUES($1,$2,$3,$4) RETURNING id`, "N"+number, customer, invoice, user)
		receivable := &ar.ARInvoice{ID: invoice, Number: "I" + number, Total: 100, BaseAmount: base, FXRate: rate("2"), PostedAt: &now}
		tx(func(ctx context.Context, tx pgx.Tx) error { return hooks.CreateARPostingJournalTx(ctx, tx, receivable) })
		tx(func(ctx context.Context, tx pgx.Tx) error {
			return hooks.CreateARPaymentJournalTx(ctx, tx, &ar.ARPayment{ID: payment, Amount: 100, BaseAmount: base, PaidAt: now})
		})
		tx(func(ctx context.Context, tx pgx.Tx) error {
			return hooks.CreateARRealizedFXJournalTx(ctx, tx, &ar.ARPayment{ID: payment, FXRate: rate("3"), PaidAt: now}, receivable, ar.ARAllocationValuation{InvoiceID: invoice, OriginalAmount: base})
		})
		tx(func(ctx context.Context, tx pgx.Tx) error {
			return hooks.CreateARCreditNoteJournalTx(ctx, tx, &ar.ARCreditNote{ID: note, Total: 10, PostedAt: &now}, receivable)
		})
		tx(func(ctx context.Context, tx pgx.Tx) error {
			return hooks.PostRevaluationTx(ctx, tx, revaluation.Posting{CompanyID: company, RunID: 1<<40 + company, Receivables: rate("5"), Gain: rate("5"), Banks: []revaluation.AccountDifference{{Account: debit, Difference: rate("5")}}, Day: now, ActorID: user})
		})
		tx(func(ctx context.Context, tx pgx.Tx) error {
			return hooks.ReverseARInvoiceJournalTx(ctx, tx, receivable, user)
		})

		bill := f.id(`INSERT INTO ap_invoices(number,supplier_id,company_id,total,status,fx_rate) VALUES($1,$2,$3,100,'POSTED',2) RETURNING id`, "B"+number, supplier, company)
		paid := f.id(`INSERT INTO ap_payments(number,supplier_id,amount,company_id) VALUES($1,$2,100,$3) RETURNING id`, "Q"+number, supplier, company)
		f.exec(`INSERT INTO ap_payment_allocations(ap_payment_id,ap_invoice_id,amount) VALUES($1,$2,100)`, paid, bill)
		debitNote := f.id(`INSERT INTO ap_debit_notes(number,supplier_id,ap_invoice_id,created_by) VALUES($1,$2,$3,$4) RETURNING id`, "D"+number, supplier, bill, user)
		receipt := f.id(`INSERT INTO grns(number,supplier_id,warehouse_id,status) VALUES($1,$2,$3,'POSTED') RETURNING id`, "G"+number, supplier, warehouse)
		tx(func(ctx context.Context, tx pgx.Tx) error {
			return hooks.PostClearingTx(ctx, tx, 1<<40+company, receipt, "G"+number, "5", now, user)
		})
		tx(func(ctx context.Context, tx pgx.Tx) error {
			return hooks.HandleAPInvoicePosted(ctx, tx, procurement.APInvoicePostedEvent{ID: bill, Total: 100, PostedAt: now})
		})
		tx(func(ctx context.Context, tx pgx.Tx) error {
			return hooks.HandleAPPaymentPosted(ctx, tx, procurement.APPaymentPostedEvent{ID: paid, BaseAmount: 100, PaidAt: now})
		})
		for side, refund := range map[string]int64{
			"ar": f.id(`INSERT INTO ar_payments(number,ar_invoice_id,amount,refunds_id) VALUES($1,$2,-5,$3) RETURNING id`, "K"+number, invoice, payment),
			"ap": f.id(`INSERT INTO ap_payments(number,ap_invoice_id,amount,refunds_id) VALUES($1,$2,-5,$3) RETURNING id`, "K"+number, bill, paid),
		} {
			tx(func(ctx context.Context, tx pgx.Tx) error {
				return hooks.PostRefundTx(ctx, tx, side, refund, number, fx.MustDecimal("5"), fx.MustDecimal("5"), now, user)
			})
		}
		tx(func(ctx context.Context, tx pgx.Tx) error {
			return hooks.CreateAPRealizedFXJournalTx(ctx, tx, &ap.APPayment{ID: paid, FXRate: rate("3"), PaidAt: now}, &ap.APInvoice{ID: bill, FXRate: rate("2")}, ap.APAllocationValuation{InvoiceID: bill, OriginalAmount: base})
		})
		tx(func(ctx context.Context, tx pgx.Tx) error {
			return hooks.HandleDebitNotePosted(ctx, tx, procurement.DebitNotePostedEvent{ID: debitNote, BaseAmount: 10, PostedAt: now})
		})
		tx(func(ctx context.Context, tx pgx.Tx) error {
			return hooks.HandleGRNPosted(ctx, tx, procurement.GRNPostedEvent{ID: receipt, ReceivedAt: now, Lines: []procurement.GRNLineEvent{{ProductID: product, Qty: 2, UnitCost: 5}}})
		})

		terminal := f.id(`INSERT INTO pos_terminals(company_id,code,name) VALUES($1,'T','T') RETURNING id`, company)
		session := f.id(`INSERT INTO pos_sessions(company_id,terminal_id,cashier_id) VALUES($1,$2,$3) RETURNING id`, company, terminal, user)
		ticket := f.id(`INSERT INTO pos_tickets(company_id,session_id,number,created_by) VALUES($1,$2,$3,$4) RETURNING id`, company, session, "T"+number, user)
		tx(func(ctx context.Context, tx pgx.Tx) error {
			_, err := hooks.HandlePOSSalePosted(ctx, tx, pos.SalePostedEvent{TicketID: ticket, Gross: 11, ActorID: user})
			return err
		})
		tx(func(ctx context.Context, tx pgx.Tx) error {
			return hooks.HandlePOSRefunded(ctx, tx, pos.RefundPostedEvent{TicketID: ticket, RefundID: ticket, Gross: 1, ActorID: user, Money: []pos.Money{{Method: "CASH", Amount: 1}}})
		})
		tx(func(ctx context.Context, tx pgx.Tx) error {
			return hooks.HandleDrawerAccepted(ctx, tx, pos.DrawerPostedEvent{SessionID: session, Difference: -1, Day: time.Now(), ActorID: user})
		})

		order := f.id(`INSERT INTO mrp_work_orders(company_id,number,product_id,planned_qty,created_by) VALUES($1,$2,$3,1,$4) RETURNING id`, company, "W"+number, product, user)
		movement := f.id(`INSERT INTO mrp_material_movements(company_id,work_order_id,product_id,source_warehouse_id,destination_warehouse_id,quantity,movement_type,idempotency_key,created_by) VALUES($1,$2,$3,$4,$5,1,'ISSUE',$6,$7) RETURNING id`, company, order, product, warehouse, f.warehouse(company, "K"+name), "M"+number, user)
		event := f.id(`INSERT INTO mrp_production_events(company_id,work_order_id,event_type,idempotency_key,quantity,created_by) VALUES($1,$2,'COMPLETE',$3,1,$4) RETURNING id`, company, order, "E"+number, user)
		tx(func(ctx context.Context, tx pgx.Tx) error { return hooks.PostMaterialToWIP(ctx, tx, movement, user, 7) })
		tx(func(ctx context.Context, tx pgx.Tx) error { return hooks.PostWIPUsedUp(ctx, tx, movement, user, 7) })
		tx(func(ctx context.Context, tx pgx.Tx) error {
			return hooks.PostWIPToFinishedGoods(ctx, tx, event, user, 7)
		})
		center := f.id(`INSERT INTO mrp_work_centers(company_id,code,name,capacity_hours_per_day,created_by) VALUES($1,'c','c',8,$2) RETURNING id`, company, user)
		step := f.id(`INSERT INTO mrp_work_order_operations(company_id,work_order_id,work_center_id,sequence,code,name) VALUES($1,$2,$3,1,'s','s') RETURNING id`, company, order, center)
		report := f.id(`INSERT INTO mrp_operation_reports(company_id,work_order_id,operation_id,setup_minutes,run_minutes,good_quantity,scrap_quantity,finished,reported_by) VALUES($1,$2,$3,0,1,0,0,FALSE,$4) RETURNING id`, company, order, step, user)
		work := f.id(`INSERT INTO mrp_work_order_costs(company_id,work_order_id,operation_id,report_id,amount,created_by) VALUES($1,$2,$3,$4,7,$5) RETURNING id`, company, order, step, report, user)
		tx(func(ctx context.Context, tx pgx.Tx) error {
			return hooks.PostWorkToWIP(ctx, tx, work, user, 7, false)
		})
		tx(func(ctx context.Context, tx pgx.Tx) error {
			return hooks.PostProductionVariance(ctx, tx, order, user, 7)
		})

		// Movements of stock: a count, goods sent back to a supplier, and goods that came
		// back from a customer.
		sales := f.id(`INSERT INTO sales_orders(doc_number,company_id,customer_id,order_date,status,created_by) VALUES($1,$2,$3,$4::date,'CONFIRMED',$5) RETURNING id`, "O"+number, company, customer, day, user)
		delivery := f.id(`INSERT INTO delivery_orders(doc_number,company_id,sales_order_id,warehouse_id,customer_id,delivery_date,status,created_by) VALUES($1,$2,$3,$4,$5,$6::date,'DELIVERED',$7) RETURNING id`, "V"+number, company, sales, warehouse, customer, day, user)
		back := f.id(`INSERT INTO return_delivery_orders(number,company_id,customer_id,original_delivery_order_id,warehouse_id,return_date,created_by) VALUES($1,$2,$3,$4,$5,$6::date,$7) RETURNING id`, "R"+number, company, customer, delivery, warehouse, day, user)
		for _, move := range []struct{ code, module, ref string }{
			{"ADJ-" + number, "ADJUSTMENT", ""}, {"RTN-" + number, "PURCHASE_RETURN", ""}, {"CMMS-" + number, "MAINTENANCE", ""}, {fmt.Sprintf("RDO-R%s-C-%d", number, back), "RETURN_DELIVERY", fmt.Sprint(back)},
		} {
			stock := f.id(`INSERT INTO inventory_tx(code,tx_type,warehouse_id,ref_module) VALUES($1,'ADJUST',$2,$3) RETURNING id`, move.code, warehouse, move.module)
			f.exec(`INSERT INTO inventory_tx_lines(tx_id,product_id,qty) VALUES($1,$2,1)`, stock, product)
			tx(func(ctx context.Context, tx pgx.Tx) error {
				return hooks.HandleInventoryAdjustmentPosted(ctx, tx, inventory.AdjustmentPostedEvent{Code: move.code, WarehouseID: warehouse, ProductID: product, Qty: 1, UnitCost: 9, PostedAt: now, RefModule: move.module, RefID: move.ref, ActorID: user})
			})
		}
		kinds := f.text(`SELECT STRING_AGG(source_module,',' ORDER BY source_module COLLATE "C") FROM journal_entries WHERE id>$1`, before)
		require.Equal(t, strings.Join(modulesOfHooks(t), ","), kinds, "every kind of journal that the hooks can post, once")
		require.Zero(t, f.id(`SELECT COUNT(*) FROM journal_entries e WHERE e.id>$1 AND (e.company_id IS DISTINCT FROM $2 OR EXISTS (SELECT 1 FROM journal_lines l WHERE l.je_id=e.id AND l.dim_company_id IS DISTINCT FROM $2))`, before, company), "company %d", i)
	}

	want := posted()
	// What the migration finds companies for. Refunds, revaluations, spare parts, what the till posts besides its sales, and the work in production are younger, and always had one.
	const old = `source_module NOT IN ('MAINTENANCE.SPARE_PART','AR.REFUND','PROCUREMENT.AP_REFUND','POS.REFUND','POS.DRAWER','FX.REVALUATION','FX.REVALUATION.BACK','FX.REVALUATION.BANK','PROCUREMENT.GRIR_CLEARING','MRP.WORK','MRP.VARIANCE')`
	f.exec(`UPDATE journal_lines SET dim_company_id=NULL WHERE je_id IN (SELECT id FROM journal_entries WHERE id>$1 AND `+old+`)`, first)
	f.exec(`UPDATE journal_entries SET company_id=NULL WHERE id>$1 AND `+old, first)
	// Nobody can tell whose this one is.
	lost := f.id(`INSERT INTO journal_entries(period_id,date,source_module,source_id,memo) VALUES($1,CURRENT_DATE,'AR.INVOICE',gen_random_uuid(),'x') RETURNING id`, period)
	f.exec(`INSERT INTO journal_lines(je_id,account_id,debit,credit) VALUES($1,$2,1,0),($1,$3,0,1)`, lost, debit, credit)
	for range 2 {
		f.findCompanies()
		require.Equal(t, fmt.Sprintf("%s %d=-/-", want, lost), posted())
	}
}

// findCompanies runs the statements of migration 000176 again, without the indexes.
func (f *httpSuite) findCompanies() {
	f.t.Helper()
	migration, err := os.ReadFile("../../migrations/000176_journal_company_backfill.up.sql")
	require.NoError(f.t, err)
	backfill, _, found := strings.Cut(string(migration), "CREATE INDEX")
	require.True(f.t, found)
	_, err = f.pool.Exec(f.t.Context(), backfill)
	require.NoError(f.t, err)
}

// TestOldJournalsGetTheirCompany: what earlier releases wrote and the hooks no longer do,
// and what must not be guessed.
func TestOldJournalsGetTheirCompany(t *testing.T) {
	f := newHTTPSuiteFor(t, "full")
	first, _, _ := f.company("A")
	second, _, _ := f.company("B")
	user := f.user("poster", second)
	account := func(name string, company any) int64 {
		return f.id(`INSERT INTO accounts(code,name,type,company_id) VALUES($1,'Suite','ASSET',$2) RETURNING id`, name+f.suffix[8:], company)
	}
	shared, ofFirst, ofSecond := account("O1", nil), account("O2", first), account("O3", second)
	department := f.id(`INSERT INTO departments(company_id,code,name) VALUES($1,$2,'Suite') RETURNING id`, second, "O"+f.suffix)
	period := f.id(`SELECT id FROM periods WHERE CURRENT_DATE BETWEEN start_date AND end_date ORDER BY id LIMIT 1`)
	entry := func(module, source string, account int64, company, department any) int64 {
		id := f.id(`INSERT INTO journal_entries(period_id,date,source_module,source_id,memo) VALUES($1,CURRENT_DATE,$2,$3::uuid,'old') RETURNING id`, period, module, source)
		f.exec(`INSERT INTO journal_lines(je_id,account_id,debit,credit,dim_company_id,department_id) VALUES($1,$2,5,0,$3,$4),($1,$2,0,5,NULL,NULL)`, id, account, company, department)
		return id
	}
	any := func() string { return uuid.NewString() }

	terminal := f.id(`INSERT INTO pos_terminals(company_id,code,name) VALUES($1,'T','T') RETURNING id`, second)
	session := f.id(`INSERT INTO pos_sessions(company_id,terminal_id,cashier_id) VALUES($1,$2,$3) RETURNING id`, second, terminal, user)
	ticket := f.id(`INSERT INTO pos_tickets(company_id,session_id,number,created_by) VALUES($1,$2,$3,$4) RETURNING id`, second, session, "OT"+f.suffix, user)
	bank := f.id(`INSERT INTO bank_accounts(company_id,name,account_number,currency,gl_account_id) VALUES($1,'Main','1','IDR',$2) RETURNING id`, second, shared)
	booked, moved := any(), any()
	transfer := entry("FINANCE.BANKING.TRANSFER", any(), shared, nil, nil)
	f.exec(`INSERT INTO bank_transactions(id,bank_account_id,date,amount,description,status,gl_journal_id) VALUES($1::uuid,$3,CURRENT_DATE,5,'x','CLEARED',NULL),($2::uuid,$3,CURRENT_DATE,5,'x','CLEARED',$4)`, booked, moved, bank, transfer)
	supplier := f.id(`INSERT INTO suppliers(code,name) VALUES($1,$1) RETURNING id`, "OS"+f.suffix)
	mixed := f.id(`INSERT INTO ap_payments(number,supplier_id,amount,company_id) VALUES($1,$2,10,$3) RETURNING id`, "OP"+f.suffix, supplier, first)
	for _, company := range []int64{first, second} {
		invoice := f.id(`INSERT INTO ap_invoices(number,supplier_id,company_id,total,status) VALUES($1,$2,$3,5,'POSTED') RETURNING id`, fmt.Sprint("OI", company, f.suffix), supplier, company)
		f.exec(`INSERT INTO ap_payment_allocations(ap_payment_id,ap_invoice_id,amount) VALUES($1,$2,5)`, mixed, invoice)
	}
	key := func(text string) string { return uuid.NewSHA1(uuid.Nil, []byte(text)).String() }

	manual := entry("MANUAL", any(), ofSecond, nil, nil)
	reversal := entry("MANUAL:REVERSAL", any(), shared, nil, nil) // as releases before v0.11 wrote it
	f.exec(`INSERT INTO audit_logs(actor_id,action,entity,entity_id,meta) VALUES($1,'journal.reverse','journal_entry',$2,jsonb_build_object('reversal_id',$3::bigint))`, user, fmt.Sprint(manual), reversal)
	cases := map[string]struct{ entry, company int64 }{
		"a refund, whatever its account":         {entry("POS.REFUND", key(fmt.Sprint("POS:REFUND:", ticket)), ofFirst, nil, nil), second},
		"a bank transaction":                     {entry("FINANCE.BANKING", booked, shared, nil, nil), second},
		"a transfer":                             {transfer, second},
		"a company on one line":                  {entry("MANUAL", any(), shared, second, nil), second},
		"a department":                           {entry("MANUAL", any(), shared, nil, department), second},
		"an account of a manual entry":           {manual, second},
		"its reversal":                           {entry("MANUAL:REVERSAL", key(fmt.Sprint("journal-reversal:", manual)), ofSecond, nil, nil), second},
		"a manual entry that says nothing":       {entry("MANUAL", any(), shared, nil, nil), 0},
		"accounts of an automatic entry":         {entry("INVENTORY.ADJUSTMENT", any(), ofFirst, nil, nil), 0},
		"a payment of invoices of two companies": {entry("PROCUREMENT.AP_PAYMENT", key(fmt.Sprint("APPAY:", mixed)), shared, nil, nil), 0},
		"a line, whatever its department":        {entry("MANUAL", any(), shared, first, department), first},
		"a reversal with an id of its own":       {reversal, second},
	}
	f.findCompanies()
	for name, want := range cases {
		require.Equal(t, want.company, f.id(`SELECT COALESCE(company_id,0) FROM journal_entries WHERE id=$1`, want.entry), name)
		if want.company > 0 {
			require.Zero(t, f.id(`SELECT COUNT(*) FROM journal_lines WHERE je_id=$1 AND dim_company_id IS DISTINCT FROM $2`, want.entry, want.company), name)
		}
	}

	// Voiding a document of an earlier release corrects the books in which its journal is.
	open := cases["a payment of invoices of two companies"].entry
	f.exec(`INSERT INTO source_links(module,ref_id,je_id) SELECT source_module,source_id,id FROM journal_entries WHERE id=$1`, open)
	service := journals.NewService(journals.NewRepository(f.pool), nil, nil)
	require.NoError(t, pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error {
		_, err := service.ReverseSourceInTx(t.Context(), tx, journals.SourceReversal{CompanyID: second, SourceModule: "PROCUREMENT.AP_PAYMENT", SourceID: uuid.MustParse(key(fmt.Sprint("APPAY:", mixed))), PeriodID: period, Date: time.Now(), PostedBy: user})
		return err
	}))
	require.EqualValues(t, 2, f.id(`SELECT COUNT(DISTINCT e.id) FROM journal_entries e JOIN journal_lines l ON l.je_id=e.id AND l.dim_company_id=$2 WHERE e.company_id=$2 AND (e.id=$1 OR e.source_id=$3::uuid)`, open, second, key(fmt.Sprint("journal-reversal:", open))))
}

// modulesOfHooks reads from the source which journals the hooks post, so that a new one
// has to be added above and to the migration of its release.
func modulesOfHooks(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob("../../internal/integration/*.go")
	require.NoError(t, err)
	literal := regexp.MustCompile(`(?:SourceModule:\s*|document\{|adjustmentModule = )"([A-Z_.]+)"`)
	seen := map[string]bool{"AR.INVOICE:REVERSAL": true}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		source, err := os.ReadFile(file)
		require.NoError(t, err)
		for _, match := range literal.FindAllStringSubmatch(string(source), -1) {
			seen[match[1]] = true
		}
	}
	var modules []string
	for module := range seen {
		modules = append(modules, module)
	}
	sort.Strings(modules)
	return modules
}

// TestAnEntryOfNobodyIsShownToNobody: entries of earlier releases that lead to no company
// were in the reports of every company. The list of journals says that there are some.
func TestAnEntryOfNobodyIsShownToNobody(t *testing.T) {
	f := newHTTPSuiteFor(t, "v0.11-finance")
	company, _, _ := f.company("A")
	other, _, _ := f.company("B")
	user := f.user("accountant", company, "finance.gl.view", "finance.gl.edit")
	_, period := f.period(company, 2013, 5)
	shared := f.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Shared','ASSET') RETURNING id`, "Z1"+f.suffix[8:])
	theirs := f.id(`INSERT INTO accounts(code,name,type,company_id) VALUES($1,'Theirs','ASSET',$2) RETURNING id`, "Z2"+f.suffix[8:], other)
	service := journals.NewService(journals.NewRepository(f.pool), nil, nil)
	day := time.Date(2013, 5, 5, 0, 0, 0, 0, time.UTC)
	post := func(debit, credit int64, memo string) (journals.JournalEntry, error) {
		return service.PostJournal(t.Context(), journals.PostingInput{CompanyID: company, PeriodID: period, Date: day, SourceModule: "SUITE", SourceID: uuid.New(), Memo: memo, PostedBy: user,
			Lines: []journals.PostingLineInput{{AccountID: debit, Debit: 7}, {AccountID: credit, Credit: 7}}})
	}
	entry, err := post(shared, shared, "Ours "+f.suffix)
	require.NoError(t, err)
	_, err = post(shared, theirs, "Mixed "+f.suffix)
	require.ErrorIs(t, err, accountingshared.ErrForeignAccount)
	require.Zero(t, f.id(`SELECT COUNT(*) FROM journal_entries WHERE memo=$1`, "Mixed "+f.suffix))

	c := f.signIn("accountant")
	// An entry can be taken back even when its account has gone to another company.
	moved := f.id(`INSERT INTO accounts(code,name,type,company_id) VALUES($1,'Moved','ASSET',$2) RETURNING id`, "Z3"+f.suffix[8:], company)
	mine, err := service.PostJournal(t.Context(), journals.PostingInput{CompanyID: company, PeriodID: period, Date: day, SourceModule: "MANUAL", SourceID: uuid.New(), Memo: "x", PostedBy: user,
		Lines: []journals.PostingLineInput{{AccountID: moved, Debit: 1}, {AccountID: moved, Credit: 1}}})
	require.NoError(t, err)
	f.exec(`UPDATE accounts SET company_id=$2 WHERE id=$1`, moved, other)
	require.Equal(t, http.StatusSeeOther, c.do(http.MethodPost, fmt.Sprintf("/accounting/journals/%d/reverse", mine.ID), url.Values{"memo": {"back"}}, nil).Code)
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM journal_entries WHERE source_module='MANUAL:REVERSAL' AND company_id=$1`, company))
	page := func(path string) (int, string) {
		w := c.do(http.MethodGet, path, nil, nil)
		return w.Code, w.Body.String()
	}
	_, list := page("/accounting/journals")
	require.Contains(t, list, "Ours "+f.suffix)
	// Another suite may have left some.
	without := f.id(`SELECT COUNT(*) FROM journal_entries e WHERE company_id IS NULL AND EXISTS (SELECT 1 FROM journal_lines l WHERE l.je_id=e.id AND l.dim_company_id IS NULL)`)
	require.Equal(t, without > 0, strings.Contains(list, "old journals"))
	// Fifty to a page, with a filter that the links keep.
	for range 55 {
		_, err := post(shared, shared, "Bulk 100% "+f.suffix)
		require.NoError(t, err)
	}
	rows := func(path string) (int, string) {
		_, body := page(path)
		return strings.Count(body, "Bulk 100% "+f.suffix), body
	}
	seen, body := rows("/accounting/journals?q=100%25&from=2013-05-01&to=2013-05-31")
	require.Equal(t, 50, seen)
	require.Contains(t, body, `href="/accounting/journals?from=2013-05-01&amp;page=2&amp;q=100%25&amp;to=2013-05-31"`)
	seen, body = rows("/accounting/journals?q=100%25&from=2013-05-01&to=2013-05-31&page=2")
	require.Equal(t, 5, seen)
	require.NotContains(t, body, `rel="next"`)
	seen, _ = rows("/accounting/journals?to=2013-05-04")
	require.Zero(t, seen)
	code, _ := page("/accounting/journals?from=May")
	require.Equal(t, http.StatusBadRequest, code)
	f.exec(`UPDATE journal_entries SET date='2014-04-01' WHERE memo=$1`, "Bulk 100% "+f.suffix)
	const balance = "/accounting/trial-balance?as_of=2013-05-31"
	_, trial := page(balance)
	require.Contains(t, trial, "7,00")

	f.exec(`UPDATE journal_entries SET company_id=NULL WHERE id=$1`, entry.ID)
	f.exec(`UPDATE journal_lines SET dim_company_id=NULL WHERE je_id=$1`, entry.ID)
	_, list = page("/accounting/journals")
	require.NotContains(t, list, "Ours "+f.suffix)
	require.Contains(t, list, fmt.Sprintf("%d old journals do not say whose they are", without+1))
	_, trial = page(balance)
	require.NotContains(t, trial, "7,00")
	code, _ = page(fmt.Sprintf("/accounting/journals/%d", entry.ID))
	require.Equal(t, http.StatusNotFound, code)
	for _, action := range []string{"void", "reverse"} {
		w := c.do(http.MethodPost, fmt.Sprintf("/accounting/journals/%d/%s", entry.ID, action), url.Values{"reason": {"x"}, "override_date": {"2013-05-06"}}, nil)
		require.Equal(t, http.StatusNotFound, w.Code, action)
	}
}
