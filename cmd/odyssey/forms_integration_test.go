//go:build integration

package main

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestNobodyHasToKnowTheNumberOfARow: forms offer customers, orders, receipts, warehouses, products and companies, take
// documents by their number, and keep what was entered when something is wrong.
func TestNobodyHasToKnowTheNumberOfARow(t *testing.T) {
	f := newHTTPSuite(t)
	company, customer, supplier := f.company("A")
	other, theirCustomer, theirSupplier := f.company("B")
	user, c := f.everything("clerk", company)
	f.controlAccounts()
	show := func(path string) string {
		t.Helper()
		w := c.do(http.MethodGet, path, nil, http.Header{"Accept": {"text/html"}})
		require.Equal(t, http.StatusOK, w.Code, path)
		return w.Body.String()
	}
	order := func(number string, company, customer int64) int64 {
		return f.id(`INSERT INTO sales_orders(doc_number,company_id,customer_id,order_date,status,currency,subtotal,tax_amount,total_amount,created_by) VALUES($1,$2,$3,CURRENT_DATE,'CONFIRMED','IDR',1000,0,1000,$4) RETURNING id`, number+f.suffix, company, customer, user)
	}
	ours, theirs := order("SO-1-", company, customer), order("SO-2-", other, theirCustomer)
	second := f.id(`INSERT INTO customers(code,name,company_id,created_by) VALUES($1,'Second',$2,$3) RETURNING id`, "C2"+f.suffix, company, user)

	page := show("/finance/ar/invoices/new")
	require.Contains(t, page, "SO-1-"+f.suffix+" — ")
	require.NotContains(t, page, "SO-2-"+f.suffix)
	require.NotContains(t, page, fmt.Sprintf(`<option value="%d"`, theirCustomer))
	invoice := func(customer int64, order, number string) (int, string) {
		return c.tell("/finance/ar/invoices", url.Values{"customer_id": {fmt.Sprint(customer)}, "order": {order}, "number": {number}, "total": {"1250.50"}, "due_date": {"2027-01-31"}, "currency": {"IDR"}})
	}
	for text, says := range map[string]string{"SO-2-" + f.suffix: "There is no document", "nothing": "There is no document nothing"} {
		code, body := invoice(customer, text, "F-1"+f.suffix)
		require.Equal(t, http.StatusBadRequest, code)
		require.Contains(t, body, says)
		require.Contains(t, body, `value="1250.50"`, "what was entered stays")
		require.Contains(t, body, fmt.Sprintf(`<option value="%d" selected>`, customer))
	}
	_, body := invoice(second, "SO-1-"+f.suffix, "F-1"+f.suffix)
	require.Contains(t, body, "This order is of another customer")
	code, body := invoice(customer, "so-1-"+f.suffix+" — Whoever", "F-1"+f.suffix)
	require.Equal(t, http.StatusSeeOther, code, body)
	require.Equal(t, ours, f.id(`SELECT so_id FROM ar_invoices WHERE number=$1`, "F-1"+f.suffix))
	code, body = invoice(second, "", "F-2"+f.suffix)
	require.Equal(t, http.StatusSeeOther, code, body)
	require.NotZero(t, theirs)

	// A supplier invoice from what was ordered or received.
	branch := f.id(`INSERT INTO branches(company_id,code,name) VALUES($1,$2,'Pusat') RETURNING id`, company, "B"+f.suffix)
	warehouse := f.id(`INSERT INTO warehouses(branch_id,code,name) VALUES($1,$2,'Gudang besar') RETURNING id`, branch, "W"+f.suffix)
	unit := f.id(`INSERT INTO units(code,name) VALUES($1,'x') RETURNING id`, "U"+f.suffix)
	category := f.id(`INSERT INTO categories(code,name,company_id) VALUES($1,'x',$2) RETURNING id`, "K"+f.suffix, company)
	product := f.id(`INSERT INTO products(sku,name,category_id,unit_id,price,company_id) VALUES($1,'Baut',$2,$3,1,$4) RETURNING id`, "P"+f.suffix, category, unit, company)
	purchase := func(number string, company, supplier int64) int64 {
		id := f.id(`INSERT INTO pos(number,supplier_id,status,currency,company_id,approved_by,approved_at) VALUES($1,$2,'APPROVED','IDR',$3,$4,NOW()) RETURNING id`, number+f.suffix, supplier, company, user)
		f.exec(`INSERT INTO po_lines(po_id,product_id,qty,price) VALUES($1,$2,1,1000)`, id, product)
		return id
	}
	bought := purchase("PO-1-", company, supplier)
	purchase("PO-2-", other, theirSupplier)
	page = show("/finance/ap/invoices/new")
	require.Contains(t, page, "PO-1-"+f.suffix+" — ")
	require.NotContains(t, page, "PO-2-"+f.suffix)
	bill := func(source string) (int, string) {
		return c.tell("/finance/ap/invoices", url.Values{"source": {source}, "number": {"E" + f.suffix}, "due_date": {"2027-01-31"}})
	}
	code, body = bill("PO-2-" + f.suffix)
	require.Equal(t, http.StatusBadRequest, code)
	require.Contains(t, body, "There is no document PO-2-")
	require.Contains(t, body, `value="E`+f.suffix+`"`)
	code, body = bill("PO-1-" + f.suffix)
	require.Equal(t, http.StatusSeeOther, code, body)
	require.Equal(t, bought, f.id(`SELECT po_id FROM ap_invoices WHERE number=$1`, "E"+f.suffix))
	require.NotContains(t, show("/finance/ap/invoices/new"), "PO-1-"+f.suffix, "it has its invoice")

	// Billed in part, and that is posted: the rest can follow.
	f.exec(`UPDATE ap_invoice_lines SET quantity=quantity/2 WHERE ap_invoice_id=(SELECT id FROM ap_invoices WHERE number=$1)`, "E"+f.suffix)
	require.NotContains(t, show("/finance/ap/invoices/new"), "PO-1-"+f.suffix, "somebody works on it")
	f.exec(`UPDATE ap_invoices SET status='POSTED',posted_at=NOW() WHERE number=$1`, "E"+f.suffix)
	require.Contains(t, show("/finance/ap/invoices/new"), "PO-1-"+f.suffix)
	f.exec(`UPDATE ap_invoice_lines SET quantity=quantity*2 WHERE ap_invoice_id=(SELECT id FROM ap_invoices WHERE number=$1)`, "E"+f.suffix)
	require.NotContains(t, show("/finance/ap/invoices/new"), "PO-1-"+f.suffix, "all of it")

	// A receipt with the number of its order: the list says which is which. Two numbers that differ in case are two.
	same := purchase("DOC-", company, supplier)
	f.exec(`INSERT INTO grns(number,po_id,supplier_id,warehouse_id,status,received_at,note,company_id) VALUES($1,$2,$3,$4,'POSTED',NOW(),'',$5)`, "DOC-"+f.suffix, same, supplier, warehouse, company)
	page = show("/finance/ap/invoices/new")
	require.Contains(t, page, "DOC-"+f.suffix+" — S")
	require.Contains(t, page, "[GRN]")
	label := func(sign string) string {
		return "DOC-" + f.suffix + " — " + f.text(`SELECT name FROM suppliers WHERE id=$1`, supplier) + " [" + sign + "]"
	}
	code, body = c.tell("/finance/ap/invoices", url.Values{"source": {label("PO")}, "number": {"E2" + f.suffix}, "due_date": {"2027-01-31"}})
	require.Equal(t, http.StatusSeeOther, code, body)
	require.Equal(t, same, f.id(`SELECT COALESCE(po_id,0) FROM ap_invoices WHERE number=$1 AND grn_id IS NULL`, "E2"+f.suffix))
	small := order("so-1-", company, customer)
	_, body = invoice(customer, "So-1-"+f.suffix, "F-3"+f.suffix)
	require.Regexp(t, `write one of them exactly: (SO-1-\d+, so-1-\d+|so-1-\d+, SO-1-\d+)`, body)
	code, body = invoice(customer, "so-1-"+f.suffix, "F-3"+f.suffix)
	require.Equal(t, http.StatusSeeOther, code, body)
	require.Equal(t, small, f.id(`SELECT so_id FROM ar_invoices WHERE number=$1`, "F-3"+f.suffix))
	require.Contains(t, show("/finance/ap/exceptions?invoice="+url.QueryEscape(strings.Repeat("x — ", 20000))), "There is no document x")

	// Whoever may only look at invoices does not learn of orders and customers here.
	f.user("viewer", company, "finance.ar.view", "finance.ap.view")
	viewer := f.signIn("viewer")
	for _, path := range []string{"/finance/ar/invoices/new", "/finance/ap/invoices/new"} {
		body := viewer.do(http.MethodGet, path, nil, http.Header{"Accept": {"text/html"}}).Body.String()
		require.NotContains(t, body, "SO-1-"+f.suffix)
		require.NotContains(t, body, "DOC-"+f.suffix)
		require.NotContains(t, body, "Second")
	}
	require.Contains(t, show("/finance/ap/exceptions?invoice=nothing"), "There is no document nothing")
	show("/finance/ap/exceptions?invoice=E" + f.suffix)

	// The stock card of a product by its code.
	page = show("/inventory/stock-card")
	require.Contains(t, page, "Gudang besar")
	require.Contains(t, page, "P"+f.suffix+" — Baut")
	page = show(fmt.Sprintf("/inventory/stock-card?warehouse_id=%d&product=p%s", warehouse, f.suffix))
	require.Contains(t, page, fmt.Sprintf(`<option value="%d" selected>`, warehouse))
	require.Contains(t, page, `value="P`+f.suffix+` — Baut"`)
	require.NotContains(t, page, "There is no such product")
	require.Contains(t, show(fmt.Sprintf("/inventory/stock-card?warehouse_id=%d&product=nothing", warehouse)), "There is no such product")
	require.Contains(t, show(fmt.Sprintf("/inventory/stock-card?warehouse_id=%d&product_id=%d", warehouse, product)), `value="P`+f.suffix+` — Baut"`, "as other pages link to it")

	// Quality by the number of the receipt, the work order or the non-conformance.
	ncr := f.id(`INSERT INTO ncrs(company_id,number,title,description,source_type,category,severity,status,detected_by,created_by) VALUES($1,$2,'Retak','x','INTERNAL','PRODUCT','MINOR','OPEN',$3,$3) RETURNING id`, company, "NCR-"+f.suffix, user)
	require.Contains(t, show(fmt.Sprintf("/qms/capas/new?ncr_id=%d", ncr)), `value="NCR-`+f.suffix+`"`)
	capa := func(number string) string {
		_, body := c.tell("/qms/capas", url.Values{"title": {"Fix"}, "description": {"x"}, "source_type": {"NCR"}, "priority": {"LOW"}, "root_cause_method": {"FIVE_WHYS"}, "ncr": {number}})
		return body
	}
	require.Contains(t, capa("nothing"), "There is no document nothing")
	capa("NCR-" + f.suffix)
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM capas WHERE company_id=$1 AND ncr_id=$2`, company, ncr))
	loose := f.id(`INSERT INTO grns(number,supplier_id,warehouse_id,status,received_at,note,company_id) VALUES($1,$2,$3,'POSTED',NOW(),'',$4) RETURNING id`, "LOOSE-"+f.suffix, supplier, warehouse, company)
	require.NotZero(t, loose)
	page = show("/qms/inspections/new")
	require.Contains(t, page, "LOOSE-"+f.suffix+" — ", "a receipt without an order can be inspected, and has no invoice")
	require.Contains(t, page, "[GRN]")
	require.NotContains(t, show("/finance/ap/invoices/new"), "LOOSE-"+f.suffix)
	code, body = bill("DOC-" + f.suffix + " [WO]")
	require.Equal(t, http.StatusBadRequest, code)
	require.Contains(t, body, "There is no document DOC-", "a work order is none of them")
	require.Equal(t, http.StatusSeeOther, c.do(http.MethodGet, "/qms/holds?reference=nothing", nil, nil).Code)

	// Companies and accounts of an elimination by name.
	page = show("/eliminations/rules")
	require.Contains(t, page, fmt.Sprintf(`<option value="%d">A</option>`, company))
	require.NotContains(t, page, fmt.Sprintf(`<option value="%d">B</option>`, other))
	show("/board-packs")
	require.Regexp(t, `Satuan / Unit</dt><dd data-verbatim>x</dd>`, show(fmt.Sprintf("/masterdata/products/%d", product)))
	require.Regexp(t, `Cabang / Branch</dt><dd data-verbatim>Pusat</dd>`, show(fmt.Sprintf("/masterdata/warehouses/%d", warehouse)))
	require.Contains(t, show("/insights"), "Pusat")
}

// TestALinkLeadsToTheCompanyOfItsRecord: whoever works in several companies is offered to go to the one whose record a
// link names. Nobody else learns that there is one.
func TestALinkLeadsToTheCompanyOfItsRecord(t *testing.T) {
	onBothProfiles(t, func(t *testing.T, f *httpSuite, _ bool) {
		company, _, _ := f.company("Asal")
		other, customer, _ := f.company("Tujuan")
		both, c := f.everything("both", company)
		_, stranger := f.everything("one", company)
		f.exec(`INSERT INTO rbac_user_role_assignments(company_id,user_id,role_id) SELECT $1,user_id,role_id FROM rbac_user_role_assignments WHERE user_id=$2`, other, both)
		c.do(http.MethodPost, "/company/select", url.Values{"company_id": {fmt.Sprint(company)}}, nil)
		invoice := f.id(`INSERT INTO ar_invoices(number,customer_id,currency,total,subtotal,tax_amount,status,due_at,created_by) VALUES($1,$2,'IDR',1,1,0,'DRAFT',NOW(),$3) RETURNING id`, "L"+f.suffix, customer, both)
		path := fmt.Sprintf("/finance/ar/invoices/%d", invoice)
		html := http.Header{"Accept": {"text/html"}}

		w := stranger.do(http.MethodGet, path, nil, html)
		require.Equal(t, http.StatusNotFound, w.Code)
		require.NotContains(t, w.Body.String(), "Tujuan")
		require.NotContains(t, c.do(http.MethodGet, path, nil, http.Header{"Accept": {"application/json"}}).Body.String(), "Tujuan", "a script has nobody to ask")

		w = c.do(http.MethodGet, path+"?x=1", nil, html)
		require.Equal(t, http.StatusNotFound, w.Code)
		require.Contains(t, w.Body.String(), "Tujuan</strong>")
		require.Contains(t, w.Body.String(), `name="open" value="`+path+`?x=1"`)
		require.Equal(t, http.StatusBadRequest, c.do(http.MethodPost, "/finance/ar/invoices", url.Values{"customer_id": {fmt.Sprint(customer)}}, html).Code, "forms are refused as before")
		move := func(open string) string {
			return c.do(http.MethodPost, "/company/select", url.Values{"company_id": {fmt.Sprint(other)}, "open": {open}}, nil).Header().Get("Location")
		}
		for _, elsewhere := range []string{"//evil.test/x", "https://evil.test", `/\evil.test`, "/\t/evil.test", ""} {
			require.Equal(t, "/", move(elsewhere), elsewhere)
		}
		require.Equal(t, path+"?x=1", move(path+"?x=1"))
		w = c.do(http.MethodGet, path, nil, html)
		require.Equal(t, http.StatusOK, w.Code)
		require.Contains(t, w.Body.String(), "L"+f.suffix)
	})
}
