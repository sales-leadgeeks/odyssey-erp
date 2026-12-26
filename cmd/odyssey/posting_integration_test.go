//go:build integration

package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/journals"
	accounting "github.com/odyssey-erp/odyssey-erp/internal/accounting/shared"
	closing "github.com/odyssey-erp/odyssey-erp/internal/close"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// mapping gives a ledger key an account, unless the seed has one.
func (f *httpSuite) mapping(module, key string, account int64) {
	f.exec(`INSERT INTO account_mappings(module,key,account_id) SELECT $1,$2,$3 WHERE NOT EXISTS (SELECT 1 FROM account_mappings WHERE module=$1 AND key=$2)`, module, key, account)
}

// posted describes the journal of a document: how many, balanced or not, and
// whether the user who caused it is on record.
func (f *httpSuite) posted(module, source string, user int64) string {
	f.t.Helper()
	id := uuid.NewSHA1(uuid.Nil, []byte(source))
	return f.text(`SELECT COUNT(DISTINCT e.id)||' entry, '||COALESCE(SUM(l.debit),0)::int||'/'||COALESCE(SUM(l.credit),0)::int||', by '||
		COALESCE(MIN(CASE WHEN e.posted_by=$3 THEN 'user' ELSE 'nobody' END),'-')||', '||
		(SELECT COUNT(*) FROM audit_logs a JOIN source_links s ON s.je_id::text=a.entity_id WHERE s.module=$1 AND s.ref_id=$2 AND a.entity='journal_entry' AND a.actor_id=$3)||' audited'
		FROM source_links s JOIN journal_entries e ON e.id=s.je_id JOIN journal_lines l ON l.je_id=e.id WHERE s.module=$1 AND s.ref_id=$2`, module, id, user)
}

// TestDocumentsReachTheLedger posts what the subledgers post, through the pages
// a user presses, and looks for the journal of each. A posting that fails is
// not always visible to the user, so nothing less than counting shows it.
func TestDocumentsReachTheLedger(t *testing.T) {
	f := newHTTPSuite(t)
	company, _, supplier := f.company("A")
	user := f.user("bookkeeper", company, "procurement.view", "procurement.edit", "procurement.receive", "finance.ap.view", "finance.ap.create", "finance.ap.post", "finance.ap.payment", "finance.ap.debit_note.create", "finance.ap.debit_note.post")
	c := f.signIn("bookkeeper")
	unit := f.id(`INSERT INTO units(code,name) VALUES($1,'Unit') RETURNING id`, "U"+f.suffix)
	category := f.id(`INSERT INTO categories(code,name) VALUES($1,'x') RETURNING id`, "C"+f.suffix)
	product := func(name string) int64 {
		return f.id(`INSERT INTO products(sku,name,category_id,unit_id,price,company_id) VALUES($1,$1,$2,$3,1,$4) RETURNING id`, name+f.suffix, category, unit, company)
	}
	warehouse := f.warehouse(company, "W")
	account := f.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Suite','ASSET') RETURNING id`, "L"+f.suffix[8:])
	contra := f.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Suite','LIABILITY') RETURNING id`, "M"+f.suffix[8:])
	for _, m := range [][2]string{{"GRN", "grn.inventory"}, {"AP", "ap.payment.cash"}, {"AP", "ap.debit_note.ap"}} {
		f.mapping(m[0], m[1], account)
	}
	for _, m := range [][2]string{{"GRN", "grn.grir"}, {"AP", "ap.payment.ap"}, {"AP", "ap.debit_note.expense"}, {"AP", "ap.debit_note.inventory"}} {
		f.mapping(m[0], m[1], contra)
	}

	part := product("PART")
	receipt := f.id(`INSERT INTO grns(number,supplier_id,warehouse_id,status,received_at,note,company_id) VALUES($1,$2,$3,'DRAFT',NOW(),'',$4) RETURNING id`, "GRN"+f.suffix, supplier, warehouse, company)
	f.exec(`INSERT INTO grn_lines(grn_id,product_id,qty,unit_cost) VALUES($1,$2,4,250)`, receipt, part)
	page := fmt.Sprintf("/procurement/grns/%d", receipt)
	require.Contains(t, c.do(http.MethodGet, page, nil, nil).Body.String(), `action="`+page+`/post"`)
	w := c.do(http.MethodPost, page+"/post", nil, nil)
	require.Equal(t, http.StatusSeeOther, w.Code, w.Body.String())
	require.Equal(t, "1 entry, 1000/1000, by user, 1 audited", f.posted("PROCUREMENT.GRN", fmt.Sprintf("GRN:%d", receipt), user))
	require.EqualValues(t, 4, f.id(`SELECT qty::bigint FROM inventory_balances WHERE product_id=$1 AND warehouse_id=$2`, part, warehouse))
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM audit_logs WHERE entity='procurement' AND action='GRN_POST' AND entity_id=$1 AND actor_id=$2`, fmt.Sprint(receipt), user), "the receipt itself is on record too")
	require.NotContains(t, c.do(http.MethodGet, page, nil, nil).Body.String(), page+"/post", "it cannot be posted twice")

	// The invoice is one the previous release wrote: without a company.
	invoice := f.id(`INSERT INTO ap_invoices(number,supplier_id,grn_id,currency,subtotal,total,status,due_at,posted_at) VALUES($1,$2,$3,'IDR',1000,1000,'POSTED',NOW(),NOW()) RETURNING id`, "AP"+f.suffix, supplier, receipt)
	line := f.id(`INSERT INTO ap_invoice_lines(ap_invoice_id,product_id,description,quantity,unit_price,subtotal,total) VALUES($1,$2,'x',4,250,1000,1000) RETURNING id`, invoice, part)
	require.Contains(t, c.do(http.MethodGet, "/finance/ap/invoices", nil, nil).Body.String(), "AP"+f.suffix)
	w = c.do(http.MethodPost, "/finance/ap/payments", url.Values{"supplier_id": {fmt.Sprint(supplier)}, "amount": {"400"}, "paid_at": {time.Now().Format("2006-01-02")}, "method": {"TRANSFER"}, "ap_invoice_id": {fmt.Sprint(invoice)}, "allocation_amount": {"400"}}, nil)
	require.Equal(t, http.StatusSeeOther, w.Code, w.Body.String())
	payment := f.id(`SELECT ap_payment_id FROM ap_payment_allocations WHERE ap_invoice_id=$1`, invoice)
	require.Equal(t, "1 entry, 400/400, by user, 1 audited", f.posted("PROCUREMENT.AP_PAYMENT", fmt.Sprintf("APPAY:%d", payment), user))

	note := f.id(`INSERT INTO ap_debit_notes(number,supplier_id,ap_invoice_id,subtotal,total,created_by) VALUES($1,$2,$3,100,100,$4) RETURNING id`, "DN"+f.suffix, supplier, invoice, user)
	f.exec(`INSERT INTO ap_debit_note_lines(ap_debit_note_id,ap_invoice_line_id,product_id,description,quantity,unit_price,subtotal,total) VALUES($1,$2,$3,'x',1,100,100,100)`, note, line, part)
	require.Equal(t, http.StatusSeeOther, c.do(http.MethodPost, fmt.Sprintf("/finance/ap/debit-notes/%d/post", note), nil, nil).Code)
	require.Equal(t, "1 entry, 100/100, by user, 1 audited", f.posted("PROCUREMENT.AP_DEBIT_NOTE", fmt.Sprintf("APDN:%d", note), user))
}

// TestAPostingWithoutAUserIsStillPosted: background work may have no user to
// name. The audit log needs one, the ledger does not.
func TestAPostingWithoutAUserIsStillPosted(t *testing.T) {
	f := newHTTPSuite(t)
	company, _, _ := f.company("A")
	_, ledger := f.period(company, 2082, 1)
	account := f.id(`INSERT INTO accounts(code,name,type,company_id) VALUES($1,'Suite','ASSET',$2) RETURNING id`, "N"+f.suffix[8:], company)
	service := journals.NewService(journals.NewRepository(f.pool), shared.NewAuditLogger(f.pool), closing.NewService(closing.NewRepository(f.pool)))
	entry, err := service.PostJournal(t.Context(), journals.PostingInput{CompanyID: company, PeriodID: ledger, Date: time.Date(2082, 1, 5, 0, 0, 0, 0, time.UTC), SourceModule: "SUITE", SourceID: uuid.New(), Memo: "nightly",
		Lines: []journals.PostingLineInput{{AccountID: account, Debit: 5, CompanyID: &company}, {AccountID: account, Credit: 5, CompanyID: &company}}})
	require.NoError(t, err)
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM journal_entries WHERE id=$1 AND status='POSTED' AND posted_by IS NULL`, entry.ID))
	require.NoError(t, pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error {
		_, err := service.PostJournalInTx(t.Context(), tx, journals.PostingInput{CompanyID: company, PeriodID: ledger, Date: time.Date(2082, 1, 5, 0, 0, 0, 0, time.UTC), SourceModule: "SUITE", SourceID: uuid.New(), Memo: "nightly",
			Lines: []journals.PostingLineInput{{AccountID: account, Debit: 5, CompanyID: &company}, {AccountID: account, Credit: 5, CompanyID: &company}}})
		return err
	}))
}

// TestProductionReachesTheLedger issues material and completes a work order:
// stock, cost and journal belong together, and the material keeps its value on
// the way.
// production is a work order for three articles of which each takes two pieces
// of every material, listed in the order given.
type production struct {
	*httpSuite
	user, order, store, wip, article int64
	materials                        []int64
	c                                *sweepClient
	path                             string
}

func newProduction(t *testing.T, listed ...string) *production {
	f := &production{httpSuite: newHTTPSuite(t)}
	company, _, _ := f.company("A")
	f.user, f.c = f.everything("planner", company)
	f.article = f.product(company, "ART")
	f.store, f.wip = f.warehouse(company, "S"), f.warehouse(company, "Q")
	account := func(code string) int64 {
		return f.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Suite','ASSET') RETURNING id`, code+f.suffix[8:])
	}
	f.mapping("INVENTORY", "manufacturing.finished_goods.inventory", account("F"))
	f.mapping("INVENTORY", "manufacturing.wip.inventory", account("W"))
	f.exec(`INSERT INTO mrp_wip_locations(company_id,warehouse_id,wip_warehouse_id,name,created_by) VALUES($1,$2,$3,'WIP',$4)`, company, f.store, f.wip, f.user)
	bom := f.id(`INSERT INTO mrp_boms(company_id,product_id,version,effective_from,revision_status,created_by) VALUES($1,$2,1,'2020-01-01','DRAFT',$3) RETURNING id`, company, f.article, f.user)
	for _, name := range listed {
		material := f.product(company, name)
		f.exec(`INSERT INTO inventory_balances(warehouse_id,product_id,qty,avg_cost) VALUES($1,$2,10,30)`, f.store, material)
		f.materials = append(f.materials, material)
	}
	for i := range f.materials { // the last one created is listed first
		f.exec(`INSERT INTO mrp_bom_lines(bom_id,component_product_id,quantity) VALUES($1,$2,2)`, bom, f.materials[len(f.materials)-1-i])
	}
	f.exec(`UPDATE mrp_boms SET revision_status='APPROVED', approved_by=$2, approved_at=NOW() WHERE id=$1`, bom, f.user)
	f.order = f.id(`INSERT INTO mrp_work_orders(company_id,number,product_id,bom_id,warehouse_id,planned_qty,status,created_by) VALUES($1,$2,$3,$4,$5,3,'IN_PROGRESS',$6) RETURNING id`, company, "WO"+f.suffix, f.article, bom, f.store, f.user)
	f.path = fmt.Sprintf("/mrp/work-orders/%d", f.order)
	return f
}

func (f *production) keyed(path, body string) int {
	f.c.key = fmt.Sprint(time.Now().UnixNano())
	return f.c.sendJSON(http.MethodPost, path, body).Code
}

// TestProductionLocksStockInTheOrderOfEveryPosting: whoever has the first
// product and wants the second never meets production going the other way.
func TestProductionLocksStockInTheOrderOfEveryPosting(t *testing.T) {
	f := newProduction(t, "M1", "M2")
	for _, material := range f.materials {
		require.Less(t, f.keyed(f.path+"/materials/issue", fmt.Sprintf(`{"product_id":%d,"quantity":4}`, material)), 300)
	}
	other, err := f.pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = other.Rollback(context.Background()) }()
	lock := func(product int64) error {
		_, err := other.Exec(t.Context(), `SELECT 1 FROM inventory_balances WHERE warehouse_id=$1 AND product_id=$2 FOR UPDATE`, f.wip, product)
		return err
	}
	require.NoError(t, lock(f.materials[0]))
	done := make(chan int)
	go func() { done <- f.keyed(f.path+"/complete", `{"quantity":2}`) }()
	f.waitForLock()
	require.NoError(t, lock(f.materials[1]), "production does not hold it while it waits for the first")
	require.NoError(t, other.Commit(t.Context()))
	require.Less(t, <-done, 300)
}

// TestOneOrderIsCompletedByTwoAtOnce: both pieces count.
func TestOneOrderIsCompletedByTwoAtOnce(t *testing.T) {
	f := newProduction(t, "MAT")
	require.Less(t, f.keyed(f.path+"/materials/issue", fmt.Sprintf(`{"product_id":%d,"quantity":6}`, f.materials[0])), 300)
	codes := make([]int, 3)
	var wg sync.WaitGroup
	for i := range codes {
		client := f.signIn("planner")
		client.key = fmt.Sprintf("piece-%d-%s", i, f.suffix)
		wg.Go(func() { codes[i] = client.sendJSON(http.MethodPost, f.path+"/complete", `{"quantity":1}`).Code })
	}
	wg.Wait()
	for _, code := range codes {
		require.Less(t, code, 300)
	}
	require.Equal(t, "3 COMPLETED", f.text(`SELECT completed_qty::int||' '||status FROM mrp_work_orders WHERE id=$1`, f.order))
}

func TestProductionReachesTheLedger(t *testing.T) {
	f := newProduction(t, "MAT")
	user, order, store, wip, article, material, path, keyed := f.user, f.order, f.store, f.wip, f.article, f.materials[0], f.path, f.keyed
	require.Less(t, keyed(path+"/materials/issue", fmt.Sprintf(`{"product_id":%d,"quantity":4}`, material)), 300)
	moved := f.id(`SELECT MAX(id) FROM mrp_material_movements WHERE work_order_id=$1`, order)
	require.Equal(t, "1 entry, 120/120, by user, 1 audited", f.posted("MRP.MATERIAL", fmt.Sprintf("MRP-MATERIAL:%d", moved), user))
	require.Less(t, keyed(path+"/materials/issue", fmt.Sprintf(`{"product_id":%d,"quantity":1}`, material)), 300)
	require.Less(t, keyed(path+"/materials/return", fmt.Sprintf(`{"product_id":%d,"quantity":1}`, material)), 300)
	inProgress := func() int64 {
		return f.id(`SELECT COALESCE(SUM(l.debit-l.credit),0)::bigint FROM journal_lines l JOIN account_mappings m ON m.account_id=l.account_id WHERE m.key='manufacturing.wip.inventory'`)
	}
	before := inProgress()
	require.Equal(t, "4@30", f.text(`SELECT qty::float8||'@'||avg_cost::float8 FROM inventory_balances WHERE warehouse_id=$1 AND product_id=$2`, wip, material))
	require.Less(t, keyed(path+"/complete", `{"quantity":2}`), 300)
	require.Equal(t, "2@60", f.text(`SELECT qty::float8||'@'||avg_cost::float8 FROM inventory_balances WHERE warehouse_id=$1 AND product_id=$2`, store, article))
	event := f.id(`SELECT id FROM mrp_production_events WHERE work_order_id=$1 AND event_type='COMPLETE'`, order)
	require.Equal(t, "1 entry, 120/120, by user, 1 audited", f.posted("MRP.PRODUCTION_RECEIPT", fmt.Sprintf("MRP-RECEIPT:%d", event), user))
	require.EqualValues(t, before-120, inProgress(), "what was issued has left work in progress")
}

// TestSimultaneousReversalsDoNotWaitForEachOther uses a pool smaller than the
// number of reversals: each has to manage with the one connection it holds.
func TestSimultaneousReversalsDoNotWaitForEachOther(t *testing.T) {
	f := newHTTPSuite(t)
	company, _, _ := f.company("A")
	user := f.user("reverser", company)
	_, ledger := f.period(company, 2081, 1)
	account := f.id(`INSERT INTO accounts(code,name,type,company_id) VALUES($1,'Suite','ASSET',$2) RETURNING id`, "R"+f.suffix[8:], company)
	config := f.pool.Config()
	config.MaxConns = 3
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	service := journals.NewService(journals.NewRepository(pool), shared.NewAuditLogger(pool), closing.NewService(closing.NewRepository(pool)))
	day := time.Date(2081, 1, 5, 0, 0, 0, 0, time.UTC)
	entries := make([]int64, 9)
	for i := range entries {
		entry, err := service.PostJournal(t.Context(), journals.PostingInput{CompanyID: company, PeriodID: ledger, Date: day, SourceModule: "MANUAL", SourceID: uuid.New(), Memo: "x", PostedBy: user,
			Lines: []journals.PostingLineInput{{AccountID: account, Debit: 5, CompanyID: &company}, {AccountID: account, Credit: 5, CompanyID: &company}}})
		require.NoError(t, err)
		entries[i] = entry.ID
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	errs := make([]error, len(entries))
	for i, id := range entries {
		wg.Go(func() {
			for range 10 { // a lost race over the period is the user's to repeat
				if _, errs[i] = service.ReverseJournal(ctx, journals.ReverseInput{EntryID: id, CompanyID: company, ActorID: user}); !errors.Is(errs[i], accounting.ErrConcurrentUpdate) {
					return
				}
			}
		})
	}
	wg.Wait()
	for _, err := range errs {
		require.NoError(t, err)
	}
}
