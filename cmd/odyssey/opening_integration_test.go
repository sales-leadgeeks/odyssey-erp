//go:build integration

package main

import (
	"bytes"
	"context"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/journals"
	"github.com/odyssey-erp/odyssey-erp/internal/aging"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/forecasting"
	"github.com/odyssey-erp/odyssey-erp/internal/fixedassets"
	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"github.com/odyssey-erp/odyssey-erp/internal/reporting"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
	"github.com/odyssey-erp/odyssey-erp/internal/tax"
)

// openingSuite is a company that comes from another program: its master data are there, brought in through its pages, and
// nothing is posted. Anna fills in the opening balances, and Budi posts them.
type openingSuite struct {
	*importSuite
	anna, budi *sweepClient
	x          string            // at the end of the codes
	account    map[string]string // the ids by code
	warehouse  string
}

const openingPage = "/accounting/opening"

var openingRights = append([]string{"org.view", "finance.period.close", "finance.ar.view", "finance.ar.edit", "finance.ar.post", "finance.ar.void", "finance.ap.view", "finance.ap.create", "finance.ap.post", "finance.ap.void", "finance.ap.payment",
	"inventory.view", "inventory.edit", "hr.leave.admin", "tax.view", "tax.config.manage", "finance.fx.view", "finance.fx.revalue", "report.run", "sales.order.view", "procurement.view", "finance.ar.credit_note.view", "finance.ar.credit_note.create", "finance.ar.credit_note.post", "finance.ap.debit_note.create", "finance.ap.debit_note.post"}, everyImport...)

func newOpeningSuite(f *httpSuite) *openingSuite {
	o := &openingSuite{importSuite: newImportSuite(f), x: f.suffix[8:], account: map[string]string{}}
	f.user("anna", o.company, append([]string{"org.edit"}, openingRights...)...)
	f.user("budi", o.company, openingRights...)
	o.anna, o.budi = f.signIn("anna"), f.signIn("budi")
	a := o.anna
	accounts := []string{"Code,Name,Type"}
	for _, one := range []string{"1101,Kas,Asset", "1102,Bank rupiah,Asset", "1103,Bank dolar,Asset", "1201,Piutang usaha,Asset", "1301,Persediaan,Asset", "1501,Kendaraan,Asset", "1502,Akumulasi penyusutan,Asset", "2101,Utang usaha,Liability",
		"3100,Modal,Equity", "3900,Saldo awal,Equity", "4100,Penjualan,Revenue", "5100,Beban,Expense", "5200,Beban penyusutan,Expense", "8100,Selisih kurs,Revenue"} {
		accounts = append(accounts, one[:4]+o.x+one[4:])
	}
	o.bring(a, "accounts", fmt.Sprintf("%d 0 0 0", len(accounts)-1), accounts...)
	for _, one := range accounts[1:] {
		o.account[one[:4]] = f.text(`SELECT id::text FROM accounts WHERE company_id=$1 AND code=$2`, o.company, one[:4]+o.x)
	}
	own := url.Values{"own": {"1"}}
	for key, code := range map[string]string{"OPENING:opening.clearing": "3900", "AR:ar.invoice.ar": "1201", "AR:ar.payment.ar": "1201", "AR:ar.payment.cash": "1101", "AR:ar.invoice.revenue": "4100", "AP:ap.invoice.ap": "2101", "AP:ap.payment.ap": "2101", "AP:ap.debit_note.ap": "2101", "AP:ap.payment.cash": "1101",
		"INVENTORY:inventory.adjustment.inventory": "1301", "INVENTORY:inventory.adjustment.gain": "8100", "INVENTORY:inventory.adjustment.loss": "5100", "FX:fx.realized.gain": "8100", "FX:fx.realized.loss": "8100", "FX:fx.revaluation.gain": "8100", "FX:fx.revaluation.loss": "8100"} {
		own.Set("opened:"+key, "0")
		own.Set(key, o.account[code])
	}
	o.does(a, "/accounting/account-mappings?own=1", own)
	f.t.Cleanup(func() { // other suites of this database look a key up without a company
		_, err := f.pool.Exec(context.Background(), `DELETE FROM account_mappings WHERE company_id=$1`, o.company)
		require.NoError(f.t, err)
	})
	o.bring(a, "units", "1 0 0 0", "Code,Name", "U"+o.x+",Buah")
	o.bring(a, "categories", "1 0 0 0", "Code,Name", "K"+o.x+",Barang")
	o.bring(a, "products", "3 0 0 0", "SKU,Name,Category,Unit,Price,Tracking", "BAUT"+o.x+",Baut,K"+o.x+",U"+o.x+",1,", "SUSU"+o.x+",Susu,K"+o.x+",U"+o.x+",1,Lot", "MESIN"+o.x+",Mesin,K"+o.x+",U"+o.x+",1,Serial")
	o.bring(a, "customers", "1 0 0 0", "Code,Name,Email", "PT"+o.x+",PT Pelanggan,pelanggan@example.test")
	o.bring(a, "suppliers", "1 0 0 0", "Code,Name", "CV"+o.x+",CV Pemasok")
	o.bring(a, "employees", "1 0 0 0", "Employee number,Name,Email,Hire date", "K"+o.x+",Citra,citra"+o.x+"@example.test,2024-01-01")
	o.does(a, "/masterdata/branches", url.Values{"code": {"B" + o.x}, "name": {"Pusat"}, "address": {"x"}})
	o.does(a, "/masterdata/warehouses", url.Values{"code": {"G" + o.x}, "name": {"Gudang"}, "branch_id": {f.text(`SELECT id::text FROM branches WHERE company_id=$1`, o.company)}})
	o.warehouse = f.text(`SELECT w.id::text FROM warehouses w JOIN branches b ON b.id=w.branch_id WHERE b.company_id=$1`, o.company)
	o.month(2025, time.June)
	o.month(2025, time.July)
	o.month(2025, time.August) // in which a revaluation of July is taken back
	today := shared.BusinessToday()
	o.month(today.Year(), today.Month())
	o.does(a, "/accounting/fixed-assets/categories", url.Values{"code": {"MOBIL"}, "name": {"Mobil"}, "asset_account_id": {o.account["1501"]}, "accumulated_depreciation_account_id": {o.account["1502"]}, "depreciation_expense_account_id": {o.account["5200"]},
		"cash_proceeds_account_id": {o.account["1101"]}, "disposal_gain_account_id": {o.account["8100"]}, "disposal_loss_account_id": {o.account["5100"]}, "useful_life_months": {"48"}, "residual_rate": {"0"}})
	o.does(a, "/finance/banking/accounts", url.Values{"name": {"BCA"}, "account_number": {"52-30"}, "currency": {"IDR"}, "initial_balance": {"0"}, "gl_account_id": {o.account["1102"]}})
	o.does(a, "/finance/banking/accounts", url.Values{"name": {"BCA USD"}, "account_number": {"52-31"}, "currency": {"USD"}, "initial_balance": {"0"}, "gl_account_id": {o.account["1103"]}})
	o.exec(`INSERT INTO hr_leave_types(company_id,code,name,default_days) VALUES($1,'TAHUNAN','Tahunan',12)`, o.company)
	return o
}

func (o *openingSuite) month(year int, month time.Month) {
	first := time.Date(year, month, 1, 0, 0, 0, 0, time.UTC)
	o.does(o.anna, "/accounting/periods", url.Values{"name": {fmt.Sprintf("%d%02d%s", year, month, o.x)}, "start_date": {first.Format(time.DateOnly)}, "end_date": {first.AddDate(0, 1, -1).Format(time.DateOnly)}})
}

// does sends a form that has to be accepted.
func (o *openingSuite) does(c *sweepClient, path string, form url.Values) {
	o.t.Helper()
	answer := c.do(http.MethodPost, path, form, nil)
	require.Equal(o.t, http.StatusSeeOther, answer.Code, "%s: %.3000s", path, answer.Body)
}

// read loads pages until the messages of the forms before are gone: each page shows one, and a browser loads one after
// each form.
func (o *openingSuite) read(c *sweepClient) {
	o.t.Helper()
	for range 100 {
		if !strings.Contains(o.page(c, openingPage, http.StatusOK), "server-flash") {
			return
		}
	}
	o.t.Fatal("there is no end of messages")
}

func (o *openingSuite) version() string {
	return o.text(`SELECT version::text FROM company_openings WHERE company_id=$1 AND status<>'UNDONE'`, o.company)
}

// file sends a part, with the codes of this suite in the place of @.
func (o *openingSuite) file(c *sweepClient, part string, lines ...string) *httptest.ResponseRecorder {
	o.t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	require.NoError(o.t, form.WriteField("csrf_token", c.csrf))
	require.NoError(o.t, form.WriteField("version", o.version()))
	file, err := form.CreateFormFile("file", part+".csv")
	require.NoError(o.t, err)
	_, _ = file.Write([]byte(strings.ReplaceAll(strings.Join(lines, "\n"), "@", o.x) + "\n"))
	require.NoError(o.t, form.Close())
	return c.sendAs(form.FormDataContentType(), http.MethodPost, openingPage+"/parts/"+part+"/file", body.String())
}

func (o *openingSuite) fills(part string, lines ...string) {
	o.t.Helper()
	answer := o.file(o.anna, part, lines...)
	require.Equal(o.t, http.StatusSeeOther, answer.Code, "%s: %.6000s", part, answer.Body)
}

// openingFiles have a customer who owes 11,100,000 and 200 dollars at 16,000, a supplier who is owed 4,440,000, goods for
// 1,833.33, a van that has been depreciated for twelve of its 48 months, and money on two bank accounts.
var openingFiles = map[string][]string{
	"accounts": {"Account code,Account name,Debit,Credit", "1101@,Kas,1000000,", "1102@,Bank rupiah,5000000,", "1103@,Bank dolar,16000000,0", "1201@,Piutang usaha,14300000,", "1301@,Persediaan,1833.33,", "1501@,Kendaraan,24000000,",
		"1502@,Akumulasi,,6000000", "2101@,Utang usaha,,4440000", "3100@,Modal,,49161833.33", "4100@,Penjualan,,700000", "5100@,Beban,0,0"},
	"banks":       {"Account number,Balance", "52-30,5000000", "52-31,1000"},
	"receivables": {"Customer code,Invoice number,Invoice date,Due date,Currency,Rate,Open amount", "PT@,LAMA-1,2025-04-10,2025-05-10,,,11100000", "PT@,LAMA-2,2025-06-20,2025-07-20,usd,16000,200"},
	"payables":    {"Supplier code,Invoice number,Invoice date,Due date,Open amount", "CV@,F/77,2025-06-01,2025-07-01,4440000"},
	"stock":       {"Warehouse code,SKU,Lot number,Expiry date,Serial numbers,Quantity,Value", "G@,BAUT@,,,,10,1000", "G@,SUSU@,L1,2030-01-31,,3,100", "G@,SUSU@,L2,2031-01-31,,2,233.33", `G@,MESIN@,,,"S1,S2",2,500`},
	"assets":      {"Number,Name,Category code,Acquired on,Cost,Depreciation so far", "VAN-1,Mobil boks,MOBIL,2024-07-01,24000000,6000000"},
	"leave":       {"Employee number,Leave type code,Year,Entitled (days),Taken (days)", "K@,TAHUNAN,2025,12,5"},
}

func (o *openingSuite) fillAll() {
	o.t.Helper()
	o.does(o.anna, openingPage, url.Values{"day": {"2025-06-30"}})
	for _, part := range []string{"accounts", "banks", "receivables", "payables", "stock", "assets", "leave"} {
		o.fills(part, openingFiles[part]...)
	}
}

// books are the balances of the company by account, 0 left out.
func (o *openingSuite) books(until string) string {
	return o.text(`SELECT COALESCE(STRING_AGG(b.code||' '||b.amount,', ' ORDER BY b.code),'') FROM (SELECT LEFT(a.code,4) AS code,TRIM_SCALE(SUM(l.debit-l.credit)) AS amount FROM journal_lines l JOIN journal_entries e ON e.id=l.je_id JOIN accounts a ON a.id=l.account_id
		WHERE e.company_id=$1 AND e.status='POSTED' AND e.date<=$2::date GROUP BY a.code HAVING SUM(l.debit-l.credit)<>0) b`, o.company, until)
}

func (o *openingSuite) post(c *sweepClient) *httptest.ResponseRecorder {
	return c.do(http.MethodPost, openingPage+"/post", url.Values{"version": {o.version()}}, nil)
}

func (o *openingSuite) posts() {
	o.t.Helper()
	answer := o.post(o.budi)
	require.Equal(o.t, http.StatusSeeOther, answer.Code, "%.8000s", answer.Body)
}

const openedBooks = "1101 1000000, 1102 5000000, 1103 16000000, 1201 14300000, 1301 1833.33, 1501 24000000, 1502 -6000000, 2101 -4440000, 3100 -49161833.33, 4100 -700000"

// TestACompanyBeginsWithItsOpeningBalances: a draft of all parts is posted at once when it agrees, by somebody else, and
// what it makes is what the files say.
func TestACompanyBeginsWithItsOpeningBalances(t *testing.T) {
	onBothProfiles(t, func(t *testing.T, f *httpSuite, _ bool) {
		o := newOpeningSuite(f)
		f.user("reader", o.company, "finance.gl.view")
		f.user("clerk", o.company, "finance.gl.view", "finance.gl.edit")
		reader, clerk := f.signIn("reader"), f.signIn("clerk")
		page := func(c *sweepClient, path string) string { return o.page(c, path, http.StatusOK) }

		// Who may do what, and on which day.
		require.Contains(t, page(reader, openingPage), "There are no opening balances yet")
		require.Equal(t, http.StatusForbidden, reader.do(http.MethodPost, openingPage, url.Values{"day": {"2025-06-30"}}, nil).Code)
		for _, day := range []string{"", "2025-06-29", "2099-12-31"} {
			answer := o.anna.do(http.MethodPost, openingPage, url.Values{"day": {day}}, nil)
			require.Equal(t, http.StatusUnprocessableEntity, answer.Code)
			require.Contains(t, answer.Body.String(), "Choose the last day of a month that is over")
		}
		o.does(o.anna, openingPage, url.Values{"day": {"2025-06-30"}})
		require.Equal(t, http.StatusConflict, o.anna.do(http.MethodPost, openingPage, url.Values{"day": {"2025-05-31"}}, nil).Code, "one at a time")
		require.Equal(t, http.StatusForbidden, clerk.do(http.MethodGet, openingPage+"/parts/leave", nil, nil).Code, "leave is the business of the personnel department")
		require.Equal(t, http.StatusOK, clerk.do(http.MethodGet, openingPage+"/parts/stock", nil, nil).Code)
		require.Equal(t, http.StatusNotFound, clerk.do(http.MethodGet, openingPage+"/parts/nothing", nil, nil).Code)
		for part := range openingFiles {
			template := o.anna.do(http.MethodGet, openingPage+"/parts/"+part+"/template?format=csv", nil, nil)
			require.Equal(t, http.StatusOK, template.Code)
			answer := o.file(o.anna, part, strings.Split(strings.TrimSpace(strings.TrimPrefix(template.Body.String(), "\ufeff")), "\n")...)
			require.Equal(t, http.StatusUnprocessableEntity, answer.Code)
			require.Contains(t, answer.Body.String(), "This is the example of the template", "the headings are understood: %s", part)
		}

		// Files with something wrong change nothing, and say what it is.
		for part, wrong := range map[string]struct{ line, why string }{
			"accounts":    {"9999@,x,1,", "There is no active account"},
			"receivables": {"PT@,LAMA-3,2025-07-01,,,,5", "The invoice is dated after the opening day"},
			"payables":    {"XX@,F/78,2025-06-01,,5", "There is no supplier"},
			"stock":       {"G@,SUSU@,,,,1,5", "This product is tracked by lot"},
			"assets":      {"VAN-2,Mobil,MOBIL,2024-07-01,100,101", "There is more depreciation than the cost"},
			"leave":       {"K@,TAHUNAN,2023,12,5", "The year has to be that of the day or the next one"},
			"banks":       {"1-1,5", "There is no bank account"},
		} {
			answer := o.file(o.anna, part, append(openingFiles[part][:2:2], wrong.line)...)
			require.Equal(t, http.StatusUnprocessableEntity, answer.Code, part)
			require.Contains(t, answer.Body.String(), wrong.why)
			require.Contains(t, answer.Body.String(), "1 rows are wrong, so the file was not stored")
			require.Contains(t, page(o.anna, openingPage+"/parts/"+part), "0 rows")
		}
		for line, why := range map[string]string{
			"G@,MESIN@,,,S1,2,5":                                   "needs a serial number for each unit",
			"G@,BAUT@,L1,,,2,5":                                    "is not tracked by lot",
			"G@,BAUT@,,,,2,":                                       "Give the value or the unit cost",
			"G@,BAUT@,,,,10,1\nG@,BAUT@,,,,10,1":                   "has this one already",
			"G@,MESIN@,,,\"S1,S1\",2,5":                            "is there twice or is known already",
			"G@,NONE@,,,,2,5":                                      "There is no active product",
			"X@,BAUT@,,,,2,5":                                      "There is no warehouse",
			"G@,BAUT@,,2030-01-01,,2,5":                            "An expiry date belongs to a lot",
			"G@,BAUT@,,,,99999999999,5":                            "is too large",
			"G@,BAUT@,,,,0.0001,999999999999":                      "The value, or that of one unit, is too large",
			"G@,SUSU@,A,,,6000000000,5\nG@,SUSU@,B,,,6000000000,5": "There is too much of this product in that warehouse",
		} {
			answer := o.file(o.anna, "stock", openingFiles["stock"][0], line)
			require.Equal(t, http.StatusUnprocessableEntity, answer.Code, line)
			require.Contains(t, answer.Body.String(), why, line)
		}
		for line, why := range map[string]string{
			"PT@,L-1,2025-06-01,,USD,,5":              "Give the rate, or the amount in the old books",
			"PT@,L-1,2025-06-01,,,2,5":                "An invoice in the currency of the company has no rate",
			"PT@,L-1,2025-06-01,,,,-5":                "cannot be less than zero",
			"PT@,L-1,2025-06-01,2025-05-01,,,5":       "It is due before its date",
			"PT@,L-1,2025-06-01,,XXQ,2,5":             "is not known",
			"PT@,,2025-06-01,,,,5":                    "Invoice number is needed",
			"PT@,L-1,2025-06-01,,USD,16000,900000000": "It is worth too much in the currency of the company",
			"PT@,L-1,2025-06-01,,USD,99999999999,1":   "is too large",
			"PT@,L-1,2025-06-01,,,,9999999999999":     "is too large",
		} {
			answer := o.file(o.anna, "receivables", openingFiles["receivables"][0], line)
			require.Equal(t, http.StatusUnprocessableEntity, answer.Code, line)
			require.Contains(t, answer.Body.String(), why, line)
		}

		// The parts do not agree yet. Budi cannot post it, and the page says why.
		for _, part := range []string{"accounts", "banks", "receivables", "payables", "assets", "leave"} {
			o.fills(part, openingFiles[part]...)
		}
		o.fills("stock", openingFiles["stock"][:4]...)
		require.Contains(t, page(o.budi, openingPage), "Account 1301"+o.x+": the trial balance and its details differ")
		refused := o.post(o.budi)
		require.Equal(t, http.StatusConflict, refused.Code)
		require.Contains(t, refused.Body.String(), "It cannot be posted yet")
		require.Empty(t, o.books("2100-01-01"))
		require.Zero(t, f.id(`SELECT COUNT(*) FROM ar_invoices WHERE company_id=$1`, o.company))

		// Two differences that make up for each other leave nothing on the account for opening balances, and are differences.
		o.fills("stock", openingFiles["stock"]...)
		moved := strings.NewReplacer("1201@,Piutang usaha,14300000", "1201@,Piutang usaha,14300500", "1301@,Persediaan,1833.33", "1301@,Persediaan,1333.33").Replace(strings.Join(openingFiles["accounts"], "\n"))
		o.fills("accounts", moved)
		require.Equal(t, http.StatusConflict, o.post(o.budi).Code)
		require.Empty(t, o.books("2100-01-01"))
		o.fills("accounts", openingFiles["accounts"]...)
		o.fills("stock", openingFiles["stock"][:4]...)

		// One row by hand, one mistake first. The same record twice is one row.
		stale := o.version()
		row := url.Values{"version": {stale}, "f_warehouse": {"G" + o.x}, "f_product": {"MESIN" + o.x}, "f_serials": {"S1\nS2"}, "f_quantity": {"3"}, "f_value": {"499"}}
		answer := o.anna.do(http.MethodPost, openingPage+"/parts/stock", row, nil)
		require.Equal(t, http.StatusUnprocessableEntity, answer.Code)
		require.Contains(t, answer.Body.String(), "needs a serial number for each unit")
		require.Contains(t, answer.Body.String(), `value="499"`, "what was typed is still there")
		row.Set("f_quantity", "2")
		o.does(o.anna, openingPage+"/parts/stock", row)
		require.Equal(t, http.StatusConflict, o.anna.do(http.MethodPost, openingPage+"/parts/stock", row, nil).Code, "somebody has changed it since")
		row.Set("version", o.version())
		row.Set("f_value", "500")
		o.does(o.anna, openingPage+"/parts/stock", row)
		require.EqualValues(t, 4, f.id(`SELECT COUNT(*) FROM opening_stock WHERE company_id=$1`, o.company))

		// Whoever has changed it last does not post it.
		mine := page(o.anna, openingPage)
		require.Contains(t, mine, "somebody else has to post it")
		_, offered := formTo(t, mine, openingPage+"/post")
		require.False(t, offered)
		require.Equal(t, http.StatusForbidden, o.post(o.anna).Code)
		require.Equal(t, http.StatusForbidden, reader.do(http.MethodPost, openingPage+"/post", url.Values{"version": {o.version()}}, nil).Code)
		require.Equal(t, http.StatusConflict, o.budi.do(http.MethodPost, openingPage+"/post", url.Values{"version": {stale}}, nil).Code, "he has looked at something else")
		_, offered = formTo(t, page(o.budi, openingPage), openingPage+"/post")
		require.True(t, offered)
		require.Equal(t, 1, f.atOnce("budi", openingPage+"/post", url.Values{"version": {o.version()}}))

		// The books are those of the files, and nothing is left on the account for opening balances.
		require.Equal(t, openedBooks, o.books("2025-06-30"))
		require.Equal(t, openedBooks, o.books("2100-01-01"))
		require.Empty(t, o.books("2025-06-29"))
		require.EqualValues(t, 5, f.id(`SELECT COUNT(*) FROM journal_entries WHERE company_id=$1`, o.company))
		require.Equal(t, "one_person_did_both false, stock 4", f.text(`SELECT 'one_person_did_both '||(meta->>'one_person_did_both')||', stock '||(meta->>'stock') FROM audit_logs WHERE company_id=$1 AND action='opening_balance.post'`, o.company))
		require.Equal(t, "BAUT 10@100.0000, MESIN 2@250.0000, SUSU 5@66.6660", f.text(`SELECT STRING_AGG(REPLACE(p.sku,$2,'')||' '||TRIM_SCALE(b.qty)||'@'||b.avg_cost,', ' ORDER BY p.sku) FROM inventory_balances b JOIN products p ON p.id=b.product_id WHERE b.warehouse_id=$1::bigint AND b.qty<>0`, o.warehouse, o.x))
		require.Equal(t, "2025-06-30", f.text(`SELECT STRING_AGG(DISTINCT (posted_at AT TIME ZONE 'UTC')::date::text,',') FROM inventory_tx WHERE warehouse_id=$1::bigint`, o.warehouse))
		require.Equal(t, "L1 3 2030-01-31, L2 2 2031-01-31", f.text(`SELECT STRING_AGG(lot_number||' '||TRIM_SCALE(qty_on_hand)||' '||expiry_date,', ' ORDER BY lot_number) FROM inventory_lots WHERE warehouse_id=$1::bigint`, o.warehouse))
		require.EqualValues(t, 2, f.id(`SELECT COUNT(*) FROM inventory_serials WHERE warehouse_id=$1::bigint AND status='IN_STOCK'`, o.warehouse))
		require.Equal(t, "5000000.00, 1000.00", f.text(`SELECT STRING_AGG(initial_balance::text,', ' ORDER BY id) FROM bank_accounts WHERE company_id=$1`, o.company))
		require.Equal(t, "12.00 5.00", f.text(`SELECT b.entitled||' '||b.used FROM hr_leave_balances b JOIN hr_employees e ON e.id=b.employee_id WHERE e.company_id=$1 AND b.year=2025`, o.company))

		// It cannot be changed any more, and each part can still be read.
		after := page(o.anna, openingPage)
		require.Contains(t, after, "it cannot be changed any more")
		require.Contains(t, after, "Close all months up to 30 Jun 2025")
		f.exec(`UPDATE accounting_periods SET status='SOFT_CLOSED' WHERE company_id=$1 AND start_date='2025-06-01'`, o.company)
		require.NotContains(t, page(o.anna, openingPage), "Close all months")
		for part := range openingFiles {
			require.Equal(t, http.StatusConflict, o.file(o.anna, part, openingFiles[part]...).Code, part)
			require.Equal(t, http.StatusConflict, o.anna.do(http.MethodPost, openingPage+"/parts/"+part+"/remove", url.Values{"version": {o.version()}, "row": {"all"}}, nil).Code, part)
			body := page(o.anna, openingPage+"/parts/"+part)
			require.NotContains(t, body, "<textarea")
			require.NotContains(t, body, `name="version"`)
		}
		require.Contains(t, page(reader, openingPage+"/parts/receivables"), "LAMA-1")

		// Nothing of it for another company.
		other, _, _ := f.company("Z")
		f.user("zoe", other, openingRights...)
		zoe := f.signIn("zoe")
		require.NotContains(t, page(zoe, openingPage), "Posted")
		require.Equal(t, http.StatusNotFound, zoe.do(http.MethodGet, openingPage+"/parts/stock", nil, nil).Code)
		require.Equal(t, http.StatusNotFound, zoe.do(http.MethodPost, openingPage+"/undo", url.Values{"reason": {"x"}}, nil).Code)
	})
}

// TestTheLastDayOfAFiscalYearHasNoResult: what was earned until then is equity.
func TestTheLastDayOfAFiscalYearHasNoResult(t *testing.T) {
	o := newOpeningSuite(newHTTPSuite(t))
	o.does(o.anna, openingPage, url.Values{"day": {"2024-12-31"}})
	answer := o.file(o.anna, "accounts", openingFiles["accounts"]...)
	require.Equal(t, http.StatusUnprocessableEntity, answer.Code)
	require.Contains(t, answer.Body.String(), "goes to the account for earnings of earlier years (equity)")
	// A draft for another day is looked at again when its day changes.
	o.does(o.anna, openingPage+"/day", url.Values{"version": {o.version()}, "day": {"2025-06-30"}})
	o.fills("accounts", openingFiles["accounts"]...)
	o.does(o.anna, openingPage+"/day", url.Values{"version": {o.version()}, "day": {"2024-12-31"}})
	page := o.page(o.anna, openingPage, http.StatusOK)
	require.Contains(t, page, "1 rows are wrong in Trial balance")
	require.Contains(t, page, "There is no open period for that day")
	require.Equal(t, http.StatusConflict, o.post(o.budi).Code)
}

// TestOnePersonCanPostIfTheCompanySaysSo, for a draft that is changed after that. The audit trail says that one did both.
func TestOnePersonCanPostIfTheCompanySaysSo(t *testing.T) {
	o := newOpeningSuite(newHTTPSuite(t))
	o.fillAll()
	let := url.Values{"one_person": {"yes"}}
	require.Equal(t, http.StatusForbidden, o.budi.do(http.MethodPost, openingPage+"/one-person", let, nil).Code, "that needs the right to change the company")
	require.Equal(t, http.StatusForbidden, o.post(o.anna).Code)
	o.does(o.anna, openingPage+"/one-person", let)
	require.EqualValues(t, 1, o.id(`SELECT COUNT(*) FROM audit_logs WHERE company_id=$1 AND action='opening_balance.by_one'`, o.company))
	require.Equal(t, http.StatusForbidden, o.post(o.anna).Code, "not for what was changed before")
	o.fills("leave", openingFiles["leave"]...)
	answer := o.post(o.anna)
	require.Equal(t, http.StatusSeeOther, answer.Code, "%.5000s", answer.Body)
	require.Equal(t, "true", o.text(`SELECT meta->>'one_person_did_both' FROM audit_logs WHERE company_id=$1 AND action='opening_balance.post'`, o.company))
}

// TestOpeningRecordsLiveOn: they are paid, aged, depreciated, revalued and used like others, and neither tax nor sales
// know them. After that, nothing can be undone.
func TestOpeningRecordsLiveOn(t *testing.T) {
	onBothProfiles(t, func(t *testing.T, f *httpSuite, _ bool) {
		o := newOpeningSuite(f)
		o.fillAll()
		o.posts()
		get := func(path string) string { return o.page(o.anna, path, http.StatusOK) }
		invoice := func(table, number string) string {
			return f.text(`SELECT id::text FROM `+table+` WHERE company_id=$1 AND $2 IN (number,`+map[string]string{"ar_invoices": "number", "ap_invoices": "supplier_document_number"}[table]+`)`, o.company, number)
		}
		rupiah, dollars, bill := invoice("ar_invoices", "LAMA-1"), invoice("ar_invoices", "LAMA-2"), invoice("ap_invoices", "F/77")

		// The ageing of the day, by the days on the invoices.
		aged := get("/finance/ar/aging?as_of=2025-06-30")
		require.Contains(t, aged, "11.100.000") // 51 days
		require.Contains(t, aged, "3.200.000")  // not due
		require.NotContains(t, get("/finance/ar/aging?as_of=2025-06-29"), "11.100.000")
		require.Contains(t, get("/finance/ap/aging?as_of=2025-07-31"), "4.440.000")

		// The pages say what they are. Nobody voids, mails or taxes one alone.
		o.read(o.anna)
		body := get("/finance/ar/invoices/" + rupiah)
		require.Contains(t, body, "Opening balance: an invoice of the old books")
		for _, gone := range []string{"/void", "/email"} {
			require.NotContains(t, body, "/finance/ar/invoices/"+rupiah+gone)
			_, said := o.anna.tell("/finance/ar/invoices/"+rupiah+gone, url.Values{"reason": {"x"}})
			require.Contains(t, said, "came with the opening balances", gone)
		}
		require.Contains(t, get("/finance/ap/invoices/"+bill), "Opening balance: invoice F/77")
		_, said := o.anna.tell("/finance/ap/invoices/"+bill+"/void", url.Values{"reason": {"x"}})
		require.Contains(t, said, "came with the opening balances")
		require.EqualValues(t, 3, f.id(`SELECT (SELECT COUNT(*) FROM ar_invoices WHERE company_id=$1 AND status='POSTED')+(SELECT COUNT(*) FROM ap_invoices WHERE company_id=$1 AND status='POSTED')`, o.company))
		require.Equal(t, openedBooks, o.books("2100-01-01"))

		// Tax does not see them, by either way.
		month := f.id(`INSERT INTO tax_periods(company_id,accounting_period_id) SELECT $1,id FROM accounting_periods WHERE company_id=$1 AND start_date='2025-06-01' RETURNING id`, o.company)
		sources, err := tax.NewRepository(f.pool).ListPostedSources(t.Context(), o.company, month)
		require.NoError(t, err)
		require.Empty(t, sources)
		require.Zero(t, f.id(`SELECT COUNT(*) FROM tax_capture_outbox x WHERE x.source_type='AR_INVOICE' AND x.source_id=$1::bigint OR x.source_type='AP_INVOICE' AND x.source_id=$2::bigint`, rupiah, bill))

		// They are owed, so the customer owes them, the forecast has them and a batch can pay them. They were sold and bought
		// in the old books, so the reports of sales and purchases of these do not have them.
		forecast, err := forecasting.NewBooks(f.pool).Read(t.Context(), o.company, 0, time.Date(2025, 7, 1, 0, 0, 0, 0, time.UTC), time.Date(2025, 9, 1, 0, 0, 0, 0, time.UTC))
		require.NoError(t, err)
		require.Contains(t, fmt.Sprint(forecast.Flows), "LAMA-2")
		require.Contains(t, fmt.Sprint(forecast.Flows), "-4440000")
		owes, err := aging.OfCustomer(t.Context(), f.pool, o.company, f.id(`SELECT customer_id FROM ar_invoices WHERE id=$1::bigint`, rupiah), time.Date(2025, 6, 30, 0, 0, 0, 0, time.UTC))
		require.NoError(t, err)
		require.InDelta(t, 14300000, owes.Total(), 0.001)
		payable, err := sqlc.New(f.pool).TreasuryInvoicesToPay(t.Context(), sqlc.TreasuryInvoicesToPayParams{CompanyID: o.company, Currency: "IDR", Until: pgtype.Date{Time: shared.BusinessToday(), Valid: true}})
		require.NoError(t, err)
		require.Len(t, payable, 1)
		reports, year := reporting.NewReader(f.pool), reporting.Period{Word: reporting.Dates, From: "2025-01-01", Until: "2025-12-31"}
		rowsOf := func(dataset string, columns ...string) int {
			result, err := reports.Read(t.Context(), o.company, openingRights, reporting.Definition{Dataset: dataset, Columns: columns, Alone: true, Period: year})
			require.NoError(t, err)
			return result.Read
		}
		require.Zero(t, rowsOf("sales", "document")+rowsOf("purchases", "document"))
		require.Equal(t, 2, rowsOf("receivables", "document"))
		require.Equal(t, 1, rowsOf("payables", "document"))

		// Part of one and all of the other are paid. The dollars were worth 16,000 in the old books.
		f.exec(`INSERT INTO fx_daily_rates(base_currency,quote_currency,rate_date,rate,source,fetched_at) VALUES('IDR','USD','2025-07-10',16500,'MANUAL',NOW()),('IDR','USD','2025-07-31',16400,'MANUAL',NOW()) ON CONFLICT DO NOTHING`)
		t.Cleanup(func() { f.exec(`DELETE FROM fx_daily_rates WHERE rate_date IN ('2025-07-10','2025-07-31')`) })
		o.does(o.anna, "/finance/ar/payments", url.Values{"ar_invoice_id": {rupiah}, "amount": {"100000"}, "paid_at": {"2025-07-10"}, "method": {"TRANSFER"}})
		o.does(o.anna, "/finance/ar/payments", url.Values{"ar_invoice_id": {dollars}, "amount": {"50"}, "paid_at": {"2025-07-10"}, "method": {"TRANSFER"}})
		o.does(o.anna, "/finance/ap/payments", url.Values{"supplier_id": {f.text(`SELECT supplier_id::text FROM ap_invoices WHERE id=$1::bigint`, bill)}, "ap_invoice_id": {bill}, "amount": {"4440000"}, "allocation_amount": {"4440000"}, "paid_at": {"2025-07-10"}, "method": {"TRANSFER"}})
		require.Equal(t, "PAID", f.text(`SELECT status FROM ap_invoices WHERE id=$1::bigint`, bill))
		// 14,300,000 less 100,000 and 50 dollars at 16,000; 25,000 gained.
		require.Contains(t, o.books("2025-07-10"), "1201 13400000,")
		require.Contains(t, o.books("2025-07-10"), "8100 -25000")
		require.NotContains(t, o.books("2025-07-10"), "2101 ")

		// The van goes on with its thirteenth month, once. The opening month is done, also for a run that comes late.
		ledger := journals.NewService(journals.NewRepository(f.pool), shared.NewAuditLogger(f.pool), nil)
		_, err = fixedassets.NewService(f.pool, ledger).RunMonthlyDepreciation(t.Context(), time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC))
		require.NoError(t, err)
		require.Equal(t, openedBooks, o.books("2025-06-30"))
		for range 2 {
			_, err = fixedassets.NewService(f.pool, ledger).RunMonthlyDepreciation(t.Context(), time.Date(2025, 7, 1, 0, 0, 0, 0, time.UTC))
			require.NoError(t, err)
		}
		require.Contains(t, o.books("2025-07-31"), "1502 -6500000,")

		// 150 dollars and 1,000 on the bank at 16,400 at the end of July.
		o.does(o.anna, "/accounting/revaluations", url.Values{"period_id": {f.text(`SELECT ledger_period_of($1,'2025-07-31')::text`, o.company)}})
		require.Contains(t, o.books("2025-07-31"), "1103 16400000,")
		require.Contains(t, o.books("2025-07-31"), "1201 13460000,")

		// Goods leave at what they were worth.
		sheet := o.anna.do(http.MethodPost, "/inventory/adjustments", url.Values{"warehouse_id": {o.warehouse}, "note": {"rusak"}, "adjustment_at": {time.Now().Format(time.DateOnly)}}, nil).Header().Get("Location")
		o.does(o.anna, sheet+"/lines", url.Values{"product_id": {f.text(`SELECT id::text FROM products WHERE sku=$1`, "BAUT"+o.x)}, "qty": {"-2"}, "unit_cost": {""}, "note": {"x"}})
		o.does(o.anna, sheet+"/post", nil)
		require.Contains(t, o.books("2100-01-01"), "1301 1633.33,")

		// What was sold and bought in the old books is neither here.
		require.Zero(t, f.id(`SELECT COUNT(*) FROM tax_capture_outbox x JOIN ar_invoices i ON x.source_type='AR_INVOICE' AND x.source_id=i.id WHERE i.company_id=$1`, o.company))

		// Each part has been used, and each says so.
		blocked := get(openingPage)
		for _, why := range []string{"A payment of invoice", "LAMA-1", "A payment to the supplier for invoice", "F/77", "Depreciation, disposal or a change of asset", "VAN-1", "A movement of stock", "BAUT" + o.x, "A revaluation as of"} {
			require.Contains(t, blocked, why)
		}
		require.NotContains(t, blocked, "Leave of employee")
		before := o.books("2100-01-01")
		require.Equal(t, http.StatusConflict, o.anna.do(http.MethodPost, openingPage+"/undo", url.Values{"reason": {"x"}}, nil).Code)
		require.Equal(t, before, o.books("2100-01-01"))
	})
}

// TestOpeningBalancesAreUndoneAtOnce, while nothing has used them, and are posted again with the same rows.
func TestOpeningBalancesAreUndoneAtOnce(t *testing.T) {
	onBothProfiles(t, func(t *testing.T, f *httpSuite, _ bool) {
		o := newOpeningSuite(f)
		o.fillAll()
		o.posts()
		undo := url.Values{"reason": {"Salah berkas"}}
		require.Equal(t, http.StatusUnprocessableEntity, o.anna.do(http.MethodPost, openingPage+"/undo", url.Values{"reason": {" "}}, nil).Code)

		// The month is closed: like every entry it has to wait until that is open again.
		f.exec(`UPDATE accounting_periods SET status='SOFT_CLOSED' WHERE company_id=$1 AND start_date='2025-06-01'`, o.company)
		require.Contains(t, o.page(o.anna, openingPage, http.StatusOK), "The period of that day is closed")
		require.Equal(t, http.StatusConflict, o.anna.do(http.MethodPost, openingPage+"/undo", undo, nil).Code)
		f.exec(`UPDATE accounting_periods SET status='OPEN' WHERE company_id=$1 AND start_date='2025-06-01'`, o.company)

		// It waits for whoever has an invoice in hand.
		busy := f.hold(`SELECT 1 FROM ar_invoices WHERE company_id=$1 AND number='LAMA-1' FOR UPDATE`, o.company)
		waits := ask(o.anna, openingPage+"/undo", undo)
		f.waitForLock()
		busy()
		<-waits
		require.Equal(t, "UNDONE", f.text(`SELECT status FROM company_openings WHERE company_id=$1`, o.company))

		require.Empty(t, o.books("2100-01-01"))
		require.Empty(t, o.books("2025-06-30"))
		for _, table := range []string{"ar_invoices", "ap_invoices", "fixed_assets"} {
			require.Zero(t, f.id(`SELECT COUNT(*) FROM `+table+` WHERE company_id=$1`, o.company), table)
		}
		require.Zero(t, f.id(`SELECT COUNT(*) FROM hr_leave_balances b JOIN hr_employees e ON e.id=b.employee_id WHERE e.company_id=$1`, o.company))
		require.Zero(t, f.id(`SELECT COUNT(*) FROM inventory_balances WHERE warehouse_id=$1::bigint AND qty<>0`, o.warehouse)+f.id(`SELECT COUNT(*) FROM inventory_lots WHERE warehouse_id=$1::bigint AND qty_on_hand<>0`, o.warehouse)+f.id(`SELECT COUNT(*) FROM inventory_serials WHERE warehouse_id=$1::bigint AND status='IN_STOCK'`, o.warehouse))
		require.Equal(t, "0.00, 0.00", f.text(`SELECT STRING_AGG(initial_balance::text,', ' ORDER BY id) FROM bank_accounts WHERE company_id=$1`, o.company))
		require.NotContains(t, o.page(o.anna, "/finance/ar/aging?as_of=2025-06-30", http.StatusOK), "11.100.000")
		require.Contains(t, o.page(o.anna, openingPage, http.StatusOK), "Salah berkas")
		require.Equal(t, http.StatusNotFound, o.anna.do(http.MethodPost, openingPage+"/undo", undo, nil).Code)

		// The next draft has the same rows, and the numbers are free.
		o.does(o.anna, openingPage, url.Values{"day": {"2025-06-30"}})
		o.posts()
		require.Equal(t, openedBooks, o.books("2025-06-30"))
		require.Equal(t, "10@100.0000", f.text(`SELECT TRIM_SCALE(b.qty)||'@'||b.avg_cost FROM inventory_balances b JOIN products p ON p.id=b.product_id WHERE p.sku=$1`, "BAUT"+o.x))
		require.EqualValues(t, 2, f.id(`SELECT COUNT(*) FROM inventory_serials WHERE warehouse_id=$1::bigint AND status='IN_STOCK'`, o.warehouse))
	})
}

// TestUndoingAndUsingAtTheSameTime: either the opening is gone and nobody has paid, or it stands with the payment. The
// foreign keys would take a payment along with its invoice.
func TestUndoingAndUsingAtTheSameTime(t *testing.T) {
	o := newOpeningSuite(newHTTPSuite(t))
	o.fillAll()
	for round := range 4 {
		o.posts()
		invoice := o.text(`SELECT id::text FROM ar_invoices WHERE company_id=$1 AND number='LAMA-1'`, o.company)
		pay := url.Values{"ar_invoice_id": {invoice}, "amount": {"100000"}, "paid_at": {"2025-07-10"}, "method": {"TRANSFER"}}
		// Both wait for the invoice, in the order of the round.
		busy := o.hold(`SELECT 1 FROM ar_invoices WHERE id=$1::bigint FOR UPDATE`, invoice)
		var undone, paid <-chan string
		if round%2 == 0 {
			undone = ask(o.anna, openingPage+"/undo", url.Values{"reason": {"x"}})
			o.waitForLock()
			paid = ask(o.budi, "/finance/ar/payments", pay)
		} else {
			paid = ask(o.budi, "/finance/ar/payments", pay)
			o.waitForLock()
			undone = ask(o.anna, openingPage+"/undo", url.Values{"reason": {"x"}})
		}
		o.waitForLocks(2)
		busy()
		<-undone
		<-paid
		state := o.text(`SELECT (SELECT status FROM company_openings WHERE company_id=$1 ORDER BY id DESC LIMIT 1)||' '||(SELECT COUNT(*) FROM ar_payments p JOIN ar_invoices i ON i.id=p.ar_invoice_id WHERE i.company_id=$1)||' '||(SELECT COALESCE(SUM(l.debit-l.credit),0)::bigint FROM journal_lines l JOIN journal_entries e ON e.id=l.je_id WHERE e.company_id=$1 AND l.account_id=$2::bigint)`, o.company, o.account["1201"])
		if state == "POSTED 1 14200000" {
			require.Equal(t, 1, round%2, "the payment was second, and made")
			return // it stands from now on
		}
		require.Equal(t, "UNDONE 0 0", state, "round %d", round)
		require.Zero(t, round%2, "the payment was first, and is gone")
		o.does(o.anna, openingPage, url.Values{"day": {"2025-06-30"}})
	}
	t.Fatal("the payment never came first")
}

// TestFiveThousandInvoicesAndRowsOfStock are posted together, and undone, before the server cuts the request off.
func TestFiveThousandInvoicesAndRowsOfStock(t *testing.T) {
	o := newOpeningSuite(newHTTPSuite(t))
	const many = 5000
	products, invoices, stock := []string{"SKU,Name,Category,Unit,Price"}, []string{"Customer code,Invoice number,Invoice date,Open amount"}, []string{"Warehouse code,SKU,Quantity,Value"}
	for i := range many {
		products = append(products, fmt.Sprintf("P%d-%s,Produk %d,K%s,U%s,1", i, o.x, i, o.x, o.x))
		invoices = append(invoices, fmt.Sprintf("PT@,LAMA-%d,2025-05-01,1000", i))
		stock = append(stock, fmt.Sprintf("G@,P%d-@,3,100", i))
	}
	o.bring(o.anna, "products", "5000 0 0 0", products...)
	o.does(o.anna, openingPage, url.Values{"day": {"2025-06-30"}})
	timed := func(what string, do func()) {
		t.Helper()
		started := time.Now()
		do()
		t.Logf("%s: %s", what, time.Since(started).Round(time.Millisecond))
		require.Less(t, time.Since(started), 110*time.Second, "%s: it would be stopped after 120", what)
	}
	timed("file of invoices", func() { o.fills("receivables", invoices...) })
	timed("file of stock", func() { o.fills("stock", stock...) })
	o.fills("accounts", "Account code,Debit,Credit", "1201@,5000000,", "1301@,500000,", "3100@,,5500000")
	timed("overview", func() {
		require.Contains(t, o.page(o.budi, openingPage, http.StatusOK), "Everything agrees and can be posted")
	})
	require.Equal(t, http.StatusUnprocessableEntity, o.file(o.anna, "stock", append(stock, "G@,BAUT@,1,1")...).Code)
	timed("post", o.posts)
	require.Equal(t, "1201 5000000, 1301 500000, 3100 -5500000", o.books("2025-06-30"))
	require.EqualValues(t, many, o.id(`SELECT COUNT(*) FROM inventory_balances WHERE warehouse_id=$1::bigint AND qty=3 AND avg_cost=33.3333`, o.warehouse))
	timed("undo", func() { o.does(o.anna, openingPage+"/undo", url.Values{"reason": {"x"}}) })
	require.Empty(t, o.books("2025-06-30"))
}

// TestNotesOnOpeningInvoices are an amount with a reason, and go to the account that somebody chooses. They have no tax.
func TestNotesOnOpeningInvoices(t *testing.T) {
	onBothProfiles(t, func(t *testing.T, f *httpSuite, _ bool) {
		o := newOpeningSuite(f)
		o.fillAll()
		o.posts()
		f.user("reader", o.company, "finance.ar.view", "finance.ap.view")
		reader := f.signIn("reader")
		o.read(o.anna)
		dollars := f.text(`SELECT id::text FROM ar_invoices WHERE company_id=$1 AND number='LAMA-2'`, o.company)
		bill := f.text(`SELECT id::text FROM ap_invoices WHERE company_id=$1`, o.company)
		sold, owed := "/finance/ar/invoices/"+dollars, "/finance/ap/invoices/"+bill
		for page, path := range map[string]string{sold: "/credit-note", owed: "/debit-note"} {
			body := o.page(o.anna, page, http.StatusOK)
			require.Contains(t, body, "a tax note, if one is due, belongs to the old program")
			for _, not := range []string{"1201", "2101", "1301", "3900", "1102"} {
				require.NotContains(t, body, ">"+not+o.x+" ", "it has to agree with something else")
			}
			require.Contains(t, body, ">5100"+o.x+" ")
			_, offered := formTo(t, o.page(reader, page, http.StatusOK), page+path)
			require.False(t, offered)
			require.Equal(t, http.StatusForbidden, reader.do(http.MethodPost, page+path, url.Values{"amount": {"1"}, "account_id": {o.account["5100"]}, "reason": {"x"}}, nil).Code)
		}
		theirs, _, _ := f.company("N")
		foreign := f.id(`INSERT INTO accounts(code,name,type,company_id) VALUES($1,'x','EXPENSE',$2) RETURNING id`, "N"+o.x, theirs)
		for why, form := range map[string]url.Values{
			"The amount is more than the invoice":       {"amount": {"200.01"}, "account_id": {o.account["5100"]}, "reason": {"x"}},
			"The amount has to be more than zero":       {"amount": {"0"}, "account_id": {o.account["5100"]}, "reason": {"x"}},
			"Give a reason":                             {"amount": {"1"}, "account_id": {o.account["5100"]}, "reason": {" "}},
			"Choose an account that can take this note": {"amount": {"1"}, "account_id": {o.account["1201"]}, "reason": {"x"}},
		} {
			_, said := o.anna.tell(sold+"/credit-note", form)
			require.Contains(t, said, why)
		}
		require.Equal(t, http.StatusBadRequest, o.anna.do(http.MethodPost, sold+"/credit-note", url.Values{"amount": {"1"}, "account_id": {fmt.Sprint(foreign)}, "reason": {"x"}}, nil).Code)
		require.Zero(t, f.id(`SELECT COUNT(*) FROM ar_credit_notes WHERE company_id=$1`, o.company))

		// 50 of 200 dollars, at the 16,000 of the old books, and all that is owed to the supplier. A form sent twice counts once.
		form, _ := formTo(t, o.page(o.anna, sold, http.StatusOK), sold+"/credit-note")
		form.Set("amount", "50")
		form.Set("account_id", o.account["5100"])
		form.Set("reason", "Potongan 2024")
		first := o.anna.do(http.MethodPost, sold+"/credit-note", form, nil).Header().Get("Location")
		require.Contains(t, first, "/finance/ar/credit-notes/")
		o.anna.do(http.MethodPost, sold+"/credit-note", form, nil)
		require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM ar_credit_notes WHERE company_id=$1`, o.company))
		require.Equal(t, openedBooks, o.books("2100-01-01"), "a draft posts nothing")
		o.does(o.budi, first+"/post", nil)
		o.does(o.anna, owed+"/debit-note", url.Values{"amount": {"4440000"}, "account_id": {o.account["8100"]}, "reason": {"Dibebaskan"}})
		second := "/finance/ap/debit-notes/" + f.text(`SELECT id::text FROM ap_debit_notes WHERE company_id=$1`, o.company)
		o.does(o.budi, second+"/post", nil)
		after := o.books("2100-01-01")
		require.Contains(t, after, "1201 13500000,")
		require.Contains(t, after, "5100 800000")
		require.Contains(t, after, "8100 -4440000")
		require.NotContains(t, after, "2101 ")
		require.Contains(t, after, "4100 -700000", "revenue is as it was")
		require.Contains(t, o.page(o.anna, first, http.StatusOK), "5100"+o.x+" Beban")
		require.Contains(t, o.page(o.anna, second, http.StatusOK), "8100"+o.x+" Selisih kurs")
		require.Equal(t, "PAID", f.text(`SELECT status FROM ap_invoices WHERE id=$1::bigint`, bill))
		o.read(o.anna)
		_, said := o.anna.tell(sold+"/credit-note", url.Values{"amount": {"150.01"}, "account_id": {o.account["5100"]}, "reason": {"x"}})
		require.Contains(t, said, "The amount is more than the invoice less the notes that there are: 150.00")

		// Neither the tax of this month nor the reports of sales and purchases know them.
		require.Zero(t, f.id(`SELECT COUNT(*) FROM tax_capture_outbox x WHERE x.source_type='AR_CREDIT_NOTE' AND x.source_id IN (SELECT id FROM ar_credit_notes WHERE company_id=$1) OR x.source_type='AP_DEBIT_NOTE' AND x.source_id IN (SELECT id FROM ap_debit_notes WHERE company_id=$1)`, o.company))
		today := shared.BusinessToday()
		month := f.id(`INSERT INTO tax_periods(company_id,accounting_period_id) SELECT $1,id FROM accounting_periods WHERE company_id=$1 AND $2::date BETWEEN start_date AND end_date RETURNING id`, o.company, today.Format(time.DateOnly))
		sources, err := tax.NewRepository(f.pool).ListPostedSources(t.Context(), o.company, month)
		require.NoError(t, err)
		require.Empty(t, sources)
		for _, dataset := range []string{"sales", "purchases"} {
			result, err := reporting.NewReader(f.pool).Read(t.Context(), o.company, openingRights, reporting.Definition{Dataset: dataset, Columns: []string{"document"}, Alone: true, Period: reporting.Period{Word: reporting.Dates, From: today.Format(time.DateOnly), Until: today.Format(time.DateOnly)}})
			require.NoError(t, err)
			require.Zero(t, result.Read, dataset)
		}
		blocked := o.page(o.anna, openingPage, http.StatusOK)
		require.Contains(t, blocked, "A credit note on invoice")
		require.Contains(t, blocked, "A debit note on invoice")

		// An invoice of these books has lines, and its notes come of returns.
		f.exec(`INSERT INTO ar_invoices(number,customer_id,company_id,total,status,due_at,posted_at) SELECT 'BARU',customer_id,company_id,10,'POSTED',NOW(),NOW() FROM ar_invoices WHERE id=$1::bigint`, dollars)
		ours := "/finance/ar/invoices/" + f.text(`SELECT id::text FROM ar_invoices WHERE company_id=$1 AND number='BARU'`, o.company)
		_, offered := formTo(t, o.page(o.anna, ours, http.StatusOK), ours+"/credit-note")
		require.False(t, offered)
		_, said = o.anna.tell(ours+"/credit-note", url.Values{"amount": {"1"}, "account_id": {o.account["5100"]}, "reason": {"x"}})
		require.Contains(t, said, "only for invoices from the opening balances")
	})
}

// TestGoodsThatHaveMovedAreNotTakenOver: every movement since the opening day would have to be counted again.
func TestGoodsThatHaveMovedAreNotTakenOver(t *testing.T) {
	o := newOpeningSuite(newHTTPSuite(t))
	o.fillAll()
	sheet := o.anna.do(http.MethodPost, "/inventory/adjustments", url.Values{"warehouse_id": {o.warehouse}, "note": {"ditemukan"}, "adjustment_at": {time.Now().Format(time.DateOnly)}}, nil).Header().Get("Location")
	o.does(o.anna, sheet+"/lines", url.Values{"product_id": {o.text(`SELECT id::text FROM products WHERE sku=$1`, "BAUT"+o.x)}, "qty": {"5"}, "unit_cost": {"7"}, "note": {"x"}})
	o.does(o.anna, sheet+"/post", nil)
	const why = "This product has moved in that warehouse already"
	require.Contains(t, o.page(o.budi, openingPage, http.StatusOK), "1 rows are wrong in Stock")
	require.Contains(t, o.page(o.budi, openingPage+"/parts/stock", http.StatusOK), why)
	require.Equal(t, http.StatusConflict, o.post(o.budi).Code)
	answer := o.file(o.anna, "stock", openingFiles["stock"]...)
	require.Equal(t, http.StatusUnprocessableEntity, answer.Code)
	require.Contains(t, answer.Body.String(), why)
	require.Zero(t, o.id(`SELECT COUNT(*) FROM inventory_tx WHERE warehouse_id=$1::bigint AND ref_module='OPENING'`, o.warehouse))

	// The stock service says so itself, whoever asks.
	service := inventory.NewService(inventory.NewRepository(o.pool), nil, nil, inventory.ServiceConfig{}, nil)
	err := pgx.BeginFunc(t.Context(), o.pool, func(tx pgx.Tx) error {
		return service.PostOpeningTx(t.Context(), tx, time.Date(2025, 6, 30, 5, 0, 0, 0, time.UTC), []inventory.InboundInput{{Code: "OPEN-T" + o.suffix, WarehouseID: o.id(`SELECT $1::bigint`, o.warehouse), ProductID: o.id(`SELECT id FROM products WHERE sku=$1`, "BAUT"+o.x), Qty: 1, UnitCost: 1, RefID: uuid.NewString()}})
	})
	require.ErrorIs(t, err, inventory.ErrMovedBefore)
}

// TestAnOpeningHasItsOwnName in the ledger and in the codes of stock. Its number can come again, when the tables are made
// anew by going back to an earlier release and forward again; the entries of the one before are still there.
func TestAnOpeningHasItsOwnName(t *testing.T) {
	o := newOpeningSuite(newHTTPSuite(t))
	o.fillAll()
	o.posts()
	o.does(o.anna, openingPage+"/undo", url.Values{"reason": {"x"}})
	number, row := o.id(`SELECT id FROM company_openings WHERE company_id=$1`, o.company), o.id(`SELECT MIN(id) FROM opening_stock WHERE company_id=$1`, o.company)
	o.exec(`DELETE FROM company_openings WHERE company_id=$1`, o.company)
	o.exec(fmt.Sprintf(`ALTER TABLE company_openings ALTER COLUMN id RESTART WITH %d`, number))
	o.exec(fmt.Sprintf(`ALTER TABLE opening_stock ALTER COLUMN id RESTART WITH %d`, row))
	o.fillAll()
	o.exec(`SELECT setval(pg_get_serial_sequence(t,'id'),x.n) FROM (SELECT 'company_openings' AS t,(SELECT MAX(id) FROM company_openings) AS n UNION ALL SELECT 'opening_stock',(SELECT MAX(id) FROM opening_stock)) x`)
	require.Equal(t, number, o.id(`SELECT id FROM company_openings WHERE company_id=$1`, o.company))
	require.Equal(t, row, o.id(`SELECT MIN(id) FROM opening_stock WHERE company_id=$1`, o.company))
	o.posts()
	require.Equal(t, openedBooks, o.books("2025-06-30"))
}

// TestAFileKeepsTheOpening: undoing removes the records, and nothing would lead to their files any more.
func TestAFileKeepsTheOpening(t *testing.T) {
	o := newOpeningSuite(newHTTPSuiteFor(t, "full"))
	o.fillAll()
	o.posts()
	o.read(o.anna)
	undo := url.Values{"reason": {"x"}}
	for _, r := range []struct{ kind, table, why string }{{"ar-invoice", "ar_invoices", "first remove it from invoice"}, {"ap-invoice", "ap_invoices", "first remove it from supplier invoice"}, {"fixed-asset", "fixed_assets", "first remove it from asset"}} {
		record := filed{kind: r.kind, id: o.id(`SELECT MIN(id) FROM `+r.table+` WHERE company_id=$1`, o.company)}
		require.Equal(t, http.StatusSeeOther, o.anna.send(t, record.files(), "bukti.txt", "bukti", nil).Code)
		require.Contains(t, o.page(o.anna, openingPage, http.StatusOK), r.why)
		require.Equal(t, http.StatusConflict, o.anna.do(http.MethodPost, openingPage+"/undo", undo, nil).Code, r.kind)
		link := o.id(`SELECT id FROM document_links WHERE company_id=$1 AND target_module=$2 AND removed_at IS NULL`, o.company, r.kind)
		o.does(o.anna, fmt.Sprintf("%s/%d/remove", record.files(), link), url.Values{"reason": {"x"}})
		require.NotContains(t, o.page(o.anna, openingPage, http.StatusOK), r.why)
	}

	// Somebody attaches a file while it is undone. The file waits, and finds no invoice.
	record := filed{kind: "ar-invoice", id: o.id(`SELECT MIN(id) FROM ar_invoices WHERE company_id=$1`, o.company)}
	busy := o.hold(`SELECT 1 FROM ar_invoices WHERE company_id=$1 AND id=$2 FOR UPDATE`, o.company, record.id)
	undone, attached := ask(o.anna, openingPage+"/undo", undo), make(chan int, 1)
	o.waitForLock()
	go func() { attached <- o.budi.send(t, record.files(), "bukti.txt", "bukti", nil).Code }()
	o.waitForLocks(2)
	busy()
	<-undone
	require.Less(t, <-attached, 500)
	require.Equal(t, "UNDONE", o.text(`SELECT status FROM company_openings WHERE company_id=$1`, o.company))
	require.Zero(t, o.id(`SELECT COUNT(*) FROM document_links WHERE company_id=$1 AND removed_at IS NULL`, o.company))
}

// TestAnAssetWithoutDepreciationIsPointedOut, and can be posted: it may be right.
func TestAnAssetWithoutDepreciationIsPointedOut(t *testing.T) {
	o := newOpeningSuite(newHTTPSuite(t))
	o.fillAll()
	const doubt = "nothing has been depreciated"
	require.NotContains(t, o.page(o.budi, openingPage, http.StatusOK), doubt)
	head := openingFiles["assets"][0]
	o.fills("assets", head, "VAN-1,Mobil boks,MOBIL,2025-06-02,24000000,0")
	require.NotContains(t, o.page(o.budi, openingPage, http.StatusOK), doubt, "its first month is the opening month")
	o.fills("assets", head, "VAN-1,Mobil boks,MOBIL,2021-07-01,24000000,0")
	o.fills("accounts", strings.NewReplacer("1502@,Akumulasi,,6000000", "1502@,Akumulasi,,0", "49161833.33", "55161833.33").Replace(strings.Join(openingFiles["accounts"], "\n")))
	page := o.page(o.budi, openingPage, http.StatusOK)
	require.Contains(t, page, "In service since 01-07-2021, but "+doubt)
	require.Contains(t, page, "Everything agrees and can be posted")
	o.posts()
}
