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
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/documents"
	"github.com/odyssey-erp/odyssey-erp/internal/modules"
	"github.com/odyssey-erp/odyssey-erp/internal/storage"
)

// filed is a record that has files: its kind, its page, and who may see and who may change it.
type filed struct {
	kind, page  string
	see, change []string
	id, other   int64 // two of the same kind
	draft       bool
}

func (r filed) files() string { return fmt.Sprintf("/files/%s/%d", r.kind, r.id) }

func (r filed) shown() string {
	if r.page == "" {
		return r.files()
	}
	return fmt.Sprintf("%s/%d", r.page, r.id)
}

// send attaches a file as the form of a page does.
func (c *sweepClient) send(t *testing.T, path, name, content string, fields map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	require.NoError(t, form.WriteField("csrf_token", c.csrf))
	for field, value := range fields {
		require.NoError(t, form.WriteField(field, value))
	}
	part, err := form.CreateFormFile("file", name)
	require.NoError(t, err)
	_, _ = part.Write([]byte(content))
	require.NoError(t, form.Close())
	return c.sendAs(form.FormDataContentType(), http.MethodPost, path, body.String())
}

// approve decides a claim as its approver.
func (f *httpSuite) approve(approver string, claim int64) {
	f.t.Helper()
	f.signIn(approver).do(http.MethodPost, fmt.Sprintf("/approvals/%d/approve", f.id(`SELECT approval_request_id FROM hr_expense_claims WHERE id=$1`, claim)), nil, nil)
	require.Equal(f.t, "APPROVED", f.text(`SELECT status FROM hr_expense_claims WHERE id=$1`, claim))
}

// recordsWithFiles makes two records of each kind, through the pages that make them.
func recordsWithFiles(t *testing.T, f *httpSuite, company, customer, supplier int64, c *sweepClient) []filed {
	t.Helper()
	f.controlAccounts()
	f.billsBeforeGoods(company)
	warehouse, product := f.warehouse(company, "W"), f.product(company, "Bolt")
	today := time.Now().Format(time.DateOnly)
	latest := func(table string) int64 { return f.id(`SELECT COALESCE(MAX(id),0) FROM ` + table) }
	// press sends a form of a page and gives the newest row that it has made.
	press := func(page, action string, fill url.Values, table string) int64 {
		t.Helper()
		before := latest(table)
		body := c.do(http.MethodGet, page, nil, nil).Body.String()
		form, found := formTo(t, body, action)
		require.True(t, found, "%s has no form for %s:\n%s", page, action, messages(body))
		for name, values := range fill {
			form[name] = values
		}
		_, said := c.tell(action, form)
		if table != "users" {
			require.Greater(t, latest(table), before, "%s: %s", action, messages(said))
		}
		return latest(table)
	}
	next := func(page, step string, fill url.Values) { press(page, page+"/"+step, fill, "users") }

	made := map[string][]int64{}
	add := func(kind string, id int64) { made[kind] = append(made[kind], id) }
	for range 2 {
		_, said := c.tell("/procurement/pos", url.Values{"supplier_id": {fmt.Sprint(supplier)}, "expected_warehouse_id": {fmt.Sprint(warehouse)}, "currency": {"IDR"}, "product_id": {fmt.Sprint(product)}, "qty": {"10"}, "price": {"100"}})
		order := f.id(`SELECT COALESCE(MAX(id),0) FROM pos WHERE company_id=$1`, company)
		require.NotZero(t, order, messages(said))
		add("purchase-order", order)
	}
	f.exec(`UPDATE pos SET status='APPROVED' WHERE id=$1`, made["purchase-order"][1])
	for range 2 {
		add("goods-receipt", press(fmt.Sprintf("/procurement/grns/new?po_id=%d", made["purchase-order"][1]), "/procurement/grns", url.Values{"qty": {"5"}}, "grns"))
	}
	for _, receipt := range made["goods-receipt"] {
		next(fmt.Sprintf("/procurement/grns/%d", receipt), "post", nil)
		_, said := c.tell(fmt.Sprintf("/finance/ap/invoices/from-grn/%d", receipt), url.Values{"due_date": {today}})
		bill := latest("ap_invoices")
		require.EqualValues(t, receipt, f.id(`SELECT COALESCE(grn_id,0) FROM ap_invoices WHERE id=$1`, bill), messages(said))
		add("ap-invoice", bill)
	}
	for i := range 2 {
		quotation := f.id(`INSERT INTO quotations(doc_number,company_id,customer_id,quote_date,valid_until,status,currency,subtotal,tax_amount,total_amount,created_by) SELECT $1,$2,$3,CURRENT_DATE,CURRENT_DATE+30,'APPROVED','IDR',1000,0,1000,MAX(id) FROM users RETURNING id`, fmt.Sprintf("QT%d%s", i, f.suffix), company, customer)
		f.exec(`INSERT INTO quotation_lines(quotation_id,product_id,quantity,uom,unit_price,line_total,line_order) VALUES($1,$2,5,'PCS',200,1000,1)`, quotation, product)
		page := fmt.Sprintf("/sales/quotations/%d", quotation)
		sale := press(page, page+"/convert", url.Values{"fulfillment_warehouse_id": {fmt.Sprint(warehouse)}, "order_date": {today}}, "sales_orders")
		add("sales-order", sale)
		next(fmt.Sprintf("/sales/orders/%d", sale), "confirm", nil)
		add("delivery-order", press(fmt.Sprintf("/delivery/orders/new?sales_order_id=%d", sale), "/delivery/orders", url.Values{"delivery_date": {today}}, "delivery_orders"))
		invoice := press("/finance/ar/invoices/new", "/finance/ar/invoices", url.Values{"customer_id": {fmt.Sprint(customer)}, "number": {fmt.Sprintf("INV%d%s", i, f.suffix)}, "total": {"77"}, "due_date": {today}, "currency": {"IDR"}}, "ar_invoices")
		add("ar-invoice", invoice)
	}
	next(fmt.Sprintf("/finance/ar/invoices/%d", made["ar-invoice"][0]), "post", nil)
	require.Equal(t, "POSTED", f.text(`SELECT status::text FROM ar_invoices WHERE id=$1`, made["ar-invoice"][0]))

	account := func(code string) string {
		return fmt.Sprint(f.id(`INSERT INTO accounts(code,name,type,company_id) VALUES($1,$1,'ASSET',$2) RETURNING id`, code+f.suffix, company))
	}
	one, two := account("D"), account("C")
	month := 1 + f.id(`SELECT COUNT(*) FROM periods WHERE start_date>='2094-01-01' AND start_date<'2095-01-01'`) // one for each run
	_, ledger := f.period(company, 2094, int(month))
	for range 2 {
		c.tell("/accounting/journals", url.Values{"period_id": {fmt.Sprint(ledger)}, "date": {fmt.Sprintf("2094-%02d-10", month)}, "memo": {"suite " + f.suffix}, "account_id": {one, two}, "debit": {"5", ""}, "credit": {"", "5"}})
		add("journal", f.id(`SELECT COALESCE(MAX(id),0) FROM journal_entries WHERE company_id=$1 AND source_module='MANUAL'`, company))
	}
	c.tell("/accounting/fixed-assets/categories", url.Values{"code": {"MC"}, "name": {"Machines"}, "asset_account_id": {one}, "accumulated_depreciation_account_id": {two}, "depreciation_expense_account_id": {two}, "useful_life_months": {"48"}, "residual_rate": {"0"}})
	manager := f.employee(company, "Chief")
	f.exec(`UPDATE hr_employees SET user_id=$1 WHERE id=$2`, f.user("chief", company, "approvals.inbox"), manager)
	f.exec(`UPDATE hr_employees SET user_id=(SELECT id FROM users WHERE email=$1),manager_id=$2 WHERE id=$3`, f.email("clerk"), manager, f.employee(company, "Worker"))
	f.exec(`INSERT INTO approval_policies(name,module,company_id,created_by) SELECT 'claims','EXPENSE',$1,id FROM users WHERE email=$2`, company, f.email("chief"))
	f.exec(`INSERT INTO approval_policy_steps(policy_id,step_order,name,approver_user_id) SELECT id,1,'one',created_by FROM approval_policies WHERE company_id=$1 AND module='EXPENSE'`, company)
	for i := range 2 {
		c.tell("/accounting/fixed-assets", url.Values{"category_id": {fmt.Sprint(f.id(`SELECT MAX(id) FROM fixed_asset_categories WHERE company_id=$1`, company))}, "number": {fmt.Sprintf("FA-%d", i)}, "name": {"Lathe"}, "in_service_date": {"2094-03-01"}, "acquisition_cost": {"1000"}, "useful_life_months": {"48"}})
		add("fixed-asset", f.id(`SELECT COALESCE(MAX(id),0) FROM fixed_assets WHERE company_id=$1`, company))
		w := c.sendJSON(http.MethodPost, "/portal/employee/expenses", fmt.Sprintf(`{"claim_date":%q,"category":"Taxi","description":"x","amount":"10"}`, today))
		require.Less(t, w.Code, 300, w.Body.String())
		add("expense-claim", f.id(`SELECT COALESCE(MAX(id),0) FROM hr_expense_claims WHERE company_id=$1`, company))
	}

	f.approve("chief", made["expense-claim"][0]) // whoever pays sees no other

	records := []filed{
		{kind: "ar-invoice", page: "/finance/ar/invoices", see: []string{"finance.ar.view"}, change: []string{"finance.ar.edit"}},
		{kind: "ap-invoice", page: "/finance/ap/invoices", see: []string{"finance.ap.view"}, change: []string{"finance.ap.create"}, draft: true},
		{kind: "purchase-order", page: "/procurement/pos", see: []string{"procurement.view"}, change: []string{"procurement.edit"}, draft: true},
		{kind: "goods-receipt", page: "/procurement/grns", see: []string{"procurement.view"}, change: []string{"procurement.receive"}},
		{kind: "sales-order", page: "/sales/orders", see: []string{"sales.order.view"}, change: []string{"sales.order.edit"}},
		{kind: "delivery-order", page: "/delivery/orders", see: []string{"delivery.order.view"}, change: []string{"delivery.order.edit"}, draft: true},
		{kind: "journal", page: "/accounting/journals", see: []string{"finance.gl.view"}, change: []string{"finance.gl.edit"}},
		{kind: "fixed-asset", see: []string{"finance.gl.view"}, change: []string{"finance.gl.edit"}},
		{kind: "expense-claim", see: []string{"hr.expense.pay"}, change: []string{"hr.expense.admin"}},
	}
	for i := range records {
		ids := made[records[i].kind]
		require.Len(t, ids, 2, records[i].kind)
		require.NotEqual(t, ids[0], ids[1], records[i].kind)
		require.NotZero(t, ids[0], records[i].kind)
		records[i].id, records[i].other = ids[0], ids[1]
	}
	return records
}

// settledAt is the newest group of claims that were marked as paid.
func settledAt(t *testing.T, page string) string {
	t.Helper()
	form, found := formTo(t, page, "/hr/expenses/settle/undo")
	require.True(t, found)
	return form.Get("at")
}

// TestRecordsHaveFiles goes through every kind: whoever may change the record attaches a file and takes it off, whoever
// may see it opens it, and nobody else does either, whatever they write into the address.
func TestRecordsHaveFiles(t *testing.T) {
	onBothProfiles(t, func(t *testing.T, f *httpSuite, _ bool) {
		company, customer, supplier := f.company("A")
		elsewhere, _, _ := f.company("B")
		_, clerk := f.everything("clerk", company)
		_, away := f.everything("away", elsewhere)
		var library []string
		library = append(append(library, writer...), "documents.admin", "documents.download", "org.view")
		f.user("librarian", company, library...)
		librarian := f.signIn("librarian")
		branch := f.id(`INSERT INTO branches(company_id,code,name) VALUES($1,'U','Utara') RETURNING id`, company)
		records := recordsWithFiles(t, f, company, customer, supplier, clerk)
		for _, r := range records {
			t.Run(r.kind, func(t *testing.T) {
				reader, editor := "reads-"+r.kind, "edits-"+r.kind
				f.user(reader, company, r.see...)
				f.user(editor, company, append(r.change, r.see...)...)
				reads, edits := f.signIn(reader), f.signIn(editor)
				count := func() int64 {
					return f.id(`SELECT COUNT(*) FROM document_links WHERE target_module=$1 AND target_id=$2 AND removed_at IS NULL`, r.kind, r.id)
				}

				shown := page(edits, r.shown())
				require.Contains(t, shown, "No files yet")
				form, found := formTo(t, shown, r.files())
				require.True(t, found, shown)
				fields := map[string]string{"once": form.Get("once")}
				w := edits.send(t, r.files(), `C:\scans\<b>nota "ä".txt`, "secret words", fields)
				require.Equal(t, http.StatusSeeOther, w.Code)
				require.Equal(t, r.shown(), strings.TrimSuffix(w.Header().Get("Location"), "#files"))
				edits.send(t, r.files(), "nota.txt", "secret words", fields) // pressed twice
				require.EqualValues(t, 1, count())
				link := f.id(`SELECT MAX(id) FROM document_links WHERE target_module=$1 AND target_id=$2 AND company_id=$3`, r.kind, r.id, company)
				file := fmt.Sprintf("%s/%d", r.files(), link)
				require.Equal(t, "1", f.text(`SELECT COUNT(*)::text FROM audit_logs WHERE action='files.attached' AND entity_id=$1 AND (meta->>'version_id')::bigint=(SELECT document_version_id FROM document_links WHERE id=$2)`, fmt.Sprint(r.id), link))

				// Who sees the record opens the file, but cannot change anything.
				shown = page(reads, r.shown())
				for _, part := range []string{"&lt;b&gt;nota", "12 B", editor, file} {
					require.Contains(t, shown, part)
				}
				require.NotContains(t, shown, "<b>nota")
				_, found = formTo(t, shown, r.files())
				require.False(t, found)
				_, found = formTo(t, shown, file+"/remove")
				require.False(t, found)
				w = reads.do(http.MethodGet, file, nil, nil)
				require.Equal(t, http.StatusOK, w.Code, w.Body.String())
				require.Equal(t, "secret words", w.Body.String())
				require.Equal(t, "nosniff", w.Header().Get("X-Content-Type-Options"))
				require.True(t, strings.HasPrefix(w.Header().Get("Content-Disposition"), "attachment;"), w.Header())
				require.Equal(t, http.StatusForbidden, reads.send(t, r.files(), "a.txt", "x", nil).Code)
				require.Equal(t, http.StatusForbidden, reads.do(http.MethodPost, file+"/remove", url.Values{"reason": {"x"}}, nil).Code)

				// The rights of the library are not those of the record, and another company has neither.
				require.Equal(t, http.StatusForbidden, librarian.do(http.MethodGet, file, nil, nil).Code)
				require.Equal(t, http.StatusForbidden, librarian.send(t, r.files(), "a.txt", "x", nil).Code)
				require.Equal(t, http.StatusNotFound, away.do(http.MethodGet, file, nil, nil).Code)
				require.Equal(t, http.StatusNotFound, away.send(t, r.files(), "a.txt", "x", nil).Code)
				require.Equal(t, http.StatusNotFound, away.do(http.MethodPost, file+"/remove", url.Values{"reason": {"x"}}, nil).Code)

				// Whose role is in a branch has it only there.
				local := f.id(`INSERT INTO users(email,password_hash,name) SELECT $1,password_hash,'local' FROM users WHERE email=$2 RETURNING id`, f.email("local-"+r.kind), f.email(reader))
				f.exec(`INSERT INTO rbac_user_role_assignments(company_id,user_id,role_id,branch_id) SELECT $1,$2,id,$3 FROM roles WHERE name=$4`, company, local, branch, reader+"-"+f.suffix)
				lives := f.signIn("local-" + r.kind)
				require.Equal(t, http.StatusForbidden, lives.do(http.MethodGet, file, nil, nil).Code)
				w = lives.do(http.MethodPost, "/branch/select", url.Values{"branch_id": {fmt.Sprint(branch)}}, nil)
				want := http.StatusOK
				if w.Code == http.StatusNotFound { // v0.11-finance lets nobody choose a branch
					want = http.StatusForbidden
				}
				require.Equal(t, strings.Contains(t.Name(), "/full/"), want == http.StatusOK)
				require.Equal(t, want, lives.do(http.MethodGet, r.shown(), nil, nil).Code)
				require.Equal(t, want, lives.do(http.MethodGet, file, nil, nil).Code)

				// The number of a file counts only on its own record.
				for _, wrong := range []string{fmt.Sprintf("/files/%s/%d/%d", r.kind, r.other, link), fmt.Sprintf("/files/%s/%d/%d", map[bool]string{true: "ap-invoice", false: "ar-invoice"}[r.kind == "ar-invoice"], r.id, link), fmt.Sprintf("/files/pets/%d/%d", r.id, link), r.files() + "/0"} {
					require.Equal(t, http.StatusNotFound, clerk.do(http.MethodGet, wrong, nil, nil).Code, wrong)
				}
				require.Contains(t, does(edits, fmt.Sprintf("/files/%s/%d/%d/remove", r.kind, r.other, link), url.Values{"reason": {"x"}}), "no such file")
				require.EqualValues(t, 1, count())

				// Only a draft lets go of a file without a reason.
				reason := ""
				if !r.draft {
					require.Contains(t, does(edits, file+"/remove", nil), "Say why")
					require.EqualValues(t, 1, count())
					reason = "wrong scan"
				}
				require.Contains(t, does(edits, file+"/remove", url.Values{"reason": {reason}}), "taken off and deleted")
				require.Zero(t, count())
				require.Equal(t, reason+" true", f.text(`SELECT CONCAT_WS(' ',meta->>'reason',meta->>'deleted') FROM audit_logs WHERE action='files.removed' AND entity_id=$1 ORDER BY id DESC LIMIT 1`, fmt.Sprint(r.id)))
				require.Equal(t, http.StatusNotFound, reads.do(http.MethodGet, file, nil, nil).Code)
				require.Contains(t, page(reads, r.shown()), "No files yet")
			})
		}

		// A receipt of an earlier release has no company of its own; that of its warehouse counts, as on its page.
		receipt := records[3]
		require.Equal(t, "goods-receipt", receipt.kind)
		f.exec(`UPDATE grns SET company_id=NULL,number=number||$2 WHERE id=$1`, receipt.id, f.suffix)
		_, found := formTo(t, page(clerk, receipt.shown()), receipt.files())
		require.True(t, found)
		require.Equal(t, http.StatusSeeOther, clerk.send(t, receipt.files(), "a.txt", "x", nil).Code)
		require.Equal(t, http.StatusNotFound, away.send(t, receipt.files(), "a.txt", "x", nil).Code)

		// Whoever only pays claims opens the files of those that their page lists. The claim is the clerk's, who may change
		// all but this one.
		claim := records[8]
		require.Equal(t, "expense-claim", claim.kind)
		claim.id = claim.other
		f.user("admin", company, "hr.expense.admin")
		f.user("cashier", company, "hr.expense.pay")
		admin, cashier := f.signIn("admin"), f.signIn("cashier")
		require.Equal(t, http.StatusSeeOther, admin.send(t, claim.files(), "taxi.txt", "x", nil).Code)
		file := fmt.Sprintf("%s/%d", claim.files(), f.id(`SELECT MAX(id) FROM document_links WHERE target_module='expense-claim' AND target_id=$1`, claim.id))
		opens := func(want int, why string) {
			t.Helper()
			require.Equal(t, http.StatusOK, admin.do(http.MethodGet, file, nil, nil).Code, why)
			for _, path := range []string{claim.files(), file} {
				require.Equal(t, want, cashier.do(http.MethodGet, path, nil, nil).Code, "%s: %s", why, path)
			}
		}
		opens(http.StatusNotFound, "pending")
		require.Equal(t, http.StatusOK, clerk.do(http.MethodGet, file, nil, nil).Code)
		_, found = formTo(t, page(clerk, claim.files()), claim.files())
		require.False(t, found)
		require.Equal(t, http.StatusForbidden, clerk.send(t, claim.files(), "a.txt", "x", nil).Code)
		require.Equal(t, http.StatusForbidden, clerk.do(http.MethodPost, file+"/remove", url.Values{"reason": {"x"}}, nil).Code)
		f.approve("chief", claim.id)
		opens(http.StatusOK, "approved")
		does(cashier, "/hr/expenses/settle", url.Values{"claim": {fmt.Sprint(claim.id)}, "reason": {"in cash"}})
		require.Equal(t, "true", f.text(`SELECT (settled_at IS NOT NULL)::text FROM hr_expense_claims WHERE id=$1`, claim.id))
		opens(http.StatusNotFound, "marked as paid")
		does(cashier, "/hr/expenses/settle/undo", url.Values{"at": {settledAt(t, page(cashier, "/hr/expenses/payments"))}, "reason": {"by mistake"}})
		opens(http.StatusOK, "approved again")
		does(cashier, fmt.Sprintf("/hr/expenses/%d/withdraw", claim.id), url.Values{"reason": {"twice"}})
		require.Equal(t, "CANCELLED", f.text(`SELECT status FROM hr_expense_claims WHERE id=$1`, claim.id))
		opens(http.StatusNotFound, "cancelled")
	})
}

// TestFilesOfARecordFollowTheRulesForDocuments: the upload rules, the library, the reading of texts, a legal hold and
// retention are the same for them as for any other document.
func TestFilesOfARecordFollowTheRulesForDocuments(t *testing.T) {
	onBothProfiles(t, func(t *testing.T, f *httpSuite, _ bool) {
		company, customer, _ := f.company("A")
		_, clerk := f.everything("clerk", company)
		f.user("sales", company, "finance.ar.view", "finance.ar.edit")
		f.user("reader", company, "documents.view")
		f.user("chief", company, "org.edit")
		sales, reader, chief := f.signIn("sales"), f.signIn("reader"), f.signIn("chief")
		_, said := clerk.tell("/finance/ar/invoices", url.Values{"customer_id": {fmt.Sprint(customer)}, "number": {"INV" + f.suffix}, "total": {"77"}, "due_date": {time.Now().Format(time.DateOnly)}, "currency": {"IDR"}})
		invoice := f.id(`SELECT COALESCE(MAX(id),0) FROM ar_invoices WHERE company_id=$1`, company)
		require.NotZero(t, invoice, messages(said))
		record := filed{kind: "ar-invoice", page: "/finance/ar/invoices", id: invoice}
		attach := func(name, content string, fields map[string]string) string {
			t.Helper()
			sales.quiet()
			require.Equal(t, http.StatusSeeOther, sales.send(t, record.files(), name, content, fields).Code)
			return page(sales, record.shown())
		}
		links := func() int64 {
			return f.id(`SELECT COUNT(*) FROM document_links WHERE company_id=$1 AND removed_at IS NULL`, company)
		}
		attached := func(name string) (link, document, version int64) {
			t.Helper()
			require.Contains(t, attach(name, "secret words", nil), "The file is attached")
			link = f.id(`SELECT MAX(id) FROM document_links WHERE company_id=$1`, company)
			version = f.id(`SELECT document_version_id FROM document_links WHERE id=$1`, link)
			return link, f.id(`SELECT document_id FROM document_versions WHERE id=$1`, version), version
		}
		remove := func(link int64) string {
			t.Helper()
			return does(sales, fmt.Sprintf("%s/%d/remove", record.files(), link), nil)
		}
		disposed := func(version int64) string {
			return f.text(`SELECT (disposed_at IS NOT NULL)::text FROM document_versions WHERE id=$1`, version)
		}

		link, document, version := attached("nota.txt")
		require.Equal(t, "INTERNAL", f.text(`SELECT c.code FROM documents d JOIN document_classifications c ON c.id=d.classification_id WHERE d.id=$1`, document))

		// Where the profile reads texts, those of attached files are read, found, and gone with the file.
		worker := documents.NewService(documents.NewRepository(f.pool), storage.NewLocalStorage(os.Getenv("DOCUMENT_STORAGE_DIR")))
		worker.WithOCRExtractor(extractor(func(context.Context) (documents.Text, error) {
			return documents.Text{Pages: []string{"secret words"}}, nil
		}))
		found := func(version int64) int64 {
			return f.id(`SELECT COUNT(*) FROM doc_search_indices WHERE document_version_id=$1`, version)
		}
		reads := strings.HasSuffix(t.Name(), "/full")
		read := func(version int64) {
			t.Helper()
			job := f.id(`SELECT COALESCE(MAX(id),0) FROM doc_ocr_jobs WHERE document_version_id=$1`, version)
			require.Equal(t, reads, job != 0)
			if reads {
				require.NoError(t, worker.ProcessOCRJob(t.Context(), company, job, true))
				require.EqualValues(t, 1, found(version))
				require.Contains(t, page(reader, "/documents/library?q=words"), "nota.txt")
			}
		}
		read(version)

		// The library shows it to those with rights there.
		library := fmt.Sprintf("/documents/library/%d", document)
		require.Equal(t, http.StatusOK, reader.do(http.MethodGet, library, nil, nil).Code)
		require.Equal(t, http.StatusForbidden, sales.do(http.MethodGet, library, nil, nil).Code)

		// What the classification does not take is not attached, and leaves nothing.
		class := f.id(`INSERT INTO document_classifications(company_id,code,name,created_by) SELECT $1,'PDF','Only PDF',MAX(id) FROM users RETURNING id`, company)
		stored := func() int64 { return f.id(`SELECT COUNT(*) FROM documents WHERE company_id=$1`, company) }
		f.exec(`UPDATE document_classifications SET allowed_extensions='{pdf}' WHERE id=$1`, class)
		before := stored()
		require.NotContains(t, attach("nota.txt", "x", map[string]string{"classification_id": fmt.Sprint(class)}), "The file is attached")
		require.Contains(t, attach("empty.txt", "", nil), "The file is empty")
		require.NotContains(t, attach("nota.txt", "x", map[string]string{"classification_id": "999999999"}), "The file is attached")
		require.EqualValues(t, before, stored())
		require.EqualValues(t, 1, links())

		// A legal hold keeps the file, and the page loses it all the same.
		number := f.text(`SELECT document_number FROM documents WHERE id=$1`, document)
		require.Contains(t, does(clerk, retentionPage+"/holds", url.Values{"name": {"Case"}, "scope": {"DOCUMENT"}, "document_number": {number}, "reason": {"lawsuit"}}), "The hold is in force")
		require.Contains(t, remove(link), "is still kept")
		require.Zero(t, links())
		require.Equal(t, "false", disposed(version))
		require.Equal(t, http.StatusNotFound, sales.do(http.MethodGet, fmt.Sprintf("%s/%d", record.files(), link), nil, nil).Code)
		require.Equal(t, http.StatusOK, clerk.do(http.MethodGet, library, nil, nil).Code)

		// Without one it goes, with its text. What somebody has written a second version of is in use elsewhere.
		link, document, version = attached("second.txt")
		read(version)
		file := storage.NewLocalStorage(os.Getenv("DOCUMENT_STORAGE_DIR"))
		key := f.text(`SELECT b.storage_key FROM document_versions v JOIN storage_blobs b ON b.id=v.blob_id WHERE v.id=$1`, version)
		content, err := file.Get(t.Context(), key)
		require.NoError(t, err)
		require.NoError(t, content.Close())
		require.Contains(t, remove(link), "taken off and deleted")
		require.Equal(t, "true", disposed(version))
		_, err = file.Get(t.Context(), key)
		require.ErrorAs(t, err, new(storage.ErrNotFound))
		require.Equal(t, "ARCHIVED", f.text(`SELECT status::text FROM documents WHERE id=$1`, document))
		require.Zero(t, found(version))
		link, document, version = attached("third.txt")
		require.Equal(t, http.StatusSeeOther, clerk.upload(t, fmt.Sprintf("/documents/library/%d/versions", document), "third.txt", "more", "next").Code)
		require.Contains(t, remove(link), "is still kept")
		require.Equal(t, "false", disposed(version))

		// One that was disposed of by decision is not said to be kept when it leaves the page.
		link, document, version = attached("old.txt")
		_, second := f.everything("second", company)
		clerk.tell(fmt.Sprintf("/documents/control/%d/versions/%d/dispose", document, version), url.Values{"reason": {"over"}})
		request := f.id(`SELECT COALESCE(MAX(id),0) FROM disposition_requests WHERE document_version_id=$1`, version)
		require.NotZero(t, request)
		require.Contains(t, does(second, retentionPage+"/decide", url.Values{"decision": {"approve"}, "request_id": {fmt.Sprint(request)}}), "Disposal approved")
		require.NoError(t, worker.KeepRetention(f.user("system", company), true).ProcessRetentionAndDispositions(t.Context()))
		require.Equal(t, "true", disposed(version))
		require.Contains(t, page(sales, record.shown()), "Disposed of")
		require.Equal(t, http.StatusGone, sales.do(http.MethodGet, fmt.Sprintf("%s/%d", record.files(), link), nil, nil).Code)
		require.Contains(t, remove(link), "had been disposed of before")

		// A policy keeps what is younger than its days.
		require.Contains(t, does(clerk, retentionPage+"/policies", url.Values{"code": {"ALL"}, "name": {"All"}, "trigger": {"CREATION"}, "days": {"3650"}, "category_id": {"0"}, "classification_id": {"0"}}), "The policy was added")
		link, _, version = attached("fourth.txt")
		require.Contains(t, remove(link), "is still kept")
		require.Equal(t, "false", disposed(version))

		// A company without the library keeps the files of its records, and one without personnel has no claims.
		link, _, _ = attached("fifth.txt")
		claims := "/files/expense-claim/999999999"
		for _, module := range []string{"documents", "payroll", "hr"} {
			require.Contains(t, does(chief, modules.Page, url.Values{"module": {module}, "on": {"false"}}), "was saved")
		}
		require.Equal(t, http.StatusNotFound, clerk.do(http.MethodGet, "/documents/library", nil, nil).Code)
		require.Equal(t, http.StatusOK, sales.do(http.MethodGet, fmt.Sprintf("%s/%d", record.files(), link), nil, nil).Code)
		require.Contains(t, page(clerk, claims), "This company does not use Personnel")
	})
}

// TestCoreHasNoFilesOfRecords: v0.10-core has neither the pages nor the part on the page of a record.
func TestCoreHasNoFilesOfRecords(t *testing.T) {
	f := newHTTPSuiteFor(t, "v0.10-core")
	company, customer, _ := f.company("A")
	_, clerk := f.everything("clerk", company)
	clerk.tell("/finance/ar/invoices", url.Values{"customer_id": {fmt.Sprint(customer)}, "number": {"INV" + f.suffix}, "total": {"77"}, "due_date": {time.Now().Format(time.DateOnly)}, "currency": {"IDR"}})
	r := filed{kind: "ar-invoice", page: "/finance/ar/invoices", id: f.id(`SELECT COALESCE(MAX(id),0) FROM ar_invoices WHERE company_id=$1`, company)}
	require.Equal(t, http.StatusOK, clerk.do(http.MethodGet, r.shown(), nil, nil).Code)
	require.NotContains(t, page(clerk, r.shown()), `id="files"`)
	require.Equal(t, http.StatusNotFound, clerk.do(http.MethodGet, r.files(), nil, nil).Code)
	require.Equal(t, http.StatusNotFound, clerk.send(t, r.files(), "a.txt", "x", nil).Code)
}
