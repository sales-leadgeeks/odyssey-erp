//go:build integration

package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	apihttp "github.com/odyssey-erp/odyssey-erp/internal/api"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// read asks the API with a key.
func (d device) read(path string) (int, map[string]any) {
	d.f.t.Helper()
	r := httptest.NewRequest(http.MethodGet, path, nil)
	r.Header.Set("X-API-Key", d.key)
	d.f.peer++ // one address may ask 60 times a minute
	r.RemoteAddr = fmt.Sprintf("10.9.%d.%d:4000", d.f.peer/250, d.f.peer%250)
	w := httptest.NewRecorder()
	d.f.router.ServeHTTP(w, r)
	var answer map[string]any
	require.NoError(d.f.t, json.Unmarshal(w.Body.Bytes(), &answer), w.Body.String())
	return w.Code, answer
}

// keyOf gives a key that somebody has made.
func (f *httpSuite) keyOf(company, user int64, scopes ...string) device {
	d := f.device(company, fmt.Sprint("key", user, strings.Join(scopes, "")), scopes...)
	f.exec(`UPDATE api_keys SET created_by=$1 WHERE key_hash=$2`, user, apihttp.HashKey(d.key))
	return d
}

// one returns a record, and ids those of a list.
func (d device) one(path string, id int64) map[string]any {
	d.f.t.Helper()
	code, answer := d.read(fmt.Sprintf("/api/v2%s/%d", path, id))
	require.Equal(d.f.t, http.StatusOK, code, "%s/%d: %v", path, id, answer)
	return answer["data"].(map[string]any)
}

func (d device) ids(path string) (ids []int64, next string, more bool) {
	d.f.t.Helper()
	code, answer := d.read("/api/v2" + path)
	require.Equal(d.f.t, http.StatusOK, code, "%s: %v", path, answer)
	for _, record := range answer["data"].([]any) {
		ids = append(ids, int64(record.(map[string]any)["id"].(float64)))
	}
	return ids, answer["next"].(string), answer["more"].(bool)
}

var readScopes = []string{"sales.read", "receivables.read", "purchasing.read", "payables.read", "masterdata.read", "projects.read"}

// TestProgramsReadWhatTheyWereToldOf: cartons are ordered, leave, are billed and paid in part, and a program reads each of the
// documents, as the guide says.
func TestProgramsReadWhatTheyWereToldOf(t *testing.T) {
	f := newSalesSuite(t, "full")
	f.controlAccounts()
	cost := f.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Suite','EXPENSE') RETURNING id`, "COST"+f.suffix[8:])
	for _, key := range []string{"inventory.adjustment.inventory", "inventory.adjustment.loss", "inventory.adjustment.gain"} {
		f.exec(`INSERT INTO account_mappings(module,key,account_id,company_id) VALUES('INVENTORY',$1,$2,$3)`, key, cost, f.company)
	}
	f.exec(`INSERT INTO account_mappings(module,key,account_id,company_id) VALUES('AR','ar.return.cogs',$1,$2)`, cost, f.company)
	f.exec(`UPDATE customers SET email='buyer@example.test',phone='+62 21 555' WHERE id=$1`, f.customer)
	carton := f.further(f.c, f.bolt, "CTN", "7", "")
	f.found(f.bolt, "1000", "100")
	program := f.keyOf(f.company, f.seller, readScopes...)
	last := func(table string) int64 {
		return f.id(`SELECT COALESCE(MAX(id),0) FROM `+table+` WHERE company_id=$1`, f.company)
	}
	_, begin, more := program.ids("/invoices")
	require.False(t, more)

	form := f.order()
	for name, value := range map[string]string{"product": f.skuBolt, "quantity": "10", "unit": carton, "unit_price": "", "discount_percent": "", "tax_percent": "11", "line_note": "", "line_description": "", "fulfillment_warehouse_id": fmt.Sprint(f.warehouse)} {
		form[name] = []string{value}
	}
	f.press("/sales/orders", form)
	order := last("sales_orders")
	f.press(fmt.Sprintf("/sales/orders/%d/confirm", order), nil)
	_, ordered, _ := program.ids("/sales-orders")
	f.press("/delivery/orders", url.Values{"sales_order_id": {fmt.Sprint(order)}, "warehouse_id": {fmt.Sprint(f.warehouse)}, "delivery_date": {f.today}, "so_line_id[]": {f.text(`SELECT id::text FROM sales_order_lines WHERE sales_order_id=$1`, order)}, "product_id[]": {fmt.Sprint(f.bolt)}, "quantity[]": {"3"}, "unit[]": {carton}, "line_notes[]": {""}})
	delivery := last("delivery_orders")
	for _, step := range []string{"confirm", "ship", "complete"} {
		f.press(fmt.Sprintf("/delivery/orders/%d/%s", delivery, step), url.Values{"delivered_at": {f.today}})
	}
	f.press(fmt.Sprintf("/finance/ar/invoices/from-delivery/%d", delivery), url.Values{"due_date": {f.later}})
	invoice := last("ar_invoices")
	f.press(fmt.Sprintf("/finance/ar/invoices/%d/post", invoice), nil)
	f.press("/finance/ar/payments", url.Values{"amount": {"20000"}, "paid_at": {f.today}, "method": {"TRANSFER"}, "ar_invoice_id": {fmt.Sprint(invoice)}, "allocation_amount": {"20000"}, "currency": {"IDR"}})

	payment := last("ar_payments")

	// The answers are those of the guide, and every address in it is as the program has it.
	page, err := os.ReadFile("../../docs/guides/integrations.md")
	require.NoError(t, err)
	_, guide, _ := strings.Cut(string(page), "\n## Reading documents\n")
	guide, _, _ = strings.Cut(guide, "\n## ")
	ids := strings.NewReplacer("/invoices/7", fmt.Sprintf("/invoices/%d", invoice))
	examples := regexp.MustCompile("(?s)```http\nGET (\\S+)\n.*?```json\n(.*?)```").FindAllStringSubmatch(guide, -1)
	require.Len(t, examples, 2)
	for _, example := range examples {
		code, answer := program.read(ids.Replace(example[1]))
		require.Equal(t, http.StatusOK, code, answer)
		var said any
		require.NoError(t, json.Unmarshal([]byte(example[2]), &said))
		require.Empty(t, differs("", said, any(answer)), example[1])
	}
	_, missing := program.read("/api/v2/invoices/0")
	require.Contains(t, guide, `{"error": {"code": "Not Found", "message": "`+missing["error"].(map[string]any)["message"].(string)+`"}}`)
	_, described := program.read("/api/v2/openapi.json")
	paths, needs := described["paths"].(map[string]any), regexp.MustCompile(`scope (\S+), and the right (\S+) of .* begin with (\w+),`)
	rows := 0
	for path, operations := range paths {
		if path, one := strings.CutSuffix(path, "/{id}"); one {
			say := needs.FindStringSubmatch(operations.(map[string]any)["get"].(map[string]any)["description"].(string))
			require.NotNil(t, say, path)
			require.Contains(t, guide, fmt.Sprintf("| `%s` | `%s` | `%s` | `%s` |\n", strings.TrimPrefix(path, "/api/v2"), say[3], say[1], say[2]))
			require.Contains(t, f.see(apihttp.PagePath), "<code data-verbatim>"+strings.TrimPrefix(path, "/api/v2")+"</code>")
			rows++
		}
	}
	for _, event := range apihttp.Events {
		kind, _, _ := strings.Cut(event.Type, ".")
		require.Contains(t, guide, "| `"+kind+"` |", "an event is about something that nobody can read")
	}
	require.Equal(t, 13, rows)
	// Every field of an answer is described, and nothing else.
	schemas := described["components"].(map[string]any)["schemas"].(map[string]any)
	fields := func(schema string, answer map[string]any) {
		t.Helper()
		properties := schemas[schema].(map[string]any)["properties"].(map[string]any)
		for name := range answer {
			require.Contains(t, properties, name, schema)
		}
		require.Len(t, answer, len(properties), schema)
	}

	got := program.one("/invoices", invoice)
	fields("Invoice", got)
	require.Equal(t, "26260.5000 2888.6600 29149.16 9149.1600 POSTED", fmt.Sprint(got["subtotal"], " ", got["tax"], " ", got["total"], " ", got["open"], " ", got["status"]))
	line := got["lines"].([]any)[0].(map[string]any)
	fields("BillLine", line)
	require.Equal(t, map[string]any{"unit": carton, "quantity": "3.0000", "price": "8753.5000"}, line["written"])
	require.Equal(t, "21.0000", line["base"].(map[string]any)["quantity"])
	require.Equal(t, map[string]any{"id": float64(order), "number": f.text(`SELECT doc_number FROM sales_orders WHERE id=$1`, order)}, got["order"])
	require.Equal(t, map[string]any{"id": float64(payment), "number": f.text(`SELECT number FROM ar_payments WHERE id=$1`, payment), "amount": "20000.0000"}, got["payments"].([]any)[0])
	got = program.one("/sales-orders", order)
	fields("Order", got)
	require.Equal(t, "21.0000", got["lines"].([]any)[0].(map[string]any)["delivered"])
	got = program.one("/deliveries", delivery)
	fields("Delivery", got)
	require.Equal(t, map[string]any{"unit": carton, "quantity": "3.0000"}, got["lines"].([]any)[0].(map[string]any)["written"])
	got = program.one("/products", f.bolt)
	fields("Product", got)
	require.Equal(t, []any{map[string]any{"unit": carton, "numerator": 7.0, "denominator": 1.0, "buys": true, "sells": true, "active": true}}, got["units"])
	got = program.one("/customers", f.customer)
	fields("Customer", got)
	require.Equal(t, "buyer@example.test", got["email"])
	// Nobody learns these from a document.
	for path, id := range map[string]int64{"/invoices": invoice, "/sales-orders": order, "/deliveries": delivery, "/payments": payment} {
		require.NotContains(t, fmt.Sprint(program.one(path, id)), "buyer@example.test")
		require.NotContains(t, fmt.Sprint(program.one(path, id)), "+62 21 555")
	}

	// What was there before is not told again; a delivery and a payment of a part are changes of the order and the invoice.
	found, next, more := program.ids("/invoices?cursor=" + begin)
	require.Equal(t, []int64{invoice}, found)
	require.False(t, more)
	found, _, _ = program.ids("/sales-orders?cursor=" + ordered)
	require.Equal(t, []int64{order}, found)
	found, next, _ = program.ids("/invoices?cursor=" + next)
	require.Empty(t, found)
	f.press("/finance/ar/payments", url.Values{"amount": {"1000"}, "paid_at": {f.today}, "method": {"TRANSFER"}, "ar_invoice_id": {fmt.Sprint(invoice)}, "allocation_amount": {"1000"}, "currency": {"IDR"}})
	found, _, _ = program.ids("/invoices?cursor=" + next)
	require.Equal(t, []int64{invoice}, found)
	require.Equal(t, "8149.1600", program.one("/invoices", invoice)["open"])
}

// differs says where an answer does not look like its example: another field, or another kind of value.
func differs(at string, want, got any) (where []string) {
	kinds := []*regexp.Regexp{regexp.MustCompile(`^-?\d+\.\d+$`), regexp.MustCompile(`^\d{4}-\d\d-\d\d$`), regexp.MustCompile(`^\d{4}-\d\d-\d\dT[\d:.]+[+-]\d\d:\d\d$`), regexp.MustCompile(`^\d+-\d+$`), regexp.MustCompile(`^$`), regexp.MustCompile(`.`)}
	switch w := want.(type) {
	case map[string]any:
		g, ok := got.(map[string]any)
		if !ok {
			return []string{at + ": no object"}
		}
		for name := range g {
			if _, ok := w[name]; !ok {
				where = append(where, at+"."+name+" is not in the example")
			}
		}
		for name, value := range w {
			if answered, ok := g[name]; !ok {
				where = append(where, at+"."+name+" is not in the answer")
			} else {
				where = append(where, differs(at+"."+name, value, answered)...)
			}
		}
		return where
	case []any:
		g, ok := got.([]any)
		if !ok || len(w) != len(g) {
			return []string{fmt.Sprintf("%s: %d in the example, and %v", at, len(w), got)}
		}
		for i := range w {
			where = append(where, differs(fmt.Sprintf("%s[%d]", at, i), w[i], g[i])...)
		}
		return where
	case string:
		g, ok := got.(string)
		of := func(s string) int {
			return slices.IndexFunc(kinds, func(r *regexp.Regexp) bool { return r.MatchString(s) })
		}
		if ok && of(w) == of(g) {
			return nil
		}
	case nil:
		if got == nil {
			return nil
		}
	default:
		if fmt.Sprintf("%T", want) == fmt.Sprintf("%T", got) {
			return nil
		}
	}
	return []string{fmt.Sprintf("%s: %v in the example, and %v", at, want, got)}
}

// TestAKeyReadsWhatItsMakerMaySee: scopes, rights, companies, modules and bad requests.
func TestAKeyReadsWhatItsMakerMaySee(t *testing.T) {
	f := newHTTPSuiteFor(t, "full")
	a, customer, supplier := f.company("A")
	b, theirCustomer, theirSupplier := f.company("B")
	maker, _ := f.everything("maker", a)
	all := f.keyOf(a, maker, readScopes...)
	product, theirProduct := f.product(a, "OURS"), f.product(b, "THEIRS")
	shared1 := f.id(`INSERT INTO suppliers(code,name) VALUES($1,'Bersama') RETURNING id`, "SHARED"+f.suffix)
	record := map[string][2]int64{"/customers": {customer, theirCustomer}, "/suppliers": {supplier, theirSupplier}, "/products": {product, theirProduct}}
	for path, statement := range map[string]string{
		"/projects":          `INSERT INTO projects(company_id,code,name,created_by) SELECT c.company_id,'P','x',$2 FROM customers c WHERE c.id=$1 AND $3::bigint>0 RETURNING id`,
		"/sales-orders":      `INSERT INTO sales_orders(doc_number,company_id,customer_id,order_date,status,created_by) SELECT 'SO',c.company_id,c.id,CURRENT_DATE,'DRAFT',$2 FROM customers c WHERE c.id=$1 AND $3::bigint>0 RETURNING id`,
		"/invoices":          `INSERT INTO ar_invoices(number,customer_id,currency,total,status,due_at,created_by) SELECT 'INV',$1,'IDR',5,'DRAFT',NOW(),$2 WHERE $3::bigint>0 RETURNING id`,
		"/supplier-invoices": `INSERT INTO ap_invoices(number,supplier_id,company_id,currency,total,status) SELECT 'BILL',$3,c.company_id,'IDR',5,'DRAFT' FROM customers c WHERE c.id=$1 AND $2::bigint>0 RETURNING id`,
		"/purchase-orders":   `INSERT INTO pos(number,supplier_id,company_id,status) SELECT 'PO',$3,c.company_id,'DRAFT' FROM customers c WHERE c.id=$1 AND $2::bigint>0 RETURNING id`,
	} {
		record[path] = [2]int64{f.id(statement, customer, maker, supplier), f.id(statement, theirCustomer, maker, theirSupplier)}
	}
	depends := map[string]string{ // on one of those
		"/payments":          `INSERT INTO ar_payments(number,ar_invoice_id,amount,paid_at,method) VALUES('PAY',$1,5,NOW(),'CASH') RETURNING id`,
		"/credit-notes":      `INSERT INTO ar_credit_notes(number,customer_id,ar_invoice_id,currency,reason,subtotal,total,status,created_by) SELECT 'CN',customer_id,id,'IDR','x',1,1,'DRAFT',created_by FROM ar_invoices WHERE id=$1 RETURNING id`,
		"/supplier-payments": `INSERT INTO ap_payments(number,ap_invoice_id,supplier_id,company_id,amount,method) SELECT 'PAY',id,supplier_id,company_id,5,'CASH' FROM ap_invoices WHERE id=$1 RETURNING id`,
	}
	for path, statement := range depends {
		on := record[map[string]string{"/payments": "/invoices", "/credit-notes": "/invoices", "/supplier-payments": "/supplier-invoices"}[path]]
		record[path] = [2]int64{f.id(statement, on[0]), f.id(statement, on[1])}
	}
	var places [2]int64
	for i, company := range []int64{a, b} {
		places[i] = f.warehouse(company, fmt.Sprint("W", i))
	}
	for path, statement := range map[string]string{
		"/goods-receipts": `INSERT INTO grns(number,po_id,supplier_id,company_id,warehouse_id,status) SELECT 'GRN',id,supplier_id,company_id,$2,'DRAFT' FROM pos WHERE id=$1 RETURNING id`,
		"/deliveries":     `INSERT INTO delivery_orders(doc_number,company_id,sales_order_id,customer_id,warehouse_id,delivery_date,created_by) SELECT 'DO',company_id,id,customer_id,$2,CURRENT_DATE,created_by FROM sales_orders WHERE id=$1 RETURNING id`,
	} {
		on := record[map[string]string{"/goods-receipts": "/purchase-orders", "/deliveries": "/sales-orders"}[path]]
		record[path] = [2]int64{f.id(statement, on[0], places[0]), f.id(statement, on[1], places[1])}
	}
	_, described := all.read("/api/v2/openapi.json")
	needs := regexp.MustCompile(`scope (\S+), and the right (\S+) of`)
	checked := 0
	for address, operations := range described["paths"].(map[string]any) {
		path, one := strings.CutSuffix(strings.TrimPrefix(address, "/api/v2"), "/{id}")
		if !one {
			continue
		}
		checked++
		need := needs.FindStringSubmatch(operations.(map[string]any)["get"].(map[string]any)["description"].(string))
		ours, theirs := record[path][0], record[path][1]
		require.NotZero(t, ours, path)
		addresses := []string{fmt.Sprintf("/api/v2%s/%d", path, ours)}
		if path != "/projects" {
			addresses = append(addresses, "/api/v2"+path)
			ids, _, _ := all.ids(path)
			require.Contains(t, ids, ours, path)
			require.NotContains(t, ids, theirs, path)
		}
		require.EqualValues(t, ours, all.one(path, ours)["id"])
		code, answer := all.read(fmt.Sprintf("/api/v2%s/%d", path, theirs))
		require.Equal(t, http.StatusNotFound, code, "%s: %v", path, answer)
		code, _ = all.read(fmt.Sprintf("/api/v2%s/abc", path))
		require.Equal(t, http.StatusNotFound, code, path)
		// With nothing but the scope or the right it is refused, with both it is not.
		others := f.user("others"+path[1:], a, slices.DeleteFunc(strings.Fields(f.text(`SELECT STRING_AGG(name,' ') FROM permissions`)), func(p string) bool { return p == need[2] })...)
		only := f.user("only"+path[1:], a, need[2])
		for _, address := range addresses {
			for want, key := range map[int]device{http.StatusForbidden: f.keyOf(a, others, readScopes...), http.StatusOK: f.keyOf(a, only, need[1])} {
				code, answer := key.read(address)
				require.Equal(t, want, code, "%s: %v", address, answer)
				f.exec(`DELETE FROM api_keys WHERE key_hash=$1`, apihttp.HashKey(key.key))
			}
			code, _ := f.keyOf(a, only, "api.read").read(address)
			require.Equal(t, http.StatusForbidden, code, address)
			f.exec(`DELETE FROM api_keys WHERE created_by=$1`, only)
			code, _ = device{f, "odk_none"}.read(address)
			require.Equal(t, http.StatusUnauthorized, code, address)
		}
	}
	require.Equal(t, len(record), checked)
	require.EqualValues(t, shared1, all.one("/suppliers", shared1)["id"], "one that all companies have")
	ids, _, _ := all.ids("/suppliers?changed_since=" + url.QueryEscape(time.Now().Add(-time.Minute).Format(time.RFC3339)))
	require.Subset(t, ids, []int64{supplier, shared1})

	for query, want := range map[string]string{"statuss=POSTED": "Not known: statuss", "status=OPEN": "one of DRAFT, POSTED, PAID, VOID", "limit=0": "1 to 100", "limit=101": "1 to 100", "cursor=abc": "use next", "cursor=99999999999999999-1": "use next",
		"cursor=-5-1": "use next", "changed_since=yesterday": "write it as", "changed_since=2026-12-31T00:00:00+07:00": "+ becomes %2B", "cursor=1-1&changed_since=2026-12-31T00:00:00Z": "not both"} {
		code, answer := all.read("/api/v2/invoices?" + query)
		require.Equal(t, http.StatusBadRequest, code, query)
		require.Contains(t, answer["error"].(map[string]any)["message"], want, query)
	}
	code, answer := all.read("/api/v2/payments?status=POSTED")
	require.Equal(t, http.StatusBadRequest, code, answer)
	ids, _, _ = all.ids("/invoices?status=DRAFT,VOID")
	require.Equal(t, []int64{record["/invoices"][0]}, ids)
	ids, _, _ = all.ids("/invoices?status=POSTED")
	require.Empty(t, ids)
	ids, _, _ = all.ids("/customers?status=INACTIVE")
	require.Empty(t, ids)
	// One that was deleted says the same of itself as the list does.
	f.exec(`UPDATE products SET deleted_at=NOW() WHERE id=$1`, product)
	require.Equal(t, "INACTIVE", all.one("/products", product)["status"])
	ids, _, _ = all.ids("/products?status=ACTIVE")
	require.NotContains(t, ids, product)
	ids, _, _ = all.ids("/products?status=INACTIVE")
	require.Contains(t, ids, product)

	// A company that does without projects has none here either.
	writes := f.keyOf(a, maker, "projects.read", "projects.write")
	f.exec(`INSERT INTO company_module_features(company_id,module,enabled,enabled_by) VALUES($1,'projects',FALSE,$2)`, a, maker)
	for _, version := range []string{"v1", "v2"} {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			r := httptest.NewRequest(method, "/api/"+version+"/projects", strings.NewReader(`{"code":"Q","name":"x"}`))
			r.Header.Set("X-API-Key", writes.key)
			r.Header.Set("Idempotency-Key", version)
			w := httptest.NewRecorder()
			f.router.ServeHTTP(w, r)
			require.Equal(t, http.StatusNotFound, w.Code, method+version)
			require.Contains(t, w.Body.String(), "does not use Projects")
		}
	}
	code, _ = all.read(fmt.Sprintf("/api/v2/projects/%d", record["/projects"][0]))
	require.Equal(t, http.StatusNotFound, code)
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM projects WHERE company_id=$1`, a))
	code, _ = all.read("/api/v2/customers")
	require.Equal(t, http.StatusOK, code)

	// Whoever leaves takes the rights of the key along.
	f.exec(`UPDATE rbac_user_role_assignments SET valid_to=NOW() WHERE user_id=$1`, maker)
	code, _ = all.read("/api/v2/customers")
	require.Equal(t, http.StatusForbidden, code)
	// A program cannot change anything here.
	r := httptest.NewRequest(http.MethodPost, "/api/v2/customers", strings.NewReader(`{}`))
	r.Header.Set("X-API-Key", all.key)
	w := httptest.NewRecorder()
	f.router.ServeHTTP(w, r)
	require.Equal(t, http.StatusMethodNotAllowed, w.Code)
}

// TestNothingIsMissedBetweenTwoLists: a program pages through what changes meanwhile, and transactions end in another order than
// they began.
func TestNothingIsMissedBetweenTwoLists(t *testing.T) {
	f := newHTTPSuiteFor(t, "full")
	company, _, _ := f.company("A")
	maker, _ := f.everything("maker", company)
	program := f.keyOf(company, maker, "masterdata.read")
	customer := func(code string) int64 {
		return f.id(`INSERT INTO customers(code,name,company_id,created_by) VALUES($1,'x',$2,$3) RETURNING id`, code, company, maker)
	}
	var all []int64
	for i := range 25 {
		all = append(all, customer(fmt.Sprint("C", i)))
	}
	_, next, _ := program.ids("/customers")

	// Those that have changed are read in pages of four, and after each page one that was read and one that was not change again.
	f.exec(`UPDATE customers SET name='y' WHERE id=ANY($1)`, all)
	seen, last := map[int64]bool{}, map[int64]string{}
	more := true
	for round := 0; more; round++ {
		var ids []int64
		_, answer := program.read("/api/v2/customers?limit=4&cursor=" + next)
		for _, record := range answer["data"].([]any) {
			id := int64(record.(map[string]any)["id"].(float64))
			ids, last[id] = append(ids, id), record.(map[string]any)["name"].(string)
		}
		next, more = answer["next"].(string), answer["more"].(bool)
		for _, id := range ids {
			seen[id] = true
		}
		if round < 5 {
			f.exec(`UPDATE customers SET name=$2 WHERE id=ANY($1)`, []int64{ids[0], all[24-round]}, fmt.Sprint("round ", round))
		}
	}
	require.Len(t, seen, 25)
	for _, id := range all {
		require.Equal(t, f.text(`SELECT name FROM customers WHERE id=$1`, id), last[id], "the last that was read is what it is now")
	}

	// One that has written and is not ready holds back what comes after it.
	commit := f.hold(`UPDATE customers SET name='slow' WHERE id=$1`, all[0])
	f.exec(`UPDATE customers SET name='quick' WHERE id=$1`, all[1])
	found, next, _ := program.ids("/customers?cursor=" + next)
	require.Empty(t, found)
	commit()
	found, next, _ = program.ids("/customers?cursor=" + next)
	require.Equal(t, []int64{all[0], all[1]}, found)

	// One that began long ago, and writes only after the list was read to its end.
	commit = f.hold(`SELECT 1`)
	time.Sleep(20 * time.Millisecond)
	found, next, _ = program.ids("/customers?cursor=" + next)
	require.Empty(t, found)
	commit()
	tx, err := f.pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(t.Context()) }()
	_, err = tx.Exec(t.Context(), `SELECT NOW()`)
	require.NoError(t, err)
	time.Sleep(20 * time.Millisecond)
	f.exec(`UPDATE customers SET name='between' WHERE id=$1`, all[3])
	found, next, _ = program.ids("/customers?cursor=" + next)
	require.Equal(t, []int64{all[3]}, found)
	_, err = tx.Exec(t.Context(), `UPDATE customers SET name='late' WHERE id=$1`, all[2])
	require.NoError(t, err)
	// The limit goes back to when that one began, and says so. What came between comes twice.
	var began time.Time
	require.NoError(t, tx.QueryRow(t.Context(), `SELECT NOW()`).Scan(&began))
	_, answer := program.read("/api/v2/customers?cursor=" + next)
	require.Empty(t, answer["data"])
	until, err := time.Parse(time.RFC3339, answer["complete_until"].(string))
	require.NoError(t, err)
	require.True(t, began.Equal(until), "%v and %v", began, until)
	require.NoError(t, tx.Commit(t.Context()))
	found, next, _ = program.ids("/customers?cursor=" + answer["next"].(string))
	require.Equal(t, []int64{all[3], all[2]}, found)

	// Whoever asks for what changes in many years hears of tomorrow.
	_, answer = program.read("/api/v2/customers?changed_since=2099-01-01T00:00:00Z")
	require.Empty(t, answer["data"])
	until, err = time.Parse(time.RFC3339, answer["complete_until"].(string))
	require.NoError(t, err)
	require.WithinDuration(t, time.Now(), until, time.Minute)
	f.exec(`UPDATE customers SET name='tomorrow' WHERE id=$1`, all[4])
	found, next, _ = program.ids("/customers?cursor=" + answer["next"].(string))
	require.Equal(t, []int64{all[4]}, found)

	// A new record gets its time a moment before it is stored. Its transaction has its number already.
	f.exec(`CREATE FUNCTION linger() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN PERFORM pg_sleep(1); RETURN NEW; END $$`)
	f.exec(`CREATE TRIGGER zz_linger BEFORE INSERT ON customers FOR EACH ROW WHEN (NEW.code='LINGERS') EXECUTE FUNCTION linger()`)
	t.Cleanup(func() { f.exec(`DROP FUNCTION linger CASCADE`) })
	stored := make(chan error, 1)
	go func() {
		_, err := f.pool.Exec(t.Context(), `INSERT INTO customers(code,name,company_id,created_by) VALUES('LINGERS','x',$1,$2)`, company, maker)
		stored <- err
	}()
	require.Eventually(t, func() bool {
		return f.id(`SELECT COUNT(*) FROM pg_stat_activity WHERE datname=CURRENT_DATABASE() AND wait_event='PgSleep'`) == 1
	}, 5*time.Second, 5*time.Millisecond)
	found, next, _ = program.ids("/customers?cursor=" + next)
	require.Empty(t, found)
	require.NoError(t, <-stored)
	found, _, _ = program.ids("/customers?cursor=" + next)
	require.Equal(t, []int64{f.id(`SELECT id FROM customers WHERE code='LINGERS' AND company_id=$1`, company)}, found)
}

// TestAClosedAccountTellsNobody: closing an account leaves its roles for when it is opened again. Meanwhile the keys and webhooks of
// that person give nothing away.
func TestAClosedAccountTellsNobody(t *testing.T) {
	f := newHTTPSuiteFor(t, "full")
	company, customer, _ := f.company("A")
	maker, _ := f.everything("maker", company)
	_, administrator := f.everything("administrator", company)
	key := f.keyOf(company, maker, "masterdata.read", "webhooks.write", "projects.read")
	account := func(action, want string) {
		t.Helper()
		_, page := administrator.tell(fmt.Sprintf("/access/users/%d", maker), url.Values{"action": {action}})
		require.Contains(t, page, want)
		require.NotZero(t, f.id(`SELECT COUNT(*) FROM rbac_user_role_assignments WHERE user_id=$1 AND company_id=$2 AND valid_to IS NULL`, maker, company), "the roles stay")
	}
	var got []string // one address, and one request at a time
	receiver := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = append(got, r.Header.Get("X-Odyssey-Event-ID")) }))
	defer receiver.Close()
	vault, err := shared.NewVault()
	require.NoError(t, err)
	sealed, err := vault.EncryptSecure("s")
	require.NoError(t, err)
	hook := f.id(`INSERT INTO webhook_subscriptions(company_id,event_type,endpoint,secret_ciphertext,created_by) VALUES($1,'customer.changed',$2,$3,$4) RETURNING id`, company, receiver.URL, "vault:"+sealed, maker)
	deliver := func() int {
		t.Helper()
		got = nil
		_, err := apihttp.NewHandler(f.pool, vault, nil).DeliverDue(t.Context(), receiver.Client(), 100)
		require.NoError(t, err)
		return len(got)
	}
	subscribe := func() int {
		r := httptest.NewRequest(http.MethodPost, "/api/v2/webhooks", strings.NewReader(`{"event_type":"customer.created","endpoint":"https://x.example","secret":"s"}`))
		r.Header.Set("X-API-Key", key.key)
		w := httptest.NewRecorder()
		f.router.ServeHTTP(w, r)
		return w.Code
	}
	reads := func(path string) int { code, _ := key.read(path); return code }
	record, list := fmt.Sprintf("/api/v2/customers/%d", customer), "/api/v2/customers"
	change := func(name string) { f.exec(`UPDATE customers SET name=$2 WHERE id=$1`, customer, name) }

	change("open")
	require.Equal(t, 1, deliver())
	require.Equal(t, []int{200, 200, 201}, []int{reads(record), reads(list), subscribe()})
	account("close", "The account is closed")
	change("closed")
	require.Zero(t, deliver())
	require.Equal(t, []int{403, 403, 400}, []int{reads(record), reads(list), subscribe()})
	require.Equal(t, http.StatusOK, reads("/api/v2/projects"), "the older list asks for the scope only")
	page := administrator.do(http.MethodGet, apihttp.PagePath, nil, nil).Body.String()
	require.Contains(t, page, "this key reads no documents")
	require.Contains(t, page, "The account of who added it is closed")

	// Opened again, it goes on with what waited, if that is not a month ago.
	account("reopen", "The account is open again")
	require.Equal(t, 1, deliver())
	require.Equal(t, http.StatusOK, reads(record))
	account("close", "The account is closed")
	change("closed again")
	f.exec(`UPDATE webhook_deliveries SET created_at=NOW()-INTERVAL '31 days' WHERE subscription_id=$1 AND delivered_at IS NULL`, hook)
	require.Zero(t, deliver())
	require.Zero(t, f.id(`SELECT COUNT(*) FROM webhook_deliveries WHERE subscription_id=$1 AND delivered_at IS NULL`, hook), "it names people")
}
