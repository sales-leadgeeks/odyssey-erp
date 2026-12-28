//go:build integration

package main

import (
	"bytes"
	"encoding/csv"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/xuri/excelize/v2"
)

// reportSuite is a company that has sold something, in two currencies.
type reportSuite struct {
	*httpSuite
	company, customer, product int64
}

func newReportSuite(f *httpSuite) *reportSuite {
	w := &reportSuite{httpSuite: f}
	w.company, w.customer, _ = w.httpSuite.company("A")
	w.product = w.goods(w.company, "007")
	return w
}

func (w *reportSuite) goods(company int64, sku string) int64 {
	unit := w.id(`INSERT INTO units(code,name) VALUES($1,'Pieces') RETURNING id`, "U"+w.suffix+sku)
	category := w.id(`INSERT INTO categories(code,name,company_id) VALUES($1,'Parts',$2) RETURNING id`, "K"+w.suffix+sku, company)
	return w.id(`INSERT INTO products(sku,name,category_id,unit_id,price,company_id) VALUES($1,'Nut / Bolt',$2,$3,1,$4) RETURNING id`, sku+w.suffix, category, unit, company)
}

// sold is an invoice with two lines whose shares of the rounded total are no whole cents.
func (w *reportSuite) sold(customer, product int64, currency, rate, day string) int64 {
	invoice := w.id(`INSERT INTO ar_invoices(number,customer_id,company_id,currency,subtotal,tax_amount,total,status,due_at,posted_at,base_currency,base_amount,fx_rate)
		SELECT 'RP-'||nextval('ar_invoices_id_seq')||$1,$2,c.company_id,$3,100.0100,11.0011,111.01,'POSTED',$5::date+30,$5::date,'IDR',ROUND(111.01*$4::numeric,2),$4::numeric FROM customers c WHERE c.id=$2 RETURNING id`, w.suffix, customer, currency, rate, day)
	w.exec(`INSERT INTO ar_invoice_lines(ar_invoice_id,product_id,description,quantity,unit_price,tax_pct,subtotal,tax_amount,total) VALUES($1,$2,'x',3,11.1133,11,33.3400,3.6674,37.0074),($1,$2,'y',1.5,44.4467,11,66.6700,7.3337,74.0037)`, invoice, product)
	return invoice
}

func (w *reportSuite) get(c *sweepClient, path string, want int) string {
	w.t.Helper()
	answer := c.do(http.MethodGet, path, nil, nil)
	require.Equal(w.t, want, answer.Code, "%s: %.300s", path, answer.Body)
	return answer.Body.String()
}

func (w *reportSuite) csv(c *sweepClient, query url.Values) [][]string {
	w.t.Helper()
	rows, err := csv.NewReader(strings.NewReader(w.get(c, "/reports/export.csv?"+query.Encode(), http.StatusOK))).ReadAll()
	require.NoError(w.t, err)
	return rows
}

// TestAReportShowsWhatItsReaderMaySee: on the page and in files, and nothing of another company.
func TestAReportShowsWhatItsReaderMaySee(t *testing.T) {
	onBothProfiles(t, func(t *testing.T, f *httpSuite, _ bool) {
		w := newReportSuite(f)
		other, stranger, _ := w.httpSuite.company("B")
		w.exec(`UPDATE customers SET name='=cmd|x' WHERE id=$1`, w.customer)
		w.sold(w.customer, w.product, "IDR", "1", "2026-03-31")
		w.sold(w.customer, w.product, "USD", "16000.5", "2026-03-02")
		w.sold(w.customer, w.product, "IDR", "1", "2026-04-01") // another month
		w.sold(stranger, w.goods(other, "008"), "IDR", "1", "2026-03-15")
		w.httpSuite.user("seller", w.company, "report.run", "finance.ar.view")
		w.httpSuite.user("clerk", w.company, "finance.ar.view")
		w.httpSuite.user("buyer", w.company, "report.run", "finance.ap.view")
		w.httpSuite.user("elsewhere", other, "report.run", "finance.ar.view")
		seller, clerk, buyer, elsewhere := w.signIn("seller"), w.signIn("clerk"), w.signIn("buyer"), w.signIn("elsewhere")

		query := url.Values{"dataset": {"sales"}, "c": {"customer", "sku", "product", "quantity", "net", "tax", "net_base"}, "period": {"dates"}, "from": {"2026-03-01"}, "until": {"2026-03-31"}, "sort": {"net"}}
		page := w.get(seller, "/reports/build?"+query.Encode(), http.StatusOK)
		require.Contains(t, page, "1.600.210,01") // 111.01 dollars less their tax, each at 16000.5
		require.Contains(t, page, `<span data-verbatim>Nut / Bolt</span>`, "the name of a product has no two languages")
		unit, sku := "U"+w.suffix+"007", "007"+w.suffix
		require.Equal(t, [][]string{
			{"No. / No.", "Pelanggan / Customer", "Kode produk / Product code", "Produk / Product", "Jumlah / Quantity", "Satuan dasar / Base unit", "Nilai tanpa pajak / Net", "Pajak / Tax", "Mata uang / Currency", "Nilai tanpa pajak, dikonversi (IDR) / Net, converted (IDR)"},
			{"1", "'=cmd|x", sku, "Nut / Bolt", "4.5", unit, "100.01", "11.00", "IDR", "100.01"},
			{"2", "'=cmd|x", sku, "Nut / Bolt", "4.5", unit, "100.01", "11.00", "USD", "1600210.01"},
			{"Total / Total", "", "", "", "9", unit, "100.01", "11.00", "IDR", "1600310.02"},
			{"Total / Total", "", "", "", "", "", "100.01", "11.00", "USD", ""},
		}, w.csv(seller, query))
		query.Set("alone", "1")
		each := w.csv(seller, query)
		require.Len(t, each, 7)
		require.Equal(t, []string{"1600310.02", "1600210.01"}, []string{each[5][9], w.text(`SELECT (i.base_amount-ROUND(ROUND(i.tax_amount,2)*i.base_amount/i.total,2))::text FROM ar_invoices i WHERE i.customer_id=$1 AND i.currency='USD'`, w.customer)}, "lines add up to what the ledger has of the document")
		query.Del("alone")

		answer := seller.do(http.MethodGet, "/reports/export.xlsx?"+query.Encode(), nil, nil)
		require.Equal(t, http.StatusOK, answer.Code)
		require.Contains(t, answer.Header().Get("Content-Disposition"), `filename="sales-by-customer-and-product-2026-03-31.xlsx"`)
		book, err := excelize.OpenReader(bytes.NewReader(answer.Body.Bytes()))
		require.NoError(t, err)
		rows, err := book.GetRows(book.GetSheetList()[0], excelize.Options{RawCellValue: true})
		require.NoError(t, err)
		require.Equal(t, []string{"Total / Total", "", "", "", "9", unit, "100.01", "11.00", "IDR", "1600310.02"}, rows[3])
		require.Equal(t, "=cmd|x", rows[1][1])
		require.EqualValues(t, 3, w.id(`SELECT COUNT(*) FROM audit_logs WHERE company_id=$1 AND action='report.export' AND entity_id='sales' AND (meta->>'rows')::int>0`, w.company), "somebody took three files")

		// Who may not see the data gets neither page nor file, and is not offered it.
		require.Contains(t, w.get(seller, "/", http.StatusOK), `href="/reports"`)
		require.NotContains(t, w.get(clerk, "/", http.StatusOK), `href="/reports"`)
		w.get(clerk, "/reports", http.StatusForbidden)
		w.get(clerk, "/reports/export.csv?"+query.Encode(), http.StatusForbidden)
		require.Contains(t, w.get(seller, "/reports", http.StatusOK), "/reports/build?dataset=sales")
		require.NotContains(t, w.get(buyer, "/reports", http.StatusOK), "dataset=sales")
		for _, path := range []string{"build", "export.csv", "export.xlsx"} {
			w.get(buyer, "/reports/"+path+"?"+query.Encode(), http.StatusForbidden)
			w.get(seller, "/reports/"+path+"?dataset=users&period=today&c=email", http.StatusNotFound)
		}
		query.Del("sort")
		strangers := w.csv(elsewhere, query)
		require.Len(t, strangers, 3)
		require.Equal(t, "008"+w.suffix, strangers[1][2])

		// What cannot be shown is said, on the page as with a file.
		query["c"] = append(query["c"], "password_hash")
		for _, path := range []string{"build", "export.csv"} {
			require.Contains(t, w.get(seller, "/reports/"+path+"?"+query.Encode(), http.StatusUnprocessableEntity), "are gone or have changed: password_hash")
		}
		query["c"], query["from"] = []string{"customer"}, []string{"2009-01-01"}
		require.Contains(t, w.get(seller, "/reports/export.xlsx?"+query.Encode(), http.StatusUnprocessableEntity), "looks back at most 5 years")
	})
}

// TestReportsOfPeopleHideFew until somebody who may decides otherwise.
func TestReportsOfPeopleHideFew(t *testing.T) {
	w := newReportSuite(newHTTPSuite(t))
	staff := func(department string, people int) {
		id := w.id(`INSERT INTO hr_departments(company_id,code,name) VALUES($1,$2,$2) RETURNING id`, w.company, department)
		for n := range people {
			w.exec(`INSERT INTO hr_employees(company_id,employee_number,name,email,department_id,hire_date,status) VALUES($1,$2||$3::int,'Person of '||$2,'',$4,'2020-01-01','ACTIVE')`, w.company, department, n, id)
		}
	}
	staff("Workshop", 7)
	staff("Kitchen", 3)
	staff("Law", 2)
	w.httpSuite.user("personnel", w.company, "report.run", "hr.reports.view")
	w.httpSuite.user("chief", w.company, "report.settings.manage")
	w.httpSuite.user("runner", w.company, "report.run", "hr.employee.view")
	c, chief := w.signIn("personnel"), w.signIn("chief")
	people := func(change ...string) (out []string) {
		t.Helper()
		query := url.Values{"dataset": {"headcount"}, "c": {"department", "people"}, "period": {"today"}}
		for i := 0; i < len(change); i += 2 {
			query.Set(change[i], change[i+1])
		}
		for _, row := range w.csv(c, query)[1:] {
			out = append(out, strings.Join(row[1:], " "))
		}
		return out
	}
	require.Equal(t, []string{"Kelompok kecil digabung / Small groups together 5", "Workshop 7", " 12"}, people())
	require.Empty(t, people("v.department", "Law", "h.department", "is"), "nobody finds them with a filter either")
	require.Contains(t, w.get(c, "/reports/build?dataset=headcount", http.StatusOK), "Groups of few people are put together")
	w.get(w.signIn("runner"), "/reports/build?dataset=headcount", http.StatusForbidden)
	require.NotContains(t, w.get(c, "/reports/build?dataset=contract-ends", http.StatusOK), `value="rows"`, "nor by counting names")

	const page = "/reports/settings"
	w.get(c, page, http.StatusForbidden)
	form, _ := formTo(t, w.get(chief, page, http.StatusOK), page)
	form.Set("smallest_group", "0")
	answer := chief.do(http.MethodPost, page, form, nil)
	require.Equal(t, http.StatusUnprocessableEntity, answer.Code)
	require.Contains(t, answer.Body.String(), "from 1 to 100")
	form.Set("smallest_group", "3")
	code, said := chief.tell(page, form)
	require.Equal(t, http.StatusSeeOther, code)
	require.Contains(t, said, "The settings were saved")
	answer = chief.do(http.MethodPost, page, form, nil)
	require.Equal(t, http.StatusConflict, answer.Code, "the page is from before")
	require.EqualValues(t, 1, w.id(`SELECT COUNT(*) FROM audit_logs WHERE company_id=$1 AND action='report.settings' AND meta->>'smallest_group'='3' AND meta->>'smallest_group_was'='5'`, w.company))
	require.Equal(t, []string{"Kelompok kecil digabung / Small groups together 5", "Workshop 7", " 12"}, people(), "two people are still few, and three would give them away")
	w.exec(`UPDATE hr_employees SET status='INACTIVE' WHERE company_id=$1 AND employee_number LIKE 'Law%'`, w.company)
	require.Equal(t, []string{"Kitchen 3", "Workshop 7", " 10"}, people())
}

// TestReportsAreNotInTheCore: v0.10-core serves what it did.
func TestReportsAreNotInTheCore(t *testing.T) {
	w := newReportSuite(newHTTPSuiteFor(t, "v0.10-core"))
	w.httpSuite.user("seller", w.company, "report.run", "finance.ar.view")
	c := w.signIn("seller")
	w.get(c, "/reports", http.StatusNotFound)
	require.NotContains(t, w.get(c, "/", http.StatusOK), `href="/reports"`)
	w.httpSuite.user("administrator", w.company, "org.view", "org.edit")
	require.NotContains(t, w.get(w.signIn("administrator"), "/settings/integrations", http.StatusOK), "Amazon S3")
}
