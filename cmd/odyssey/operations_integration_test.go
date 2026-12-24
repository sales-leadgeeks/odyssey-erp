//go:build integration

package main

import (
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/banks"
	"github.com/odyssey-erp/odyssey-erp/internal/consol"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
)

// The statements behind these flows did not run at all until recently, so each
// test looks at what they leave in the database.

func (f *httpSuite) warehouse(company int64, code string) int64 {
	f.t.Helper()
	branch := f.id(`INSERT INTO branches(company_id,code,name) VALUES($1,$2,$2) RETURNING id`, company, code+f.suffix)
	return f.id(`INSERT INTO warehouses(branch_id,code,name) VALUES($1,$2,$2) RETURNING id`, branch, code+f.suffix)
}

func TestTerminalsBinsAndWavesBelongToTheCompanysWarehouses(t *testing.T) {
	f := newHTTPSuite(t)
	company, _, _ := f.company("A")
	other, _, _ := f.company("B")
	ours, theirs := f.warehouse(company, "W"), f.warehouse(other, "X")
	f.user("keeper", company, "pos.manage", "wms.manage")
	c := f.signIn("keeper")
	for _, tc := range []struct{ path, body, count string }{
		{"/pos/terminals", `{"code":"T%[2]d","name":"Till","warehouse_id":%[1]d}`, `SELECT COUNT(*) FROM pos_terminals WHERE warehouse_id=$1 AND company_id=$2`},
		{"/wms/bins", `{"code":"B%[2]d","name":"Bin","warehouse_id":%[1]d}`, `SELECT COUNT(*) FROM wms_bins WHERE warehouse_id=$1 AND company_id=$2`},
		{"/wms/waves", `{"number":"P%[2]d","warehouse_id":%[1]d}`, `SELECT COUNT(*) FROM wms_pick_waves WHERE warehouse_id=$1 AND company_id=$2`},
	} {
		t.Run(tc.path, func(t *testing.T) {
			w := c.sendJSON(http.MethodPost, tc.path, fmt.Sprintf(tc.body, ours, 1))
			require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
			require.EqualValues(t, 1, f.id(tc.count, ours, company))
			require.GreaterOrEqual(t, c.sendJSON(http.MethodPost, tc.path, fmt.Sprintf(tc.body, theirs, 2)).Code, 400)
			require.Zero(t, f.id(tc.count, theirs, company), "another company's warehouse")
		})
	}
	require.Equal(t, http.StatusCreated, c.sendJSON(http.MethodPost, "/pos/terminals", `{"code":"FREE","name":"No warehouse"}`).Code)
}

func TestSplittingAnOperationMakesRoomBehindIt(t *testing.T) {
	f := newHTTPSuite(t)
	company, _, _ := f.company("A")
	other, _, _ := f.company("B")
	planner := f.user("planner", company, "mrp.manage")
	f.user("outsider", other, "mrp.manage")
	category := f.id(`INSERT INTO categories(code,name) VALUES($1,$1) RETURNING id`, "K"+f.suffix)
	unit := f.id(`INSERT INTO units(code,name) VALUES($1,$1) RETURNING id`, "U"+f.suffix)
	product := f.id(`INSERT INTO products(sku,name,category_id,unit_id,company_id,price) VALUES($1,$1,$2,$3,$4,1) RETURNING id`, "P"+f.suffix, category, unit, company)
	center := f.id(`INSERT INTO mrp_work_centers(company_id,code,name,capacity_hours_per_day,created_by) VALUES($1,'WC','WC',8,$2) RETURNING id`, company, planner)
	order := f.id(`INSERT INTO mrp_work_orders(company_id,number,product_id,planned_qty,created_by) VALUES($1,$2,$3,10,$4) RETURNING id`, company, "WO"+f.suffix, product, planner)
	operations := make([]int64, 3)
	for i := range operations {
		operations[i] = f.id(`INSERT INTO mrp_work_order_operations(company_id,work_order_id,work_center_id,sequence,code,name,planned_run_minutes) VALUES($1,$2,$3,$4,$5,$5,60) RETURNING id`, company, order, center, i+1, fmt.Sprintf("OP%d", i+1))
	}
	path := fmt.Sprintf("/mrp/operations/%d/split", operations[0])
	require.Equal(t, http.StatusNotFound, f.signIn("outsider").sendJSON(http.MethodPost, path, `{"run_minutes":20}`).Code)
	c := f.signIn("planner")
	require.Equal(t, http.StatusBadRequest, c.sendJSON(http.MethodPost, path, `{"run_minutes":60}`).Code, "nothing would be left")
	w := c.sendJSON(http.MethodPost, path, `{"run_minutes":20}`)
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	require.Equal(t, "1:OP1:40,2:OP1-SPLIT:20,3:OP2:60,4:OP3:60",
		f.text(`SELECT string_agg(sequence||':'||code||':'||planned_run_minutes::int, ',' ORDER BY sequence) FROM mrp_work_order_operations WHERE work_order_id=$1`, order))

	exception := f.id(`INSERT INTO mrp_exceptions(company_id,fingerprint,exception_type,severity) VALUES($1,$2,'MATERIAL_SHORTAGE','HIGH') RETURNING id`, company, f.suffix)
	action := fmt.Sprintf("/mrp/exceptions/%d/actions", exception)
	require.GreaterOrEqual(t, f.signIn("outsider").sendJSON(http.MethodPost, action, `{"action":"dismiss"}`).Code, 400)
	require.Equal(t, "OPEN", f.text(`SELECT status FROM mrp_exceptions WHERE id=$1`, exception))
	require.Equal(t, http.StatusNoContent, c.sendJSON(http.MethodPost, action, `{"action":"dismiss","comment":"ordered by phone"}`).Code)
	require.Equal(t, fmt.Sprintf("DISMISSED/%d", planner), f.text(`SELECT status||'/'||resolved_by FROM mrp_exceptions WHERE id=$1`, exception))
}

func TestBankImportSuggestsTheCompanysOwnInvoice(t *testing.T) {
	f := newHTTPSuite(t)
	company, customer, _ := f.company("A")
	_, stranger, _ := f.company("B")
	ledger := f.id(`INSERT INTO accounts(code,name,type,company_id) VALUES($1,'Bank','ASSET',$2) RETURNING id`, "B"+f.suffix[4:], company)
	account := f.id(`INSERT INTO bank_accounts(company_id,name,account_number,currency,gl_account_id) VALUES($1,'Main',$2,'IDR',$3) RETURNING id`, company, f.suffix, ledger)
	invoice := func(customer int64, total float64) int64 {
		return f.id(`INSERT INTO ar_invoices(number,customer_id,total,status,due_at) VALUES($1,$2,$3,'POSTED',NOW()) RETURNING id`, fmt.Sprintf("BK-%d-%v-%s", customer, total, f.suffix), customer, total)
	}
	mine := invoice(customer, 1250.75)
	invoice(stranger, 1250.75)
	invoice(stranger, 99.10)
	repo := banks.NewRepository(f.pool)
	day := time.Date(2026, 5, 4, 0, 0, 0, 0, time.UTC)
	statement, err := repo.ImportStatement(t.Context(), account, day, []banks.ParsedStatementLine{
		{Date: day, Description: "ours", Amount: 1250.75}, {Date: day, Description: "theirs", Amount: 99.10}, {Date: day, Description: "fee", Amount: -5},
	})
	require.NoError(t, err)
	require.NoError(t, repo.ConfirmStatement(t.Context(), company, statement))
	require.Equal(t, fmt.Sprintf("ours:MATCHED:%d,theirs:UNMATCHED:0,fee:UNMATCHED:0", mine),
		f.text(`SELECT string_agg(description||':'||status||':'||COALESCE(matched_doc_id,0), ',' ORDER BY id) FROM bank_statement_lines WHERE statement_id=$1`, statement))
}

func TestConsolidationAddsTheMembersUpToTheCent(t *testing.T) {
	f := newHTTPSuite(t)
	first, _, _ := f.company("A")
	second, _, _ := f.company("B")
	_, ledger := f.period(first, 2090, 4)
	group := f.id(`INSERT INTO consol_groups(name,reporting_currency) VALUES($1,'IDR') RETURNING id`, "G"+f.suffix)
	target := f.id(`INSERT INTO consol_group_accounts(group_id,code,name,type) VALUES($1,'1000','Cash','ASSET') RETURNING id`, group)
	entry := f.id(`INSERT INTO journal_entries(period_id,date,source_module,memo,status) SELECT id,start_date,'SUITE','x','POSTED' FROM periods WHERE id=$1 RETURNING id`, ledger)
	for company, amount := range map[int64]string{first: "10.25", second: "20.50"} {
		account := f.id(`INSERT INTO accounts(code,name,type,company_id) VALUES($1,'Cash','ASSET',$2) RETURNING id`, fmt.Sprintf("C%d%s", company, f.suffix[10:]), company)
		f.exec(`INSERT INTO consol_members(group_id,company_id) VALUES($1,$2)`, group, company)
		f.exec(`INSERT INTO account_map(group_id,company_id,local_account_id,group_account_id) VALUES($1,$2,$3,$4)`, group, company, account, target)
		f.exec(`INSERT INTO journal_lines(je_id,account_id,debit,credit,dim_company_id) VALUES($1,$2,$3::numeric,0,$4)`, entry, account, amount, company)
	}
	repo := consol.NewRepository(f.pool)
	require.NoError(t, repo.RebuildConsolidation(t.Context(), group, ledger))
	rows, err := repo.Balances(t.Context(), group, ledger)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.InDelta(t, 30.75, rows[0].GroupAmount, 0.0001)
	members, err := consol.ParseMembers(rows[0].MembersJSON)
	require.NoError(t, err)
	require.Len(t, members, 2)
	byType, err := repo.ConsolBalancesByType(t.Context(), group, f.text(`SELECT code FROM periods WHERE id=$1`, ledger), nil)
	require.NoError(t, err)
	require.Len(t, byType, 1)
	require.InDelta(t, 30.75, byType[0].LocalAmount, 0.0001)
}

func TestRevaluationSeesWhatIsStillOwedInForeignCurrency(t *testing.T) {
	f := newHTTPSuite(t)
	_, customer, _ := f.company("A")
	posted := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	invoice := func(name, currency string, paid float64) int64 {
		id := f.id(`INSERT INTO ar_invoices(number,customer_id,currency,base_currency,fx_rate,total,status,due_at,posted_at) VALUES($1,$2,$3,'IDR',16000,100,'POSTED',$4,$4) RETURNING id`, name+f.suffix, customer, currency, posted)
		if paid > 0 {
			payment := f.id(`INSERT INTO ar_payments(number,ar_invoice_id,amount,paid_at,method) VALUES($1,$2,$3,$4,'BANK') RETURNING id`, "P"+name+f.suffix, id, paid, posted)
			f.exec(`INSERT INTO ar_payment_allocations(ar_payment_id,ar_invoice_id,amount,created_at) VALUES($1,$2,$3,$4)`, payment, id, paid, posted)
		}
		return id
	}
	open := invoice("FXOPEN", "USD", 40)
	hidden := []int64{invoice("FXPAID", "USD", 100), invoice("FXBASE", "IDR", 0)}
	balances, err := fx.NewSQLRevaluationRepository(f.pool).ListOutstandingBalances(t.Context(), posted.AddDate(0, 0, 29))
	require.NoError(t, err)
	found := false
	for _, b := range balances {
		if b.DocumentType != "AR_INVOICE" {
			continue
		}
		require.NotContains(t, hidden, b.DocumentID)
		if b.DocumentID == open {
			found = true
			require.Zero(t, b.OriginalBalance.Cmp(fx.MustDecimal("60")))
			require.Zero(t, b.PreviousBaseAmount.Cmp(fx.MustDecimal("960000")))
		}
	}
	require.True(t, found)
}

// TestAnExceptionTakesOnlyKnownActions: a misspelt one used to resolve it.
func TestAnExceptionTakesOnlyKnownActions(t *testing.T) {
	f := newHTTPSuite(t)
	company, _, _ := f.company("A")
	_, c := f.everything("planner", company)
	id := f.id(`INSERT INTO mrp_exceptions(company_id,fingerprint,exception_type,severity) VALUES($1,'x','MATERIAL_SHORTAGE','HIGH') RETURNING id`, company)
	act := func(action string) string {
		c.sendJSON(http.MethodPost, fmt.Sprintf("/mrp/exceptions/%d/actions", id), fmt.Sprintf(`{"action":%q}`, action))
		return f.text(`SELECT status FROM mrp_exceptions WHERE id=$1`, id)
	}
	require.Equal(t, "OPEN", act("resheduel"))
	require.Equal(t, "OPEN", act(""))
	require.Equal(t, "ASSIGNED", act("assign"))
	require.Equal(t, "RESOLVED", act("firm"))
}

// TestAnAmountIsANumber: NaN passes every comparison that should refuse it.
func TestAnAmountIsANumber(t *testing.T) {
	f := newHTTPSuite(t)
	company, _, supplier := f.company("A")
	_, c := f.everything("clerk", company)
	warehouse, product := f.warehouse(company, "W"), f.product(company, "P")
	for _, value := range []string{"NaN", "Inf", "-Inf", "1e400", "0x10", "abc"} {
		c.do(http.MethodPost, "/procurement/grns", url.Values{"number": {"G" + value + f.suffix}, "supplier_id": {fmt.Sprint(supplier)}, "warehouse_id": {fmt.Sprint(warehouse)}, "product_id": {fmt.Sprint(product)}, "qty": {"1"}, "unit_cost": {value}}, nil)
		c.do(http.MethodPost, "/procurement/prs", url.Values{"supplier_id": {fmt.Sprint(supplier)}, "product_id": {fmt.Sprint(product)}, "qty": {value}}, nil)
		c.do(http.MethodPost, "/sales/customers", url.Values{"code": {"C" + value + f.suffix}, "name": {"x"}, "country": {"ID"}, "credit_limit": {value}}, nil)
		c.do(http.MethodPost, "/finance/banking/accounts", url.Values{"name": {"x"}, "account_number": {value}, "currency": {"IDR"}, "initial_balance": {value}}, nil)
	}
	require.Zero(t, f.id(`SELECT (SELECT COUNT(*) FROM grns WHERE company_id=$1)+(SELECT COUNT(*) FROM prs WHERE company_id=$1)+(SELECT COUNT(*) FROM customers WHERE company_id=$1 AND code LIKE 'C%'||$2)+(SELECT COUNT(*) FROM bank_accounts WHERE company_id=$1)`, company, f.suffix)-1, "only the customer of the suite")
	// A line without a quantity field is no line, and no crash either.
	w := c.do(http.MethodPost, "/procurement/prs", url.Values{"supplier_id": {fmt.Sprint(supplier)}, "product_id": {fmt.Sprint(product)}}, nil)
	require.Less(t, w.Code, 500)
}
